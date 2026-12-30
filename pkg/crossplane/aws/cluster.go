package aws

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	xpv2 "github.com/crossplane/crossplane/apis/v2/core/v2"
	awscwl "github.com/upbound/provider-aws/v2/apis/namespaced/cloudwatchlogs/v1beta1"
	awsec2 "github.com/upbound/provider-aws/v2/apis/namespaced/ec2/v1beta1"
	awseks "github.com/upbound/provider-aws/v2/apis/namespaced/eks/v1beta1"
	awsiam "github.com/upbound/provider-aws/v2/apis/namespaced/iam/v1beta1"
	awskms "github.com/upbound/provider-aws/v2/apis/namespaced/kms/v1beta1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/yindia/cluster-vending/pkg/crossplane"
)

// Tags the platform puts on a cluster's AWS resources.
const (
	TagCluster     = "cluster-vending.io/cluster"
	TagClusterName = "cluster-vending.io/cluster-name"
)

// AWS managed policies the cluster's roles use.
const (
	policyEKSCluster = "arn:aws:iam::aws:policy/AmazonEKSClusterPolicy"
	policyWorkerNode = "arn:aws:iam::aws:policy/AmazonEKSWorkerNodePolicy"
	policyCNI        = "arn:aws:iam::aws:policy/AmazonEKS_CNI_Policy"
	policyECRRead    = "arn:aws:iam::aws:policy/AmazonEC2ContainerRegistryReadOnly"
	policyAdmin      = "arn:aws:eks::aws:cluster-access-policy/AmazonEKSClusterAdminPolicy"
)

// Trust policies of the cluster's roles.
const (
	trustEKS         = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"eks.amazonaws.com"},"Action":"sts:AssumeRole"}]}`
	trustEC2         = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"ec2.amazonaws.com"},"Action":"sts:AssumeRole"}]}`
	trustPodIdentity = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"pods.eks.amazonaws.com"},"Action":["sts:AssumeRole","sts:TagSession"]}]}`
)

// ClusterPlan is a cluster resolved to concrete values: defaults applied,
// the network's subnets chosen. ClusterResources only renders it.
type ClusterPlan struct {
	Namespace, ProviderConfigName, TenantID string
	// ClusterID is the cloud.v1 Cluster.id (labels, tags). ClusterName, the
	// client's name, is the EKS cluster's name (its external name).
	// Prefix ("<name>-<hash8>") starts every Kubernetes object and IAM
	// role name: IAM names are global to the account, so the same cluster
	// name in two regions must not share roles.
	ClusterID, ClusterName, Prefix, Region string

	// KubernetesVersion is "1.x"; empty takes the EKS default.
	KubernetesVersion string
	// SubnetIDs are the network's private subnets in the cluster's zones.
	SubnetIDs []string
	// PublicAccessCIDRs is never empty (["0.0.0.0/0"] for unrestricted).
	PublicAccessCIDRs  []string
	AuthenticationMode string
	LogTypes           []string
	// SupportType is the upgrade policy ("STANDARD", "EXTENDED"); empty
	// takes the EKS default.
	SupportType string
	ServiceCIDR string
	Tags        map[string]string

	NodePool        NodePoolPlan
	AdminPrincipals []string
	// Addons are the cluster's add-ons; empty renders DefaultAddonPlans
	// (none for an imported cluster: AddonPlans).
	Addons []AddonPlan
	// NodeGroupName names the default node group object (and EKS node
	// group); empty is DefaultNodeGroupName.
	NodeGroupName string
	// NodeKubernetesVersion, when set, is the node groups' version instead
	// of KubernetesVersion: during an upgrade they follow the control
	// plane, not the target (EKS refuses nodes newer than the cluster).
	NodeKubernetesVersion string
	// NodeGroupObservedVersion is the highest version the cluster's node
	// groups report running (status.atProvider.version), set by the
	// reconciler from what it observes; empty when none is known. The
	// default node group is never rendered below its minor
	// (NodeGroupVersion): a group upgraded outside the platform is not
	// downgraded. Not stored.
	NodeGroupObservedVersion string `json:"-"`
	// SubnetObjects are the network's Subnet objects of SubnetIDs: the
	// cluster's Usages keep them while the EKS cluster exists.
	SubnetObjects []string

	// Everything below is optional; the zero value renders what a cluster
	// rendered before these existed.

	// EndpointPrivateAccess and EndpointPublicAccess turn the API server's
	// endpoints on or off; nil is on.
	EndpointPrivateAccess, EndpointPublicAccess *bool
	// AdditionalSecurityGroupIDs are extra security groups on the control
	// plane's network interfaces.
	AdditionalSecurityGroupIDs []string
	// LogGroupRetentionDays, above 0, renders the control plane's log group
	// with that retention.
	LogGroupRetentionDays int
	// CreateEncryptionKey renders a KMS key and its alias for the secrets
	// encryption. EncryptionKeyARN is the key the EKS cluster encrypts
	// secrets with: an existing key's ARN, or the rendered key's once it
	// exists (the provider has no reference for it). Empty with
	// CreateEncryptionKey: the EKS cluster is not rendered yet (Pending).
	CreateEncryptionKey bool
	EncryptionKeyARN    string
	// ClusterHeld leaves the EKS cluster out until what must exist before
	// it does (the log group, the key).
	ClusterHeld bool
	// AccessEntries are the access entries beyond AdminPrincipals.
	AccessEntries []AccessEntryPlan
	// IdentityProvider is the OIDC identity provider the Kubernetes API
	// accepts tokens from; nil for none.
	IdentityProvider *IdentityProviderPlan
	// IRSA renders the IAM OIDC provider of the cluster's issuer, once
	// OIDCIssuer (the EKS cluster's, known when it is ACTIVE) is set.
	IRSA       bool
	OIDCIssuer string
	// Karpenter renders what a cluster with Karpenter node groups needs
	// beyond the managed node group: the node role with its EC2_LINUX
	// access entry, and the interruption queue with its EventBridge rules
	// (karpenter.go). The platform's own clusters have it; an imported one
	// does not unless the caller says so.
	Karpenter bool
	// System is the platform admin's system group (nodeGroups.system): the
	// default node group of a cluster the platform created. Not used for an
	// imported cluster's own group (Adoption.NodeGroup).
	System SystemNodeGroup
	// AccountID is the AWS account of the cluster: with it the interruption
	// queue's ARN is known up front. Without it (and without
	// KarpenterQueueARN) the queue policy and the rules' targets wait for
	// the queue to exist.
	AccountID string
	// KarpenterQueueARN is the interruption queue's ARN when AccountID is
	// not known: read from the queue once it exists (FillLive).
	KarpenterQueueARN string
	// ResultsBucket renders the bucket of the cluster's scan results
	// (results_bucket.go). It needs AccountID (the bucket's name) and is
	// never rendered for an imported cluster (HasResultsBucket).
	ResultsBucket bool
	// LiveProviderConfigName and LiveReaderRoleARN render the live reader's
	// identity (live.go): the account's reader-role ProviderConfig and the
	// role's ARN. Empty: no live identity.
	LiveProviderConfigName, LiveReaderRoleARN string
	// Adoption is what an imported cluster keeps of its IAM roles; zero for
	// a cluster the platform created.
	Adoption
}

// Adoption is what an imported cluster keeps of the resources it was
// imported from that its spec cannot say. Stored with the cluster.
type Adoption struct {
	// ClusterRoleName and NodeRoleName are the IAM names of the cluster and
	// node roles (their external names); empty is the object's name,
	// "<prefix>-cluster-role" and "<prefix>-node-role".
	ClusterRoleName string `json:"clusterRoleName,omitempty"`
	NodeRoleName    string `json:"nodeRoleName,omitempty"`
	// ClusterRoleTrust and NodeRoleTrust are the roles' trust policies;
	// empty is the platform's (EKS, EC2).
	ClusterRoleTrust string `json:"clusterRoleTrust,omitempty"`
	NodeRoleTrust    string `json:"nodeRoleTrust,omitempty"`
	// ExternalNames are the external names of the rendered objects that
	// adopted an existing cloud resource, by object name: the node group's
	// name, "<cluster>:<add-on>", ... Rendered with every apply, or the
	// object would lose its cloud resource.
	ExternalNames map[string]string `json:"externalNames,omitempty"`
	// NodeGroup is the adopted default node group's settings as the import
	// found them: an imported cluster's node group is rendered from them
	// (read-only: no API field changes them). Nil for a cluster the
	// platform created.
	NodeGroup *NodePoolPlan `json:"nodeGroup,omitempty"`
	// BootstrapAdmin is the EKS cluster's
	// accessConfig.bootstrapClusterCreatorAdminPermissions as it was
	// created (EKS cannot change it); nil is true, what the platform
	// creates clusters with.
	BootstrapAdmin *bool `json:"bootstrapAdmin,omitempty"`
	// AddonRoles are the IAM roles adopted add-ons already reach AWS with,
	// by add-on name: they keep them instead of the platform's setup role
	// (AddonRole).
	AddonRoles map[string]AddonRole `json:"addonRoles,omitempty"`
	// PlatformAdmin is the platform's provider role (the account's tenant
	// role) when the imported cluster had no access entry for it: the
	// cluster gets an admin access entry for it,
	// "<prefix>-platform-admin", so the platform can reach the Kubernetes
	// API (kubeconfig, Helm, the platform pool, live reads). Empty when the
	// cluster had one (adopted with the other entries) and for a cluster
	// the platform created (its creator is admin).
	PlatformAdmin string `json:"platformAdmin,omitempty"`
}

// AddonRole is how an adopted add-on reaches AWS today, kept by the
// takeover: through IRSA (ServiceAccountRoleARN, the add-on's
// serviceAccountRoleArn; then it gets no Pod Identity setup), or through
// the existing Pod Identity association of its setup's service account
// (RoleName, RoleTrust: the role is adopted under its name, retained and
// with its trust as found, and gets none of the platform's policies).
type AddonRole struct {
	ServiceAccountRoleARN string `json:"serviceAccountRoleArn,omitempty"`
	RoleName              string `json:"roleName,omitempty"`
	RoleTrust             string `json:"roleTrust,omitempty"`
}

// Imported reports whether the plan is of an imported cluster: it keeps the
// IAM names or objects of the cluster it was imported from.
func (a Adoption) Imported() bool {
	return a.ClusterRoleName != "" || a.NodeRoleName != "" || len(a.ExternalNames) > 0
}

// AccessEntryPlan is one access entry with its policies.
type AccessEntryPlan struct {
	Principal string
	// Type is the EKS spelling: STANDARD, EC2_LINUX, ...
	Type     string
	Policies []AccessPolicyPlan
}

// AccessPolicyPlan associates an access policy with an entry. Scope is
// "cluster" or "namespace" (then with Namespaces).
type AccessPolicyPlan struct {
	PolicyARN, Scope string
	Namespaces       []string
}

// LaunchTemplatePlan is an imported node group's existing launch template
// (ID or Name, and Version): the platform does not change or delete it.
type LaunchTemplatePlan struct {
	ID      string `json:"id,omitempty"`
	Name    string `json:"name,omitempty"`
	Version string `json:"version,omitempty"`
}

// identity is what a node group cannot change in place about its launch
// template: which existing template.
func (l *LaunchTemplatePlan) identity() string {
	if l == nil {
		return ""
	}
	return "existing:" + l.ID + l.Name
}

// NodePoolPlan is the default node group. CapacityType and AMIType are EKS
// spellings. Stored as JSON for an imported cluster (Adoption.NodeGroup).
type NodePoolPlan struct {
	InstanceTypes []string          `json:"instanceTypes,omitempty"`
	CapacityType  string            `json:"capacityType,omitempty"`
	AMIType       string            `json:"amiType,omitempty"`
	DiskSizeGB    int               `json:"diskSizeGB,omitempty"`
	MinSize       int               `json:"minSize,omitempty"`
	MaxSize       int               `json:"maxSize,omitempty"`
	Desired       int               `json:"desired,omitempty"`
	Labels        map[string]string `json:"labels,omitempty"`
	Taints        []TaintPlan       `json:"taints,omitempty"`
	// LaunchTemplate, when set, is the node group's existing launch
	// template (an imported group's).
	LaunchTemplate *LaunchTemplatePlan `json:"launchTemplate,omitempty"`
	// Version is an adopted node group's Kubernetes version as its import
	// found it, under the control plane's ControlPlaneVersion. The group
	// keeps it while the control plane stays on that minor: a takeover
	// does not upgrade the nodes. Once an upgrade moves the control plane
	// on, the group follows it like any node group. Empty for a group the
	// platform created (and an import stored before it existed).
	Version             string `json:"version,omitempty"`
	ControlPlaneVersion string `json:"controlPlaneVersion,omitempty"`
}

// TaintPlan is a node taint; Effect is the EKS spelling (NO_SCHEDULE, ...).
type TaintPlan struct {
	Key    string `json:"key"`
	Value  string `json:"value,omitempty"`
	Effect string `json:"effect"`
}

// ClusterPrefix is "<name>-<hash8>", like NetworkPrefix.
func ClusterPrefix(tenantID, clusterID, name string) string {
	return NetworkPrefix(tenantID, clusterID, name)
}

// ClusterResources renders the plan, in creation order: what must exist
// before the EKS cluster (its log group, its encryption key), the cluster
// and node roles with their policies, the EKS cluster, the default node
// group (after its launch template), the add-ons, the EBS CSI driver's
// role and pod identity, one access entry with cluster-admin per admin
// principal, the other access entries, the OIDC identity provider of the
// Kubernetes API and the IAM OIDC provider. Objects
// that cannot be rendered yet (Pending) are left out, with the Usages that
// refer to them.
func ClusterResources(p ClusterPlan) []client.Object {
	b := clusterBuilder{p: p}
	addons := b.addons()
	out := make([]client.Object, 0, 8+len(addons)+2*len(p.AdminPrincipals))
	out = append(out, b.beforeCluster()...)
	out = append(out,
		b.roleNamed("cluster-role", orDefault(p.ClusterRoleTrust, trustEKS), p.ClusterRoleName),
		b.attachRetained("cluster-policy", "cluster-role", policyEKSCluster, p.ClusterRoleName != ""),
		b.roleNamed("node-role", orDefault(p.NodeRoleTrust, trustEC2), p.NodeRoleName),
		b.attachRetained("node-worker", "node-role", policyWorkerNode, p.NodeRoleName != ""),
		b.attachRetained("node-cni", "node-role", policyCNI, p.NodeRoleName != ""),
		b.attachRetained("node-ecr", "node-role", policyECRRead, p.NodeRoleName != ""),
		b.cluster(),
		b.nodeGroup(),
	)
	out = append(out, addons...)
	out = append(out, b.clusterAuth(), b.helmProviderConfig())
	out = append(out, b.karpenterObjects()...)
	out = append(out, b.resultsObjects()...)
	for i, principal := range p.AdminPrincipals {
		entry := fmt.Sprintf("admin-%d", i+1)
		out = append(out, b.accessEntry(entry, principal), b.accessPolicy(entry, principal))
	}
	if p.PlatformAdmin != "" {
		out = append(out, b.accessEntry(PlatformAdminSuffix, p.PlatformAdmin), b.accessPolicy(PlatformAdminSuffix, p.PlatformAdmin))
	}
	out = append(out, b.accessEntries()...)
	out = append(out, b.liveObjects()...)
	if p.IdentityProvider != nil {
		out = append(out, b.managedIdentityProvider(*p.IdentityProvider))
	}
	if p.IRSA {
		out = append(out, b.oidcProvider())
	}
	out = b.withoutPending(out)
	for _, obj := range out {
		if name, ok := p.ExternalNames[obj.GetName()]; ok {
			annotations := obj.GetAnnotations()
			if annotations == nil {
				annotations = map[string]string{}
			}
			annotations[ExternalNameAnnotation] = name
			obj.SetAnnotations(annotations)
		}
	}
	// Last: Usages refer to the objects above.
	rendered := map[string]bool{}
	for _, obj := range out {
		rendered[obj.GetName()] = true
	}
	for _, u := range Usages(p.Namespace, p.Prefix, crossplane.ClusterLabels(p.TenantID, p.ClusterID), b.usagePairs()) {
		if rendered[u.Spec.Of.ResourceRef.Name] && rendered[u.Spec.By.ResourceRef.Name] || isSubnetUsage(u) && rendered[u.Spec.By.ResourceRef.Name] {
			out = append(out, u)
		}
	}
	return out
}

// PlatformAdminSuffix names the admin access entry of the platform's
// provider role on an imported cluster that had none
// ("<prefix>-platform-admin", its policy "<prefix>-platform-admin-policy").
const PlatformAdminSuffix = "platform-admin"

type clusterBuilder struct{ p ClusterPlan }

func (b clusterBuilder) name(suffix string) string { return b.p.Prefix + "-" + suffix }

func (b clusterBuilder) meta(name string) metav1.ObjectMeta {
	return metav1.ObjectMeta{Name: name, Namespace: b.p.Namespace, Labels: crossplane.ClusterLabels(b.p.TenantID, b.p.ClusterID)}
}

func (b clusterBuilder) spec() xpv2.ManagedResourceSpec {
	return xpv2.ManagedResourceSpec{ProviderConfigReference: ProviderConfigRef(b.p.ProviderConfigName)}
}

func (b clusterBuilder) tags(name string) map[string]*string {
	out := map[string]*string{}
	for k, v := range b.p.Tags {
		out[k] = ptr.To(v)
	}
	maps.Copy(out, map[string]*string{
		TagName: ptr.To(name), TagTenant: ptr.To(b.p.TenantID),
		TagCluster: ptr.To(b.p.ClusterID), TagClusterName: ptr.To(b.p.ClusterName),
		// The EKS cluster name: finds the cluster's own resources (node
		// role, ...) when Karpenter is set up.
		TagKarpenterDiscovery: ptr.To(b.p.ClusterName),
	})
	return out
}

func (b clusterBuilder) ref(name string) *xpv2.NamespacedReference {
	return &xpv2.NamespacedReference{Name: name}
}

func (b clusterBuilder) role(suffix, trust string) *awsiam.Role {
	name := b.name(suffix)
	return &awsiam.Role{
		ObjectMeta: b.meta(name),
		Spec: awsiam.RoleSpec{ManagedResourceSpec: b.spec(), ForProvider: awsiam.RoleParameters{
			AssumeRolePolicy: ptr.To(trust), Tags: b.tags(name),
		}},
	}
}

func (b clusterBuilder) attach(suffix, role, policy string) *awsiam.RolePolicyAttachment {
	return &awsiam.RolePolicyAttachment{
		ObjectMeta: b.meta(b.name(suffix)),
		Spec: awsiam.RolePolicyAttachmentSpec{ManagedResourceSpec: b.spec(), ForProvider: awsiam.RolePolicyAttachmentParameters{
			PolicyArn: ptr.To(policy), RoleRef: b.ref(b.name(role)),
		}},
	}
}

func (b clusterBuilder) cluster() *awseks.Cluster {
	p := b.p
	params := awseks.ClusterParameters{
		Region:     ptr.To(p.Region),
		RoleArnRef: b.ref(b.name("cluster-role")),
		VPCConfig: &awseks.VPCConfigParameters{
			SubnetIds:             ptrs(p.SubnetIDs),
			EndpointPrivateAccess: ptr.To(ptr.Deref(p.EndpointPrivateAccess, true)),
			EndpointPublicAccess:  ptr.To(ptr.Deref(p.EndpointPublicAccess, true)),
			SecurityGroupIds:      ptrs(p.AdditionalSecurityGroupIDs),
		},
		AccessConfig: &awseks.AccessConfigParameters{
			AuthenticationMode:                      ptr.To(p.AuthenticationMode),
			BootstrapClusterCreatorAdminPermissions: ptr.To(ptr.Deref(p.BootstrapAdmin, true)),
		},
		EnabledClusterLogTypes: ptrs(p.LogTypes),
		Tags:                   b.tags(p.ClusterName),
	}
	if ptr.Deref(p.EndpointPublicAccess, true) {
		params.VPCConfig.PublicAccessCidrs = ptrs(p.PublicAccessCIDRs)
	}
	if p.EncryptionKeyARN != "" {
		params.EncryptionConfig = &awseks.EncryptionConfigParameters{
			Provider: &awseks.ProviderParameters{KeyArn: ptr.To(p.EncryptionKeyARN)}, Resources: ptrs([]string{"secrets"})}
	}
	if p.KubernetesVersion != "" {
		params.Version = ptr.To(p.KubernetesVersion)
	}
	if p.SupportType != "" {
		params.UpgradePolicy = &awseks.UpgradePolicyParameters{SupportType: ptr.To(p.SupportType)}
	}
	if p.ServiceCIDR != "" {
		params.KubernetesNetworkConfig = &awseks.KubernetesNetworkConfigParameters{ServiceIPv4Cidr: ptr.To(p.ServiceCIDR)}
	}
	meta := b.meta(p.Prefix)
	// The object is named like the others; the EKS cluster is named by the
	// client. References to it (node group, add-ons, ...) resolve to this
	// external name.
	meta.Annotations = map[string]string{ExternalNameAnnotation: p.ClusterName}
	return &awseks.Cluster{ObjectMeta: meta, Spec: awseks.ClusterSpec{ManagedResourceSpec: b.spec(), ForProvider: params}}
}

// nodeGroup is the default node group. Its desired size is applied as
// rendered for the platform's static system group, at creation only
// otherwise (NodeGroupAdjust).
// KubeconfigSecretKey is the key of the kubeconfig in the ClusterAuth
// connection Secret.
const KubeconfigSecretKey = "kubeconfig"

// KubeconfigSecretName is the Secret, in the tenant namespace, the
// cluster's ClusterAuth writes its kubeconfig to.
func KubeconfigSecretName(prefix string) string { return prefix + "-kubeconfig" }

// clusterAuth publishes the cluster's kubeconfig (token refreshed every 10
// minutes, as the ProviderConfig's identity) for in-cluster providers
// such as provider-helm.
func (b clusterBuilder) clusterAuth() *awseks.ClusterAuth {
	spec := b.spec()
	spec.WriteConnectionSecretToReference = &xpv2.LocalSecretReference{Name: KubeconfigSecretName(b.p.Prefix)}
	return &awseks.ClusterAuth{
		ObjectMeta: b.meta(b.name("auth")),
		Spec: awseks.ClusterAuthSpec{ManagedResourceSpec: spec, ForProvider: awseks.ClusterAuthParameters{
			Region: b.p.Region, ClusterNameRef: b.ref(b.p.Prefix),
		}},
	}
}

// DefaultNodeGroupName is the default node group of a cluster created with
// these settings.
func DefaultNodeGroupName(prefix string) string { return prefix + "-default" }

// ReplacementNodeGroupName names the node group that replaces the default
// one when settings EKS cannot change in place (instance types, capacity
// type, AMI type, disk size) change: "<prefix>-default-<hash6>".
func ReplacementNodeGroupName(prefix string, n NodePoolPlan) string {
	types := slices.Clone(n.InstanceTypes)
	slices.Sort(types)
	settings := fmt.Appendf(nil, "%v|%s|%s|%d", types, n.CapacityType, n.AMIType, n.DiskSizeGB)
	if lt := n.LaunchTemplate.identity(); lt != "" {
		settings = fmt.Appendf(settings, "|%s", lt)
	}
	sum := sha256.Sum256(settings)
	return DefaultNodeGroupName(prefix) + "-" + hex.EncodeToString(sum[:])[:6]
}

// LaunchTemplateAnnotation, on a NodeGroup object, is the identity of the
// launch template it was rendered with (which existing template, or the
// rendered one's content): what tells a template change from the object.
const LaunchTemplateAnnotation = "cluster-vending.io/launch-template"

// SameNodeGroup reports whether a node group's settings EKS cannot change
// in place equal n's.
func SameNodeGroup(ng *awseks.NodeGroup, n NodePoolPlan) bool {
	fp := ng.Spec.ForProvider
	have := make([]string, 0, len(fp.InstanceTypes))
	for _, t := range fp.InstanceTypes {
		have = append(have, ptr.Deref(t, ""))
	}
	want := slices.Clone(n.InstanceTypes)
	slices.Sort(have)
	slices.Sort(want)
	disk := 0
	if fp.DiskSize != nil {
		disk = int(*fp.DiskSize)
	}
	return slices.Equal(have, want) && ptr.Deref(fp.CapacityType, "") == n.CapacityType &&
		ptr.Deref(fp.AMIType, "") == n.AMIType && disk == n.DiskSizeGB &&
		ng.Annotations[LaunchTemplateAnnotation] == n.LaunchTemplate.identity()
}

func (b clusterBuilder) nodeGroup() *awseks.NodeGroup {
	n := b.p.NodePool
	name := b.nodeGroupName()
	params := awseks.NodeGroupParameters{
		Region:         ptr.To(b.p.Region),
		ClusterNameRef: b.ref(b.p.Prefix),
		NodeRoleArnRef: b.ref(b.name("node-role")),
		SubnetIds:      ptrs(b.p.SubnetIDs),
		InstanceTypes:  ptrs(n.InstanceTypes),
		CapacityType:   ptr.To(n.CapacityType),
		AMIType:        ptr.To(n.AMIType),
		// desiredSize has no omitempty in the provider types and the CRD
		// requires a number: it is always set, from desired_size or
		// min_size (the API's default).
		ScalingConfig: &awseks.ScalingConfigParameters{MinSize: ptr.To(float64(n.MinSize)),
			MaxSize: ptr.To(float64(n.MaxSize)), DesiredSize: ptr.To(float64(n.Desired))},
		Labels: strPtrs(n.Labels),
		Tags:   b.tags(name),
	}
	// A custom AMI brings its own Kubernetes version: EKS refuses one here.
	if v := b.nodeVersion(); v != "" && n.AMIType != amiTypeCustom {
		params.Version = ptr.To(v)
	}
	meta := b.meta(name)
	if lt := n.LaunchTemplate; lt != nil {
		meta.Annotations = map[string]string{LaunchTemplateAnnotation: lt.identity()}
		params.LaunchTemplate = &awseks.LaunchTemplateParameters{ID: optional(lt.ID), Name: optional(lt.Name), Version: ptr.To(lt.Version)}
	}
	if n.DiskSizeGB > 0 {
		params.DiskSize = ptr.To(float64(n.DiskSizeGB))
	}
	for _, t := range n.Taints {
		params.Taint = append(params.Taint, awseks.TaintParameters{Key: ptr.To(t.Key), Value: ptr.To(t.Value), Effect: ptr.To(t.Effect)})
	}
	return &awseks.NodeGroup{
		ObjectMeta: meta,
		Spec:       awseks.NodeGroupSpec{ManagedResourceSpec: b.spec(), ForProvider: params},
	}
}

func (b clusterBuilder) accessEntry(suffix, principal string) *awseks.AccessEntry {
	return b.accessEntryOf(suffix, principal, accessEntryStandard)
}

func (b clusterBuilder) accessEntryOf(suffix, principal, entryType string) *awseks.AccessEntry {
	name := b.name(suffix)
	return &awseks.AccessEntry{
		ObjectMeta: b.meta(name),
		Spec: awseks.AccessEntrySpec{ManagedResourceSpec: b.spec(), ForProvider: awseks.AccessEntryParameters{
			Region: ptr.To(b.p.Region), ClusterNameRef: b.ref(b.p.Prefix), PrincipalArn: ptr.To(principal),
			Type: ptr.To(entryType), Tags: b.tags(name),
		}},
	}
}

func (b clusterBuilder) accessPolicy(suffix, principal string) *awseks.AccessPolicyAssociation {
	return &awseks.AccessPolicyAssociation{
		ObjectMeta: b.meta(b.name(suffix + "-policy")),
		Spec: awseks.AccessPolicyAssociationSpec{ManagedResourceSpec: b.spec(), ForProvider: awseks.AccessPolicyAssociationParameters{
			Region: ptr.To(b.p.Region), ClusterNameRef: b.ref(b.p.Prefix), PrincipalArn: ptr.To(principal),
			PolicyArn: ptr.To(policyAdmin), AccessScope: &awseks.AccessScopeParameters{Type: ptr.To("cluster")},
		}},
	}
}

func orDefault(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

func ptrs(in []string) []*string {
	if len(in) == 0 {
		return nil
	}
	out := make([]*string, len(in))
	for i := range in {
		out[i] = ptr.To(in[i])
	}
	return out
}

func strPtrs(in map[string]string) map[string]*string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]*string, len(in))
	for k, v := range in {
		out[k] = ptr.To(v)
	}
	return out
}

// ClusterLists are empty lists of every kind ClusterResources creates, to
// find a cluster's objects by label; with the provider-helm Releases and
// ProviderConfigs (unstructured, the provider-helm Go module is not a
// dependency) that reach the cluster, which a deletion that lets them go
// may leave behind.
func ClusterLists() []client.ObjectList {
	helm := func(gvk schema.GroupVersionKind) client.ObjectList {
		l := &unstructured.UnstructuredList{}
		l.SetGroupVersionKind(gvk.GroupVersion().WithKind(gvk.Kind + "List"))
		return l
	}
	return append([]client.ObjectList{helm(HelmReleaseGVK), helm(HelmProviderConfigGVK),
		&awseks.AccessPolicyAssociationList{}, &awseks.AccessEntryList{}, &awseks.PodIdentityAssociationList{},
		&awseks.AddonList{}, &awseks.ClusterAuthList{}, &awseks.NodeGroupList{}, &awsec2.LaunchTemplateList{},
		&awsiam.OpenIDConnectProviderList{}, &awseks.IdentityProviderConfigList{}, &awseks.ClusterList{},
		&awsec2.SecurityGroupIngressRuleList{}, &awsec2.SecurityGroupEgressRuleList{}, &awsec2.SecurityGroupList{},
		&awsiam.RolePolicyAttachmentList{}, &awsiam.PolicyList{}, &awsiam.RoleList{},
		&awskms.AliasList{}, &awskms.KeyList{}, &awscwl.GroupList{},
	}, append(karpenterLists(), resultsLists()...)...)
}

// StaticNodeGroup reports whether the plan's node group is the platform's
// static system group (FixedSystemNodePool on a cluster the platform
// created): its desired size is applied as rendered, in place. An imported
// cluster's own group keeps the count whatever scales it there sets.
func (p ClusterPlan) StaticNodeGroup() bool {
	return !p.Imported() && p.NodePool.Labels[PoolLabelKey] == PoolSystem
}

// NodeGroupAdjust is how the plan's node group is applied: nil (as
// rendered, desired size in forProvider) for the static system group,
// DesiredSizeAtCreateOnly otherwise.
func NodeGroupAdjust(p ClusterPlan) func(*unstructured.Unstructured) {
	if p.StaticNodeGroup() {
		return nil
	}
	return DesiredSizeAtCreateOnly
}

// DesiredSizeAtCreateOnly moves a NodeGroup's desired size (an apply body,
// see kube.ApplyObject) from forProvider to initProvider: the provider's
// Go type always serializes forProvider.scalingConfig.desiredSize (no
// omitempty), so applying it as is makes Crossplane reset the node count
// to it on every poll, against whatever scales the group. In initProvider
// it is set at creation only.
func DesiredSizeAtCreateOnly(u *unstructured.Unstructured) {
	desired, found, _ := unstructured.NestedFieldNoCopy(u.Object, "spec", "forProvider", "scalingConfig", "desiredSize")
	unstructured.RemoveNestedField(u.Object, "spec", "forProvider", "scalingConfig", "desiredSize")
	if found && desired != nil {
		_ = unstructured.SetNestedField(u.Object, desired, "spec", "initProvider", "scalingConfig", "desiredSize")
	}
}

func (b clusterBuilder) nodeVersion() string { return b.p.NodeGroupVersion() }

// NodeGroupVersion is the Kubernetes version the default node group is
// rendered at: NodeKubernetesVersion during an upgrade, else
// KubernetesVersion; an adopted group's own version (NodePoolPlan.Version)
// while that is still the minor of the control plane it was found under.
// Never below the minor the node group is observed to run
// (NodeGroupObservedVersion): EKS cannot downgrade a node group.
func (p ClusterPlan) NodeGroupVersion() string {
	v := p.KubernetesVersion
	if p.NodeKubernetesVersion != "" {
		v = p.NodeKubernetesVersion
	}
	if n := p.NodePool; n.Version != "" && sameMinor(v, n.ControlPlaneVersion) {
		v = n.Version
	}
	if minorBelow(v, p.NodeGroupObservedVersion) {
		return p.NodeGroupObservedVersion
	}
	return v
}

// minorBelow reports whether version a is of an older minor than b;
// false when either is empty or not "major.minor[.patch]".
func minorBelow(a, b string) bool {
	am, an, aok := minorNumbers(a)
	bm, bn, bok := minorNumbers(b)
	return aok && bok && (am < bm || am == bm && an < bn)
}

// minorNumbers are the major and minor numbers of a version.
func minorNumbers(v string) (major, minor int, ok bool) {
	parts := strings.SplitN(strings.TrimPrefix(v, "v"), ".", 3)
	if len(parts) < 2 {
		return 0, 0, false
	}
	major, err1 := strconv.Atoi(parts[0])
	minor, err2 := strconv.Atoi(parts[1])
	return major, minor, err1 == nil && err2 == nil
}

// sameMinor reports whether two Kubernetes versions are of one minor
// ("1.31" and "1.31.2"); false when either is empty.
func sameMinor(a, b string) bool {
	return a != "" && b != "" && minorOf(a) == minorOf(b)
}

// minorOf is "major.minor" of a version.
func minorOf(v string) string {
	if parts := strings.SplitN(strings.TrimPrefix(v, "v"), ".", 3); len(parts) >= 2 {
		return parts[0] + "." + parts[1]
	}
	return v
}
