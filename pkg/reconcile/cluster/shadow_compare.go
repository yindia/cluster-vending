package cluster

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/yindia/cluster-vending/pkg/component"
	contract "github.com/yindia/cluster-vending/pkg/component/backend"
	crossplaneaws "github.com/yindia/cluster-vending/pkg/crossplane/aws"
	crossplanebackend "github.com/yindia/cluster-vending/pkg/crossplane/backend"
	"github.com/yindia/cluster-vending/pkg/dag"
	cloudv1 "github.com/yindia/cluster-vending/pkg/gen/go/cloud/v1"
	"github.com/yindia/cluster-vending/pkg/reconcile/walk"
)

// shadowSet is what the walk is given: the planned components the
// contract can carry, as components, with their definitions (and the
// bundles all of whose members are among them) for the graph.
type shadowSet struct {
	desired map[string]contract.Component
	defs    []component.Definition
	// notComparable are "name: why", for the planned components left out.
	notComparable []string
}

// comparableSet is the shadow's set over the pass's plan. A component
// FromPlan refuses (its values still wait for something) is left out, and
// so is, transitively, every one that requires a component that is not in
// the set: no edge is invented for it. catalog reads every definition, for
// the bundles; it is only called when a requirement is no planned
// component.
func comparableSet(entries []component.PlatformEntry, plan crossplaneaws.PlatformPlan,
	catalog func() ([]component.Definition, error)) (shadowSet, error) {
	byName := map[string]component.Definition{}
	for _, e := range entries {
		byName[e.Name] = e.Definition
	}
	set := shadowSet{desired: map[string]contract.Component{}}
	why := map[string]string{}
	for _, p := range plan.Components {
		c, err := crossplanebackend.FromPlan(p)
		if err != nil {
			why[p.Name] = strings.TrimPrefix(err.Error(), "component "+p.Name+": ")
			continue
		}
		set.desired[p.Name] = c
	}
	bundles, err := shadowBundles(set.desired, byName, catalog)
	if err != nil {
		return shadowSet{}, err
	}
	for changed := true; changed; {
		changed = false
		included := includedBundles(set.desired, bundles)
		for _, name := range slices.Sorted(maps.Keys(set.desired)) {
			for _, r := range byName[name].Requires {
				if _, ok := set.desired[r]; ok || included[r] {
					continue
				}
				delete(set.desired, name)
				why[name] = requiresWhy(r, why, bundles)
				changed = true
				break
			}
		}
	}
	included := includedBundles(set.desired, bundles)
	for _, name := range slices.Sorted(maps.Keys(set.desired)) {
		set.defs = append(set.defs, byName[name])
	}
	for _, name := range slices.Sorted(maps.Keys(included)) {
		set.defs = append(set.defs, bundles[name])
	}
	for _, name := range slices.Sorted(maps.Keys(why)) {
		set.notComparable = append(set.notComparable, name+": "+why[name])
	}
	return set, nil
}

// requiresWhy says why a component that requires r is left out.
func requiresWhy(r string, why map[string]string, bundles map[string]component.Definition) string {
	switch {
	case why[r] != "":
		return fmt.Sprintf("requires %s, which is not comparable", r)
	case bundles[r].Name != "":
		return fmt.Sprintf("requires bundle %s, not all of whose members are comparable", r)
	}
	return fmt.Sprintf("requires %s, which is not planned", r)
}

// shadowBundles are the catalog's bundles, read only when some component
// of desired requires a name that is no planned component.
func shadowBundles(desired map[string]contract.Component, byName map[string]component.Definition,
	catalog func() ([]component.Definition, error)) (map[string]component.Definition, error) {
	needed := false
	for name := range desired {
		for _, r := range byName[name].Requires {
			if _, ok := desired[r]; !ok {
				needed = true
			}
		}
	}
	out := map[string]component.Definition{}
	if !needed {
		return out, nil
	}
	defs, err := catalog()
	if err != nil {
		return nil, err
	}
	for _, d := range defs {
		if d.IsBundle() {
			out[d.Name] = d
		}
	}
	return out, nil
}

// includedBundles are the bundles every member of which is in desired or
// is such a bundle itself.
func includedBundles(desired map[string]contract.Component, bundles map[string]component.Definition) map[string]bool {
	in := map[string]bool{}
	for changed := true; changed; {
		changed = false
		for name, b := range bundles {
			if in[name] {
				continue
			}
			if !slices.ContainsFunc(b.Includes, func(m string) bool { _, ok := desired[m]; return !ok && !in[m] }) {
				in[name], changed = true, true
			}
		}
	}
	return in
}

// shadowCompare is a pass of the gate next to the walk's plan of it.
type shadowCompare struct {
	graph    *dag.Graph
	result   walk.Result
	external map[string]dag.State
	// components are the phases the gate's pass reports.
	components []*cloudv1.PlatformComponent
	// written are the components the gate wrote a Release of.
	written map[string]bool
	// rolloutJudged: the walk's target has a workload client, so a
	// deployed chart is Ready only once its workloads are.
	rolloutJudged bool
}

// shadowReport is where the gate and the walk differ, each "component:
// what". order and state are real disagreements: the gate wrote a
// component the walk would have held, or the two read a component's
// readiness differently. walkAhead: the walk would act on a component the
// gate held for something that is no edge of the graph (an order the YAML
// does not say). byDesign are the differences PROP-08 means to make: the
// walk acts on several components at once where the gate runs one Helm
// operation at a time, and (without a workload client) it takes a
// deployed chart as Ready where the gate waits for its rollout.
type shadowReport struct {
	order, state, walkAhead, byDesign []string
	notComparable                     []string
}

func (r shadowReport) disagrees() bool {
	return len(r.order)+len(r.state)+len(r.walkAhead) > 0
}

// compareShadow compares, for each component of the walk, its state and
// the step with what the gate did.
func compareShadow(c shadowCompare) shadowReport {
	phases := map[string]*cloudv1.PlatformComponent{}
	for _, pc := range c.components {
		phases[pc.GetName()] = pc
	}
	acts := map[string]string{}
	for _, n := range c.result.Step.Create {
		acts[n] = "create"
	}
	for _, n := range c.result.Step.Update {
		acts[n] = "update"
	}
	var r shadowReport
	for _, name := range c.graph.Order() {
		st, ok := c.result.Statuses[name]
		if !ok || c.graph.External(name) || c.graph.Bundle(name) {
			continue
		}
		pc := phases[name]
		r.compareState(c, name, st, pc)
		switch {
		case c.written[name]:
			if below := c.notReadyBelow(name); below != "" {
				r.order = append(r.order, fmt.Sprintf("%s: written while %s", name, below))
			}
		case acts[name] != "":
			r.compareHeld(c, name, acts[name], pc, phases)
		}
	}
	return r
}

// compareState records a readiness the two read differently.
func (r *shadowReport) compareState(c shadowCompare, name string, st contract.Status, pc *cloudv1.PlatformComponent) {
	gateReady := pc.GetPhase() == cloudv1.ComponentPhase_COMPONENT_PHASE_READY
	if gateReady == (st.State == dag.Ready) {
		return
	}
	line := fmt.Sprintf("%s: gate %s, walk %s", name, phaseName(pc), stateText(st))
	if c.written[name] {
		r.byDesign = append(r.byDesign, line+" (written this pass: the gate reads its state from the next pass on)")
		return
	}
	if !c.rolloutJudged && st.State == dag.Ready && pc.GetPhase() == cloudv1.ComponentPhase_COMPONENT_PHASE_INSTALLING {
		r.byDesign = append(r.byDesign, line+" (the walk judges no rollout without a workload client)")
		return
	}
	r.state = append(r.state, line)
}

// compareHeld records a component the walk would act on and the gate did
// not write.
func (r *shadowReport) compareHeld(c shadowCompare, name, act string, pc *cloudv1.PlatformComponent,
	phases map[string]*cloudv1.PlatformComponent) {
	line := fmt.Sprintf("%s: walk would %s it, gate held it (%s)", name, act, pc.GetMessage())
	switch {
	case strings.Contains(pc.GetMessage(), oneHelmOperation):
		r.byDesign = append(r.byDesign, line)
	case !c.rolloutJudged && c.rollingOutBelow(name, phases):
		r.byDesign = append(r.byDesign, line+" (a requirement rolls out, which the walk does not judge)")
	default:
		r.walkAhead = append(r.walkAhead, line)
	}
}

// notReadyBelow is "r is State" for the first node name requires,
// directly or not, that is not Ready; "" when all are.
func (c shadowCompare) notReadyBelow(name string) string {
	for _, b := range c.below(name) {
		if c.graph.Bundle(b) {
			continue
		}
		if st := c.state(b); st != dag.Ready {
			return fmt.Sprintf("%s is %s", b, st)
		}
	}
	return ""
}

// rollingOutBelow reports whether a component name requires is Ready to
// the walk and still rolling out to the gate.
func (c shadowCompare) rollingOutBelow(name string, phases map[string]*cloudv1.PlatformComponent) bool {
	return slices.ContainsFunc(c.below(name), func(b string) bool {
		return c.state(b) == dag.Ready && phases[b].GetPhase() == cloudv1.ComponentPhase_COMPONENT_PHASE_INSTALLING
	})
}

// state is a node's state as the walk saw it.
func (c shadowCompare) state(name string) dag.State {
	if c.graph.External(name) {
		return c.external[name]
	}
	return c.result.Statuses[name].State
}

// below is every node name requires, directly or not, in graph order.
func (c shadowCompare) below(name string) []string {
	seen := map[string]bool{}
	var visit func(string)
	visit = func(n string) {
		for _, r := range c.graph.Requires(n) {
			if !seen[r] {
				seen[r] = true
				visit(r)
			}
		}
	}
	visit(name)
	var out []string
	for _, n := range c.graph.Order() {
		if seen[n] {
			out = append(out, n)
		}
	}
	return out
}

func phaseName(pc *cloudv1.PlatformComponent) string {
	if pc == nil {
		return "nothing"
	}
	return strings.TrimPrefix(pc.GetPhase().String(), "COMPONENT_PHASE_")
}

func stateText(st contract.Status) string {
	if st.Reason == "" {
		return st.State.String()
	}
	return fmt.Sprintf("%s (%s)", st.State, st.Reason)
}
