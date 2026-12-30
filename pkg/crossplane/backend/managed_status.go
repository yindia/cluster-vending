package backend

import (
	"context"
	"fmt"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	contract "github.com/yindia/cluster-vending/pkg/component/backend"
	"github.com/yindia/cluster-vending/pkg/crossplane/managed"
	"github.com/yindia/cluster-vending/pkg/dag"
	cloudv1 "github.com/yindia/cluster-vending/pkg/gen/go/cloud/v1"
)

// Status implements contract.Backend. The component is read object by
// object, in order, and is the first that is not Ready:
//
//   - Unknown: the management cluster could not be read.
//   - Absent: none of its objects, nor any leftover, exists.
//   - OutOfDate: an object is missing that Update writes now (the ones
//     before it are Ready; a Usage: the objects it names exist), a live
//     object lacks what the desired one sets (difference), or a leftover
//     (an owned object the component no longer has) is still there.
//   - Progressing: an object is being deleted, its provider has not acted
//     on its spec yet, it is being created, waits for a reference or is
//     paused, or it is Ready while its provider retries an error (Synced
//     False). A missing Usage whose objects are not there yet waits.
//   - Failed: as the reconciler judges a managed resource FAILED
//     (managed.View): Synced False, not waiting for a reference, for
//     longer than managed's failure grace from its creation.
//   - Ready: every object exists with the desired spec and is Ready and
//     Synced. A Usage is Ready once it exists: nothing waits for its own
//     Ready condition.
func (m *Managed) Status(ctx context.Context, t contract.Target, c contract.Component) (contract.Status, error) {
	d, err := prepare(t, c)
	if err != nil {
		return unknown(err), err
	}
	s, err := m.read(ctx, t, c, d)
	if err != nil {
		err = classifyManaged(fmt.Errorf("crossplane: status of component %s: %w", c.Name, err))
		return unknown(err), err
	}
	if !s.exists() {
		return contract.Status{State: dag.Absent}, nil
	}
	for i, want := range d.objects {
		st, done, err := m.objectStatus(ctx, d, s, want, s.live[i])
		if err != nil {
			err = classifyManaged(fmt.Errorf("crossplane: status of component %s: %w", c.Name, err))
			return unknown(err), err
		}
		if done {
			return st, nil
		}
	}
	if len(s.leftovers) > 0 {
		u := s.leftovers[0] // the first one is enough to say the component is not Ready
		if u.GetDeletionTimestamp() != nil {
			return progressing("%s %s to be deleted", u.GetKind(), u.GetName()), nil
		}
		return contract.Status{State: dag.OutOfDate, Reason: fmt.Sprintf("%s %s is no longer the component's", u.GetKind(), u.GetName())}, nil
	}
	return contract.Status{State: dag.Ready}, nil
}

// objectStatus is one object's status; done when it is not Ready (the
// component's status is then this one). Objects come in order, so the
// ones before a missing one are Ready.
func (m *Managed) objectStatus(ctx context.Context, d wanted, s snapshot, want, live *unstructured.Unstructured) (contract.Status, bool, error) {
	u, isUsage := usageOf(want)
	switch {
	case live == nil && isUsage:
		return m.missingUsage(ctx, d, s, u)
	case live == nil:
		return contract.Status{State: dag.OutOfDate, Reason: fmt.Sprintf("%s %s to be written", want.GetKind(), want.GetName())}, true, nil
	case live.GetDeletionTimestamp() != nil:
		return progressing("%s %s to be deleted before it is written again", live.GetKind(), live.GetName()), true, nil
	}
	if diff := difference(want, live); diff != "" {
		return contract.Status{State: dag.OutOfDate, Reason: diff}, true, nil
	}
	if isUsage {
		return contract.Status{}, false, nil
	}
	st := judge(refOf(want), live)
	return st, st.State != dag.Ready, nil
}

// missingUsage is the status of a Usage not written yet: OutOfDate once
// every object it names exists (Update writes it); while one of the
// component's own objects it names is missing, that object's status
// decides (not done); while another object is, it waits.
func (m *Managed) missingUsage(ctx context.Context, d wanted, s snapshot, u usage) (contract.Status, bool, error) {
	for _, r := range u.named() {
		if i, own := d.index[refKey(r)]; own {
			if s.live[i] == nil {
				return contract.Status{}, false, nil
			}
			continue
		}
		live, err := (managed.Client{Kube: m.kube}).Read(ctx, r)
		if err != nil {
			return contract.Status{}, false, fmt.Errorf("read %s %s: %w", r.Kind, r.Name, err)
		}
		if live == nil {
			return progressing("%s %s to exist before Usage %s is written", r.Kind, r.Name, u.ref.Name), true, nil
		}
	}
	return contract.Status{State: dag.OutOfDate, Reason: fmt.Sprintf("Usage %s to be written", u.ref.Name)}, true, nil
}

// judge is a live object's status from its conditions, as managed.View
// reads them (the reconciler's ManagedResourceState), so the walk and the
// cluster's status agree: FAILED is Failed, READY is Ready once its
// provider acted on its spec without an error, anything else is in
// progress.
func judge(ref managed.Ref, live *unstructured.Unstructured) contract.Status {
	v := managed.View(ref, live)
	name := live.GetKind() + " " + live.GetName()
	if gen := v.GetObservedGeneration(); gen > 0 && gen < v.GetGeneration() {
		return progressing("the provider to act on the new spec of %s", name)
	}
	switch v.GetState() {
	case cloudv1.ManagedResourceState_MANAGED_RESOURCE_STATE_FAILED:
		return contract.Status{State: dag.Failed, Reason: fmt.Sprintf("%s: %s", name, v.GetMessage())}
	case cloudv1.ManagedResourceState_MANAGED_RESOURCE_STATE_READY:
		if v.GetSynced() == cloudv1.ConditionStatus_CONDITION_STATUS_FALSE && !v.GetPaused() {
			return progressing("the provider to retry %s: %s", name, syncedMessage(live))
		}
		return contract.Status{State: dag.Ready}
	case cloudv1.ManagedResourceState_MANAGED_RESOURCE_STATE_UPDATING:
		return progressing("%s to finish updating: %s", name, v.GetMessage())
	case cloudv1.ManagedResourceState_MANAGED_RESOURCE_STATE_WAITING:
		return progressing("%s waits: %s", name, v.GetMessage())
	default:
		if msg := v.GetMessage(); msg != "" {
			return progressing("%s to be ready: %s", name, msg)
		}
		return progressing("%s to be ready", name)
	}
}

// syncedMessage is the message of live's Synced condition.
func syncedMessage(live *unstructured.Unstructured) string {
	conditions, _, _ := unstructured.NestedSlice(live.Object, "status", "conditions")
	for _, raw := range conditions {
		if c, ok := raw.(map[string]any); ok && c["type"] == "Synced" {
			msg, _ := c["message"].(string)
			return msg
		}
	}
	return ""
}
