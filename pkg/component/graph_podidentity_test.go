package component

import (
	"slices"
	"testing"

	"github.com/yindia/cluster-vending/pkg/dag"
)

// A definition whose role is reached through Pod Identity requires the
// agent: its pods get no credentials before the agent runs. The role (its
// cloud resources node) does not: the association may exist before the
// agent. An IRSA definition, a bundle and one without a role get no edge.
func TestGraphPodIdentityRequiresTheAgent(t *testing.T) {
	pod := CloudResources{IAMRole: &IAMRole{Access: PodIdentity}}
	irsa := CloudResources{IAMRole: &IAMRole{Access: IRSA}}
	defs := []Definition{
		{Name: "pod", RequiresInfrastructure: []string{SystemNodes}, CloudResources: pod},
		{Name: "irsa", RequiresInfrastructure: []string{SystemNodes}, CloudResources: irsa},
		{Name: "plain", RequiresInfrastructure: []string{SystemNodes}},
		{Name: "bundle", Includes: []string{"pod"}, CloudResources: pod},
		// Named explicitly too: the edge is not doubled.
		{Name: "named", RequiresInfrastructure: []string{SystemNodes, PodIdentityAgentNode}, CloudResources: pod},
	}

	g, err := Graph(defs, Infrastructure()...)
	if err != nil {
		t.Fatal(err)
	}

	if !g.External(PodIdentityAgentNode) || !slices.Equal(g.Requires(PodIdentityAgentNode), []string{ClusterNode}) {
		t.Fatalf("%s: external %v, requires %v", PodIdentityAgentNode, g.External(PodIdentityAgentNode), g.Requires(PodIdentityAgentNode))
	}
	if !slices.Contains(g.Requires("pod"), PodIdentityAgentNode) {
		t.Errorf("pod requires %v, want %s", g.Requires("pod"), PodIdentityAgentNode)
	}
	if n := slices.Index(g.Requires("named"), PodIdentityAgentNode); n < 0 ||
		slices.Index(g.Requires("named")[n+1:], PodIdentityAgentNode) >= 0 {
		t.Errorf("named requires %v, want %s once", g.Requires("named"), PodIdentityAgentNode)
	}
	for _, name := range []string{"irsa", "plain", "bundle", CloudResourcesNode("pod"), CloudResourcesNode("irsa")} {
		if slices.Contains(g.Requires(name), PodIdentityAgentNode) {
			t.Errorf("%s requires %v: no edge to %s", name, g.Requires(name), PodIdentityAgentNode)
		}
	}
	// The role is made while the agent comes up; the charts wait for it.
	s := g.Install(map[string]dag.State{ClusterNode: dag.Ready, SystemNodes: dag.Ready, PodIdentityAgentNode: dag.Progressing,
		"pod": dag.Absent, CloudResourcesNode("pod"): dag.Ready, "irsa": dag.Absent, CloudResourcesNode("irsa"): dag.Ready,
		"plain": dag.Absent, "named": dag.Absent, CloudResourcesNode("named"): dag.Ready})
	if !slices.Contains(s.Waiting, "pod") || slices.Contains(s.Create, "pod") || !slices.Contains(s.Create, "irsa") {
		t.Errorf("create %v, waiting %v: pod waits for the agent, irsa does not", s.Create, s.Waiting)
	}
}

func TestPodIdentityAgentIsInfrastructure(t *testing.T) {
	if !IsInfrastructure(PodIdentityAgentNode) {
		t.Fatal("pod-identity-agent is no infrastructure node")
	}
	c, i := SplitRequires([]string{"a", PodIdentityAgentNode})
	if !slices.Equal(c, []string{"a"}) || !slices.Equal(i, []string{PodIdentityAgentNode}) {
		t.Errorf("components %v, infrastructure %v", c, i)
	}
}
