package backend

import (
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/yindia/cluster-vending/pkg/component/backend/backendtest"
	"github.com/yindia/cluster-vending/pkg/dag"
	"github.com/yindia/cluster-vending/pkg/helmrel"
)

// Retry is only Update's nudge: a Release that failed at the desired spec
// is tried again, and nothing is written; with another spec it does
// nothing (that spec is the retry, and the caller writes it).
func TestHelmRetryOnlyNudges(t *testing.T) {
	w, h := newEnv(t)
	ctx := t.Context()
	c := helmComponent("a")
	for range 2 {
		must(t, h.Update(ctx, reachable, c))
		must(t, w.Settle(ctx))
	}
	must(t, failComponent(ctx, backendtest.Env{Backend: h, Settle: w.Settle}, reachable, c))
	r, err := render(reachable, c)
	must(t, err)
	digest := func() string { return w.get(t, r.names[0]).GetAnnotations()[helmrel.DigestAnnotation] }
	nudge := func() string { return w.get(t, r.names[0]).GetAnnotations()[RetriedAtAnnotation] }
	before := digest()

	changed := c
	changed.Values = map[string]any{"replicas": int64(9)}
	must(t, h.Retry(ctx, reachable, changed))
	if digest() != before || nudge() != "" {
		t.Errorf("Retry with another spec: digest changed %v, nudge %q; want nothing done", digest() != before, nudge())
	}

	must(t, h.Retry(ctx, reachable, c))
	if digest() != before {
		t.Error("Retry wrote the Release")
	}
	if nudge() == "" {
		t.Fatal("Retry did not nudge the failed Release")
	}
	must(t, w.Settle(ctx))
	if s, _ := h.Status(ctx, reachable, c); s.State != dag.Ready {
		t.Errorf("after Retry and Settle: %+v, want Ready", s)
	}
}

// Retry asks for a reconcile of a failed object and creates nothing that
// is missing.
func TestManagedRetryOnlyNudges(t *testing.T) {
	w, m := newManagedEnv(t)
	ctx := t.Context()
	c := widgets("a")
	must(t, m.Update(ctx, reachable, c)) // the first Widget only
	u := w.object(t, widgetGVK, "a-first")
	failed(u)
	must(t, w.kube.Update(ctx, u))

	must(t, m.Retry(ctx, reachable, c))

	if w.object(t, widgetGVK, "a-first").GetAnnotations()[ReconcileRequestedAnnotation] == "" {
		t.Error("Retry did not request a reconcile of the failed Widget")
	}
	if s, err := m.Status(ctx, reachable, c); err != nil || s.State != dag.Failed {
		t.Errorf("Status = %+v (%v), want still Failed: Retry writes nothing else", s, err)
	}
	second := emptyOf(refOf(c.Objects[1]))
	key := client.ObjectKey{Namespace: reachable.Namespace, Name: second.GetName()}
	if err := w.kube.Get(ctx, key, second); !apierrors.IsNotFound(err) {
		t.Error("Retry created the second Widget")
	}
}
