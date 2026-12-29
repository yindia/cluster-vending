package walk

import (
	"fmt"
	"testing"

	"github.com/yindia/cluster-vending/pkg/component/backend"
	"github.com/yindia/cluster-vending/pkg/dag"
)

// wide is many components in layers, each requiring two of the layer
// below, of every kind: more than the parallel bound in each step.
func wide() ([]dag.Node, map[string]backend.Kind) {
	const layers, perLayer = 5, 40
	nodes := []dag.Node{
		{Name: "cluster", External: true},
		{Name: "system-nodes", External: true, Requires: []string{"cluster"}},
	}
	kinds := map[string]backend.Kind{}
	for l := range layers {
		for i := range perLayer {
			n := dag.Node{Name: fmt.Sprintf("c%d-%02d", l, i), Requires: []string{"system-nodes"}}
			if l > 0 {
				n.Requires = []string{fmt.Sprintf("c%d-%02d", l-1, i), fmt.Sprintf("c%d-%02d", l-1, (i+1)%perLayer)}
			}
			nodes = append(nodes, n)
			kinds[n.Name] = backend.Kinds()[i%len(backend.Kinds())]
		}
	}
	return nodes, kinds
}

// Many nodes install, then uninstall, a layer a pass, with the calls of a
// step running at the same time (run with -race).
func TestManyNodesInParallel(t *testing.T) {
	fx := newFixture(t, wide)
	for pass := range 5 {
		res := fx.pass()
		if len(res.Step.Create) != 40 {
			t.Fatalf("pass %d created %d, want a layer of 40", pass+1, len(res.Step.Create))
		}
		fx.settle()
	}
	if res := fx.pass(); !res.Step.Done {
		t.Fatalf("install not done: %+v", res.Step)
	}

	for n := range fx.desired {
		fx.remove(n)
	}
	for pass := range 5 {
		res := fx.pass()
		if len(res.Step.Delete) != 40 {
			t.Fatalf("uninstall pass %d deleted %d, want 40", pass+1, len(res.Step.Delete))
		}
		fx.settle()
	}
	if res := fx.pass(); !res.Step.Done {
		t.Fatalf("uninstall not done: %+v", res.Step)
	}
}
