package walk

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/yindia/cluster-vending/pkg/component/backend"
	"github.com/yindia/cluster-vending/pkg/dag"
)

// node is one component of the pass with what acting on it needs.
type node struct {
	name    string
	comp    backend.Component
	backend backend.Backend
	key     string
	removed bool
}

// pass is one Run's working state.
type pass struct {
	in       Input
	nodes    map[string]*node
	order    map[string]int // index in the graph's topological order
	below    map[string]map[string]bool
	statuses map[string]backend.Status
	retries  map[string]backend.Retry
}

// resolve checks the input and finds every component's backend and key.
// It refuses what would make the walk unsafe: a component the graph does
// not have, one it has but that is neither desired nor removed (its status
// would never be read), and a desired component requiring a removed one
// (the catalog checks refuse that edit, so seeing it here is a bug).
func resolve(f *backend.Factory, in Input) (*pass, error) {
	if in.Graph == nil {
		return nil, errors.New("no graph")
	}
	p := &pass{in: in, nodes: map[string]*node{}, order: map[string]int{}, below: map[string]map[string]bool{}}
	for i, name := range in.Graph.Order() {
		p.order[name] = i
	}
	if err := p.add(f, in.Desired, false); err != nil {
		return nil, err
	}
	if err := p.add(f, in.Removed, true); err != nil {
		return nil, err
	}
	for _, name := range in.Graph.Order() {
		if p.owned(name) && p.nodes[name] == nil {
			return nil, fmt.Errorf("%s is in the graph but neither desired nor removed", name)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(in.External)) {
		if !in.Graph.External(name) {
			return nil, fmt.Errorf("%s is not an external node of the graph", name)
		}
	}
	for _, name := range in.Graph.Order() {
		if n := p.nodes[name]; n != nil && !n.removed {
			for _, b := range slices.Sorted(maps.Keys(p.closure(name))) {
				if m := p.nodes[b]; m != nil && m.removed {
					return nil, fmt.Errorf("%s requires %s, which is being removed", name, b)
				}
			}
		}
	}
	p.retries = p.carried()
	return p, nil
}

func (p *pass) add(f *backend.Factory, comps map[string]backend.Component, removed bool) error {
	for _, name := range slices.Sorted(maps.Keys(comps)) {
		c := comps[name]
		switch {
		case p.nodes[name] != nil:
			return fmt.Errorf("%s is both desired and removed", name)
		case !p.in.Graph.Has(name):
			return fmt.Errorf("%s is not in the graph", name)
		case !p.owned(name):
			return fmt.Errorf("%s is not a component: the graph has it as a bundle or external node", name)
		case c.Name != name:
			return fmt.Errorf("%s: the component is named %q", name, c.Name)
		}
		b, err := f.For(c.Kind)
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		key, err := Key(c)
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		p.nodes[name] = &node{name: name, comp: c, backend: b, key: key, removed: removed}
	}
	return nil
}

func (p *pass) owned(name string) bool { return !p.in.Graph.Bundle(name) && !p.in.Graph.External(name) }

// closure is every node name requires, directly or through others.
func (p *pass) closure(name string) map[string]bool {
	if set, ok := p.below[name]; ok {
		return set
	}
	set := map[string]bool{}
	for _, r := range p.in.Graph.Requires(name) {
		set[r] = true
		maps.Copy(set, p.closure(r))
	}
	p.below[name] = set
	return set
}

// carried are the previous retries still about something: a node still in
// the cluster, with the same spec. A new spec starts over, so a node that
// gave up is acted on again once its definition changes.
func (p *pass) carried() map[string]backend.Retry {
	out := map[string]backend.Retry{}
	for name, r := range p.in.Retries {
		if n := p.nodes[name]; n != nil && r.Key == n.key {
			out[name] = r
		}
	}
	return out
}

// Key is a stable digest of a component's desired spec: what a Retry is
// about. JSON writes map keys sorted, so equal specs have equal keys.
func Key(c backend.Component) (string, error) {
	b, err := json.Marshal(struct {
		Name      string
		Kind      backend.Kind
		Namespace string
		Version   string
		Values    map[string]any
		Objects   []*unstructured.Unstructured
	}{c.Name, c.Kind, c.Namespace, c.Version, c.Values, c.Objects})
	if err != nil {
		return "", fmt.Errorf("digest of the spec: %w", err)
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}

// report is the statuses for the owner: every component's as observed, and
// every external node's as given.
func (p *pass) report() map[string]backend.Status {
	out := maps.Clone(p.statuses)
	for _, name := range p.in.Graph.Order() {
		if p.in.Graph.External(name) {
			out[name] = backend.Status{State: p.in.External[name]}
		}
	}
	return out
}

// state is name's observed state: a component's status, an external
// node's given state.
func (p *pass) state(name string) dag.State {
	if p.in.Graph.External(name) {
		return p.in.External[name]
	}
	return p.statuses[name].State
}
