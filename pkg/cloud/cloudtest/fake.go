// Package cloudtest is the contract every cloud provider must meet, as a
// test suite (Run), and Fake, an in-memory provider that meets it, for the
// controllers' tests.
package cloudtest

import (
	"fmt"
	"reflect"
	"slices"
	"sync"

	"github.com/yindia/cluster-vending/pkg/cloud"
)

// Fake is an in-memory provider. What it converges becomes Ready after
// ReadyAfter more passes (an Observe, or a Converge of the same input:
// node pools have no Observe); a changed input starts over. Delete reports
// Waiting DeleteSteps times, then Done. It is safe for concurrent use.
type Fake struct {
	name        cloud.Name
	readyAfter  int
	deleteSteps int
	catalog     cloud.VersionCatalog
	without     map[string]bool

	mu       sync.Mutex
	accounts map[string]*resource
	networks map[string]*resource
	clusters map[string]*cluster
	pools    map[string]*resource
	sweeps   map[string]*resource
	missing  map[string][]string
	faults   map[string]error
	imports  imports
}

// resource is one thing the fake converged.
type resource struct {
	spec     any // the input last converged
	passes   int // passes since spec changed
	deleting bool
	left     int // Waiting reports left once deleting
}

func (r *resource) ready(after int) bool { return !r.deleting && r.passes >= after }

type imports struct {
	networks map[string]cloud.ImportedNetwork
	clusters map[string]cloud.ImportedCluster
}

// Option configures a Fake.
type Option func(*Fake)

// WithName names the fake provider (default "fake").
func WithName(n cloud.Name) Option { return func(f *Fake) { f.name = n } }

// WithReadyAfter is how many passes after a Converge a resource takes to
// be Ready (default 1; 0 is Ready at once).
func WithReadyAfter(n int) Option { return func(f *Fake) { f.readyAfter = max(n, 0) } }

// WithDeleteSteps is how many times Delete reports Waiting before Done
// (default 1).
func WithDeleteSteps(n int) Option { return func(f *Fake) { f.deleteSteps = max(n, 0) } }

// WithVersions is the version catalog of every region (default 1.32,
// 1.31, 1.30; default 1.32).
func WithVersions(c cloud.VersionCatalog) Option {
	return func(f *Fake) {
		f.catalog = cloud.VersionCatalog{Versions: slices.Clone(c.Versions), Default: c.Default}
	}
}

// Without leaves the named capabilities (cloud.CapSweeper, ...) out. An
// unknown name panics: it is a mistake in the test.
func Without(capabilities ...string) Option {
	return func(f *Fake) {
		for _, c := range capabilities {
			if !slices.Contains(cloud.CapabilityNames(), c) {
				panic(fmt.Sprintf("cloudtest: no capability %q", c))
			}
			f.without[c] = true
		}
	}
}

// NewFake is a fake provider over an empty world.
func NewFake(opts ...Option) *Fake {
	f := &Fake{
		name:        "fake",
		readyAfter:  1,
		deleteSteps: 1,
		catalog:     cloud.VersionCatalog{Versions: []string{"1.32", "1.31", "1.30"}, Default: "1.32"},
		without:     map[string]bool{},
		accounts:    map[string]*resource{},
		networks:    map[string]*resource{},
		clusters:    map[string]*cluster{},
		pools:       map[string]*resource{},
		sweeps:      map[string]*resource{},
		missing:     map[string][]string{},
		faults:      map[string]error{},
		imports:     imports{networks: map[string]cloud.ImportedNetwork{}, clusters: map[string]cloud.ImportedCluster{}},
	}
	for _, o := range opts {
		o(f)
	}
	return f
}

// Name implements cloud.Provider.
func (f *Fake) Name() cloud.Name { return f.name }

// Parts implements cloud.Composite: one part per capability not left out.
func (f *Fake) Parts() []any {
	all := map[string]any{
		cloud.CapAccounts:         fakeAccounts{f},
		cloud.CapNetworks:         fakeNetworks{f},
		cloud.CapClusters:         fakeClusters{f},
		cloud.CapNodePools:        fakePools{f},
		cloud.CapWorkloadIdentity: fakeIdentity{f},
		cloud.CapAccess:           fakeAccess{f},
		cloud.CapSweeper:          fakeSweeper{f},
		cloud.CapAddonEngines:     fakeAddons{f},
	}
	var out []any
	for _, c := range cloud.CapabilityNames() {
		if !f.without[c] {
			out = append(out, all[c])
		}
	}
	return out
}

// SetError makes every call of the capability fail with err (as the
// provider's error) until it is set to nil.
func (f *Fake) SetError(capability string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err == nil {
		delete(f.faults, capability)
		return
	}
	f.faults[capability] = err
}

// SetMissing makes Accounts.Check of the account report perms missing.
func (f *Fake) SetMissing(accountID string, perms ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.missing[accountID] = slices.Clone(perms)
}

// SeedNetwork puts a network in the cloud for Networks.Discover to find.
func (f *Fake) SeedNetwork(n cloud.ImportedNetwork) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.imports.networks[n.Ref.ID] = n
}

// SeedCluster puts a cluster in the cloud for Clusters.Discover to find.
func (f *Fake) SeedCluster(c cloud.ImportedCluster) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.imports.clusters[c.Ref.ID] = c
}

// begin locks the fake for a call of capability op; it is the call's error
// when the input is invalid or the capability is set to fail. The caller
// unlocks.
func (f *Fake) begin(capability, op string, valid error) error {
	f.mu.Lock()
	if err := f.faults[capability]; err != nil {
		return cloud.Wrap(f.name, op, err)
	}
	return cloud.Wrap(f.name, op, valid)
}

// apply records spec as what r should be and counts a pass: a changed
// spec starts over. It does nothing to what is being deleted.
func (r *resource) apply(spec any) {
	switch {
	case r.deleting:
	case !reflect.DeepEqual(r.spec, spec):
		r.spec, r.passes = spec, 0
	default:
		r.passes++
	}
}

// converge applies spec to key's resource in m, a new one if none.
func converge(m map[string]*resource, key string, spec any) *resource {
	r, ok := m[key]
	if !ok {
		r = &resource{spec: spec}
		m[key] = r
		return r
	}
	r.apply(spec)
	return r
}

// remove deletes key from m in stages; what is not there is Done.
func (f *Fake) remove(m map[string]*resource, key, waiting string) cloud.Progress {
	r, ok := m[key]
	if !ok {
		return cloud.Progress{Done: true}
	}
	return f.stage(r, func() { delete(m, key) }, waiting)
}

// stage is one Delete call on r: Waiting until its steps are spent, then
// gone (drop) and Done.
func (f *Fake) stage(r *resource, drop func(), waiting string) cloud.Progress {
	if !r.deleting {
		r.deleting, r.left = true, f.deleteSteps
	}
	if r.left == 0 {
		drop()
		return cloud.Progress{Done: true}
	}
	r.left--
	return cloud.Progress{Waiting: waiting}
}

func notFound(what string) error { return fmt.Errorf("%w: %s", cloud.ErrNotFound, what) }

// reason is why a resource that is not Ready is not.
func reason(r *resource) string {
	if r.deleting {
		return "deleting"
	}
	return "converging"
}
