package backend

import (
	"encoding/json"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	contract "github.com/yindia/cluster-vending/pkg/component/backend"
	crossplaneaws "github.com/yindia/cluster-vending/pkg/crossplane/aws"
)

// goldenCases are components with what pkg/component.planComponent makes
// of the same definition today: the plan PlatformSet renders.
func goldenCases() map[string]struct {
	c    contract.Component
	plan crossplaneaws.PlatformComponentPlan
} {
	repo := "https://charts.example.com"
	chart := func(name, version string) crossplaneaws.HelmChart {
		return crossplaneaws.HelmChart{Repository: repo, Name: name, Version: version}
	}
	values := func() map[string]any {
		return map[string]any{"replicas": int64(2), "nested": map[string]any{"on": true}}
	}

	plain := helmComponent("metrics-server")
	plain.Values = values()

	full := helmComponent("istio")
	full.Values = values()
	full.Helm = &contract.HelmSpec{
		Chart:   contract.HelmChart{Repository: "oci://registry.example.com/charts", Name: "istiod", PlainHTTP: true, InsecureSkipTLSVerify: true},
		CRDs:    &contract.HelmChart{Repository: repo, Name: "istio-base"},
		Timeout: 15 * time.Minute,
		Companions: []contract.HelmCompanion{{Name: "istio-gateway", Version: "1.2.0",
			Chart: contract.HelmChart{Repository: repo, Name: "gateway"}, Values: map[string]any{"replicas": int64(3)}}},
	}

	empty := helmComponent("policies")
	empty.Values = nil

	return map[string]struct {
		c    contract.Component
		plan crossplaneaws.PlatformComponentPlan
	}{
		"one chart": {plain, crossplaneaws.PlatformComponentPlan{Name: "metrics-server", Namespace: "kube-system",
			Main: crossplaneaws.HelmReleasePlan{Name: "metrics-server", Chart: chart("metrics-server", "1.0.0"), Values: values()}}},
		"crds, options and a companion": {full, crossplaneaws.PlatformComponentPlan{Name: "istio", Namespace: "kube-system",
			CRDs: &crossplaneaws.HelmReleasePlan{Name: "istio-crds", Chart: chart("istio-base", "1.0.0"), Timeout: 15 * time.Minute},
			Main: crossplaneaws.HelmReleasePlan{Name: "istio", Values: values(), SkipCRDs: true, Timeout: 15 * time.Minute,
				Chart: crossplaneaws.HelmChart{Repository: "oci://registry.example.com/charts", Name: "istiod", Version: "1.0.0",
					PlainHTTP: true, InsecureSkipTLSVerify: true}},
			Companions: []crossplaneaws.HelmReleasePlan{{Name: "istio-gateway", Chart: chart("gateway", "1.2.0"),
				Values: map[string]any{"replicas": int64(3)}, Timeout: 15 * time.Minute}}}},
		"no values": {empty, crossplaneaws.PlatformComponentPlan{Name: "policies", Namespace: "kube-system",
			Main: crossplaneaws.HelmReleasePlan{Name: "policies", Chart: chart("policies", "1.0.0")}}},
	}
}

// today renders plan as PlatformSet does for the reachable cluster: its
// Release objects, in order.
func today(plan crossplaneaws.PlatformComponentPlan) []*unstructured.Unstructured {
	p := crossplaneaws.PlatformPlan{Namespace: reachable.Namespace, TenantID: reachable.TenantID,
		ClusterID: reachable.ClusterID, ClusterPrefix: reachable.Prefix, Components: []crossplaneaws.PlatformComponentPlan{plan}}
	var out []*unstructured.Unstructured
	for _, obj := range crossplaneaws.PlatformSet(p).Objects() {
		if u, ok := obj.(*unstructured.Unstructured); ok && u.GroupVersionKind() == crossplaneaws.HelmReleaseGVK {
			out = append(out, u)
		}
	}
	return out
}

// normal is what of a Release the platform writes, as JSON: no server
// fields, no status, and values as JSON has them.
func normal(t *testing.T, u *unstructured.Unstructured) string {
	t.Helper()
	meta := map[string]any{"name": u.GetName(), "namespace": u.GetNamespace(),
		"labels": u.GetLabels(), "annotations": u.GetAnnotations()}
	raw, err := json.Marshal(map[string]any{"apiVersion": u.GetAPIVersion(), "kind": u.GetKind(), "metadata": meta, "spec": u.Object["spec"]})
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// The engine renders the same Release objects as PlatformSet, and writes
// exactly those into the management cluster.
func TestReleasesAreTodays(t *testing.T) {
	for name, tc := range goldenCases() {
		t.Run(name, func(t *testing.T) {
			want := today(tc.plan)
			got, err := render(reachable, tc.c)
			if err != nil {
				t.Fatal(err)
			}
			if len(got.objects) != len(want) {
				t.Fatalf("%d Releases, want %d", len(got.objects), len(want))
			}
			for i := range want {
				if g, w := normal(t, got.objects[i]), normal(t, want[i]); g != w {
					t.Errorf("Release %d renders\n%s\nwant\n%s", i, g, w)
				}
			}

			// Written, one step at a time (each after the one before is
			// deployed), they are the same.
			w, h := newEnv(t)
			for range want {
				must(t, h.Update(t.Context(), reachable, tc.c))
				must(t, w.Settle(t.Context()))
			}
			for i := range want {
				live := w.get(t, want[i].GetName())
				if live == nil {
					t.Fatalf("Release %s was not written", want[i].GetName())
				}
				if g, wn := normal(t, live), normal(t, want[i]); g != wn {
					t.Errorf("Release %d is written as\n%s\nwant\n%s", i, g, wn)
				}
			}
		})
	}
}
