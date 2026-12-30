package component

import (
	"slices"
	"strings"
	"testing"

	"github.com/yindia/cluster-vending/pkg/dag"
)

// Components name the cluster's infrastructure in requires; the graph has
// it as external nodes the walk only observes.
func TestGraphWithInfrastructure(t *testing.T) {
	defs := []Definition{
		{Name: "vpc-cni", Requires: []string{SystemNodes}},
		{Name: "karpenter", Requires: []string{"vpc-cni"}},
		{Name: "istio", Includes: []string{"istiod"}},
		{Name: "istiod", Requires: []string{"karpenter"}},
	}

	g, err := Graph(defs, Infrastructure()...)
	if err != nil {
		t.Fatal(err)
	}

	// The pool after karpenter, the NodeProvisioner (by its shipped name).
	// The Pod Identity agent needs the cluster only.
	want := []string{ClusterNode, PodIdentityAgentNode, SystemNodes, "vpc-cni", "karpenter", "istiod", "istio", PlatformPool}
	if got := g.Order(); !slices.Equal(got, want) {
		t.Errorf("order = %v, want %v", got, want)
	}
	if !g.External(SystemNodes) || !g.External(ClusterNode) || !g.Bundle("istio") {
		t.Error("kinds of node")
	}
	s := g.Install(map[string]dag.State{ClusterNode: dag.Ready, SystemNodes: dag.Ready, "vpc-cni": dag.Absent})
	if !slices.Equal(s.Create, []string{"vpc-cni"}) {
		t.Errorf("create = %v", s.Create)
	}
}

// A definition cannot take an infrastructure node's name.
func TestGraphRefusesAnInfrastructureName(t *testing.T) {
	_, err := Graph([]Definition{{Name: SystemNodes}}, Infrastructure()...)

	if err == nil || !strings.Contains(err.Error(), "system-nodes is in the catalog twice") {
		t.Fatalf("err = %v", err)
	}
}

// A definition's infrastructure requirements are edges of the graph: a
// component on the platform pool waits for it, and the pool for the node
// group.
func TestGraphOrdersAgainstThePlatformPool(t *testing.T) {
	defs := []Definition{
		{Name: "karpenter", RequiresInfrastructure: []string{SystemNodes}},
		{Name: "istiod", Requires: []string{"karpenter"}, RequiresInfrastructure: []string{PlatformPool}},
	}

	g, err := Graph(defs, Infrastructure()...)
	if err != nil {
		t.Fatal(err)
	}

	s := g.Install(map[string]dag.State{ClusterNode: dag.Ready, SystemNodes: dag.Ready, PlatformPool: dag.Progressing,
		"karpenter": dag.Ready, "istiod": dag.Absent})
	if len(s.Create) != 0 || !slices.Equal(s.Waiting, []string{"istiod"}) {
		t.Errorf("create %v, waiting %v: istiod must wait for the pool", s.Create, s.Waiting)
	}
	if !g.External(PlatformPool) || !slices.Equal(g.Requires(PlatformPool), []string{"karpenter", SystemNodes}) {
		t.Errorf("platform-pool: external %v, requires %v", g.External(PlatformPool), g.Requires(PlatformPool))
	}
	s = g.Install(map[string]dag.State{ClusterNode: dag.Ready, SystemNodes: dag.Ready, PlatformPool: dag.Ready,
		"karpenter": dag.Progressing, "istiod": dag.Absent})
	if len(s.Create) != 0 || !slices.Equal(s.Waiting, []string{"istiod"}) {
		t.Errorf("create %v, waiting %v: istiod must wait for karpenter through the pool", s.Create, s.Waiting)
	}
}

// The platform pool requires the NodeProvisioner, found by its role (or
// the shipped name of a definition stored before spec.role); a graph
// without one has no such edge, and the definitions and the external
// nodes given are not changed.
func TestGraphPlatformPoolRequiresTheNodeProvisioner(t *testing.T) {
	tests := []struct {
		name string
		defs []Definition
		want []string
	}{
		{"by its role", []Definition{
			{Name: "nodes", Role: RoleNodeProvisioner, RequiresInfrastructure: []string{SystemNodes}},
			{Name: "karpenter", RequiresInfrastructure: []string{SystemNodes}},
		}, []string{"nodes", SystemNodes}},
		{"by the shipped name", []Definition{{Name: "karpenter", RequiresInfrastructure: []string{SystemNodes}}},
			[]string{"karpenter", SystemNodes}},
		{"none", []Definition{{Name: "istiod", RequiresInfrastructure: []string{PlatformPool}}}, []string{SystemNodes}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			external := Infrastructure()

			g, err := Graph(tt.defs, external...)
			if err != nil {
				t.Fatal(err)
			}

			if got := g.Requires(PlatformPool); !slices.Equal(got, tt.want) {
				t.Errorf("platform-pool requires %v, want %v", got, tt.want)
			}
			if !slices.Equal(external[2].Requires, []string{SystemNodes}) {
				t.Errorf("the external nodes given changed: %v", external[2].Requires)
			}
		})
	}
}

func TestSplitRequires(t *testing.T) {
	c, i := SplitRequires([]string{"a", ClusterNode, "b", PlatformPool})
	if !slices.Equal(c, []string{"a", "b"}) || !slices.Equal(i, []string{ClusterNode, PlatformPool}) {
		t.Errorf("components %v, infrastructure %v", c, i)
	}
	if !IsInfrastructure(SystemNodes) || IsInfrastructure("karpenter") {
		t.Error("IsInfrastructure")
	}
}

// A definition's cloud resources are a node of their own that the
// definition requires; they need only the cluster, so a role is made while
// the charts still wait for the pool, and removed after them.
func TestGraphHasCloudResourcesNodes(t *testing.T) {
	role := CloudResources{IAMRole: &IAMRole{Access: IRSA}}
	defs := []Definition{
		{Name: "karpenter", RequiresInfrastructure: []string{SystemNodes}, CloudResources: role},
		{Name: "lb", RequiresInfrastructure: []string{PlatformPool}, CloudResources: role},
		{Name: "plain", RequiresInfrastructure: []string{SystemNodes}},
		{Name: "bundle", Includes: []string{"lb"}, CloudResources: role},
	}

	g, err := Graph(defs, Infrastructure()...)
	if err != nil {
		t.Fatal(err)
	}

	cloud := CloudResourcesNode("lb")
	if !slices.Equal(g.Requires(cloud), []string{ClusterNode}) {
		t.Errorf("%s requires %v", cloud, g.Requires(cloud))
	}
	if !slices.Contains(g.Requires("lb"), cloud) {
		t.Errorf("lb requires %v, want its cloud resources", g.Requires("lb"))
	}
	if g.Has(CloudResourcesNode("plain")) || g.Has(CloudResourcesNode("bundle")) {
		t.Error("a node for a definition without cloud resources, or for a bundle")
	}
	s := g.Install(map[string]dag.State{ClusterNode: dag.Ready, SystemNodes: dag.Ready, PlatformPool: dag.Progressing,
		"karpenter": dag.Absent, CloudResourcesNode("karpenter"): dag.Absent, "lb": dag.Absent, cloud: dag.Absent, "plain": dag.Absent})
	if !slices.Equal(s.Create, []string{CloudResourcesNode("karpenter"), cloud, "plain"}) {
		t.Errorf("create %v: the roles go first, lb's while the pool is not Ready", s.Create)
	}
	u := g.Uninstall(map[string]dag.State{PlatformPool: dag.Absent, "karpenter": dag.Absent, CloudResourcesNode("karpenter"): dag.Ready,
		"lb": dag.Ready, cloud: dag.Ready, "plain": dag.Absent})
	// karpenter's role waits too: lb is on the pool, which requires
	// karpenter and so its role.
	if !slices.Equal(u.Delete, []string{"lb"}) || !slices.Equal(u.Waiting, []string{CloudResourcesNode("karpenter"), cloud}) {
		t.Errorf("delete %v, waiting %v: lb's role goes after lb, and karpenter's after what is on the pool", u.Delete, u.Waiting)
	}
	if owner, ok := CloudResourcesOwner(cloud); !ok || owner != "lb" {
		t.Errorf("owner of %s = %q, %v", cloud, owner, ok)
	}
	if _, ok := CloudResourcesOwner("lb"); ok {
		t.Error("lb is no cloud resources node")
	}
}
