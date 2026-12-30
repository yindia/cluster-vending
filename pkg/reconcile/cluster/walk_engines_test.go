package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	cloudv1alpha1 "github.com/yindia/cluster-vending/api/v1alpha1"
	"github.com/yindia/cluster-vending/pkg/component"
	contract "github.com/yindia/cluster-vending/pkg/component/backend"
	"github.com/yindia/cluster-vending/pkg/config"
	crossplaneaws "github.com/yindia/cluster-vending/pkg/crossplane/aws"
	crossplanebackend "github.com/yindia/cluster-vending/pkg/crossplane/backend"
	"github.com/yindia/cluster-vending/pkg/crossplane/managed"
	"github.com/yindia/cluster-vending/pkg/database/model"
	"github.com/yindia/cluster-vending/pkg/reconcile"
)

// deleteLog records the management cluster deletes the reconciler makes,
// "Kind/name", in order.
type deleteLog struct {
	mu   sync.Mutex
	seen []string
}

func (l *deleteLog) all() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.seen)
}

// counted wraps the deps' management client so every Delete is logged.
// It goes before walkOnOpts, whose engines then delete through it too.
func (l *deleteLog) counted(d *reconcile.Deps) {
	d.Kube = interceptor.NewClient(d.Kube.(client.WithWatch), interceptor.Funcs{
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			kind := obj.GetObjectKind().GroupVersionKind().Kind
			if kind == "" {
				if gvk, err := c.GroupVersionKindFor(obj); err == nil {
					kind = gvk.Kind
				}
			}
			l.mu.Lock()
			l.seen = append(l.seen, kind+"/"+obj.GetName())
			l.mu.Unlock()
			return c.Delete(ctx, obj, opts...)
		},
	})
}

// engineDeletes counts the components the engines are asked to delete.
type engineDeletes struct {
	contract.Backend
	log *deleteLog
}

func (e engineDeletes) Delete(ctx context.Context, t contract.Target, c contract.Component) error {
	e.log.mu.Lock()
	e.log.seen = append(e.log.seen, c.Name)
	e.log.mu.Unlock()
	return e.Backend.Delete(ctx, t, c)
}

// countEngineDeletes wraps the world's engines so log has every
// component the walk deleted through them.
func (w world) countEngineDeletes(t *testing.T, log *deleteLog) {
	t.Helper()
	reg := contract.NewRegistry()
	for _, kind := range contract.Kinds() {
		real, err := w.svc.deps.Components.For(kind)
		if err != nil {
			t.Fatal(err)
		}
		b := engineDeletes{Backend: real, log: log}
		if err := reg.Register(kind, contract.DefaultEngines[kind], func(contract.Deps) (contract.Backend, error) { return b, nil }); err != nil {
			t.Fatal(err)
		}
	}
	f, err := contract.NewFactory(reg, nil, contract.Deps{})
	if err != nil {
		t.Fatal(err)
	}
	w.svc.deps.Components = f
}

// setWalk switches the world's --component-walk, as a restart with the
// flag changed does.
func (w world) setWalk(t *testing.T, mode config.ComponentWalk) {
	t.Helper()
	w.svc.deps.ComponentWalk = mode
	if mode == config.ComponentWalkOff {
		w.svc.deps.Components = nil
		return
	}
	f, err := crossplanebackend.NewFactory(contract.Deps{Management: w.svc.deps.Kube})
	if err != nil {
		t.Fatal(err)
	}
	w.svc.deps.Components = f
}

// componentKinds are the kinds a platform component's objects are of.
var componentKinds = []schema.GroupVersionKind{
	crossplaneaws.HelmReleaseGVK,
	{Group: "iam.aws.m.upbound.io", Version: "v1beta1", Kind: "Role"},
	{Group: "iam.aws.m.upbound.io", Version: "v1beta1", Kind: "Policy"},
	{Group: "iam.aws.m.upbound.io", Version: "v1beta1", Kind: "RolePolicyAttachment"},
	{Group: "eks.aws.m.upbound.io", Version: "v1beta1", Kind: "PodIdentityAssociation"},
	{Group: "protection.crossplane.io", Version: "v1beta1", Kind: managed.UsageKind},
}

// componentSnapshot is every object of the cluster's components as
// "Kind/name" to its labels, annotations and spec (no status, no
// metadata the API server keeps), with the cluster's own names replaced
// so two worlds compare.
func (w world) componentSnapshot(t *testing.T) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, gvk := range componentKinds {
		list := &unstructured.UnstructuredList{}
		list.SetGroupVersionKind(gvk.GroupVersion().WithKind(gvk.Kind + "List"))
		if err := w.kube.List(t.Context(), list, client.InNamespace(worldNS)); err != nil {
			t.Fatal(err)
		}
		for _, u := range list.Items {
			if u.GetDeletionTimestamp() != nil {
				continue
			}
			raw, err := json.Marshal(map[string]any{"labels": u.GetLabels(), "annotations": u.GetAnnotations(),
				"spec": u.Object["spec"], "managementPolicies": u.Object["managementPolicies"]})
			if err != nil {
				t.Fatal(err)
			}
			out[w.normal(gvk.Kind+"/"+u.GetName())] = w.normal(string(raw))
		}
	}
	return out
}

// normal replaces the cluster's id and prefix in s.
func (w world) normal(s string) string {
	s = strings.ReplaceAll(s, w.prefix(), "<prefix>")
	return strings.ReplaceAll(s, w.row.ID, "<cluster>")
}

// componentRecords are the store's records of the cluster's component
// objects, "Kind/name", normalised.
func (w world) componentRecords(t *testing.T) []string {
	t.Helper()
	records, err := w.store.ManagedResources().ListByOwner(t.Context(), model.OwnerClusterComponents, w.row.ID)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, r := range records {
		out = append(out, w.normal(r.Kind+"/"+r.Name))
	}
	slices.Sort(out)
	return out
}

func diffSnapshots(a, b map[string]string) []string {
	var out []string
	for _, k := range slices.Sorted(maps.Keys(a)) {
		switch other, ok := b[k]; {
		case !ok:
			out = append(out, "only before: "+k)
		case other != a[k]:
			out = append(out, "changed: "+k+"\n  "+a[k]+"\n  "+other)
		}
	}
	for _, k := range slices.Sorted(maps.Keys(b)) {
		if _, ok := a[k]; !ok {
			out = append(out, "only after: "+k)
		}
	}
	return out
}

// A fresh cluster with the walk on, its components written by the
// engines, ends with the same objects (names, labels, annotations, specs)
// and the same store records as one with the walk off.
func TestWalkOnConvergesToTheObjectsOfOff(t *testing.T) {
	off, _, _ := irsaCatalogWorld(t)
	on, _, row := irsaCatalogWorld(t, walkOnOpts(t))

	if d := diffSnapshots(off.componentSnapshot(t), on.componentSnapshot(t)); len(d) != 0 {
		t.Errorf("objects differ between off and on:\n%s", strings.Join(d, "\n"))
	}
	if a, b := off.componentRecords(t), on.componentRecords(t); !slices.Equal(a, b) {
		t.Errorf("store records: off %v, on %v", a, b)
	}
	if got := phases(storedPlatform(row)); got != "base=READY,mesh=READY" {
		t.Errorf("phases on: %s", got)
	}
}

// A cluster installed with the walk off is adopted by the engines with
// the walk on: nothing is deleted and no object's spec changes (no Helm
// upgrade, no IAM rewrite), and the store records stay; back to off, the
// same.
func TestWalkOnAdoptsAnOffClusterAndGoesBack(t *testing.T) {
	log := &deleteLog{}
	w, _, row := irsaCatalogWorld(t, log.counted)
	before, records := w.componentSnapshot(t), w.componentRecords(t)

	w.setWalk(t, config.ComponentWalkOn)
	for range 3 {
		row = w.pass(t, row)
	}
	if d := diffSnapshots(before, w.componentSnapshot(t)); len(d) != 0 {
		t.Errorf("off to on changed objects:\n%s", strings.Join(d, "\n"))
	}
	if got := w.componentRecords(t); !slices.Equal(records, got) {
		t.Errorf("off to on records: %v, want %v", got, records)
	}
	if got := phases(storedPlatform(row)); got != "base=READY,mesh=READY" {
		t.Errorf("phases on: %s", got)
	}

	w.setWalk(t, config.ComponentWalkOff)
	for range 3 {
		row = w.pass(t, row)
	}
	if d := diffSnapshots(before, w.componentSnapshot(t)); len(d) != 0 {
		t.Errorf("on to off changed objects:\n%s", strings.Join(d, "\n"))
	}
	if got := w.componentRecords(t); !slices.Equal(records, got) {
		t.Errorf("on to off records: %v, want %v", got, records)
	}
	if got := log.all(); len(got) != 0 {
		t.Errorf("deleted %v", got)
	}
}

// A platform component the cluster no longer has (its definition is
// deleted) is uninstalled by the walk through its engines: its chart
// first, then its IAM; the store records follow, what stays is kept.
func TestWalkOnRemovesADroppedComponentChartFirst(t *testing.T) {
	log := &deleteLog{}
	w, cp, row := irsaCatalogWorld(t, log.counted, walkOnOpts(t))
	engines := &deleteLog{}
	w.countEngineDeletes(t, engines)
	now := metav1.Now()
	cp.defs[0].DeletionTimestamp = &now // mesh

	for i := 0; i < 8 && catalogOf(row).GetPhase() != catalogDone; i++ {
		row = w.pass(t, row)
	}

	row = w.pass(t, row) // the Usages that ordered the uninstall go once it is done

	if c := catalogOf(row); c.GetPhase() != catalogDone || c.GetApplied()["mesh"] != "" {
		t.Fatalf("catalog change = %v", c)
	}
	if w.release(t, "mesh") != nil || w.release(t, "base") == nil {
		t.Fatalf("mesh release %v, base release %v", w.release(t, "mesh") != nil, w.release(t, "base") != nil)
	}
	for _, kind := range iamKinds {
		if left := w.componentObjects(t, kind, "mesh"); len(left) != 0 {
			t.Errorf("mesh's IAM %s is left", kind)
		}
	}
	deletes := log.all()
	release := slices.Index(deletes, "Release/"+crossplaneaws.HelmReleaseObjectName(w.prefix(), "mesh"))
	firstIAM := slices.IndexFunc(deletes, func(d string) bool {
		kind, _, _ := strings.Cut(d, "/")
		return slices.Contains(iamKinds, kind)
	})
	if release < 0 || firstIAM < 0 || firstIAM < release {
		t.Errorf("deletes %v: want mesh's Release before its IAM", deletes)
	}
	for _, d := range deletes {
		if strings.Contains(d, "base") && !strings.HasPrefix(d, managed.UsageKind+"/") {
			t.Errorf("deleted %s of base", d)
		}
	}
	if got := slices.Compact(engines.all()); !slices.Equal(got, []string{"mesh", "mesh/cloud-resources"}) {
		t.Errorf("the walk deleted %v through the engines; want mesh, then its cloud resources", got)
	}
	for _, r := range w.componentRecords(t) {
		if strings.Contains(r, "mesh") {
			t.Errorf("record %s is left", r)
		}
	}
	if got := phases(storedPlatform(row)); got != "base=READY" {
		t.Errorf("components after the removal: %s", got)
	}
}

// What the walk removes: only platform components installed and no
// longer planned, never one it cannot compare, never anything when
// nothing is walked, the plan is partial or the catalog cannot be read.
func TestWalkRemovalsGuards(t *testing.T) {
	w, cp, row := irsaCatalogWorld(t, walkOnOpts(t))
	ctx := t.Context()
	in, _, problem, err := w.svc.platformInput(ctx, row, true, false)
	if err != nil || problem != "" {
		t.Fatal(err, problem)
	}
	plan, _ := component.PlanPlatform(in)
	gate := w.svc.gateOf(ctx, row, in.Plan.Namespace)
	inputs, err := w.svc.walkInput(ctx, row, in, plan)
	if err != nil {
		t.Fatal(err)
	}

	if r := w.svc.walkRemovals(ctx, row, plan, inputs.set, removalGuard{}, gate); r.unsure != nil || len(r.removed) != 0 {
		t.Errorf("all planned: removed %v, unsure %v", slices.Collect(maps.Keys(r.removed)), r.unsure)
	}
	if r := w.svc.walkRemovals(ctx, row, plan, shadowSet{defs: inputs.set.defs}, removalGuard{}, gate); r.unsure == nil {
		t.Error("nothing desired: want no removal")
	}
	if r := w.svc.walkRemovals(ctx, row, plan, inputs.set, removalGuard{preserve: true}, gate); r.unsure == nil {
		t.Error("partial plan: want no removal")
	}

	// mesh not planned: removed with its cloud resources, unless held or
	// its catalog cannot be read.
	without := plan
	without.Components = slices.DeleteFunc(slices.Clone(plan.Components), func(c crossplaneaws.PlatformComponentPlan) bool { return c.Name == "mesh" })
	r := w.svc.walkRemovals(ctx, row, without, inputs.set, removalGuard{}, gate)
	if r.unsure != nil || !r.components["mesh"] || r.removed["mesh/cloud-resources"].Name == "" || r.components["base"] {
		t.Errorf("mesh dropped: removed %v, unsure %v, kept %v", slices.Collect(maps.Keys(r.removed)), r.unsure, r.kept)
	}
	if r := w.svc.walkRemovals(ctx, row, without, inputs.set, removalGuard{held: map[string]bool{"mesh": true}}, gate); len(r.removed) != 0 {
		t.Errorf("held: removed %v", slices.Collect(maps.Keys(r.removed)))
	}
	w.svc.deps.Platform = failingCatalog{cp}
	if r := w.svc.walkRemovals(ctx, row, without, inputs.set, removalGuard{}, gate); r.unsure == nil || len(r.removed) != 0 {
		t.Errorf("unreadable catalog: removed %v", slices.Collect(maps.Keys(r.removed)))
	}
}

type failingCatalog struct{ *catalogPlatform }

func (failingCatalog) Definitions(context.Context) ([]cloudv1alpha1.ComponentDefinition, error) {
	return nil, errors.New("catalog down")
}

// A component the walk cannot compare this pass is never removed: it is
// planned, so it is no removal candidate, and nothing of it is deleted.
func TestWalkOnNotComparableIsNeverRemoved(t *testing.T) {
	log := &deleteLog{}
	w, src := platformWorld(t, log.counted, walkOnOpts(t))
	w.helmConfig(t)
	row := w.pass(t, w.cluster(t))
	w.deployed(t, "base")
	row = w.pass(t, row)
	w.deployed(t, "mesh")
	row = w.pass(t, row)
	src.defs[1].Spec.PlatformValues = rawValues(`{"endpoint":"${cluster.endpoint}"}`)

	for range 3 {
		row = w.pass(t, row)
	}

	if got := log.all(); len(got) != 0 {
		t.Errorf("deleted %v while base is not comparable", got)
	}
	for _, name := range []string{"base", "mesh"} {
		if w.release(t, name) == nil {
			t.Errorf("%s removed", name)
		}
	}
}

// A cluster whose components the walk wrote is deleted by today's
// deletion stages, from the store records the platform apply kept.
func TestWalkOnClusterDeletionRemovesItsComponents(t *testing.T) {
	w, _, row := irsaCatalogWorld(t, walkOnOpts(t))
	ctx := t.Context()
	gone := false
	for i := 0; i < 20 && !gone; i++ {
		p, err := w.svc.loadPlatformRemoval(ctx, row)
		if err != nil {
			t.Fatal(err)
		}
		if gone, err = w.svc.removeAbove(ctx, row, p); err != nil {
			t.Fatal(err)
		}
	}
	if !gone {
		t.Fatal("the platform stage did not finish")
	}
	for _, name := range []string{"base", "mesh"} {
		if w.release(t, name) != nil {
			t.Errorf("%s Release left", name)
		}
	}
	for _, kind := range iamKinds {
		if left := w.componentObjects(t, kind, "mesh"); len(left) != 0 {
			t.Errorf("mesh's IAM %s left", kind)
		}
	}
}

// silentHelm is the helm engine reading as the real one and writing
// nothing.
type silentHelm struct{ contract.Backend }

func (silentHelm) Create(context.Context, contract.Target, contract.Component) error { return nil }
func (silentHelm) Update(context.Context, contract.Target, contract.Component) error { return nil }

// withSilentHelm replaces the world's helm engine with one that writes
// nothing.
func (w world) withSilentHelm(t *testing.T) {
	t.Helper()
	reg := contract.NewRegistry()
	for _, kind := range contract.Kinds() {
		real, err := w.svc.deps.Components.For(kind)
		if err != nil {
			t.Fatal(err)
		}
		b := real
		if kind == contract.KindHelm {
			b = silentHelm{real}
		}
		if err := reg.Register(kind, contract.DefaultEngines[kind], func(contract.Deps) (contract.Backend, error) { return b, nil }); err != nil {
			t.Fatal(err)
		}
	}
	f, err := contract.NewFactory(reg, nil, contract.Deps{})
	if err != nil {
		t.Fatal(err)
	}
	w.svc.deps.Components = f
}

// usageNames are the cluster's Usages whose user is a Helm Release.
func (w world) releaseUsageNames(t *testing.T) []string {
	t.Helper()
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(schema.GroupVersionKind{Group: "protection.crossplane.io", Version: "v1beta1", Kind: "UsageList"})
	if err := w.kube.List(t.Context(), list, client.InNamespace(worldNS)); err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, u := range list.Items {
		if kind, _, _ := unstructured.NestedString(u.Object, "spec", "by", "kind"); kind == crossplaneaws.HelmReleaseGVK.Kind {
			out = append(out, u.GetName())
		}
	}
	slices.Sort(out)
	return out
}

// With the walk on, the Usages a component's Releases make (of its
// attachments, of the component it requires, between its own Releases)
// are its engine's: the platform apply only records them. One deleted
// comes back through the engine, never through the apply; the store keeps
// recording it.
func TestWalkOnTheEnginesOwnTheUsages(t *testing.T) {
	w, _, row := irsaCatalogWorld(t, walkOnOpts(t))
	usages := w.releaseUsageNames(t)
	if len(usages) < 2 {
		t.Fatalf("Usages used by Releases: %v; want mesh's of base and of its attachment", usages)
	}
	records := w.componentRecords(t)
	for _, name := range usages {
		if !slices.Contains(records, w.normal(managed.UsageKind+"/"+name)) {
			t.Errorf("Usage %s is not recorded", name)
		}
	}
	gone := usages[0]
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(schema.GroupVersionKind{Group: "protection.crossplane.io", Version: "v1beta1", Kind: managed.UsageKind})
	u.SetNamespace(worldNS)
	u.SetName(gone)
	if err := w.kube.Delete(t.Context(), u); err != nil {
		t.Fatal(err)
	}

	real := w.svc.deps.Components
	w.withSilentHelm(t)
	for range 2 {
		row = w.pass(t, row)
	}
	if got := w.releaseUsageNames(t); slices.Contains(got, gone) {
		t.Fatalf("Usage %s came back with the helm engine writing nothing: the apply wrote it", gone)
	}
	w.svc.deps.Components = real
	for range 2 {
		row = w.pass(t, row)
	}
	if got := w.releaseUsageNames(t); !slices.Equal(got, usages) {
		t.Errorf("Usages %v, want %v back", got, usages)
	}
	if got := w.componentRecords(t); !slices.Equal(got, records) {
		t.Errorf("records %v, want %v", got, records)
	}
	if got := phases(storedPlatform(row)); got != "base=READY,mesh=READY" {
		t.Errorf("phases: %s", got)
	}
}
