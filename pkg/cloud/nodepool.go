package cloud

import "context"

// PoolRef identifies a pool of a cluster's nodes.
type PoolRef struct{ Name string }

// Valid is an ErrInvalid error unless the pool is named.
func (r PoolRef) Valid() error {
	if r.Name == "" {
		return invalid("pool", "name is empty")
	}
	return nil
}

// SystemPoolInput is what the cluster's system pool should be: the static
// group the platform's own components run on (the DAG's system-nodes).
type SystemPoolInput struct {
	Name string
	// Size is its number of nodes; 0 is the provider's default.
	Size int
	// Spec is provider-specific (instance types, AMI), opaque to the
	// controllers: see DecodeSpec. Step H fills it in.
	Spec any
}

// Ref is the pool's ref.
func (in SystemPoolInput) Ref() PoolRef { return PoolRef{Name: in.Name} }

// Valid is an ErrInvalid error unless the pool is named with a size.
func (in SystemPoolInput) Valid() error {
	if in.Size < 0 {
		return invalid("system pool", "size is negative")
	}
	return in.Ref().Valid()
}

// PlatformPoolInput is what the cluster's platform pool should be: the
// autoscaled capacity (Karpenter on AWS; the DAG's platform-pool).
type PlatformPoolInput struct {
	Name string
	// Spec is provider-specific, opaque like SystemPoolInput.Spec.
	Spec any
}

// Ref is the pool's ref.
func (in PlatformPoolInput) Ref() PoolRef { return PoolRef{Name: in.Name} }

// Valid is an ErrInvalid error unless the pool is named.
func (in PlatformPoolInput) Valid() error { return in.Ref().Valid() }

// PoolResult is a pool as the provider observed it.
type PoolResult struct {
	Ready  bool
	Reason string
}

// NodePools is a provider's node pools. It has no Observe: Converge
// observes, and is called on every pass.
type NodePools interface {
	ConvergeSystem(ctx context.Context, c ClusterRef, in SystemPoolInput) (PoolResult, error)
	ConvergePlatform(ctx context.Context, c ClusterRef, in PlatformPoolInput) (PoolResult, error)
	// Delete removes the pool, in stages.
	Delete(ctx context.Context, c ClusterRef, pool PoolRef) (Progress, error)
}
