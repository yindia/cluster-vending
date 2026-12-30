// Package dag is a cluster as a graph of nodes (cloud objects, add-ons,
// Helm releases, Kubernetes objects), and the walk that creates, updates
// and deletes them. A node names what it requires; nothing else orders
// anything, and nothing is added: every edge is one a definition states.
//
// The walk keeps no state. Each reconcile observes every node (through its
// kind's backend) and asks the graph what to do now. A node is acted on
// once everything it requires, directly or not, is Ready, so the walk only
// goes on from a step once that step succeeded; nodes that do not depend on
// each other are acted on together. A restart, an edit or a failure is only
// a different set of observations.
package dag

import (
	"fmt"
	"slices"
	"strings"
)

// Node is one node of the graph.
type Node struct {
	Name string
	// Requires are the nodes that must be Ready first, and that are
	// deleted only after this one is gone.
	Requires []string
	// Bundle: a node with nothing of its own (its Requires are its
	// members). It is Ready once they are, and never created or deleted.
	Bundle bool
	// External: made by something else, the cluster's own pipeline (the
	// EKS cluster, its default node group). The walk observes it and never
	// creates, updates or deletes it; components name it in Requires like
	// any node. It may require components too (the platform pool requires
	// the NodeProvisioner, which launches its nodes): what requires it
	// waits for them as well, and while it is present they are not
	// deleted.
	External bool
}

// State is what a node's backend observed.
type State int

const (
	// Unknown: not observed (its status could not be read, or the caller
	// left it out). It is the zero value, so a missing observation is
	// never taken for Absent: nothing that requires it is created, nothing
	// it requires is deleted, and it is neither created nor deleted itself.
	Unknown State = iota
	// Absent: nothing of it exists.
	Absent
	// Progressing: being created, updated or deleted; not settled.
	Progressing
	// Ready: as its definition says, and healthy.
	Ready
	// OutOfDate: it exists and is settled, but differs from its definition.
	OutOfDate
	// Failed: given up on until a retry; the backend says why.
	Failed
)

var stateNames = [...]string{"Unknown", "Absent", "Progressing", "Ready", "OutOfDate", "Failed"}

func (s State) String() string {
	if s < 0 || int(s) >= len(stateNames) {
		return fmt.Sprintf("State(%d)", int(s))
	}
	return stateNames[s]
}

// Graph is the nodes in topological order, with what each requires.
type Graph struct {
	nodes map[string]Node
	order []string                   // topological, ties by name
	below map[string]map[string]bool // every node each one requires, directly or not
}

// Build makes the graph: every requirement known, no cycle, no bundle
// without members.
func Build(nodes []Node) (*Graph, error) {
	g := &Graph{nodes: make(map[string]Node, len(nodes))}
	for _, n := range nodes {
		if _, dup := g.nodes[n.Name]; dup {
			return nil, fmt.Errorf("%s is in the catalog twice", n.Name)
		}
		n.Requires = slices.Compact(slices.Sorted(slices.Values(n.Requires)))
		g.nodes[n.Name] = n
	}
	for _, n := range g.nodes {
		switch {
		case n.Bundle && n.External:
			return nil, fmt.Errorf("%s cannot be both external and a bundle", n.Name)
		case n.Bundle && len(n.Requires) == 0:
			return nil, fmt.Errorf("bundle %s has no members", n.Name)
		}
		for _, r := range n.Requires {
			req, ok := g.nodes[r]
			switch {
			case r == n.Name:
				return nil, fmt.Errorf("%s requires itself", n.Name)
			case !ok:
				return nil, fmt.Errorf("%s requires %s, which the catalog does not have", n.Name, r)
			case n.External && req.Bundle:
				return nil, fmt.Errorf("%s is made by the cluster and cannot require %s, a bundle", n.Name, r)
			}
		}
	}
	if err := g.sort(); err != nil {
		return nil, err
	}
	g.closure()
	return g, nil
}

// sort orders the nodes topologically (Kahn), ties by name; a node left
// over is in a cycle.
func (g *Graph) sort() error {
	pending := map[string]int{}
	after := map[string][]string{}
	var ready []string
	for name, n := range g.nodes {
		if pending[name] = len(n.Requires); pending[name] == 0 {
			ready = append(ready, name)
		}
		for _, r := range n.Requires {
			after[r] = append(after[r], name)
		}
	}
	for len(ready) > 0 {
		slices.Sort(ready)
		next := ready[0]
		ready = ready[1:]
		g.order = append(g.order, next)
		for _, dep := range after[next] {
			if pending[dep]--; pending[dep] == 0 {
				ready = append(ready, dep)
			}
		}
	}
	if len(g.order) == len(g.nodes) {
		return nil
	}
	var cycle []string
	for name, n := range pending {
		if n > 0 {
			cycle = append(cycle, name)
		}
	}
	slices.Sort(cycle)
	return fmt.Errorf("require each other in a cycle: %s", strings.Join(cycle, ", "))
}

// closure fills below, in topological order: a node's requirements and
// theirs.
func (g *Graph) closure() {
	g.below = make(map[string]map[string]bool, len(g.order))
	for _, name := range g.order {
		set := map[string]bool{}
		for _, r := range g.nodes[name].Requires {
			set[r] = true
			for b := range g.below[r] {
				set[b] = true
			}
		}
		g.below[name] = set
	}
}

// Order is every node in topological order, ties by name.
func (g *Graph) Order() []string { return slices.Clone(g.order) }

// Requires are what name directly requires; nil for an unknown name.
func (g *Graph) Requires(name string) []string { return slices.Clone(g.nodes[name].Requires) }

// Has reports whether name is a node of the graph.
func (g *Graph) Has(name string) bool { _, ok := g.nodes[name]; return ok }

// Bundle reports whether name is a bundle: nothing to create or delete.
func (g *Graph) Bundle(name string) bool { return g.nodes[name].Bundle }

// External reports whether name is made by the cluster's pipeline.
func (g *Graph) External(name string) bool { return g.nodes[name].External }

// owned reports whether the walk creates, updates and deletes name: not a
// bundle, not external.
func (g *Graph) owned(name string) bool { n := g.nodes[name]; return !n.Bundle && !n.External }
