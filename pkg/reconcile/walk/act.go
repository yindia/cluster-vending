package walk

import (
	"context"
	"errors"
	"time"

	"github.com/yindia/cluster-vending/pkg/dag"
)

// act makes every call, at most parallel at a time; errs[i] is actions[i]'s.
func (p *pass) act(ctx context.Context, actions []action) []error {
	errs := make([]error, len(actions))
	each(len(actions), func(i int) {
		a := actions[i]
		var err error
		switch a.op {
		case opCreate:
			err = a.n.backend.Create(ctx, p.in.Target, a.n.comp)
		case opUpdate:
			err = a.n.backend.Update(ctx, p.in.Target, a.n.comp)
		case opDelete:
			err = a.n.backend.Delete(ctx, p.in.Target, a.n.comp)
		}
		// The engine's own error: it is the retry's last error on the
		// owner's status, next to the node's name already.
		errs[i] = err
	})
	return errs
}

// record updates the retries, in topological order so the jitter is drawn
// in a stable order: a failed call or a retried Failed node backs off, and
// a node observed where it should be (Ready on install, Absent on removal)
// is cleared.
func (p *pass) record(actions []action, errs []error) {
	jitter := p.in.Jitter
	if jitter == nil {
		jitter = func() float64 { return 0 }
	}
	for i, a := range actions {
		err := errs[i]
		if err == nil && a.retry {
			err = errors.New(a.reason)
		}
		if err != nil {
			name := a.n.name
			p.retries[name] = p.retries[name].Fail(a.n.key, err, p.in.Policy, p.in.Now, jitter())
		}
	}
	for name, n := range p.nodes {
		if s := p.statuses[name].State; (!n.removed && s == dag.Ready) || (n.removed && s == dag.Absent) {
			delete(p.retries, name)
		}
	}
}

// requeue is when the next pass is due: Poll while something is on its way
// or could not be read, else the earliest retry; 0 when done or when only
// nodes that gave up (or what they block) are left, which wait for a spec
// change or a retry that triggers a reconcile of its own.
func (p *pass) requeue(s dag.Step, actions []action, errs []error) time.Duration {
	if s.Done {
		return 0
	}
	var after time.Duration
	consider := func(d time.Duration) {
		if d > 0 && (after == 0 || d < after) {
			after = d
		}
	}
	if p.moving(s, actions, errs) {
		consider(Poll)
	}
	for _, r := range p.retries {
		if !r.GaveUp {
			consider(r.NextRetry.Sub(p.in.Now))
		}
	}
	return after
}

// moving reports whether something should change by itself soon: a call
// made this pass, a node in progress or being deleted, or a node unread.
// A retried Failed node is not: its own retry time covers it.
func (p *pass) moving(s dag.Step, actions []action, errs []error) bool {
	if len(s.InProgress) > 0 || len(s.Unknown) > 0 {
		return true
	}
	for i, a := range actions {
		if errs[i] == nil && !a.retry {
			return true
		}
	}
	for _, st := range p.statuses {
		if st.State == dag.Progressing {
			return true
		}
	}
	return false
}
