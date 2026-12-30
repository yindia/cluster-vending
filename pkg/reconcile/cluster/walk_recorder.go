package cluster

import (
	"context"
	"fmt"
	"sync"

	contract "github.com/yindia/cluster-vending/pkg/component/backend"
	"github.com/yindia/cluster-vending/pkg/dag"
)

// walkRecorder stands between the walk and the real engines with
// --component-walk=on (PROP-08 step 4d-2a: the engines write):
//
//   - Status is the real engine's; a helm component the engine reads
//     Ready is also judged by the reconciler's rollout (its workloads).
//   - Create, Update and Delete are the real engine's: the engines write
//     the platform components' Releases and IAM, and delete what the walk
//     removes. A helm component the walk created or updated is recorded
//     (permitted), so the platform apply records its Releases without
//     writing them.
//   - A helm component whose change waits its turn in the catalog change
//     (held) is not written: Create and Update do nothing, and the retry
//     of one read Failed is only the engine's nudge (contract.Retrier),
//     which never applies or prunes. What runs stays, as with the walk
//     off.
type walkRecorder struct {
	real *contract.Factory
	// rollout judges a helm component the engine reads Ready; nil: the
	// engine's reading stands.
	rollout func(ctx context.Context, name string) (contract.Status, bool)
	// held are the helm components whose change waits for the catalog
	// change.
	held map[string]bool

	mu        sync.Mutex
	failed    map[string]bool
	permitted map[string]bool
	deletes   []string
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

// deleted are the nodes the walk deleted this pass, in call order.
func (r *walkRecorder) deleted() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.deletes...)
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

// heldHelm reports whether c is a helm component the catalog change holds.
func (b *recordingBackend) heldHelm(c contract.Component) bool {
	return b.kind == contract.KindHelm && b.r.held[c.Name]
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
func (b *recordingBackend) Create(ctx context.Context, t contract.Target, c contract.Component) error {
	if b.heldHelm(c) {
		return nil
	}
	err := b.real.Create(ctx, t, c)
	if b.kind == contract.KindHelm {
		b.r.permit(c.Name)
	}
	return err
}

// Update implements contract.Backend. The Update of a node read Failed
// is the walk's retry: the engine's Update tries it again (helm's
// retried-at nudge, managed's reconcile request) along with writing.
func (b *recordingBackend) Update(ctx context.Context, t contract.Target, c contract.Component) error {
	if b.heldHelm(c) {
		if !b.r.wasFailed(c.Name) {
			return nil
		}
		retrier, ok := b.real.(contract.Retrier)
		if !ok {
			return fmt.Errorf("retry %s: its %s engine cannot retry without writing", c.Name, b.kind)
		}
		if err := retrier.Retry(ctx, t, c); err != nil {
			return fmt.Errorf("retry %s: %w", c.Name, err)
		}
		return nil
	}
	err := b.real.Update(ctx, t, c)
	if b.kind == contract.KindHelm {
		b.r.permit(c.Name)
	}
	return err
}

// Delete implements contract.Backend: the walk deletes only what it was
// given as removed.
func (b *recordingBackend) Delete(ctx context.Context, t contract.Target, c contract.Component) error {
	b.r.mu.Lock()
	b.r.deletes = append(b.r.deletes, c.Name)
	b.r.mu.Unlock()
	return b.real.Delete(ctx, t, c)
}

var _ contract.Backend = (*recordingBackend)(nil)
