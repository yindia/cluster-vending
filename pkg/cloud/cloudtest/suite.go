package cloudtest

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/yindia/cluster-vending/pkg/cloud"
)

// The contract, for each capability a provider has (cloud.Capabilities):
//
//   - The provider has a name, and every error it returns carries it
//     (cloud.ProviderOf).
//   - Input without its identifiers is refused with cloud.ErrInvalid.
//   - Converge reaches Ready within Harness.Passes passes (Observe, or
//     Converge again for what has no Observe); converging what is Ready
//     with the same input keeps it Ready.
//   - Observe of what does not exist is cloud.ErrNotFound.
//   - Delete reaches Done within Harness.Passes calls; Delete again is
//     Done, and so is Delete of what never existed, at once.
//   - A cluster's result is consistent: Ready implies Serving and not
//     Upgrading; a Ready cluster runs the version asked for, or the
//     catalog's default; an upgrade never stops it serving.
//   - Converges of different networks may run at the same time.
//   - WorkloadIdentity.Plan and Access.Kubeconfig are deterministic.

// Harness is what a provider's test gives the suite. Only the fields the
// provider's capabilities use are required.
type Harness struct {
	// New is the provider over a fresh, empty world; each check gets one.
	New func() cloud.Provider
	// Settle advances the world between passes, as time would (marks
	// Crossplane objects Ready, removes deleted ones). Nil: passes alone
	// are enough. It may be called from several goroutines at once (the
	// concurrency check).
	Settle func(ctx context.Context, p cloud.Provider) error
	// Passes is how many passes Ready and Done may take (default 20).
	Passes int

	// Account is a valid account (Accounts, Networks, Clusters).
	Account cloud.Account
	// Network is a valid network named id (Networks).
	Network func(id string) cloud.NetworkInput
	// Cluster is a valid cluster named id (Clusters, NodePools,
	// WorkloadIdentity, Access, Sweeper).
	Cluster func(id string) cloud.ClusterInput
	// Upgrade is c at a newer version (optional: without it the upgrade
	// check is skipped).
	Upgrade func(c cloud.ClusterInput) cloud.ClusterInput
	// SystemPool and PlatformPool are valid pools (NodePools).
	SystemPool   cloud.SystemPoolInput
	PlatformPool cloud.PlatformPoolInput
	// Identity is a valid identity of component on cluster c
	// (WorkloadIdentity).
	Identity func(c cloud.ClusterRef, component string) cloud.IdentityInput
	// UnknownImport is an ID the provider's cloud does not have (optional:
	// without it Discover's not-found check is skipped).
	UnknownImport cloud.ImportRef
}

// defaultPasses is Harness.Passes when it is 0.
const defaultPasses = 20

type check struct {
	capability string // empty: every provider
	name       string
	run        func(ctx context.Context, p cloud.Provider, h Harness) error
}

// checks are every check, by capability.
func checks() []check {
	all := []check{{"", "name", checkName}}
	for _, group := range [][]check{accountChecks, networkChecks, clusterChecks, poolChecks, workloadChecks} {
		all = append(all, group...)
	}
	return all
}

// Run runs the checks of the capabilities the provider has as subtests
// of t, each on a fresh provider.
func Run(t *testing.T, h Harness) {
	t.Helper()
	cs, err := h.plan()
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cs {
		t.Run(c.label(), func(t *testing.T) {
			if err := c.run(t.Context(), h.New(), h); err != nil {
				t.Error(err)
			}
		})
	}
}

// Check runs the checks and returns what failed, one "check: problem"
// each; none when the provider meets the contract.
func Check(ctx context.Context, h Harness) []string {
	cs, err := h.plan()
	if err != nil {
		return []string{err.Error()}
	}
	var out []string
	for _, c := range cs {
		if err := c.run(ctx, h.New(), h); err != nil {
			out = append(out, c.label()+": "+err.Error())
		}
	}
	return out
}

func (c check) label() string {
	if c.capability == "" {
		return c.name
	}
	return c.capability + "/" + c.name
}

// plan is the checks for the provider New builds, once the harness has
// what they need.
func (h Harness) plan() ([]check, error) {
	if h.New == nil {
		return nil, errors.New("harness: New is required")
	}
	p := h.New()
	if p == nil {
		return nil, errors.New("harness: New built no provider")
	}
	caps := cloud.Capabilities(p)
	if err := h.valid(caps); err != nil {
		return nil, err
	}
	var out []check
	for _, c := range checks() {
		if c.capability == "" || slices.Contains(caps, c.capability) {
			out = append(out, c)
		}
	}
	return out, nil
}

// valid is an error naming what the harness lacks for caps.
func (h Harness) valid(caps []string) error {
	needs := func(cs ...string) bool {
		return slices.ContainsFunc(cs, func(c string) bool { return slices.Contains(caps, c) })
	}
	var missing []error
	if needs(cloud.CapAccounts, cloud.CapNetworks, cloud.CapClusters) && h.Account.Valid() != nil {
		missing = append(missing, fmt.Errorf("field Account: %w", h.Account.Valid()))
	}
	if needs(cloud.CapNetworks) && h.Network == nil {
		missing = append(missing, errors.New("field Network is required"))
	}
	if needs(cloud.CapClusters, cloud.CapNodePools, cloud.CapWorkloadIdentity, cloud.CapAccess, cloud.CapSweeper) && h.Cluster == nil {
		missing = append(missing, errors.New("field Cluster is required"))
	}
	if needs(cloud.CapNodePools) && (h.SystemPool.Valid() != nil || h.PlatformPool.Valid() != nil) {
		missing = append(missing, errors.New("fields SystemPool and PlatformPool must be valid"))
	}
	if needs(cloud.CapWorkloadIdentity) && h.Identity == nil {
		missing = append(missing, errors.New("field Identity is required"))
	}
	if err := errors.Join(missing...); err != nil {
		return fmt.Errorf("harness for %v: %w", caps, err)
	}
	return nil
}

func (h Harness) passes() int {
	if h.Passes > 0 {
		return h.Passes
	}
	return defaultPasses
}

func checkName(_ context.Context, p cloud.Provider, _ Harness) error {
	if p.Name() == "" {
		return errors.New("the provider has no name")
	}
	return nil
}

// until calls step, settling between calls, until it reports done; an
// error when it fails or is not done within the harness's passes.
func until(ctx context.Context, p cloud.Provider, h Harness, what string, step func() (bool, error)) error {
	for i := range h.passes() {
		done, err := step()
		if err != nil {
			return fmt.Errorf("%s: pass %d: %w", what, i+1, err)
		}
		if done {
			return nil
		}
		if h.Settle != nil {
			if err := h.Settle(ctx, p); err != nil {
				return fmt.Errorf("%s: settle: %w", what, err)
			}
		}
	}
	return fmt.Errorf("%s: not done after %d passes", what, h.passes())
}

// deleted calls del until Done, then once more: it must still be Done.
func deleted(ctx context.Context, p cloud.Provider, h Harness, what string, del func() (cloud.Progress, error)) error {
	if err := until(ctx, p, h, what, func() (bool, error) { pr, err := del(); return pr.Done, err }); err != nil {
		return err
	}
	return doneAtOnce(what+" again", del)
}

// doneAtOnce is an error unless del is Done on its first call.
func doneAtOnce(what string, del func() (cloud.Progress, error)) error {
	pr, err := del()
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	if !pr.Done {
		return fmt.Errorf("%s: Waiting %q, want Done", what, pr.Waiting)
	}
	return nil
}

// wantErr is an error unless err is p's and is want. The error it returns
// quotes err and want but wraps neither: a failed check is not want.
func wantErr(p cloud.Provider, what string, err, want error) error {
	if err == nil {
		return fmt.Errorf("%s: no error, want %s", what, want.Error())
	}
	if name, ok := cloud.ProviderOf(err); !ok || name != p.Name() {
		return fmt.Errorf("%s: error %q does not carry provider %s", what, err.Error(), p.Name())
	}
	if !errors.Is(err, want) {
		return fmt.Errorf("%s: error %q is not %s", what, err.Error(), want.Error())
	}
	return nil
}

// must is p's capability T; the plan only runs a check when p has it.
func must[T any](p cloud.Provider) T {
	t, ok := cloud.As[T](p)
	if !ok {
		panic(fmt.Sprintf("cloudtest: provider %s lost a capability", p.Name()))
	}
	return t
}
