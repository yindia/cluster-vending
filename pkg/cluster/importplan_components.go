package cluster

import (
	"fmt"
	"strings"

	awsiam "github.com/upbound/provider-aws/v2/apis/namespaced/iam/v1beta1"

	crossplaneaws "github.com/yindia/cluster-vending/pkg/crossplane/aws"
	cloudv1 "github.com/yindia/cluster-vending/pkg/gen/go/cloud/v1"
)

// PlatformComponent is a platform component an import's takeover
// installs (ImportInput.PlatformComponents), as the catalog has it.
type PlatformComponent struct {
	// Name is the catalog name, which is also its main Helm release's;
	// Namespace where its charts install.
	Name, Namespace string
	// CRDs is the Helm release of its chart of CustomResourceDefinitions,
	// installed first; empty for none. Companions are the releases
	// installed after the main one (those the cluster's release pins).
	CRDs       string
	Companions []string
	// IAMAccess is how its IAM role is reached
	// (crossplaneaws.ComponentAccessIRSA, ComponentAccessPodIdentity);
	// empty: it has none.
	IAMAccess string
}

// skipPlatformNote is how a takeover keeps every platform component off:
// an option of the takeover, not known when the import is planned.
const skipPlatformNote = "; a takeover with skip_platform_components (decided at the takeover, so not known to this plan) creates none of the platform components, their roles or the platform pool"

// platformComponents adds the plan's lines of what the takeover installs
// for the platform components: one WILL_CREATE line per component for its
// main Helm release (naming its CRD chart and companions), one for its IAM
// role, and the platform pool they run on. The plan cannot read the
// workload cluster: a component it already runs as a Helm release of the
// same name in the same namespace is found at the takeover, before
// anything is written, and kept off; the release line says so.
func (p *importPlanner) platformComponents() {
	components := p.in.PlatformComponents
	if len(components) == 0 {
		return
	}
	prefix := p.in.Base.Prefix
	create := cloudv1.Disposition_DISPOSITION_WILL_CREATE
	for _, c := range components {
		p.line(crossplaneaws.HelmReleaseGVK.GroupVersion().String(), crossplaneaws.HelmReleaseGVK.Kind,
			crossplaneaws.HelmReleaseObjectName(prefix, c.Name), c.Namespace+"/"+c.Name, "", create, releaseDetail(c))
		if c.IAMAccess == "" {
			continue
		}
		role := crossplaneaws.ComponentRoleName(crossplaneaws.ComponentIAMPlan{ClusterPrefix: prefix, Component: c.Name})
		p.line(awsiam.CRDGroupVersion.String(), awsiam.Role_Kind, role, "", "", create,
			fmt.Sprintf("the IAM role of platform component %s (%s), with the policies its definition names: the platform adds it at the takeover%s",
				c.Name, accessWord(c.IAMAccess), skipPlatformNote))
	}
	const pool = "the platform pool, the Karpenter nodes the platform components run on: the platform adds it at the takeover" + skipPlatformNote
	p.line(crossplaneaws.KarpenterNodeClassGVK.GroupVersion().String(), crossplaneaws.KarpenterNodeClassGVK.Kind, crossplaneaws.PoolPlatform, "", "", create, pool)
	p.line(crossplaneaws.KarpenterNodePoolGVK.GroupVersion().String(), crossplaneaws.KarpenterNodePoolGVK.Kind, crossplaneaws.PoolPlatform, "", "", create, pool)
}

// releaseDetail is the plan line's detail of a platform component's main
// Helm release.
func releaseDetail(c PlatformComponent) string {
	var b strings.Builder
	fmt.Fprintf(&b, "platform component %s: the takeover installs Helm release %s in namespace %s", c.Name, c.Name, c.Namespace)
	if c.CRDs != "" {
		fmt.Fprintf(&b, ", after its CRD chart %s", c.CRDs)
	}
	if len(c.Companions) > 0 {
		fmt.Fprintf(&b, ", then %s (when the cluster's release pins them)", strings.Join(c.Companions, ", "))
	}
	fmt.Fprintf(&b, ". This plan cannot read the workload cluster: if it already runs its own Helm release %s in %s "+
		"(e.g. a Terraform or EKS Blueprints install), that is found at the takeover before anything is written, and %s is kept off "+
		"(not installed; the cluster's own release is not upgraded or uninstalled); cluster retry --adopt %s hands it to the platform",
		c.Name, c.Namespace, c.Name, c.Name)
	b.WriteString(skipPlatformNote)
	return b.String()
}

// accessWord is how a role is reached, for a plan line.
func accessWord(access string) string {
	if access == crossplaneaws.ComponentAccessPodIdentity {
		return "Pod Identity"
	}
	return access
}
