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

// An external node may require a component: the platform pool requires
// the NodeProvisioner that launches its nodes. What runs on the pool waits
// for both; on uninstall the NodeProvisioner (and what it requires) stays
// while the pool is present, Unknown included, and goes once it is Absent.
func TestExternalRequiresAComponent(t *testing.T) {
	g := build(t, []Node{
		{Name: "system-nodes", External: true},
		{Name: "karpenter-iam"},
		{Name: "karpenter", Requires: []string{"system-nodes", "karpenter-iam"}},
		{Name: "platform-pool", External: true, Requires: []string{"system-nodes", "karpenter"}},
		{Name: "istiod", Requires: []string{"platform-pool"}},
	})

	s := g.Install(map[string]State{"system-nodes": Ready, "karpenter-iam": Ready, "karpenter": Progressing, "platform-pool": Ready, "istiod": Absent})
	check(t, "a pool component waits for the NodeProvisioner through the pool", s.Waiting, []string{"istiod"})
	check(t, "nothing created", s.Create, nil)
	s = g.Install(map[string]State{"system-nodes": Ready, "karpenter-iam": Ready, "karpenter": Ready, "platform-pool": Ready, "istiod": Absent})
	check(t, "then it goes", s.Create, []string{"istiod"})

	for _, pool := range []State{Ready, Progressing, Unknown} {
		s = g.Uninstall(map[string]State{"system-nodes": Ready, "karpenter-iam": Ready, "karpenter": Ready, "platform-pool": pool, "istiod": Ready})
		check(t, "only what runs on the pool goes while it is "+pool.String(), s.Delete, []string{"istiod"})
		check(t, "the NodeProvisioner and its IAM wait while it is "+pool.String(), s.Waiting, []string{"karpenter-iam", "karpenter"})
		s = g.Uninstall(map[string]State{"system-nodes": Ready, "karpenter-iam": Ready, "karpenter": Ready, "platform-pool": pool, "istiod": Absent})
		check(t, "nothing more while the pool is "+pool.String(), s.Delete, nil)
		if s.Done {
			t.Errorf("done while the pool is %s: %+v", pool, s)
		}
	}
	s = g.Uninstall(map[string]State{"system-nodes": Ready, "karpenter-iam": Ready, "karpenter": Ready, "platform-pool": Absent, "istiod": Absent})
	check(t, "the NodeProvisioner once the pool is gone", s.Delete, []string{"karpenter"})
	check(t, "its IAM after it", s.Waiting, []string{"karpenter-iam"})
}

// An external node cannot wait for a bundle: it has nothing of its own to
// be Ready with.
func TestExternalRequiresNoBundle(t *testing.T) {
	_, err := Build([]Node{{Name: "a"}, {Name: "b", Bundle: true, Requires: []string{"a"}}, {Name: "pool", External: true, Requires: []string{"b"}}})

	if err == nil || !strings.Contains(err.Error(), "pool is made by the cluster and cannot require b, a bundle") {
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
