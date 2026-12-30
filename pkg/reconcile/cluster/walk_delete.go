package cluster

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	protectionv1beta1 "github.com/crossplane/crossplane/apis/v2/protection/v1beta1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/yindia/cluster-vending/pkg/component"
	contract "github.com/yindia/cluster-vending/pkg/component/backend"
	"github.com/yindia/cluster-vending/pkg/config"
	"github.com/yindia/cluster-vending/pkg/crossplane"
	crossplaneaws "github.com/yindia/cluster-vending/pkg/crossplane/aws"
	"github.com/yindia/cluster-vending/pkg/dag"
	"github.com/yindia/cluster-vending/pkg/database/model"
	"github.com/yindia/cluster-vending/pkg/kube"
	"github.com/yindia/cluster-vending/pkg/reconcile/walk"
)

// With --component-walk=on the platform components leave a deleting
// cluster by the reverse walk (PROP-08 step 4d-2b): stages 3 and 5 of
// delete_stage.go are walkDelete, stages 1, 2, 4, 6 and 7 stay as they
// are.
//
// The Karpenter node groups (stage 4) are no component yet: the graph has
// them as the external node platform-pool, which requires the
// NodeProvisioner (component.Graph, from the definition's role). The walk
// sees the pool present until stage 4 is done, and Absent after it, so it
// runs over every platform component twice:
//
//   - stage 3: the pool is present. Everything is uninstalled that nothing
//     present requires; the NodeProvisioner and what it requires (its cloud
//     resources) wait, held by the pool. The stage is done once only what
//     the pool holds is left: everything that runs on the platform pool is
//     gone before the pools are;
//   - stage 4 removes the pools, and waits for their nodes, while Karpenter
//     still runs to terminate them;
//   - stage 5: the pool is Absent. The walk uninstalls the rest (Karpenter,
//     then its IAM), and the cloud sweep follows, as today.
//
// Which definition is the NodeProvisioner is its role in the catalog, or
// the shipped one's name when the catalog has none (an old catalog, or one
// that cannot tell): the fallback never lets Karpenter go before the pools.
//
// Each pass is worked out again from what exists: the store's records of
// the platform's objects (model.OwnerClusterComponents, which the platform
// apply keeps in on mode too) and the cluster's Releases of a platform
// definition, read back as they were installed (FromReleases,
// FromRemovedIAM), so a component whose definition is gone or cannot be
// rendered is still deleted. The walk keeps nothing between passes, and
// neither does this (a deletion retries every pass, as the stages always
// did, and never gives up): a restart continues where the objects are,
// and the stages of the walk off finish the job from the same records.
//
// The order is the definitions' requires, restricted to what is being
// removed, and the live Usages between the components' Releases (what
// Crossplane's webhook enforces: the lower sequences', and the edges of a
// definition that is gone). A chart goes before its cloud resources.
// Nothing is deleted on a read error: the catalog, the records, an object
// or the Usages that cannot be read fail the pass.

// deletionSet is what a deletion pass removes: every platform component
// the cluster still has.
type deletionSet struct {
	// comps are the walk's Removed, by node.
	comps map[string]contract.Component
	// defs are the definitions the graph is built from, by component:
	// requirements restricted to the set.
	defs map[string]component.Definition
	// usageEdges are the requirements the live Usages add, by component.
	usageEdges map[string][]string
	// provisioners are the NodeProvisioner components: their definitions
	// in defs play the role, so the platform pool requires them.
	provisioners map[string]bool
	// loose are the recorded objects of no component (no component label,
	// or a component whose Releases cannot be read back): removed as the
	// stages do, once the walk is done.
	loose *removalComponent
}

// walkDelete is stage 3 (stage == stagePlatform: the platform pool is
// present, so everything goes but what it holds) or stage 5
// (stageKarpenter: the pool is gone, so what is left goes) with the walk
// on. It reports whether the stage is done: in stage 3 once only what the
// pool holds is left, in stage 5 once everything is gone.
func (s *Reconciler) walkDelete(ctx context.Context, row *model.Cluster, p *platformRemoval, stage int) (bool, error) {
	set, err := s.deletionSet(ctx, row, p)
	if err != nil {
		return false, fmt.Errorf("deletion: %w", err)
	}
	pool := dag.Ready // stage 4 has not removed the pools yet
	if stage == stageKarpenter {
		pool = dag.Absent
	}
	in, err := set.input(pool)
	if err != nil {
		return false, fmt.Errorf("deletion: %w", err)
	}
	in.Target = contract.Target{TenantID: row.TenantID, ClusterID: row.ID,
		Prefix: crossplaneaws.ClusterPrefix(row.TenantID, row.ID, row.Name), Namespace: kube.TenantNamespace(row.TenantID)}
	in.Policy, in.Now, in.Jitter = s.walkPolicy(), now(), helmJitter
	rec := &walkRecorder{real: s.deps.Components}
	f, err := rec.factory()
	if err != nil {
		return false, fmt.Errorf("deletion: %w", err)
	}
	wctx, cancel := context.WithTimeout(ctx, walkTimeout)
	res, err := walk.Run(wctx, f, in)
	cancel()
	if err != nil {
		return false, fmt.Errorf("deletion: %w", err)
	}
	held := heldByPool(in)
	waits, err := s.deletionWaits(ctx, row, p, res, held)
	if err != nil {
		return false, err
	}
	done := res.Step.Done || (stage == stagePlatform && onlyHeld(res.Step, held))
	if done && set.loose != nil && !p.allGone(slices.Concat(set.loose.releases, set.loose.iam)) {
		why, err := s.removeGroup(ctx, row, p, []*removalComponent{set.loose})
		if err != nil {
			return false, err
		}
		waits, done = append(waits, why), false
	} else if err := s.finishRemoval(ctx, p, nil); err != nil {
		return false, err
	}
	s.logDeletionWalk(ctx, row, stage, in, res, rec.deleted())
	if done {
		return true, nil
	}
	prefix := "uninstalling through the component walk"
	if stage == stageKarpenter {
		prefix = "uninstalling its chart and removing its IAM"
	}
	setDeleteStage(ctx, stage, strings.Join(slices.Concat([]string{prefix}, waits), "; "))
	return false, nil
}

// deletionSet reads what the pass removes.
func (s *Reconciler) deletionSet(ctx context.Context, row *model.Cluster, p *platformRemoval) (deletionSet, error) {
	catalog := map[string]component.Definition{}
	var all []component.Definition
	if s.deps.Platform != nil {
		objs, err := s.deps.Platform.Definitions(ctx)
		if err != nil {
			return deletionSet{}, fmt.Errorf("read the component catalog: %w", err)
		}
		all = component.DefinitionsOf(objs)
		for _, d := range all {
			catalog[d.Name] = d
		}
	}
	live, loose, err := s.deletionObjects(ctx, row, p, catalog)
	if err != nil {
		return deletionSet{}, err
	}
	set := deletionSet{comps: map[string]contract.Component{}, defs: map[string]component.Definition{}, loose: loose,
		provisioners: provisionersOf(all)}
	prefix := crossplaneaws.ClusterPrefix(row.TenantID, row.ID, row.Name)
	kept := keptOffComponents(row)
	for _, name := range slices.Sorted(maps.Keys(live)) {
		if _, off := kept[name]; off {
			// The cluster's own install is never uninstalled: only IAM the
			// platform recorded for it goes, as the stages remove it.
			set.loose = looseIAMWith(set.loose, p, name)
			continue
		}
		d, ok := catalog[name]
		if !ok || !d.IsPlatform() || d.IsBundle() {
			// Gone from the catalog (or no platform component any more):
			// its edges are what its Usages say.
			d = component.Definition{Name: name}
		}
		got, err := s.removedComponents(row, prefix, d, live[name])
		if err != nil {
			// Its Releases cannot be read back as a component: removed
			// from its records as the stages do.
			s.logger().WarnContext(ctx, "deletion: a component is removed from its records, not walked", "cluster_id", row.ID,
				"component", name, "error", err.Error())
			set.loose = looseWith(set.loose, p, name)
			continue
		}
		if _, cloud := got[component.CloudResourcesNode(name)]; cloud && d.CloudResources.IAMRole == nil {
			d.CloudResources.IAMRole = &component.IAMRole{}
		}
		if set.provisioners[name] {
			d.Role = component.RoleNodeProvisioner // the platform pool requires it (component.Graph)
		}
		maps.Copy(set.comps, got)
		set.defs[name] = d
	}
	removed := map[string]bool{}
	for name := range set.defs {
		removed[name] = true
	}
	for name, d := range set.defs {
		d.Requires = removalRequires(d.Requires, nil, removed, catalog)
		d.RequiresInfrastructure, d.Includes = nil, nil
		set.defs[name] = d
	}
	if set.usageEdges, err = s.usageEdges(ctx, row, live); err != nil {
		return deletionSet{}, err
	}
	return set, nil
}

// provisionersOf are the NodeProvisioner definitions' names, or the
// shipped one's when the catalog has none (definitionOrder's rule).
func provisionersOf(defs []component.Definition) map[string]bool {
	out := map[string]bool{}
	for _, d := range component.WithRole(defs, component.RoleNodeProvisioner, "") {
		out[d.Name] = true
	}
	if len(out) == 0 {
		out[component.RoleName(nil, component.RoleNodeProvisioner, "")] = true
	}
	return out
}

// looseWith adds the records of component name to loose.
func looseWith(loose *removalComponent, p *platformRemoval, name string) *removalComponent {
	if loose == nil {
		loose = &removalComponent{name: ""}
	}
	for _, c := range p.components {
		if c.name == name {
			loose.releases = append(loose.releases, c.releases...)
			loose.iam = append(loose.iam, c.iam...)
		}
	}
	return loose
}

// deletionObjects are the live objects of the platform components, by
// component: what the store records (and is not gone), and the cluster's
// Releases of a platform definition or of a recorded component (one an
// engine wrote that is not recorded yet). loose are the records of objects
// with no component.
func (s *Reconciler) deletionObjects(ctx context.Context, row *model.Cluster, p *platformRemoval,
	catalog map[string]component.Definition) (map[string]*installedObjects, *removalComponent, error) {
	iam, err := iamKindNames()
	if err != nil {
		return nil, nil, err
	}
	out := map[string]*installedObjects{}
	seen := map[string]bool{}
	put := func(comp string, u *unstructured.Unstructured) {
		key := u.GetKind() + "/" + u.GetName()
		if seen[key] {
			return
		}
		seen[key] = true
		if out[comp] == nil {
			out[comp] = &installedObjects{}
		}
		switch kind := u.GetKind(); {
		case kind == crossplaneaws.HelmReleaseGVK.Kind:
			out[comp].releases = append(out[comp].releases, u)
		case iam[kind]:
			out[comp].iam = append(out[comp].iam, u)
		}
	}
	var loose *removalComponent
	for _, c := range p.components {
		for _, r := range slices.Concat(c.releases, c.iam) {
			u, err := s.deps.ReadRecorded(ctx, r)
			if err != nil {
				return nil, nil, fmt.Errorf("read %s %s: %w", r.Kind, r.Name, err)
			}
			if u == nil {
				continue
			}
			comp := u.GetLabels()[crossplane.LabelComponent]
			if comp == "" {
				if loose == nil {
					loose = &removalComponent{name: ""}
				}
				if r.Kind == crossplaneaws.HelmReleaseGVK.Kind {
					loose.releases = append(loose.releases, r)
				} else {
					loose.iam = append(loose.iam, r)
				}
				continue
			}
			put(comp, u)
		}
	}
	releases := &unstructured.UnstructuredList{}
	releases.SetGroupVersionKind(crossplaneaws.HelmReleaseGVK.GroupVersion().WithKind(crossplaneaws.HelmReleaseGVK.Kind + "List"))
	err = s.deps.Kube.List(ctx, releases, client.InNamespace(kube.TenantNamespace(row.TenantID)),
		client.MatchingLabels(crossplane.ClusterLabels(row.TenantID, row.ID)))
	if err != nil && !meta.IsNoMatchError(err) {
		return nil, nil, fmt.Errorf("list the cluster's Helm Releases: %w", err)
	}
	for i := range releases.Items {
		u := &releases.Items[i]
		comp := u.GetLabels()[crossplane.LabelComponent]
		if comp == "" || (out[comp] == nil && !catalog[comp].IsPlatform()) {
			continue // a tenant component's: stage 2 removes those
		}
		put(comp, u)
	}
	return out, loose, nil
}

// usageEdges are the requirements the cluster's live Usages between the
// components' Releases say: the component whose Release uses another
// component's Release requires it.
func (s *Reconciler) usageEdges(ctx context.Context, row *model.Cluster, live map[string]*installedObjects) (map[string][]string, error) {
	owner := map[string]string{}
	for comp, objs := range live {
		for _, u := range objs.releases {
			owner[u.GetName()] = comp
		}
	}
	usages := &protectionv1beta1.UsageList{}
	err := s.deps.Kube.List(ctx, usages, client.InNamespace(kube.TenantNamespace(row.TenantID)),
		client.MatchingLabels{crossplane.LabelCluster: row.ID})
	if meta.IsNoMatchError(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("list the cluster's Usages: %w", err)
	}
	out := map[string][]string{}
	for _, u := range usages.Items {
		if u.Spec.By == nil || u.Spec.By.ResourceRef == nil || u.Spec.Of.ResourceRef == nil ||
			u.Spec.By.Kind != crossplaneaws.HelmReleaseGVK.Kind || u.Spec.Of.Kind != crossplaneaws.HelmReleaseGVK.Kind {
			continue
		}
		by, of := owner[u.Spec.By.ResourceRef.Name], owner[u.Spec.Of.ResourceRef.Name]
		if by != "" && of != "" && by != of && !slices.Contains(out[by], of) {
			out[by] = append(out[by], of)
		}
	}
	for comp := range out {
		slices.Sort(out[comp])
	}
	return out, nil
}

// input is the walk's input for one stage: every component, with the
// platform pool in the state given (present until stage 4 is done, then
// Absent), so the graph holds the NodeProvisioner while it is present. The
// graph has the components only, each requiring what it requires among
// them, its Usages' edges included; should those make a cycle (a catalog
// that contradicts the cluster's Usages), the definitions' edges alone
// order it, and the webhook the rest.
func (set deletionSet) input(pool dag.State) (walk.Input, error) {
	in := walk.Input{Removed: maps.Clone(set.comps), External: map[string]dag.State{component.PlatformPool: pool}}
	graph, err := set.graph(true)
	if err != nil {
		graph, err = set.graph(false)
	}
	if err != nil {
		return walk.Input{}, fmt.Errorf("the graph of the components being removed: %w", err)
	}
	in.Graph = graph
	return in, nil
}

// graph is the components' graph, with or without the Usages' edges.
func (set deletionSet) graph(usages bool) (*dag.Graph, error) {
	defs := make([]component.Definition, 0, len(set.defs))
	for _, name := range slices.Sorted(maps.Keys(set.defs)) {
		d := set.defs[name]
		var requires []string
		extra := []string(nil)
		if usages {
			extra = set.usageEdges[name]
		}
		for _, r := range slices.Concat(d.Requires, extra) {
			if _, ok := set.defs[r]; ok && !slices.Contains(requires, r) {
				requires = append(requires, r)
			}
		}
		d.Requires = requires
		defs = append(defs, d)
	}
	return component.Graph(defs, component.Infrastructure()...)
}

// heldByPool are the components a present platform pool holds: those it
// requires, directly or not (the NodeProvisioner and what it requires).
// None once it is Absent.
func heldByPool(in walk.Input) map[string]bool {
	out := map[string]bool{}
	if in.External[component.PlatformPool] == dag.Absent {
		return out
	}
	stack := in.Graph.Requires(component.PlatformPool)
	for len(stack) > 0 {
		n := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if out[n] || in.Graph.External(n) {
			continue
		}
		out[n] = true
		stack = append(stack, in.Graph.Requires(n)...)
	}
	return out
}

// onlyHeld reports whether all that is left of the step is what the pool
// holds: nothing to delete, and every component waiting, failed, backing
// off or unread one the pool holds. The pool holds it whatever its state
// (a failed Karpenter Release is not deleted before the pools either), so
// its state never keeps the pools from going.
func onlyHeld(step dag.Step, held map[string]bool) bool {
	if len(step.Delete) > 0 {
		return false
	}
	for _, n := range slices.Concat(step.Waiting, step.Failed, step.BackingOff, step.Unknown) {
		if !held[n] {
			return false
		}
	}
	return true
}

// deletionWaits says what the stage waits for, by component: the
// uninstall of its Releases (with today's care: the platform's own pause
// lifted, a pause of someone else's said, a release stuck in Helm
// recovered), what requires it, its IAM after its chart, a failure or a
// state that could not be read.
func (s *Reconciler) deletionWaits(ctx context.Context, row *model.Cluster, p *platformRemoval, res walk.Result,
	held map[string]bool) ([]string, error) {
	recorded := map[string]*removalComponent{}
	for _, c := range p.components {
		recorded[c.name] = c
	}
	var out []string
	st := res.Step
	for _, node := range st.Delete {
		owner, cloud := component.CloudResourcesOwner(node)
		switch c := recorded[node]; {
		case cloud:
			out = append(out, owner+": removing its IAM")
		case c != nil && len(c.releases) > 0 && !p.allGone(c.releases):
			why, err := s.prepareReleases(ctx, row, p, c)
			if err != nil {
				return nil, err
			}
			out = append(out, why)
		default:
			out = append(out, node+": waiting for its Helm Releases to be uninstalled")
		}
	}
	for _, node := range st.Waiting {
		if owner, cloud := component.CloudResourcesOwner(node); cloud {
			out = append(out, owner+": its IAM waits for its chart")
		} else if held[node] {
			out = append(out, node+" stays until the platform pool and its nodes are gone (stage 4)")
		} else {
			out = append(out, node+" waits for the components that require it")
		}
	}
	for _, node := range slices.Concat(st.Failed, st.BackingOff) {
		out = append(out, fmt.Sprintf("%s failed: %s", node, res.Statuses[node].Reason))
	}
	for _, node := range st.Unknown {
		out = append(out, fmt.Sprintf("%s: its state could not be read: %s", node, res.Statuses[node].Reason))
	}
	return out, nil
}

// logDeletionWalk logs a deletion pass's step at Debug, as logWalk does an
// install pass's.
func (s *Reconciler) logDeletionWalk(ctx context.Context, row *model.Cluster, stage int, in walk.Input, res walk.Result, deleted []string) {
	st := res.Step
	s.logger().DebugContext(ctx, "component walk step", "cluster_id", row.ID, "mode", string(config.ComponentWalkOn),
		"deletion_stage", stage, "removed", slices.Sorted(maps.Keys(in.Removed)), "delete", st.Delete, "waiting", st.Waiting,
		"failed", st.Failed, "backing_off", st.BackingOff, "unknown", st.Unknown, "done", st.Done, "deleted", deleted)
}
