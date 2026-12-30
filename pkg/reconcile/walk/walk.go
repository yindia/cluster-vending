// Package walk is one reconcile pass of a cluster's component graph: it
// reads every component's status through its kind's backend, asks the graph
// (pkg/dag) for the step, holds back what is backing off, and creates,
// updates and deletes the rest, the calls of a step at the same time.
//
// It keeps nothing between passes. The caller writes the Result to the
// owner's status and hands the retries back on the next pass. There is no
// clock and no randomness inside, so a pass is deterministic in tests.
package walk

import (
	"context"
	"fmt"
	"time"

	"github.com/yindia/cluster-vending/pkg/component/backend"
	"github.com/yindia/cluster-vending/pkg/dag"
)

const (
	// Poll is how soon the caller should run the next pass while something
	// is on its way (Progressing, being deleted, just acted on) or could not
	// be read: the engines do not wake the loop when they settle.
	Poll = 30 * time.Second
	// parallel bounds the calls of a pass that run at the same time, so one
	// big cluster does not flood the management or workload API.
	parallel = 8
)

// Input is everything a pass needs, as plain values.
type Input struct {
	// Graph is every node the cluster has or still has installed: a
	// removed definition keeps its edges until its uninstall is done.
	Graph *dag.Graph
	// Desired are the components the cluster should have, rendered for it,
	// by name.
	Desired map[string]backend.Component
	// Removed are the components in the graph the cluster should no longer
	// have, as last rendered: their status is still read and they are
	// deleted with that rendering. Every component of the graph is in
	// exactly one of Desired and Removed.
	Removed map[string]backend.Component
	// External are the states of the external nodes, from the cluster's
	// pipeline. One left out is Unknown.
	External map[string]dag.State
	// Retries are the previous pass's, from the owner's status.
	Retries map[string]backend.Retry
	Target  backend.Target
	Policy  backend.RetryPolicy
	// Now is the pass's time; Jitter is the random share of each new
	// backoff, in [0, 1] (nil is none).
	Now    time.Time
	Jitter func() float64
}

// Result is what the caller writes to the owner's status.
type Result struct {
	// Step is what the pass found and did, after Hold.
	Step dag.Step
	// Statuses are every component's and external node's state, as observed
	// at the start of the pass.
	Statuses map[string]backend.Status
	// Retries replace the previous ones.
	Retries map[string]backend.Retry
	// RequeueAfter is when to run the next pass: the earliest retry due, or
	// Poll while something is on its way; 0 when nothing is left to wait
	// for (done, or only what gave up or is blocked by it).
	RequeueAfter time.Duration
}

// Plan is what Run would do now, done by nobody: it reads every status
// and holds back what is not due, as Run does, and calls no Create, Update
// or Delete. Its Retries are the input's (the ones a resolved input
// carries) and its RequeueAfter is 0: a plan schedules nothing. It is for
// a caller that compares the walk's step with another installer's before
// handing the cluster over (PROP-08 step 4, shadow mode).
func Plan(ctx context.Context, f *backend.Factory, in Input) (Result, error) {
	p, step, err := start(ctx, f, in)
	if err != nil {
		return Result{}, err
	}
	return Result{Step: step, Statuses: p.report(), Retries: p.retries}, nil
}

// start checks the input, reads every status and works out the held step:
// what Plan and Run share.
func start(ctx context.Context, f *backend.Factory, in Input) (*pass, dag.Step, error) {
	if err := ctx.Err(); err != nil {
		return nil, dag.Step{}, fmt.Errorf("walk cluster %s: %w", in.Target.ClusterID, err)
	}
	p, err := resolve(f, in)
	if err != nil {
		return nil, dag.Step{}, fmt.Errorf("walk cluster %s: %w", in.Target.ClusterID, err)
	}
	p.observe(ctx)
	if err := ctx.Err(); err != nil {
		return nil, dag.Step{}, fmt.Errorf("walk cluster %s: %w", in.Target.ClusterID, err)
	}
	step := p.step().Hold(func(name string) bool { return p.retries[name].Due(p.nodes[name].key, in.Now) })
	return p, step, nil
}

// Run is one pass. Its error is for input it cannot walk safely (checked
// before anything is read or changed) or a context that ended; a failed
// engine call is not an error of the pass but a retry in the Result.
func Run(ctx context.Context, f *backend.Factory, in Input) (Result, error) {
	p, step, err := start(ctx, f, in)
	if err != nil {
		return Result{}, err
	}
	actions := p.actions(step)
	errs := p.act(ctx, actions)
	if err := ctx.Err(); err != nil {
		return Result{}, fmt.Errorf("walk cluster %s: %w", in.Target.ClusterID, err)
	}
	p.record(actions, errs)
	return Result{
		Step:         step,
		Statuses:     p.report(),
		Retries:      p.retries,
		RequeueAfter: p.requeue(step, actions, errs),
	}, nil
}
