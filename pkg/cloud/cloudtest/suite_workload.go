package cloudtest

import (
	"context"
	"errors"
	"fmt"
	"reflect"

	"github.com/yindia/cluster-vending/pkg/cloud"
	"github.com/yindia/cluster-vending/pkg/component/backend"
)

var workloadChecks = []check{
	{cloud.CapWorkloadIdentity, "plan is deterministic", func(_ context.Context, p cloud.Provider, h Harness) error {
		w, in := must[cloud.WorkloadIdentity](p), h.Identity(h.Cluster("c").Ref, "dns")
		first, err := w.Plan(in)
		if err != nil {
			return fmt.Errorf("plan: %w", err)
		}
		if first.Name == "" || first.Kind == "" {
			return fmt.Errorf("plan %+v has no name or kind", first)
		}
		again, err := w.Plan(in)
		if err != nil {
			return fmt.Errorf("plan again: %w", err)
		}
		if !reflect.DeepEqual(first, again) {
			return errors.New("two plans of the same input differ")
		}
		return nil
	}},
	{cloud.CapWorkloadIdentity, "invalid input", func(_ context.Context, p cloud.Provider, _ Harness) error {
		_, err := must[cloud.WorkloadIdentity](p).Plan(cloud.IdentityInput{})
		return wantErr(p, "Plan", err, cloud.ErrInvalid)
	}},
	{cloud.CapAccess, "kubeconfig", func(_ context.Context, p cloud.Provider, h Harness) error {
		a := must[cloud.Access](p)
		c, d := h.Cluster("c").Ref, h.Cluster("d").Ref
		ref := a.Kubeconfig(c)
		switch {
		case ref.Name == "" || ref.Key == "":
			return fmt.Errorf("kubeconfig %+v has no name or key", ref)
		case a.Kubeconfig(c) != ref:
			return errors.New("two kubeconfigs of the same cluster differ")
		case a.Kubeconfig(d) == ref:
			return errors.New("two clusters have the same kubeconfig")
		}
		return nil
	}},
	{cloud.CapSweeper, "sweep", func(ctx context.Context, p cloud.Provider, h Harness) error {
		ref := h.Cluster("c").Ref
		return deleted(ctx, p, h, "sweep", func() (cloud.Progress, error) { return must[cloud.Sweeper](p).Sweep(ctx, ref) })
	}},
	{cloud.CapSweeper, "invalid input", func(ctx context.Context, p cloud.Provider, _ Harness) error {
		_, err := must[cloud.Sweeper](p).Sweep(ctx, cloud.ClusterRef{})
		return wantErr(p, "Sweep", err, cloud.ErrInvalid)
	}},
	{cloud.CapAddonEngines, "register", func(_ context.Context, p cloud.Provider, _ Harness) error {
		a := must[cloud.AddonEngines](p)
		// Twice, in two registries: registering keeps no state of its own.
		for i := range 2 {
			if err := a.Register(backend.NewRegistry()); err != nil {
				return fmt.Errorf("register %d: %w", i+1, err)
			}
		}
		return nil
	}},
}
