package backend

import (
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	contract "github.com/yindia/cluster-vending/pkg/component/backend"
	"github.com/yindia/cluster-vending/pkg/component/backend/backendtest"
	"github.com/yindia/cluster-vending/pkg/dag"
)

func newManagedEnv(t *testing.T) (*managedWorld, *Managed) {
	t.Helper()
	w := newManagedWorld(t)
	b, err := NewManaged(contract.Deps{Management: w.kube})
	if err != nil {
		t.Fatal(err)
	}
	return w, b.(*Managed)
}

// changeFirst is c with another size of its first Widget.
func changeFirst(c contract.Component) contract.Component {
	objects := make([]*unstructured.Unstructured, len(c.Objects))
	copy(objects, c.Objects)
	objects[0] = objects[0].DeepCopy()
	_ = unstructured.SetNestedField(objects[0].Object, int64(5), "spec", "forProvider", "size")
	c.Objects = objects
	return c
}

// widget is a component of one Widget: what a single Create makes Ready
// once the world settles (a component of several objects takes a pass
// per object, Status saying OutOfDate for the next).
func widget(name string) contract.Component {
	return contract.Component{
		Name: name, Kind: contract.KindCrossplane,
		Objects:  []*unstructured.Unstructured{sample(widgetGVK, name+"-first", map[string]any{"size": int64(1)})},
		Owns:     []schema.GroupVersionKind{widgetGVK},
		Selector: selector(name),
	}
}

// The engine meets the contract every engine must.
func TestManagedMeetsTheContract(t *testing.T) {
	backendtest.Run(t, backendtest.Harness{
		New: func() backendtest.Env {
			w, m := newManagedEnv(t)
			return backendtest.Env{Backend: m, Settle: w.Settle}
		},
		Target: reachable, Unreachable: unreachable,
		Component: widget,
		Change:    changeFirst,
		Fail:      failObjects,
	})
}

// statusOf is c's status on reachable, which must read without an error.
func statusOf(t *testing.T, m *Managed, c contract.Component) contract.Status {
	t.Helper()
	s, err := m.Status(t.Context(), reachable, c)
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	return s
}

func wantState(t *testing.T, m *Managed, c contract.Component, want dag.State, when string) {
	t.Helper()
	if s := statusOf(t, m, c); s.State != want {
		t.Fatalf("%s: status %s (%s), want %s", when, s.State, s.Reason, want)
	}
}

// Objects are written in order, each once the one before it is Ready; a
// Usage once the objects it names exist, and nothing waits for the
// Usage's own Ready.
func TestManagedWritesInOrder(t *testing.T) {
	w, m := newManagedEnv(t)
	ctx := t.Context()
	c := widgets("a")
	wantState(t, m, c, dag.Absent, "before Create")
	must(t, m.Create(ctx, reachable, c))
	if w.object(t, widgetGVK, "a-first") == nil || w.object(t, widgetGVK, "a-second") != nil {
		t.Fatal("the first Create wrote not just the first Widget")
	}
	wantState(t, m, c, dag.Progressing, "the first Widget is not Ready")
	must(t, m.Update(ctx, reachable, c))
	if w.object(t, widgetGVK, "a-second") != nil {
		t.Fatal("the second Widget was written before the first is Ready")
	}
	must(t, w.Settle(ctx))
	wantState(t, m, c, dag.OutOfDate, "the first Widget is Ready: the second is to be written")
	must(t, m.Update(ctx, reachable, c))
	if w.object(t, widgetGVK, "a-second") == nil || w.object(t, gadgetGVK, "a-gadget") != nil {
		t.Fatal("the second Update did not write just the second Widget")
	}
	must(t, w.Settle(ctx))
	must(t, m.Update(ctx, reachable, c))
	if w.object(t, gadgetGVK, "a-gadget") == nil || w.object(t, usageGVK, "a-usage") != nil {
		t.Fatal("the Gadget is not written, or its Usage before the Gadget existed")
	}
	// The Usage's user exists now: the Usage is written although nothing
	// is Ready yet, and the Gadget does not wait for the Usage.
	must(t, m.Update(ctx, reachable, c))
	if w.object(t, usageGVK, "a-usage") == nil {
		t.Fatal("the Usage was not written once its objects exist")
	}
	wantState(t, m, c, dag.Progressing, "the Gadget is not Ready")
	must(t, w.Settle(ctx))
	wantState(t, m, c, dag.Ready, "everything settled")
}

// settled is c created and Ready on reachable.
func settled(t *testing.T, w *managedWorld, m *Managed, c contract.Component) {
	t.Helper()
	for range len(c.Objects) + 1 {
		must(t, m.Update(t.Context(), reachable, c))
		must(t, w.Settle(t.Context()))
	}
	wantState(t, m, c, dag.Ready, "after creating it")
}

// An object whose live state already is the desired one is not written
// again: the late-initialized fields and the labels Crossplane adds do not
// count.
func TestManagedDoesNotChurn(t *testing.T) {
	w, m := newManagedEnv(t)
	c := widgets("a")
	settled(t, w, m, c)
	if v, _, _ := unstructured.NestedString(w.object(t, widgetGVK, "a-first").Object, "spec", "forProvider", lateInitialized); v == "" {
		t.Fatal("the world did not late-initialize the Widget")
	}
	before := map[string]int{}
	for k, v := range w.writes {
		before[k] = v
	}
	must(t, m.Update(t.Context(), reachable, c))
	for k, v := range w.writes {
		if before[k] != v {
			t.Errorf("%s was written again (%d writes, was %d)", k, v, before[k])
		}
	}
}

// A changed field, label or annotation is OutOfDate, and Update writes it.
func TestManagedOutOfDate(t *testing.T) {
	for name, change := range map[string]func(u *unstructured.Unstructured){
		"field": func(u *unstructured.Unstructured) {
			_ = unstructured.SetNestedField(u.Object, "b", "spec", "forProvider", "tags", "team")
		},
		"label":      func(u *unstructured.Unstructured) { u.SetLabels(map[string]string{"tier": "gold"}) },
		"annotation": func(u *unstructured.Unstructured) { u.SetAnnotations(map[string]string{"note": "x"}) },
	} {
		t.Run(name, func(t *testing.T) {
			w, m := newManagedEnv(t)
			c := widgets("a")
			settled(t, w, m, c)
			changed := c
			changed.Objects = append([]*unstructured.Unstructured{c.Objects[0].DeepCopy()}, c.Objects[1:]...)
			change(changed.Objects[0])
			s := statusOf(t, m, changed)
			if s.State != dag.OutOfDate || !strings.Contains(s.Reason, "a-first") {
				t.Fatalf("status %+v, want OutOfDate naming the Widget", s)
			}
			must(t, m.Update(t.Context(), reachable, changed))
			must(t, w.Settle(t.Context()))
			wantState(t, m, changed, dag.Ready, "after Update")
		})
	}
}

// Objects of the kinds the component owns, with its labels, that it no
// longer has are deleted once all of its objects are written; without
// Owns and Selector nothing is.
func TestManagedPrunes(t *testing.T) {
	w, m := newManagedEnv(t)
	ctx := t.Context()
	c := widgets("a")
	settled(t, w, m, c)
	smaller := c
	smaller.Objects = c.Objects[:1]
	s := statusOf(t, m, smaller)
	if s.State != dag.OutOfDate || !strings.Contains(s.Reason, "no longer the component's") {
		t.Fatalf("status %+v, want OutOfDate for the leftovers", s)
	}
	unowned := smaller
	unowned.Owns, unowned.Selector = nil, nil
	must(t, m.Update(ctx, reachable, unowned))
	if w.object(t, gadgetGVK, "a-gadget") == nil {
		t.Fatal("a component without Owns pruned")
	}
	must(t, m.Update(ctx, reachable, smaller))
	wantState(t, m, smaller, dag.Progressing, "the leftovers are being deleted")
	must(t, w.Settle(ctx))
	for _, gone := range []struct {
		gvk  schema.GroupVersionKind
		name string
	}{{widgetGVK, "a-second"}, {gadgetGVK, "a-gadget"}, {usageGVK, "a-usage"}} {
		if w.object(t, gone.gvk, gone.name) != nil {
			t.Errorf("%s %s was not pruned", gone.gvk.Kind, gone.name)
		}
	}
	wantState(t, m, smaller, dag.Ready, "after the prune")
	if w.refused != 0 {
		t.Errorf("the Usage webhook refused %d deletes", w.refused)
	}
}

// A prune waits until every object is written: an object held back is
// not a dropped one.
func TestManagedPrunesOnlyOnceAllIsWritten(t *testing.T) {
	w, m := newManagedEnv(t)
	old := widgets("a")
	settled(t, w, m, old)
	waiting := old
	waiting.Objects = []*unstructured.Unstructured{old.Objects[0],
		sample(widgetGVK, "a-fourth", map[string]any{}), sample(widgetGVK, "a-fifth", map[string]any{})}
	must(t, m.Update(t.Context(), reachable, waiting))
	if w.object(t, widgetGVK, "a-fourth") == nil || w.object(t, widgetGVK, "a-fifth") != nil {
		t.Fatal("the fourth Widget is not written, or the fifth before the fourth is Ready")
	}
	if w.object(t, gadgetGVK, "a-gadget") == nil {
		t.Fatal("the Gadget was pruned while the fifth Widget waits")
	}
}

// Delete goes last first, and never deletes an object a Usage still
// protects: the Usage webhook refuses nothing.
func TestManagedDeletesInReverse(t *testing.T) {
	w, m := newManagedEnv(t)
	ctx := t.Context()
	c := widgets("a")
	settled(t, w, m, c)
	must(t, m.Delete(ctx, reachable, c))
	if g := w.object(t, gadgetGVK, "a-gadget"); g == nil || g.GetDeletionTimestamp() == nil {
		t.Fatal("the Gadget is not being deleted")
	}
	if s := w.object(t, widgetGVK, "a-second"); s == nil || s.GetDeletionTimestamp() != nil {
		t.Fatal("the second Widget was deleted while its Usage's user exists")
	}
	wantState(t, m, c, dag.Progressing, "while deleting")
	for range 3 {
		must(t, m.Delete(ctx, reachable, c))
		must(t, w.Settle(ctx))
	}
	wantState(t, m, c, dag.Absent, "after deleting")
	if w.refused != 0 {
		t.Errorf("the Usage webhook refused %d deletes", w.refused)
	}
	must(t, m.Delete(ctx, reachable, c))
}

// An object a Usage of another owner protects is refused by the Usage
// webhook: Delete is not an error, and the object goes on a later call,
// once that Usage's user (and so the Usage) is gone.
func TestManagedDeleteRefusedByAnotherOwnersUsage(t *testing.T) {
	w, m := newManagedEnv(t)
	ctx := t.Context()
	c := widgets("a")
	settled(t, w, m, c)
	user := sample(gadgetGVK, "someone-else", map[string]any{})
	user.SetNamespace(worldNS)
	protect := usageObject("someone-else-uses-first", c.Objects[0], user)
	protect.SetNamespace(worldNS)
	for _, u := range []*unstructured.Unstructured{user, protect} {
		must(t, w.kube.Create(ctx, u))
	}
	must(t, w.Settle(ctx))
	for range 3 {
		must(t, m.Delete(ctx, reachable, c))
		must(t, w.Settle(ctx))
	}
	if f := w.object(t, widgetGVK, "a-first"); f == nil || f.GetDeletionTimestamp() != nil {
		t.Fatal("the first Widget was deleted while another owner's Usage protects it")
	}
	if w.refused == 0 {
		t.Fatal("the Usage webhook refused nothing")
	}
	wantState(t, m, c, dag.OutOfDate, "only a protected object is left")
	must(t, w.kube.Delete(ctx, user))
	for range 2 {
		must(t, w.Settle(ctx))
		must(t, m.Delete(ctx, reachable, c))
	}
	must(t, w.Settle(ctx))
	wantState(t, m, c, dag.Absent, "once the other owner's user is gone")
}

// A Usage whose user is not the component's waits for it to exist.
func TestManagedUsageWaitsForAnExternalUser(t *testing.T) {
	w, m := newManagedEnv(t)
	ctx := t.Context()
	first := sample(widgetGVK, "a-first", map[string]any{"size": int64(1)})
	external := sample(gadgetGVK, "elsewhere", map[string]any{})
	c := contract.Component{Name: "a", Kind: contract.KindCrossplane,
		Objects: []*unstructured.Unstructured{first, usageObject("a-usage", first, external)}}
	settledOnce := func() {
		must(t, m.Update(ctx, reachable, c))
		must(t, w.Settle(ctx))
	}
	settledOnce()
	settledOnce()
	if w.object(t, usageGVK, "a-usage") != nil {
		t.Fatal("the Usage was written before its user exists")
	}
	s := statusOf(t, m, c)
	if s.State != dag.Progressing || !strings.Contains(s.Reason, "elsewhere") {
		t.Fatalf("status %+v, want Progressing waiting for the user", s)
	}
	external.SetNamespace(worldNS)
	must(t, w.kube.Create(ctx, external))
	wantState(t, m, c, dag.OutOfDate, "the user exists")
	settledOnce()
	wantState(t, m, c, dag.Ready, "the Usage is written")
	// Deleting: the Widget stays while its Usage's user does, and goes
	// once the user is gone and the Usage released.
	must(t, m.Delete(ctx, reachable, c))
	if f := w.object(t, widgetGVK, "a-first"); f == nil || f.GetDeletionTimestamp() != nil {
		t.Fatal("the Widget was deleted while its Usage's user exists")
	}
	must(t, w.kube.Delete(ctx, external))
	for range 2 {
		must(t, m.Delete(ctx, reachable, c))
		must(t, w.Settle(ctx))
	}
	wantState(t, m, c, dag.Absent, "once the user is gone")
	if w.refused != 0 {
		t.Errorf("the Usage webhook refused %d deletes", w.refused)
	}
}

// Update of a Failed component asks the provider to reconcile again with
// crossplane-runtime's reconcile request.
func TestManagedRetriesAFailedObject(t *testing.T) {
	w, m := newManagedEnv(t)
	ctx := t.Context()
	c := widgets("a")
	settled(t, w, m, c)
	must(t, failObjects(ctx, backendtest.Env{Backend: m}, reachable, c))
	s := statusOf(t, m, c)
	if s.State != dag.Failed || !strings.Contains(s.Reason, "InvalidParameterValue") {
		t.Fatalf("status %+v, want Failed with the provider's error", s)
	}
	must(t, w.Settle(ctx))
	wantState(t, m, c, dag.Failed, "no retry was asked for")
	must(t, m.Update(ctx, reachable, c))
	if w.object(t, widgetGVK, "a-first").GetAnnotations()[ReconcileRequestedAnnotation] == "" {
		t.Fatalf("no %s on the failed Widget", ReconcileRequestedAnnotation)
	}
	must(t, w.Settle(ctx))
	wantState(t, m, c, dag.Ready, "after the retry")
}
