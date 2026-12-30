package backend

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	contract "github.com/yindia/cluster-vending/pkg/component/backend"
	"github.com/yindia/cluster-vending/pkg/crossplane/managed"
	"github.com/yindia/cluster-vending/pkg/crossplane/sequence"
)

// snapshot is a component's objects as the management cluster has them
// at one moment.
type snapshot struct {
	// live are the desired objects' live states, in their order; nil for
	// one that does not exist.
	live []*unstructured.Unstructured
	// leftovers are the live objects of the kinds the component owns, with
	// its labels, that it no longer has: by kind, then name.
	leftovers []*unstructured.Unstructured
}

// read is the snapshot of d (c's objects on t). A read that fails is an
// error; an object, or a kind, the cluster does not have is not.
func (m *Managed) read(ctx context.Context, t contract.Target, c contract.Component, d wanted) (snapshot, error) {
	objects := managed.Client{Kube: m.kube}
	s := snapshot{live: make([]*unstructured.Unstructured, len(d.refs))}
	for i, ref := range d.refs {
		u, err := objects.Read(ctx, ref)
		if err != nil {
			return snapshot{}, fmt.Errorf("read %s %s: %w", ref.Kind, ref.Name, err)
		}
		s.live[i] = u
	}
	for _, gvk := range c.Owns {
		l := &unstructured.UnstructuredList{}
		l.SetGroupVersionKind(gvk.GroupVersion().WithKind(gvk.Kind + "List"))
		err := m.kube.List(ctx, l, client.InNamespace(t.Namespace), client.MatchingLabels(c.Selector))
		if meta.IsNoMatchError(err) {
			continue // the kind is not installed: none of it is left
		}
		if err != nil {
			return snapshot{}, fmt.Errorf("list the %s objects of component %s: %w", gvk.Kind, c.Name, err)
		}
		for i := range l.Items {
			u := &l.Items[i]
			if _, own := d.index[refKey(refOf(u))]; !own {
				s.leftovers = append(s.leftovers, u)
			}
		}
	}
	slices.SortFunc(s.leftovers, func(a, b *unstructured.Unstructured) int {
		return strings.Compare(a.GetKind()+"/"+a.GetName(), b.GetKind()+"/"+b.GetName())
	})
	return s, nil
}

// exists reports whether any of the component's objects, or leftovers, is
// in the cluster.
func (s snapshot) exists() bool {
	return len(s.leftovers) > 0 || slices.ContainsFunc(s.live, func(u *unstructured.Unstructured) bool { return u != nil })
}

// inventory is the snapshot as sequence's Inventory: the desired objects
// that exist and the leftovers. The objects remember themselves (each
// carries the component's labels), so Add and Remove have nothing to keep.
func (s snapshot) inventory() sequence.Inventory {
	entries := make([]sequence.Entry, 0, len(s.live)+len(s.leftovers))
	for _, u := range s.live {
		if u != nil {
			entries = append(entries, sequence.Entry{Ref: refOf(u)})
		}
	}
	for _, u := range s.leftovers {
		entries = append(entries, sequence.Entry{Ref: refOf(u)})
	}
	return snapshotInventory(entries)
}

type snapshotInventory []sequence.Entry

// List implements sequence.Inventory.
func (i snapshotInventory) List(context.Context) ([]sequence.Entry, error) {
	return slices.Clone(i), nil
}

// Add implements sequence.Inventory: an object carries its labels.
func (snapshotInventory) Add(context.Context, []client.Object) error { return nil }

// Remove implements sequence.Inventory: a deleted object is not listed.
func (snapshotInventory) Remove(context.Context, sequence.Entry) error { return nil }
