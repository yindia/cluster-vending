package cloud

import (
	"context"

	"github.com/yindia/cluster-vending/pkg/component/backend"
)

// IdentityInput is a component's cloud identity on a cluster (its
// definition's cloudResources).
type IdentityInput struct {
	Cluster ClusterRef
	// Component is the component's name.
	Component string
	// Spec is what the definition asks for (today component.CloudResources),
	// opaque to this package: see DecodeSpec. Step F fills it in.
	Spec any
}

// Valid is an ErrInvalid error unless the component and its cluster are
// identified.
func (in IdentityInput) Valid() error {
	if err := in.Cluster.Valid(); err != nil {
		return err
	}
	if in.Component == "" {
		return invalid("identity", "component is empty")
	}
	return nil
}

// WorkloadIdentity is how a provider gives a component's pods a cloud
// identity (IRSA or Pod Identity on AWS): it renders the component the
// PROP-08 cloud-resources node installs, which the crossplane engine
// applies. Plan is pure and gives the same component for the same input.
type WorkloadIdentity interface {
	Plan(in IdentityInput) (backend.Component, error)
}

// SecretRef is a key of a Secret in the management cluster.
type SecretRef struct{ Namespace, Name, Key string }

// Access is how the platform reaches a workload cluster: the Secret that
// holds its kubeconfig. The Helm and manifests engines need nothing else
// from the provider.
type Access interface {
	Kubeconfig(c ClusterRef) SecretRef
}

// Sweeper removes what the cloud leaves behind once a cluster's own
// objects are gone (network interfaces, load balancers, instance
// profiles). A provider without it has nothing to sweep.
type Sweeper interface {
	Sweep(ctx context.Context, c ClusterRef) (Progress, error)
}

// AddonEngines is a provider's add-on engine (PROP-08 step 5): it
// registers the engines of backend.KindAddon it has; a cluster's walk uses
// its provider's.
type AddonEngines interface {
	Register(r *backend.Registry) error
}
