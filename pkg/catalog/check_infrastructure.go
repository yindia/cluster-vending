package catalog

import (
	"slices"

	cloudv1alpha1 "github.com/yindia/cluster-vending/api/v1alpha1"
	"github.com/yindia/cluster-vending/pkg/component"
)

// checkInfrastructure are the rules of the install order's edges against
// the cluster's infrastructure (component.Infrastructure, PROP-08 4.1): the
// order the role, sequence and placement placeholders give today is in
// spec.requires too, so the component graph walks it alike.
//
//   - no definition is named like an infrastructure node;
//   - a definition with an install of its own (not a bundle) requires
//     system-nodes, directly or through what it requires: it installs once
//     the cluster has nodes;
//   - one on the platform pool (component.InstallPhaseOf: ${platform.*} in
//     its platformValues, or in the values a release pins for it, onPool)
//     requires platform-pool, directly or through what it requires: its
//     placement has no value before the pool is Ready, which the cluster's
//     pipeline reports only once the NodeProvisioner is;
//   - the NodeProvisioner does not require platform-pool: it launches it.
//
// A component on the pool is not made to require the NodeProvisioner
// itself: as a component edge the old install path (component.PlanPlatform,
// PlanTenant) would read it, and leave the component out whenever the
// NodeProvisioner is (a cluster without IRSA). The graph has the edge
// instead: platform-pool requires the NodeProvisioner (component.Graph),
// which only the walk reads; checkNodeProvisioner makes sure there is one.
// The edges here leave it out, so a NodeProvisioner that requires the pool
// is reported as such, not as a cycle.
func checkInfrastructure(defs []component.Definition, onPool func(name string) bool) []Problem {
	var problems []Problem
	edges := requirementEdges(defs)
	for _, d := range defs {
		if component.IsInfrastructure(d.Name) {
			problems = append(problems, problemf("ComponentDefinition", d.Name,
				"%s is the name of an infrastructure node of every cluster: a definition cannot take it", d.Name))
			continue
		}
		reached := reachable(edges, d.Name)
		if d.HasInstall && !d.IsBundle() && !reached[component.SystemNodes] {
			problems = append(problems, problemf("ComponentDefinition", d.Name,
				"spec.requires does not reach %s, directly or through what it requires: it must install after the cluster's nodes", component.SystemNodes))
		}
		if component.RoleOf(d, defs) == component.RoleNodeProvisioner {
			if reached[component.PlatformPool] {
				problems = append(problems, problemf("ComponentDefinition", d.Name,
					"the NodeProvisioner must not require %s, directly or through what it requires: it launches the pool's nodes", component.PlatformPool))
			}
			continue
		}
		if !onPlatformPool(d) && !onPool(d.Name) {
			continue
		}
		if !reached[component.PlatformPool] {
			problems = append(problems, problemf("ComponentDefinition", d.Name,
				"it runs on the platform pool (${platform.*} in its values): spec.requires must reach %s, directly or through what it requires", component.PlatformPool))
		}
	}
	return problems
}

// onPlatformPool reports whether d's platformValues place it on the
// platform pool. Using both pools is checkPhases' problem.
func onPlatformPool(d component.Definition) bool {
	phase, err := component.InstallPhaseOf(d)
	return err == nil && phase == component.PhasePlatformPool
}

// requirementEdges are what each node of the graph requires: a
// definition its components, its infrastructure and its bundle members,
// an infrastructure node the one it is made after.
func requirementEdges(defs []component.Definition) map[string][]string {
	edges := map[string][]string{}
	for _, n := range component.Infrastructure() {
		edges[n.Name] = n.Requires
	}
	for _, d := range defs {
		if component.IsInfrastructure(d.Name) {
			continue
		}
		edges[d.Name] = slices.Concat(d.Requires, d.RequiresInfrastructure, d.Includes)
	}
	return edges
}

// reachable are the nodes from requires, directly or transitively; a
// cycle (CheckCatalog's problem) ends the walk.
func reachable(edges map[string][]string, from string) map[string]bool {
	seen := map[string]bool{}
	stack := slices.Clone(edges[from])
	for len(stack) > 0 {
		n := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if seen[n] {
			continue
		}
		seen[n] = true
		stack = append(stack, edges[n]...)
	}
	return seen
}

// pinnedOnPool reports, by definition, whether the values a release of the
// set pins for it on some minor place it on the platform pool. Values that
// cannot be read are ValidateRelease's problem.
func pinnedOnPool(set Set, defs []component.Definition) func(name string) bool {
	byName := make(map[string]component.Definition, len(defs))
	for _, d := range defs {
		byName[d.Name] = d
	}
	pooled := map[string]bool{}
	for _, r := range set.Releases {
		for _, k := range r.Spec.Content.Kubernetes {
			for _, pin := range k.Components {
				d, ok := byName[pin.Name]
				if !ok || pooled[pin.Name] || !pinOnPool(d, pin) {
					continue
				}
				pooled[pin.Name] = true
			}
		}
	}
	return func(name string) bool { return pooled[name] }
}

// pinOnPool reports whether pin's values put d on the platform pool.
func pinOnPool(d component.Definition, pin cloudv1alpha1.ComponentPin) bool {
	values, err := component.PinValues(pin.Values)
	if err != nil || values == nil {
		return false
	}
	return onPlatformPool(component.WithPinValues(d, values))
}
