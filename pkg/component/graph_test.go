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

	want := []string{ClusterNode, SystemNodes, PlatformPool, "vpc-cni", "karpenter", "istiod", "istio"}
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
	if !g.External(PlatformPool) || !slices.Equal(g.Requires(PlatformPool), []string{SystemNodes}) {
		t.Errorf("platform-pool: external %v, requires %v", g.External(PlatformPool), g.Requires(PlatformPool))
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
	u := g.Uninstall(map[string]dag.State{"karpenter": dag.Absent, CloudResourcesNode("karpenter"): dag.Ready,
		"lb": dag.Ready, cloud: dag.Ready, "plain": dag.Absent})
	if !slices.Equal(u.Delete, []string{CloudResourcesNode("karpenter"), "lb"}) || !slices.Contains(u.Waiting, cloud) {
		t.Errorf("delete %v, waiting %v: lb's role goes after lb", u.Delete, u.Waiting)
	}
	if owner, ok := CloudResourcesOwner(cloud); !ok || owner != "lb" {
		t.Errorf("owner of %s = %q, %v", cloud, owner, ok)
	}
	if _, ok := CloudResourcesOwner("lb"); ok {
		t.Error("lb is no cloud resources node")
	}
}
