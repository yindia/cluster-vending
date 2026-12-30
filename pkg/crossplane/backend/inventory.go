package backend

import (
	"context"
	"maps"
	"slices"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"sigs.k8s.io/controller-runtime/pkg/client"

	contract "github.com/yindia/cluster-vending/pkg/component/backend"
	crossplaneaws "github.com/yindia/cluster-vending/pkg/crossplane/aws"
	"github.com/yindia/cluster-vending/pkg/crossplane/managed"
	"github.com/yindia/cluster-vending/pkg/crossplane/sequence"
)

// labelInventory is a component's objects as the management cluster has
// them: its Release objects, found by the component's labels, and its
// Usages, found by their user (helm_usages.go). The objects remember
// themselves, so Add and Remove have nothing to keep.
type labelInventory struct {
	target   contract.Target
	releases map[string]*unstructured.Unstructured
	usages   map[string]*unstructured.Unstructured
}

func (h *Helm) inventory(t contract.Target, releases, usages map[string]*unstructured.Unstructured) sequence.Inventory {
	return labelInventory{target: t, releases: releases, usages: usages}
}

// List implements sequence.Inventory: the Releases, then the Usages, by
// object name.
func (l labelInventory) List(context.Context) ([]sequence.Entry, error) {
	out := make([]sequence.Entry, 0, len(l.releases)+len(l.usages))
	for _, name := range slices.Sorted(maps.Keys(l.releases)) {
		out = append(out, sequence.Entry{Ref: managed.Ref{APIVersion: crossplaneaws.HelmReleaseGVK.GroupVersion().String(),
			Kind: crossplaneaws.HelmReleaseGVK.Kind, Namespace: l.target.Namespace, Name: name}})
	}
	for _, name := range slices.Sorted(maps.Keys(l.usages)) {
		out = append(out, sequence.Entry{Ref: refOf(l.usages[name])})
	}
	return out, nil
}

// Add implements sequence.Inventory: a Release carries its labels, a
// Usage names its user.
func (labelInventory) Add(context.Context, []client.Object) error { return nil }

// Remove implements sequence.Inventory: a deleted object is not listed.
func (labelInventory) Remove(context.Context, sequence.Entry) error { return nil }
