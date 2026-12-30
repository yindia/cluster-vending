package cluster

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	protectionv1beta1 "github.com/crossplane/crossplane/apis/v2/protection/v1beta1"
	"google.golang.org/protobuf/types/known/timestamppb"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/yindia/cluster-vending/pkg/component"
	contract "github.com/yindia/cluster-vending/pkg/component/backend"
	"github.com/yindia/cluster-vending/pkg/config"
	"github.com/yindia/cluster-vending/pkg/crossplane"
	crossplaneaws "github.com/yindia/cluster-vending/pkg/crossplane/aws"
	"github.com/yindia/cluster-vending/pkg/crossplane/managed"
	"github.com/yindia/cluster-vending/pkg/crossplane/sequence"
	"github.com/yindia/cluster-vending/pkg/dag"
	"github.com/yindia/cluster-vending/pkg/database/model"
	cloudv1 "github.com/yindia/cluster-vending/pkg/gen/go/cloud/v1"
	"github.com/yindia/cluster-vending/pkg/helmrel"
	"github.com/yindia/cluster-vending/pkg/reconcile"
	"github.com/yindia/cluster-vending/pkg/reconcile/walk"
)

// walkTimeout bounds one pass's walk: its status reads and the retry
// nudges it makes.
const walkTimeout = time.Minute

// walkOn reports whether the component walk installs, updates and
// removes the platform components (--component-walk=on, PROP-08 steps
// 4d-2a and 4d-2b): the walk decides and the engines write, the Usages
// between components included (each by the component whose Release uses
// the object); the platform apply (PlatformSet) records what the engines
// wrote in the store inventory and writes only what the walk does not walk
// this pass. The cluster's deletion removes them by the reverse walk
// (walk_delete.go).
func (s *Reconciler) walkOn() bool {
	return s.deps.ComponentWalk == config.ComponentWalkOn && s.deps.Components != nil
}

// walkPolicy is the walk's retry policy: the Helm settings of the
// reconciler (--helm-backoff-max, --helm-max-failures).
func (s *Reconciler) walkPolicy() contract.RetryPolicy {
	return contract.RetryPolicy{BackoffMax: s.deps.HelmBackoffMax, MaxFailures: s.deps.HelmMaxFailures}
}

// walkLimit is the policy's give-up limit, defaulted as backend.Retry
// defaults it.
func walkLimit(p contract.RetryPolicy) int32 {
	if p.MaxFailures <= 0 {
		return contract.DefaultMaxFailures
	}
	return int32(min(p.MaxFailures, 1<<30))
}

// walkCap is the policy's longest backoff, defaulted.
func walkCap(p contract.RetryPolicy) time.Duration {
	if p.BackoffMax <= 0 {
		return contract.DefaultBackoffMax
	}
	return p.BackoffMax
}

// walked is one pass's walk with --component-walk=on: what the engines
// wrote and removed, why the walk holds the rest, and the retries to
// record.
type walked struct {
	// err: the walk could not run this pass; nothing is written by the
	// engines, and the apply writes no Release.
	err error
	// planned are the components of the pass's plan: the ones the walk
	// decides about.
	planned map[string]bool
	in      walkInputs
	result  walk.Result
	// permitted are the helm components the walk created or updated
	// this pass (through their engine): the apply records their Releases.
	permitted map[string]bool
	// removal are the components the walk uninstalls; deleted the nodes
	// it deleted this pass.
	removal walkRemoval
	deleted []string
	// retries are every node's retry to record: the walk's for the nodes
	// it walked, the recorded ones for the planned nodes it did not walk
	// this pass (not comparable).
	retries map[string]contract.Retry
	// notComparable are why, by component, for the planned components not
	// walked this pass.
	notComparable map[string]string
	policy        contract.RetryPolicy
	// below caches every node a node requires, in graph order.
	below map[string][]string
}

// runWalk is the walk of this pass over plan, before the apply: it reads
// every comparable component's state and creates, updates, retries and
// deletes through the real engines (walkRecorder). Removed are the
// platform components the cluster has that the plan does not
// (walkRemovals). The apply then writes only what the engines do not:
// the Usages between components, and the objects of components the walk
// does not walk this pass.
func (s *Reconciler) runWalk(ctx context.Context, row *model.Cluster, in component.PlatformInput,
	plan crossplaneaws.PlatformPlan, gate *helmGate, guard removalGuard) *walked {
	w := &walked{planned: map[string]bool{}, permitted: map[string]bool{}, notComparable: map[string]string{},
		policy: s.walkPolicy(), below: map[string][]string{},
		removal: walkRemoval{components: map[string]bool{}, unsure: errors.New("the walk did not run")}}
	for _, c := range plan.Components {
		w.planned[c.Name] = true
	}
	prev := recordedRetries(storedStatus(row).GetPlatformComponents(), w.policy)
	for node := range prev {
		// A person's retry (cluster retry --component, or the recovery a
		// release move or catalog change asks for) starts the count again.
		if retrying(ctx, walkOwner(node)) {
			delete(prev, node)
		}
	}
	w.retries = w.ofComponents(prev)
	s.liftOwnPauses(ctx, row, gate, w.planned)

	ctx, cancel := context.WithTimeout(ctx, walkTimeout)
	defer cancel()
	inputs, err := s.walkInput(ctx, row, in, plan)
	if err != nil {
		w.fail(ctx, s, row, err)
		return w
	}
	for _, line := range inputs.set.notComparable {
		name, why, _ := strings.Cut(line, ": ")
		w.notComparable[name] = why
	}
	w.removal = s.walkRemovals(ctx, row, plan, inputs.set, guard, gate)
	applyRemoval(&inputs.input, inputs.set, &w.removal)
	w.in = inputs
	prev = w.ofComponents(prev)
	w.retries = prev
	rec := &walkRecorder{real: s.deps.Components, rollout: s.walkRollout(gate, plan), held: guard.running}
	f, err := rec.factory()
	if err != nil {
		w.fail(ctx, s, row, err)
		return w
	}
	input := inputs.input
	input.Retries, input.Policy, input.Now, input.Jitter = prev, w.policy, now(), helmJitter
	res, err := walk.Run(ctx, f, input)
	if err != nil {
		w.fail(ctx, s, row, err)
		return w
	}
	w.result, w.permitted, w.deleted = res, rec.permittedComponents(), rec.deleted()
	w.retries = make(map[string]contract.Retry, len(prev)+len(res.Retries))
	for node, r := range prev {
		_, desired := input.Desired[node]
		_, removed := input.Removed[node]
		if !desired && !removed {
			w.retries[node] = r
		}
	}
	for node, r := range res.Retries {
		w.retries[node] = r
	}
	s.walkNotes(ctx, row, prev, res.Retries, w.policy)
	s.logWalk(ctx, row, w)
	return w
}

// ofComponents are the retries of the nodes of planned and removed
// components.
func (w *walked) ofComponents(retries map[string]contract.Retry) map[string]contract.Retry {
	out := make(map[string]contract.Retry, len(retries))
	for node, r := range retries {
		if owner := walkOwner(node); w.planned[owner] || w.removal.components[owner] {
			out[node] = r
		}
	}
	return out
}

// fail records that the walk could not run: nothing is written this pass.
func (w *walked) fail(ctx context.Context, s *Reconciler, row *model.Cluster, err error) {
	w.err = err
	s.logger().WarnContext(ctx, "component walk failed", "cluster_id", row.ID, "mode", string(config.ComponentWalkOn),
		"error", err.Error())
}

// logWalk logs the pass's step at Debug, once.
func (s *Reconciler) logWalk(ctx context.Context, row *model.Cluster, w *walked) {
	st := w.result.Step
	permitted := make([]string, 0, len(w.permitted))
	for name := range w.permitted {
		permitted = append(permitted, name)
	}
	slices.Sort(permitted)
	s.logger().DebugContext(ctx, "component walk step", "cluster_id", row.ID, "mode", string(config.ComponentWalkOn),
		"create", st.Create, "update", st.Update, "in_progress", st.InProgress, "waiting", st.Waiting,
		"blocked", st.Blocked, "failed", st.Failed, "backing_off", st.BackingOff, "unknown", st.Unknown,
		"delete", st.Delete, "done", st.Done, "requeue_after", w.result.RequeueAfter.String(), "permitted", permitted,
		"removed", w.removal.removedNames(), "deleted", w.deleted, "not_comparable", w.in.set.notComparable,
		"not_removed", w.removal.kept)
}

// walkNotes are the events of the walk's retries: a node that gave up
// this pass is the HelmReleaseFailed warning the backoff gave so far.
func (s *Reconciler) walkNotes(ctx context.Context, row *model.Cluster, prev, now map[string]contract.Retry,
	policy contract.RetryPolicy) {
	for _, node := range sortedKeys(now) {
		r := now[node]
		if p, ok := prev[node]; !r.GaveUp || ok && p.GaveUp && p.Key == r.Key {
			continue
		}
		reconcile.AddNote(ctx, reconcile.Warning(reconcile.ReasonHelmReleaseFailed, fmt.Sprintf(
			"%s failed %d times in a row, giving up; it is tried again every %s until its version or values change or it is retried: %s",
			node, r.Counted, walkCap(policy), r.LastError)))
		s.logger().WarnContext(ctx, "component failed: giving up", "cluster_id", row.ID, "cluster", row.Name,
			"tenant_id", row.TenantID, "node", node, "failures", r.Counted, "error", r.LastError)
	}
}

// liftOwnPauses removes, once, the pause the reconciler's backoff put on a
// platform component's Release before the walk owned its retries: a
// Release paused by us would never act on the walk's retry nudge. A pause
// someone else set stays.
func (s *Reconciler) liftOwnPauses(ctx context.Context, row *model.Cluster, gate *helmGate, planned map[string]bool) {
	if !gate.readable(ctx) {
		return
	}
	gate.mu.Lock()
	var paused []string
	for _, name := range gate.names {
		if d := gate.live[name]; d.PausedByUs && planned[d.component] {
			paused = append(paused, name)
		}
	}
	gate.mu.Unlock()
	for _, name := range paused {
		s.setBackoff(ctx, row, gate.namespace, name, time.Time{}, false)
		s.logger().InfoContext(ctx, "lifted the platform's backoff pause: the component walk retries it",
			"cluster_id", row.ID, "release", name)
	}
}

// walkRollout is the reconciler's readiness of a helm component's Releases
// (rollout, with the pass's workload reads and rollout marks), for a
// component its engine reads Ready: a chart whose workloads are not
// available yet is Progressing, one past its install timeout Failed. ok
// is false when every Release is Ready.
func (s *Reconciler) walkRollout(gate *helmGate, plan crossplaneaws.PlatformPlan) func(context.Context, string) (contract.Status, bool) {
	objects := map[string][]string{}
	for _, c := range plan.Components {
		objects[c.Name] = plan.ReleaseObjectNames(c)
	}
	return func(ctx context.Context, name string) (contract.Status, bool) {
		for _, object := range objects[name] {
			r := gate.rollout(ctx, object, s.releaseDetail(ctx, gate.namespace, object))
			switch {
			case r.Ready:
			case r.TimedOut:
				return contract.Status{State: dag.Failed, Reason: r.Message}, true
			default:
				return contract.Status{State: dag.Progressing, Reason: r.Message}, true
			}
		}
		return contract.Status{}, false
	}
}

// walkDecide is the platform plan's ReleaseGate with the walk on: the
// apply writes no Release, the engines do. A Release whose digest is the
// live one is recorded unchanged (as the Helm gate), one of a component
// the walk created or updated this pass is recorded once its engine wrote
// it, and every other waits for what the walk says. The gate's one Helm
// operation per cluster and its sequence and role order do not apply: the
// walk's graph orders the components.
func (g *helmGate) walkDecide(w *walked) func(context.Context, *unstructured.Unstructured) sequence.Decision {
	return func(ctx context.Context, release *unstructured.Unstructured) sequence.Decision {
		g.load(ctx)
		g.mu.Lock()
		defer g.mu.Unlock()
		if g.err != nil {
			return sequence.Decision{Hold: "the cluster's Helm Releases could not be read: " + g.err.Error()}
		}
		name := release.GetName()
		want := release.GetAnnotations()[helmrel.DigestAnnotation]
		if live := g.live[name]; live != nil && live.Digest != "" && live.Digest == want {
			g.unchanged[name] = true
			return sequence.Decision{Skip: true}
		}
		if why := w.held(release.GetLabels()[crossplane.LabelComponent]); why != "" {
			return sequence.Decision{Hold: why}
		}
		// The engine wrote the component this pass: its Release is
		// recorded, not written again.
		ref := managed.Ref{APIVersion: crossplaneaws.HelmReleaseGVK.GroupVersion().String(), Kind: crossplaneaws.HelmReleaseGVK.Kind,
			Namespace: release.GetNamespace(), Name: name}
		live, err := g.s.deps.Objects().Read(ctx, ref)
		switch {
		case err != nil:
			return sequence.Decision{Hold: "the Helm Release could not be read: " + err.Error()}
		case live == nil:
			return sequence.Decision{Hold: "the component walk to write it"}
		}
		g.markWritten(name)
		return sequence.Decision{Skip: true}
	}
}

// iamDecide is the platform plan's IAMGate with the walk on: a component
// whose cloud resources node the walk walks has its IAM written by the
// engine, so the apply records an object that exists and waits for one
// that does not; any other component's IAM is applied as rendered (a
// component not comparable this pass, a walk that could not run), as
// with the walk off.
func (w *walked) iamDecide(s *Reconciler) func(context.Context, client.Object) sequence.Decision {
	return func(ctx context.Context, obj client.Object) sequence.Decision {
		node := component.CloudResourcesNode(obj.GetLabels()[crossplane.LabelComponent])
		if !w.walkedNode(node) {
			return sequence.Decision{}
		}
		if w.result.Statuses[node].State == dag.Ready {
			return sequence.Decision{Skip: true}
		}
		r, err := managed.RefOf(obj, s.deps.Kube.Scheme())
		if err != nil {
			return sequence.Decision{Hold: err.Error()}
		}
		live, err := s.deps.Objects().Read(ctx, r)
		switch {
		case err != nil:
			return sequence.Decision{Hold: fmt.Sprintf("%s %s could not be read: %v", r.Kind, r.Name, err)}
		case live == nil || live.GetDeletionTimestamp() != nil:
			return sequence.Decision{Hold: "the component walk to write it"}
		}
		return sequence.Decision{Skip: true}
	}
}

// usageDecide is the platform plan's UsageGate with the walk on: a Usage
// whose user is a Release of a helm component the walk walks is the
// component's engine's (PROP-08 step 4d-2b), so the apply records one that
// exists and waits for one that does not; any other Usage is applied as
// rendered (a component not comparable this pass, a walk that could not
// run), as with the walk off.
func (w *walked) usageDecide(s *Reconciler, plan crossplaneaws.PlatformPlan) func(context.Context, client.Object) sequence.Decision {
	owner := map[string]string{}
	for _, c := range plan.Components {
		for _, name := range plan.ReleaseObjectNames(c) {
			owner[name] = c.Name
		}
	}
	return func(ctx context.Context, obj client.Object) sequence.Decision {
		u, ok := obj.(*protectionv1beta1.Usage)
		if !ok || u.Spec.By == nil || u.Spec.By.ResourceRef == nil || !w.walkedNode(owner[u.Spec.By.ResourceRef.Name]) {
			return sequence.Decision{}
		}
		r, err := managed.RefOf(obj, s.deps.Kube.Scheme())
		if err != nil {
			return sequence.Decision{Hold: err.Error()}
		}
		live, err := s.deps.Objects().Read(ctx, r)
		switch {
		case err != nil:
			return sequence.Decision{Hold: fmt.Sprintf("Usage %s could not be read: %v", r.Name, err)}
		case live == nil || live.GetDeletionTimestamp() != nil:
			return sequence.Decision{Hold: "the component walk to write it"}
		}
		return sequence.Decision{Skip: true}
	}
}

// walkedNode reports whether the walk walked the graph node this pass
// (desired or removed): its engine writes and deletes its objects.
func (w *walked) walkedNode(node string) bool {
	if w == nil || w.err != nil {
		return false
	}
	_, desired := w.in.input.Desired[node]
	_, removed := w.in.input.Removed[node]
	return desired || removed
}

// removing reports whether an uninstall may be under way: a removed node
// was not read Absent this pass, or the removals could not be worked out.
func (w *walked) removing() bool {
	if w.err != nil || w.removal.unsure != nil {
		return true
	}
	for node := range w.in.input.Removed {
		if w.result.Statuses[node].State != dag.Absent {
			return true
		}
	}
	return false
}

// walkInventory is the store inventory (model.OwnerClusterComponents) of
// the platform apply with the walk on. The apply records what the engines
// wrote (Skip) and forgets an object once it is gone, but it deletes
// nothing the walk owns, so nothing is deleted twice: an object the set
// does not have is kept while it exists and
//
//   - its component is not planned (only the walk removes it, and while
//     it cannot tell, nothing does);
//   - it is a Release, or IAM (with the component's labels), of a node
//     the walk walks (its engine prunes or deletes it);
//   - it is a Usage whose user is a Release of a helm component the walk
//     walks (its engine prunes or releases it, PROP-08 step 4d-2b);
//   - it is a Usage between components while an uninstall is under way
//     (it orders that uninstall).
//
// Everything else is pruned as with the walk off: a planned component's
// object of a node the walk does not walk this pass, a Usage the set
// dropped whose user is gone or no walked component's. An object that
// cannot be read is kept.
func (s *Reconciler) walkInventory(inv sequence.Inventory, w *walked, plan crossplaneaws.PlatformPlan) sequence.Inventory {
	if w == nil {
		return inv
	}
	wanted := map[string]bool{}
	for _, obj := range crossplaneaws.PlatformSet(plan).Objects() {
		if r, err := managed.RefOf(obj, s.deps.Kube.Scheme()); err == nil {
			wanted[r.Kind+"/"+r.Name] = true
		}
	}
	return walkKeeping{Inventory: inv, s: s, w: w, wanted: wanted}
}

type walkKeeping struct {
	sequence.Inventory
	s      *Reconciler
	w      *walked
	wanted map[string]bool
}

// List implements sequence.Inventory.
func (k walkKeeping) List(ctx context.Context) ([]sequence.Entry, error) {
	entries, err := k.Inventory.List(ctx)
	if err != nil {
		return entries, err
	}
	for i := range entries {
		e := &entries[i]
		if !e.Kept && !k.wanted[e.Kind+"/"+e.Name] {
			e.Kept = k.keeps(ctx, e.Ref)
		}
	}
	return entries, nil
}

// keeps reports whether an object the set does not have stays.
func (k walkKeeping) keeps(ctx context.Context, r managed.Ref) bool {
	live, err := k.s.deps.Objects().Read(ctx, r)
	switch {
	case err != nil:
		return true
	case live == nil:
		return false // gone: forgotten
	case k.w.err != nil:
		return true
	}
	comp := live.GetLabels()[crossplane.LabelComponent]
	switch {
	case comp == "" && r.Kind == managed.UsageKind:
		return k.usedByWalked(ctx, live) || k.w.removing()
	case comp == "":
		return false
	case !k.w.planned[comp]:
		return true
	case r.Kind == crossplaneaws.HelmReleaseGVK.Kind:
		return k.w.walkedNode(comp)
	}
	return k.w.walkedNode(component.CloudResourcesNode(comp))
}

// usedByWalked reports whether the Usage's user is a live Release of a
// helm component the walk walks: that component's engine owns the Usage.
// An unreadable user keeps it.
func (k walkKeeping) usedByWalked(ctx context.Context, usage *unstructured.Unstructured) bool {
	kind, _, _ := unstructured.NestedString(usage.Object, "spec", "by", "kind")
	name, _, _ := unstructured.NestedString(usage.Object, "spec", "by", "resourceRef", "name")
	if kind != crossplaneaws.HelmReleaseGVK.Kind || name == "" {
		return false
	}
	user, err := k.s.deps.Objects().Read(ctx, managed.Ref{APIVersion: crossplaneaws.HelmReleaseGVK.GroupVersion().String(),
		Kind: kind, Namespace: usage.GetNamespace(), Name: name})
	switch {
	case err != nil:
		return true
	case user == nil:
		return false
	}
	return k.w.walkedNode(user.GetLabels()[crossplane.LabelComponent])
}

// held is why the walk does not let a component be written this pass; ""
// when it permitted it.
func (w *walked) held(name string) string {
	switch {
	case w == nil:
		return ""
	case w.err != nil:
		return "the component walk could not run: " + w.err.Error()
	case w.permitted[name]:
		return ""
	case w.notComparable[name] != "":
		return "not walked this pass: " + w.notComparable[name]
	}
	if why := w.reason(name); why != "" {
		return why
	}
	return "the component walk did not act on it this pass"
}

// reason is what the walk's step says of a component it did not act on:
// what it waits for, what blocks it, or when it is retried.
func (w *walked) reason(name string) string {
	st := w.result.Step
	switch {
	case slices.Contains(st.BackingOff, name) || slices.Contains(st.Failed, name):
		return w.retryWhy(name)
	case slices.Contains(st.Blocked, name):
		if b := w.firstBelow(name, dag.Failed); b != "" {
			return fmt.Sprintf("blocked by %s failed", b)
		}
		return "blocked by a failed requirement"
	case slices.Contains(st.Waiting, name):
		switch b := w.firstNotReady(name); b {
		case "":
			return "waiting for its requirements"
		case component.PodIdentityAgentNode:
			return podIdentityAgentHold(w.state(b))
		default:
			return fmt.Sprintf("waiting for %s (%s)", b, w.state(b))
		}
	case slices.Contains(st.Unknown, name):
		return "its state could not be read: " + w.result.Statuses[name].Reason
	case slices.Contains(st.InProgress, name):
		if r := w.result.Statuses[name].Reason; r != "" {
			return "in progress: " + r
		}
		return "in progress"
	}
	return ""
}

// retryWhy says when a Failed component is tried again.
func (w *walked) retryWhy(name string) string {
	r := w.retries[name]
	switch {
	case r.Key == "":
		return "failed: " + w.result.Statuses[name].Reason
	case r.GaveUp:
		return fmt.Sprintf("gave up after %d failed attempts; tried again when its version or values change or cluster retry --component %s: %s",
			r.Counted, name, r.LastError)
	}
	return fmt.Sprintf("retrying at %s (attempt %d): %s", r.NextRetry.UTC().Format(time.RFC3339), r.Attempts, r.LastError)
}

// state is a node's state as the walk saw it.
func (w *walked) state(name string) dag.State {
	if w.in.input.Graph != nil && w.in.input.Graph.External(name) {
		return w.in.input.External[name]
	}
	return w.result.Statuses[name].State
}

// firstNotReady is the first node name requires (graph order) that is not
// Ready; bundles are judged through their members.
func (w *walked) firstNotReady(name string) string {
	for _, b := range w.requirements(name) {
		if !w.in.input.Graph.Bundle(b) && w.state(b) != dag.Ready {
			return b
		}
	}
	return ""
}

// firstBelow is the first node name requires in state.
func (w *walked) firstBelow(name string, state dag.State) string {
	for _, b := range w.requirements(name) {
		if !w.in.input.Graph.Bundle(b) && w.state(b) == state {
			return b
		}
	}
	return ""
}

// requirements are every node name requires, directly or not, in graph
// order.
func (w *walked) requirements(name string) []string {
	if out, ok := w.below[name]; ok {
		return out
	}
	g := w.in.input.Graph
	if g == nil {
		return nil
	}
	seen := map[string]bool{}
	var visit func(string)
	visit = func(n string) {
		for _, r := range g.Requires(n) {
			if !seen[r] {
				seen[r] = true
				visit(r)
			}
		}
	}
	visit(name)
	var out []string
	for _, n := range g.Order() {
		if seen[n] {
			out = append(out, n)
		}
	}
	w.below[name] = out
	return out
}

// report gives each planned component the walk held this pass the walk's
// reason instead of the gate's wait, and FAILED while it backs off or gave
// up. A component READY or being removed keeps its phase, and so does one
// the walk permitted: its phase is the apply's.
func (w *walked) report(components []*cloudv1.PlatformComponent) {
	if w == nil {
		return
	}
	for _, pc := range components {
		name := pc.GetName()
		if !w.planned[name] {
			continue
		}
		if phase := pc.GetPhase(); phase == cloudv1.ComponentPhase_COMPONENT_PHASE_READY ||
			phase == cloudv1.ComponentPhase_COMPONENT_PHASE_DELETING {
			continue
		}
		why := w.held(name)
		if why == "" {
			continue
		}
		pc.Message = why
		if w.err == nil && w.state(name) == dag.Failed {
			pc.Phase = cloudv1.ComponentPhase_COMPONENT_PHASE_FAILED
		}
	}
}

// recordRetries writes every planned component's walk retries on it (the
// component's and its cloud resources node's), and repeats the one its
// phase is about (its own, else its cloud node's) in the fields the
// console and the requeue read: attempts, counted failures, the next
// retry and, when the Release says none, the last error.
func (w *walked) recordRetries(components []*cloudv1.PlatformComponent) {
	if w == nil {
		return
	}
	for _, pc := range components {
		name := pc.GetName()
		if !w.planned[name] && !w.removal.components[name] {
			continue
		}
		pc.WalkRetries = nil
		var main *contract.Retry
		for _, node := range []string{name, component.CloudResourcesNode(name)} {
			r, ok := w.retries[node]
			if !ok || r.Key == "" {
				continue
			}
			pc.WalkRetries = append(pc.WalkRetries, retryRecord(node, r))
			if main == nil {
				main = &r
			}
		}
		if main == nil {
			continue
		}
		pc.Attempts, pc.CountedFailures, pc.NextRetryAt = main.Attempts, main.Counted, timestamppb.New(main.NextRetry)
		if pc.GetLastError() == "" {
			pc.LastError = main.LastError
		}
	}
}

// carryRetries keeps the recorded walk retries of components a pass that
// could not plan reports again.
func carryRetries(row *model.Cluster, components []*cloudv1.PlatformComponent) {
	before := map[string]*cloudv1.PlatformComponent{}
	for _, c := range storedStatus(row).GetPlatformComponents() {
		before[c.GetName()] = c
	}
	for _, c := range components {
		if prev := before[c.GetName()]; prev != nil {
			c.WalkRetries = prev.GetWalkRetries()
		}
	}
}

func retryRecord(node string, r contract.Retry) *cloudv1.ComponentWalkRetry {
	out := &cloudv1.ComponentWalkRetry{Node: node, Key: r.Key, Attempts: r.Attempts, CountedFailures: r.Counted,
		LastError: r.LastError}
	if !r.NextRetry.IsZero() {
		out.NextRetryAt = timestamppb.New(r.NextRetry)
	}
	return out
}

// recordedRetries are the walk's retries as the components' recorded
// status has them, by node. A node gave up once its counted failures
// reach the policy's limit.
func recordedRetries(components []*cloudv1.PlatformComponent, policy contract.RetryPolicy) map[string]contract.Retry {
	out := map[string]contract.Retry{}
	limit := walkLimit(policy)
	for _, c := range components {
		for _, r := range c.GetWalkRetries() {
			if r.GetNode() == "" || r.GetKey() == "" {
				continue
			}
			retry := contract.Retry{Key: r.GetKey(), Attempts: r.GetAttempts(), Counted: r.GetCountedFailures(),
				LastError: r.GetLastError(), GaveUp: r.GetCountedFailures() >= limit}
			if t := r.GetNextRetryAt(); t != nil {
				retry.NextRetry = t.AsTime()
			}
			out[r.GetNode()] = retry
		}
	}
	return out
}

// walkOwner is the component a graph node is of: itself, or the owner of
// a cloud resources node.
func walkOwner(node string) string {
	if owner, ok := component.CloudResourcesOwner(node); ok {
		return owner
	}
	return node
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}
