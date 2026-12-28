package dag

import (
	"fmt"
	"math/rand"
	"testing"
)

// A node with no observation is Unknown, never Absent: nothing that
// requires it is created, and nothing it requires is deleted, until it is
// observed again.
func TestUnobservedIsUnknown(t *testing.T) {
	g := build(t, cat())

	install := with(g, Ready, map[string]State{"istio-base": Absent, "istiod": Absent})
	delete(install, "istio-base")
	s := g.Install(install)
	check(t, "install: unknown", s.Unknown, []string{"istio-base"})
	check(t, "install: nothing on it is created", s.Create, nil)
	check(t, "install: waiting", s.Waiting, []string{"istiod"})
	if s.Done {
		t.Error("install done with a node unobserved")
	}

	present := with(g, Absent, map[string]State{"vpc": Ready, "eks": Ready, "system-nodes": Ready})
	delete(present, "system-nodes")
	s = g.Uninstall(present)
	check(t, "uninstall: unknown", s.Unknown, []string{"system-nodes"})
	check(t, "uninstall: nothing below it is deleted", s.Delete, nil)
	check(t, "uninstall: waiting", s.Waiting, []string{"vpc", "eks"})
	if s.Done {
		t.Error("uninstall done with a node unobserved")
	}
}

// An Unknown node is not deleted itself (it may be gone, or unreachable),
// and Uninstall is not done while one is left.
func TestUnknownIsNotDeleted(t *testing.T) {
	g := build(t, []Node{{Name: "a"}})

	s := g.Uninstall(map[string]State{"a": Unknown})

	check(t, "delete", s.Delete, nil)
	check(t, "unknown", s.Unknown, []string{"a"})
	if s.Done {
		t.Error("done")
	}
}

// A failed delete is reported, not deleted again in the same step (the
// caller retries it after a backoff or a retry), and it holds what it
// requires.
func TestFailedDeleteHolds(t *testing.T) {
	g := build(t, cat())

	s := g.Uninstall(with(g, Ready, map[string]State{"istiod": Failed, "kyverno": Absent}))

	check(t, "failed", s.Failed, []string{"istiod"})
	check(t, "delete", s.Delete, nil)
	if s.Done {
		t.Error("done")
	}
}

// A diamond: d waits for both sides, and on uninstall both sides wait for d.
func TestDiamond(t *testing.T) {
	g := build(t, []Node{{Name: "a"}, {Name: "b", Requires: []string{"a"}}, {Name: "c", Requires: []string{"a"}}, {Name: "d", Requires: []string{"b", "c"}}})

	s := g.Install(map[string]State{"a": Ready, "b": Ready, "c": Progressing, "d": Absent})
	check(t, "d waits for c", s.Waiting, []string{"d"})
	check(t, "create", s.Create, nil)

	s = g.Uninstall(map[string]State{"a": Ready, "b": Ready, "c": Ready, "d": Progressing})
	check(t, "only d", s.Delete, []string{"d"})
	check(t, "waiting", s.Waiting, []string{"a", "b", "c"})
}

// A bundle of bundles is Ready once every member, nested ones included, is.
func TestNestedBundles(t *testing.T) {
	g := build(t, []Node{
		{Name: "a"}, {Name: "b"},
		{Name: "inner", Bundle: true, Requires: []string{"a"}},
		{Name: "outer", Bundle: true, Requires: []string{"inner", "b"}},
		{Name: "app", Requires: []string{"outer"}},
	})

	s := g.Install(map[string]State{"a": Ready, "b": Progressing, "app": Absent})
	check(t, "waiting", s.Waiting, []string{"outer", "app"})

	s = g.Install(map[string]State{"a": Ready, "b": Ready, "app": Absent})
	check(t, "create", s.Create, []string{"app"})

	s = g.Uninstall(map[string]State{"a": Ready, "b": Ready, "app": Ready})
	check(t, "app first, through both bundles", s.Delete, []string{"app"})
}

func TestStateString(t *testing.T) {
	if got := State(42).String(); got != "State(42)" {
		t.Errorf("String = %q", got)
	}
	if got := Ready.String(); got != "Ready" {
		t.Errorf("String = %q", got)
	}
}

// For random graphs and random observations, the walk never acts out of
// order: the order respects every edge; Install never creates or updates a
// node with an ancestor that is not Ready; Uninstall never deletes a node
// that something present (or unobserved) still depends on.
func TestWalkProperties(t *testing.T) {
	states := []State{Unknown, Absent, Progressing, Ready, OutOfDate, Failed}
	for seed := int64(0); seed < 500; seed++ {
		r := rand.New(rand.NewSource(seed))
		nodes := randomGraph(r)
		g, err := Build(nodes)
		if err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		observed := map[string]State{}
		for _, n := range nodes {
			if s := states[r.Intn(len(states))]; s != Unknown || r.Intn(2) == 0 {
				observed[n.Name] = s // Unknown either set or missing
			}
		}
		derived := g.states(observed)

		position := map[string]int{}
		for i, name := range g.Order() {
			position[name] = i
		}
		for _, n := range nodes {
			for _, req := range n.Requires {
				if position[req] > position[n.Name] {
					t.Fatalf("seed %d: %s ordered before %s, which it requires", seed, n.Name, req)
				}
			}
		}

		in := g.Install(observed)
		for _, name := range append(append([]string{}, in.Create...), in.Update...) {
			for below := range g.below[name] {
				if derived[below] != Ready {
					t.Fatalf("seed %d: install acts on %s while %s is %s", seed, name, below, derived[below])
				}
			}
			if g.Bundle(name) || g.External(name) {
				t.Fatalf("seed %d: install acts on %s, which it does not own", seed, name)
			}
		}

		out := g.Uninstall(observed)
		for _, name := range out.Delete {
			if g.Bundle(name) || g.External(name) || observed[name] == Unknown || observed[name] == Failed {
				t.Fatalf("seed %d: uninstall deletes %s (%s)", seed, name, observed[name])
			}
			for other, set := range g.below {
				if set[name] && g.owned(other) && observed[other] != Absent {
					t.Fatalf("seed %d: uninstall deletes %s while %s (%s) requires it", seed, name, other, observed[other])
				}
			}
		}
		if out.Done {
			for _, n := range nodes {
				if !n.Bundle && !n.External && observed[n.Name] != Absent {
					t.Fatalf("seed %d: uninstall done with %s %s", seed, n.Name, observed[n.Name])
				}
			}
		}
	}
}

// randomGraph is up to 15 nodes, each requiring some earlier ones (so it
// is acyclic); some are bundles.
func randomGraph(r *rand.Rand) []Node {
	n := 1 + r.Intn(15)
	nodes := make([]Node, n)
	for i := range nodes {
		nodes[i].Name = fmt.Sprintf("n%02d", i)
		for j := 0; j < i; j++ {
			if r.Intn(4) == 0 {
				nodes[i].Requires = append(nodes[i].Requires, nodes[j].Name)
			}
		}
		nodes[i].Bundle = len(nodes[i].Requires) > 0 && r.Intn(5) == 0
		// An external node requires only external ones: the first few may be.
		nodes[i].External = !nodes[i].Bundle && i < 3 && allExternal(nodes[:i], nodes[i].Requires) && r.Intn(2) == 0
	}
	return nodes
}

func allExternal(nodes []Node, names []string) bool {
	for _, name := range names {
		for _, n := range nodes {
			if n.Name == name && !n.External {
				return false
			}
		}
	}
	return true
}
