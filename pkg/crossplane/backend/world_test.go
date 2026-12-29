package backend

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	contract "github.com/yindia/cluster-vending/pkg/component/backend"
	"github.com/yindia/cluster-vending/pkg/component/backend/backendtest"
	crossplaneaws "github.com/yindia/cluster-vending/pkg/crossplane/aws"
	"github.com/yindia/cluster-vending/pkg/kube"
)

const (
	worldNS           = "tenant-acme"
	unreachableNS     = "tenant-unreachable"
	providerFinalizer = "finalizer.managedresource.crossplane.io"
)

var (
	reachable   = contract.Target{TenantID: "acme", ClusterID: "c-1", Prefix: "prod-0a1b2c", Namespace: worldNS}
	unreachable = contract.Target{TenantID: "acme", ClusterID: "c-2", Prefix: "dev-3d4e5f", Namespace: unreachableNS}
)

var errDown = errors.New("dial tcp 10.0.0.1:443: connect: connection refused")

// world is a management cluster with provider-helm faked: Settle does what
// the provider would, in time.
type world struct {
	kube client.Client
}

// newWorld is an empty management cluster whose API fails for anything
// in unreachableNS.
func newWorld(t *testing.T) world {
	t.Helper()
	scheme, err := kube.Scheme()
	if err != nil {
		t.Fatal(err)
	}
	down := func(ns string) error {
		if ns == unreachableNS {
			return errDown
		}
		return nil
	}
	k := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if err := down(key.Namespace); err != nil {
				return err
			}
			return c.Get(ctx, key, obj, opts...)
		},
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if err := down((&client.ListOptions{}).ApplyOptions(opts).Namespace); err != nil {
				return err
			}
			return c.List(ctx, list, opts...)
		},
		Apply: func(ctx context.Context, c client.WithWatch, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
			if u, ok := obj.(interface{ GetNamespace() *string }); ok && u.GetNamespace() != nil {
				if err := down(*u.GetNamespace()); err != nil {
					return err
				}
			}
			return c.Apply(ctx, obj, opts...)
		},
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			if err := down(obj.GetNamespace()); err != nil {
				return err
			}
			return c.Delete(ctx, obj, opts...)
		},
	}).Build()
	return world{kube: k}
}

func releaseList() *unstructured.UnstructuredList {
	l := &unstructured.UnstructuredList{}
	l.SetGroupVersionKind(crossplaneaws.HelmReleaseGVK.GroupVersion().WithKind(crossplaneaws.HelmReleaseGVK.Kind + "List"))
	return l
}

// failedAtRetry marks a Release the world failed: the RetriedAtAnnotation
// it had then. provider-helm, having given up its retries, tries it again
// only once that annotation changes.
const failedAtRetry = "test.cluster-vending.io/failed-at-retry"

// Settle is provider-helm catching up: a deleted Release is uninstalled
// and goes, every other one is deployed, Ready and Synced, but a failed
// one that was not told to try again since it failed.
func (w world) Settle(ctx context.Context) error {
	list := releaseList()
	if err := w.kube.List(ctx, list, client.InNamespace(worldNS)); err != nil {
		return err
	}
	for i := range list.Items {
		r := &list.Items[i]
		a := r.GetAnnotations()
		retried, failed := a[failedAtRetry]
		switch {
		case r.GetDeletionTimestamp() != nil:
			r.SetFinalizers(nil)
		case failed && retried == a[RetriedAtAnnotation]:
			continue // Helm gave up; nothing told it to try again
		default:
			delete(a, failedAtRetry)
			r.SetAnnotations(a)
			r.SetFinalizers([]string{providerFinalizer})
			deployed(r, 1)
		}
		if err := w.kube.Update(ctx, r); client.IgnoreNotFound(err) != nil {
			return fmt.Errorf("settle %s: %w", r.GetName(), err)
		}
	}
	return nil
}

// deployed sets r's status as provider-helm reports a deployed release.
func deployed(r *unstructured.Unstructured, revision int64) {
	at := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC).Format(time.RFC3339)
	r.Object["status"] = map[string]any{
		"atProvider": map[string]any{"state": crossplaneaws.HelmDeployed, "revision": revision},
		"conditions": []any{
			map[string]any{"type": "Ready", "status": "True", "reason": "Available", "lastTransitionTime": at, "observedGeneration": r.GetGeneration()},
			map[string]any{"type": "Synced", "status": "True", "reason": "ReconcileSuccess", "lastTransitionTime": at},
		},
	}
}

// failComponent makes every Release of c on t fail as Helm reports a
// release it gave up on: a counted error, after its rollback retries.
func failComponent(ctx context.Context, e backendtest.Env, t contract.Target, c contract.Component) error {
	h := e.Backend.(*Helm)
	r, err := render(t, c)
	if err != nil {
		return err
	}
	for _, name := range r.names {
		u := emptyRelease(t.Namespace, name)
		if err := h.kube.Get(ctx, client.ObjectKeyFromObject(u), u); err != nil {
			return err
		}
		a := u.GetAnnotations()
		a[failedAtRetry] = a[RetriedAtAnnotation]
		u.SetAnnotations(a)
		u.Object["status"] = map[string]any{
			"failed":     int64(crossplaneaws.HelmRollbackLimit),
			"atProvider": map[string]any{"state": "failed", "revision": int64(2)},
			"conditions": []any{
				map[string]any{"type": "Ready", "status": "False", "reason": "Unavailable"},
				map[string]any{"type": "Synced", "status": "False", "reason": "ReconcileError",
					"message": "failed post-install: hook post-install-job failed: BackoffLimitExceeded"},
			},
		}
		if err := h.kube.Update(ctx, u); err != nil {
			return err
		}
	}
	return nil
}

// get is the Release object name in the world; nil when there is none.
func (w world) get(t *testing.T, name string) *unstructured.Unstructured {
	t.Helper()
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(crossplaneaws.HelmReleaseGVK)
	err := w.kube.Get(t.Context(), client.ObjectKey{Namespace: worldNS, Name: name}, u)
	if client.IgnoreNotFound(err) != nil {
		t.Fatal(err)
	}
	if err != nil {
		return nil
	}
	return u
}

// helmComponent is a component with one chart.
func helmComponent(name string) contract.Component {
	return contract.Component{
		Name: name, Kind: contract.KindHelm, Namespace: "kube-system", Version: "1.0.0",
		Values: map[string]any{"replicas": int64(2), "nested": map[string]any{"on": true}},
		Helm:   &contract.HelmSpec{Chart: contract.HelmChart{Repository: "https://charts.example.com", Name: name}},
	}
}

// withCRDs is c with a chart of its CustomResourceDefinitions.
func withCRDs(c contract.Component) contract.Component {
	spec := *c.Helm
	spec.CRDs = &contract.HelmChart{Repository: "https://charts.example.com", Name: c.Name + "-crd"}
	c.Helm = &spec
	return c
}
