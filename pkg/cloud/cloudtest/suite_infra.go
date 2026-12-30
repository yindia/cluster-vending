package cloudtest

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/yindia/cluster-vending/pkg/cloud"
)

var accountChecks = []check{
	{cloud.CapAccounts, "check", func(ctx context.Context, p cloud.Provider, h Harness) error {
		_, err := must[cloud.Accounts](p).Check(ctx, h.Account)
		return err
	}},
	{cloud.CapAccounts, "converge is idempotent", func(ctx context.Context, p cloud.Provider, h Harness) error {
		a := must[cloud.Accounts](p)
		return convergedTwice(ctx, p, h, "account", func() (bool, error) { r, err := a.Converge(ctx, h.Account); return r.Ready, err })
	}},
	{cloud.CapAccounts, "delete", func(ctx context.Context, p cloud.Provider, h Harness) error {
		a := must[cloud.Accounts](p)
		if err := until(ctx, p, h, "converge", func() (bool, error) { r, err := a.Converge(ctx, h.Account); return r.Ready, err }); err != nil {
			return err
		}
		return deleted(ctx, p, h, "delete", func() (cloud.Progress, error) { return a.Delete(ctx, h.Account) })
	}},
	{cloud.CapAccounts, "delete of an unknown account", func(ctx context.Context, p cloud.Provider, h Harness) error {
		return doneAtOnce("delete", func() (cloud.Progress, error) { return must[cloud.Accounts](p).Delete(ctx, h.Account) })
	}},
	{cloud.CapAccounts, "invalid input", func(ctx context.Context, p cloud.Provider, _ Harness) error {
		a := must[cloud.Accounts](p)
		_, check := a.Check(ctx, cloud.Account{})
		_, conv := a.Converge(ctx, cloud.Account{})
		_, del := a.Delete(ctx, cloud.Account{})
		return errors.Join(wantErr(p, "Check", check, cloud.ErrInvalid), wantErr(p, "Converge", conv, cloud.ErrInvalid), wantErr(p, "Delete", del, cloud.ErrInvalid))
	}},
}

// convergedTwice: converge reaches Ready, and converging again keeps it.
func convergedTwice(ctx context.Context, p cloud.Provider, h Harness, what string, conv func() (bool, error)) error {
	if err := until(ctx, p, h, "converge "+what, conv); err != nil {
		return err
	}
	ready, err := conv()
	if err != nil {
		return fmt.Errorf("converge %s again: %w", what, err)
	}
	if !ready {
		return fmt.Errorf("converging a Ready %s again with the same input: not Ready", what)
	}
	return nil
}

var networkChecks = []check{
	{cloud.CapNetworks, "observe of an unknown network", func(ctx context.Context, p cloud.Provider, h Harness) error {
		_, err := must[cloud.Networks](p).Observe(ctx, h.Network("unknown").Ref)
		return wantErr(p, "Observe", err, cloud.ErrNotFound)
	}},
	{cloud.CapNetworks, "converge then observe", func(ctx context.Context, p cloud.Provider, h Harness) error {
		return networkReady(ctx, p, h, h.Network("n"))
	}},
	{cloud.CapNetworks, "converge is idempotent", func(ctx context.Context, p cloud.Provider, h Harness) error {
		n, in := must[cloud.Networks](p), h.Network("n")
		if err := networkReady(ctx, p, h, in); err != nil {
			return err
		}
		return convergedTwice(ctx, p, h, "network", func() (bool, error) { r, err := n.Converge(ctx, in); return r.Ready, err })
	}},
	{cloud.CapNetworks, "delete", func(ctx context.Context, p cloud.Provider, h Harness) error {
		n, in := must[cloud.Networks](p), h.Network("n")
		if err := networkReady(ctx, p, h, in); err != nil {
			return err
		}
		if err := deleted(ctx, p, h, "delete", func() (cloud.Progress, error) { return n.Delete(ctx, in.Ref) }); err != nil {
			return err
		}
		_, err := n.Observe(ctx, in.Ref)
		return wantErr(p, "Observe after Delete", err, cloud.ErrNotFound)
	}},
	{cloud.CapNetworks, "delete of an unknown network", func(ctx context.Context, p cloud.Provider, h Harness) error {
		return doneAtOnce("delete", func() (cloud.Progress, error) { return must[cloud.Networks](p).Delete(ctx, h.Network("unknown").Ref) })
	}},
	{cloud.CapNetworks, "invalid input", func(ctx context.Context, p cloud.Provider, h Harness) error {
		n := must[cloud.Networks](p)
		_, conv := n.Converge(ctx, cloud.NetworkInput{})
		_, obs := n.Observe(ctx, cloud.NetworkRef{})
		_, disc := n.Discover(ctx, h.Account, cloud.ImportRef{})
		_, del := n.Delete(ctx, cloud.NetworkRef{})
		return errors.Join(wantErr(p, "Converge", conv, cloud.ErrInvalid), wantErr(p, "Observe", obs, cloud.ErrInvalid),
			wantErr(p, "Discover", disc, cloud.ErrInvalid), wantErr(p, "Delete", del, cloud.ErrInvalid))
	}},
	{cloud.CapNetworks, "discover of an unknown network", func(ctx context.Context, p cloud.Provider, h Harness) error {
		if h.UnknownImport.ID == "" {
			return nil
		}
		_, err := must[cloud.Networks](p).Discover(ctx, h.Account, h.UnknownImport)
		return wantErr(p, "Discover", err, cloud.ErrNotFound)
	}},
	{cloud.CapNetworks, "concurrent", func(ctx context.Context, p cloud.Provider, h Harness) error {
		var wg sync.WaitGroup
		errs := make([]error, workers)
		for i := range workers {
			wg.Go(func() { errs[i] = networkReady(ctx, p, h, h.Network(fmt.Sprintf("n%d", i))) })
		}
		wg.Wait()
		return errors.Join(errs...)
	}},
}

// workers is how many networks the concurrency check converges at once.
const workers = 8

// networkReady converges in, then observes it until Ready.
func networkReady(ctx context.Context, p cloud.Provider, h Harness, in cloud.NetworkInput) error {
	n := must[cloud.Networks](p)
	if _, err := n.Converge(ctx, in); err != nil {
		return fmt.Errorf("converge %s: %w", in.Ref, err)
	}
	return until(ctx, p, h, "observe "+in.Ref.String(), func() (bool, error) { r, err := n.Observe(ctx, in.Ref); return r.Ready, err })
}
