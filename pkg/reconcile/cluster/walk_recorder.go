package cluster

import (
	"context"
	"errors"
	"fmt"
	"sync"

	contract "github.com/yindia/cluster-vending/pkg/component/backend"
	"github.com/yindia/cluster-vending/pkg/dag"
)

// errWalkDelete is what the recorder answers a Delete with: in PROP-08
// step 4d-1 the walk is given no removed component, so it deletes
// nothing; removal and deletion stay the apply's (inventory) and the
// deletion stages'.
var errWalkDelete = errors.New("the component walk deletes nothing yet (PROP-08 step 4d-1): removal stays with the apply")

// walkRecorder stands between the walk and the real engines with
// --component-walk=on, step 4d-1: the walk decides, the apply writes.
//
//   - Status is the real engine's; a helm component the engine reads
//     Ready is also judged by the reconciler's rollout (its workloads).
//   - Create and Update of a helm component permit the apply to write its
//     Releases this pass, and write nothing themselves; of a crossplane
//     (cloud resources) node they do nothing: the apply writes the
//     component IAM every pass, as today.
//   - Update of a node whose status this pass was Failed is the walk's
//     retry: it also goes to the real engine's Retry (contract.Retrier),
//     which only tells the provider to try again (helm's retried-at,
//     managed's reconcile request) and never applies or prunes.
//   - Delete is refused (errWalkDelete).
type walkRecorder struct {
	real *contract.Factory
	// rollout judges a helm component the engine reads Ready; nil: the
	// engine's reading stands.
	rollout func(ctx context.Context, name string) (contract.Status, bool)

	mu        sync.Mutex
	failed    map[string]bool
	permitted map[string]bool
	deletes   int
}

// factory is a factory whose every kind's backend is the recorder over
// that kind's real one.
func (r *walkRecorder) factory() (*contract.Factory, error) {
	reg := contract.NewRegistry()
	for _, kind := range contract.Kinds() {
		real, err := r.real.For(kind)
		if err != nil {
			return nil, err
		}
		b := &recordingBackend{r: r, kind: kind, real: real}
		if err := reg.Register(kind, contract.DefaultEngines[kind], func(contract.Deps) (contract.Backend, error) {
			return b, nil
		}); err != nil {
			return nil, err
		}
	}
	return contract.NewFactory(reg, nil, contract.Deps{})
}

// permittedComponents are the helm components the walk created or updated.
func (r *walkRecorder) permittedComponents() map[string]bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make(map[string]bool, len(r.permitted))
	for name := range r.permitted {
		out[name] = true
	}
	return out
}

func (r *walkRecorder) observed(name string, state dag.State) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.failed == nil {
		r.failed = map[string]bool{}
	}
	r.failed[name] = state == dag.Failed
}

func (r *walkRecorder) wasFailed(name string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.failed[name]
}

func (r *walkRecorder) permit(name string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.permitted == nil {
		r.permitted = map[string]bool{}
	}
	r.permitted[name] = true
}

// recordingBackend is the recorder for one kind.
type recordingBackend struct {
	r    *walkRecorder
	kind contract.Kind
	real contract.Backend
}

// Status implements contract.Backend.
func (b *recordingBackend) Status(ctx context.Context, t contract.Target, c contract.Component) (contract.Status, error) {
	st, err := b.real.Status(ctx, t, c)
	if err == nil && st.State == dag.Ready && b.kind == contract.KindHelm && b.r.rollout != nil {
		if judged, ok := b.r.rollout(ctx, c.Name); ok {
			st = judged
		}
	}
	b.r.observed(c.Name, st.State)
	return st, err
}

// Create implements contract.Backend.
func (b *recordingBackend) Create(_ context.Context, _ contract.Target, c contract.Component) error {
	if b.kind == contract.KindHelm {
		b.r.permit(c.Name)
	}
	return nil
}

// Update implements contract.Backend.
func (b *recordingBackend) Update(ctx context.Context, t contract.Target, c contract.Component) error {
	var err error
	if b.r.wasFailed(c.Name) {
		// Only the engine's retry nudge: the apply writes the spec and
		// records it, and nothing may be written or pruned around it.
		retrier, ok := b.real.(contract.Retrier)
		if !ok {
			return fmt.Errorf("retry %s: its %s engine cannot retry without writing", c.Name, b.kind)
		}
		if err = retrier.Retry(ctx, t, c); err != nil {
			err = fmt.Errorf("retry %s: %w", c.Name, err)
		}
	}
	if b.kind == contract.KindHelm {
		b.r.permit(c.Name)
	}
	return err
}

// Delete implements contract.Backend: refused.
func (b *recordingBackend) Delete(context.Context, contract.Target, contract.Component) error {
	b.r.mu.Lock()
	b.r.deletes++
	b.r.mu.Unlock()
	return errWalkDelete
}

var _ contract.Backend = (*recordingBackend)(nil)
