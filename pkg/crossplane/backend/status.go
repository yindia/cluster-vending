package backend

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	contract "github.com/yindia/cluster-vending/pkg/component/backend"
	crossplaneaws "github.com/yindia/cluster-vending/pkg/crossplane/aws"
	"github.com/yindia/cluster-vending/pkg/crossplane/managed"
	"github.com/yindia/cluster-vending/pkg/dag"
	"github.com/yindia/cluster-vending/pkg/helmrel"
)

// Status implements contract.Backend. The component is read Release by
// Release, in install order, and is the first that is not Ready:
//
//   - Unknown: the management cluster could not be read.
//   - Absent: it has no Release object at all.
//   - OutOfDate: a Release is missing after Ready ones (the next is
//     written by Update), a settled one has another digest, or one the
//     component no longer has is still there.
//   - Progressing: a Release is being deleted, provider-helm or Helm has
//     not deployed its current spec yet (errors Helm still retries
//     included), or its workloads are not available yet.
//   - Failed: Helm gave up its own retries on a counted release error
//     (helmrel.Classify), or the workloads did not roll out within the
//     install timeout.
//   - OutOfDate also: a Usage of the component (helm_usages.go) can be
//     written and is not, differs, or is no longer the component's.
//   - Ready: every Release is deployed with the desired digest and, when
//     the target has a workload client, its workloads are available; its
//     Usages are written (one of an object that does not exist yet waits
//     for it without holding the component).
//
// Without a workload client a deployed Release is Ready, as the
// reconciler judges it without workload clients today; a rollout the
// platform recorded as done (helmrel.RolloutAnnotation) is Ready either
// way.
func (h *Helm) Status(ctx context.Context, t contract.Target, c contract.Component) (contract.Status, error) {
	r, err := render(t, c)
	if err != nil {
		return unknown(err), err
	}
	live, err := h.list(ctx, t, c.Name)
	if err != nil {
		err = classify(fmt.Errorf("crossplane-helm: status of component %s: %w", c.Name, err))
		return unknown(err), err
	}
	if len(live) == 0 {
		return contract.Status{State: dag.Absent}, nil
	}
	reader := &workloadReader{c: t.Workload, byNamespace: map[string]namespaceWorkloads{}}
	for i, name := range r.names {
		u, ok := live[name]
		if !ok {
			return contract.Status{State: dag.OutOfDate, Reason: fmt.Sprintf("the Helm Release %s to be written", name)}, nil
		}
		if s := h.releaseStatus(ctx, viewOf(u), r.digests[i], reader); s.State != dag.Ready {
			return s, nil
		}
	}
	for _, name := range slices.Sorted(maps.Keys(live)) {
		if slices.Contains(r.names, name) {
			continue
		}
		if live[name].GetDeletionTimestamp() != nil {
			return contract.Status{State: dag.Progressing, Reason: fmt.Sprintf("the Helm Release %s to be deleted", name)}, nil
		}
		return contract.Status{State: dag.OutOfDate, Reason: fmt.Sprintf("the Helm Release %s is no longer the component's", name)}, nil
	}
	owned, err := h.ownedUsages(ctx, t, users(r, live))
	if err == nil {
		var s contract.Status
		var done bool
		if s, done, err = h.usagesStatus(ctx, r, owned); err == nil && done {
			return s, nil
		}
	}
	if err != nil {
		err = classify(fmt.Errorf("crossplane-helm: status of component %s: %w", c.Name, err))
		return unknown(err), err
	}
	return contract.Status{State: dag.Ready}, nil
}

func unknown(err error) contract.Status {
	return contract.Status{State: dag.Unknown, Reason: err.Error()}
}

// releaseStatus is one Release's status against the digest it should have.
func (h *Helm) releaseStatus(ctx context.Context, v view, digest string, reader *workloadReader) contract.Status {
	if s, done := helmStatus(v, digest); done {
		return s
	}
	mark, marked := helmrel.ParseRolloutMark(v.rollout)
	marked = marked && mark.About(v.digest, v.revision)
	if marked && mark.Done || reader.c == nil {
		return contract.Status{State: dag.Ready}
	}
	problem, err := reader.unavailable(ctx, v.targetNamespace, v.chart)
	switch {
	case err != nil:
		return contract.Status{State: dag.Progressing, Reason: fmt.Sprintf("the workloads of chart %s to be read (%v)", v.chart, err)}
	case problem == "":
		return contract.Status{State: dag.Ready}
	case marked && !mark.Since.IsZero() && h.now().Sub(mark.Since) >= v.installTimeout():
		return contract.Status{State: dag.Failed, Reason: helmrel.RolloutTimedOut(v.installTimeout(), workloadOf(problem))}
	default:
		return contract.Status{State: dag.Progressing, Reason: problem}
	}
}

// helmStatus is what the Release object alone says: done and the status,
// or not done when Helm deployed the desired spec and only the workloads
// are left to judge.
func helmStatus(v view, digest string) (contract.Status, bool) {
	failing := !v.synced && v.lastError != "" && !v.paused
	switch {
	case v.deleting:
		return progressing("the Helm Release of chart %s to be deleted", v.chart), true
	case v.digest != digest && (v.deployed() || failing || v.paused):
		return contract.Status{State: dag.OutOfDate, Reason: fmt.Sprintf("chart %s has a new spec", v.chart)}, true
	case v.digest != digest:
		return progressing("Helm to finish chart %s before its new spec is written", v.chart), true
	case v.behind:
		return progressing("provider-helm to act on the new spec of chart %s", v.chart), true
	case failing && helmrel.Classify(v.lastError).Counts() && v.failures >= crossplaneaws.HelmRollbackLimit:
		return contract.Status{State: dag.Failed, Reason: v.lastError}, true
	case failing:
		return progressing("Helm to retry chart %s: %s", v.chart, v.lastError), true
	case !v.deployed() && v.helmState != "" && v.helmState != crossplaneaws.HelmDeployed:
		return progressing("Helm to deploy chart %s (%s)", v.chart, v.helmState), true
	case !v.deployed():
		return progressing("Helm to deploy chart %s", v.chart), true
	}
	return contract.Status{}, false
}

func progressing(format string, args ...any) contract.Status {
	return contract.Status{State: dag.Progressing, Reason: fmt.Sprintf(format, args...)}
}

// view is what provider-helm reports of one Release object, read as the
// reconciler reads it (pkg/reconcile/cluster releaseDetail).
type view struct {
	// chart is the Helm release name; targetNamespace where it installs.
	chart, targetNamespace string
	// helmState is status.atProvider.state; lastError the Synced
	// condition's message while it is False.
	helmState, lastError string
	// digest is helmrel.DigestAnnotation; rollout helmrel.RolloutAnnotation.
	digest, rollout string
	// failures is status.failed; revision status.atProvider.revision.
	failures int64
	revision int32
	timeout  time.Duration
	// ready and synced are the conditions being True; paused is
	// crossplane.io/paused (anyone's); behind: the Ready condition is about
	// an older generation.
	ready, synced, paused, deleting, behind bool
}

// deployed reports whether Helm deployed the Release's current spec:
// provider-helm acted on it, it is Ready and deployed, with no error
// unless it is paused (which stops the provider, not what runs).
func (v view) deployed() bool {
	return !v.deleting && !v.behind && v.ready && v.helmState == crossplaneaws.HelmDeployed && (v.synced || v.paused)
}

func (v view) installTimeout() time.Duration {
	if v.timeout > 0 {
		return v.timeout
	}
	return crossplaneaws.DefaultHelmTimeout
}

func viewOf(u *unstructured.Unstructured) view {
	a := u.GetAnnotations()
	v := view{chart: a[crossplaneaws.ExternalNameAnnotation], digest: a[helmrel.DigestAnnotation],
		rollout: a[helmrel.RolloutAnnotation], paused: managed.IsPaused(u), deleting: u.GetDeletionTimestamp() != nil}
	v.targetNamespace, _, _ = unstructured.NestedString(u.Object, "spec", "forProvider", "namespace")
	if wait, _, _ := unstructured.NestedString(u.Object, "spec", "forProvider", "waitTimeout"); wait != "" {
		v.timeout, _ = time.ParseDuration(wait)
	}
	v.helmState, _, _ = unstructured.NestedString(u.Object, "status", "atProvider", "state")
	v.revision = int32(min(number(u.Object, "status", "atProvider", "revision"), 1<<31-1)) //nolint:gosec // bounded above
	v.failures = number(u.Object, "status", "failed")
	conditions, _, _ := unstructured.NestedSlice(u.Object, "status", "conditions")
	for _, raw := range conditions {
		c, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		kind, _ := c["type"].(string)
		status, _ := c["status"].(string)
		if observed := numberOf(c["observedGeneration"]); kind == "Ready" && observed > 0 && observed < u.GetGeneration() {
			v.behind = true
		}
		v.ready = v.ready || kind == "Ready" && status == "True"
		v.synced = v.synced || kind == "Synced" && status == "True"
		if kind == "Synced" && status == "False" {
			v.lastError, _ = c["message"].(string)
		}
	}
	return v
}

// number is the integer at path, as JSON (float64) or Go (int64) has it.
func number(obj map[string]any, path ...string) int64 {
	raw, _, _ := unstructured.NestedFieldNoCopy(obj, path...)
	return numberOf(raw)
}

func numberOf(raw any) int64 {
	switch n := raw.(type) {
	case int64:
		return n
	case float64:
		return int64(n)
	}
	return 0
}
