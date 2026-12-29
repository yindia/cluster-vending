package backend

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	contract "github.com/yindia/cluster-vending/pkg/component/backend"
	"github.com/yindia/cluster-vending/pkg/dag"
	"github.com/yindia/cluster-vending/pkg/helmrel"
)

// RetriedAtAnnotation is what a retry writes on a failed Release: a change
// of the object, which provider-helm reconciles at once. The same
// annotation the reconciler's retry writes today
// (pkg/reconcile/cluster AnnotationRetriedAt).
const RetriedAtAnnotation = "cloud.cluster-vending.io/retried-at"

// retryFailed tells provider-helm to try again each of the component's
// Releases that failed at its desired digest: the walk retries a Failed
// node by updating it with the same spec, which writes nothing else. A
// rollout that timed out also loses its rollout mark, so the install
// timeout starts again.
func (h *Helm) retryFailed(ctx context.Context, t contract.Target, r rendered, component string) error {
	live, err := h.list(ctx, t, component)
	if err != nil {
		return err
	}
	at := h.now()
	for i, name := range r.names {
		u, ok := live[name]
		if !ok {
			continue
		}
		failed, restart := h.failed(viewOf(u), r.digests[i], at)
		if !failed {
			continue
		}
		if err := h.nudge(ctx, u, at, restart); err != nil {
			return fmt.Errorf("retry the Helm Release %s: %w", name, err)
		}
	}
	return nil
}

// failed reports whether the Release failed at digest, and whether its
// failure is a rollout that timed out (restart: its mark goes).
func (h *Helm) failed(v view, digest string, at time.Time) (failed, restart bool) {
	if s, done := helmStatus(v, digest); done {
		return s.State == dag.Failed, false
	}
	mark, ok := helmrel.ParseRolloutMark(v.rollout)
	timedOut := ok && mark.About(v.digest, v.revision) && !mark.Done && !mark.Since.IsZero() &&
		at.Sub(mark.Since) >= v.installTimeout()
	return timedOut, timedOut
}

// nudge writes RetriedAtAnnotation on u (a merge patch of its metadata,
// like the reconciler's), and removes its rollout mark when restart.
func (h *Helm) nudge(ctx context.Context, u *unstructured.Unstructured, at time.Time, restart bool) error {
	annotations := map[string]any{RetriedAtAnnotation: at.UTC().Format(time.RFC3339Nano)}
	if restart {
		annotations[helmrel.RolloutAnnotation] = nil
	}
	raw, err := json.Marshal(map[string]any{"metadata": map[string]any{"annotations": annotations}})
	if err != nil {
		return err
	}
	target := emptyRelease(u.GetNamespace(), u.GetName())
	return client.IgnoreNotFound(h.kube.Patch(ctx, target, client.RawPatch(client.Merge.Type(), raw)))
}
