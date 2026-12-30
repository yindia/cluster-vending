package aws_test

import (
	"slices"
	"testing"

	awseks "github.com/upbound/provider-aws/v2/apis/namespaced/eks/v1beta1"
	"k8s.io/utils/ptr"

	crossplaneaws "github.com/yindia/cluster-vending/pkg/crossplane/aws"
)

// adoptedPlan is an imported cluster on 1.31 whose adopted node group
// was found at 1.30.
func adoptedPlan() crossplaneaws.ClusterPlan {
	pool := crossplaneaws.NodePoolPlan{InstanceTypes: []string{"m6i.large"}, CapacityType: "ON_DEMAND",
		AMIType: "AL2023_x86_64_STANDARD", MinSize: 2, MaxSize: 4, Desired: 2, Version: "1.30", ControlPlaneVersion: "1.31"}
	return crossplaneaws.ClusterPlan{Namespace: "tenant-a", Prefix: "older-0123abcd", ClusterName: "older", Region: "us-east-1",
		KubernetesVersion: "1.31", SubnetIDs: []string{"subnet-a", "subnet-b"}, PublicAccessCIDRs: []string{"0.0.0.0/0"},
		NodePool: pool, Adoption: crossplaneaws.Adoption{ClusterRoleName: "older-cluster", NodeRoleName: "older-node", NodeGroup: &pool}}
}

func nodeGroupVersion(t *testing.T, p crossplaneaws.ClusterPlan) string {
	t.Helper()
	for _, obj := range crossplaneaws.ClusterResources(p) {
		if ng, ok := obj.(*awseks.NodeGroup); ok {
			return ptr.Deref(ng.Spec.ForProvider.Version, "")
		}
	}
	t.Fatal("no node group rendered")
	return ""
}

// The adopted node group keeps its version while the control plane is on
// the minor it was found under, also while an upgrade holds the nodes at
// that control plane; once the control plane moved on, it follows it.
func TestAdoptedNodeGroupKeepsItsVersionUntilAnUpgrade(t *testing.T) {
	tests := []struct {
		name, controlPlane, nodesHeldAt, want string
	}{
		{"plain takeover", "1.31", "", "1.30"},
		{"patch of the same minor", "1.31.2", "", "1.30"},
		{"control plane upgrading", "1.32", "1.31", "1.30"},
		{"control plane upgraded", "1.32", "", "1.32"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := adoptedPlan()
			p.KubernetesVersion, p.NodeKubernetesVersion = tt.controlPlane, tt.nodesHeldAt
			if got := nodeGroupVersion(t, p); got != tt.want {
				t.Errorf("node group version %q, want %q", got, tt.want)
			}
			if got := p.NodeGroupVersion(); got != tt.want {
				t.Errorf("NodeGroupVersion() = %q, want %q", got, tt.want)
			}
		})
	}
}

// A node group without an adopted version (one the platform created, or
// an import stored before the version was kept) renders the control
// plane's, as before.
func TestNodeGroupWithoutAdoptedVersionFollowsTheControlPlane(t *testing.T) {
	p := adoptedPlan()
	p.NodePool.Version, p.NodePool.ControlPlaneVersion = "", ""
	if got := nodeGroupVersion(t, p); got != "1.31" {
		t.Errorf("node group version %q, want the control plane's 1.31", got)
	}
}

// An imported cluster with no add-ons renders none; a created one with
// none still renders the defaults.
func TestEmptyAddonsRenderTheDefaultsOnlyForACreatedCluster(t *testing.T) {
	names := func(p crossplaneaws.ClusterPlan) []string {
		var out []string
		for _, obj := range crossplaneaws.ClusterResources(p) {
			if a, ok := obj.(*awseks.Addon); ok {
				out = append(out, ptr.Deref(a.Spec.ForProvider.AddonName, ""))
			}
		}
		return out
	}
	imported := adoptedPlan()
	if got := names(imported); len(got) != 0 {
		t.Errorf("imported cluster renders add-ons %v, want none", got)
	}
	created := adoptedPlan()
	created.Adoption = crossplaneaws.Adoption{}
	if got := names(created); !slices.Equal(got, crossplaneaws.DefaultAddons) {
		t.Errorf("created cluster renders add-ons %v, want the defaults %v", got, crossplaneaws.DefaultAddons)
	}
}

// The rendered node group version is never below the minor the node
// group is observed to run: a group upgraded outside the platform (found
// at 1.30, now at 1.31 under its 1.31 control plane) renders 1.31, not a
// downgrade to the version its import found. An observed version at or
// below the render changes nothing, for an adopted and a created group.
func TestNodeGroupVersionNeverBelowTheObservedVersion(t *testing.T) {
	created := func() crossplaneaws.ClusterPlan {
		p := adoptedPlan()
		p.Adoption, p.NodePool.Version, p.NodePool.ControlPlaneVersion = crossplaneaws.Adoption{}, "", ""
		return p
	}
	tests := []struct {
		name     string
		plan     crossplaneaws.ClusterPlan
		observed string
		want     string
	}{
		{"adopted, upgraded out of band", adoptedPlan(), "1.31", "1.31"},
		{"adopted, observed with eks patch", adoptedPlan(), "1.31.4", "1.31.4"},
		{"adopted, runs its kept version", adoptedPlan(), "1.30", "1.30"},
		{"adopted, nothing observed", adoptedPlan(), "", "1.30"},
		{"created, on target", created(), "1.31", "1.31"},
		{"created, behind", created(), "1.30", "1.31"},
		{"created, nothing observed", created(), "", "1.31"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := tt.plan
			p.NodeGroupObservedVersion = tt.observed
			if got := p.NodeGroupVersion(); got != tt.want {
				t.Errorf("NodeGroupVersion() = %q, want %q", got, tt.want)
			}
			if got := nodeGroupVersion(t, p); got != tt.want {
				t.Errorf("rendered node group version %q, want %q", got, tt.want)
			}
		})
	}
}

// While an upgrade holds the nodes at the control plane's version, an
// observed version below it does not lower the hold.
func TestNodeGroupObservedVersionDoesNotLowerAnUpgradeHold(t *testing.T) {
	p := adoptedPlan()
	p.KubernetesVersion, p.NodeKubernetesVersion, p.NodeGroupObservedVersion = "1.33", "1.32", "1.31"
	if got := p.NodeGroupVersion(); got != "1.32" {
		t.Errorf("NodeGroupVersion() = %q, want the held 1.32", got)
	}
}
