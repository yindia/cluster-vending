package catalog

import (
	"slices"
	"testing"

	"github.com/yindia/cluster-vending/pkg/component"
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
		for _, r := range append(slices.Clone(d.Requires), d.Includes...) {
			if slices.Index(order, r) > at {
				t.Errorf("%s comes before %s, which it needs", d.Name, r)
			}
		}
	}
	// istio-ingress-gateway needs istiod and the load balancer controller:
	// it is the last of what it needs.
	if gw, lb := slices.Index(order, "istio-ingress-gateway"), slices.Index(order, "aws-load-balancer-controller"); gw < lb {
		t.Errorf("order %v", order)
	}
}
