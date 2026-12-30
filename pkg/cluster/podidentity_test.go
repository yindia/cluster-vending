package cluster

import (
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	awscloud "github.com/yindia/cluster-vending/pkg/cloud/aws"
	crossplaneaws "github.com/yindia/cluster-vending/pkg/crossplane/aws"
	cloudv1 "github.com/yindia/cluster-vending/pkg/gen/go/cloud/v1"
	"github.com/yindia/cluster-vending/pkg/kube"
)

func addons(names ...string) []*cloudv1.AwsAddon {
	out := make([]*cloudv1.AwsAddon, 0, len(names))
	for _, n := range names {
		out = append(out, &cloudv1.AwsAddon{Name: n})
	}
	return out
}

func namesOf(in []*cloudv1.AwsAddon) []string {
	out := make([]string, 0, len(in))
	for _, a := range in {
		out = append(out, a.GetName())
	}
	return out
}

func TestWithPodIdentityAgent(t *testing.T) {
	tests := []struct {
		name       string
		addons     []string
		components []string
		want       []string
	}{
		{name: "nothing needs it", addons: []string{"coredns", "vpc-cni"}, want: []string{"coredns", "vpc-cni"}},
		{name: "an add-on with a Pod Identity setup pulls it in before the first user",
			addons: []string{"coredns", "aws-ebs-csi-driver", "aws-efs-csi-driver"},
			want:   []string{"coredns", "eks-pod-identity-agent", "aws-ebs-csi-driver", "aws-efs-csi-driver"}},
		{name: "a Pod Identity component pulls it in at the end", addons: []string{"coredns"}, components: []string{"example"},
			want: []string{"coredns", "eks-pod-identity-agent"}},
		{name: "present already", addons: []string{"aws-ebs-csi-driver", "eks-pod-identity-agent"},
			want: []string{"aws-ebs-csi-driver", "eks-pod-identity-agent"}},
		{name: "no add-ons, nothing needs it"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in := addons(tt.addons...)
			got := namesOf(WithPodIdentityAgent(in, tt.components))
			if !slices.Equal(got, tt.want) && (len(got) != 0 || len(tt.want) != 0) {
				t.Errorf("add-ons = %v, want %v", got, tt.want)
			}
			if !slices.Equal(namesOf(in), tt.addons) && len(tt.addons) != 0 {
				t.Errorf("input changed to %v", namesOf(in))
			}
		})
	}
}

func TestPodIdentityUsersAndDetail(t *testing.T) {
	users := PodIdentityUsers(addons("coredns", "aws-ebs-csi-driver", "aws-fsx-csi-driver"), []string{"example"})
	if want := []string{"aws-ebs-csi-driver", "aws-fsx-csi-driver", "example"}; !slices.Equal(users, want) {
		t.Errorf("users = %v, want %v", users, want)
	}
	if got := PodIdentityAgentReason([]string{"aws-ebs-csi-driver"}); got != "needed by aws-ebs-csi-driver (Pod Identity)" {
		t.Errorf("reason = %q", got)
	}
	if got := PodIdentityAgentReason(nil); got != "" {
		t.Errorf("reason without users = %q, want none", got)
	}
}

// An imported cluster's spec holds the add-ons it names, and the agent
// when one of them needs it; a created cluster's still is the defaults.
func TestResolveAddonsPullsInThePodIdentityAgent(t *testing.T) {
	if got := namesOf(ResolveAddons(addons("coredns", "aws-ebs-csi-driver"), true)); !slices.Equal(got,
		[]string{"coredns", "eks-pod-identity-agent", "aws-ebs-csi-driver"}) {
		t.Errorf("imported add-ons = %v, want the agent pulled in", got)
	}
	if got := namesOf(ResolveAddons(addons("coredns"), true)); !slices.Equal(got, []string{"coredns"}) {
		t.Errorf("imported add-ons = %v, want coredns only", got)
	}
	if got := namesOf(ResolveAddons(addons("coredns", "aws-efs-csi-driver"), false)); !slices.Equal(got,
		append(slices.Clone(crossplaneaws.DefaultAddons), "aws-efs-csi-driver")) {
		t.Errorf("created add-ons = %v, want the defaults then aws-efs-csi-driver", got)
	}
}

// A created cluster's add-ons are what they were: the defaults include
// the agent, so the rule changes nothing.
func TestResolveAddonsOfACreatedClusterIsMergeAddons(t *testing.T) {
	for _, in := range [][]string{nil, {"coredns"}, {"aws-ebs-csi-driver", "aws-efs-csi-driver", "aws-mountpoint-s3-csi-driver"}} {
		got, want := namesOf(ResolveAddons(addons(in...), false)), namesOf(MergeAddons(addons(in...)))
		if !slices.Equal(got, want) {
			t.Errorf("ResolveAddons(%v) = %v, want MergeAddons' %v", in, got, want)
		}
	}
}

func addonLine(plan ImportPlan, d cloudv1.Disposition, addon string) *cloudv1.ImportedResource {
	for _, l := range plan.Lines {
		if l.GetKind() != "Addon" || l.GetDisposition() != d {
			continue
		}
		if l.GetExternalName() == "older:"+addon || l.GetName() == importPrefix+"-addon-"+addon {
			return l
		}
	}
	return nil
}

// An import that adopts the EBS CSI driver of a cluster without the agent
// creates the agent at the takeover, and the plan says why; its
// NOT_IMPORTED "stays as it is" line is gone. The takeover renders it.
func TestPlanImportPullsInThePodIdentityAgentForAnAdoptedSetup(t *testing.T) {
	plan := planOlder(t, olderCluster(awscloud.Addon{Name: "coredns", Version: "v1.11.4-eksbuild.2"},
		awscloud.Addon{Name: "aws-ebs-csi-driver", Version: "v1.40.0-eksbuild.1"}))

	if got := namesOf(plan.Spec.GetAws().GetAddons()); !slices.Equal(got, []string{"coredns", "eks-pod-identity-agent", "aws-ebs-csi-driver"}) {
		t.Errorf("spec add-ons = %v, want the agent pulled in", got)
	}
	l := addonLine(plan, cloudv1.Disposition_DISPOSITION_WILL_CREATE, "eks-pod-identity-agent")
	if l == nil {
		t.Fatalf("no WILL_CREATE line for eks-pod-identity-agent; lines %v", plan.Lines)
	}
	if !strings.Contains(l.GetDetail(), "needed by aws-ebs-csi-driver (Pod Identity)") {
		t.Errorf("agent line detail = %q, want the reason", l.GetDetail())
	}
	if l := addonLine(plan, cloudv1.Disposition_DISPOSITION_NOT_IMPORTED, "eks-pod-identity-agent"); l != nil {
		t.Errorf("agent also NOT_IMPORTED: %v", l)
	}
	if got := renderedAddons(takeoverRender(plan)); !slices.Contains(got, "eks-pod-identity-agent") {
		t.Errorf("takeover renders add-ons %v, want the agent among them", got)
	}
	// Not part of what the import observes: it does not exist yet.
	for _, obj := range plan.Objects {
		if obj.GetName() == importPrefix+"-addon-eks-pod-identity-agent" {
			t.Errorf("the import observes %s, which does not exist", obj.GetName())
		}
	}
}

// A platform component that uses Pod Identity pulls the agent in too.
func TestPlanImportPullsInThePodIdentityAgentForAComponent(t *testing.T) {
	scheme, err := kube.Scheme()
	if err != nil {
		t.Fatal(err)
	}
	found := olderCluster(awscloud.Addon{Name: "coredns", Version: "v1.11.4-eksbuild.2"})
	plan := PlanImport(ImportInput{Found: found, Name: "older", NodeGroup: "default", NetworkID: "0190a3d2-0000-7000-8000-000000000001",
		Region: "us-east-1", Subnets: []PrivateSubnet{{ID: "subnet-a", Zone: "use1-az1", Name: "a"}, {ID: "subnet-b", Zone: "use1-az2", Name: "b"}},
		Base:                  crossplaneaws.ClusterPlan{Namespace: "tenant-a", Prefix: importPrefix, ClusterName: "older"},
		Scheme:                scheme,
		PodIdentityComponents: []string{"example-controller"}})
	l := addonLine(plan, cloudv1.Disposition_DISPOSITION_WILL_CREATE, "eks-pod-identity-agent")
	if l == nil || !strings.Contains(l.GetDetail(), "needed by example-controller (Pod Identity)") {
		t.Errorf("agent line = %v, want WILL_CREATE needed by example-controller", l)
	}
}

// Nothing needing it: F2's NOT_IMPORTED line stays as it was.
func TestPlanImportLeavesTheAgentAloneWhenNothingNeedsIt(t *testing.T) {
	plan := planOlder(t, olderCluster(awscloud.Addon{Name: "coredns", Version: "v1.11.4-eksbuild.2"}))
	l := addonLine(plan, cloudv1.Disposition_DISPOSITION_NOT_IMPORTED, "eks-pod-identity-agent")
	if l == nil || !strings.Contains(l.GetDetail(), "stays as it is") {
		t.Errorf("agent line = %v, want NOT_IMPORTED, stays as it is", l)
	}
	if l := addonLine(plan, cloudv1.Disposition_DISPOSITION_WILL_CREATE, "eks-pod-identity-agent"); l != nil {
		t.Errorf("agent WILL_CREATE: %v", l)
	}
}

// An update's plan says why it creates the agent.
func TestAddonCreateDetailSaysWhyTheAgentIsAdded(t *testing.T) {
	agent := &unstructured.Unstructured{Object: map[string]any{"kind": "Addon",
		"spec": map[string]any{"forProvider": map[string]any{"addonName": "eks-pod-identity-agent"}}}}
	plans := []crossplaneaws.AddonPlan{{Name: "eks-pod-identity-agent"}, {Name: "aws-ebs-csi-driver"}}
	if got := AddonCreateDetail(agent, plans); got != "needed by aws-ebs-csi-driver (Pod Identity)" {
		t.Errorf("detail = %q", got)
	}
	ebs := &unstructured.Unstructured{Object: map[string]any{"kind": "Addon",
		"spec": map[string]any{"forProvider": map[string]any{"addonName": "aws-ebs-csi-driver"}}}}
	if got := AddonCreateDetail(ebs, plans); got != "" {
		t.Errorf("detail of another add-on = %q, want none", got)
	}
	if got := AddonCreateDetail(agent, plans[:1]); got != "" {
		t.Errorf("detail with nothing needing it = %q, want none", got)
	}
}
