package walk

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/yindia/cluster-vending/pkg/component/backend"
	"github.com/yindia/cluster-vending/pkg/dag"
)

// A pass refuses input it cannot walk safely, before it reads or acts on
// anything.
func TestRunRefusesBadInput(t *testing.T) {
	tests := []struct {
		name string
		edit func(fx *fixture, in *Input)
		want string
	}{
		{"no graph", func(_ *fixture, in *Input) { in.Graph = nil }, "no graph"},
		{"a component neither desired nor removed", func(_ *fixture, in *Input) { delete(in.Desired, "coredns") },
			"coredns is in the graph but neither desired nor removed"},
		{"a component both desired and removed", func(fx *fixture, in *Input) {
			in.Removed = map[string]backend.Component{"coredns": fx.desired["coredns"]}
		}, "coredns is both desired and removed"},
		{"a component not in the graph", func(_ *fixture, in *Input) { in.Desired["istio"] = comp("istio", backend.KindHelm, "1") },
			"istio is not in the graph"},
		{"a component for an external node", func(_ *fixture, in *Input) {
			in.Desired["system-nodes"] = comp("system-nodes", backend.KindAddon, "1")
		}, "system-nodes is not a component"},
		{"a component for a bundle", func(_ *fixture, in *Input) {
			in.Desired["observability"] = comp("observability", backend.KindHelm, "1")
		}, "observability is not a component"},
		{"a name that differs", func(_ *fixture, in *Input) { in.Desired["coredns"] = comp("dns", backend.KindAddon, "1") },
			`coredns: the component is named "dns"`},
		{"a state for a component", func(_ *fixture, in *Input) { in.External["coredns"] = dag.Ready },
			"coredns is not an external node"},
		{"a kind with no backend", func(_ *fixture, in *Input) { in.Desired["coredns"] = comp("coredns", "bogus", "1") },
			"coredns: no install kind bogus"},
		{"a spec that cannot be digested", func(_ *fixture, in *Input) {
			c := comp("coredns", backend.KindAddon, "1")
			c.Values = map[string]any{"f": func() {}}
			in.Desired["coredns"] = c
		}, "coredns: digest"},
		{"a desired component on a removed one", func(fx *fixture, in *Input) {
			in.Removed = map[string]backend.Component{"metrics": fx.desired["metrics"]}
			delete(in.Desired, "metrics")
		}, "dashboards requires metrics, which is being removed"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fx := newFixture(t, catalog)
			in := fx.input()
			tt.edit(fx, &in)
			_, err := Run(t.Context(), fx.f, in)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("err = %v, want %q", err, tt.want)
			}
			for k, n := range fx.w.calls {
				t.Errorf("%s called %d times on bad input", k, n)
			}
		})
	}
}

// A pass whose context ends returns its error and records no failure.
func TestRunCanceled(t *testing.T) {
	fx := newFixture(t, catalog)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	in := fx.input()
	_, err := Run(ctx, fx.f, in)
	if err == nil || !strings.Contains(err.Error(), "context canceled") {
		t.Fatalf("err = %v, want context canceled", err)
	}
}

// Key is stable for equal specs, whatever the order of their maps, and
// changes with the spec.
func TestKey(t *testing.T) {
	a := comp("x", backend.KindHelm, "1")
	a.Values = map[string]any{"a": 1, "b": map[string]any{"c": 2, "d": 3}}
	b := comp("x", backend.KindHelm, "1")
	b.Values = map[string]any{"b": map[string]any{"d": 3, "c": 2}, "a": 1}
	ka, err := Key(a)
	if err != nil {
		t.Fatal(err)
	}
	kb, _ := Key(b)
	if ka != kb {
		t.Errorf("equal specs have keys %s and %s", ka, kb)
	}
	kc, _ := Key(comp("x", backend.KindHelm, "2"))
	if kc == ka {
		t.Error("a new version has the same key")
	}
}

// The walk never mutates what it is given.
func TestRunLeavesInputAlone(t *testing.T) {
	fx := newFixture(t, small)
	fx.retries = map[string]backend.Retry{"gone": {Key: "k", Attempts: 1}}
	in := fx.input()
	before := fmt.Sprint(in.Desired, in.Removed, in.External, in.Retries)
	res, err := Run(t.Context(), fx.f, in)
	if err != nil {
		t.Fatal(err)
	}
	if after := fmt.Sprint(in.Desired, in.Removed, in.External, in.Retries); after != before {
		t.Errorf("input changed:\n%s\n%s", before, after)
	}
	if _, ok := res.Retries["gone"]; ok {
		t.Error("retry of a node no longer in the cluster kept")
	}
}
