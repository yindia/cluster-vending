package backend

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	contract "github.com/yindia/cluster-vending/pkg/component/backend"
	"github.com/yindia/cluster-vending/pkg/crossplane/managed"
)

// Delete implements contract.Backend: the component's objects go in
// reverse order, its leftovers first, each as soon as no Usage protects
// it, so the Usage webhook never refuses a delete:
//
//   - an object a live Usage names as "of" stays while that Usage does;
//   - a Usage goes once its "by" object is gone (Crossplane's garbage
//     collection does that too, once it owner-referenced the Usage; one
//     whose user went first, or never came, is deleted here);
//   - every other object is deleted now (a protected one switched to full
//     management first, managed.Client.Delete), the rest on later calls.
//
// It is idempotent: an object being deleted, or gone, needs nothing.
func (m *Managed) Delete(ctx context.Context, t contract.Target, c contract.Component) error {
	d, err := prepare(t, c)
	if err != nil {
		return err
	}
	wrap := func(err error) error {
		return classifyManaged(fmt.Errorf("crossplane: delete component %s: %w", c.Name, err))
	}
	s, err := m.read(ctx, t, c, d)
	if err != nil {
		return wrap(err)
	}
	order := deletionOrder(s)
	present := map[string]bool{}
	for _, u := range order {
		present[refKey(refOf(u))] = true
	}
	objects := managed.Client{Kube: m.kube}
	protected := map[string]bool{}
	var errs []error
	for _, u := range order {
		use, ok := usageOf(u)
		if !ok {
			continue
		}
		gone, err := m.userGone(ctx, use, present)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if !gone {
			if use.of != nil {
				protected[refKey(*use.of)] = true
			}
			continue
		}
		if u.GetDeletionTimestamp() == nil {
			if err := client.IgnoreNotFound(m.kube.Delete(ctx, emptyOf(use.ref))); err != nil {
				errs = append(errs, fmt.Errorf("release Usage %s: %w", use.ref.Name, err))
			}
		}
	}
	var now []managed.Ref
	for _, u := range order {
		ref := refOf(u)
		if _, isUsage := usageOf(u); isUsage || u.GetDeletionTimestamp() != nil || protected[refKey(ref)] {
			continue
		}
		now = append(now, ref)
	}
	// managed.Client.Delete deletes last first: given in reverse, they go
	// in the order above.
	slices.Reverse(now)
	if err := objects.Delete(ctx, now); err != nil {
		errs = append(errs, err)
	}
	if err := errors.Join(errs...); err != nil {
		return wrap(err)
	}
	return nil
}

// deletionOrder are the live objects in the order they are deleted: the
// leftovers, then the component's objects, last first.
func deletionOrder(s snapshot) []*unstructured.Unstructured {
	out := slices.Clone(s.leftovers)
	for i := len(s.live) - 1; i >= 0; i-- {
		if s.live[i] != nil {
			out = append(out, s.live[i])
		}
	}
	return out
}

// userGone reports whether the Usage's "by" object is gone (a Usage with
// none is never released here: it protects for a reason). present are
// the component's live objects by key; another object is read.
func (m *Managed) userGone(ctx context.Context, u usage, present map[string]bool) (bool, error) {
	if u.by == nil {
		return false, nil
	}
	if present[refKey(*u.by)] {
		return false, nil
	}
	live, err := (managed.Client{Kube: m.kube}).Read(ctx, *u.by)
	if err != nil {
		return false, fmt.Errorf("read %s %s: %w", u.by.Kind, u.by.Name, err)
	}
	return live == nil, nil
}
