package backendtest

import (
	"context"
	"encoding/json"
	"errors"
	"sync"

	"github.com/yindia/cluster-vending/pkg/component/backend"
	"github.com/yindia/cluster-vending/pkg/dag"
)

// Memory is a reference engine over an in-memory world: it meets the
// contract, so the walk loop's tests can use it as any kind's engine.
// Created and updated components are Progressing until Settle; deleted ones
// are Progressing until Settle removes them.
type Memory struct {
	// Unreachable are the cluster IDs the engine cannot reach. Set before use.
	Unreachable map[string]bool

	mu    sync.Mutex
	items map[string]*item
}

type item struct {
	spec     string
	state    dag.State
	deleting bool
}

// NewMemory is an empty world.
func NewMemory() *Memory {
	return &Memory{Unreachable: map[string]bool{}, items: map[string]*item{}}
}

var errUnreachable = backend.Transient(errors.New("cluster unreachable"))

func key(t backend.Target, c backend.Component) string {
	return t.ClusterID + "/" + t.Namespace + "/" + string(c.Kind) + "/" + c.Name
}

// spec is a digest of what the component is: what makes it OutOfDate.
func spec(c backend.Component) string {
	b, _ := json.Marshal(struct {
		Namespace, Version string
		Values             map[string]any
		Objects            any
	}{c.Namespace, c.Version, c.Values, c.Objects})
	return string(b)
}

// Status implements backend.Backend.
func (m *Memory) Status(_ context.Context, t backend.Target, c backend.Component) (backend.Status, error) {
	if m.Unreachable[t.ClusterID] {
		return backend.Status{State: dag.Unknown, Reason: errUnreachable.Error()}, errUnreachable
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	it, ok := m.items[key(t, c)]
	switch {
	case !ok:
		return backend.Status{State: dag.Absent}, nil
	case it.deleting:
		return backend.Status{State: dag.Progressing, Reason: "deleting"}, nil
	case it.state != dag.Ready:
		return backend.Status{State: it.state}, nil
	case it.spec != spec(c):
		return backend.Status{State: dag.OutOfDate}, nil
	default:
		return backend.Status{State: dag.Ready}, nil
	}
}

// Create implements backend.Backend: an apply, so creating what exists
// updates it.
func (m *Memory) Create(ctx context.Context, t backend.Target, c backend.Component) error {
	return m.apply(t, c)
}

// Update implements backend.Backend.
func (m *Memory) Update(ctx context.Context, t backend.Target, c backend.Component) error {
	return m.apply(t, c)
}

func (m *Memory) apply(t backend.Target, c backend.Component) error {
	if m.Unreachable[t.ClusterID] {
		return errUnreachable
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	s := spec(c)
	if it, ok := m.items[key(t, c)]; ok && it.spec == s && !it.deleting && it.state != dag.Failed {
		return nil // the same spec, settled or settling: nothing to do
	}
	m.items[key(t, c)] = &item{spec: s, state: dag.Progressing}
	return nil
}

// Delete implements backend.Backend.
func (m *Memory) Delete(_ context.Context, t backend.Target, c backend.Component) error {
	if m.Unreachable[t.ClusterID] {
		return errUnreachable
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if it, ok := m.items[key(t, c)]; ok {
		it.deleting = true
	}
	return nil
}

// Settle finishes everything in progress: applied components become Ready,
// deleted ones go. A Failed one stays Failed until it is applied again.
func (m *Memory) Settle(context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for k, it := range m.items {
		if it.deleting {
			delete(m.items, k)
			continue
		}
		if it.state != dag.Failed {
			it.state = dag.Ready
		}
	}
	return nil
}

// Fail marks a component Failed, as an engine reports a release that did
// not come: for the walk loop's tests.
func (m *Memory) Fail(t backend.Target, c backend.Component) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if it, ok := m.items[key(t, c)]; ok {
		it.state = dag.Failed
	}
}

var _ backend.Backend = (*Memory)(nil)
