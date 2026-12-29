package walk

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/yindia/cluster-vending/pkg/component/backend"
	"github.com/yindia/cluster-vending/pkg/component/backend/backendtest"
	"github.com/yindia/cluster-vending/pkg/dag"
)

var t0 = time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)

// world is backendtest.Memory with errors to inject and the calls counted,
// registered as every kind's engine.
type world struct {
	mem *backendtest.Memory

	mu    sync.Mutex
	errs  map[string]error // "create/name"
	calls map[string]int   // "create/name"
}

func newWorld() *world {
	return &world{mem: backendtest.NewMemory(), errs: map[string]error{}, calls: map[string]int{}}
}

func (w *world) call(op, name string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.calls[op+"/"+name]++
	return w.errs[op+"/"+name]
}

func (w *world) fail(op, name string, err error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if err == nil {
		delete(w.errs, op+"/"+name)
		return
	}
	w.errs[op+"/"+name] = err
}

func (w *world) count(op, name string) int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.calls[op+"/"+name]
}

func (w *world) Status(ctx context.Context, t backend.Target, c backend.Component) (backend.Status, error) {
	if err := w.call("status", c.Name); err != nil {
		// Absent with an error: the walk must still take it as Unknown.
		return backend.Status{State: dag.Absent}, err
	}
	return w.mem.Status(ctx, t, c)
}

func (w *world) Create(ctx context.Context, t backend.Target, c backend.Component) error {
	if err := w.call("create", c.Name); err != nil {
		return err
	}
	return w.mem.Create(ctx, t, c)
}

func (w *world) Update(ctx context.Context, t backend.Target, c backend.Component) error {
	if err := w.call("update", c.Name); err != nil {
		return err
	}
	return w.mem.Update(ctx, t, c)
}

func (w *world) Delete(ctx context.Context, t backend.Target, c backend.Component) error {
	if err := w.call("delete", c.Name); err != nil {
		return err
	}
	return w.mem.Delete(ctx, t, c)
}

func (w *world) factory(t *testing.T) *backend.Factory {
	t.Helper()
	r := backend.NewRegistry()
	for _, kind := range backend.Kinds() {
		if err := r.Register(kind, backend.DefaultEngines[kind], func(backend.Deps) (backend.Backend, error) { return w, nil }); err != nil {
			t.Fatal(err)
		}
	}
	f, err := backend.NewFactory(r, nil, backend.Deps{})
	if err != nil {
		t.Fatal(err)
	}
	return f
}

// catalog is a cluster: the infrastructure, two add-ons on the node group,
// cert-manager on both, an app on it, two charts in a bundle and dashboards
// on the bundle and cert-manager. Order:
// cluster, system-nodes, coredns, logs, metrics, observability, vpc-cni,
// cert-manager, app, dashboards.
func catalog() ([]dag.Node, map[string]backend.Kind) {
	nodes := []dag.Node{
		{Name: "cluster", External: true},
		{Name: "system-nodes", External: true, Requires: []string{"cluster"}},
		{Name: "vpc-cni", Requires: []string{"system-nodes"}},
		{Name: "coredns", Requires: []string{"system-nodes"}},
		{Name: "cert-manager", Requires: []string{"vpc-cni", "coredns"}},
		{Name: "app", Requires: []string{"cert-manager"}},
		{Name: "metrics", Requires: []string{"system-nodes"}},
		{Name: "logs", Requires: []string{"system-nodes"}},
		{Name: "observability", Bundle: true, Requires: []string{"metrics", "logs"}},
		{Name: "dashboards", Requires: []string{"observability", "cert-manager"}},
	}
	kinds := map[string]backend.Kind{
		"vpc-cni": backend.KindAddon, "coredns": backend.KindAddon,
		"cert-manager": backend.KindHelm, "metrics": backend.KindHelm, "logs": backend.KindHelm,
		"app": backend.KindManifests, "dashboards": backend.KindManifests,
	}
	return nodes, kinds
}

// fixture is one cluster's passes: what it should have, its world and its
// clock.
type fixture struct {
	t        *testing.T
	w        *world
	f        *backend.Factory
	g        *dag.Graph
	desired  map[string]backend.Component
	removed  map[string]backend.Component
	external map[string]dag.State
	retries  map[string]backend.Retry
	policy   backend.RetryPolicy
	target   backend.Target
	now      time.Time
}

func newFixture(t *testing.T, cat func() ([]dag.Node, map[string]backend.Kind)) *fixture {
	t.Helper()
	nodes, kinds := cat()
	g, err := dag.Build(nodes)
	if err != nil {
		t.Fatal(err)
	}
	w := newWorld()
	fx := &fixture{
		t: t, w: w, f: w.factory(t), g: g,
		desired:  map[string]backend.Component{},
		removed:  map[string]backend.Component{},
		external: map[string]dag.State{},
		target:   backend.Target{TenantID: "t1", ClusterID: "c1", Namespace: "tenant-t1"},
		now:      t0,
	}
	for _, n := range nodes {
		switch {
		case n.External:
			fx.external[n.Name] = dag.Ready
		case !n.Bundle:
			fx.desired[n.Name] = comp(n.Name, kinds[n.Name], "1")
		}
	}
	return fx
}

func comp(name string, kind backend.Kind, version string) backend.Component {
	return backend.Component{Name: name, Kind: kind, Namespace: "kube-system", Version: version, Values: map[string]any{"replicas": 2}}
}

func (fx *fixture) input() Input {
	return Input{
		Graph: fx.g, Desired: fx.desired, Removed: fx.removed, External: fx.external,
		Retries: fx.retries, Target: fx.target, Policy: fx.policy, Now: fx.now,
	}
}

// pass runs one pass and keeps its retries for the next, as the caller
// keeps them on the owner's status.
func (fx *fixture) pass() Result {
	fx.t.Helper()
	res, err := Run(fx.t.Context(), fx.f, fx.input())
	if err != nil {
		fx.t.Fatal(err)
	}
	fx.retries = res.Retries
	return res
}

func (fx *fixture) settle() {
	fx.t.Helper()
	if err := fx.w.mem.Settle(fx.t.Context()); err != nil {
		fx.t.Fatal(err)
	}
}

// remove takes names out of what the cluster should have; their
// definitions stay in the graph until they are gone.
func (fx *fixture) remove(names ...string) {
	for _, n := range names {
		fx.removed[n] = fx.desired[n]
		delete(fx.desired, n)
	}
}

// install runs passes, settling after each, until the cluster is done.
func (fx *fixture) install() {
	fx.t.Helper()
	for range 10 {
		if fx.pass().Step.Done {
			return
		}
		fx.settle()
	}
	fx.t.Fatal("not done after 10 passes")
}

func (fx *fixture) state(name string) dag.State {
	fx.t.Helper()
	c, ok := fx.desired[name]
	if !ok {
		c = fx.removed[name]
	}
	s, err := fx.w.mem.Status(fx.t.Context(), fx.target, c)
	if err != nil {
		fx.t.Fatal(err)
	}
	return s.State
}

func eq(t *testing.T, what string, got, want []string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Errorf("%s = %v, want %v", what, got, want)
	}
}

func eqv(t *testing.T, what string, got, want any) {
	t.Helper()
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("%s = %v, want %v", what, got, want)
	}
}
