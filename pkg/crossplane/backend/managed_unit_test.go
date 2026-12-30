package backend

import (
	"errors"
	"strings"
	"testing"
	"time"

	awseks "github.com/upbound/provider-aws/v2/apis/namespaced/eks/v1beta1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"

	contract "github.com/yindia/cluster-vending/pkg/component/backend"
	"github.com/yindia/cluster-vending/pkg/crossplane"
	crossplaneaws "github.com/yindia/cluster-vending/pkg/crossplane/aws"
	"github.com/yindia/cluster-vending/pkg/dag"
	"github.com/yindia/cluster-vending/pkg/kube"
)

// live is a Widget as a provider reports it, changed by edits.
func live(edits ...func(u *unstructured.Unstructured)) *unstructured.Unstructured {
	u := sample(widgetGVK, "w", map[string]any{"size": int64(1)})
	u.SetNamespace(worldNS)
	u.SetGeneration(1)
	reconciled(u)
	for _, edit := range edits {
		edit(u)
	}
	return u
}

func conditions(list ...map[string]any) func(u *unstructured.Unstructured) {
	return func(u *unstructured.Unstructured) {
		items := make([]any, 0, len(list))
		for _, c := range list {
			items = append(items, c)
		}
		u.Object["status"] = map[string]any{"conditions": items}
	}
}

// Failed is what the reconciler calls FAILED (managed.View): Synced False,
// not waiting for a reference, past the failure grace.
func TestJudge(t *testing.T) {
	syncedFalse := func(msg string) map[string]any {
		return map[string]any{"type": "Synced", "status": "False", "reason": "ReconcileError", "message": msg}
	}
	notReady := map[string]any{"type": "Ready", "status": "False", "reason": "Creating"}
	ready := map[string]any{"type": "Ready", "status": "True", "reason": "Available"}
	for name, tc := range map[string]struct {
		obj  *unstructured.Unstructured
		want dag.State
	}{
		"reconciled": {live(), dag.Ready},
		"failed":     {live(conditions(notReady, syncedFalse("InvalidParameter"))), dag.Failed},
		"failed in the grace after its creation": {live(conditions(notReady, syncedFalse("InvalidParameter")),
			func(u *unstructured.Unstructured) { u.SetCreationTimestamp(metav1.Now()) }), dag.Progressing},
		"waiting for a reference":                   {live(conditions(notReady, syncedFalse("cannot resolve references: role is not ready"))), dag.Progressing},
		"ready while the provider retries an error": {live(conditions(ready, syncedFalse("throttled"))), dag.Progressing},
		"paused": {live(conditions(notReady), func(u *unstructured.Unstructured) {
			u.SetAnnotations(map[string]string{"crossplane.io/paused": "true"})
		}), dag.Progressing},
		"creating": {live(conditions(notReady)), dag.Progressing},
		"new spec not acted on": {live(func(u *unstructured.Unstructured) {
			u.SetGeneration(2)
			reconciled(u)
			u.SetGeneration(3)
		}), dag.Progressing},
		"not a managed resource, no conditions": {func() *unstructured.Unstructured {
			u := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{"credentials": "x"}}}
			u.SetGroupVersionKind(gadgetGVK)
			u.SetName("config")
			return u
		}(), dag.Ready},
	} {
		t.Run(name, func(t *testing.T) {
			if got := judge(refOf(tc.obj), tc.obj); got.State != tc.want {
				t.Errorf("judge = %+v, want %s", got, tc.want)
			}
		})
	}
}

// difference: the desired object as a subset of the live one, and fields
// the platform's applies own that it no longer sets.
func TestDifference(t *testing.T) {
	want := sample(widgetGVK, "w", map[string]any{"size": int64(1), "tags": map[string]any{"team": "a"},
		"rules": []any{map[string]any{"port": int64(443)}}})
	want.SetLabels(map[string]string{"l": "v"})
	base := func(edits ...func(u *unstructured.Unstructured)) *unstructured.Unstructured {
		u := want.DeepCopy()
		for _, edit := range edits {
			edit(u)
		}
		return u
	}
	set := func(value any, path ...string) func(u *unstructured.Unstructured) {
		return func(u *unstructured.Unstructured) { _ = unstructured.SetNestedField(u.Object, value, path...) }
	}
	owned := func(fields string) func(u *unstructured.Unstructured) {
		return func(u *unstructured.Unstructured) {
			u.SetManagedFields([]metav1.ManagedFieldsEntry{
				{Manager: "someone-else", Operation: metav1.ManagedFieldsOperationApply, FieldsV1: &metav1.FieldsV1{Raw: []byte(`{"f:spec":{"f:other":{}}}`)}},
				{Manager: kube.FieldOwner, Operation: metav1.ManagedFieldsOperationApply, FieldsV1: &metav1.FieldsV1{Raw: []byte(fields)}},
			})
		}
	}
	for name, tc := range map[string]struct {
		live *unstructured.Unstructured
		diff string // empty: none
	}{
		"same": {base(), ""},
		"late-initialized fields, labels and annotations": {base(set("x", "spec", "forProvider", "region"),
			set(map[string]any{"port": int64(443), "protocol": "tcp"}, "spec", "forProvider", "rules", "0"),
			func(u *unstructured.Unstructured) {
				u.SetLabels(map[string]string{"l": "v", "added": "by-crossplane"})
				u.SetAnnotations(map[string]string{"crossplane.io/external-name": "w-123"})
			}), ""},
		"a number as JSON has it": {base(set(float64(1), "spec", "forProvider", "size")), ""},
		"a changed field":         {base(set(int64(2), "spec", "forProvider", "size")), "spec.forProvider.size"},
		"a changed nested field":  {base(set("b", "spec", "forProvider", "tags", "team")), "spec.forProvider.tags.team"},
		"a list of another length": {base(func(u *unstructured.Unstructured) {
			_ = unstructured.SetNestedSlice(u.Object, []any{map[string]any{"port": int64(443)}, map[string]any{"port": int64(80)}}, "spec", "forProvider", "rules")
		}), "spec.forProvider.rules"},
		"a changed label": {base(func(u *unstructured.Unstructured) { u.SetLabels(map[string]string{"l": "w"}) }), "metadata.labels.l"},
		"a field the platform applied and no longer sets": {base(set("old", "spec", "forProvider", "tags", "gone"),
			owned(`{"f:metadata":{"f:labels":{"f:l":{}}},"f:spec":{"f:forProvider":{"f:size":{},"f:tags":{".":{},"f:team":{},"f:gone":{}},"f:rules":{}}}}`)),
			"spec.forProvider.tags.gone is no longer set"},
		"a label the platform applied and no longer sets": {base(func(u *unstructured.Unstructured) {
			u.SetLabels(map[string]string{"l": "v", "old": "x"})
		}, owned(`{"f:metadata":{"f:labels":{"f:l":{}, "f:old":{}}}}`)), "metadata.labels.old is no longer set"},
		"fields only others own": {base(set("x", "spec", "other"), owned(`{"f:spec":{"f:forProvider":{"f:size":{}}}}`)), ""},
	} {
		t.Run(name, func(t *testing.T) {
			got := difference(want, tc.live)
			if tc.diff == "" && got != "" || tc.diff != "" && !strings.Contains(got, tc.diff) {
				t.Errorf("difference = %q, want %q", got, tc.diff)
			}
		})
	}
}

// A component the engine cannot apply is an error, and Status Unknown.
func TestManagedRefusesInvalidComponents(t *testing.T) {
	_, m := newManagedEnv(t)
	other := sample(widgetGVK, "w", nil)
	other.SetNamespace("elsewhere")
	nameless := sample(widgetGVK, "", nil)
	for name, c := range map[string]contract.Component{
		"another kind":      {Name: "a", Kind: contract.KindHelm, Objects: widget("a").Objects},
		"no objects":        {Name: "a", Kind: contract.KindCrossplane},
		"no name":           {Name: "a", Kind: contract.KindCrossplane, Objects: []*unstructured.Unstructured{nameless}},
		"another namespace": {Name: "a", Kind: contract.KindCrossplane, Objects: []*unstructured.Unstructured{other}},
		"twice":             {Name: "a", Kind: contract.KindCrossplane, Objects: append(widget("a").Objects, widget("a").Objects...)},
		"Owns, no Selector": {Name: "a", Kind: contract.KindCrossplane, Objects: widget("a").Objects, Owns: widget("a").Owns},
		"Selector, no Owns": {Name: "a", Kind: contract.KindCrossplane, Objects: widget("a").Objects, Selector: selector("a")},
		"nil object":        {Name: "a", Kind: contract.KindCrossplane, Objects: []*unstructured.Unstructured{nil}},
	} {
		t.Run(name, func(t *testing.T) {
			if s, err := m.Status(t.Context(), reachable, c); err == nil || s.State != dag.Unknown {
				t.Errorf("Status = %+v, %v; want Unknown and an error", s, err)
			}
			for verb, call := range map[string]func() error{
				"create": func() error { return m.Create(t.Context(), reachable, c) },
				"delete": func() error { return m.Delete(t.Context(), reachable, c) },
			} {
				if err := call(); err == nil {
					t.Errorf("%s: no error", verb)
				}
			}
		})
	}
	if err := m.Create(t.Context(), contract.Target{}, widget("a")); err == nil {
		t.Error("a target without a namespace: no error")
	}
}

// The management API briefly in the way is Transient; anything else
// counts.
func TestManagedClassifiesErrors(t *testing.T) {
	gr := schema.GroupResource{Group: widgetGVK.Group, Resource: "widgets"}
	for name, tc := range map[string]struct {
		err       error
		transient bool
	}{
		"throttled":   {apierrors.NewTooManyRequests("slow down", 1), true},
		"unavailable": {apierrors.NewServiceUnavailable("later"), true},
		"conflict":    {apierrors.NewConflict(gr, "w", errors.New("changed")), true},
		"timeout":     {apierrors.NewTimeoutError("timeout", 1), true},
		"refused":     {errDown, true},
		"invalid":     {apierrors.NewInvalid(widgetGVK.GroupKind(), "w", nil), false},
		"forbidden":   {apierrors.NewForbidden(gr, "w", errors.New("denied by a webhook")), false},
	} {
		t.Run(name, func(t *testing.T) {
			w, m := newManagedEnv(t)
			w.setFault(func(verb, _ string) error {
				if verb == "apply" {
					return tc.err
				}
				return nil
			})
			err := m.Create(t.Context(), reachable, widget("a"))
			if err == nil || contract.IsTransient(err) != tc.transient {
				t.Errorf("Create = %v (transient %v), want transient %v", err, contract.IsTransient(err), tc.transient)
			}
		})
	}
	w, m := newManagedEnv(t)
	w.setFault(func(verb, _ string) error {
		if verb == "get" {
			return apierrors.NewTooManyRequests("slow down", 1)
		}
		return nil
	})
	if s, err := m.Status(t.Context(), reachable, widget("a")); s.State != dag.Unknown || !contract.IsTransient(err) {
		t.Errorf("Status = %+v, %v; want Unknown and a transient error", s, err)
	}
	if err := m.Delete(t.Context(), reachable, widget("a")); !contract.IsTransient(err) {
		t.Errorf("Delete = %v, want a transient error", err)
	}
}

// asUnstructured are typed objects as a component carries them.
func asUnstructured(t *testing.T, objects ...runtime.Object) []*unstructured.Unstructured {
	t.Helper()
	scheme, err := kube.Scheme()
	if err != nil {
		t.Fatal(err)
	}
	out := make([]*unstructured.Unstructured, 0, len(objects))
	for _, obj := range objects {
		body, err := kube.ApplyObject(obj.(interface {
			runtime.Object
			metav1.Object
		}), scheme)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, body)
	}
	return out
}

// A component's IAM role on AWS (provider-upjet-aws objects and their
// Usages, rendered as pkg/crossplane/aws renders them) is created in
// order, Ready, and deleted without the Usage webhook refusing anything.
func TestManagedComponentIAMRole(t *testing.T) {
	w, m := newManagedEnv(t)
	ctx := t.Context()
	plan := crossplaneaws.ComponentIAMPlan{Namespace: worldNS, ProviderConfigName: "aws", TenantID: reachable.TenantID,
		ClusterID: reachable.ClusterID, ClusterName: "prod", ClusterPrefix: reachable.Prefix, Region: "eu-west-1",
		Component: "karpenter", Access: crossplaneaws.ComponentAccessPodIdentity,
		ServiceAccounts: []crossplaneaws.ServiceAccountPlan{{Namespace: "kube-system", Name: "karpenter"}},
		Policy:          `{"Version":"2012-10-17","Statement":[]}`, ManagedPolicyARNs: []string{"arn:aws:iam::aws:policy/ReadOnlyAccess"}}
	var objects []runtime.Object
	for _, obj := range crossplaneaws.ComponentIAMResources(plan) {
		objects = append(objects, obj)
	}
	c := contract.Component{Name: "karpenter", Kind: contract.KindCrossplane, Objects: asUnstructured(t, objects...),
		Owns:     []schema.GroupVersionKind{iamPolicy, iamRole, iamAttach, podIdentityGVK, usageGVK},
		Selector: crossplane.ComponentLabels(reachable.TenantID, reachable.ClusterID, "karpenter")}
	usages := 0
	for _, obj := range c.Objects {
		if _, ok := usageOf(obj); ok {
			usages++
		}
	}
	if usages == 0 {
		t.Fatal("the IAM role has no Usages")
	}
	settled(t, w, m, c)
	for range len(c.Objects) {
		must(t, m.Delete(ctx, reachable, c))
		must(t, w.Settle(ctx))
	}
	wantState(t, m, c, dag.Absent, "after deleting")
	if w.refused != 0 {
		t.Errorf("the Usage webhook refused %d deletes", w.refused)
	}
}

var podIdentityGVK = awseks.CRDGroupVersion.WithKind(awseks.PodIdentityAssociation_Kind)

// The retry token is the engine's clock.
func TestManagedRetryToken(t *testing.T) {
	w, m := newManagedEnv(t)
	at := time.Date(2026, 12, 30, 9, 0, 0, 0, time.UTC)
	m.now = func() time.Time { return at }
	c := widget("a")
	settled(t, w, m, c)
	u := w.object(t, widgetGVK, "a-first")
	failed(u)
	must(t, w.kube.Update(t.Context(), u))
	must(t, m.Update(t.Context(), reachable, c))
	if got := w.object(t, widgetGVK, "a-first").GetAnnotations()[ReconcileRequestedAnnotation]; got != at.Format(time.RFC3339Nano) {
		t.Errorf("token %q, want the engine's clock", got)
	}
}

func TestRegisterManaged(t *testing.T) {
	r := contract.NewRegistry()
	must(t, RegisterManaged(r))
	if err := RegisterManaged(r); err == nil {
		t.Error("registered twice: no error")
	}
	if _, err := NewManaged(contract.Deps{}); err == nil || !strings.Contains(err.Error(), "no management cluster client") {
		t.Errorf("NewManaged without a client: %v", err)
	}
}
