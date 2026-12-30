package cluster

import (
	"strings"
	"testing"

	awscloud "github.com/yindia/cluster-vending/pkg/cloud/aws"
	crossplaneaws "github.com/yindia/cluster-vending/pkg/crossplane/aws"
	cloudv1 "github.com/yindia/cluster-vending/pkg/gen/go/cloud/v1"
	"github.com/yindia/cluster-vending/pkg/kube"
)

// planWithComponents is planWith where the takeover installs components.
func planWithComponents(t *testing.T, found *awscloud.Cluster, components []PlatformComponent) ImportPlan {
	t.Helper()
	scheme, err := kube.Scheme()
	if err != nil {
		t.Fatal(err)
	}
	return PlanImport(ImportInput{Found: found, Name: "older", NodeGroup: "default", NetworkID: "0190a3d2-0000-7000-8000-000000000001", Region: "us-east-1",
		Subnets: []PrivateSubnet{{ID: "subnet-a", Zone: "use1-az1", Name: "a"}, {ID: "subnet-b", Zone: "use1-az2", Name: "b"}},
		Base:    crossplaneaws.ClusterPlan{Namespace: "tenant-a", Prefix: importPrefix, ClusterName: "older"}, Scheme: scheme,
		PlatformComponents: components})
}

var takeoverComponents = []PlatformComponent{
	{Name: "karpenter", Namespace: "kube-system", CRDs: "karpenter-crd", IAMAccess: crossplaneaws.ComponentAccessIRSA},
	{Name: "aws-load-balancer-controller", Namespace: "kube-system", IAMAccess: crossplaneaws.ComponentAccessPodIdentity},
	{Name: "policies", Namespace: "kyverno", Companions: []string{"policies-rules"}},
}

// F7: the import plan lists what the takeover installs: per platform
// component a WILL_CREATE line for its Helm release (name, namespace)
// and one for its IAM role, and the platform pool, so a user can review
// them before taking over. A component the cluster already runs as its
// own Helm release is kept off: the plan says so, and how to adopt it.
func TestPlanImportListsThePlatformComponents(t *testing.T) {
	plan := planWithComponents(t, olderCluster(), takeoverComponents)
	if plan.Blocked() {
		t.Fatalf("blocked: %v", plan.Lines)
	}
	create := cloudv1.Disposition_DISPOSITION_WILL_CREATE
	for _, c := range takeoverComponents {
		l := lineOf(plan, crossplaneaws.HelmReleaseGVK.Kind, crossplaneaws.HelmReleaseObjectName(importPrefix, c.Name))
		if l == nil || l.GetDisposition() != create || l.GetExternalName() != c.Namespace+"/"+c.Name {
			t.Fatalf("release line of %s = %v, want WILL_CREATE %s/%s", c.Name, l, c.Namespace, c.Name)
		}
		for _, want := range []string{"Helm release " + c.Name, "namespace " + c.Namespace, "kept off", "cluster retry --adopt " + c.Name, "skip_platform_components"} {
			if !strings.Contains(l.GetDetail(), want) {
				t.Errorf("release line of %s: detail %q does not say %q", c.Name, l.GetDetail(), want)
			}
		}
		role := lineOf(plan, "Role", crossplaneaws.ComponentRoleName(crossplaneaws.ComponentIAMPlan{ClusterPrefix: importPrefix, Component: c.Name}))
		if c.IAMAccess == "" {
			if role != nil {
				t.Errorf("role line %v for %s, which has no IAM role", role, c.Name)
			}
			continue
		}
		if role == nil || role.GetDisposition() != create || !strings.Contains(role.GetDetail(), c.Name) {
			t.Errorf("role line of %s = %v, want WILL_CREATE", c.Name, role)
		}
	}
	if d := lineOf(plan, crossplaneaws.HelmReleaseGVK.Kind, crossplaneaws.HelmReleaseObjectName(importPrefix, "karpenter")).GetDetail(); !strings.Contains(d, "karpenter-crd") {
		t.Errorf("karpenter's line %q does not name its CRD chart", d)
	}
	if d := lineOf(plan, crossplaneaws.HelmReleaseGVK.Kind, crossplaneaws.HelmReleaseObjectName(importPrefix, "policies")).GetDetail(); !strings.Contains(d, "policies-rules") {
		t.Errorf("policies' line %q does not name its companion", d)
	}
	for _, kind := range []string{crossplaneaws.KarpenterNodePoolGVK.Kind, crossplaneaws.KarpenterNodeClassGVK.Kind} {
		if l := lineOf(plan, kind, crossplaneaws.PoolPlatform); l == nil || l.GetDisposition() != create {
			t.Errorf("platform pool %s line = %v, want WILL_CREATE", kind, l)
		}
	}
	// One line per component release, not one per object.
	releases := 0
	for _, l := range plan.Lines {
		if l.GetKind() == crossplaneaws.HelmReleaseGVK.Kind {
			releases++
		}
	}
	if releases != len(takeoverComponents) {
		t.Errorf("%d release lines, want one per component (%d)", releases, len(takeoverComponents))
	}
}

// Without platform components (no catalog) the plan has no component,
// role or pool line.
func TestPlanImportWithoutPlatformComponents(t *testing.T) {
	plan := planWithComponents(t, olderCluster(), nil)
	for _, l := range plan.Lines {
		if l.GetKind() == crossplaneaws.HelmReleaseGVK.Kind || l.GetName() == crossplaneaws.PoolPlatform {
			t.Errorf("plan line %s %s without platform components", l.GetKind(), l.GetName())
		}
	}
}
