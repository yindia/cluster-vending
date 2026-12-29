package backend

import (
	"context"
	"maps"
	"slices"

	"sigs.k8s.io/controller-runtime/pkg/client"

	contract "github.com/yindia/cluster-vending/pkg/component/backend"
	crossplaneaws "github.com/yindia/cluster-vending/pkg/crossplane/aws"
	"github.com/yindia/cluster-vending/pkg/crossplane/managed"
	"github.com/yindia/cluster-vending/pkg/crossplane/sequence"
)

// labelInventory is a component's objects as the management cluster has
// them: its Release objects, found by the component's labels. The objects
// remember themselves (each is written with the labels), so Add and Remove
// have nothing to keep.
type labelInventory struct {
	h         *Helm
	target    contract.Target
	component string
}

func (h *Helm) inventory(t contract.Target, component string) sequence.Inventory {
	return labelInventory{h: h, target: t, component: component}
}

// List implements sequence.Inventory, by object name.
func (l labelInventory) List(ctx context.Context) ([]sequence.Entry, error) {
	live, err := l.h.list(ctx, l.target, l.component)
	if err != nil {
		return nil, err
	}
	out := make([]sequence.Entry, 0, len(live))
	for _, name := range slices.Sorted(maps.Keys(live)) {
		out = append(out, sequence.Entry{Ref: managed.Ref{APIVersion: crossplaneaws.HelmReleaseGVK.GroupVersion().String(),
			Kind: crossplaneaws.HelmReleaseGVK.Kind, Namespace: l.target.Namespace, Name: name}})
	}
	return out, nil
}

// Add implements sequence.Inventory: a Release carries its labels.
func (labelInventory) Add(context.Context, []client.Object) error { return nil }

// Remove implements sequence.Inventory: a deleted Release is not listed.
func (labelInventory) Remove(context.Context, sequence.Entry) error { return nil }
