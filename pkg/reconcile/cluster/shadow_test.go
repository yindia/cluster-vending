package cluster

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	cloudv1alpha1 "github.com/yindia/cluster-vending/api/v1alpha1"
	contract "github.com/yindia/cluster-vending/pkg/component/backend"
	"github.com/yindia/cluster-vending/pkg/config"
	crossplanebackend "github.com/yindia/cluster-vending/pkg/crossplane/backend"
	"github.com/yindia/cluster-vending/pkg/dag"
	"github.com/yindia/cluster-vending/pkg/reconcile"
)

// logRecords keeps every record logged through it, with the attributes
// of its logger.
type logRecords struct {
	mu   sync.Mutex
	recs []slog.Record
}

type recordHandler struct {
	l     *logRecords
	attrs []slog.Attr
}

func (h recordHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h recordHandler) Handle(_ context.Context, r slog.Record) error {
	r = r.Clone()
	r.AddAttrs(h.attrs...)
	h.l.mu.Lock()
	defer h.l.mu.Unlock()
	h.l.recs = append(h.l.recs, r)
	return nil
}
func (h recordHandler) WithAttrs(as []slog.Attr) slog.Handler {
	return recordHandler{l: h.l, attrs: append(slices.Clone(h.attrs), as...)}
}
func (h recordHandler) WithGroup(string) slog.Handler { return h }

func (l *logRecords) logger() *slog.Logger { return slog.New(recordHandler{l: l}) }

// shadow are the records of the component walk's shadow.
func (l *logRecords) shadow() []slog.Record {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []slog.Record
	for _, r := range l.recs {
		if strings.HasPrefix(r.Message, "component walk") {
			out = append(out, r)
		}
	}
	return out
}

// attr is the record's attribute key as text; "" when it has none.
func attr(r slog.Record, key string) string {
	out := ""
	r.Attrs(func(a slog.Attr) bool {
		if a.Key == key {
			out = fmt.Sprint(a.Value.Any())
			return false
		}
		return true
	})
	return out
}

// shadowed is a platform world whose management client counts writes,
// logging into logs, with the component walk in mode over the
// crossplane-helm engine (or factory, when given).
type shadowed struct {
	world
	src    *fakePlatform
	logs   *logRecords
	writes *atomic.Int64
	events *capturedEvents
}

func shadowWorld(t *testing.T, mode config.ComponentWalk, opts ...func(*reconcile.Deps)) shadowed {
	t.Helper()
	logs, writes, events := &logRecords{}, &atomic.Int64{}, &capturedEvents{}
	count := func() { writes.Add(1) }
	setup := func(d *reconcile.Deps) {
		d.Logger, d.Events, d.ComponentWalk = logs.logger(), events, mode
		d.Kube = interceptor.NewClient(d.Kube.(client.WithWatch), interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				count()
				return c.Create(ctx, obj, opts...)
			},
			Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				count()
				return c.Update(ctx, obj, opts...)
			},
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, p client.Patch, opts ...client.PatchOption) error {
				count()
				return c.Patch(ctx, obj, p, opts...)
			},
			Apply: func(ctx context.Context, c client.WithWatch, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
				count()
				return c.Apply(ctx, obj, opts...)
			},
			Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				count()
				return c.Delete(ctx, obj, opts...)
			},
			DeleteAllOf: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteAllOfOption) error {
				count()
				return c.DeleteAllOf(ctx, obj, opts...)
			},
			SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
				count()
				return c.SubResource(sub).Update(ctx, obj, opts...)
			},
			SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, p client.Patch, opts ...client.SubResourcePatchOption) error {
				count()
				return c.SubResource(sub).Patch(ctx, obj, p, opts...)
			},
		})
		if d.Components == nil {
			f, err := crossplanebackend.NewFactory(contract.Deps{Management: d.Kube})
			if err != nil {
				t.Fatal(err)
			}
			d.Components = f
		}
	}
	w, src := platformWorld(t, append([]func(*reconcile.Deps){setup}, opts...)...)
	return shadowed{world: w, src: src, logs: logs, writes: writes, events: events}
}

// countingBackend counts its Status calls.
type countingBackend struct{ calls *atomic.Int64 }

func (b countingBackend) Status(context.Context, contract.Target, contract.Component) (contract.Status, error) {
	b.calls.Add(1)
	return contract.Status{State: dag.Absent}, nil
}
func (countingBackend) Create(context.Context, contract.Target, contract.Component) error { return nil }
func (countingBackend) Update(context.Context, contract.Target, contract.Component) error { return nil }
func (countingBackend) Delete(context.Context, contract.Target, contract.Component) error { return nil }

func countingFactory(t *testing.T, calls *atomic.Int64) *contract.Factory {
	t.Helper()
	r := contract.NewRegistry()
	for _, kind := range contract.Kinds() {
		if err := r.Register(kind, contract.DefaultEngines[kind], func(contract.Deps) (contract.Backend, error) {
			return countingBackend{calls: calls}, nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	f, err := contract.NewFactory(r, nil, contract.Deps{})
	if err != nil {
		t.Fatal(err)
	}
	return f
}

// Off, the walk is not planned: no component status is read and nothing
// is logged about it.
func TestShadowOffWalksNothing(t *testing.T) {
	calls := &atomic.Int64{}
	w := shadowWorld(t, config.ComponentWalkOff, func(d *reconcile.Deps) { d.Components = countingFactory(t, calls) })

	w.settled(t)

	if n := calls.Load(); n != 0 {
		t.Errorf("%d component status reads with the walk off", n)
	}
	if recs := w.logs.shadow(); len(recs) != 0 {
		t.Errorf("shadow logged with the walk off: %v", recs)
	}
}

// A pass in shadow writes exactly what the same pass with the walk off
// writes, reports the same and emits the same events; it logs one line.
func TestShadowWritesNothing(t *testing.T) {
	run := func(mode config.ComponentWalk) (shadowed, string) {
		w := shadowWorld(t, mode)
		w.settled(t)
		w.src.release.Spec.Content.Kubernetes[0].Components[0].Version = "1.3.0"
		p := w.install(t)
		w.deployed(t, "base")
		return w, phases(p) + "|" + phases(w.install(t))
	}
	off, offPhases := run(config.ComponentWalkOff)
	on, onPhases := run(config.ComponentWalkShadow)

	if off.writes.Load() != on.writes.Load() {
		t.Errorf("writes: %d in shadow, %d off", on.writes.Load(), off.writes.Load())
	}
	if onPhases != offPhases {
		t.Errorf("phases in shadow %s, off %s", onPhases, offPhases)
	}
	if len(on.events.reasons) != len(off.events.reasons) {
		t.Errorf("events in shadow %v, off %v", on.events.reasons, off.events.reasons)
	}
	// settled is three passes, then two.
	if recs := on.logs.shadow(); len(recs) != 5 {
		t.Errorf("%d shadow lines for 5 passes: %v", len(recs), recs)
	}
	for _, r := range on.logs.shadow() {
		if attr(r, "mode") != "shadow" || attr(r, "cluster_id") != on.row.ID {
			t.Errorf("record %q: mode=%q cluster_id=%q", r.Message, attr(r, "mode"), attr(r, "cluster_id"))
		}
		if r.Level == slog.LevelWarn {
			t.Errorf("shadow failed: %s %s", r.Message, attr(r, "error"))
		}
	}
}

// The gate writes base, which requires the platform pool by its YAML;
// the pool is not Ready: the walk would have waited, and says so.
func TestShadowLogsAnOrderDisagreement(t *testing.T) {
	w := shadowWorld(t, config.ComponentWalkShadow, func(d *reconcile.Deps) {
		d.NodeGroups.Platform.InstanceFamilies = []string{"m7i"}
	})
	w.src.defs[1].Spec.Requires = []string{"platform-pool"}
	w.helmConfig(t)

	w.install(t)

	if w.release(t, "base") == nil {
		t.Fatal("the gate did not write base")
	}
	recs := w.logs.shadow()
	if len(recs) != 1 || recs[0].Level != slog.LevelInfo {
		t.Fatalf("records %v, want one at Info", recs)
	}
	if order := attr(recs[0], "order"); !strings.Contains(order, "base: written while platform-pool is") {
		t.Errorf("order = %q", order)
	}
}

// base waits for a value (WaitsFor): it and mesh, which requires it, are
// left out of the comparison, each with why.
func TestShadowWaitsForIsNotComparable(t *testing.T) {
	w := shadowWorld(t, config.ComponentWalkShadow)
	w.src.defs[1].Spec.PlatformValues = &runtime.RawExtension{Raw: []byte(`{"endpoint":"${cluster.endpoint}"}`)}
	w.helmConfig(t)

	w.install(t)

	recs := w.logs.shadow()
	if len(recs) != 1 {
		t.Fatalf("records %v, want one", recs)
	}
	nc := attr(recs[0], "not_comparable")
	if !strings.Contains(nc, "base: ") || !strings.Contains(nc, "wait for") || !strings.Contains(nc, "mesh: requires base") {
		t.Errorf("not_comparable = %q", nc)
	}
	if recs[0].Level != slog.LevelDebug {
		t.Errorf("level %s with nothing compared, want Debug", recs[0].Level)
	}
}

// A shadow that cannot plan (a component named like an infrastructure
// node, which the graph refuses) is a warning: the pass is the same.
func TestShadowFailureDoesNotFailThePass(t *testing.T) {
	run := func(mode config.ComponentWalk) (shadowed, string) {
		w := shadowWorld(t, mode)
		w.src.release.Spec.Content.Kubernetes[0].Components[0].Name = "cluster"
		w.src.defs[1] = platformDef("cluster")
		w.src.defs[0].Spec.Requires = nil
		w.helmConfig(t)
		return w, phases(w.install(t))
	}
	off, offPhases := run(config.ComponentWalkOff)
	on, onPhases := run(config.ComponentWalkShadow)

	if onPhases != offPhases || on.writes.Load() != off.writes.Load() {
		t.Errorf("shadow changed the pass: %s (%d writes), off %s (%d)", onPhases, on.writes.Load(), offPhases, off.writes.Load())
	}
	recs := on.logs.shadow()
	if len(recs) != 1 || recs[0].Level != slog.LevelWarn || attr(recs[0], "error") == "" {
		t.Fatalf("records %v, want one warning with the error", recs)
	}
}

// stateBackend is a crossplane engine whose every component is in state.
type stateBackend struct{ state contract.Status }

func (b stateBackend) Status(context.Context, contract.Target, contract.Component) (contract.Status, error) {
	return b.state, nil
}
func (stateBackend) Create(context.Context, contract.Target, contract.Component) error { return nil }
func (stateBackend) Update(context.Context, contract.Target, contract.Component) error { return nil }
func (stateBackend) Delete(context.Context, contract.Target, contract.Component) error { return nil }

// crossplaneFactory is the crossplane-helm engine for helm, b for
// crossplane, and none for the other kinds.
func crossplaneFactory(t *testing.T, kube client.Client, b contract.Backend) *contract.Factory {
	t.Helper()
	r := contract.NewRegistry()
	if err := r.Register(contract.KindHelm, contract.EngineCrossplaneHelm, crossplanebackend.New); err != nil {
		t.Fatal(err)
	}
	if err := r.Register(contract.KindCrossplane, contract.EngineCrossplane, func(contract.Deps) (contract.Backend, error) {
		return b, nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []contract.Kind{contract.KindAddon, contract.KindManifests} {
		u := crossplanebackend.Unavailable{Kind: kind}
		if err := r.Register(kind, contract.DefaultEngines[kind], func(contract.Deps) (contract.Backend, error) { return u, nil }); err != nil {
			t.Fatal(err)
		}
	}
	f, err := contract.NewFactory(r, nil, contract.Deps{Management: kube})
	if err != nil {
		t.Fatal(err)
	}
	return f
}

// podIdentityBase gives base a pod identity role: its plan has IAM. The
// cluster's Pod Identity agent is Ready, so neither the gate nor the walk
// waits for it.
func podIdentityBase(t *testing.T, w shadowed) {
	t.Helper()
	w.podIdentityAgentAddon(t, true)
	w.src.defs[1].Spec.CloudResources = &cloudv1alpha1.ComponentCloudResources{IAMRole: &cloudv1alpha1.ComponentIAMRole{
		Access:            cloudv1alpha1.ComponentIAMAccessPodIdentity,
		ServiceAccounts:   []cloudv1alpha1.ComponentServiceAccount{{Namespace: "base-system", Name: "base"}},
		ManagedPolicyARNs: []string{"arn:aws:iam::aws:policy/ReadOnlyAccess"}}}
}

// Without a crossplane engine (Unavailable, as this build's factory has
// until one is registered), base's cloud node is Unknown: the shadow says
// it is not judged, and that is no disagreement.
func TestShadowCloudNodeWithoutEngineIsByDesign(t *testing.T) {
	w := shadowWorld(t, config.ComponentWalkShadow, func(d *reconcile.Deps) {
		d.Components = crossplaneFactory(t, d.Kube, crossplanebackend.Unavailable{Kind: contract.KindCrossplane})
	})
	podIdentityBase(t, w)
	w.helmConfig(t)

	w.install(t)

	recs := w.logs.shadow()
	if len(recs) != 1 || recs[0].Level != slog.LevelDebug {
		t.Fatalf("records %v, want one at Debug", recs)
	}
	if d := attr(recs[0], "by_design"); !strings.Contains(d, "base/cloud-resources: not judged") {
		t.Errorf("by_design = %q", d)
	}
	if nc := attr(recs[0], "not_comparable"); strings.Contains(nc, "base") {
		t.Errorf("not_comparable = %q", nc)
	}
}

// With a crossplane engine that reads the cloud node Failed while the
// gate sees no IAM failure, the shadow logs a state disagreement.
func TestShadowCloudNodeStateDisagreement(t *testing.T) {
	w := shadowWorld(t, config.ComponentWalkShadow, func(d *reconcile.Deps) {
		d.Components = crossplaneFactory(t, d.Kube, stateBackend{state: contract.Status{State: dag.Failed, Reason: "Role: denied"}})
	})
	podIdentityBase(t, w)
	w.helmConfig(t)

	w.install(t)

	recs := w.logs.shadow()
	if len(recs) != 1 || recs[0].Level != slog.LevelInfo {
		t.Fatalf("records %v, want one at Info", recs)
	}
	if st := attr(recs[0], "state"); !strings.Contains(st, "base/cloud-resources: gate not failed, walk Failed (Role: denied)") {
		t.Errorf("state = %q", st)
	}
}

// A Ready cloud node, as the gate sees it, agrees.
func TestShadowCloudNodeReadyAgrees(t *testing.T) {
	w := shadowWorld(t, config.ComponentWalkShadow, func(d *reconcile.Deps) {
		d.Components = crossplaneFactory(t, d.Kube, stateBackend{state: contract.Status{State: dag.Ready}})
	})
	podIdentityBase(t, w)
	w.helmConfig(t)

	w.install(t)

	recs := w.logs.shadow()
	if len(recs) != 1 {
		t.Fatalf("records %v, want one", recs)
	}
	if st := attr(recs[0], "state"); strings.Contains(st, "cloud-resources") {
		t.Errorf("state = %q", st)
	}
	if o := attr(recs[0], "order"); strings.Contains(o, "cloud-resources") {
		t.Errorf("order = %q", o)
	}
}
