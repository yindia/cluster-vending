package catalog

import (
	"slices"
	"testing"

	"github.com/yindia/cluster-vending/pkg/component"
	"github.com/yindia/cluster-vending/pkg/dag"
)

// The shipped catalog is a graph: every requirement and bundle member is
// installed before what needs it, and removed after it.
func TestShippedCatalogIsAGraph(t *testing.T) {
	objs, err := Definitions()
	if err != nil {
		t.Fatal(err)
	}
	defs := make([]component.Definition, 0, len(objs))
	for _, o := range objs {
		d, err := component.DefinitionOf(o)
		if err != nil {
			t.Fatal(err)
		}
		defs = append(defs, d)
	}

	g, err := component.Graph(defs, component.Infrastructure()...)
	if err != nil {
		t.Fatal(err)
	}

	order := g.Order()
	for _, d := range defs {
		at := slices.Index(order, d.Name)
		for _, r := range slices.Concat(d.Requires, d.RequiresInfrastructure, d.Includes) {
			if slices.Index(order, r) > at {
				t.Errorf("%s comes before %s, which it needs", d.Name, r)
			}
		}
	}
	// The order the old path keeps by role, sequence and placeholders is
	// in the edges: every install after the system nodes, everything placed
	// on Karpenter's pool after the pool (which is Ready only once Karpenter
	// is), and Karpenter never after the pool.
	before := func(a, b string) bool { return slices.Index(order, a) < slices.Index(order, b) }
	provisioners := 0
	for _, d := range defs {
		if component.RoleOf(d, defs) == component.RoleNodeProvisioner {
			provisioners++
			if d.Name != "karpenter" {
				t.Errorf("the NodeProvisioner is %s", d.Name)
			}
		}
		if d.HasInstall && !before(component.SystemNodes, d.Name) {
			t.Errorf("%s does not come after %s: %v", d.Name, component.SystemNodes, order)
		}
		phase, err := component.InstallPhaseOf(d)
		if err != nil {
			t.Fatal(err)
		}
		if phase != component.PhasePlatformPool {
			continue
		}
		if !before(component.PlatformPool, d.Name) || !reaches(g, d.Name, component.PlatformPool) {
			t.Errorf("%s is on the platform pool but does not come after it: %v", d.Name, order)
		}
	}
	if provisioners != 1 {
		t.Errorf("%d NodeProvisioners", provisioners)
	}
	if reaches(g, "karpenter", component.PlatformPool) {
		t.Error("karpenter requires the platform pool, which it makes")
	}
	if !slices.Contains(g.Requires(component.PlatformPool), "karpenter") {
		t.Errorf("the platform pool requires %v, want karpenter, which launches its nodes", g.Requires(component.PlatformPool))
	}
	// istio-ingress-gateway needs istiod and the load balancer controller:
	// it is the last of what it needs.
	if gw, lb := slices.Index(order, "istio-ingress-gateway"), slices.Index(order, "aws-load-balancer-controller"); gw < lb {
		t.Errorf("order %v", order)
	}
}

// reaches reports whether from requires to, directly or through what it
// requires.
func reaches(g *dag.Graph, from, to string) bool {
	seen := map[string]bool{}
	var walk func(string) bool
	walk = func(n string) bool {
		if seen[n] {
			return false
		}
		seen[n] = true
		for _, r := range g.Requires(n) {
			if r == to || walk(r) {
				return true
			}
		}
		return false
	}
	return walk(from)
}
