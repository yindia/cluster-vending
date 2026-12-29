// Package backendtest is the contract every engine (backend.Backend) must
// meet, as a test suite: an engine's package calls Run with a Harness over
// its own fake world, and passes it before the walk may use it. It also has
// Memory, a reference engine that passes, for the walk loop's tests.
//
// The contract, check by check:
//
//   - A component never created is Absent.
//   - Create makes it Ready once the world settles; Create twice is harmless.
//   - A changed component is OutOfDate; Update makes it Ready; Update twice is harmless.
//   - Delete makes it Absent; deleting it again, or one never created, is not an error.
//   - On a target the engine cannot reach, Status is Unknown: never Absent, never Ready.
//   - No method changes the component it is given.
//   - Calls for different components may run at the same time.
//   - Update of a Failed component tries again, even with the same spec:
//     it is how the walk retries (checked when the harness can fail one).
package backendtest

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/yindia/cluster-vending/pkg/component/backend"
	"github.com/yindia/cluster-vending/pkg/dag"
)

// Env is one engine over a fresh, empty world.
type Env struct {
	Backend backend.Backend
	// Settle finishes what the world has in progress, as time would (a
	// Crossplane object becomes Ready, a deleted one goes). Nil: the world
	// settles by itself.
	Settle func(ctx context.Context) error
}

// Harness is what an engine's test gives the suite.
type Harness struct {
	// New is a fresh Env; each check gets its own.
	New func() Env
	// Target is one the engine reaches; Unreachable one it cannot.
	Target, Unreachable backend.Target
	// Component is a valid component of the engine's kind, named name.
	Component func(name string) backend.Component
	// Change is c with another spec (a new version, other values).
	Change func(c backend.Component) backend.Component
	// Fail makes the world report c Failed on t, as a release that did not
	// come (optional: without it the retry check is skipped).
	Fail func(ctx context.Context, e Env, t backend.Target, c backend.Component) error
}

type check struct {
	name string
	run  func(ctx context.Context, e Env, h Harness) error
}

var checks = []check{
	{"absent first", absentFirst},
	{"create", create},
	{"create twice", createTwice},
	{"update", update},
	{"delete", deleteThenAbsent},
	{"delete of an absent component", deleteAbsent},
	{"unreachable", unreachable},
	{"inputs", inputs},
	{"concurrent", concurrent},
	{"retry after failed", retryAfterFailed},
}

// Run runs every check as a subtest of t.
func Run(t *testing.T, h Harness) {
	t.Helper()
	if err := h.valid(); err != nil {
		t.Fatal(err)
	}
	for _, c := range checks {
		t.Run(c.name, func(t *testing.T) {
			if err := c.run(t.Context(), h.New(), h); err != nil {
				t.Error(err)
			}
		})
	}
}

// Check runs every check and returns what failed, one "check: problem"
// each; none when the engine meets the contract.
func Check(ctx context.Context, h Harness) []string {
	if err := h.valid(); err != nil {
		return []string{err.Error()}
	}
	var out []string
	for _, c := range checks {
		if err := c.run(ctx, h.New(), h); err != nil {
			out = append(out, c.name+": "+err.Error())
		}
	}
	return out
}

func (h Harness) valid() error {
	if h.New == nil || h.Component == nil || h.Change == nil {
		return errors.New("harness: New, Component and Change are required")
	}
	return nil
}

func settle(ctx context.Context, e Env) error {
	if e.Settle == nil {
		return nil
	}
	return e.Settle(ctx)
}

// want is an error unless c's status on t is state.
func want(ctx context.Context, e Env, t backend.Target, c backend.Component, state dag.State, when string) error {
	s, err := e.Backend.Status(ctx, t, c)
	if err != nil {
		return fmt.Errorf("Status %s: %w", when, err)
	}
	if s.State != state {
		return fmt.Errorf("Status is %s %s, want %s", s.State, when, state)
	}
	return nil
}

func absentFirst(ctx context.Context, e Env, h Harness) error {
	return want(ctx, e, h.Target, h.Component("a"), dag.Absent, "before Create")
}

// createReady creates c and settles the world: c must be Ready.
func createReady(ctx context.Context, e Env, h Harness, c backend.Component) error {
	if err := e.Backend.Create(ctx, h.Target, c); err != nil {
		return err
	}
	if err := settle(ctx, e); err != nil {
		return fmt.Errorf("settle: %w", err)
	}
	return want(ctx, e, h.Target, c, dag.Ready, "after Create and Settle")
}

func create(ctx context.Context, e Env, h Harness) error {
	return createReady(ctx, e, h, h.Component("a"))
}

func createTwice(ctx context.Context, e Env, h Harness) error {
	c := h.Component("a")
	if err := e.Backend.Create(ctx, h.Target, c); err != nil {
		return err
	}
	return createReady(ctx, e, h, c)
}

func update(ctx context.Context, e Env, h Harness) error {
	c := h.Component("a")
	if err := createReady(ctx, e, h, c); err != nil {
		return fmt.Errorf("create: %w", err)
	}
	changed := h.Change(c)
	s, err := e.Backend.Status(ctx, h.Target, changed)
	if err != nil {
		return err
	}
	if s.State != dag.OutOfDate {
		return fmt.Errorf("a changed component is %s, want OutOfDate", s.State)
	}
	for range 2 {
		if err := e.Backend.Update(ctx, h.Target, changed); err != nil {
			return err
		}
	}
	if err := settle(ctx, e); err != nil {
		return fmt.Errorf("settle: %w", err)
	}
	return want(ctx, e, h.Target, changed, dag.Ready, "after Update and Settle")
}

func deleteThenAbsent(ctx context.Context, e Env, h Harness) error {
	c := h.Component("a")
	if err := createReady(ctx, e, h, c); err != nil {
		return fmt.Errorf("create: %w", err)
	}
	if err := e.Backend.Delete(ctx, h.Target, c); err != nil {
		return err
	}
	if err := settle(ctx, e); err != nil {
		return fmt.Errorf("settle: %w", err)
	}
	if err := want(ctx, e, h.Target, c, dag.Absent, "after Delete and Settle"); err != nil {
		return err
	}
	if err := e.Backend.Delete(ctx, h.Target, c); err != nil {
		return fmt.Errorf("delete twice: %w", err)
	}
	return nil
}

func deleteAbsent(ctx context.Context, e Env, h Harness) error {
	return e.Backend.Delete(ctx, h.Target, h.Component("never-created"))
}

func unreachable(ctx context.Context, e Env, h Harness) error {
	s, _ := e.Backend.Status(ctx, h.Unreachable, h.Component("a")) // an error is fine
	if s.State != dag.Unknown {
		return fmt.Errorf("Status is %s, want Unknown", s.State)
	}
	return nil
}

func inputs(ctx context.Context, e Env, h Harness) error {
	c := h.Component("a")
	pristine := clone(c)
	b := e.Backend
	for _, call := range []struct {
		name string
		do   func() error
	}{
		{"Create", func() error { return b.Create(ctx, h.Target, c) }},
		{"Status", func() error { _, err := b.Status(ctx, h.Target, c); return err }},
		{"Update", func() error { return b.Update(ctx, h.Target, c) }},
		{"Delete", func() error { return b.Delete(ctx, h.Target, c) }},
	} {
		if err := call.do(); err != nil {
			return fmt.Errorf("%s: %w", call.name, err)
		}
		if !reflect.DeepEqual(c, pristine) {
			return fmt.Errorf("%s changed the component", call.name)
		}
	}
	return nil
}

// workers is how many components the concurrency check creates at once.
const workers = 8

func concurrent(ctx context.Context, e Env, h Harness) error {
	var wg sync.WaitGroup
	errs := make([]error, workers)
	for i := range workers {
		wg.Go(func() { errs[i] = e.Backend.Create(ctx, h.Target, h.Component(fmt.Sprintf("c%d", i))) })
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return err
	}
	if err := settle(ctx, e); err != nil {
		return fmt.Errorf("settle: %w", err)
	}
	for i := range workers {
		if err := want(ctx, e, h.Target, h.Component(fmt.Sprintf("c%d", i)), dag.Ready, "after concurrent Creates"); err != nil {
			return err
		}
	}
	return nil
}

// retryAfterFailed: Update of a Failed component with the same spec tries
// again, so the walk's retry is not a no-op.
func retryAfterFailed(ctx context.Context, e Env, h Harness) error {
	if h.Fail == nil {
		return nil
	}
	c := h.Component("a")
	if err := createReady(ctx, e, h, c); err != nil {
		return fmt.Errorf("create: %w", err)
	}
	if err := h.Fail(ctx, e, h.Target, c); err != nil {
		return fmt.Errorf("fail: %w", err)
	}
	if err := want(ctx, e, h.Target, c, dag.Failed, "after Fail"); err != nil {
		return err
	}
	if err := e.Backend.Update(ctx, h.Target, c); err != nil {
		return err
	}
	if err := settle(ctx, e); err != nil {
		return fmt.Errorf("settle: %w", err)
	}
	return want(ctx, e, h.Target, c, dag.Ready, "after Update of the Failed component and Settle")
}

// clone is a deep copy of c.
func clone(c backend.Component) backend.Component {
	out := c
	if c.Values != nil {
		out.Values = runtime.DeepCopyJSON(c.Values)
	}
	if c.Objects != nil {
		out.Objects = make([]*unstructured.Unstructured, len(c.Objects))
		for i, o := range c.Objects {
			out.Objects[i] = o.DeepCopy()
		}
	}
	return out
}
