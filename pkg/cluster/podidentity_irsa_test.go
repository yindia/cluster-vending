package cluster

import (
	"slices"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	crossplaneaws "github.com/yindia/cluster-vending/pkg/crossplane/aws"
)

// An adopted add-on on IRSA reaches AWS through its own role: it is not a
// Pod Identity user and pulls in no agent.
func TestAnAddonOnIRSAIsNoPodIdentityUser(t *testing.T) {
	irsa := []string{"aws-ebs-csi-driver"}
	tests := []struct {
		name       string
		addons     []string
		components []string
		want       []string
		users      []string
	}{
		{name: "only the IRSA add-on", addons: []string{"coredns", "aws-ebs-csi-driver"},
			want: []string{"coredns", "aws-ebs-csi-driver"}},
		{name: "another add-on on Pod Identity still needs it", addons: []string{"aws-ebs-csi-driver", "aws-efs-csi-driver"},
			want:  []string{"aws-ebs-csi-driver", "eks-pod-identity-agent", "aws-efs-csi-driver"},
			users: []string{"aws-efs-csi-driver"}},
		{name: "a Pod Identity component still needs it", addons: []string{"aws-ebs-csi-driver"}, components: []string{"example"},
			want: []string{"aws-ebs-csi-driver", "eks-pod-identity-agent"}, users: []string{"example"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in := addons(tt.addons...)
			if got := namesOf(WithPodIdentityAgentAdopted(in, tt.components, irsa)); !slices.Equal(got, tt.want) {
				t.Errorf("add-ons = %v, want %v", got, tt.want)
			}
			if got := PodIdentityUsersAdopted(in, tt.components, irsa); !slices.Equal(got, tt.users) {
				t.Errorf("users = %v, want %v", got, tt.users)
			}
		})
	}
}

// ResolveAddonsAdopted keeps an imported cluster's IRSA add-on without the
// agent; with no adoption it is ResolveAddons.
func TestResolveAddonsAdoptedSeesIRSA(t *testing.T) {
	in := addons("coredns", "aws-ebs-csi-driver")
	if got := namesOf(ResolveAddonsAdopted(in, true, []string{"aws-ebs-csi-driver"})); !slices.Equal(got, []string{"coredns", "aws-ebs-csi-driver"}) {
		t.Errorf("imported with IRSA = %v, want no agent", got)
	}
	if got, want := namesOf(ResolveAddonsAdopted(in, true, nil)), namesOf(ResolveAddons(in, true)); !slices.Equal(got, want) {
		t.Errorf("no adoption = %v, want ResolveAddons' %v", got, want)
	}
	if got, want := namesOf(ResolveAddonsAdopted(in, false, []string{"aws-ebs-csi-driver"})), namesOf(ResolveAddons(in, false)); !slices.Equal(got, want) {
		t.Errorf("created = %v, want ResolveAddons' %v", got, want)
	}
}

func TestIRSAAddons(t *testing.T) {
	roles := map[string]crossplaneaws.AddonRole{
		"aws-efs-csi-driver": {ServiceAccountRoleARN: "arn:aws:iam::1:role/efs"},
		"aws-ebs-csi-driver": {ServiceAccountRoleARN: "arn:aws:iam::1:role/ebs"},
		"aws-fsx-csi-driver": {RoleName: "fsx"},
	}
	if got := IRSAAddons(roles); !slices.Equal(got, []string{"aws-ebs-csi-driver", "aws-efs-csi-driver"}) {
		t.Errorf("IRSAAddons = %v", got)
	}
	if got := IRSAAddons(nil); got != nil {
		t.Errorf("IRSAAddons(nil) = %v, want nil", got)
	}
}

// The agent's create detail names only the add-ons on Pod Identity.
func TestAddonCreateDetailLeavesOutIRSAAddons(t *testing.T) {
	agent := &unstructured.Unstructured{Object: map[string]any{"kind": "Addon",
		"spec": map[string]any{"forProvider": map[string]any{"addonName": crossplaneaws.PodIdentityAgent}}}}
	plans := []crossplaneaws.AddonPlan{{Name: crossplaneaws.PodIdentityAgent}, {Name: "aws-ebs-csi-driver"}, {Name: "aws-efs-csi-driver"}}
	if got := AddonCreateDetailAdopted(agent, plans, []string{"aws-ebs-csi-driver"}); got != "needed by aws-efs-csi-driver (Pod Identity)" {
		t.Errorf("detail = %q", got)
	}
	if got := AddonCreateDetailAdopted(agent, plans[:2], []string{"aws-ebs-csi-driver"}); got != "" {
		t.Errorf("detail with only an IRSA add-on = %q, want none", got)
	}
}
