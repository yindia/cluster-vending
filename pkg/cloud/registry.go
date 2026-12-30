package cloud

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// Deps are what a provider is built with. It is empty on purpose: the
// providers are not wired into the controllers yet. Later steps of PROP-09
// add what their constructors need, and only that: the management cluster's
// client, the store's inventory and the platform freeze (step D, for the
// toolkit), and the SDK client factories the AWS provider takes today from
// reconcile.Deps' AWS* fields (steps D to I).
type Deps struct{}

// Constructor builds a provider.
type Constructor func(Deps) (Provider, error)

// ErrUnknownProvider is the error of a name no provider is registered as.
var ErrUnknownProvider = errors.New("unknown provider")

// Registry is the providers the platform knows, by name. Providers
// register themselves in the controller's setup, before any lookup; this
// package does no I/O. It is not safe to Register while another goroutine
// looks up.
type Registry struct {
	builds map[Name]Constructor
}

// NewRegistry is a registry with no providers.
func NewRegistry() *Registry { return &Registry{builds: map[Name]Constructor{}} }

// Register adds the provider name; a name registered twice, an empty name
// or one with spaces, and a nil constructor are errors.
func (r *Registry) Register(name Name, build Constructor) error {
	switch {
	case name == "" || strings.ContainsAny(string(name), " \t\n"):
		return fmt.Errorf("provider name %q is not a name", name)
	case build == nil:
		return fmt.Errorf("provider %s: no constructor", name)
	}
	if _, dup := r.builds[name]; dup {
		return fmt.Errorf("provider %s is registered twice", name)
	}
	r.builds[name] = build
	return nil
}

// For is the constructor of the provider name, or an ErrUnknownProvider
// error that names the registered ones.
func (r *Registry) For(name Name) (Constructor, error) {
	build, ok := r.builds[name]
	if !ok {
		known := "none"
		if names := r.Names(); len(names) > 0 {
			s := make([]string, len(names))
			for i, n := range names {
				s[i] = string(n)
			}
			known = strings.Join(s, ", ")
		}
		return nil, fmt.Errorf("%w %q (registered: %s)", ErrUnknownProvider, name, known)
	}
	return build, nil
}

// New builds the provider name with deps. A constructor's error carries
// the provider's name; one that builds no provider, or a provider of
// another name, is an error.
func (r *Registry) New(name Name, deps Deps) (Provider, error) {
	build, err := r.For(name)
	if err != nil {
		return nil, err
	}
	p, err := build(deps)
	switch {
	case err != nil:
		return nil, Wrap(name, "build", err)
	case p == nil:
		return nil, fmt.Errorf("provider %s: the constructor built none", name)
	case p.Name() != name:
		return nil, fmt.Errorf("provider %s: the constructor built provider %s", name, p.Name())
	}
	return p, nil
}

// Names are the registered providers, sorted.
func (r *Registry) Names() []Name { return slices.Sorted(maps.Keys(r.builds)) }
