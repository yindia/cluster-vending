package cluster

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/yindia/cluster-vending/pkg/component"
	contract "github.com/yindia/cluster-vending/pkg/component/backend"
	"github.com/yindia/cluster-vending/pkg/crossplane"
	crossplaneaws "github.com/yindia/cluster-vending/pkg/crossplane/aws"
	crossplanebackend "github.com/yindia/cluster-vending/pkg/crossplane/backend"
	"github.com/yindia/cluster-vending/pkg/crossplane/managed"
	"github.com/yindia/cluster-vending/pkg/database/model"
	"github.com/yindia/cluster-vending/pkg/reconcile/walk"
)

// walkRemoval is what the walk uninstalls this pass with
// --component-walk=on (PROP-08 step 4d-2a): the platform components the
// cluster still has (objects the platform's apply recorded, or Releases
// of a platform definition) that its plan no longer has. The walk deletes
// them through the engines in reverse graph order: a chart before its
// cloud resources, a component before what it requires.
type walkRemoval struct {
	// removed are the walk's Removed: each component's node and, when its
	// definition asks for a role or the cluster still has IAM of it, its
	// cloud resources node, as read back from the live objects.
	removed map[string]contract.Component
	// defs are their definitions as the graph gets them: requirements
	// restricted to what the graph has (a requirement that stays installed
	// orders nothing of an uninstall).
	defs []component.Definition
	// components are the removed components' names.
	components map[string]bool
	// kept are the installed components the plan does not have that are
	// not removed this pass, "name: why".
	kept []string
	// unsure is why what is installed could not be worked out this pass:
	// nothing is removed.
	unsure error
}

// removalGuard is what makes a pass remove nothing, or keep a component.
type removalGuard struct {
	// preserve: the plan left a component out that it could not render
	// (component.NotInstalled.Preserve): it is partial and proves no
	// removal, as the apply keeps everything then.
	preserve bool
	// held are the components the catalog change holds this pass (its
	// Hold): a removal waits its turn, a held change is no removal.
	held map[string]bool
	// running are the held ones with Releases on the cluster: what runs
	// stays, so the walk does not write them (walkRecorder).
	running map[string]bool
}

// installedObjects are one component's live objects.
type installedObjects struct {
	releases, iam []*unstructured.Unstructured
}

// walkRemovals works out the pass's removals. It removes nothing when the
// plan is partial, when nothing is planned (or nothing is comparable: an
// empty desired set is never a reason to uninstall), or when the
// catalog, the store or the cluster's objects cannot be read.
func (s *Reconciler) walkRemovals(ctx context.Context, row *model.Cluster, plan crossplaneaws.PlatformPlan, set shadowSet,
	guard removalGuard, gate *helmGate) walkRemoval {
	r := walkRemoval{removed: map[string]contract.Component{}, components: map[string]bool{}}
	switch {
	case guard.preserve:
		r.unsure = errors.New("the plan left out a component it could not render")
		return r
	case len(plan.Components) == 0 || len(set.desired) == 0:
		r.unsure = errors.New("nothing is planned or walked this pass")
		return r
	case !gate.readable(ctx):
		r.unsure = errors.New("the cluster's Helm Releases could not be read")
		return r
	}
	objs, err := s.deps.Platform.Definitions(ctx)
	if err != nil {
		r.unsure = fmt.Errorf("read the component catalog: %w", err)
		return r
	}
	defs := map[string]component.Definition{}
	for _, d := range component.DefinitionsOf(objs) {
		defs[d.Name] = d
	}
	planned := map[string]bool{}
	for _, c := range plan.Components {
		planned[c.Name] = true
	}
	found, err := s.installedNotPlanned(ctx, row, plan, planned, defs, gate)
	if err != nil {
		r.unsure = err
		return r
	}
	candidates := map[string]bool{}
	staying := maps.Clone(planned)
	keep := func(name, why string) {
		staying[name] = true
		delete(candidates, name)
		r.kept = append(r.kept, name+": "+why)
	}
	kept := keptOffComponents(row)
	for _, name := range slices.Sorted(maps.Keys(found)) {
		d, ok := defs[name]
		if _, off := kept[name]; off {
			keep(name, errKeptOff.Error())
			continue
		}
		switch {
		case guard.held[name]:
			keep(name, "its change waits its turn in the catalog change")
		case !ok:
			keep(name, "its definition is not in the catalog, so its edges are unknown")
		case !d.IsPlatform() || d.IsBundle():
			keep(name, "its definition is no platform component")
		default:
			candidates[name] = true
		}
	}
	comps := map[string]contract.Component{}
	for _, name := range slices.Sorted(maps.Keys(candidates)) {
		got, err := s.removedComponents(row, plan.ClusterPrefix, defs[name], found[name])
		if err != nil {
			keep(name, err.Error())
			continue
		}
		maps.Copy(comps, got)
	}
	// What stays installed keeps what it requires.
	for changed := true; changed; {
		changed = false
		for _, name := range slices.Sorted(maps.Keys(candidates)) {
			for _, other := range slices.Sorted(maps.Keys(staying)) {
				if slices.Contains(defs[other].Requires, name) {
					keep(name, "required by "+other+", which stays")
					changed = true
					break
				}
			}
		}
	}
	inGraph := map[string]bool{}
	for _, d := range set.defs {
		inGraph[d.Name] = true
	}
	for _, name := range slices.Sorted(maps.Keys(candidates)) {
		d := defs[name]
		d.Requires = removalRequires(d.Requires, inGraph, candidates, defs)
		if _, cloud := comps[component.CloudResourcesNode(name)]; cloud && d.CloudResources.IAMRole == nil {
			// The cluster has IAM of it that its definition no longer
			// asks for: the graph gets its cloud resources node, so the
			// walk deletes that IAM after the chart.
			d.CloudResources.IAMRole = &component.IAMRole{}
		}
		r.defs = append(r.defs, d)
		r.components[name] = true
		r.removed[name] = comps[name]
		if c, ok := comps[component.CloudResourcesNode(name)]; ok {
			r.removed[c.Name] = c
		}
	}
	return r
}

// removalRequires are the requirements of a removed definition that the
// graph has: those of the pass's graph, other removed components, and the
// removed members of a bundle the graph does not have.
func removalRequires(requires []string, inGraph, removed map[string]bool, defs map[string]component.Definition) []string {
	var out []string
	for _, req := range requires {
		switch {
		case inGraph[req] || removed[req]:
			out = append(out, req)
		case defs[req].IsBundle():
			for _, m := range defs[req].Includes {
				if removed[m] && !slices.Contains(out, m) {
					out = append(out, m)
				}
			}
		}
	}
	return out
}

// removedComponents are a removed component's nodes: its helm node from
// its live Releases, and its cloud resources node when its definition asks
// for a role or the cluster has IAM of it.
func (s *Reconciler) removedComponents(row *model.Cluster, prefix string, d component.Definition,
	live *installedObjects) (map[string]contract.Component, error) {
	out := map[string]contract.Component{}
	helm, err := crossplanebackend.FromReleases(d.Name, live.releases)
	if err != nil {
		return nil, err
	}
	if helm.Namespace == "" {
		helm.Namespace = d.Namespace
	}
	out[d.Name] = helm
	if d.CloudResources.IAMRole != nil || len(live.iam) > 0 {
		cloud, err := crossplanebackend.FromRemovedIAM(row.TenantID, row.ID, prefix, d.Name, live.iam)
		if err != nil {
			return nil, err
		}
		out[cloud.Name] = cloud
	}
	return out, nil
}

// installedNotPlanned are the live objects, by component, of the platform
// components the cluster has that plan does not: what the platform's apply
// recorded (model.OwnerClusterComponents) and is still there, and the
// cluster's Releases of a platform definition (one the engines wrote that
// is not recorded yet). The plan's own objects are not read.
func (s *Reconciler) installedNotPlanned(ctx context.Context, row *model.Cluster, plan crossplaneaws.PlatformPlan,
	planned map[string]bool, defs map[string]component.Definition, gate *helmGate) (map[string]*installedObjects, error) {
	known := map[string]bool{}
	for _, obj := range crossplaneaws.PlatformSet(plan).Objects() {
		known[obj.GetName()] = true
	}
	records, err := s.deps.Store.ManagedResources().ListByOwner(ctx, model.OwnerClusterComponents, row.ID)
	if err != nil {
		return nil, fmt.Errorf("list the cluster's component objects: %w", err)
	}
	refs := map[string]managed.Ref{}
	for _, rec := range records {
		if !known[rec.Name] {
			refs[rec.Kind+"/"+rec.Name] = managed.Ref{APIVersion: rec.APIVersion, Kind: rec.Kind, Namespace: rec.Namespace, Name: rec.Name}
		}
	}
	for _, name := range gate.names {
		comp := gate.live[name].component
		if d, ok := defs[comp]; ok && d.IsPlatform() && !planned[comp] {
			refs[crossplaneaws.HelmReleaseGVK.Kind+"/"+name] = managed.Ref{APIVersion: crossplaneaws.HelmReleaseGVK.GroupVersion().String(),
				Kind: crossplaneaws.HelmReleaseGVK.Kind, Namespace: plan.Namespace, Name: name}
		}
	}
	iam, err := iamKindNames()
	if err != nil {
		return nil, err
	}
	out := map[string]*installedObjects{}
	for _, key := range slices.Sorted(maps.Keys(refs)) {
		u, err := s.deps.Objects().Read(ctx, refs[key])
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", key, err)
		}
		if u == nil {
			continue
		}
		comp := u.GetLabels()[crossplane.LabelComponent]
		if comp == "" || planned[comp] || u.GetLabels()[crossplane.LabelCluster] != row.ID {
			continue
		}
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
	return out, nil
}

// iamKindNames are the kinds a component's IAM can be, by kind name.
func iamKindNames() (map[string]bool, error) {
	kinds, err := crossplanebackend.IAMKinds()
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, k := range kinds {
		out[k.Kind] = true
	}
	return out, nil
}

// applyRemoval gives the walk's input the removal: its components in
// Removed and their definitions in the graph. A graph that cannot be built
// with them removes nothing this pass.
func applyRemoval(in *walk.Input, set shadowSet, r *walkRemoval) {
	if len(r.removed) == 0 {
		return
	}
	graph, err := component.Graph(slices.Concat(set.defs, r.defs), set.external()...)
	if err != nil {
		*r = walkRemoval{removed: map[string]contract.Component{}, components: map[string]bool{}, kept: r.kept,
			unsure: fmt.Errorf("the graph with the removed components: %w", err)}
		return
	}
	in.Graph, in.Removed = graph, r.removed
}

// removedNames are the removed components, sorted.
func (r walkRemoval) removedNames() []string { return slices.Sorted(maps.Keys(r.components)) }
