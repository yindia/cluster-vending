package backend

import (
	"testing"

	contract "github.com/yindia/cluster-vending/pkg/component/backend"
	"github.com/yindia/cluster-vending/pkg/component/backend/backendtest"
	crossplaneaws "github.com/yindia/cluster-vending/pkg/crossplane/aws"
	"github.com/yindia/cluster-vending/pkg/dag"
)

func newEnv(t *testing.T) (world, *Helm) {
	t.Helper()
	w := newWorld(t)
	b, err := New(contract.Deps{Management: w.kube})
	if err != nil {
		t.Fatal(err)
	}
	return w, b.(*Helm)
}

func harness(t *testing.T, component func(string) contract.Component) backendtest.Harness {
	return backendtest.Harness{
		New: func() backendtest.Env {
			w, h := newEnv(t)
			return backendtest.Env{Backend: h, Settle: w.Settle}
		},
		Target: reachable, Unreachable: unreachable,
		Component: component,
		Change: func(c contract.Component) contract.Component {
			c.Version = "1.1.0"
			return c
		},
		Fail: failComponent,
	}
}

// The engine meets the contract every engine must.
func TestHelmMeetsTheContract(t *testing.T) {
	backendtest.Run(t, harness(t, helmComponent))
}

// A Failed component is tried again by an Update with the same spec: the
// walk's retry (backendtest's "retry after failed" check, run here until
// the harness carries Fail).
func TestUpdateRetriesAFailedRelease(t *testing.T) {
	for name, component := range map[string]func(string) contract.Component{
		"one chart": helmComponent, "with CRDs": func(n string) contract.Component { return withCRDs(helmComponent(n)) },
	} {
		t.Run(name, func(t *testing.T) {
			w, h := newEnv(t)
			ctx := t.Context()
			e := backendtest.Env{Backend: h, Settle: w.Settle}
			c := component("a")
			for range 2 {
				must(t, h.Update(ctx, reachable, c))
				must(t, w.Settle(ctx))
			}
			must(t, failComponent(ctx, e, reachable, c))
			if s, err := h.Status(ctx, reachable, c); err != nil || s.State != dag.Failed {
				t.Fatalf("Status after Fail = %+v (%v), want Failed", s, err)
			}
			must(t, w.Settle(ctx))
			if s, _ := h.Status(ctx, reachable, c); s.State != dag.Failed {
				t.Fatalf("a failed Release came back without a retry: %+v", s)
			}
			must(t, h.Update(ctx, reachable, c))
			must(t, w.Settle(ctx))
			if s, err := h.Status(ctx, reachable, c); err != nil || s.State != dag.Ready {
				t.Errorf("Status after Update and Settle = %+v (%v), want Ready", s, err)
			}
		})
	}
}

// The engine registers as the helm kind's crossplane-helm engine, and a
// factory builds it as the default.
func TestRegister(t *testing.T) {
	r := contract.NewRegistry()
	if err := Register(r); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []contract.Kind{contract.KindCrossplane, contract.KindAddon, contract.KindManifests} {
		if err := r.Register(kind, contract.DefaultEngines[kind], func(contract.Deps) (contract.Backend, error) {
			return backendtest.NewMemory(), nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	w := newWorld(t)
	f, err := contract.NewFactory(r, nil, contract.Deps{Management: w.kube})
	if err != nil {
		t.Fatal(err)
	}
	b, err := f.For(contract.KindHelm)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := b.(*Helm); !ok {
		t.Errorf("the helm kind's default engine is %T, want *Helm", b)
	}
	if _, err := New(contract.Deps{}); err == nil {
		t.Error("New without a management client is no error")
	}
}

// A component with a chart of CRDs: the CRDs Release first, the chart once
// it is deployed (the next Update), each step reported so the walk acts.
func TestCRDsChartGoesFirst(t *testing.T) {
	w, h := newEnv(t)
	ctx := t.Context()
	c := withCRDs(helmComponent("istio"))
	crds := crossplaneaws.HelmReleaseObjectName(reachable.Prefix, crossplaneaws.CRDsReleaseName("istio"))
	main := crossplaneaws.HelmReleaseObjectName(reachable.Prefix, "istio")
	state := func(when string, want dag.State) {
		t.Helper()
		s, err := h.Status(ctx, reachable, c)
		if err != nil || s.State != want {
			t.Fatalf("%s: Status = %+v (%v), want %s", when, s, err, want)
		}
	}

	if err := h.Create(ctx, reachable, c); err != nil {
		t.Fatal(err)
	}
	if w.get(t, crds) == nil || w.get(t, main) != nil {
		t.Fatal("Create wrote the chart before its CRDs were deployed, or not the CRDs")
	}
	state("after Create", dag.Progressing)
	must(t, w.Settle(ctx))
	state("CRDs deployed", dag.OutOfDate)
	must(t, h.Update(ctx, reachable, c))
	if w.get(t, main) == nil {
		t.Fatal("Update did not write the chart once its CRDs were deployed")
	}
	state("chart written", dag.Progressing)
	must(t, w.Settle(ctx))
	state("both deployed", dag.Ready)

	// Deletion goes the other way: the chart, then its CRDs.
	must(t, h.Delete(ctx, reachable, c))
	if w.get(t, crds).GetDeletionTimestamp() != nil {
		t.Fatal("the CRDs Release was deleted while the chart was there")
	}
	state("chart deleting", dag.Progressing)
	must(t, w.Settle(ctx))
	must(t, h.Delete(ctx, reachable, c))
	must(t, w.Settle(ctx))
	state("both deleted", dag.Absent)
}

// A Release the component no longer has (its CRDs chart was dropped) is
// removed by the next Update; meanwhile the component is OutOfDate.
func TestDroppedReleaseGoes(t *testing.T) {
	w, h := newEnv(t)
	ctx := t.Context()
	c := withCRDs(helmComponent("istio"))
	for range 2 {
		must(t, h.Update(ctx, reachable, c))
		must(t, w.Settle(ctx))
	}
	plain := helmComponent("istio")
	s, err := h.Status(ctx, reachable, plain)
	if err != nil || s.State != dag.OutOfDate {
		t.Fatalf("Status without the CRDs chart = %+v (%v), want OutOfDate", s, err)
	}
	must(t, h.Update(ctx, reachable, plain))
	must(t, w.Settle(ctx))
	if w.get(t, crossplaneaws.HelmReleaseObjectName(reachable.Prefix, "istio-crds")) != nil {
		t.Error("the dropped CRDs Release is still there")
	}
	if s, err := h.Status(ctx, reachable, plain); err != nil || s.State != dag.Ready {
		t.Errorf("Status = %+v (%v), want Ready", s, err)
	}
}

// A component without a Helm spec, or of another kind, is refused.
func TestRefusesWhatIsNoHelmComponent(t *testing.T) {
	_, h := newEnv(t)
	c := helmComponent("a")
	c.Helm = nil
	if err := h.Create(t.Context(), reachable, c); err == nil {
		t.Error("Create of a component without charts is no error")
	}
	c = helmComponent("a")
	c.Kind = contract.KindAddon
	if s, err := h.Status(t.Context(), reachable, c); err == nil || s.State != dag.Unknown {
		t.Errorf("Status of an add-on = %+v (%v), want Unknown and an error", s, err)
	}
}

// Writes to an unreachable management API are Transient: they back off
// without counting toward giving up.
func TestUnreachableWritesAreTransient(t *testing.T) {
	_, h := newEnv(t)
	for name, err := range map[string]error{
		"Create": h.Create(t.Context(), unreachable, helmComponent("a")),
		"Delete": h.Delete(t.Context(), unreachable, helmComponent("a")),
	} {
		if err == nil || !contract.IsTransient(err) {
			t.Errorf("%s on an unreachable cluster = %v, want a Transient error", name, err)
		}
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
