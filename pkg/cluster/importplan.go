package cluster

import (
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"

	"buf.build/go/protovalidate"
	awseks "github.com/upbound/provider-aws/v2/apis/namespaced/eks/v1beta1"
	awsiam "github.com/upbound/provider-aws/v2/apis/namespaced/iam/v1beta1"
	"google.golang.org/protobuf/reflect/protoreflect"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	awscloud "github.com/yindia/cluster-vending/pkg/cloud/aws"
	crossplaneaws "github.com/yindia/cluster-vending/pkg/crossplane/aws"
	cloudv1 "github.com/yindia/cluster-vending/pkg/gen/go/cloud/v1"
	"github.com/yindia/cluster-vending/pkg/kube"
)

// specAddons are the add-ons an imported cluster's spec can name
// (addons.yaml): every known add-on but those whose setup takes what an
// import cannot read back (aws-mountpoint-s3-csi-driver's buckets). The
// others stay outside the spec, carried over.
var specAddons = crossplaneaws.ImportableAddons()

// ImportInput is what an import plan is made from.
type ImportInput struct {
	// Found is the cluster as the cloud has it.
	Found *awscloud.Cluster
	// Name is the cluster's (and EKS cluster's) name; NodeGroup the node
	// group that becomes the default node pool.
	Name, NodeGroup string
	NetworkID       string
	Region          string
	// Subnets are the network's private subnets.
	Subnets []PrivateSubnet
	// Base carries the namespace, names and account of the cluster.
	Base crossplaneaws.ClusterPlan
	// Scheme knows the kinds of the rendered objects.
	Scheme *runtime.Scheme
	// PodIdentityComponents are the components the takeover installs whose
	// IAM role is PodIdentity: like an adopted add-on with a Pod Identity
	// setup, they pull in the agent (WithPodIdentityAgent).
	PodIdentityComponents []string
	// PlatformPrincipal is the platform's provider role in the account
	// (the role its ProviderConfig assumes): a cluster with no access entry
	// for it gets an admin one at the takeover (Adoption.PlatformAdmin).
	PlatformPrincipal string
	// PlatformComponents are the platform components the takeover
	// installs (the catalog's for the cluster's provider, in install
	// order): the plan lists their Helm releases, IAM roles and the
	// platform pool as WILL_CREATE. None: no catalog.
	PlatformComponents []PlatformComponent
}

// ImportPlan is what ImportCluster does with a discovered cluster.
type ImportPlan struct {
	// Spec is the cluster's spec, derived from what was found.
	Spec *cloudv1.ClusterSpec
	// Adoption is what the cluster keeps of the resources it was imported
	// with (role names, trust policies, external names).
	Adoption crossplaneaws.Adoption
	// Objects are the Observe-only objects that import it, in creation
	// order; PodIdentities the external names (association IDs) of the
	// PodIdentityAssociation objects among them, by object name: the
	// provider assigns those, so they are not rendered (Adoption) but set
	// once.
	Objects       []client.Object
	PodIdentities map[string]string
	// Lines are the plan: one per resource, with what the import and the
	// takeover do with it.
	Lines []*cloudv1.ImportedResource
}

// Blocked reports whether the plan has a BLOCKING line: nothing is
// imported then.
func (p ImportPlan) Blocked() bool {
	return slices.ContainsFunc(p.Lines, func(l *cloudv1.ImportedResource) bool {
		return l.GetDisposition() == cloudv1.Disposition_DISPOSITION_BLOCKING
	})
}

// NotImported are the lines of resources that stay unmanaged.
func NotImported(lines []*cloudv1.ImportedResource) []*cloudv1.ImportedResource {
	var out []*cloudv1.ImportedResource
	for _, l := range lines {
		if l.GetDisposition() == cloudv1.Disposition_DISPOSITION_NOT_IMPORTED {
			out = append(out, l)
		}
	}
	return out
}

// EKSAPIVersion is the API version of the EKS managed resources.
const EKSAPIVersion = "eks.aws.m.upbound.io/v1beta1"

// PlanImport maps a discovered cluster onto the contract. The spec
// is derived from it, rendered like any cluster's, and each rendered
// object adopts the cloud resource it describes (crossplaneaws.Adopt), so
// the cluster is rendered the same way before and after the takeover.
// One plan line per object:
//
//	MATCHES       adopted; the render equals what the cloud has
//	WILL_UPDATE   adopted; the takeover changes it (the platform's tags, a
//	              field the contract renders differently)
//	WILL_CREATE   the platform adds it at the takeover (the kubeconfig
//	              object, the platform components' IAM, the Pod
//	              Identity agent when an adopted add-on or a component
//	              needs it, an admin access entry for the platform's
//	              provider role when the cluster has none, the IAM OIDC
//	              provider when the cluster has none, the platform
//	              components' Helm releases and IAM roles and the
//	              platform pool: ImportInput.PlatformComponents, ...)
//	CARRIED_OVER  no spec field describes it (extra role policies, the OIDC
//	              provider, the log group, the KMS key, identity provider
//	              configs, other add-ons and pod identities, the control
//	              plane's additional security groups with their rules):
//	              imported as it is
//	NOT_IMPORTED  stays unmanaged (other node groups, EKS-managed access
//	              entries, the node group's launch template and security
//	              groups, default add-ons the cluster does not run as EKS
//	              add-ons)
//	BLOCKING      not expressible: a field EKS cannot change differs from
//	              the render, the spec is not valid, the cluster is in
//	              CONFIG_MAP authentication mode (no access entries), or a
//	              role to adopt cannot be read
//
// An adopted add-on keeps how it reaches AWS (Adoption.AddonRoles): its
// IRSA role (serviceAccountRoleArn), or the role of its service account's
// existing Pod Identity association, adopted and retained instead of the
// platform's setup role.
func PlanImport(in ImportInput) ImportPlan {
	p := &importPlanner{in: in}
	d := in.Found
	group := p.preconditions()
	if p.plan.Blocked() {
		return p.plan
	}
	zones, subnetIDs, subnetObjects := p.subnets()
	if p.plan.Blocked() {
		return p.plan
	}
	spec, err := resolveSpec(p.deriveSpec(zones), zones, true, in.PodIdentityComponents, foundIRSAAddons(d))
	if err == nil {
		err = protovalidate.Validate(&cloudv1.Cluster{Name: in.Name, Spec: spec})
	}
	if err != nil {
		p.block("Cluster", d.Name, "the cluster cannot be expressed in the contract: "+err.Error())
		return p.plan
	}
	p.plan.Spec = spec
	addonRoles := p.addonRoles(spec)
	if p.plan.Blocked() {
		return p.plan
	}
	p.plan.Adoption = crossplaneaws.Adoption{ClusterRoleName: d.Role.Name, ClusterRoleTrust: d.Role.AssumeRolePolicy,
		NodeRoleName: d.NodeRole.Name, NodeRoleTrust: d.NodeRole.AssumeRolePolicy, ExternalNames: map[string]string{},
		BootstrapAdmin: d.BootstrapAdmin, NodeGroup: nodePool(group, d.Version), AddonRoles: addonRoles,
		PlatformAdmin: p.platformAdmin()}
	base := in.Base
	base.Adoption = p.plan.Adoption
	render := RenderPlan(spec, subnetIDs, base)
	if spec.GetAws().GetIrsa() {
		render.OIDCIssuer = d.OIDCIssuer
	}
	render.SubnetObjects = subnetObjects
	// A takeover installs the platform components, Karpenter's queue, rules
	// and node role among them (the reconciler's RenderPlan), unless it is
	// taken over with skip_platform_components: the plan announces them.
	render.Karpenter = true
	p.adopt(render, group)
	p.platformComponents()
	p.carryOver(render)
	p.leftAlone(group)
	p.defaultAddonsLeftAlone()
	return p.plan
}

// foundIRSAAddons are the add-ons the cluster runs on an IRSA role
// (serviceAccountRoleArn): adopted, they keep it (addonRoles) and need no
// Pod Identity agent.
func foundIRSAAddons(d *awscloud.Cluster) []string {
	var out []string
	for _, a := range d.Addons {
		if a.ServiceAccountRoleARN != "" {
			out = append(out, a.Name)
		}
	}
	return out
}

type importPlanner struct {
	in   ImportInput
	plan ImportPlan
	// addonRolesByObject are the roles adopted add-ons keep, by role object
	// name; notes say more on an adopted object's plan line, by object name.
	addonRolesByObject map[string]awscloud.Role
	notes              map[string]string
}

// note adds detail to the plan line of the object named name.
func (p *importPlanner) note(name, detail string) {
	if p.notes == nil {
		p.notes = map[string]string{}
	}
	p.notes[name] = detail
}

// addonRoles are what the spec's add-ons keep of how they reach AWS
// (Adoption.AddonRoles; nil when none keeps anything): an add-on on IRSA
// its serviceAccountRoleArn, one whose setup's service account has a Pod
// Identity association with a role that role. A role that cannot be read
// blocks: adopting it blind would rewrite its trust.
func (p *importPlanner) addonRoles(spec *cloudv1.ClusterSpec) map[string]crossplaneaws.AddonRole {
	d := p.in.Found
	out := map[string]crossplaneaws.AddonRole{}
	for _, a := range spec.GetAws().GetAddons() {
		namespace, serviceAccount, roleObject, ok := crossplaneaws.AddonServiceAccount(p.in.Base.Prefix, a.GetName())
		if !ok {
			continue
		}
		addonObject := p.in.Base.Prefix + "-addon-" + a.GetName()
		if i := slices.IndexFunc(d.Addons, func(f awscloud.Addon) bool { return f.Name == a.GetName() }); i >= 0 && d.Addons[i].ServiceAccountRoleARN != "" {
			arn := d.Addons[i].ServiceAccountRoleARN
			out[a.GetName()] = crossplaneaws.AddonRole{ServiceAccountRoleARN: arn}
			p.note(addonObject, "keeps its IRSA role "+arn+" (serviceAccountRoleArn): no Pod Identity association is added for it")
			continue
		}
		i := slices.IndexFunc(d.PodIdentityAssociations, func(pi awscloud.PodIdentityAssociation) bool {
			return pi.Namespace == namespace && pi.ServiceAccount == serviceAccount
		})
		if i < 0 || d.PodIdentityAssociations[i].RoleARN == "" {
			continue
		}
		assoc := d.PodIdentityAssociations[i]
		if assoc.RoleUnreadable != "" || assoc.Role.Name == "" {
			p.block("Role", assoc.RoleARN, fmt.Sprintf("the role of %s's pod identity association (%s/%s) cannot be read: %s",
				a.GetName(), namespace, serviceAccount, assoc.RoleUnreadable))
			continue
		}
		out[a.GetName()] = crossplaneaws.AddonRole{RoleName: assoc.Role.Name, RoleTrust: assoc.Role.AssumeRolePolicy}
		if p.addonRolesByObject == nil {
			p.addonRolesByObject = map[string]awscloud.Role{}
		}
		p.addonRolesByObject[roleObject] = assoc.Role
		p.note(roleObject, fmt.Sprintf("the role of %s's existing Pod Identity association: the existing role is kept (its trust and policies as they are, none of the platform's added) and stays when the cluster is deleted", a.GetName()))
		p.note(strings.TrimSuffix(roleObject, "-role")+"-identity", "keeps its existing role "+assoc.Role.Name)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// platformAdmin is the principal that gets an admin access entry at the
// takeover (Adoption.PlatformAdmin): the platform's provider role, unless
// the cluster has an entry for it (adopted with the others) or none is
// known.
func (p *importPlanner) platformAdmin() string {
	principal := p.in.PlatformPrincipal
	if principal == "" || slices.ContainsFunc(p.in.Found.AccessEntries, func(e awscloud.AccessEntry) bool { return e.PrincipalARN == principal }) {
		return ""
	}
	return principal
}

func (p *importPlanner) line(apiVersion, kind, name, externalName, specPath string, d cloudv1.Disposition, detail string) {
	p.plan.Lines = append(p.plan.Lines, &cloudv1.ImportedResource{ApiVersion: apiVersion, Kind: kind, Name: name,
		ExternalName: externalName, SpecPath: specPath, Disposition: d, Detail: detail})
}

func (p *importPlanner) block(kind, externalName, detail string) {
	p.line(EKSAPIVersion, kind, "", externalName, "", cloudv1.Disposition_DISPOSITION_BLOCKING, detail)
}

// TransientStatus reports whether an EKS cluster status is one the cluster
// leaves by itself (CREATING, UPDATING, ...): an import looked at it again
// later rather than blocking. ACTIVE needs no wait, and FAILED and
// DELETING are final: the plan blocks those.
func TransientStatus(status string) bool {
	switch status {
	case "", crossplaneaws.EKSActive, "FAILED", "DELETING":
		return false
	}
	return true
}

// authModeConfigMap is the EKS authentication mode without access entries.
const authModeConfigMap = "CONFIG_MAP"

// preconditions checks what must hold before anything is derived and
// returns the default node group.
func (p *importPlanner) preconditions() awscloud.NodeGroup {
	d := p.in.Found
	if d.Status != crossplaneaws.EKSActive {
		p.block("Cluster", d.Name, fmt.Sprintf("the EKS cluster is %s; it must be ACTIVE", d.Status))
	}
	if d.AuthenticationMode == authModeConfigMap {
		p.block("Cluster", d.Name, "authentication mode CONFIG_MAP: EKS refuses access entries on such a cluster, and the platform needs them "+
			"(its own admin access, Karpenter's nodes, the live reader); switch the cluster to API_AND_CONFIG_MAP "+
			"(aws eks update-cluster-config --name "+d.Name+" --access-config authenticationMode=API_AND_CONFIG_MAP), then import it again")
	}
	if d.IPFamily != "" && d.IPFamily != "ipv4" {
		p.block("Cluster", d.Name, "IP family "+d.IPFamily+": only IPv4 clusters are supported")
	}
	if d.Role.Unreadable != "" {
		p.block("Role", d.Role.ARN, "the cluster's role cannot be read: "+d.Role.Unreadable)
	}
	i := slices.IndexFunc(d.NodeGroups, func(g awscloud.NodeGroup) bool { return g.Name == p.in.NodeGroup })
	if i < 0 {
		p.block("NodeGroup", p.in.NodeGroup, fmt.Sprintf("the cluster has no node group %q to adopt as the default node pool", p.in.NodeGroup))
		return awscloud.NodeGroup{}
	}
	if d.NodeRole.Unreadable != "" {
		p.block("Role", d.NodeRole.ARN, "the node group's role cannot be read: "+d.NodeRole.Unreadable)
	}
	if g := d.NodeGroups[i]; !slices.Contains(importableAMITypes, g.AMIType) {
		p.block("NodeGroup", g.Name, fmt.Sprintf("AMI type %s is not one a new EKS node group can use (end of support)", g.AMIType))
	}
	return d.NodeGroups[i]
}

// subnets maps the cluster's subnets onto the network: its zones, and the
// network's private subnets in them (what a cluster of the network
// renders).
func (p *importPlanner) subnets() (zones, ids, objects []string) {
	byID := map[string]PrivateSubnet{}
	for _, s := range p.in.Subnets {
		byID[s.ID] = s
	}
	for _, id := range p.in.Found.SubnetIDs {
		s, ok := byID[id]
		if !ok {
			p.line("ec2.aws.m.upbound.io/v1beta1", "Subnet", "", id, "spec.network.network_id", cloudv1.Disposition_DISPOSITION_BLOCKING,
				fmt.Sprintf("the cluster's subnet %s is not a private subnet of network %s; import the cluster's network first", id, p.in.NetworkID))
			continue
		}
		if !slices.Contains(zones, s.Zone) {
			zones = append(zones, s.Zone)
		}
	}
	if p.plan.Blocked() {
		return nil, nil, nil
	}
	sort.Strings(zones)
	zones, ids, err := ChooseSubnets(p.in.Subnets, zones)
	if err != nil {
		p.block("Cluster", p.in.Found.Name, err.Error())
		return nil, nil, nil
	}
	return zones, ids, SubnetObjectNames(p.in.Subnets, ids)
}

// enumFor is the enum value whose provider-side spelling (its
// cloud.v1.crossplane option) is name.
func enumFor[E interface {
	~int32
	protoreflect.Enum
}](name string) (E, bool) {
	var zero E
	values := zero.Descriptor().Values()
	for i := range values.Len() {
		v := E(values.Get(i).Number())
		if name != "" && CrossplaneName(v, "") == name {
			return v, true
		}
	}
	return zero, false
}

// deriveSpec is the spec that says what the cluster is.
func (p *importPlanner) deriveSpec(zones []string) *cloudv1.ClusterSpec {
	d := p.in.Found
	access := &cloudv1.EndpointAccess{}
	if !d.EndpointPrivateAccess {
		access.EndpointPrivateAccess = ptr.To(false)
	}
	if d.EndpointPublicAccess {
		access.PublicAccessCidrs = d.PublicAccessCIDRs
	} else {
		access.EndpointPublicAccess = ptr.To(false)
	}
	controlPlane := &cloudv1.ControlPlaneSpec{KubernetesVersion: d.Version, EndpointAccess: access}
	if d.EncryptionKeyARN != "" {
		controlPlane.SecretsEncryption = &cloudv1.SecretsEncryption{KmsKeyArn: d.EncryptionKeyARN}
	}
	aws := &cloudv1.AwsClusterSpec{AccessConfig: &cloudv1.AwsAccessConfig{}, AdditionalSecurityGroupIds: d.SecurityGroupIDs}
	// No IAM OIDC provider for the cluster's issuer: the takeover creates
	// one (the platform's), so IRSA roles can be assumed. One it has is
	// carried over; providers that could not be listed create nothing.
	if d.OIDCIssuer != "" && d.OIDCProviderARN == "" && d.OIDCProviderUnreadable == "" {
		aws.Irsa = ptr.To(true)
	}
	aws.AccessConfig.AuthenticationMode, _ = enumFor[cloudv1.AwsAuthenticationMode](d.AuthenticationMode)
	if st, ok := enumFor[cloudv1.AwsSupportType](d.SupportType); ok {
		aws.UpgradePolicy = &cloudv1.AwsUpgradePolicy{SupportType: st}
	}
	for _, t := range d.LogTypes {
		if lt, ok := enumFor[cloudv1.AwsClusterLogType](t); ok {
			aws.EnabledClusterLogTypes = append(aws.EnabledClusterLogTypes, lt)
		}
	}
	for _, a := range d.Addons {
		if slices.Contains(specAddons, a.Name) {
			aws.Addons = append(aws.Addons, &cloudv1.AwsAddon{Name: a.Name, Version: a.Version, ConfigurationValues: a.ConfigurationValues})
		}
	}
	spec := &cloudv1.ClusterSpec{Region: p.in.Region, ControlPlane: controlPlane,
		Network:  &cloudv1.ClusterNetwork{NetworkId: p.in.NetworkID, ZoneIds: zones, ServiceCidr: d.ServiceCIDR},
		Provider: &cloudv1.ClusterSpec_Aws{Aws: aws}}
	for _, e := range d.AccessEntries {
		if p.eksManaged(e) {
			continue
		}
		entry := &cloudv1.AccessEntry{PrincipalArn: e.PrincipalARN}
		entry.Type, _ = enumFor[cloudv1.AccessEntryType](e.Type)
		for _, policy := range e.Policies {
			scope, _ := enumFor[cloudv1.AccessPolicyScope](policy.Scope)
			entry.Policies = append(entry.Policies, &cloudv1.AccessPolicy{PolicyArn: policy.PolicyARN, Scope: scope, Namespaces: policy.Namespaces})
		}
		if spec.Access == nil {
			spec.Access = &cloudv1.AccessSpec{}
		}
		spec.Access.AccessEntries = append(spec.Access.AccessEntries, entry)
	}
	return spec
}

// importableAMITypes are the EKS AMI types a new managed node group can
// still use (no end-of-support AL2): an adopted group on another cannot be
// rendered as the platform renders node groups.
var importableAMITypes = []string{
	"AL2023_x86_64_STANDARD", "AL2023_ARM_64_STANDARD", "AL2023_x86_64_NVIDIA", "AL2023_x86_64_NEURON", "AL2023_ARM_64_NVIDIA",
	"BOTTLEROCKET_x86_64", "BOTTLEROCKET_ARM_64", "BOTTLEROCKET_x86_64_NVIDIA", "BOTTLEROCKET_ARM_64_NVIDIA",
	"BOTTLEROCKET_x86_64_FIPS", "BOTTLEROCKET_ARM_64_FIPS", "BOTTLEROCKET_x86_64_NVIDIA_FIPS", "BOTTLEROCKET_ARM_64_NVIDIA_FIPS",
	"WINDOWS_CORE_2019_x86_64", "WINDOWS_FULL_2019_x86_64", "WINDOWS_CORE_2022_x86_64", "WINDOWS_FULL_2022_x86_64",
	"WINDOWS_CORE_2025_x86_64", "WINDOWS_FULL_2025_x86_64", "CUSTOM",
}

// nodePool is the adopted node group's settings as found (EKS
// spellings): what the imported cluster's node group is rendered from, kept
// with its adoption. The platform never changes them. With a launch
// template the disk is the template's. Its Kubernetes version is kept
// under the control plane's (controlPlane) until an upgrade moves the
// control plane on (NodePoolPlan.Version).
func nodePool(g awscloud.NodeGroup, controlPlane string) *crossplaneaws.NodePoolPlan {
	pool := &crossplaneaws.NodePoolPlan{InstanceTypes: slices.Clone(g.InstanceTypes), CapacityType: g.CapacityType,
		AMIType: g.AMIType, Labels: maps.Clone(g.Labels), MinSize: g.MinSize, MaxSize: g.MaxSize, Desired: g.DesiredSize,
		Version: g.Version, ControlPlaneVersion: controlPlane}
	if g.LaunchTemplateID != "" {
		pool.LaunchTemplate = &crossplaneaws.LaunchTemplatePlan{ID: g.LaunchTemplateID, Version: g.LaunchTemplateVersion}
	} else {
		pool.DiskSizeGB = g.DiskSizeGB
	}
	for _, t := range g.Taints {
		pool.Taints = append(pool.Taints, crossplaneaws.TaintPlan{Key: t.Key, Value: t.Value, Effect: t.Effect})
	}
	return pool
}

// eksManaged reports whether EKS itself owns an access entry: the entries
// of managed node groups' roles and of service-linked roles.
func (p *importPlanner) eksManaged(e awscloud.AccessEntry) bool {
	return strings.Contains(e.PrincipalARN, ":role/aws-service-role/") ||
		slices.ContainsFunc(p.in.Found.NodeGroups, func(g awscloud.NodeGroup) bool { return g.NodeRoleARN == e.PrincipalARN })
}

// identities are the cloud identities the rendered objects adopt.
func (p *importPlanner) identities(prefix string, g awscloud.NodeGroup) crossplaneaws.ClusterIdentities {
	d := p.in.Found
	ids := crossplaneaws.ClusterIdentities{ClusterName: d.Name, NodeGroupName: g.Name,
		RoleNames:        map[string]string{prefix + "-cluster-role": d.Role.Name, prefix + "-node-role": d.NodeRole.Name},
		AttachedPolicies: map[string][]string{d.Role.Name: d.Role.PolicyARNs, d.NodeRole.Name: d.NodeRole.PolicyARNs},
		AccessEntries:    map[string][]crossplaneaws.AccessPolicyPlan{}, PodIdentities: map[string]string{}}
	for _, a := range d.Addons {
		ids.Addons = append(ids.Addons, a.Name)
	}
	for _, e := range d.AccessEntries {
		policies := []crossplaneaws.AccessPolicyPlan{}
		for _, policy := range e.Policies {
			policies = append(policies, crossplaneaws.AccessPolicyPlan{PolicyARN: policy.PolicyARN, Scope: policy.Scope, Namespaces: policy.Namespaces})
		}
		ids.AccessEntries[e.PrincipalARN] = policies
	}
	for _, a := range d.PodIdentityAssociations {
		ids.PodIdentities[a.Namespace+"/"+a.ServiceAccount] = a.ID
	}
	for object, role := range p.addonRolesByObject {
		ids.RoleNames[object] = role.Name
	}
	return ids
}

// adopt renders the cluster and lets each object adopt its cloud resource:
// MATCHES or WILL_UPDATE (BLOCKING for a field EKS cannot change), and
// WILL_CREATE for what the cloud does not have. Usages are not listed:
// they only order deletions.
func (p *importPlanner) adopt(render crossplaneaws.ClusterPlan, g awscloud.NodeGroup) {
	ids := p.identities(render.Prefix, g)
	p.plan.PodIdentities = map[string]string{}
	// Rendered twice: the external names found in the first pass are part
	// of the second render, as of every later one.
	for _, obj := range crossplaneaws.ClusterResources(render) {
		if name, ok := crossplaneaws.Adopt(obj, ids); ok {
			if _, provider := obj.(*awseks.PodIdentityAssociation); provider {
				p.plan.PodIdentities[obj.GetName()] = name
				continue
			}
			p.plan.Adoption.ExternalNames[obj.GetName()] = name
		}
	}
	render.Adoption = p.plan.Adoption
	for _, obj := range crossplaneaws.ClusterResources(render) {
		u, err := kube.ApplyObject(obj, p.in.Scheme)
		if err != nil || u.GetKind() == "Usage" {
			continue
		}
		name, exists := crossplaneaws.Adopt(obj, ids)
		if !exists {
			p.line(u.GetAPIVersion(), u.GetKind(), u.GetName(), "", "", cloudv1.Disposition_DISPOSITION_WILL_CREATE, p.createDetail(u))
			continue
		}
		p.plan.Objects = append(p.plan.Objects, obj)
		disposition, detail := p.compare(u, g)
		if note := p.notes[u.GetName()]; note != "" && disposition != cloudv1.Disposition_DISPOSITION_BLOCKING {
			detail = strings.TrimPrefix(detail+"; "+note, "; ")
		}
		p.line(u.GetAPIVersion(), u.GetKind(), u.GetName(), name, "", disposition, detail)
	}
}

// createDetail says why the takeover creates rendered: the Pod Identity
// agent says what needs it, the platform's access entry and the IAM OIDC
// provider why the cluster needs them.
func (p *importPlanner) createDetail(rendered *unstructured.Unstructured) string {
	const added = "the platform adds it at the takeover"
	prefix := p.in.Base.Prefix
	switch {
	case rendered.GetName() == prefix+"-"+crossplaneaws.PlatformAdminSuffix || rendered.GetName() == prefix+"-"+crossplaneaws.PlatformAdminSuffix+"-policy":
		return "the platform's provider role " + p.plan.Adoption.PlatformAdmin + " has no access entry on the cluster: without one the platform " +
			"cannot reach the Kubernetes API (kubeconfig, Helm, the platform pool, live reads); " + added + " with cluster-admin"
	case rendered.GetKind() == "OpenIDConnectProvider":
		return "the cluster has no IAM OIDC provider for its issuer: " + added + ", so IRSA roles (the platform components') can be assumed"
	case rendered.GetKind() != "Addon":
		return added
	}
	name, _, _ := unstructured.NestedString(rendered.Object, "spec", "forProvider", "addonName")
	if name != crossplaneaws.PodIdentityAgent {
		return added
	}
	users := PodIdentityUsersAdopted(p.plan.Spec.GetAws().GetAddons(), p.in.PodIdentityComponents, IRSAAddons(p.plan.Adoption.AddonRoles))
	if reason := PodIdentityAgentReason(users); reason != "" {
		return reason + ": " + added + "; without it the pod identity associations give the pods no credentials"
	}
	return added
}

// compare tells what the takeover changes on an adopted object: the
// rendered forProvider against what the cloud has.
func (p *importPlanner) compare(rendered *unstructured.Unstructured, g awscloud.NodeGroup) (cloudv1.Disposition, string) {
	actual := p.actual(rendered, g)
	if actual == nil {
		return cloudv1.Disposition_DISPOSITION_MATCHES, ""
	}
	forProvider, _, _ := unstructured.NestedMap(rendered.Object, "spec", "forProvider")
	want := crossplaneaws.FlattenFields(forProvider)
	paths := make([]string, 0, len(want))
	for path := range want {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	var changes, refused []string
	tags := 0
	for _, path := range paths {
		have, known := actual[path]
		before, after := crossplaneaws.FieldString(have), crossplaneaws.FieldString(want[path])
		switch {
		case strings.HasPrefix(path, "tags."):
			if before != after {
				tags++
			}
		case !known || before == after:
		default:
			change := fmt.Sprintf("%s: %s -> %s", path, before, after)
			if class, ok := crossplaneaws.ClassifyField(rendered.GetKind(), path); !ok || class == crossplaneaws.ChangeImmutable || class == crossplaneaws.ChangeAddOnly {
				refused = append(refused, change)
			} else {
				changes = append(changes, change)
			}
		}
	}
	if tags > 0 {
		changes = append(changes, fmt.Sprintf("adds %d tags (the platform's and the cluster's labels); existing tags are kept", tags))
	}
	if rendered.GetKind() == "Addon" {
		// Not readable from EKS, so always said: the platform's add-ons
		// resolve conflicts by overwriting.
		changes = append(changes, "managed with conflict resolution OVERWRITE from now on: add-on settings changed by hand in the cluster are reset when the add-on is next updated")
	}
	switch {
	case len(refused) > 0:
		return cloudv1.Disposition_DISPOSITION_BLOCKING, "EKS cannot change " + strings.Join(refused, "; ")
	case len(changes) > 0:
		return cloudv1.Disposition_DISPOSITION_WILL_UPDATE, strings.Join(changes, "; ")
	default:
		return cloudv1.Disposition_DISPOSITION_MATCHES, ""
	}
}

// actual is what the cloud has for an adopted object, by forProvider path;
// nil for kinds that are not compared (their render has nothing the import
// could differ in).
func (p *importPlanner) actual(rendered *unstructured.Unstructured, g awscloud.NodeGroup) map[string]any {
	d := p.in.Found
	out := map[string]any{}
	tags := func(m map[string]string) {
		for k, v := range m {
			out["tags."+k] = v
		}
	}
	switch rendered.GetKind() {
	case "Cluster":
		out["version"] = d.Version
		out["vpcConfig.subnetIds"] = list(d.SubnetIDs)
		out["vpcConfig.endpointPrivateAccess"], out["vpcConfig.endpointPublicAccess"] = d.EndpointPrivateAccess, d.EndpointPublicAccess
		out["vpcConfig.publicAccessCidrs"] = list(d.PublicAccessCIDRs)
		out["vpcConfig.securityGroupIds"] = list(d.SecurityGroupIDs)
		out["accessConfig.authenticationMode"] = d.AuthenticationMode
		if d.BootstrapAdmin != nil {
			out["accessConfig.bootstrapClusterCreatorAdminPermissions"] = *d.BootstrapAdmin
		}
		out["enabledClusterLogTypes"] = list(d.LogTypes)
		out["upgradePolicy.supportType"] = d.SupportType
		out["kubernetesNetworkConfig.serviceIpv4Cidr"] = d.ServiceCIDR
		out["encryptionConfig.provider.keyArn"] = d.EncryptionKeyARN
		tags(d.Tags)
	case "NodeGroup":
		out["version"] = g.Version
		out["subnetIds"], out["instanceTypes"] = list(g.SubnetIDs), list(g.InstanceTypes)
		out["capacityType"], out["amiType"] = g.CapacityType, g.AMIType
		out["diskSize"] = g.DiskSizeGB
		out["scalingConfig.minSize"], out["scalingConfig.maxSize"] = g.MinSize, g.MaxSize
		out["launchTemplate.id"], out["launchTemplate.name"], out["launchTemplate.version"] = g.LaunchTemplateID, g.LaunchTemplateName, g.LaunchTemplateVersion
		for k, v := range g.Labels {
			out["labels."+k] = v
		}
		taints := make([]any, 0, len(g.Taints))
		for _, t := range g.Taints {
			taints = append(taints, map[string]any{"key": t.Key, "value": t.Value, "effect": t.Effect})
		}
		out["taint"] = taints
		tags(g.Tags)
	case "Addon":
		name, _, _ := unstructured.NestedString(rendered.Object, "spec", "forProvider", "addonName")
		for _, a := range d.Addons {
			if a.Name == name {
				out["addonVersion"] = a.Version
				if a.ConfigurationValues != "" {
					out["configurationValues"] = a.ConfigurationValues
				}
				if a.ServiceAccountRoleARN != "" {
					out["serviceAccountRoleArn"] = a.ServiceAccountRoleARN
				}
				tags(a.Tags)
			}
		}
	case "Role":
		external := rendered.GetAnnotations()[crossplaneaws.ExternalNameAnnotation]
		for _, role := range []awscloud.ClusterRole{d.Role, d.NodeRole} {
			if role.Name != "" && role.Name == external {
				tags(role.Tags)
			}
		}
		if role, ok := p.addonRolesByObject[rendered.GetName()]; ok {
			tags(role.Tags)
		}
	case "AccessEntry":
		principal, _, _ := unstructured.NestedString(rendered.Object, "spec", "forProvider", "principalArn")
		for _, e := range d.AccessEntries {
			if e.PrincipalARN == principal {
				tags(e.Tags)
			}
		}
	case "PodIdentityAssociation":
		// Its tags are not looked up: the ones rendered count as added.
	default:
		return nil
	}
	return out
}

func list(in []string) []any {
	out := make([]any, 0, len(in))
	for _, s := range in {
		out = append(out, s)
	}
	return out
}

// carryOver imports what no spec field describes, as it is.
func (p *importPlanner) carryOver(render crossplaneaws.ClusterPlan) {
	d := p.in.Found
	c := crossplaneaws.CarriedOverResources{OIDCProviderARN: d.OIDCProviderARN, OIDCIssuer: d.OIDCIssuer, EncryptionKeyARN: d.EncryptionKeyARN,
		RoleNames:     map[string]string{"cluster-role": d.Role.Name, "node-role": d.NodeRole.Name},
		ExtraPolicies: map[string][]string{"cluster-role": d.Role.PolicyARNs, "node-role": d.NodeRole.PolicyARNs}}
	if d.LogGroup != nil {
		c.LogGroupName, c.LogGroupRetentionDays = d.LogGroup.Name, d.LogGroup.RetentionDays
	}
	rendered := crossplaneaws.ClusterResources(render)
	// Policies and pod identities the render has are not carried over.
	identities := map[string]bool{}
	for _, obj := range rendered {
		switch o := obj.(type) {
		case *awsiam.RolePolicyAttachment:
			if ref := o.Spec.ForProvider.RoleRef; ref != nil && o.Spec.ForProvider.PolicyArn != nil {
				role := strings.TrimPrefix(ref.Name, render.Prefix+"-")
				c.ExtraPolicies[role] = slices.DeleteFunc(slices.Clone(c.ExtraPolicies[role]), func(arn string) bool { return arn == *o.Spec.ForProvider.PolicyArn })
			}
		case *awseks.PodIdentityAssociation:
			identities[ptr.Deref(o.Spec.ForProvider.Namespace, "")+"/"+ptr.Deref(o.Spec.ForProvider.ServiceAccount, "")] = true
		}
	}
	for _, a := range d.PodIdentityAssociations {
		if !identities[a.Namespace+"/"+a.ServiceAccount] {
			c.PodIdentities = append(c.PodIdentities, crossplaneaws.PodIdentityPlan{ID: a.ID, Namespace: a.Namespace, ServiceAccount: a.ServiceAccount})
		}
	}
	for _, a := range d.Addons {
		if !slices.Contains(specAddons, a.Name) {
			c.Addons = append(c.Addons, crossplaneaws.AddonPlan{Name: a.Name, Version: a.Version, ConfigurationValues: a.ConfigurationValues})
		}
	}
	for _, idp := range d.IdentityProviderConfigs {
		c.IdentityProviders = append(c.IdentityProviders, crossplaneaws.IdentityProviderPlan{Name: idp.Name, IssuerURL: idp.IssuerURL,
			ClientID: idp.ClientID, GroupsClaim: idp.GroupsClaim, GroupsPrefix: idp.GroupsPrefix, UsernameClaim: idp.UsernameClaim,
			UsernamePrefix: idp.UsernamePrefix, RequiredClaims: idp.RequiredClaims})
	}
	for _, g := range d.SecurityGroups {
		if g.Unreadable != "" {
			continue // listed NOT_IMPORTED (leftAlone)
		}
		sg := crossplaneaws.SecurityGroupPlan{ID: g.ID, Name: g.Name, Description: g.Description, VPCID: g.VPCID, Tags: g.Tags, Shared: g.Shared}
		for _, r := range g.Rules {
			sg.Rules = append(sg.Rules, crossplaneaws.SecurityGroupRulePlan{ID: r.ID, Egress: r.Egress, Protocol: r.Protocol,
				FromPort: r.FromPort, ToPort: r.ToPort, CIDRIPv4: r.CIDRIPv4, CIDRIPv6: r.CIDRIPv6, PrefixListID: r.PrefixListID,
				ReferencedGroupID: r.ReferencedGroupID, Description: r.Description, Tags: r.Tags})
		}
		c.SecurityGroups = append(c.SecurityGroups, sg)
	}
	for _, obj := range crossplaneaws.CarriedOver(render, c) {
		u, err := kube.ApplyObject(obj, p.in.Scheme)
		if err != nil {
			continue
		}
		detail := ""
		switch {
		case u.GetKind() == "Group":
			detail = "owned without Delete: it holds the control plane's audit logs, so it is kept when the cluster is deleted"
		case obj.GetAnnotations()[crossplaneaws.RetainAnnotation] == "true":
			detail = "owned without Delete: something else uses it too, or the platform cannot tell, so it stays when the cluster is deleted"
		}
		p.plan.Objects = append(p.plan.Objects, obj)
		p.line(u.GetAPIVersion(), u.GetKind(), u.GetName(), obj.GetAnnotations()[crossplaneaws.ExternalNameAnnotation], "",
			cloudv1.Disposition_DISPOSITION_CARRIED_OVER, detail)
	}
}

// leftAlone lists what stays unmanaged.
func (p *importPlanner) leftAlone(g awscloud.NodeGroup) {
	d := p.in.Found
	for _, other := range d.NodeGroups {
		if other.Name != g.Name {
			p.line(EKSAPIVersion, "NodeGroup", "", other.Name, "", cloudv1.Disposition_DISPOSITION_NOT_IMPORTED,
				"only the default node group is imported: this one stays unmanaged and blocks deleting the cluster until it is removed")
		}
	}
	for _, e := range d.AccessEntries {
		if p.eksManaged(e) {
			p.line(EKSAPIVersion, "AccessEntry", "", d.Name+":"+e.PrincipalARN, "", cloudv1.Disposition_DISPOSITION_NOT_IMPORTED,
				"EKS manages the access entries of node group roles and service-linked roles")
		}
	}
	for _, sg := range d.SecurityGroups {
		if sg.Unreadable != "" {
			p.line("ec2.aws.m.upbound.io/v1beta1", "SecurityGroup", "", sg.ID, "spec.aws.additional_security_group_ids",
				cloudv1.Disposition_DISPOSITION_NOT_IMPORTED, "the cluster uses it, but "+sg.Unreadable)
		}
	}
	if g.LaunchTemplateID != "" {
		p.line("ec2.aws.m.upbound.io/v1beta1", "LaunchTemplate", "", g.LaunchTemplateID, "",
			cloudv1.Disposition_DISPOSITION_NOT_IMPORTED, "the node group's launch template stays with its owner; the node group refers to it by ID and version")
	}
}

// defaultAddonsLeftAlone lists the default add-ons the cluster does not
// run as EKS add-ons: an import does not create them (the cluster may run
// them self-managed, or another CNI), and the tenant adds one through
// spec.aws.addons when it wants it managed. The spec has one only when
// something pulled it in (the Pod Identity agent): that one is created
// (adopt).
func (p *importPlanner) defaultAddonsLeftAlone() {
	d := p.in.Found
	for _, name := range crossplaneaws.DefaultAddons {
		if slices.ContainsFunc(d.Addons, func(a awscloud.Addon) bool { return a.Name == name }) ||
			hasAddon(p.plan.Spec.GetAws().GetAddons(), name) {
			continue
		}
		p.line(EKSAPIVersion, "Addon", "", d.Name+":"+name, "spec.aws.addons", cloudv1.Disposition_DISPOSITION_NOT_IMPORTED,
			"the cluster does not run it as an EKS add-on: it stays as it is (self-managed or absent); add it to spec.aws.addons to have the platform manage it")
	}
}
