package dag

import (
	"slices"
	"strings"
	"testing"
)

// cat is a cluster as a graph, every edge stated: the cloud objects, the
// node group, three add-ons on it, a bundle of them, the node provisioner,
// a pool it makes, and two independent branches on the pool.
func cat() []Node {
	return []Node{
		{Name: "vpc"},
		{Name: "eks", Requires: []string{"vpc"}},
		{Name: "system-nodes", Requires: []string{"eks"}},
		{Name: "vpc-cni", Requires: []string{"system-nodes"}},
		{Name: "kube-proxy", Requires: []string{"system-nodes"}},
		{Name: "coredns", Requires: []string{"system-nodes"}},
		{Name: "addons", Bundle: true, Requires: []string{"coredns", "kube-proxy", "vpc-cni"}},
		{Name: "karpenter", Requires: []string{"addons"}},
		{Name: "platform-pool", Requires: []string{"karpenter"}},
		{Name: "istio-base", Requires: []string{"platform-pool"}},
		{Name: "istiod", Requires: []string{"istio-base"}},
		{Name: "kyverno", Requires: []string{"platform-pool"}},
	}
}

func build(t *testing.T, nodes []Node) *Graph {
	t.Helper()
	g, err := Build(nodes)
	if err != nil {
		t.Fatal(err)
	}
	return g
}

func TestBuildRefuses(t *testing.T) {
	tests := []struct {
		name  string
		nodes []Node
		want  string
	}{
		{name: "an unknown requirement", nodes: []Node{{Name: "a", Requires: []string{"b"}}},
			want: "a requires b, which the catalog does not have"},
		{name: "a cycle", nodes: []Node{{Name: "a", Requires: []string{"c"}}, {Name: "b", Requires: []string{"a"}}, {Name: "c", Requires: []string{"b"}}},
			want: "require each other in a cycle: a, b, c"},
		{name: "a node twice", nodes: []Node{{Name: "a"}, {Name: "a"}}, want: "a is in the catalog twice"},
		{name: "itself", nodes: []Node{{Name: "a", Requires: []string{"a"}}}, want: "a requires itself"},
		{name: "an empty bundle", nodes: []Node{{Name: "a", Bundle: true}}, want: "bundle a has no members"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Build(tt.nodes)

			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("err = %v, want %q", err, tt.want)
			}
		})
	}
}

// The order puts every requirement first; ties by name. Nothing is added:
// the edges are the ones stated.
func TestOrder(t *testing.T) {
	g := build(t, cat())

	want := []string{"vpc", "eks", "system-nodes", "coredns", "kube-proxy", "vpc-cni", "addons", "karpenter", "platform-pool", "istio-base", "istiod", "kyverno"}
	if got := g.Order(); !slices.Equal(got, want) {
		t.Errorf("order = %v\nwant    %v", got, want)
	}
	if got := g.Requires("karpenter"); !slices.Equal(got, []string{"addons"}) {
		t.Errorf("karpenter requires %v", got)
	}
}

// with is every node at base, but those given.
func with(g *Graph, base State, set map[string]State) map[string]State {
	out := map[string]State{}
	for _, n := range g.Order() {
		out[n] = base
	}
	for n, s := range set {
		out[n] = s
	}
	return out
}

func TestInstall(t *testing.T) {
	g := build(t, cat())
	tests := []struct {
		name                               string
		health                             map[string]State
		create, update, busy, waits, block []string
		failed                             []string
		done                               bool
	}{
		{name: "the roots first", health: with(g, Absent, nil), create: []string{"vpc"}},
		{name: "the next step only once the previous is Ready",
			health: with(g, Absent, map[string]State{"vpc": Progressing}), busy: []string{"vpc"},
			waits: []string{"eks", "system-nodes", "coredns", "kube-proxy", "vpc-cni", "addons", "karpenter", "platform-pool", "istio-base", "istiod", "kyverno"}},
		{name: "independent nodes together: the add-ons on the nodes",
			health: with(g, Absent, map[string]State{"vpc": Ready, "eks": Ready, "system-nodes": Ready}), create: []string{"coredns", "kube-proxy", "vpc-cni"}},
		{name: "a bundle holds what requires it until every member is Ready",
			health: with(g, Absent, map[string]State{"vpc": Ready, "eks": Ready, "system-nodes": Ready, "coredns": Ready, "kube-proxy": Ready, "vpc-cni": Progressing}),
			busy:   []string{"vpc-cni"}, waits: []string{"addons", "karpenter", "platform-pool", "istio-base", "istiod", "kyverno"}},
		{name: "independent branches in parallel",
			health: with(g, Ready, map[string]State{"istio-base": Absent, "istiod": Absent, "kyverno": Absent}),
			create: []string{"istio-base", "kyverno"}, waits: []string{"istiod"}},
		{name: "a failure stops its own branch only",
			health: with(g, Ready, map[string]State{"istio-base": Failed, "istiod": Absent, "kyverno": Absent}),
			create: []string{"kyverno"}, failed: []string{"istio-base"}, block: []string{"istiod"}},
		{name: "a node that differs from its definition is updated",
			health: with(g, Ready, map[string]State{"kyverno": OutOfDate}), update: []string{"kyverno"}},
		{name: "changed nodes are updated after the changed ones below them; unchanged ones in between do not hold them",
			health: with(g, Ready, map[string]State{"istiod": OutOfDate, "coredns": OutOfDate, "kyverno": OutOfDate}),
			update: []string{"coredns"}, waits: []string{"addons", "istiod", "kyverno"}},
		{name: "a failed update waits for a retry; the others go on",
			health: with(g, Ready, map[string]State{"istiod": OutOfDate, "kyverno": Failed}),
			update: []string{"istiod"}, failed: []string{"kyverno"}},
		{name: "everything Ready", health: with(g, Ready, nil), done: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := g.Install(tt.health)

			check(t, "create", s.Create, tt.create)
			check(t, "update", s.Update, tt.update)
			check(t, "in progress", s.InProgress, tt.busy)
			if tt.waits != nil {
				check(t, "waiting", s.Waiting, tt.waits)
			}
			check(t, "blocked", s.Blocked, tt.block)
			check(t, "failed", s.Failed, tt.failed)
			if s.Done != tt.done {
				t.Errorf("done = %v, want %v", s.Done, tt.done)
			}
		})
	}
}

// Uninstall is the reverse: a node is deleted once nothing present requires
// it (through bundles too, so the add-ons go after everything on them), and
// the next step waits until it is Absent.
func TestUninstall(t *testing.T) {
	g := build(t, cat())
	gone := func(names ...string) map[string]State {
		set := map[string]State{}
		for _, n := range names {
			set[n] = Absent
		}
		return with(g, Ready, set)
	}
	tests := []struct {
		name          string
		present       map[string]State
		deletes, wait []string
		done          bool
	}{
		{name: "the leaves first, in parallel", present: with(g, Ready, nil), deletes: []string{"istiod", "kyverno"}},
		{name: "a node being deleted holds what it requires",
			present: with(g, Ready, map[string]State{"istiod": Progressing, "kyverno": Absent}), deletes: []string{"istiod"},
			wait: []string{"vpc", "eks", "system-nodes", "coredns", "kube-proxy", "vpc-cni", "karpenter", "platform-pool", "istio-base"}},
		{name: "the add-ons wait for what runs on them",
			present: gone("istio-base", "istiod", "kyverno", "platform-pool"), deletes: []string{"karpenter"}},
		{name: "then the add-ons, together",
			present: gone("istio-base", "istiod", "kyverno", "platform-pool", "karpenter"), deletes: []string{"coredns", "kube-proxy", "vpc-cni"}},
		{name: "then the nodes, the cluster, the network",
			present: gone("istio-base", "istiod", "kyverno", "platform-pool", "karpenter", "coredns", "kube-proxy", "vpc-cni"), deletes: []string{"system-nodes"}},
		{name: "done when everything is Absent", present: with(g, Absent, nil), done: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := g.Uninstall(tt.present)

			check(t, "delete", s.Delete, tt.deletes)
			if tt.wait != nil {
				check(t, "waiting", s.Waiting, tt.wait)
			}
			if s.Done != tt.done {
				t.Errorf("done = %v, want %v", s.Done, tt.done)
			}
		})
	}
}

func check(t *testing.T, what string, got, want []string) {
	t.Helper()
	if len(got) == 0 && len(want) == 0 {
		return
	}
	if !slices.Equal(got, want) {
		t.Errorf("%s = %v, want %v", what, got, want)
	}
}
