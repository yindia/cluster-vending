package backend

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	contract "github.com/yindia/cluster-vending/pkg/component/backend"
	"github.com/yindia/cluster-vending/pkg/crossplane/managed"
	"github.com/yindia/cluster-vending/pkg/crossplane/sequence"
)

// Managed is the crossplane engine of the crossplane kind: a component's
// Crossplane objects (any cloud's managed resources, their Usages) in the
// tenant namespace of the management cluster, applied in order through
// pkg/crossplane/sequence and read as the reconciler reads managed
// resources (managed.View). It knows no cloud: what the objects are is
// the component's. Like Helm it keeps no state: every call reads the
// objects, so calls for different components may run at the same time.
type Managed struct {
	kube client.Client
	// now is the clock of the retry token.
	now func() time.Time
}

// NewManaged is the engine over deps.Management: a contract.Constructor.
func NewManaged(deps contract.Deps) (contract.Backend, error) {
	if deps.Management == nil {
		return nil, errors.New("crossplane: no management cluster client")
	}
	return &Managed{kube: deps.Management, now: time.Now}, nil
}

// RegisterManaged adds the engine to r as the crossplane kind's crossplane
// engine.
func RegisterManaged(r *contract.Registry) error {
	return r.Register(contract.KindCrossplane, contract.EngineCrossplane, NewManaged)
}

// wanted is a component's objects on one target, in order: copies of
// c.Objects in t.Namespace with the component's Selector labels (the
// component's own objects are never changed), and their refs.
type wanted struct {
	objects []*unstructured.Unstructured
	refs    []managed.Ref
	// index is the position of each object by key.
	index map[string]int
}

// prepare is c's objects as they are applied on t. A component with no
// objects, an object without identity, one in another namespace, the same
// object twice, or Owns without Selector (or the reverse) is an error.
func prepare(t contract.Target, c contract.Component) (wanted, error) {
	fail := func(format string, args ...any) (wanted, error) {
		return wanted{}, fmt.Errorf("crossplane: component %s: %s", c.Name, fmt.Sprintf(format, args...))
	}
	switch {
	case c.Kind != contract.KindCrossplane:
		return fail("is of kind %q, not %q", c.Kind, contract.KindCrossplane)
	case t.Namespace == "":
		return fail("the target has no namespace")
	case len(c.Objects) == 0:
		return fail("has no objects")
	case (len(c.Owns) == 0) != (len(c.Selector) == 0):
		return fail("Owns and Selector are set together, or neither")
	}
	d := wanted{index: make(map[string]int, len(c.Objects))}
	for i, obj := range c.Objects {
		if obj == nil || obj.GetAPIVersion() == "" || obj.GetKind() == "" || obj.GetName() == "" {
			return fail("object %d has no apiVersion, kind or name", i)
		}
		if ns := obj.GetNamespace(); ns != "" && ns != t.Namespace {
			return fail("%s %s is in namespace %s, not the target's %s", obj.GetKind(), obj.GetName(), ns, t.Namespace)
		}
		u := obj.DeepCopy()
		u.SetNamespace(t.Namespace)
		if len(c.Selector) > 0 {
			labels := maps.Clone(u.GetLabels())
			if labels == nil {
				labels = map[string]string{}
			}
			maps.Copy(labels, c.Selector)
			u.SetLabels(labels)
		}
		ref := refOf(u)
		if _, dup := d.index[refKey(ref)]; dup {
			return fail("has %s %s twice", ref.Kind, ref.Name)
		}
		d.index[refKey(ref)] = i
		d.objects = append(d.objects, u)
		d.refs = append(d.refs, ref)
	}
	return d, nil
}

func refOf(u *unstructured.Unstructured) managed.Ref {
	return managed.Ref{APIVersion: u.GetAPIVersion(), Kind: u.GetKind(), Namespace: u.GetNamespace(), Name: u.GetName()}
}

func refKey(r managed.Ref) string {
	return r.APIVersion + "/" + r.Kind + "/" + r.Namespace + "/" + r.Name
}

// emptyOf is an object with ref's identity only: what a condition names.
func emptyOf(r managed.Ref) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetAPIVersion(r.APIVersion)
	u.SetKind(r.Kind)
	u.SetNamespace(r.Namespace)
	u.SetName(r.Name)
	return u
}

// set is the component's objects as a sequence.Set, in order: each object
// after the one before it (Usages left out) is Ready, and each Usage once
// the objects it names exist (usageAfter). An object whose live state is
// already the desired one is not written (Gate); one being deleted is held
// until it is gone.
func (m *Managed) set(d wanted, s snapshot) sequence.Set {
	set := make(sequence.Set, 0, len(d.objects))
	var before *managed.Ref
	for i, obj := range d.objects {
		item := sequence.Item{Object: obj, Gate: gate(obj, s.live[i])}
		if u, ok := usageOf(obj); ok {
			item.After = u.after()
		} else {
			if before != nil {
				item.After = []sequence.Condition{sequence.Ready(emptyOf(*before))}
			}
			before = &d.refs[i]
		}
		set = append(set, item)
	}
	return set
}

// gate skips the write of an object whose live state already is the
// desired one (live has every field it sets: Crossplane late-initializes
// the rest), and holds one being deleted: written now, it would be gone
// with the deletion anyway.
func gate(want, live *unstructured.Unstructured) func(context.Context, client.Object) sequence.Decision {
	return func(context.Context, client.Object) sequence.Decision {
		switch {
		case live == nil:
			return sequence.Decision{}
		case live.GetDeletionTimestamp() != nil:
			return sequence.Decision{Hold: fmt.Sprintf("%s %s to be deleted before it is written again", live.GetKind(), live.GetName())}
		}
		return sequence.Decision{Skip: difference(want, live) == ""}
	}
}

// Create implements contract.Backend: it writes what can be written now,
// as Update does.
func (m *Managed) Create(ctx context.Context, t contract.Target, c contract.Component) error {
	return m.apply(ctx, t, c)
}

// Update implements contract.Backend: the objects are written in order,
// each once the one before it is Ready, and objects of the kinds the
// component owns, with its labels, that it no longer has are deleted once
// all of them are written. An object Crossplane gave up on is told to try
// again (retryFailed): the walk's retry of a Failed node is an Update.
func (m *Managed) Update(ctx context.Context, t contract.Target, c contract.Component) error {
	return m.apply(ctx, t, c)
}

func (m *Managed) apply(ctx context.Context, t contract.Target, c contract.Component) error {
	d, err := prepare(t, c)
	if err != nil {
		return err
	}
	wrap := func(err error) error {
		return classifyManaged(fmt.Errorf("crossplane: apply component %s: %w", c.Name, err))
	}
	s, err := m.read(ctx, t, c, d)
	if err != nil {
		return wrap(err)
	}
	engine := sequence.Engine{Objects: managed.Client{Kube: m.kube}}
	if _, err := engine.Apply(ctx, m.set(d, s), s.inventory()); err != nil {
		return wrap(err)
	}
	if err := m.retryFailed(ctx, t, c, d); err != nil {
		return wrap(err)
	}
	return nil
}

// Retry implements contract.Retrier: only the reconcile request of Update,
// on each of the component's objects that failed; nothing is written,
// pruned or deleted.
func (m *Managed) Retry(ctx context.Context, t contract.Target, c contract.Component) error {
	d, err := prepare(t, c)
	if err != nil {
		return err
	}
	if err := m.retryFailed(ctx, t, c, d); err != nil {
		return classifyManaged(fmt.Errorf("crossplane: retry component %s: %w", c.Name, err))
	}
	return nil
}

var (
	_ contract.Backend = (*Managed)(nil)
	_ contract.Retrier = (*Managed)(nil)
)
