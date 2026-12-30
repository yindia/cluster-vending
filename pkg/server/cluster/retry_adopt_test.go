package cluster

import (
	"strings"
	"testing"

	"connectrpc.com/connect/v2"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/yindia/cluster-vending/pkg/database/model"
	cloudv1 "github.com/yindia/cluster-vending/pkg/gen/go/cloud/v1"
)

// RetryCluster with adopt of a component the controller keeps off records
// the adoption for its next pass; adopt of any other component is refused
// and records nothing.
func TestRetryClusterAdopt(t *testing.T) {
	w := newWorld(t, interceptor.Funcs{}, nil)
	ctx := t.Context()
	row := w.cluster(t)
	row.Adoption = model.JSON(`{"existingInstalls":{"checked":true,"keptOff":[{"name":"karpenter","release":"karpenter","namespace":"kube-system"}]}}`)
	if err := w.store.Clusters().Record(ctx, row); err != nil {
		t.Fatal(err)
	}

	_, err := w.svc.RetryCluster(ctx, &cloudv1.RetryClusterRequest{TenantId: worldTenant, ClusterId: row.ID, Adopt: []string{"istiod"}})
	if connect.CodeOf(err) != connect.CodeInvalidArgument || !strings.Contains(err.Error(), "kept off on this cluster: karpenter") {
		t.Fatalf("adopt istiod = %v, want INVALID_ARGUMENT", err)
	}
	if w.cluster(t).Retry != nil {
		t.Fatal("a refused adoption was recorded")
	}

	res, err := w.svc.RetryCluster(ctx, &cloudv1.RetryClusterRequest{TenantId: worldTenant, ClusterId: row.ID, Adopt: []string{"karpenter"}})

	if err != nil {
		t.Fatal(err)
	}
	if it := byName(res.GetItems())["karpenter"]; it.GetAction() != cloudv1.RetryAction_RETRY_ACTION_ADOPT ||
		!strings.Contains(it.GetMessage(), "karpenter in kube-system will be upgraded") {
		t.Errorf("item = %v, want ADOPT", it)
	}
	if got := w.cluster(t).Retry; !got.Adopts("karpenter") || got.Has("karpenter") {
		t.Errorf("recorded retry = %+v, want karpenter adopted", got)
	}
}
