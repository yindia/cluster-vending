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

	want := []string{ClusterNode, SystemNodes, "vpc-cni", "karpenter", "istiod", "istio"}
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
