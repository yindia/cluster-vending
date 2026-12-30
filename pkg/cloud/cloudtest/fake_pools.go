package cloudtest

import (
	"context"

	"github.com/yindia/cluster-vending/pkg/cloud"
)

type fakePools struct{ f *Fake }

func poolKey(c cloud.ClusterRef, name string) string { return clusterKey(c) + "/" + name }

// convergePool converges a pool of c. When the fake has clusters, the
// cluster must exist: a pool of an unknown one is ErrNotFound.
func (f *Fake) convergePool(c cloud.ClusterRef, name string, spec any, op string, valid error) (cloud.PoolResult, error) {
	if valid == nil {
		valid = c.Valid()
	}
	err := f.begin(cloud.CapNodePools, op, valid)
	defer f.mu.Unlock()
	if err != nil {
		return cloud.PoolResult{}, err
	}
	if _, ok := f.clusters[clusterKey(c)]; !ok && !f.without[cloud.CapClusters] {
		return cloud.PoolResult{}, cloud.Wrap(f.name, op, notFound("cluster "+c.String()))
	}
	r := converge(f.pools, poolKey(c, name), spec)
	if !r.ready(f.readyAfter) {
		return cloud.PoolResult{Reason: reason(r)}, nil
	}
	return cloud.PoolResult{Ready: true}, nil
}

// ConvergeSystem implements cloud.NodePools.
func (p fakePools) ConvergeSystem(_ context.Context, c cloud.ClusterRef, in cloud.SystemPoolInput) (cloud.PoolResult, error) {
	return p.f.convergePool(c, in.Name, in, "node pools converge system", in.Valid())
}

// ConvergePlatform implements cloud.NodePools.
func (p fakePools) ConvergePlatform(_ context.Context, c cloud.ClusterRef, in cloud.PlatformPoolInput) (cloud.PoolResult, error) {
	return p.f.convergePool(c, in.Name, in, "node pools converge platform", in.Valid())
}

// Delete implements cloud.NodePools.
func (p fakePools) Delete(_ context.Context, c cloud.ClusterRef, pool cloud.PoolRef) (cloud.Progress, error) {
	f := p.f
	valid := c.Valid()
	if valid == nil {
		valid = pool.Valid()
	}
	err := f.begin(cloud.CapNodePools, "node pools delete", valid)
	defer f.mu.Unlock()
	if err != nil {
		return cloud.Progress{}, err
	}
	return f.remove(f.pools, poolKey(c, pool.Name), "nodes"), nil
}
