package cluster

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	awscwl "github.com/upbound/provider-aws/v2/apis/namespaced/cloudwatchlogs/v1beta1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	corecluster "github.com/yindia/cluster-vending/pkg/cluster"
	"github.com/yindia/cluster-vending/pkg/crossplane"
	crossplaneaws "github.com/yindia/cluster-vending/pkg/crossplane/aws"
	"github.com/yindia/cluster-vending/pkg/database/model"
	"github.com/yindia/cluster-vending/pkg/kube"
)

// Deleting a taken-over imported cluster keeps the control plane's log
// group it was imported with: its audit logs outlive the cluster. Both a
// group stored retained and one an older import stored without the mark
// are deleted as objects still managed without Delete.
func TestDeletingATakenOverClusterKeepsItsLogGroup(t *testing.T) {
	deleted := map[string]string{} // object name -> its managementPolicies when deleted
	w := newWorld(t, interceptor.Funcs{
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			gvk, err := apiutil.GVKForObject(obj, c.Scheme())
			require.NoError(t, err)
			u := &unstructured.Unstructured{}
			u.SetGroupVersionKind(gvk)
			if c.Get(ctx, client.ObjectKeyFromObject(obj), u) == nil {
				pol, _, _ := unstructured.NestedStringSlice(u.Object, "spec", "managementPolicies")
				deleted[obj.GetName()] = strings.Join(pol, ",")
			}
			return c.Delete(ctx, obj, opts...)
		},
	}, nil)
	ctx := t.Context()
	prefix := w.prefix()
	scheme, err := kube.Scheme()
	require.NoError(t, err)

	group := func(name string, retained bool) *awscwl.Group {
		g := &awscwl.Group{ObjectMeta: metav1.ObjectMeta{Namespace: worldNS, Name: name,
			Labels: crossplane.ClusterLabels(worldTenant, w.row.ID),
			Annotations: map[string]string{crossplane.CarriedOverAnnotation: "true",
				crossplaneaws.ExternalNameAnnotation: "/aws/eks/" + name + "/cluster"}}}
		if retained {
			g.Annotations[crossplaneaws.RetainAnnotation] = "true"
		}
		g.Spec.ManagementPolicies = crossplaneaws.PolicyObserveLateInit
		g.Spec.ForProvider.Region = ptr.To("us-east-1")
		return g
	}
	logs := group(prefix+"-logs", true)
	older := group(prefix+"-logs-0ld", false)
	plan := corecluster.ImportPlan{Objects: []client.Object{logs, older}}
	adoption, err := WithImportObjects(model.JSON(`{"clusterRoleName":"tf-cluster","nodeRoleName":"tf-node"}`), plan, scheme)
	require.NoError(t, err)
	row := w.cluster(t)
	row.Imported, row.Adoption = true, adoption // taken over
	require.NoError(t, w.store.Clusters().Update(ctx, row))

	require.NoError(t, w.svc.Reconcile(ctx, worldTenant, w.row.ID)) // the takeover's apply
	for _, g := range []*awscwl.Group{logs, older} {
		live := &awscwl.Group{}
		require.NoError(t, w.kube.Get(ctx, client.ObjectKeyFromObject(g), live), "carried-over %s applied", g.Name)
		require.Equal(t, crossplaneaws.PolicyNoDelete, live.Spec.ManagementPolicies, "%s owned without Delete", g.Name)
	}

	row = w.cluster(t)
	row.State = StateDeleting
	require.NoError(t, w.store.Clusters().Update(ctx, row))
	for i := 0; i < 40; i++ {
		if _, err := w.store.Clusters().Get(ctx, worldTenant, w.row.ID); err != nil {
			break
		}
		require.NoError(t, w.svc.Reconcile(ctx, worldTenant, w.row.ID))
	}
	_, err = w.store.Clusters().Get(ctx, worldTenant, w.row.ID)
	require.Error(t, err, "the cluster is deleted; deleted objects %v", deleted)
	for _, g := range []*awscwl.Group{logs, older} {
		pol, ok := deleted[g.Name]
		require.True(t, ok, "%s was never deleted as an object; deleted %v", g.Name, deleted)
		require.NotContains(t, pol, "*", "%s went with full management: the audit logs are deleted", g.Name)
		require.NotContains(t, pol, "Delete", "%s", g.Name)
		require.NotEmpty(t, pol, "%s", g.Name)
	}
}
