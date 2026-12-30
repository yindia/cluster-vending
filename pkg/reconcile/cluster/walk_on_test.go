package cluster

import (
	"context"
	"google.golang.org/protobuf/encoding/protojson"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"

	cloudv1alpha1 "github.com/yindia/cluster-vending/api/v1alpha1"
	contract "github.com/yindia/cluster-vending/pkg/component/backend"
	"github.com/yindia/cluster-vending/pkg/config"
	crossplaneaws "github.com/yindia/cluster-vending/pkg/crossplane/aws"
	crossplanebackend "github.com/yindia/cluster-vending/pkg/crossplane/backend"
	"github.com/yindia/cluster-vending/pkg/crossplane/managed"
	"github.com/yindia/cluster-vending/pkg/dag"
	"github.com/yindia/cluster-vending/pkg/database/model"
	cloudv1 "github.com/yindia/cluster-vending/pkg/gen/go/cloud/v1"
	"github.com/yindia/cluster-vending/pkg/helmrel"
	"github.com/yindia/cluster-vending/pkg/reconcile"
	"github.com/yindia/cluster-vending/pkg/reconcile/walk"
)

// walkOnOpts are the deps of a world with --component-walk=on over this
// build's engines (the management client the world has).
func walkOnOpts(t *testing.T) func(*reconcile.Deps) {
	t.Helper()
	return func(d *reconcile.Deps) {
		d.ComponentWalk = config.ComponentWalkOn
		f, err := crossplanebackend.NewFactory(contract.Deps{Management: d.Kube})
		if err != nil {
			t.Fatal(err)
		}
		d.Components = f
	}
}

// at sets the pass clock for the rest of the test.
func at(t *testing.T, when time.Time) {
	t.Helper()
	was := now
	now = func() time.Time { return when }
	t.Cleanup(func() { now = was })
}

// passNotes is w.pass with the notes (events) the pass made.
func (w world) passNotes(t *testing.T, row *model.Cluster) (*model.Cluster, []reconcile.Note) {
	t.Helper()
	ctx := reconcile.WithNotes(t.Context())
	p, err := w.svc.installPlatform(ctx, row)
	if err != nil {
		t.Fatal(err)
	}
	st := &cloudv1.ClusterStatus{}
	withPlatform(st, p)
	if row.Status, err = Encode(st); err != nil {
		t.Fatal(err)
	}
	return row, reconcile.Notes(ctx)
}

func storedComponent(row *model.Cluster, name string) *cloudv1.PlatformComponent {
	for _, c := range storedPlatform(row).components {
		if c.GetName() == name {
			return c
		}
	}
	return nil
}

// Two components that do not require each other go in the same pass with
// the walk on; the Helm gate (off) runs one at a time, base first by its
// sequence.
func TestWalkOnInstallsIndependentComponentsTogether(t *testing.T) {
	run := func(mode config.ComponentWalk) (base, mesh bool) {
		var opts []func(*reconcile.Deps)
		if mode == config.ComponentWalkOn {
			opts = append(opts, walkOnOpts(t))
		}
		w, src := platformWorld(t, opts...)
		src.defs[0].Spec.Requires = nil
		src.defs[1].Spec.Sequence = ptr.To(int32(0))
		w.helmConfig(t)
		w.install(t)
		return w.release(t, "base") != nil, w.release(t, "mesh") != nil
	}
	if base, mesh := run(config.ComponentWalkOff); !base || mesh {
		t.Fatalf("off: base %v, mesh %v; want base alone", base, mesh)
	}
	if base, mesh := run(config.ComponentWalkOn); !base || !mesh {
		t.Errorf("on: base %v, mesh %v; want both in one pass", base, mesh)
	}
}

// mesh requires base: the walk writes base first, holds mesh with its
// reason until base is Ready, then writes mesh.
func TestWalkOnInstallsInDAGOrder(t *testing.T) {
	w, _ := platformWorld(t, walkOnOpts(t))
	w.helmConfig(t)
	row := w.cluster(t)

	row = w.pass(t, row)
	if w.release(t, "base") == nil || w.release(t, "mesh") != nil {
		t.Fatal("first pass: want base written, mesh held")
	}
	mesh := storedComponent(row, "mesh")
	if mesh.GetPhase() != cloudv1.ComponentPhase_COMPONENT_PHASE_PENDING || !strings.HasPrefix(mesh.GetMessage(), "waiting for base") ||
		strings.Contains(mesh.GetMessage(), oneHelmOperation) {
		t.Fatalf("mesh = %s %q, want PENDING waiting for base", mesh.GetPhase(), mesh.GetMessage())
	}

	row = w.pass(t, row)
	if w.release(t, "mesh") != nil {
		t.Fatal("mesh written while base is not deployed")
	}

	w.deployed(t, "base")
	row = w.pass(t, row)
	if w.release(t, "mesh") == nil {
		t.Fatal("mesh not written once base is Ready")
	}
	w.deployed(t, "mesh")
	row = w.pass(t, row)
	if got := phases(storedPlatform(row)); got != "base=READY,mesh=READY" {
		t.Errorf("phases = %s", got)
	}
}

// A component that requires the platform pool is not written before the
// pool is Ready, and says it waits for it; what requires it waits too.
func TestWalkOnWaitsForThePlatformPool(t *testing.T) {
	w, src := platformWorld(t, walkOnOpts(t), func(d *reconcile.Deps) {
		d.NodeGroups.Platform.InstanceFamilies = []string{"m7i"}
	})
	src.defs[1].Spec.Requires = []string{"platform-pool"}
	w.helmConfig(t)

	row := w.pass(t, w.cluster(t))
	row = w.pass(t, row)

	if w.release(t, "base") != nil || w.release(t, "mesh") != nil {
		t.Fatal("a chart was written before the platform pool is Ready")
	}
	if base := storedComponent(row, "base"); !strings.Contains(base.GetMessage(), "platform-pool") ||
		base.GetPhase() != cloudv1.ComponentPhase_COMPONENT_PHASE_PENDING {
		t.Errorf("base = %s %q, want PENDING waiting for platform-pool", base.GetPhase(), base.GetMessage())
	}
}

// karpenterWorld is platformWorld with karpenter, the NodeProvisioner on
// the system nodes, pinned, and base on the platform pool.
func karpenterWorld(t *testing.T, opts ...func(*reconcile.Deps)) world {
	t.Helper()
	w, src := platformWorld(t, opts...)
	karpenter := platformDef("karpenter", "system-nodes")
	karpenter.Spec.Role, karpenter.Spec.Sequence = cloudv1alpha1.ComponentRoleNodeProvisioner, ptr.To(int32(0))
	src.defs = append(src.defs, karpenter)
	src.defs[1].Spec.Requires = []string{"platform-pool"}
	k := &src.release.Spec.Content.Kubernetes[0]
	k.Components = append(k.Components, cloudv1alpha1.ComponentPin{Name: "karpenter", Version: "1.0.0"})
	w.helmConfig(t)
	return w
}

// The platform pool requires the NodeProvisioner in the graph: a component
// on the pool waits for Karpenter through it, even while the pool reads
// Ready (a cluster without the platform's pool), and is written once
// Karpenter is Ready; what requires it waits too.
func TestWalkOnPoolComponentsWaitForTheNodeProvisioner(t *testing.T) {
	w := karpenterWorld(t, walkOnOpts(t))
	row := w.cluster(t)

	for range 2 {
		row = w.pass(t, row)
		if w.release(t, "karpenter") == nil || w.release(t, "base") != nil || w.release(t, "mesh") != nil {
			t.Fatal("want karpenter written, base and mesh held until it is Ready")
		}
	}
	if base := storedComponent(row, "base"); base.GetPhase() != cloudv1.ComponentPhase_COMPONENT_PHASE_PENDING {
		t.Errorf("base = %s %q, want PENDING", base.GetPhase(), base.GetMessage())
	}

	w.deployed(t, "karpenter")
	row = w.pass(t, row)
	if w.release(t, "base") == nil || w.release(t, "mesh") != nil {
		t.Fatal("base not written once karpenter is Ready (or mesh before base)")
	}
}

// With the platform's pool on, a pool component waits for both: Karpenter
// Ready and the pool not yet Ready still holds it.
func TestWalkOnPoolComponentsWaitForKarpenterAndThePool(t *testing.T) {
	w := karpenterWorld(t, walkOnOpts(t), func(d *reconcile.Deps) {
		d.NodeGroups.Platform.InstanceFamilies = []string{"m7i"}
	})
	row := w.pass(t, w.cluster(t))
	w.deployed(t, "karpenter")
	for range 2 {
		row = w.pass(t, row)
	}

	if w.release(t, "base") != nil || w.release(t, "mesh") != nil {
		t.Fatal("a pool chart was written before the platform pool is Ready")
	}
	if base := storedComponent(row, "base"); !strings.Contains(base.GetMessage(), "platform-pool") {
		t.Errorf("base = %s %q, want waiting for platform-pool", base.GetPhase(), base.GetMessage())
	}
}

// The catalog change still lets one changed definition through at a time
// with the walk on: base first, mesh once base settled.
func TestWalkOnCatalogChangeOneAtATime(t *testing.T) {
	w, cp, row := catalogClusterWorld(t, walkOnOpts(t))
	cp.setValues(t, "base", `{"replicas": 2}`)
	cp.setValues(t, "mesh", `{"replicas": 3}`)

	row = w.pass(t, row)
	if b, m := w.replicas(t, "base"), w.replicas(t, "mesh"); b != 2 || m != 0 {
		t.Fatalf("base %d, mesh %d: want base first, mesh kept", b, m)
	}
	w.deployed(t, "base")
	row = w.pass(t, row)
	if w.replicas(t, "mesh") != 0 {
		t.Fatal("mesh written in the pass that reads base's new state")
	}
	row = w.pass(t, row)
	if w.replicas(t, "mesh") != 3 {
		t.Fatal("mesh not applied after base settled")
	}
	w.deployed(t, "mesh")
	row = w.pass(t, row)
	row = w.pass(t, row)
	if c := catalogOf(row); c.GetPhase() != catalogDone {
		t.Errorf("catalog change = %v, want done", c)
	}
}

// failedBase is a world with the walk on, base and mesh installed, and
// base's Release failed at its desired spec past Helm's own retries.
func failedBase(t *testing.T, opts ...func(*reconcile.Deps)) (world, *model.Cluster) {
	t.Helper()
	w, _ := platformWorld(t, append([]func(*reconcile.Deps){walkOnOpts(t)}, opts...)...)
	w.helmConfig(t)
	row := w.pass(t, w.cluster(t))
	w.deployed(t, "base")
	row = w.pass(t, row)
	w.deployed(t, "mesh")
	row = w.pass(t, row)
	w.failing(t, "base", "failed", gpuErr, time.Now().Add(-time.Hour), crossplaneaws.HelmRollbackLimit)
	return w, row
}

// A failed Release is retried by the walk: provider-helm is nudged
// (retried-at), nothing is paused, the next try waits for the backoff, and
// the attempts are recorded with the walk's key.
func TestWalkOnRetriesAFailedReleaseWithBackoff(t *testing.T) {
	noJitter(t)
	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	w, row := failedBase(t)
	at(t, t0)

	row = w.pass(t, row)

	base := w.release(t, "base")
	first := annotation(base, crossplanebackend.RetriedAtAnnotation)
	if first == "" {
		t.Fatal("no retried-at nudge on the failed Release")
	}
	if managed.IsPaused(base) || annotation(base, helmrel.BackoffAnnotation) != "" {
		t.Fatalf("the Release was paused: %v", base.GetAnnotations())
	}
	c := storedComponent(row, "base")
	if c.GetPhase() != cloudv1.ComponentPhase_COMPONENT_PHASE_FAILED || c.GetAttempts() != 1 || c.GetCountedFailures() != 1 ||
		!c.GetNextRetryAt().AsTime().Equal(t0.Add(time.Minute)) || len(c.GetWalkRetries()) != 1 || c.GetWalkRetries()[0].GetKey() == "" {
		t.Fatalf("base = %s attempts %d/%d next %v retries %v", c.GetPhase(), c.GetAttempts(), c.GetCountedFailures(),
			c.GetNextRetryAt().AsTime(), c.GetWalkRetries())
	}
	if retryAt, ok := PlatformRetryAt(row); !ok || !retryAt.Equal(t0.Add(time.Minute)) {
		t.Errorf("PlatformRetryAt = %v %v, want the walk's next retry", retryAt, ok)
	}

	at(t, t0.Add(10*time.Second))
	row = w.pass(t, row)
	if got := annotation(w.release(t, "base"), crossplanebackend.RetriedAtAnnotation); got != first {
		t.Fatal("retried again before the backoff ran out")
	}
	if c := storedComponent(row, "base"); !strings.HasPrefix(c.GetMessage(), "retrying at "+t0.Add(time.Minute).Format(time.RFC3339)) {
		t.Errorf("message while backing off = %q", c.GetMessage())
	}

	at(t, t0.Add(2*time.Minute))
	row = w.pass(t, row)
	if got := annotation(w.release(t, "base"), crossplanebackend.RetriedAtAnnotation); got == first {
		t.Fatal("not retried once the backoff ran out")
	}
	if c := storedComponent(row, "base"); c.GetAttempts() != 2 {
		t.Errorf("attempts = %d, want 2", c.GetAttempts())
	}
}

// After --helm-max-failures counted failures the walk gives up: the
// component is FAILED, the HelmReleaseFailed warning is emitted once, and
// it is not nudged again.
func TestWalkOnGivesUpAfterMaxFailures(t *testing.T) {
	noJitter(t)
	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	w, row := failedBase(t, func(d *reconcile.Deps) { d.HelmMaxFailures = 2 })

	at(t, t0)
	row, notes := w.passNotes(t, row)
	if len(notes) != 0 {
		t.Fatalf("notes after one failure: %+v", notes)
	}
	at(t, t0.Add(2*time.Minute))
	row, notes = w.passNotes(t, row)
	if len(notes) != 1 || notes[0].Reason != reconcile.ReasonHelmReleaseFailed || !strings.Contains(notes[0].Message, "giving up") {
		t.Fatalf("notes = %+v, want one HelmReleaseFailed", notes)
	}
	c := storedComponent(row, "base")
	if c.GetPhase() != cloudv1.ComponentPhase_COMPONENT_PHASE_FAILED || c.GetCountedFailures() != 2 {
		t.Fatalf("base = %s %q counted %d", c.GetPhase(), c.GetMessage(), c.GetCountedFailures())
	}
	nudged := annotation(w.release(t, "base"), crossplanebackend.RetriedAtAnnotation)

	at(t, t0.Add(3*time.Hour))
	row, notes = w.passNotes(t, row)
	if len(notes) != 0 || annotation(w.release(t, "base"), crossplanebackend.RetriedAtAnnotation) != nudged {
		t.Errorf("after giving up: notes %+v, nudged again %v", notes, annotation(w.release(t, "base"), crossplanebackend.RetriedAtAnnotation) != nudged)
	}
	if c := storedComponent(row, "base"); c.GetPhase() != cloudv1.ComponentPhase_COMPONENT_PHASE_FAILED || !strings.Contains(c.GetMessage(), "gave up") {
		t.Errorf("base after giving up = %s %q", c.GetPhase(), c.GetMessage())
	}
}

// A pause the reconciler's backoff set before the walk owned the retries
// is lifted, so provider-helm acts on the walk's nudge; someone else's
// pause stays.
func TestWalkOnLiftsTheReconcilersPause(t *testing.T) {
	w, row := failedBase(t)
	w.annotate(t, "base", managed.PausedAnnotation, "true", helmrel.BackoffAnnotation, time.Now().Add(time.Hour).UTC().Format(time.RFC3339))
	w.annotate(t, "mesh", managed.PausedAnnotation, "true")

	w.pass(t, row)

	if base := w.release(t, "base"); managed.IsPaused(base) || annotation(base, helmrel.BackoffAnnotation) != "" {
		t.Errorf("base still paused: %v", base.GetAnnotations())
	}
	if !managed.IsPaused(w.release(t, "mesh")) {
		t.Error("an operator's pause was lifted")
	}
}

// A person's retry still recovers a stuck release with the walk on (its
// stuck revision removed, provider-helm told to act, ComponentRetried),
// and starts the walk's count again.
func TestWalkOnPersonsRetryRecoversAStuckRelease(t *testing.T) {
	atStuckTime(t)
	fresh := stuckAt.Add(-time.Minute)
	workloads := &fakeWorkloads{records: []reconcile.HelmRecord{
		{Name: "sh.helm.release.v1.base.v1", Revision: 1, Status: "uninstalling", Changed: fresh}}}
	w, _ := platformWorld(t, walkOnOpts(t), func(d *reconcile.Deps) { d.Workloads, d.RecoverStuckReleases = workloads, true })
	w.helmConfig(t)
	w.install(t)
	w.failing(t, "base", "uninstalling", `"base" has no deployed releases`, fresh, 7)
	row := w.withStored(t, &cloudv1.PlatformComponent{Name: "base", Version: "1.2.0",
		Phase: cloudv1.ComponentPhase_COMPONENT_PHASE_FAILED, Recoveries: 3,
		WalkRetries: []*cloudv1.ComponentWalkRetry{{Node: "base", Key: "old", Attempts: 9, CountedFailures: 9,
			NextRetryAt: timestamppb.New(stuckAt.Add(time.Hour))}}})
	ctx := withRetry(reconcile.WithNotes(t.Context()), &model.Retry{At: stuckAt, By: "alice", Components: []string{"base"}})

	p, err := w.svc.installPlatform(ctx, row)

	if err != nil {
		t.Fatal(err)
	}
	base := componentOf(p, "base")
	if len(workloads.removed) != 1 || base.GetPhase() != cloudv1.ComponentPhase_COMPONENT_PHASE_INSTALLING {
		t.Fatalf("base = %s %q; removed %v", base.GetPhase(), base.GetMessage(), workloads.removed)
	}
	if annotation(w.release(t, "base"), AnnotationRetriedAt) == "" {
		t.Error("provider-helm was not told to act")
	}
	for _, r := range base.GetWalkRetries() {
		if r.GetKey() == "old" || r.GetAttempts() > 1 {
			t.Errorf("the walk's count did not start again: %v", r)
		}
	}
	notes := reconcile.Notes(ctx)
	if len(notes) == 0 || notes[len(notes)-1].Reason != reconcile.ReasonComponentRetried {
		t.Errorf("notes = %+v, want ComponentRetried", notes)
	}
}

// Tenant components keep the Helm gate with the walk on: one waits for
// every platform component, then installs.
func TestWalkOnTenantComponentsUnchanged(t *testing.T) {
	w, _, c := tenantWorld(t, walkOnOpts(t))
	w.helmConfig(t)
	w.tenantPass(t)
	w.deployed(t, "base")
	w.tenantPass(t)
	w.tenantPass(t)

	if _, st := w.componentStatus(t, c.ID); st.GetPhase() != cloudv1.ComponentPhase_COMPONENT_PHASE_PENDING ||
		!strings.Contains(st.GetMessage(), "waiting for the platform components to be Ready: mesh") || w.release(t, "gpu") != nil {
		t.Fatalf("with mesh not Ready: %v %q, want PENDING and nothing installed", st.GetPhase(), st.GetMessage())
	}
	w.deployed(t, "mesh")
	w.tenantPass(t)
	if w.release(t, "gpu") == nil {
		t.Fatal("gpu is not installed once every platform component is Ready")
	}
}

// fixedBackend reports one state and records the calls it gets.
// fixedBackend reads one state; updates counts its Update calls and
// retries its Retry calls (nil: not counted).
type fixedBackend struct {
	state            dag.State
	updates          *atomic.Int64
	retries          *atomic.Int64
	creates, deletes *atomic.Int64
}

func (b fixedBackend) Retry(context.Context, contract.Target, contract.Component) error {
	if b.retries != nil {
		b.retries.Add(1)
	}
	return nil
}

func (b fixedBackend) Status(context.Context, contract.Target, contract.Component) (contract.Status, error) {
	return contract.Status{State: b.state}, nil
}
func (b fixedBackend) Create(context.Context, contract.Target, contract.Component) error {
	if b.creates != nil {
		b.creates.Add(1)
	}
	return nil
}
func (b fixedBackend) Update(context.Context, contract.Target, contract.Component) error {
	b.updates.Add(1)
	return nil
}
func (b fixedBackend) Delete(context.Context, contract.Target, contract.Component) error {
	if b.deletes != nil {
		b.deletes.Add(1)
	}
	return nil
}

func fixedFactory(t *testing.T, b contract.Backend) *contract.Factory {
	t.Helper()
	r := contract.NewRegistry()
	for _, kind := range contract.Kinds() {
		if err := r.Register(kind, contract.DefaultEngines[kind], func(contract.Deps) (contract.Backend, error) { return b, nil }); err != nil {
			t.Fatal(err)
		}
	}
	f, err := contract.NewFactory(r, nil, contract.Deps{})
	if err != nil {
		t.Fatal(err)
	}
	return f
}

// The recorder hands Create, Update and Delete to the real engines
// (PROP-08 step 4d-2a) and records the helm components the walk wrote; a
// helm component the catalog change holds is not written: its Update does
// nothing, and the retry of one read Failed is only the engine's nudge.
func TestWalkRecorder(t *testing.T) {
	ctx := t.Context()
	for _, tc := range []struct {
		state            dag.State
		kind             contract.Kind
		held             bool
		updates, retries int64
		permit           bool
	}{
		{dag.OutOfDate, contract.KindHelm, false, 1, 0, true},
		{dag.Failed, contract.KindHelm, false, 1, 0, true},
		{dag.OutOfDate, contract.KindCrossplane, false, 1, 0, false},
		{dag.Failed, contract.KindCrossplane, false, 1, 0, false},
		{dag.OutOfDate, contract.KindHelm, true, 0, 0, false},
		{dag.Failed, contract.KindHelm, true, 0, 1, false},
		{dag.OutOfDate, contract.KindCrossplane, true, 1, 0, false},
	} {
		updates, retries, deletes := &atomic.Int64{}, &atomic.Int64{}, &atomic.Int64{}
		rec := &walkRecorder{real: fixedFactory(t, fixedBackend{state: tc.state, updates: updates, retries: retries, deletes: deletes}),
			held: map[string]bool{"x": tc.held}}
		f, err := rec.factory()
		if err != nil {
			t.Fatal(err)
		}
		b, _ := f.For(tc.kind)
		c := contract.Component{Name: "x", Kind: tc.kind}
		if _, err := b.Status(ctx, contract.Target{}, c); err != nil {
			t.Fatal(err)
		}
		if err := b.Update(ctx, contract.Target{}, c); err != nil {
			t.Fatal(err)
		}
		if updates.Load() != tc.updates || retries.Load() != tc.retries || rec.permittedComponents()["x"] != tc.permit {
			t.Errorf("%s %s held %v: real updates %d, retries %d, permitted %v; want %d, %d, %v", tc.kind, tc.state, tc.held,
				updates.Load(), retries.Load(), rec.permittedComponents()["x"], tc.updates, tc.retries, tc.permit)
		}
		if err := b.Delete(ctx, contract.Target{}, c); err != nil || deletes.Load() != 1 || len(rec.deleted()) != 1 {
			t.Errorf("%s: Delete = %v, real deletes %d, recorded %v", tc.kind, err, deletes.Load(), rec.deleted())
		}
	}
	creates := &atomic.Int64{}
	rec := &walkRecorder{real: fixedFactory(t, fixedBackend{state: dag.Absent, updates: &atomic.Int64{}, creates: creates}),
		held: map[string]bool{"held": true}}
	f, _ := rec.factory()
	b, _ := f.For(contract.KindHelm)
	if err := b.Create(ctx, contract.Target{}, contract.Component{Name: "y", Kind: contract.KindHelm}); err != nil ||
		!rec.permittedComponents()["y"] || creates.Load() != 1 {
		t.Errorf("Create of a helm component: %v, permitted %v, real creates %d", err, rec.permittedComponents()["y"], creates.Load())
	}
	if err := b.Create(ctx, contract.Target{}, contract.Component{Name: "held", Kind: contract.KindHelm}); err != nil ||
		rec.permittedComponents()["held"] || creates.Load() != 1 {
		t.Errorf("Create of a held helm component: %v, permitted %v, real creates %d", err, rec.permittedComponents()["held"], creates.Load())
	}
}

// A component the engine reads Ready is not Ready to the walk while the
// reconciler's rollout says its workloads are not available.
func TestWalkRecorderJudgesTheRollout(t *testing.T) {
	rec := &walkRecorder{real: fixedFactory(t, fixedBackend{state: dag.Ready, updates: &atomic.Int64{}}),
		rollout: func(context.Context, string) (contract.Status, bool) {
			return contract.Status{State: dag.Progressing, Reason: "deployment/x: 0/1 available"}, true
		}}
	f, _ := rec.factory()
	helm, _ := f.For(contract.KindHelm)
	if st, _ := helm.Status(t.Context(), contract.Target{}, contract.Component{Name: "x", Kind: contract.KindHelm}); st.State != dag.Progressing {
		t.Errorf("helm = %s, want Progressing", st.State)
	}
	cloud, _ := f.For(contract.KindCrossplane)
	if st, _ := cloud.Status(t.Context(), contract.Target{}, contract.Component{Name: "x/cloud-resources", Kind: contract.KindCrossplane}); st.State != dag.Ready {
		t.Errorf("crossplane = %s, want the engine's Ready", st.State)
	}
}

// The walk's retries survive the status: recorded per node with their key,
// read back with GaveUp from the policy's limit.
func TestWalkRetriesRoundTrip(t *testing.T) {
	next := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	retries := map[string]contract.Retry{
		"base":                 {Key: "k1", Attempts: 3, Counted: 2, NextRetry: next, LastError: "hook failed"},
		"base/cloud-resources": {Key: "k2", Attempts: 1, Counted: 1, NextRetry: next.Add(time.Minute), LastError: "denied"},
	}
	w := &walked{planned: map[string]bool{"base": true}, retries: retries}
	pc := &cloudv1.PlatformComponent{Name: "base"}

	w.recordRetries([]*cloudv1.PlatformComponent{pc})

	if pc.GetAttempts() != 3 || pc.GetCountedFailures() != 2 || pc.GetLastError() != "hook failed" || len(pc.GetWalkRetries()) != 2 {
		t.Fatalf("recorded %+v", pc)
	}
	back := recordedRetries([]*cloudv1.PlatformComponent{pc}, contract.RetryPolicy{MaxFailures: 2})
	if b := back["base"]; b.Key != "k1" || !b.NextRetry.Equal(next) || !b.GaveUp {
		t.Errorf("base = %+v, want k1 at %v, given up (2 of 2)", b, next)
	}
	if c := back["base/cloud-resources"]; c.Key != "k2" || c.GaveUp || c.LastError != "denied" {
		t.Errorf("cloud = %+v", c)
	}
}

// Each pass logs the walk's step once, at Debug.
func TestWalkOnLogsItsStep(t *testing.T) {
	w := shadowWorld(t, config.ComponentWalkOn)
	w.helmConfig(t)

	w.install(t)

	var steps []slog.Record
	for _, r := range w.logs.shadow() {
		if r.Message == "component walk step" {
			steps = append(steps, r)
		}
	}
	if len(steps) != 1 || steps[0].Level != slog.LevelDebug || attr(steps[0], "mode") != "on" ||
		!strings.Contains(attr(steps[0], "create"), "base") || !strings.Contains(attr(steps[0], "waiting"), "mesh") {
		t.Fatalf("step records %v", steps)
	}
}

// A component the walk cannot compare this pass (its values wait) is not
// written and says why; one installed already is kept, never deleted, and
// what requires it is held with it.
func TestWalkOnNotComparableIsHeldAndKept(t *testing.T) {
	w, src := platformWorld(t, walkOnOpts(t))
	w.helmConfig(t)
	row := w.pass(t, w.cluster(t))
	w.deployed(t, "base")
	row = w.pass(t, row)
	w.deployed(t, "mesh")
	row = w.pass(t, row)
	src.defs[1].Spec.PlatformValues = &runtime.RawExtension{Raw: []byte(`{"endpoint":"${cluster.endpoint}"}`)}

	row = w.pass(t, row)

	for _, name := range []string{"base", "mesh"} {
		if r := w.release(t, name); r == nil || !r.GetDeletionTimestamp().IsZero() {
			t.Fatalf("%s was removed while not comparable", name)
		}
	}
	base := storedComponent(row, "base")
	if !strings.HasPrefix(base.GetMessage(), "not walked this pass: ") {
		t.Errorf("base = %s %q, want why it is not walked", base.GetPhase(), base.GetMessage())
	}
}

// A walk that cannot run (a component named like an infrastructure node,
// which the graph refuses) writes nothing and says why; the pass goes on.
func TestWalkOnFailureWritesNothing(t *testing.T) {
	w, src := platformWorld(t, walkOnOpts(t))
	src.release.Spec.Content.Kubernetes[0].Components[0].Name = "cluster"
	src.defs[1] = platformDef("cluster")
	src.defs[0].Spec.Requires = nil
	w.helmConfig(t)

	p := w.install(t)

	if w.release(t, "cluster") != nil || w.release(t, "mesh") != nil {
		t.Fatal("a Release was written although the walk could not run")
	}
	for _, c := range p.components {
		if !strings.Contains(c.GetMessage(), "the component walk could not run") {
			t.Errorf("%s: %q", c.GetName(), c.GetMessage())
		}
	}
}

// What the walk says of a component it holds, by the step it is in.
func TestWalkedReasons(t *testing.T) {
	g, err := dag.Build([]dag.Node{{Name: "infra", External: true}, {Name: "a", Requires: []string{"infra"}},
		{Name: "b", Requires: []string{"a"}}, {Name: "c", Requires: []string{"a"}}, {Name: "d"}, {Name: "e"}})
	if err != nil {
		t.Fatal(err)
	}
	w := &walked{below: map[string][]string{}, in: walkInputs{input: walk.Input{Graph: g, External: map[string]dag.State{"infra": dag.Ready}}},
		result: walk.Result{Step: dag.Step{Blocked: []string{"b"}, Waiting: []string{"c"}, Unknown: []string{"d"}, InProgress: []string{"e"}},
			Statuses: map[string]contract.Status{"a": {State: dag.Failed}, "d": {State: dag.Unknown, Reason: "status: unreachable"},
				"e": {State: dag.Progressing, Reason: "Helm to deploy chart e"}}}}
	for name, want := range map[string]string{
		"b": "blocked by a failed",
		"c": "waiting for a (Failed)",
		"d": "its state could not be read: status: unreachable",
		"e": "in progress: Helm to deploy chart e",
	} {
		if got := w.held(name); got != want {
			t.Errorf("%s: %q, want %q", name, got, want)
		}
	}
}

// The retry of a held helm component through an engine that is no
// contract.Retrier is refused: the recorder never falls back to Update,
// which would write the change the catalog change holds.
func TestWalkRecorderRefusesARetryThatWrites(t *testing.T) {
	updates := &atomic.Int64{}
	plain := struct{ contract.Backend }{fixedBackend{state: dag.Failed, updates: updates}}
	rec := &walkRecorder{real: fixedFactory(t, plain), held: map[string]bool{"x": true}}
	f, err := rec.factory()
	if err != nil {
		t.Fatal(err)
	}
	b, _ := f.For(contract.KindHelm)
	c := contract.Component{Name: "x", Kind: contract.KindHelm}
	if _, err := b.Status(t.Context(), contract.Target{}, c); err != nil {
		t.Fatal(err)
	}
	if err := b.Update(t.Context(), contract.Target{}, c); err == nil || !strings.Contains(err.Error(), "cannot retry without writing") {
		t.Errorf("Update = %v, want the refusal", err)
	}
	if updates.Load() != 0 {
		t.Errorf("the real Update was called %d times", updates.Load())
	}
}

// A pass that could not plan keeps the walk's recorded retries of every
// component it reports again, so a backoff survives it; a component the
// status did not have gets none.
func TestCarryRetries(t *testing.T) {
	stored := &cloudv1.ClusterStatus{PlatformComponents: []*cloudv1.PlatformComponent{{Name: "lb",
		WalkRetries: []*cloudv1.ComponentWalkRetry{{Node: "lb", Key: "k", Attempts: 2, CountedFailures: 2, LastError: "boom"}}}}}
	raw, err := protojson.Marshal(stored)
	if err != nil {
		t.Fatal(err)
	}
	row := &model.Cluster{Status: raw}
	components := []*cloudv1.PlatformComponent{{Name: "lb"}, {Name: "new"}}

	carryRetries(row, components)

	if r := components[0].GetWalkRetries(); len(r) != 1 || r[0].GetKey() != "k" || r[0].GetAttempts() != 2 {
		t.Errorf("lb retries = %v", r)
	}
	if r := components[1].GetWalkRetries(); len(r) != 0 {
		t.Errorf("new retries = %v, want none", r)
	}
}
