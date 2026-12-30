package cluster

import (
	"slices"
	"strings"
	"testing"

	awseks "github.com/upbound/provider-aws/v2/apis/namespaced/eks/v1beta1"
	"k8s.io/utils/ptr"

	awscloud "github.com/yindia/cluster-vending/pkg/cloud/aws"
	crossplaneaws "github.com/yindia/cluster-vending/pkg/crossplane/aws"
	cloudv1 "github.com/yindia/cluster-vending/pkg/gen/go/cloud/v1"
	"github.com/yindia/cluster-vending/pkg/kube"
)

const importPrefix = "older-0123abcd"

// olderCluster is an EKS cluster made before EKS add-ons were the norm:
// it runs coredns as an EKS add-on and nothing else (its CNI, kube-proxy
// and the rest are self-managed or absent), and its node group runs the
// minor before its control plane's.
func olderCluster(addons ...awscloud.Addon) *awscloud.Cluster {
	return &awscloud.Cluster{
		Name: "older", Version: "1.31", Status: crossplaneaws.EKSActive, SubnetIDs: []string{"subnet-a", "subnet-b"},
		EndpointPrivateAccess: true, EndpointPublicAccess: true, PublicAccessCIDRs: []string{"203.0.113.0/24"},
		AuthenticationMode: "API", ServiceCIDR: "172.20.0.0/16", IPFamily: "ipv4",
		Role: awscloud.ClusterRole{Role: awscloud.Role{Name: "older-cluster", ARN: "arn:aws:iam::444455556666:role/older-cluster"},
			PolicyARNs: []string{"arn:aws:iam::aws:policy/AmazonEKSClusterPolicy"}},
		NodeRole: awscloud.ClusterRole{Role: awscloud.Role{Name: "older-node", ARN: "arn:aws:iam::444455556666:role/older-node"}},
		NodeGroups: []awscloud.NodeGroup{{Name: "default", Status: "ACTIVE", Version: "1.30", NodeRoleARN: "arn:aws:iam::444455556666:role/older-node",
			InstanceTypes: []string{"m6i.large"}, SubnetIDs: []string{"subnet-a", "subnet-b"}, CapacityType: "ON_DEMAND",
			AMIType: "AL2023_x86_64_STANDARD", DiskSizeGB: 50, MinSize: 2, MaxSize: 4, DesiredSize: 2}},
		Addons: addons,
	}
}

func planOlder(t *testing.T, found *awscloud.Cluster) ImportPlan {
	t.Helper()
	scheme, err := kube.Scheme()
	if err != nil {
		t.Fatal(err)
	}
	plan := PlanImport(ImportInput{Found: found, Name: "older", NodeGroup: "default", NetworkID: "0190a3d2-0000-7000-8000-000000000001", Region: "us-east-1",
		Subnets: []PrivateSubnet{{ID: "subnet-a", Zone: "use1-az1", Name: "a"}, {ID: "subnet-b", Zone: "use1-az2", Name: "b"}},
		Base:    crossplaneaws.ClusterPlan{Namespace: "tenant-a", Prefix: importPrefix, ClusterName: "older"}, Scheme: scheme})
	if plan.Blocked() {
		t.Fatalf("plan blocked: %v", plan.Lines)
	}
	return plan
}

// takeoverRender is what the reconciler renders for the imported cluster
// once it is taken over: its stored spec, with its stored adoption.
func takeoverRender(plan ImportPlan) crossplaneaws.ClusterPlan {
	base := crossplaneaws.ClusterPlan{Namespace: "tenant-a", Prefix: importPrefix, ClusterName: "older", Adoption: plan.Adoption}
	render := RenderPlan(plan.Spec, []string{"subnet-a", "subnet-b"}, base)
	render.Karpenter = true
	return render
}

func renderedAddons(p crossplaneaws.ClusterPlan) []string {
	var out []string
	for _, obj := range crossplaneaws.ClusterResources(p) {
		if a, ok := obj.(*awseks.Addon); ok {
			out = append(out, ptr.Deref(a.Spec.ForProvider.AddonName, ""))
		}
	}
	return out
}

// An imported cluster's add-ons are the ones EKS has: a default add-on it
// does not run as an EKS add-on is left as it is (self-managed, another
// CNI, or absent), and the plan says so, rather than being created over
// what the cluster runs.
func TestPlanImportAddsNoDefaultAddonTheClusterLacks(t *testing.T) {
	plan := planOlder(t, olderCluster(awscloud.Addon{Name: "coredns", Version: "v1.11.4-eksbuild.2"}))

	var names []string
	for _, a := range plan.Spec.GetAws().GetAddons() {
		names = append(names, a.GetName())
	}
	if !slices.Equal(names, []string{"coredns"}) {
		t.Errorf("spec add-ons = %v, want the one EKS has (coredns)", names)
	}
	notImported := map[string]*cloudv1.ImportedResource{}
	for _, l := range plan.Lines {
		if l.GetKind() != "Addon" {
			continue
		}
		switch l.GetDisposition() {
		case cloudv1.Disposition_DISPOSITION_WILL_CREATE:
			t.Errorf("plan creates add-on %s: an import adds no default add-on", l.GetName())
		case cloudv1.Disposition_DISPOSITION_NOT_IMPORTED:
			notImported[l.GetExternalName()] = l
		default:
		}
	}
	for _, name := range crossplaneaws.DefaultAddons {
		if name == "coredns" {
			continue
		}
		l := notImported["older:"+name]
		if l == nil {
			t.Errorf("no NOT_IMPORTED line for default add-on %s; lines %v", name, plan.Lines)
			continue
		}
		if l.GetSpecPath() != "spec.aws.addons" || !strings.Contains(l.GetDetail(), "stays as it is") ||
			!strings.Contains(l.GetDetail(), "spec.aws.addons") {
			t.Errorf("%s line = %v, want it left as it is, addable through spec.aws.addons", name, l)
		}
	}
	if got := renderedAddons(takeoverRender(plan)); !slices.Equal(got, []string{"coredns"}) {
		t.Errorf("takeover renders add-ons %v, want coredns only", got)
	}
}

// A cluster with no EKS add-on at all renders none at the takeover (an
// empty list is not the default set for an imported cluster).
func TestPlanImportOfAClusterWithoutEKSAddons(t *testing.T) {
	plan := planOlder(t, olderCluster())
	if n := len(plan.Spec.GetAws().GetAddons()); n != 0 {
		t.Errorf("spec has %d add-ons, want none", n)
	}
	if got := renderedAddons(takeoverRender(plan)); len(got) != 0 {
		t.Errorf("takeover renders add-ons %v, want none", got)
	}
}

// The adopted node group keeps the Kubernetes version it runs: the plan
// does not upgrade it to the control plane's, and the takeover renders it.
func TestPlanImportKeepsTheNodeGroupVersion(t *testing.T) {
	plan := planOlder(t, olderCluster(awscloud.Addon{Name: "coredns", Version: "v1.11.4-eksbuild.2"}))
	if g := plan.Adoption.NodeGroup; g == nil || g.Version != "1.30" || g.ControlPlaneVersion != "1.31" {
		t.Fatalf("adopted node group = %+v, want version 1.30 found under control plane 1.31", g)
	}
	for _, l := range plan.Lines {
		if l.GetKind() == "NodeGroup" && strings.Contains(l.GetDetail(), "version") {
			t.Errorf("node group line = %v, want its version to match", l)
		}
	}
	for _, obj := range crossplaneaws.ClusterResources(takeoverRender(plan)) {
		if ng, ok := obj.(*awseks.NodeGroup); ok {
			if v := ptr.Deref(ng.Spec.ForProvider.Version, ""); v != "1.30" {
				t.Errorf("takeover renders node group version %q, want 1.30", v)
			}
		}
	}
}

// A create still gets every default add-on.
func TestResolveSpecMergesTheDefaultAddons(t *testing.T) {
	spec, err := ResolveSpec(&cloudv1.ClusterSpec{ControlPlane: &cloudv1.ControlPlaneSpec{KubernetesVersion: "1.31",
		EndpointAccess: &cloudv1.EndpointAccess{PublicAccessCidrs: []string{"0.0.0.0/0"}}},
		Network: &cloudv1.ClusterNetwork{NetworkId: "0190a3d2-0000-7000-8000-000000000001"}, Provider: &cloudv1.ClusterSpec_Aws{Aws: &cloudv1.AwsClusterSpec{}}},
		[]string{"use1-az1", "use1-az2"})
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, a := range spec.GetAws().GetAddons() {
		names = append(names, a.GetName())
	}
	if !slices.Equal(names, crossplaneaws.DefaultAddons) {
		t.Errorf("add-ons = %v, want the defaults %v", names, crossplaneaws.DefaultAddons)
	}
}
