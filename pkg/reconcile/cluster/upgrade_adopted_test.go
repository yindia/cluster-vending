package cluster

import (
	"testing"
	"time"

	awseks "github.com/upbound/provider-aws/v2/apis/namespaced/eks/v1beta1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	crossplaneaws "github.com/yindia/cluster-vending/pkg/crossplane/aws"
	"github.com/yindia/cluster-vending/pkg/database/model"
	cloudv1 "github.com/yindia/cluster-vending/pkg/gen/go/cloud/v1"
)

// adoptedGatePlan is an imported cluster's plan: the control plane was
// found at 1.31, its node group at 1.30; target is the Kubernetes version
// asked for. Its coredns add-on asks for v2.
func adoptedGatePlan(target string) crossplaneaws.ClusterPlan {
	pool := crossplaneaws.NodePoolPlan{Version: "1.30", ControlPlaneVersion: "1.31"}
	return crossplaneaws.ClusterPlan{KubernetesVersion: target, NodePool: pool,
		Adoption: crossplaneaws.Adoption{ClusterRoleName: "older-cluster", NodeGroup: &pool},
		Addons:   []crossplaneaws.AddonPlan{{Name: "coredns", Version: "v2"}}}
}

// gateWorld is a Reconciler whose cache has the EKS cluster at plane, its
// node group at groups and a coredns Addon applied at v1.
func gateWorld(t *testing.T, plane, groups string) *Reconciler {
	t.Helper()
	eks := &awseks.Cluster{ObjectMeta: metav1.ObjectMeta{Namespace: ngNamespace, Name: "prod"}}
	eks.Spec.ForProvider.Region = ptr.To("us-east-1")
	eks.Status.AtProvider.Version = ptr.To(plane)
	ng := liveNodeGroup("prod-default", "t3.small")
	ng.Status.AtProvider.Version = ptr.To(groups)
	ng.Spec.ForProvider.Version = ptr.To(groups)
	addon := &awseks.Addon{ObjectMeta: metav1.ObjectMeta{Namespace: ngNamespace, Name: "prod-addon-coredns"}}
	addon.Spec.ForProvider.Region = ptr.To("us-east-1")
	addon.Spec.ForProvider.AddonName = ptr.To("coredns")
	addon.Spec.ForProvider.AddonVersion = ptr.To("v1")
	records := []model.ManagedResource{
		{Kind: "Cluster", APIVersion: "eks.aws.m.upbound.io/v1beta1", Namespace: ngNamespace, Name: "prod"},
		ngRecord("1", "prod-default"),
		{Kind: "Addon", APIVersion: "eks.aws.m.upbound.io/v1beta1", Namespace: ngNamespace, Name: "prod-addon-coredns"},
	}
	s, _, _ := ngService(t, records, eks, ng, addon)
	return s
}

func gateRow(t *testing.T, step cloudv1.ClusterUpgradePhase, from, to string) *model.Cluster {
	t.Helper()
	r := &model.Cluster{Resource: model.Resource{Base: model.Base{ID: "c-1"}, State: StateUpdating, Generation: 2, AppliedGeneration: 1}}
	if step != noUpgrade {
		raw, err := Encode(&cloudv1.ClusterStatus{Upgrade: &cloudv1.ClusterUpgrade{FromVersion: from, ToVersion: to, Phase: step}})
		if err != nil {
			t.Fatal(err)
		}
		r.Status = raw
	}
	return r
}

// An imported cluster whose adopted node group runs the version its
// import found (1.30 under a 1.31 control plane) is not upgrading: the
// gate holds nothing, so its generation is marked applied and its add-ons
// move to the versions asked for.
func TestGateDoesNotHoldAnImportedClusterWithAKeptNodeGroup(t *testing.T) {
	s := gateWorld(t, "1.31", "1.30")
	plan := adoptedGatePlan("1.31")

	gated, err := s.GateUpgrade(t.Context(), gateRow(t, noUpgrade, "", ""), &plan)

	if err != nil || gated {
		t.Fatalf("gated %t (%v), want not gated: the node group runs what the plan renders for it", gated, err)
	}
	if v := plan.Addons[0].Version; v != "v2" {
		t.Errorf("coredns pinned at %q, want the asked-for v2", v)
	}
	if v := plan.NodeGroupVersion(); v != "1.30" {
		t.Errorf("node group rendered at %q, want its own 1.30", v)
	}
}

// A real upgrade of the imported cluster still holds the node group while
// the control plane moves, and then moves it to the new minor before the
// add-ons.
func TestGateUpgradesAnAdoptedNodeGroupAfterTheControlPlane(t *testing.T) {
	tests := []struct {
		name          string
		plane, groups string
		step          cloudv1.ClusterUpgradePhase
		gated         bool
		nodesAt       string
		addon         string
	}{
		{"control plane moving: group held at its own version", "1.31", "1.30", controlPlane, true, "1.30", "v1"},
		{"control plane moved, step recorded: group follows", "1.32", "1.30", stepNodes, true, "1.32", "v1"},
		{"control plane moved, nothing recorded: group follows", "1.32", "1.30", noUpgrade, true, "1.32", "v1"},
		{"add-ons' turn", "1.32", "1.32", stepAddons, false, "1.32", "v2"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := gateWorld(t, tt.plane, tt.groups)
			plan := adoptedGatePlan("1.32")

			gated, err := s.GateUpgrade(t.Context(), gateRow(t, tt.step, "1.31", "1.32"), &plan)

			if err != nil || gated != tt.gated {
				t.Fatalf("gated %t (%v), want %t", gated, err, tt.gated)
			}
			if v := plan.NodeGroupVersion(); v != tt.nodesAt {
				t.Errorf("node group rendered at %q, want %q", v, tt.nodesAt)
			}
			if v := plan.Addons[0].Version; v != tt.addon {
				t.Errorf("coredns at %q, want %q", v, tt.addon)
			}
		})
	}
}

// A cluster the platform created with a node group behind the control
// plane is still upgrading: the add-ons wait for it.
func TestGateHoldsACreatedClusterWithANodeGroupBehind(t *testing.T) {
	s := gateWorld(t, "1.31", "1.30")
	plan := adoptedGatePlan("1.31")
	plan.Adoption, plan.NodePool = crossplaneaws.Adoption{}, crossplaneaws.NodePoolPlan{}

	gated, err := s.GateUpgrade(t.Context(), gateRow(t, noUpgrade, "", ""), &plan)

	if err != nil || !gated || plan.Addons[0].Version != "v1" {
		t.Errorf("gated %t (%v), coredns at %q; want gated with coredns held at v1", gated, err, plan.Addons[0].Version)
	}
}

// The status of an imported cluster whose adopted node group runs its
// own version reports no upgrade; one whose control plane moved on
// reports the node groups' step.
func TestStatusOfAnImportedClusterWithAKeptNodeGroup(t *testing.T) {
	yes := cloudv1.ConditionStatus_CONDITION_STATUS_TRUE
	row := &model.Cluster{Resource: model.Resource{Base: model.Base{ID: "c-1", UpdatedAt: time.Now()},
		State: StateRunning, Generation: 4, AppliedGeneration: 4}}
	views := []*cloudv1.ManagedResource{
		upgradeView("Cluster", "prod", readyState, yes, ""),
		upgradeView(KindNodeGroup, "prod-default", readyState, yes, ""),
	}
	pool := &crossplaneaws.NodePoolPlan{Version: "1.30", ControlPlaneVersion: "1.31"}

	kept := upgrade{target: "1.31", controlPlane: "1.31", nodes: []string{"1.30"},
		nodeGroups: map[string]string{"prod-default": "1.30"}, nodeSpecs: map[string]string{"prod-default": "1.30"},
		kept: keptNodeVersion("1.31", pool, "1.30")}
	if got := kept.status(row, views, nil, componentsState{}); got != nil {
		t.Errorf("upgrade %v, want none: the node group runs what the plan renders", got)
	}

	moved := upgrade{target: "1.32", controlPlane: "1.32", nodes: []string{"1.30"},
		nodeGroups: map[string]string{"prod-default": "1.30"}, kept: keptNodeVersion("1.32", pool, "1.30")}
	if got := moved.status(row, views, nil, componentsState{}); got.GetPhase() != stepNodes {
		t.Errorf("phase %s, want NODE_GROUPS once the control plane moved on", got.GetPhase())
	}
}

func TestKeptNodeVersion(t *testing.T) {
	pool := &crossplaneaws.NodePoolPlan{Version: "1.30", ControlPlaneVersion: "1.31"}
	tests := []struct {
		name, target string
		pool         *crossplaneaws.NodePoolPlan
		observed     string
		want         string
	}{
		{"kept under the minor it was found", "1.31", pool, "1.30", "1.30"},
		{"kept, nothing observed", "1.31", pool, "", "1.30"},
		{"upgraded outside the platform", "1.31", pool, "1.31", ""},
		{"upgrade moved the target", "1.32", pool, "1.30", ""},
		{"created cluster", "1.31", nil, "1.30", ""},
		{"found at the control plane's minor", "1.31", &crossplaneaws.NodePoolPlan{Version: "1.31.4", ControlPlaneVersion: "1.31"}, "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := keptNodeVersion(tt.target, tt.pool, tt.observed); got != tt.want {
				t.Errorf("keptNodeVersion = %q, want %q", got, tt.want)
			}
		})
	}
}

// An adopted node group upgraded outside the platform (found at 1.30,
// now at 1.31 under its 1.31 control plane) renders 1.31, not a
// downgrade to the version its import found, and the gate holds nothing.
func TestGateKeepsAnAdoptedNodeGroupUpgradedOutsideThePlatform(t *testing.T) {
	s := gateWorld(t, "1.31", "1.31")
	plan := adoptedGatePlan("1.31")

	gated, err := s.GateUpgrade(t.Context(), gateRow(t, noUpgrade, "", ""), &plan)

	if err != nil || gated {
		t.Fatalf("gated %t (%v), want not gated: the node group runs the target", gated, err)
	}
	if v := plan.NodeGroupVersion(); v != "1.31" {
		t.Errorf("node group rendered at %q, want the 1.31 it runs (no downgrade)", v)
	}
}

// A cluster the platform created renders as before: its node group at
// the target, whatever older version it reports.
func TestGateRendersACreatedClusterAtTheTarget(t *testing.T) {
	s := gateWorld(t, "1.31", "1.30")
	plan := adoptedGatePlan("1.31")
	plan.Adoption, plan.NodePool = crossplaneaws.Adoption{}, crossplaneaws.NodePoolPlan{}

	if _, err := s.GateUpgrade(t.Context(), gateRow(t, noUpgrade, "", ""), &plan); err != nil {
		t.Fatal(err)
	}
	if v := plan.NodeGroupVersion(); v != "1.31" {
		t.Errorf("node group rendered at %q, want the target 1.31", v)
	}
}

// The status of an adopted node group upgraded outside the platform
// reports no upgrade: it runs the target.
func TestStatusOfAnAdoptedNodeGroupUpgradedOutsideThePlatform(t *testing.T) {
	yes := cloudv1.ConditionStatus_CONDITION_STATUS_TRUE
	row := &model.Cluster{Resource: model.Resource{Base: model.Base{ID: "c-1", UpdatedAt: time.Now()},
		State: StateRunning, Generation: 4, AppliedGeneration: 4}}
	views := []*cloudv1.ManagedResource{
		upgradeView("Cluster", "prod", readyState, yes, ""),
		upgradeView(KindNodeGroup, "prod-default", readyState, yes, ""),
	}
	pool := &crossplaneaws.NodePoolPlan{Version: "1.30", ControlPlaneVersion: "1.31"}
	u := upgrade{target: "1.31", controlPlane: "1.31", nodes: []string{"1.31"},
		nodeGroups: map[string]string{"prod-default": "1.31"}, nodeSpecs: map[string]string{"prod-default": "1.31"},
		kept: keptNodeVersion("1.31", pool, highestNodeVersion([]string{"1.31"}))}
	if got := u.status(row, views, nil, componentsState{}); got != nil {
		t.Errorf("upgrade %v, want none", got)
	}
}

func TestHighestNodeVersion(t *testing.T) {
	tests := []struct {
		in   []string
		want string
	}{
		{nil, ""},
		{[]string{"1.30"}, "1.30"},
		{[]string{"1.30", "1.31", "1.29"}, "1.31"},
		{[]string{"1.9", "1.10"}, "1.10"},
		{[]string{"", "1.30"}, "1.30"},
	}
	for _, tt := range tests {
		if got := highestNodeVersion(tt.in); got != tt.want {
			t.Errorf("highestNodeVersion(%v) = %q, want %q", tt.in, got, tt.want)
		}
	}
}
