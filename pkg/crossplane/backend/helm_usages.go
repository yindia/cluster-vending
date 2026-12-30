package backend

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	protectionv1beta1 "github.com/crossplane/crossplane/apis/v2/protection/v1beta1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	contract "github.com/yindia/cluster-vending/pkg/component/backend"
	"github.com/yindia/cluster-vending/pkg/crossplane"
	crossplaneaws "github.com/yindia/cluster-vending/pkg/crossplane/aws"
	"github.com/yindia/cluster-vending/pkg/crossplane/managed"
	"github.com/yindia/cluster-vending/pkg/crossplane/sequence"
	"github.com/yindia/cluster-vending/pkg/dag"
)

// A helm component's Usages (PROP-08 step 4d-2b) are the Crossplane Usages
// whose user is one of its Releases: its Releases in install order, its
// first after its IAM attachments and after the last Release of each
// component it comes after (crossplaneaws.PlatformPlan.ComponentUsages).
// The crossplane-helm engine writes them with the Releases and owns them:
// Kubernetes collects a Usage with its user, so the component whose
// Release uses an object is the one that writes, prunes and releases the
// Usage. They are the component's Objects; the walk knows nothing of them.
// A Usage is found by its user, not by a label: the platform apply writes
// them with the cluster's labels only, and the engine adopts them as they
// are.

// WithUsages is c with usages as its Objects: each a Usage whose user is
// one of c's Releases on a cluster with that prefix (ClusterPlan.Prefix).
// c is not changed. Without usages it is c without Objects, unchecked.
func WithUsages(c contract.Component, prefix string, usages []*protectionv1beta1.Usage) (contract.Component, error) {
	if len(usages) == 0 {
		out := c
		out.Objects = nil
		return out, nil
	}
	bare := c
	bare.Objects = nil
	t := contract.Target{Prefix: prefix, Namespace: "-"}
	r, err := render(t, bare)
	if err != nil {
		return contract.Component{}, err
	}
	out := c
	out.Objects = nil
	for _, u := range usages {
		obj, err := toUnstructured(u)
		if err != nil {
			return contract.Component{}, fmt.Errorf("component %s: %w", c.Name, err)
		}
		obj.SetNamespace("")
		out.Objects = append(out.Objects, obj)
	}
	if _, err := renderUsages(t, out, r.names); err != nil {
		return contract.Component{}, err
	}
	return out, nil
}

// renderUsages are c's Usages on t, checked: each a Usage, in t's
// namespace, whose user is one of names (the component's Release objects).
func renderUsages(t contract.Target, c contract.Component, names []string) ([]*unstructured.Unstructured, error) {
	out := make([]*unstructured.Unstructured, 0, len(c.Objects))
	for _, obj := range c.Objects {
		u, ok := usageOf(obj)
		switch {
		case !ok:
			return nil, fmt.Errorf("crossplane-helm: component %s: %s %s is no Usage", c.Name, obj.GetKind(), obj.GetName())
		case u.by == nil || u.by.Kind != crossplaneaws.HelmReleaseGVK.Kind || !slices.Contains(names, u.by.Name):
			return nil, fmt.Errorf("crossplane-helm: component %s: Usage %s is not used by one of its Releases", c.Name, obj.GetName())
		case obj.GetNamespace() != "" && obj.GetNamespace() != t.Namespace:
			return nil, fmt.Errorf("crossplane-helm: component %s: Usage %s is in namespace %s, not the target's %s",
				c.Name, obj.GetName(), obj.GetNamespace(), t.Namespace)
		}
		copied := obj.DeepCopy()
		copied.SetNamespace(t.Namespace)
		out = append(out, copied)
	}
	return out, nil
}

// usageList is an empty list of Crossplane Usages.
func usageList() *unstructured.UnstructuredList {
	l := &unstructured.UnstructuredList{}
	l.SetGroupVersionKind(protectionv1beta1.SchemeGroupVersion.WithKind(protectionv1beta1.UsageKind + "List"))
	return l
}

// ownedUsages are the live Usages of the cluster on t whose user is a
// Release named in users, by name. A cluster without the Usage kind has
// none.
func (h *Helm) ownedUsages(ctx context.Context, t contract.Target, users map[string]bool) (map[string]*unstructured.Unstructured, error) {
	l := usageList()
	err := h.kube.List(ctx, l, client.InNamespace(t.Namespace), client.MatchingLabels(crossplane.ClusterLabels(t.TenantID, t.ClusterID)))
	if meta.IsNoMatchError(err) {
		return map[string]*unstructured.Unstructured{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("list the cluster's Usages: %w", err)
	}
	out := map[string]*unstructured.Unstructured{}
	for i := range l.Items {
		u := &l.Items[i]
		if use, ok := usageOf(u); ok && use.by != nil && use.by.Kind == crossplaneaws.HelmReleaseGVK.Kind && users[use.by.Name] {
			out[u.GetName()] = u
		}
	}
	return out, nil
}

// users are the Release object names whose Usages are the component's:
// those it renders and those it has.
func users(r rendered, live map[string]*unstructured.Unstructured) map[string]bool {
	out := map[string]bool{}
	for _, name := range r.names {
		out[name] = true
	}
	for name := range live {
		out[name] = true
	}
	return out
}

// usageItems are the component's Usages as items of its set: each once
// every object it names exists, not written again while the live one is
// the same.
func usageItems(r rendered, owned map[string]*unstructured.Unstructured) sequence.Set {
	set := make(sequence.Set, 0, len(r.usages))
	for _, obj := range r.usages {
		u, _ := usageOf(obj)
		set = append(set, sequence.Item{Object: obj, After: u.after(), Gate: gate(obj, owned[obj.GetName()])})
	}
	return set
}

// usagesStatus is what the component's Usages say of a component whose
// Releases are Ready: OutOfDate while one can be written (everything it
// names exists) and is not, differs, or is no longer the component's;
// Progressing while one is being deleted. A Usage of an object that does
// not exist yet holds nothing: it is written once it does. done is false
// when they are all as they should be.
func (h *Helm) usagesStatus(ctx context.Context, r rendered, owned map[string]*unstructured.Unstructured) (contract.Status, bool, error) {
	wanted := map[string]bool{}
	for _, want := range r.usages {
		wanted[want.GetName()] = true
		live := owned[want.GetName()]
		switch {
		case live == nil:
			u, _ := usageOf(want)
			missing, err := h.anyMissing(ctx, u.named())
			if err != nil {
				return contract.Status{}, false, err
			}
			if missing == "" {
				return contract.Status{State: dag.OutOfDate, Reason: fmt.Sprintf("Usage %s to be written", want.GetName())}, true, nil
			}
		case live.GetDeletionTimestamp() != nil:
			return progressing("Usage %s to be deleted before it is written again", want.GetName()), true, nil
		default:
			if diff := difference(want, live); diff != "" {
				return contract.Status{State: dag.OutOfDate, Reason: diff}, true, nil
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(owned)) {
		if wanted[name] {
			continue
		}
		if owned[name].GetDeletionTimestamp() != nil {
			return progressing("Usage %s to be deleted", name), true, nil
		}
		return contract.Status{State: dag.OutOfDate, Reason: fmt.Sprintf("Usage %s is no longer the component's", name)}, true, nil
	}
	return contract.Status{}, false, nil
}

// anyMissing is the first of refs the management cluster does not have,
// "" when it has them all.
func (h *Helm) anyMissing(ctx context.Context, refs []managed.Ref) (string, error) {
	for _, ref := range refs {
		live, err := (managed.Client{Kube: h.kube}).Read(ctx, ref)
		if err != nil {
			return "", fmt.Errorf("read %s %s: %w", ref.Kind, ref.Name, err)
		}
		if live == nil {
			return ref.Kind + " " + ref.Name, nil
		}
	}
	return "", nil
}

// orphans are the owned Usages whose user is gone: Kubernetes collects such a Usage with its user, and
// Delete releases one it did not collect yet (it would keep what it
// protects forever).
func orphans(owned, live map[string]*unstructured.Unstructured) []*unstructured.Unstructured {
	var out []*unstructured.Unstructured
	for _, name := range slices.Sorted(maps.Keys(owned)) {
		u, _ := usageOf(owned[name])
		if _, there := live[u.by.Name]; !there && owned[name].GetDeletionTimestamp() == nil {
			out = append(out, owned[name])
		}
	}
	return out
}

// releaseOrphans deletes the orphans.
func (h *Helm) releaseOrphans(ctx context.Context, orphans []*unstructured.Unstructured) error {
	var errs []error
	for _, u := range orphans {
		if err := client.IgnoreNotFound(h.kube.Delete(ctx, emptyOf(refOf(u)))); err != nil {
			errs = append(errs, fmt.Errorf("release Usage %s: %w", u.GetName(), err))
		}
	}
	return errors.Join(errs...)
}
