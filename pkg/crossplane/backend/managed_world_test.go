package backend

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	contract "github.com/yindia/cluster-vending/pkg/component/backend"
	"github.com/yindia/cluster-vending/pkg/component/backend/backendtest"
	"github.com/yindia/cluster-vending/pkg/kube"
)

// The kinds of the managed world: a made-up cloud's managed resources (the
// engine is cloud-agnostic), registered as unstructured, and Crossplane's
// Usage. Real provider-upjet-aws objects are in a few tests too.
var (
	widgetGVK = schema.GroupVersionKind{Group: "example.crossplane.io", Version: "v1alpha1", Kind: "Widget"}
	gadgetGVK = schema.GroupVersionKind{Group: "example.crossplane.io", Version: "v1alpha1", Kind: "Gadget"}
	usageGVK  = schema.GroupVersionKind{Group: "protection.crossplane.io", Version: "v1beta1", Kind: "Usage"}
	iamRole   = schema.GroupVersionKind{Group: "iam.aws.m.upbound.io", Version: "v1beta1", Kind: "Role"}
	iamPolicy = schema.GroupVersionKind{Group: "iam.aws.m.upbound.io", Version: "v1beta1", Kind: "Policy"}
	iamAttach = schema.GroupVersionKind{Group: "iam.aws.m.upbound.io", Version: "v1beta1", Kind: "RolePolicyAttachment"}
	worldGVKs = []schema.GroupVersionKind{widgetGVK, gadgetGVK, usageGVK, iamRole, iamPolicy, iamAttach, podIdentityGVK}
)

// failedAtToken marks an object the world failed: the reconcile request
// token it had then. The provider, having given up, tries again only once
// that token changes.
const failedAtToken = "test.cluster-vending.io/failed-at-token"

// lateInitialized is the field the world's provider late-initializes on
// every managed resource it reconciles.
const lateInitialized = "lateInitialized"

// managedWorld is a management cluster with a Crossplane provider faked:
// Settle does what the provider and Crossplane would, in time. Deleting an
// object a Usage names as "of" is refused, as the Usage webhook does.
type managedWorld struct {
	kube client.Client
	mu   sync.Mutex
	// refused counts the deletes the Usage webhook refused.
	refused int
	// writes counts the applies and patches of objects, by name.
	writes map[string]int
	// fault, when set, fails a call: verb is apply, get, list, delete or
	// patch.
	fault func(verb string, name string) error
}

func newManagedWorld(t *testing.T) *managedWorld {
	t.Helper()
	scheme, err := kube.Scheme()
	if err != nil {
		t.Fatal(err)
	}
	for _, gvk := range []schema.GroupVersionKind{widgetGVK, gadgetGVK} {
		scheme.AddKnownTypeWithName(gvk, &unstructured.Unstructured{})
		scheme.AddKnownTypeWithName(gvk.GroupVersion().WithKind(gvk.Kind+"List"), &unstructured.UnstructuredList{})
	}
	w := &managedWorld{writes: map[string]int{}}
	check := func(verb, ns, name string) error {
		if ns == unreachableNS {
			return errDown
		}
		w.mu.Lock()
		fault := w.fault
		w.mu.Unlock()
		if fault != nil {
			return fault(verb, name)
		}
		return nil
	}
	w.kube = fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if err := check("get", key.Namespace, key.Name); err != nil {
				return err
			}
			return c.Get(ctx, key, obj, opts...)
		},
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if err := check("list", (&client.ListOptions{}).ApplyOptions(opts).Namespace, ""); err != nil {
				return err
			}
			return c.List(ctx, list, opts...)
		},
		Apply: func(ctx context.Context, c client.WithWatch, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
			var ns, name string
			if u, ok := obj.(interface{ GetNamespace() *string }); ok && u.GetNamespace() != nil {
				ns = *u.GetNamespace()
			}
			if u, ok := obj.(interface{ GetName() *string }); ok && u.GetName() != nil {
				name = *u.GetName()
			}
			if err := check("apply", ns, name); err != nil {
				return err
			}
			w.count(name)
			return c.Apply(ctx, obj, opts...)
		},
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if err := check("patch", obj.GetNamespace(), obj.GetName()); err != nil {
				return err
			}
			w.count(obj.GetName())
			return c.Patch(ctx, obj, patch, opts...)
		},
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			if err := check("delete", obj.GetNamespace(), obj.GetName()); err != nil {
				return err
			}
			if by := w.usedBy(ctx, c, obj); by != "" {
				w.mu.Lock()
				w.refused++
				w.mu.Unlock()
				return apierrors.NewConflict(schema.GroupResource{Group: obj.GetObjectKind().GroupVersionKind().Group, Resource: obj.GetObjectKind().GroupVersionKind().Kind},
					obj.GetName(), fmt.Errorf(`admission webhook "nousages.protection.crossplane.io" denied the request: This resource is in-use by 1 usage(s), including the Usage %q`, by))
			}
			return c.Delete(ctx, obj, opts...)
		},
	}).Build()
	return w
}

func (w *managedWorld) count(name string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.writes[name]++
}

func (w *managedWorld) setFault(f func(verb, name string) error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.fault = f
}

// usedBy is the Usage that names obj as "of"; empty when none does.
func (w *managedWorld) usedBy(ctx context.Context, c client.Client, obj client.Object) string {
	gvk := obj.GetObjectKind().GroupVersionKind()
	if gvk.Kind == "Usage" {
		return ""
	}
	l := &unstructured.UnstructuredList{}
	l.SetGroupVersionKind(usageGVK.GroupVersion().WithKind("UsageList"))
	if err := c.List(ctx, l, client.InNamespace(obj.GetNamespace())); err != nil {
		return ""
	}
	for _, u := range l.Items {
		kind, _, _ := unstructured.NestedString(u.Object, "spec", "of", "kind")
		name, _, _ := unstructured.NestedString(u.Object, "spec", "of", "resourceRef", "name")
		if kind == gvk.Kind && name == obj.GetName() {
			return u.GetName()
		}
	}
	return ""
}

// all are the world's objects in worldNS.
func (w *managedWorld) all(ctx context.Context) ([]*unstructured.Unstructured, error) {
	var out []*unstructured.Unstructured
	for _, gvk := range worldGVKs {
		l := &unstructured.UnstructuredList{}
		l.SetGroupVersionKind(gvk.GroupVersion().WithKind(gvk.Kind + "List"))
		if err := w.kube.List(ctx, l, client.InNamespace(worldNS)); err != nil {
			return nil, err
		}
		for i := range l.Items {
			out = append(out, &l.Items[i])
		}
	}
	return out, nil
}

// Settle is the provider and Crossplane catching up: a deleted object goes
// (its Usages garbage-collected with it), a failed one not told to try
// again since it failed stays failed, every other one is reconciled:
// Ready and Synced at its generation, its late-initialized field set.
func (w *managedWorld) Settle(ctx context.Context) error {
	objects, err := w.all(ctx)
	if err != nil {
		return err
	}
	exists := map[string]bool{}
	for _, u := range objects {
		exists[u.GetKind()+"/"+u.GetName()] = u.GetDeletionTimestamp() == nil
	}
	for _, u := range objects {
		a := u.GetAnnotations()
		token, failed := a[failedAtToken]
		switch {
		case u.GetDeletionTimestamp() != nil:
			u.SetFinalizers(nil)
		case u.GetKind() == "Usage":
			if by, _, _ := unstructured.NestedString(u.Object, "spec", "by", "resourceRef", "name"); by != "" {
				kind, _, _ := unstructured.NestedString(u.Object, "spec", "by", "kind")
				if !exists[kind+"/"+by] && resolved(u) {
					// Owner-referenced to its user once resolved: garbage-collected with it.
					if err := client.IgnoreNotFound(w.kube.Delete(ctx, u)); err != nil {
						return err
					}
					continue
				}
				if !exists[kind+"/"+by] {
					continue // not resolved: Crossplane retries; no owner reference yet
				}
			}
			reconciled(u)
		case failed && token == a[ReconcileRequestedAnnotation]:
			continue
		default:
			delete(a, failedAtToken)
			u.SetAnnotations(a)
			u.SetFinalizers([]string{providerFinalizer})
			if _, ok := u.Object["spec"].(map[string]any)["forProvider"]; ok {
				_ = unstructured.SetNestedField(u.Object, "set-by-the-provider", "spec", "forProvider", lateInitialized)
			}
			reconciled(u)
		}
		if err := client.IgnoreNotFound(w.kube.Update(ctx, u)); err != nil {
			return fmt.Errorf("settle %s %s: %w", u.GetKind(), u.GetName(), err)
		}
	}
	return nil
}

// resolved reports whether Crossplane reconciled the Usage u: it then
// owner-references it to its user.
func resolved(u *unstructured.Unstructured) bool {
	conditions, _, _ := unstructured.NestedSlice(u.Object, "status", "conditions")
	return len(conditions) > 0
}

// reconciled sets u's conditions as Crossplane reports a reconciled object.
func reconciled(u *unstructured.Unstructured) {
	at := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC).Format(time.RFC3339)
	u.Object["status"] = map[string]any{"conditions": []any{
		map[string]any{"type": "Ready", "status": "True", "reason": "Available", "lastTransitionTime": at, "observedGeneration": u.GetGeneration()},
		map[string]any{"type": "Synced", "status": "True", "reason": "ReconcileSuccess", "lastTransitionTime": at, "observedGeneration": u.GetGeneration()},
	}}
}

// failed sets u's conditions as a provider reports an object it cannot
// create, past the failure grace, and marks it failed at its current token.
func failed(u *unstructured.Unstructured) {
	a := u.GetAnnotations()
	if a == nil {
		a = map[string]string{}
	}
	a[failedAtToken] = a[ReconcileRequestedAnnotation]
	u.SetAnnotations(a)
	u.Object["status"] = map[string]any{"conditions": []any{
		map[string]any{"type": "Ready", "status": "False", "reason": "Creating"},
		map[string]any{"type": "Synced", "status": "False", "reason": "ReconcileError",
			"message": "create failed: InvalidParameterValue: the value is not valid"},
	}}
}

// failObjects makes every managed resource of c on t fail.
func failObjects(ctx context.Context, e backendtest.Env, t contract.Target, c contract.Component) error {
	m := e.Backend.(*Managed)
	for _, obj := range c.Objects {
		if _, ok := usageOf(obj); ok {
			continue
		}
		u := emptyOf(refOf(obj))
		u.SetNamespace(t.Namespace)
		if err := m.kube.Get(ctx, client.ObjectKeyFromObject(u), u); err != nil {
			return err
		}
		failed(u)
		if err := m.kube.Update(ctx, u); err != nil {
			return err
		}
	}
	return nil
}

// object is the world's object of gvk named name; nil when there is none.
func (w *managedWorld) object(t *testing.T, gvk schema.GroupVersionKind, name string) *unstructured.Unstructured {
	t.Helper()
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(gvk)
	err := w.kube.Get(t.Context(), client.ObjectKey{Namespace: worldNS, Name: name}, u)
	if client.IgnoreNotFound(err) != nil {
		t.Fatal(err)
	}
	if err != nil {
		return nil
	}
	return u
}

// sample is a managed resource of gvk named name with spec.forProvider.
func sample(gvk schema.GroupVersionKind, name string, forProvider map[string]any) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{
		"forProvider":       forProvider,
		"providerConfigRef": map[string]any{"name": "default", "kind": "ProviderConfig"},
	}}}
	u.SetGroupVersionKind(gvk)
	u.SetName(name)
	return u
}

// usageObject is a Usage: of cannot be deleted while by exists.
func usageObject(name string, of, by *unstructured.Unstructured) *unstructured.Unstructured {
	ref := func(o *unstructured.Unstructured) map[string]any {
		return map[string]any{"apiVersion": o.GetAPIVersion(), "kind": o.GetKind(), "resourceRef": map[string]any{"name": o.GetName()}}
	}
	u := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{
		"of": ref(of), "by": ref(by), "replayDeletion": true,
	}}}
	u.SetGroupVersionKind(usageGVK)
	u.SetName(name)
	return u
}

// selector is the component labels of the managed world's components.
func selector(component string) map[string]string {
	return map[string]string{"cloud.cluster-vending.io/component": component, "cloud.cluster-vending.io/cluster": "c-1"}
}

// widgets is a component of two Widgets and a Gadget that uses the
// second one (a Usage keeps the Widget while the Gadget exists).
func widgets(name string) contract.Component {
	first := sample(widgetGVK, name+"-first", map[string]any{"size": int64(1), "tags": map[string]any{"team": "a"}})
	second := sample(widgetGVK, name+"-second", map[string]any{"size": int64(2)})
	gadget := sample(gadgetGVK, name+"-gadget", map[string]any{"widgets": []any{map[string]any{"name": name + "-second"}}})
	return contract.Component{
		Name: name, Kind: contract.KindCrossplane,
		Objects:  []*unstructured.Unstructured{first, second, gadget, usageObject(name+"-usage", second, gadget)},
		Owns:     []schema.GroupVersionKind{widgetGVK, gadgetGVK, usageGVK},
		Selector: selector(name),
	}
}
