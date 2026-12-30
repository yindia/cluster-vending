package dag

// Step is what the walk does now. Every list is in topological order.
type Step struct {
	// Create are Absent nodes, and Update OutOfDate ones, whose
	// requirements are all Ready: acted on now, together.
	Create, Update []string
	// InProgress are nodes being created or updated: their dependents wait.
	InProgress []string
	// Delete are present nodes nothing present requires: deleted now,
	// together. One already being deleted is in it again.
	Delete []string
	// Waiting are nodes held by what is still on its way: below them when
	// installing, above them when uninstalling.
	Waiting []string
	// Blocked are nodes held by a Failed node they require.
	Blocked []string
	// Failed are nodes waiting for a retry: a failed create or update when
	// installing, a failed delete when uninstalling. The walk does not act
	// on them again by itself; the caller retries after its backoff.
	Failed []string
	// BackingOff are nodes Hold took out of Create, Update and Delete:
	// their last action failed and they are not due yet.
	BackingOff []string
	// Unknown are nodes that were not observed. They hold everything they
	// touch: what requires them on install, what they require on uninstall.
	Unknown []string
	// Done: nothing is left to do.
	Done bool
}

// states are the observed states with the bundles' derived: Ready once
// every member is. A node not observed is Unknown.
func (g *Graph) states(observed map[string]State) map[string]State {
	out := make(map[string]State, len(g.order))
	for _, name := range g.order {
		if !g.nodes[name].Bundle {
			out[name] = observed[name]
			continue
		}
		out[name] = Ready
		for _, r := range g.nodes[name].Requires {
			if out[r] != Ready {
				out[name] = Absent
				break
			}
		}
	}
	return out
}

// Install is the next step towards every node Ready: created when Absent,
// updated when OutOfDate, once everything it requires, directly or not, is
// Ready. So changed nodes are updated after the changed ones below them,
// independent nodes go together, and a Failed node holds only what
// requires it.
func (g *Graph) Install(observed map[string]State) Step {
	states := g.states(observed)
	var s Step
	s.Done = true
	for _, name := range g.order {
		state := states[name]
		if state == Ready {
			continue
		}
		s.Done = false
		switch {
		case state == Unknown && !g.Bundle(name):
			s.Unknown = append(s.Unknown, name)
		case state == Failed:
			s.Failed = append(s.Failed, name)
		case state == Progressing:
			s.InProgress = append(s.InProgress, name)
		case g.any(g.below[name], states, Failed):
			s.Blocked = append(s.Blocked, name)
		case !g.owned(name) || !g.all(g.below[name], states, Ready):
			s.Waiting = append(s.Waiting, name)
		case state == OutOfDate:
			s.Update = append(s.Update, name)
		default:
			s.Create = append(s.Create, name)
		}
	}
	return s
}

// Uninstall is the next step towards every node Absent: a node is deleted
// once no present node requires it, directly or through a bundle (so the
// add-ons go after everything that runs on them), and what it requires
// waits until it is Absent. External nodes are the cluster pipeline's to
// delete, once this is done; a present one holds what it requires (the
// NodeProvisioner waits while the platform pool exists), and is in no list
// itself. Present is anything not observed Absent: an Unknown node counts,
// so a failed status read never lets the walk delete what is under it. An
// Unknown or Failed node is not deleted in this step.
func (g *Graph) Uninstall(observed map[string]State) Step {
	present := map[string]bool{}
	holding := map[string]bool{}
	for _, name := range g.order {
		if observed[name] == Absent || g.Bundle(name) {
			continue
		}
		holding[name] = true
		if g.owned(name) {
			present[name] = true
		}
	}
	var s Step
	for _, name := range g.order {
		if !present[name] {
			continue
		}
		switch {
		case observed[name] == Unknown:
			s.Unknown = append(s.Unknown, name)
			continue
		case observed[name] == Failed:
			s.Failed = append(s.Failed, name)
			continue
		}
		if g.requiredByPresent(name, holding) {
			s.Waiting = append(s.Waiting, name)
			continue
		}
		s.Delete = append(s.Delete, name)
	}
	s.Done = len(present) == 0
	return s
}

func (g *Graph) requiredByPresent(name string, present map[string]bool) bool {
	for other := range present {
		if g.below[other][name] {
			return true
		}
	}
	return false
}

func (g *Graph) all(set map[string]bool, states map[string]State, want State) bool {
	for n := range set {
		if states[n] != want {
			return false
		}
	}
	return true
}

func (g *Graph) any(set map[string]bool, states map[string]State, want State) bool {
	for n := range set {
		if states[n] == want {
			return true
		}
	}
	return false
}

// Hold is s with the nodes that are not due (backing off after a failed
// action, or given up on) taken out of Create, Update and Delete and put in
// BackingOff. What requires them is already waiting: they are not Ready.
// s itself is not changed.
func (s Step) Hold(due func(name string) bool) Step {
	out := s
	out.BackingOff = append([]string(nil), s.BackingOff...)
	keep := func(names []string) []string {
		var kept []string
		for _, name := range names {
			if due(name) {
				kept = append(kept, name)
			} else {
				out.BackingOff = append(out.BackingOff, name)
			}
		}
		return kept
	}
	out.Create, out.Update, out.Delete = keep(s.Create), keep(s.Update), keep(s.Delete)
	return out
}
