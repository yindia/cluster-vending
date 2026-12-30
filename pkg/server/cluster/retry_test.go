package cluster

import (
	"strings"
	"testing"

	"connectrpc.com/connect/v2"

	cloudv1 "github.com/yindia/cluster-vending/pkg/gen/go/cloud/v1"
	reconcilecluster "github.com/yindia/cluster-vending/pkg/reconcile/cluster"
)

const (
	phaseFailed = cloudv1.ComponentPhase_COMPONENT_PHASE_FAILED
	phaseReady  = cloudv1.ComponentPhase_COMPONENT_PHASE_READY
)

func failingCluster() ([]retryComponent, *cloudv1.ClusterRollout) {
	comps := []retryComponent{
		{Name: "kyverno", Kind: cloudv1.RetryItemKind_RETRY_ITEM_KIND_PLATFORM_COMPONENT, Phase: phaseFailed,
			Chart: "kyverno", Message: "chart kyverno: create failed: connection reset by peer"},
		{Name: "karpenter", Kind: cloudv1.RetryItemKind_RETRY_ITEM_KIND_PLATFORM_COMPONENT, Phase: phaseFailed,
			Message: "component karpenter uses IRSA, which cluster demo has off: set spec.aws.irsa to true on the cluster first"},
		{Name: "istiod", Kind: cloudv1.RetryItemKind_RETRY_ITEM_KIND_PLATFORM_COMPONENT, Phase: phaseReady},
		{Name: "gpu-operator", Kind: cloudv1.RetryItemKind_RETRY_ITEM_KIND_TENANT_COMPONENT, Phase: phaseFailed,
			Chart: "gpu-operator", Message: "chart gpu-operator: timed out"},
	}
	rollout := &cloudv1.ClusterRollout{Channel: "alpha", ToVersion: "1.37", Result: cloudv1.ClusterRolloutResult_CLUSTER_ROLLOUT_RESULT_TIMED_OUT}
	return comps, rollout
}

func byName(items []*cloudv1.RetryItem) map[string]*cloudv1.RetryItem {
	out := map[string]*cloudv1.RetryItem{}
	for _, it := range items {
		out[it.GetName()] = it
	}
	return out
}

// With nothing named, everything that failed: a chart that failed is
// tried again, a precondition says what to fix, the failed upgrade is
// tried again, and what is fine is left out.
func TestRetryPlanEverythingFailed(t *testing.T) {
	comps, rollout := failingCluster()

	items, retry, err := retryPlan(comps, nil, rollout, nil, retryAsk{})

	if err != nil {
		t.Fatal(err)
	}
	got := byName(items)
	if len(got) != 4 || got["istiod"] != nil {
		t.Fatalf("items = %v", items)
	}
	if got["kyverno"].GetAction() != cloudv1.RetryAction_RETRY_ACTION_RETRY || got["gpu-operator"].GetAction() != cloudv1.RetryAction_RETRY_ACTION_RETRY {
		t.Errorf("failed charts not retried: %v", items)
	}
	if fix := got["karpenter"]; fix.GetAction() != cloudv1.RetryAction_RETRY_ACTION_FIX || !strings.Contains(fix.GetMessage(), "spec.aws.irsa") {
		t.Errorf("precondition = %v, want FIX saying what to change", fix)
	}
	if up := got[upgradeItem]; up.GetAction() != cloudv1.RetryAction_RETRY_ACTION_RETRY || up.GetKind() != cloudv1.RetryItemKind_RETRY_ITEM_KIND_UPGRADE {
		t.Errorf("upgrade = %v", up)
	}
	if !retry.Upgrade || len(retry.Components) != 2 || !retry.Has("kyverno") || !retry.Has("gpu-operator") || retry.Has("karpenter") {
		t.Errorf("request = %+v: only what is retried", retry)
	}
}

// Named ones only; a named one that has not failed says so; an unknown
// name is an error; the upgrade only with upgrade: true.
func TestRetryPlanNamed(t *testing.T) {
	comps, rollout := failingCluster()

	items, retry, err := retryPlan(comps, nil, rollout, nil, retryAsk{names: []string{"istiod", "kyverno"}})

	if err != nil {
		t.Fatal(err)
	}
	got := byName(items)
	if len(got) != 2 || got[upgradeItem] != nil {
		t.Fatalf("items = %v", items)
	}
	if ok := got["istiod"]; ok.GetAction() != cloudv1.RetryAction_RETRY_ACTION_NOTHING || !strings.Contains(ok.GetMessage(), "istiod is Ready") {
		t.Errorf("istiod = %v", ok)
	}
	if retry.Upgrade || len(retry.Components) != 1 || !retry.Has("kyverno") {
		t.Errorf("request = %+v", retry)
	}
	if _, _, err := retryPlan(comps, nil, rollout, nil, retryAsk{names: []string{"nope"}}); err == nil || !strings.Contains(err.Error(), "nope") {
		t.Errorf("unknown component: %v", err)
	}
	items, retry, _ = retryPlan(comps, nil, nil, nil, retryAsk{upgrade: true})
	if up := byName(items)[upgradeItem]; up.GetAction() != cloudv1.RetryAction_RETRY_ACTION_NOTHING || retry.Upgrade {
		t.Errorf("no failed upgrade: %v, %+v", up, retry)
	}
}

// A cluster where nothing failed: no items, nothing to record.
func TestRetryPlanNothingFailed(t *testing.T) {
	comps := []retryComponent{{Name: "istiod", Kind: cloudv1.RetryItemKind_RETRY_ITEM_KIND_PLATFORM_COMPONENT, Phase: phaseReady}}

	items, retry, err := retryPlan(comps, nil, nil, nil, retryAsk{})

	if err != nil || len(items) != 0 || retry.Upgrade || len(retry.Components) != 0 {
		t.Fatalf("items = %v, request = %+v, err = %v", items, retry, err)
	}
}

// keptKarpenter is a cluster whose Karpenter is kept off: it runs its own
// Helm release of it.
func keptKarpenter() []reconcilecluster.KeptOffInstall {
	return []reconcilecluster.KeptOffInstall{{Name: "karpenter", Release: "karpenter", Namespace: "kube-system",
		Chart: "karpenter", Version: "1.8.1"}}
}

// --adopt of a kept-off component: one ADOPT item saying what happens to
// the cluster's release, recorded as an adoption (not a retry).
func TestRetryPlanAdoptsAKeptOffComponent(t *testing.T) {
	comps, rollout := failingCluster()

	items, retry, err := retryPlan(comps[2:3], keptKarpenter(), rollout, nil, retryAsk{adopt: []string{"karpenter"}})

	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 {
		t.Fatalf("items = %v, want the adoption only", items)
	}
	want := "karpenter: the existing Helm release karpenter in kube-system will be upgraded to the platform's chart karpenter 1.8.1 and owned by the platform"
	if it := items[0]; it.GetAction() != cloudv1.RetryAction_RETRY_ACTION_ADOPT || !strings.HasPrefix(it.GetMessage(), want) ||
		it.GetKind() != cloudv1.RetryItemKind_RETRY_ITEM_KIND_PLATFORM_COMPONENT {
		t.Errorf("item = %v, want ADOPT: %s", it, want)
	}
	if !retry.Adopts("karpenter") || retry.Has("karpenter") || retry.Upgrade || len(retry.Components) != 0 {
		t.Errorf("request = %+v, want karpenter adopted only", retry)
	}
}

// Only a kept-off component can be adopted: any other name is refused,
// saying which are kept off.
func TestRetryPlanRefusesToAdoptWhatIsNotKeptOff(t *testing.T) {
	comps, rollout := failingCluster()
	for _, tt := range []struct {
		name string
		kept []reconcilecluster.KeptOffInstall
		want string
	}{
		{"istiod", keptKarpenter(), "kept off on this cluster: karpenter"},
		{"nope", nil, "kept off on this cluster: none"},
	} {
		_, _, err := retryPlan(comps, tt.kept, rollout, nil, retryAsk{adopt: []string{tt.name}})
		if connect.CodeOf(err) != connect.CodeInvalidArgument || !strings.Contains(err.Error(), tt.name) || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("adopt %s: %v, want InvalidArgument saying %q", tt.name, err, tt.want)
		}
	}
	if _, _, err := retryPlan(comps, keptKarpenter(), rollout, nil, retryAsk{names: []string{"karpenter"}, adopt: []string{"karpenter"}}); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("retried and adopted at once: %v, want InvalidArgument", err)
	}
}

// A retry of everything, or one naming a kept-off component, checks the
// kept-off components again: a RECHECK item each, recorded as a retry of
// the component.
func TestRetryPlanRechecksKeptOffComponents(t *testing.T) {
	ready := []retryComponent{{Name: "istiod", Kind: cloudv1.RetryItemKind_RETRY_ITEM_KIND_PLATFORM_COMPONENT, Phase: phaseReady}}
	for _, ask := range []retryAsk{{}, {names: []string{"karpenter"}}} {
		items, retry, err := retryPlan(ready, keptKarpenter(), nil, nil, ask)

		if err != nil {
			t.Fatal(err)
		}
		it := byName(items)["karpenter"]
		if len(items) != 1 || it.GetAction() != cloudv1.RetryAction_RETRY_ACTION_RECHECK ||
			!strings.Contains(it.GetMessage(), "checked again") || !strings.Contains(it.GetMessage(), "--adopt karpenter") {
			t.Errorf("%+v: items = %v, want karpenter RECHECK", ask, items)
		}
		if !retry.Has("karpenter") || retry.Adopts("karpenter") {
			t.Errorf("%+v: request = %+v, want karpenter checked again", ask, retry)
		}
	}
	// The upgrade alone does not check them.
	items, retry, _ := retryPlan(ready, keptKarpenter(), nil, nil, retryAsk{upgrade: true})
	if byName(items)["karpenter"] != nil || retry.Has("karpenter") {
		t.Errorf("upgrade only: %v, %+v", items, retry)
	}
}
