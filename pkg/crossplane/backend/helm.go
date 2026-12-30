// Package backend holds the component engines over the management cluster
// (PROP-08). Helm is the crossplane-helm engine of the helm kind: it
// installs a component as provider-helm Release objects in the tenant
// namespace, rendered exactly as pkg/crossplane/aws renders them, applied
// through pkg/crossplane/sequence, and read as the reconciler reads them.
package backend

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	contract "github.com/yindia/cluster-vending/pkg/component/backend"
	"github.com/yindia/cluster-vending/pkg/crossplane"
	crossplaneaws "github.com/yindia/cluster-vending/pkg/crossplane/aws"
	"github.com/yindia/cluster-vending/pkg/crossplane/managed"
	"github.com/yindia/cluster-vending/pkg/crossplane/sequence"
	"github.com/yindia/cluster-vending/pkg/helmrel"
)

// Helm is the crossplane-helm engine. It keeps no state of its own: every
// call reads the Release objects, so calls for different components may
// run at the same time.
type Helm struct {
	kube client.Client
	// now is the clock the install timeout is judged by.
	now func() time.Time
}

// New is the engine over deps.Management: a contract.Constructor.
func New(deps contract.Deps) (contract.Backend, error) {
	if deps.Management == nil {
		return nil, errors.New("crossplane-helm: no management cluster client")
	}
	return &Helm{kube: deps.Management, now: time.Now}, nil
}

// Register adds the engine to r as the helm kind's crossplane-helm engine.
func Register(r *contract.Registry) error {
	return r.Register(contract.KindHelm, contract.EngineCrossplaneHelm, New)
}

// rendered is a component's Release objects on one cluster.
type rendered struct {
	plan      crossplaneaws.PlatformPlan
	component crossplaneaws.PlatformComponentPlan
	// objects are the Release objects in install order; names their
	// object names and digests their spec digests, in the same order.
	objects []*unstructured.Unstructured
	names   []string
	digests []string
	// usages are the component's Usages (helm_usages.go) in the target's
	// namespace.
	usages []*unstructured.Unstructured
}

// render is c's Release objects on t, as pkg/component.planComponent and
// crossplaneaws.PlatformSet make them today: the CRD chart (Helm release
// "<name>-crds") at the component's version, the main chart (Helm release
// <name>), then the companions.
func render(t contract.Target, c contract.Component) (rendered, error) {
	if c.Kind != contract.KindHelm || c.Helm == nil {
		return rendered{}, fmt.Errorf("crossplane-helm: component %s is of kind %q with no Helm charts", c.Name, c.Kind)
	}
	if t.Prefix == "" || t.Namespace == "" {
		return rendered{}, fmt.Errorf("crossplane-helm: component %s: the target has no prefix or namespace", c.Name)
	}
	h := c.Helm
	chart := func(ch contract.HelmChart, version string) crossplaneaws.HelmChart {
		return crossplaneaws.HelmChart{Repository: ch.Repository, Name: ch.Name, Version: version,
			InsecureSkipTLSVerify: ch.InsecureSkipTLSVerify, PlainHTTP: ch.PlainHTTP}
	}
	comp := crossplaneaws.PlatformComponentPlan{Name: c.Name, Namespace: c.Namespace,
		Main: crossplaneaws.HelmReleasePlan{Name: c.Name, Chart: chart(h.Chart, c.Version), Values: c.Values,
			SkipCRDs: h.CRDs != nil, Timeout: h.Timeout}}
	if h.CRDs != nil {
		comp.CRDs = &crossplaneaws.HelmReleasePlan{Name: crossplaneaws.CRDsReleaseName(c.Name), Chart: chart(*h.CRDs, c.Version), Timeout: h.Timeout}
	}
	for _, co := range h.Companions {
		comp.Companions = append(comp.Companions, crossplaneaws.HelmReleasePlan{Name: co.Name,
			Chart: chart(co.Chart, co.Version), Values: co.Values, Timeout: h.Timeout})
	}
	plan := crossplaneaws.PlatformPlan{Namespace: t.Namespace, TenantID: t.TenantID, ClusterID: t.ClusterID, ClusterPrefix: t.Prefix}
	out := rendered{plan: plan, component: comp, objects: plan.ComponentReleases(comp), names: plan.ReleaseObjectNames(comp)}
	digests := plan.ReleaseDigests(comp)
	for _, name := range out.names {
		out.digests = append(out.digests, digests[name])
	}
	usages, err := renderUsages(t, c, out.names)
	if err != nil {
		return rendered{}, err
	}
	out.usages = usages
	return out, nil
}

// set is the component's Releases as a sequence.Set: each after the one
// before is Ready and deployed (crossplaneaws.PlatformSet's order inside a
// component), and none written again when its live digest is the same;
// then its Usages, each once what it names exists. What orders components
// against each other is the DAG's, not the set's.
func (h *Helm) set(r rendered, owned map[string]*unstructured.Unstructured) sequence.Set {
	set := make(sequence.Set, 0, len(r.objects))
	for i, obj := range r.objects {
		item := sequence.Item{Object: obj, Gate: h.unchanged(r.digests[i])}
		if i > 0 {
			before := emptyRelease(r.plan.Namespace, r.names[i-1])
			item.After = []sequence.Condition{sequence.Ready(before),
				sequence.Field(before, crossplaneaws.HelmDeployed, "status", "atProvider", "state")}
		}
		set = append(set, item)
	}
	return append(set, usageItems(r, owned)...)
}

// unchanged is a Gate that skips the write of a Release whose live digest
// is already digest. A read error writes it: the apply is idempotent.
func (h *Helm) unchanged(digest string) func(context.Context, client.Object) sequence.Decision {
	return func(ctx context.Context, obj client.Object) sequence.Decision {
		live := emptyRelease(obj.GetNamespace(), obj.GetName())
		if err := h.kube.Get(ctx, client.ObjectKeyFromObject(obj), live); err != nil {
			return sequence.Decision{}
		}
		return sequence.Decision{Skip: live.GetDeletionTimestamp() == nil && live.GetAnnotations()[helmrel.DigestAnnotation] == digest}
	}
}

// Create implements contract.Backend: it writes what can be written now,
// as Update does.
func (h *Helm) Create(ctx context.Context, t contract.Target, c contract.Component) error {
	return h.apply(ctx, t, c)
}

// Update implements contract.Backend: the component's Releases are written
// in order, each once the one before it is deployed, and a Release the
// component no longer has is deleted once all of them are written. A
// Release that failed at its desired spec is told to try again
// (retryFailed): the walk's retry of a Failed node is an Update.
func (h *Helm) Update(ctx context.Context, t contract.Target, c contract.Component) error {
	return h.apply(ctx, t, c)
}

func (h *Helm) apply(ctx context.Context, t contract.Target, c contract.Component) error {
	r, err := render(t, c)
	if err != nil {
		return err
	}
	live, err := h.list(ctx, t, c.Name)
	if err != nil {
		return classify(fmt.Errorf("crossplane-helm: apply component %s: %w", c.Name, err))
	}
	owned, err := h.ownedUsages(ctx, t, users(r, live))
	if err != nil {
		return classify(fmt.Errorf("crossplane-helm: apply component %s: %w", c.Name, err))
	}
	engine := sequence.Engine{Objects: managed.Client{Kube: h.kube}}
	if _, err := engine.Apply(ctx, h.set(r, owned), h.inventory(t, live, owned)); err != nil {
		return classify(fmt.Errorf("crossplane-helm: apply component %s: %w", c.Name, err))
	}
	if err := h.retryFailed(ctx, t, r, c.Name); err != nil {
		return classify(fmt.Errorf("crossplane-helm: apply component %s: %w", c.Name, err))
	}
	return nil
}

// Retry implements contract.Retrier: only the nudge of Update, for each of
// the component's Releases that failed at its desired spec; nothing is
// written or deleted.
func (h *Helm) Retry(ctx context.Context, t contract.Target, c contract.Component) error {
	r, err := render(t, c)
	if err != nil {
		return err
	}
	if err := h.retryFailed(ctx, t, r, c.Name); err != nil {
		return classify(fmt.Errorf("crossplane-helm: retry component %s: %w", c.Name, err))
	}
	return nil
}

// Delete implements contract.Backend: one Release at a time, last first (a
// dropped one before them), each once the ones after it are gone, so a
// chart is uninstalled before its CRDs. A Usage of the component whose
// user is gone is released first. A Release a Usage still protects is
// asked again on every call: the Usage webhook refuses it (no error) and
// Crossplane replays the deletion once its user is gone.
func (h *Helm) Delete(ctx context.Context, t contract.Target, c contract.Component) error {
	r, err := render(t, c)
	if err != nil {
		return err
	}
	live, err := h.list(ctx, t, c.Name)
	if err != nil {
		return classify(fmt.Errorf("crossplane-helm: delete component %s: %w", c.Name, err))
	}
	owned, err := h.ownedUsages(ctx, t, users(r, live))
	if err != nil {
		return classify(fmt.Errorf("crossplane-helm: delete component %s: %w", c.Name, err))
	}
	if err := h.releaseOrphans(ctx, orphans(owned, live)); err != nil {
		return classify(fmt.Errorf("crossplane-helm: delete component %s: %w", c.Name, err))
	}
	order := deleteOrder(r.names, live)
	if len(order) == 0 {
		return nil
	}
	name := order[0] // one at a time: the next once this one is gone
	if live[name].GetDeletionTimestamp() != nil {
		return nil // wait until it is gone
	}
	ref := managed.Ref{APIVersion: crossplaneaws.HelmReleaseGVK.GroupVersion().String(),
		Kind: crossplaneaws.HelmReleaseGVK.Kind, Namespace: t.Namespace, Name: name}
	if err := (managed.Client{Kube: h.kube}).Delete(ctx, []managed.Ref{ref}); err != nil {
		return classify(fmt.Errorf("crossplane-helm: delete component %s: %w", c.Name, err))
	}
	return nil
}

// deleteOrder are the live Releases in the order they are deleted: those
// the component no longer has, then its own, last first.
func deleteOrder(names []string, live map[string]*unstructured.Unstructured) []string {
	var out []string
	own := map[string]bool{}
	for _, n := range names {
		own[n] = true
	}
	for _, name := range slices.Sorted(maps.Keys(live)) {
		if !own[name] {
			out = append(out, name)
		}
	}
	for i := len(names) - 1; i >= 0; i-- {
		if _, ok := live[names[i]]; ok {
			out = append(out, names[i])
		}
	}
	return out
}

// list are the component's live Release objects on t by object name: those
// carrying its labels (crossplane.ComponentLabels).
func (h *Helm) list(ctx context.Context, t contract.Target, component string) (map[string]*unstructured.Unstructured, error) {
	l := &unstructured.UnstructuredList{}
	l.SetGroupVersionKind(crossplaneaws.HelmReleaseGVK.GroupVersion().WithKind(crossplaneaws.HelmReleaseGVK.Kind + "List"))
	if err := h.kube.List(ctx, l, client.InNamespace(t.Namespace),
		client.MatchingLabels(crossplane.ComponentLabels(t.TenantID, t.ClusterID, component))); err != nil {
		return nil, fmt.Errorf("list the Helm Releases of %s: %w", component, err)
	}
	out := make(map[string]*unstructured.Unstructured, len(l.Items))
	for i := range l.Items {
		out[l.Items[i].GetName()] = &l.Items[i]
	}
	return out, nil
}

// emptyRelease is a Release object with only its name.
func emptyRelease(namespace, name string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(crossplaneaws.HelmReleaseGVK)
	u.SetNamespace(namespace)
	u.SetName(name)
	return u
}

var _ contract.Backend = (*Helm)(nil)

var _ contract.Retrier = (*Helm)(nil)
