package backend

import (
	"context"
	"fmt"

	contract "github.com/yindia/cluster-vending/pkg/component/backend"
	"github.com/yindia/cluster-vending/pkg/dag"
)

// NewFactory is the component factory of this build: the crossplane-helm
// engine for the helm kind, the crossplane engine (Managed) for the
// crossplane kind, and for each kind whose engine is not built yet
// (PROP-08 steps 5 and 6) an Unavailable one under its default engine's
// name, so the factory can be built (contract.NewFactory wants an engine
// for every kind) while only those components are walked.
func NewFactory(deps contract.Deps) (*contract.Factory, error) {
	r := contract.NewRegistry()
	if err := Register(r); err != nil {
		return nil, err
	}
	if err := RegisterManaged(r); err != nil {
		return nil, err
	}
	for _, kind := range contract.Kinds() {
		if kind == contract.KindHelm || kind == contract.KindCrossplane {
			continue
		}
		unavailable := Unavailable{Kind: kind}
		if err := r.Register(kind, contract.DefaultEngines[kind], func(contract.Deps) (contract.Backend, error) {
			return unavailable, nil
		}); err != nil {
			return nil, err
		}
	}
	return contract.NewFactory(r, nil, deps)
}

// Unavailable is the engine of a kind this build has none for: every call
// fails, and Status is Unknown, so the walk never acts on a component of
// that kind, nor on what requires it.
type Unavailable struct{ Kind contract.Kind }

func (u Unavailable) err(c contract.Component) error {
	return fmt.Errorf("component %s: no engine for %s components in this build yet", c.Name, u.Kind)
}

// Status is Unknown, with the error.
func (u Unavailable) Status(_ context.Context, _ contract.Target, c contract.Component) (contract.Status, error) {
	err := u.err(c)
	return contract.Status{State: dag.Unknown, Reason: err.Error()}, err
}

// Create fails.
func (u Unavailable) Create(_ context.Context, _ contract.Target, c contract.Component) error {
	return u.err(c)
}

// Update fails.
func (u Unavailable) Update(_ context.Context, _ contract.Target, c contract.Component) error {
	return u.err(c)
}

// Delete fails.
func (u Unavailable) Delete(_ context.Context, _ contract.Target, c contract.Component) error {
	return u.err(c)
}
