package backend

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"time"

	xpmeta "github.com/crossplane/crossplane-runtime/v2/pkg/meta"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	contract "github.com/yindia/cluster-vending/pkg/component/backend"
	"github.com/yindia/cluster-vending/pkg/dag"
	"github.com/yindia/cluster-vending/pkg/helmrel"
)

// ReconcileRequestedAnnotation is what a retry writes on a failed managed
// resource: crossplane-runtime's reconcile request
// (meta.AnnotationKeyReconcileRequestedAt). Its managed reconciler handles
// a new token at once, and any annotation change passes the providers'
// event filter (resource.DesiredStateChanged), so the provider reconciles
// the object now instead of after its error backoff.
const ReconcileRequestedAnnotation = xpmeta.AnnotationKeyReconcileRequestedAt

// retryFailed asks the provider of each of the component's objects that
// failed (judge: Failed) to reconcile it again: the walk retries a Failed
// node by updating it with the same spec, which writes nothing else.
func (m *Managed) retryFailed(ctx context.Context, t contract.Target, c contract.Component, d wanted) error {
	s, err := m.read(ctx, t, c, d)
	if err != nil {
		return err
	}
	token := m.now().UTC().Format(time.RFC3339Nano)
	for i, live := range s.live {
		if live == nil || live.GetDeletionTimestamp() != nil || judge(d.refs[i], live).State != dag.Failed {
			continue
		}
		if err := m.requestReconcile(ctx, live, token); err != nil {
			return fmt.Errorf("retry %s %s: %w", live.GetKind(), live.GetName(), err)
		}
	}
	return nil
}

// requestReconcile writes the reconcile request token on u: a merge patch
// of its metadata, outside the platform's applies (they never set it).
func (m *Managed) requestReconcile(ctx context.Context, u *unstructured.Unstructured, token string) error {
	raw, err := json.Marshal(map[string]any{"metadata": map[string]any{"annotations": map[string]any{
		ReconcileRequestedAnnotation: token,
	}}})
	if err != nil {
		return err
	}
	return client.IgnoreNotFound(m.kube.Patch(ctx, emptyOf(refOf(u)), client.RawPatch(client.Merge.Type(), raw)))
}

// classifyManaged marks err Transient when it does not count toward
// giving up: the management API was briefly in the way (unreachable,
// throttled, a write conflict, a timeout). Every other error counts (a
// webhook refusing an object, an invalid object, a kind not installed).
func classifyManaged(err error) error {
	if err == nil || contract.IsTransient(err) {
		return err
	}
	var netErr net.Error
	switch {
	case apierrors.IsServerTimeout(err), apierrors.IsTimeout(err), apierrors.IsTooManyRequests(err),
		apierrors.IsServiceUnavailable(err), apierrors.IsConflict(err), apierrors.IsInternalError(err),
		errors.Is(err, context.DeadlineExceeded), errors.As(err, &netErr),
		helmrel.Classify(err.Error()) == helmrel.ClassTransient: // the API's own phrases: connection refused, throttling
		return contract.Transient(err)
	}
	return err
}
