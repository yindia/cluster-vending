package dag

import (
	"strings"
	"testing"
)

// The cluster's infrastructure is made by its own pipeline: external nodes
// the walk only observes. Components still name them in requires.
func infra() []Node {
	return []Node{
		{Name: "cluster", External: true},
		{Name: "system-nodes", External: true, Requires: []string{"cluster"}},
		{Name: "vpc-cni", Requires: []string{"system-nodes"}},
		{Name: "coredns", Requires: []string{"system-nodes"}},
		{Name: "karpenter", Requires: []string{"vpc-cni", "coredns"}},
	}
}

func TestExternalNodesAreOnlyObserved(t *testing.T) {
	g := build(t, infra())

	s := g.Install(map[string]State{"cluster": Absent, "system-nodes": Absent, "vpc-cni": Absent, "coredns": Absent, "karpenter": Absent})
	check(t, "install creates no external node", s.Create, nil)
	check(t, "they wait for their pipeline", s.Waiting, []string{"cluster", "system-nodes", "coredns", "vpc-cni", "karpenter"})

	s = g.Install(map[string]State{"cluster": Ready, "system-nodes": Ready, "vpc-cni": Absent, "coredns": Absent, "karpenter": Absent})
	check(t, "then the add-ons on the nodes", s.Create, []string{"coredns", "vpc-cni"})

	s = g.Install(map[string]State{"cluster": Ready, "system-nodes": OutOfDate, "vpc-cni": Ready, "coredns": Ready, "karpenter": Ready})
	check(t, "an external node is not updated either", s.Update, nil)
	check(t, "waiting", s.Waiting, []string{"system-nodes"})

	s = g.Uninstall(map[string]State{"cluster": Ready, "system-nodes": Ready, "vpc-cni": Absent, "coredns": Absent, "karpenter": Absent})
	check(t, "uninstall deletes no external node", s.Delete, nil)
	if !s.Done {
		t.Errorf("uninstall is done once the components are gone: %+v", s)
	}
}

// Infrastructure does not wait for components: an external node requiring
// one would put a component under the cluster.
func TestExternalRequiresOnlyExternal(t *testing.T) {
	_, err := Build([]Node{{Name: "karpenter"}, {Name: "system-nodes", External: true, Requires: []string{"karpenter"}}})

	if err == nil || !strings.Contains(err.Error(), "system-nodes is made by the cluster and cannot require karpenter, a component") {
		t.Fatalf("err = %v", err)
	}
}

// An external node cannot be a bundle.
func TestExternalIsNotABundle(t *testing.T) {
	_, err := Build([]Node{{Name: "a", External: true}, {Name: "b", External: true, Bundle: true, Requires: []string{"a"}}})

	if err == nil || !strings.Contains(err.Error(), "b cannot be both external and a bundle") {
		t.Fatalf("err = %v", err)
	}
}
