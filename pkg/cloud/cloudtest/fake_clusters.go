package cloudtest

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/yindia/cluster-vending/pkg/cloud"
)

type fakeClusters struct{ f *Fake }

// cluster is a converged cluster: its resource and the version it runs.
type cluster struct {
	resource
	want    string // the version it should run
	running string // the version it runs; empty until first Ready
}

func clusterKey(r cloud.ClusterRef) string { return r.Account + "/" + r.String() }

// clusterResult is the cluster as observed. A cluster that has been Ready
// serves through an upgrade or an update, until it is deleted.
func (f *Fake) clusterResult(c *cluster) cloud.ClusterResult {
	if c.ready(f.readyAfter) {
		c.running = c.want
		return cloud.ClusterResult{Serving: true, Ready: true, Version: c.running}
	}
	out := cloud.ClusterResult{Serving: c.running != "", Version: c.running, Reason: reason(&c.resource)}
	if c.running != "" && c.running != c.want && !c.deleting {
		out.Upgrading, out.Reason = true, "upgrading to "+c.want
	}
	if c.deleting {
		out.Serving = false
	}
	return out
}

// Converge implements cloud.Clusters. A version the catalog does not
// offer is ErrInvalid.
func (p fakeClusters) Converge(_ context.Context, in cloud.ClusterInput) (cloud.ClusterResult, error) {
	f := p.f
	err := f.begin(cloud.CapClusters, "clusters converge", in.Valid())
	defer f.mu.Unlock()
	if err != nil {
		return cloud.ClusterResult{}, err
	}
	if in.Version == "" {
		in.Version = f.catalog.Default
	}
	if !slices.Contains(f.catalog.Versions, in.Version) {
		return cloud.ClusterResult{}, cloud.Wrap(f.name, "clusters converge",
			fmt.Errorf("%w: version %s is not offered (offered: %s)", cloud.ErrInvalid, in.Version, strings.Join(f.catalog.Versions, ", ")))
	}
	key := clusterKey(in.Ref)
	c, ok := f.clusters[key]
	if !ok {
		c = &cluster{resource: resource{spec: in}}
		f.clusters[key] = c
	} else {
		c.apply(in)
	}
	if !c.deleting {
		c.want = in.Version
	}
	return f.clusterResult(c), nil
}

// Observe implements cloud.Clusters.
func (p fakeClusters) Observe(_ context.Context, ref cloud.ClusterRef) (cloud.ClusterResult, error) {
	f := p.f
	err := f.begin(cloud.CapClusters, "clusters observe", ref.Valid())
	defer f.mu.Unlock()
	if err != nil {
		return cloud.ClusterResult{}, err
	}
	c, ok := f.clusters[clusterKey(ref)]
	if !ok {
		return cloud.ClusterResult{}, cloud.Wrap(f.name, "clusters observe", notFound("cluster "+ref.String()))
	}
	c.passes++
	return f.clusterResult(c), nil
}

// Discover implements cloud.Clusters: what SeedCluster put there.
func (p fakeClusters) Discover(_ context.Context, a cloud.Account, ref cloud.ImportRef) (cloud.ImportedCluster, error) {
	f := p.f
	valid := a.Valid()
	if valid == nil {
		valid = ref.Valid()
	}
	err := f.begin(cloud.CapClusters, "clusters discover", valid)
	defer f.mu.Unlock()
	if err != nil {
		return cloud.ImportedCluster{}, err
	}
	c, ok := f.imports.clusters[ref.ID]
	if !ok {
		return cloud.ImportedCluster{}, cloud.Wrap(f.name, "clusters discover", notFound("cluster "+ref.ID))
	}
	return c, nil
}

// Versions implements cloud.Clusters: the same catalog in every region.
func (p fakeClusters) Versions(_ context.Context, a cloud.Account, _ string) (cloud.VersionCatalog, error) {
	f := p.f
	err := f.begin(cloud.CapClusters, "clusters versions", a.Valid())
	defer f.mu.Unlock()
	if err != nil {
		return cloud.VersionCatalog{}, err
	}
	return cloud.VersionCatalog{Versions: slices.Clone(f.catalog.Versions), Default: f.catalog.Default}, nil
}

// Delete implements cloud.Clusters; the cluster's pools go with it.
func (p fakeClusters) Delete(_ context.Context, ref cloud.ClusterRef) (cloud.Progress, error) {
	f := p.f
	err := f.begin(cloud.CapClusters, "clusters delete", ref.Valid())
	defer f.mu.Unlock()
	if err != nil {
		return cloud.Progress{}, err
	}
	key := clusterKey(ref)
	c, ok := f.clusters[key]
	if !ok {
		return cloud.Progress{Done: true}, nil
	}
	return f.stage(&c.resource, func() {
		delete(f.clusters, key)
		for k := range f.pools {
			if strings.HasPrefix(k, key+"/") {
				delete(f.pools, k)
			}
		}
	}, "control plane"), nil
}
