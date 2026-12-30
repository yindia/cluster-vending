// Package cloud is the contract between the controllers and a cloud
// provider (PROP-09): small capability interfaces, the normalised inputs
// and results they take and return, and a registry of providers. A
// provider implements the capabilities it supports; the controllers ask for
// one with As or Require and decide their phases from the normalised
// results only. The provider applies: each capability converges, observes
// and deletes its own resources.
//
// The package is pure: no cloud SDK, no Crossplane types. Providers live in
// their own packages (pkg/cloud/aws) and register themselves.
package cloud

import (
	"fmt"
	"reflect"
	"slices"
)

// Name is a provider's name: "aws"; later "gcp", "azure", "onprem". It is
// the account's provider block (CloudAccount.spec.aws).
type Name string

// Provider is a cloud. Its capabilities are the interfaces of this package
// it implements, itself or through its parts (Composite): see As.
type Provider interface {
	Name() Name
}

// Composite is a provider assembled from parts, each implementing some
// capabilities. Several capabilities have methods of the same name with
// other signatures (Networks.Converge, Clusters.Converge), so one Go type
// cannot implement them all: a provider that has more than one is a
// Composite.
type Composite interface {
	Provider
	// Parts are the provider's capability implementations; As takes the
	// first that implements what is asked.
	Parts() []any
}

// composed is what Compose returns.
type composed struct {
	name  Name
	parts []any
}

func (c composed) Name() Name   { return c.name }
func (c composed) Parts() []any { return slices.Clone(c.parts) }

// Compose is the provider name made of parts; nil parts are left out.
func Compose(name Name, parts ...any) Composite {
	kept := make([]any, 0, len(parts))
	for _, p := range parts {
		if p != nil {
			kept = append(kept, p)
		}
	}
	return composed{name: name, parts: kept}
}

// As returns the provider's capability T, false when it has none: the
// provider itself when it implements T, else its first part that does.
func As[T any](p Provider) (T, bool) {
	var zero T
	if p == nil {
		return zero, false
	}
	if t, ok := p.(T); ok {
		return t, true
	}
	c, ok := p.(Composite)
	if !ok {
		return zero, false
	}
	for _, part := range c.Parts() {
		if t, ok := part.(T); ok {
			return t, true
		}
	}
	return zero, false
}

// Require is the provider's capability T, or an ErrUnsupported error that
// names the provider, the capability and what needs it (what: "deleting a
// cluster", "component external-dns's cloudResources"). It is how a caller
// refuses early (--check, a definition's Valid condition) what a provider
// cannot do.
func Require[T any](p Provider, what string) (T, error) {
	var zero T
	if p == nil {
		return zero, fmt.Errorf("no provider: %s needs one", what)
	}
	if t, ok := As[T](p); ok {
		return t, nil
	}
	return zero, Wrap(p.Name(), "", fmt.Errorf("%w: no %s capability, which %s needs", ErrUnsupported, capabilityName[T](), what))
}

// capabilityName is T's name as Capabilities reports it.
func capabilityName[T any]() string {
	t := reflect.TypeFor[T]()
	if t.Name() != "" {
		return t.Name()
	}
	return t.String()
}

// The capabilities' names, as Capabilities reports them.
const (
	CapAccounts         = "Accounts"
	CapNetworks         = "Networks"
	CapClusters         = "Clusters"
	CapNodePools        = "NodePools"
	CapWorkloadIdentity = "WorkloadIdentity"
	CapAccess           = "Access"
	CapSweeper          = "Sweeper"
	CapAddonEngines     = "AddonEngines"
)

// capabilities are every capability, in the order they are reported.
var capabilities = []struct {
	name string
	has  func(Provider) bool
}{
	{CapAccounts, has[Accounts]},
	{CapNetworks, has[Networks]},
	{CapClusters, has[Clusters]},
	{CapNodePools, has[NodePools]},
	{CapWorkloadIdentity, has[WorkloadIdentity]},
	{CapAccess, has[Access]},
	{CapSweeper, has[Sweeper]},
	{CapAddonEngines, has[AddonEngines]},
}

func has[T any](p Provider) bool { _, ok := As[T](p); return ok }

// CapabilityNames are every capability's name, in a fixed order.
func CapabilityNames() []string {
	out := make([]string, len(capabilities))
	for i, c := range capabilities {
		out[i] = c.name
	}
	return out
}

// Capabilities are the names of the capabilities p has, in the order of
// CapabilityNames: what --check reports for a provider.
func Capabilities(p Provider) []string {
	var out []string
	for _, c := range capabilities {
		if c.has(p) {
			out = append(out, c.name)
		}
	}
	return out
}
