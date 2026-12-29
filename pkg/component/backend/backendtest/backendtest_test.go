package backendtest

import (
	"context"
	"errors"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/yindia/cluster-vending/pkg/component/backend"
	"github.com/yindia/cluster-vending/pkg/dag"
)

func harness(wrap func(*Memory) backend.Backend) Harness {
	return Harness{
		New: func() Env {
			m := NewMemory()
			m.Unreachable["far"] = true
			return Env{Backend: wrap(m), Settle: m.Settle}
		},
		Target:      backend.Target{ClusterID: "near", Namespace: "tenant-a"},
		Unreachable: backend.Target{ClusterID: "far", Namespace: "tenant-a"},
		Component: func(name string) backend.Component {
			obj := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "ConfigMap", "metadata": map[string]any{"name": name}}}
			return backend.Component{Name: name, Kind: backend.KindManifests, Values: map[string]any{"replicas": int64(2)}, Objects: []*unstructured.Unstructured{obj}}
		},
		Change: func(c backend.Component) backend.Component {
			c.Values = map[string]any{"replicas": int64(3)}
			return c
		},
		Fail: func(_ context.Context, e Env, t backend.Target, c backend.Component) error {
			e.Backend.(interface{ memory() *Memory }).memory().Fail(t, c)
			return nil
		},
	}
}

func (m *Memory) memory() *Memory { return m }

// The reference engine meets the contract.
func TestMemoryConforms(t *testing.T) {
	Run(t, harness(func(m *Memory) backend.Backend { return m }))
}

// broken is the reference engine with one rule of the contract broken.
type broken struct {
	*Memory
	rule string
}

func (b broken) Status(ctx context.Context, t backend.Target, c backend.Component) (backend.Status, error) {
	s, err := b.Memory.Status(ctx, t, c)
	if b.rule == "absent when unreachable" && s.State == dag.Unknown {
		return backend.Status{State: dag.Absent}, nil
	}
	if b.rule == "never out of date" && s.State == dag.OutOfDate {
		return backend.Status{State: dag.Ready}, nil
	}
	return s, err
}

func (b broken) Create(ctx context.Context, t backend.Target, c backend.Component) error {
	if b.rule == "create not idempotent" {
		if s, _ := b.Memory.Status(ctx, t, c); s.State != dag.Absent {
			return errors.New("already exists")
		}
	}
	if b.rule == "changes its input" {
		c.Values["replicas"] = int64(99)
	}
	return b.Memory.Create(ctx, t, c)
}

func (b broken) Update(ctx context.Context, t backend.Target, c backend.Component) error {
	if b.rule == "update ignores failed" {
		if s, _ := b.Memory.Status(ctx, t, c); s.State == dag.Failed {
			return nil // takes the same spec for "nothing to do"
		}
	}
	return b.Memory.Update(ctx, t, c)
}

func (b broken) Delete(ctx context.Context, t backend.Target, c backend.Component) error {
	if b.rule == "delete of absent fails" {
		if s, _ := b.Memory.Status(ctx, t, c); s.State == dag.Absent {
			return errors.New("not found")
		}
	}
	return b.Memory.Delete(ctx, t, c)
}

// The suite catches each broken rule, by name.
func TestCheckCatchesBrokenEngines(t *testing.T) {
	for rule, want := range map[string]string{
		"absent when unreachable": "unreachable: Status is Absent, want Unknown",
		"create not idempotent":   "create twice: already exists",
		"delete of absent fails":  "delete of an absent component: not found",
		"changes its input":       "inputs: Create changed the component",
		"never out of date":       "update: a changed component is Ready, want OutOfDate",
		"update ignores failed":   "retry after failed: Status is Failed after Update of the Failed component and Settle, want Ready",
	} {
		t.Run(rule, func(t *testing.T) {
			problems := Check(context.Background(), harness(func(m *Memory) backend.Backend { return broken{m, rule} }))

			if !strings.Contains(strings.Join(problems, "\n"), want) {
				t.Errorf("problems = %q, want one with %q", problems, want)
			}
		})
	}
}

// Memory can report a component Failed, for the walk loop's tests.
func TestMemoryFail(t *testing.T) {
	m := NewMemory()
	target := backend.Target{ClusterID: "near"}
	c := backend.Component{Name: "a", Kind: backend.KindHelm}
	_ = m.Create(context.Background(), target, c)

	m.Fail(target, c)

	if s, _ := m.Status(context.Background(), target, c); s.State != dag.Failed {
		t.Errorf("state = %s", s.State)
	}
}

// A harness without its functions is refused, not run.
func TestCheckRefusesAnIncompleteHarness(t *testing.T) {
	problems := Check(context.Background(), Harness{})

	if len(problems) != 1 || !strings.Contains(problems[0], "New, Component and Change are required") {
		t.Errorf("problems = %q", problems)
	}
}
