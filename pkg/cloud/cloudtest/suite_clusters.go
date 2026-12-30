package cloudtest

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/yindia/cluster-vending/pkg/cloud"
)

var clusterChecks = []check{
	{cloud.CapClusters, "observe of an unknown cluster", func(ctx context.Context, p cloud.Provider, h Harness) error {
		_, err := must[cloud.Clusters](p).Observe(ctx, h.Cluster("unknown").Ref)
		return wantErr(p, "Observe", err, cloud.ErrNotFound)
	}},
	{cloud.CapClusters, "converge then observe", func(ctx context.Context, p cloud.Provider, h Harness) error {
		_, err := clusterReady(ctx, p, h, h.Cluster("c"))
		return err
	}},
	{cloud.CapClusters, "converge is idempotent", func(ctx context.Context, p cloud.Provider, h Harness) error {
		in := h.Cluster("c")
		if _, err := clusterReady(ctx, p, h, in); err != nil {
			return err
		}
		r, err := must[cloud.Clusters](p).Converge(ctx, in)
		if err != nil {
			return fmt.Errorf("converge again: %w", err)
		}
		if !r.Ready {
			return fmt.Errorf("converging a Ready cluster again with the same input: %+v", r)
		}
		return consistent(r)
	}},
	{cloud.CapClusters, "versions", func(ctx context.Context, p cloud.Provider, h Harness) error {
		_, err := catalog(ctx, p, h)
		return err
	}},
	{cloud.CapClusters, "upgrade", checkUpgrade},
	{cloud.CapClusters, "delete", func(ctx context.Context, p cloud.Provider, h Harness) error {
		c, in := must[cloud.Clusters](p), h.Cluster("c")
		if _, err := clusterReady(ctx, p, h, in); err != nil {
			return err
		}
		if err := deleted(ctx, p, h, "delete", func() (cloud.Progress, error) { return c.Delete(ctx, in.Ref) }); err != nil {
			return err
		}
		_, err := c.Observe(ctx, in.Ref)
		return wantErr(p, "Observe after Delete", err, cloud.ErrNotFound)
	}},
	{cloud.CapClusters, "delete of an unknown cluster", func(ctx context.Context, p cloud.Provider, h Harness) error {
		return doneAtOnce("delete", func() (cloud.Progress, error) { return must[cloud.Clusters](p).Delete(ctx, h.Cluster("unknown").Ref) })
	}},
	{cloud.CapClusters, "invalid input", func(ctx context.Context, p cloud.Provider, h Harness) error {
		c := must[cloud.Clusters](p)
		_, conv := c.Converge(ctx, cloud.ClusterInput{})
		_, obs := c.Observe(ctx, cloud.ClusterRef{})
		_, disc := c.Discover(ctx, h.Account, cloud.ImportRef{})
		_, vers := c.Versions(ctx, cloud.Account{}, "")
		_, del := c.Delete(ctx, cloud.ClusterRef{})
		return errors.Join(wantErr(p, "Converge", conv, cloud.ErrInvalid), wantErr(p, "Observe", obs, cloud.ErrInvalid),
			wantErr(p, "Discover", disc, cloud.ErrInvalid), wantErr(p, "Versions", vers, cloud.ErrInvalid), wantErr(p, "Delete", del, cloud.ErrInvalid))
	}},
	{cloud.CapClusters, "discover of an unknown cluster", func(ctx context.Context, p cloud.Provider, h Harness) error {
		if h.UnknownImport.ID == "" {
			return nil
		}
		_, err := must[cloud.Clusters](p).Discover(ctx, h.Account, h.UnknownImport)
		return wantErr(p, "Discover", err, cloud.ErrNotFound)
	}},
}

// consistent is an error unless Ready implies Serving and not Upgrading.
func consistent(r cloud.ClusterResult) error {
	if r.Ready && (!r.Serving || r.Upgrading) {
		return fmt.Errorf("result %+v is Ready but not Serving, or Upgrading", r)
	}
	return nil
}

// catalog is the provider's versions in the harness's account: some, its
// default one of them.
func catalog(ctx context.Context, p cloud.Provider, h Harness) (cloud.VersionCatalog, error) {
	vc, err := must[cloud.Clusters](p).Versions(ctx, h.Account, h.Account.Region)
	if err != nil {
		return vc, fmt.Errorf("versions: %w", err)
	}
	if len(vc.Versions) == 0 || !slices.Contains(vc.Versions, vc.Default) {
		return vc, fmt.Errorf("catalog %+v: no versions, or the default is not one", vc)
	}
	return vc, nil
}

// clusterReady converges in and observes it until Ready; every result is
// consistent, and the Ready one runs the version asked for.
func clusterReady(ctx context.Context, p cloud.Provider, h Harness, in cloud.ClusterInput) (cloud.ClusterResult, error) {
	c := must[cloud.Clusters](p)
	var last cloud.ClusterResult
	r, err := c.Converge(ctx, in)
	if err != nil {
		return r, fmt.Errorf("converge %s: %w", in.Ref, err)
	}
	if err := consistent(r); err != nil {
		return r, err
	}
	err = until(ctx, p, h, "observe "+in.Ref.String(), func() (bool, error) {
		var err error
		if last, err = c.Observe(ctx, in.Ref); err != nil {
			return false, err
		}
		return last.Ready, consistent(last)
	})
	if err != nil {
		return last, err
	}
	want := in.Version
	if want == "" {
		vc, err := catalog(ctx, p, h)
		if err != nil {
			return last, err
		}
		want = vc.Default
	}
	if last.Version != want {
		return last, fmt.Errorf("Ready cluster runs %q, want %q", last.Version, want)
	}
	return last, nil
}

// checkUpgrade: a Ready cluster converged at a newer version serves
// throughout, and is Ready at it.
func checkUpgrade(ctx context.Context, p cloud.Provider, h Harness) error {
	if h.Upgrade == nil {
		return nil
	}
	in := h.Cluster("c")
	if _, err := clusterReady(ctx, p, h, in); err != nil {
		return err
	}
	up := h.Upgrade(in)
	c := must[cloud.Clusters](p)
	serving := func(r cloud.ClusterResult) error {
		if !r.Serving {
			return fmt.Errorf("upgrading cluster stopped serving: %+v", r)
		}
		return consistent(r)
	}
	r, err := c.Converge(ctx, up)
	if err != nil {
		return fmt.Errorf("converge the upgrade: %w", err)
	}
	if err := serving(r); err != nil {
		return err
	}
	return until(ctx, p, h, "observe the upgrade", func() (bool, error) {
		r, err := c.Observe(ctx, up.Ref)
		if err != nil {
			return false, err
		}
		if err := serving(r); err != nil {
			return false, err
		}
		return r.Ready && r.Version == up.Version, nil
	})
}

var poolChecks = []check{
	{cloud.CapNodePools, "converge system is idempotent", func(ctx context.Context, p cloud.Provider, h Harness) error {
		n, ref, err := poolCluster(ctx, p, h)
		if err != nil {
			return err
		}
		return convergedTwice(ctx, p, h, "system pool", func() (bool, error) { r, err := n.ConvergeSystem(ctx, ref, h.SystemPool); return r.Ready, err })
	}},
	{cloud.CapNodePools, "converge platform is idempotent", func(ctx context.Context, p cloud.Provider, h Harness) error {
		n, ref, err := poolCluster(ctx, p, h)
		if err != nil {
			return err
		}
		return convergedTwice(ctx, p, h, "platform pool", func() (bool, error) { r, err := n.ConvergePlatform(ctx, ref, h.PlatformPool); return r.Ready, err })
	}},
	{cloud.CapNodePools, "delete", func(ctx context.Context, p cloud.Provider, h Harness) error {
		n, ref, err := poolCluster(ctx, p, h)
		if err != nil {
			return err
		}
		if err := until(ctx, p, h, "converge", func() (bool, error) { r, err := n.ConvergeSystem(ctx, ref, h.SystemPool); return r.Ready, err }); err != nil {
			return err
		}
		return deleted(ctx, p, h, "delete", func() (cloud.Progress, error) { return n.Delete(ctx, ref, h.SystemPool.Ref()) })
	}},
	{cloud.CapNodePools, "delete of an unknown pool", func(ctx context.Context, p cloud.Provider, h Harness) error {
		n, ref, err := poolCluster(ctx, p, h)
		if err != nil {
			return err
		}
		return doneAtOnce("delete", func() (cloud.Progress, error) { return n.Delete(ctx, ref, h.PlatformPool.Ref()) })
	}},
	{cloud.CapNodePools, "invalid input", func(ctx context.Context, p cloud.Provider, h Harness) error {
		n := must[cloud.NodePools](p)
		ref := h.Cluster("c").Ref
		_, sys := n.ConvergeSystem(ctx, ref, cloud.SystemPoolInput{})
		_, plat := n.ConvergePlatform(ctx, ref, cloud.PlatformPoolInput{})
		_, cl := n.ConvergeSystem(ctx, cloud.ClusterRef{}, h.SystemPool)
		_, del := n.Delete(ctx, ref, cloud.PoolRef{})
		return errors.Join(wantErr(p, "ConvergeSystem", sys, cloud.ErrInvalid), wantErr(p, "ConvergePlatform", plat, cloud.ErrInvalid),
			wantErr(p, "ConvergeSystem without a cluster", cl, cloud.ErrInvalid), wantErr(p, "Delete", del, cloud.ErrInvalid))
	}},
}

// poolCluster is the provider's pools and the cluster they are on, made
// Ready first when the provider makes clusters.
func poolCluster(ctx context.Context, p cloud.Provider, h Harness) (cloud.NodePools, cloud.ClusterRef, error) {
	in := h.Cluster("c")
	if _, ok := cloud.As[cloud.Clusters](p); ok {
		if _, err := clusterReady(ctx, p, h, in); err != nil {
			return nil, in.Ref, fmt.Errorf("the pools' cluster: %w", err)
		}
	}
	return must[cloud.NodePools](p), in.Ref, nil
}
