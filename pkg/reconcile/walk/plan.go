package walk

import (
	"context"
	"maps"
	"slices"
	"sync"

	"github.com/yindia/cluster-vending/pkg/component/backend"
	"github.com/yindia/cluster-vending/pkg/dag"
)

// observe reads every component's status, at most parallel at a time. A
// status that could not be read is Unknown whatever the engine returned
// with its error: the walk must never take an unread node for Absent.
func (p *pass) observe(ctx context.Context) {
	nodes := slices.Collect(maps.Values(p.nodes))
	out := make([]backend.Status, len(nodes))
	each(len(nodes), func(i int) {
		n := nodes[i]
		s, err := n.backend.Status(ctx, p.in.Target, n.comp)
		if err != nil {
			s = backend.Status{State: dag.Unknown, Reason: "status: " + err.Error()}
		}
		out[i] = s
	})
	p.statuses = make(map[string]backend.Status, len(nodes))
	for i, n := range nodes {
		p.statuses[n.name] = out[i]
	}
}

// step is the install step of the desired components and the uninstall
// step of the removed ones, together.
//
// The install side sees every removed component as Ready, so the graph
// never creates or updates one; that hides nothing from a desired node,
// since none requires a removed one (resolve refuses it). The uninstall
// side sees only the removed components' real states, the external nodes'
// as given, and every desired one Absent, said explicitly because a missing
// entry is Unknown and would hold the deletes: a removed node goes once no
// present removed node requires it, nor a present external node (the
// platform pool holds the NodeProvisioner), and what the desired nodes
// require is never theirs to hold.
// With nothing desired there is no install side, so a cluster being torn
// down is done whatever state its infrastructure is in.
func (p *pass) step() dag.Step {
	install := dag.Step{Done: true}
	if len(p.in.Desired) > 0 {
		seen := maps.Clone(p.in.External)
		if seen == nil {
			seen = map[string]dag.State{}
		}
		for name, n := range p.nodes {
			seen[name] = p.statuses[name].State
			if n.removed {
				seen[name] = dag.Ready
			}
		}
		install = p.in.Graph.Install(seen)
	}
	// The external nodes as given: one present (or not given: Unknown)
	// holds what it requires, as the platform pool holds the
	// NodeProvisioner.
	seen := maps.Clone(p.in.External)
	if seen == nil {
		seen = map[string]dag.State{}
	}
	for name, n := range p.nodes {
		seen[name] = dag.Absent
		if n.removed {
			seen[name] = p.statuses[name].State
		}
	}
	return p.merge(install, p.in.Graph.Uninstall(seen))
}

// merge is both steps as one, every list in topological order.
func (p *pass) merge(a, b dag.Step) dag.Step {
	join := func(x, y []string) []string {
		out := append(slices.Clone(x), y...)
		slices.SortFunc(out, func(m, n string) int { return p.order[m] - p.order[n] })
		return out
	}
	return dag.Step{
		Create:     join(a.Create, b.Create),
		Update:     join(a.Update, b.Update),
		InProgress: join(a.InProgress, b.InProgress),
		Delete:     join(a.Delete, b.Delete),
		Waiting:    join(a.Waiting, b.Waiting),
		Blocked:    join(a.Blocked, b.Blocked),
		Failed:     join(a.Failed, b.Failed),
		BackingOff: join(a.BackingOff, b.BackingOff),
		Unknown:    join(a.Unknown, b.Unknown),
		Done:       a.Done && b.Done,
	}
}

type op int

const (
	opCreate op = iota
	opUpdate
	opDelete
)

// action is one call of the pass. retry: it retries a node its engine
// reported Failed, so it is recorded as an attempt even when the call
// itself succeeds (the status, not the call, says whether it worked).
type action struct {
	n      *node
	op     op
	retry  bool
	reason string
}

// actions are the held step's calls and the retries of Failed nodes that
// are due, in topological order.
func (p *pass) actions(s dag.Step) []action {
	var out []action
	add := func(names []string, o op) {
		for _, name := range names {
			out = append(out, action{n: p.nodes[name], op: o})
		}
	}
	add(s.Create, opCreate)
	add(s.Update, opUpdate)
	add(s.Delete, opDelete)
	for _, name := range s.Failed {
		if a, ok := p.retryFailed(name); ok {
			out = append(out, a)
		}
	}
	slices.SortStableFunc(out, func(x, y action) int { return p.order[x.n.name] - p.order[y.n.name] })
	return out
}

// retryFailed is the retry of a Failed node, if it is due: an Update of a
// desired one once everything it requires is Ready (the same rule as any
// update), a Delete of a removed one once no present removed node requires
// it, nor a present external node (the same rule as any delete).
func (p *pass) retryFailed(name string) (action, bool) {
	n := p.nodes[name]
	if !p.retries[name].Due(n.key, p.in.Now) {
		return action{}, false
	}
	reason := p.statuses[name].Reason
	if reason == "" {
		reason = "the engine reports it Failed"
	}
	if n.removed {
		return action{n: n, op: opDelete, retry: true, reason: reason}, !p.requiredByRemoved(name)
	}
	return action{n: n, op: opUpdate, retry: true, reason: reason}, p.requirementsReady(name)
}

func (p *pass) requirementsReady(name string) bool {
	for b := range p.closure(name) {
		if !p.in.Graph.Bundle(b) && p.state(b) != dag.Ready {
			return false
		}
	}
	return true
}

func (p *pass) requiredByRemoved(name string) bool {
	for other, n := range p.nodes {
		if n.removed && other != name && p.statuses[other].State != dag.Absent && p.closure(other)[name] {
			return true
		}
	}
	for _, other := range p.in.Graph.Order() {
		if p.in.Graph.External(other) && p.in.External[other] != dag.Absent && p.closure(other)[name] {
			return true
		}
	}
	return false
}

// each runs fn for 0..n-1, at most parallel at a time, and waits for all.
func each(n int, fn func(i int)) {
	sem := make(chan struct{}, parallel)
	var wg sync.WaitGroup
	for i := range n {
		sem <- struct{}{}
		wg.Go(func() {
			defer func() { <-sem }()
			fn(i)
		})
	}
	wg.Wait()
}
