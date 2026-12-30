package cloudtest

import (
	"context"
	"maps"

	"github.com/yindia/cluster-vending/pkg/cloud"
)

type fakeNetworks struct{ f *Fake }

func networkKey(r cloud.NetworkRef) string { return r.Account + "/" + r.String() }

func (f *Fake) networkResult(ref cloud.NetworkRef, r *resource) cloud.NetworkResult {
	if !r.ready(f.readyAfter) {
		return cloud.NetworkResult{Reason: reason(r)}
	}
	return cloud.NetworkResult{Ready: true, CloudID: "net-" + ref.ID, Outputs: map[string]string{"network": ref.ID}}
}

// Converge implements cloud.Networks.
func (p fakeNetworks) Converge(_ context.Context, n cloud.NetworkInput) (cloud.NetworkResult, error) {
	f := p.f
	err := f.begin(cloud.CapNetworks, "networks converge", n.Valid())
	defer f.mu.Unlock()
	if err != nil {
		return cloud.NetworkResult{}, err
	}
	r := converge(f.networks, networkKey(n.Ref), n.Spec)
	return f.networkResult(n.Ref, r), nil
}

// Observe implements cloud.Networks.
func (p fakeNetworks) Observe(_ context.Context, n cloud.NetworkRef) (cloud.NetworkResult, error) {
	f := p.f
	err := f.begin(cloud.CapNetworks, "networks observe", n.Valid())
	defer f.mu.Unlock()
	if err != nil {
		return cloud.NetworkResult{}, err
	}
	r, ok := f.networks[networkKey(n)]
	if !ok {
		return cloud.NetworkResult{}, cloud.Wrap(f.name, "networks observe", notFound("network "+n.String()))
	}
	r.passes++
	return f.networkResult(n, r), nil
}

// Discover implements cloud.Networks: what SeedNetwork put there.
func (p fakeNetworks) Discover(_ context.Context, a cloud.Account, ref cloud.ImportRef) (cloud.ImportedNetwork, error) {
	f := p.f
	valid := a.Valid()
	if valid == nil {
		valid = ref.Valid()
	}
	err := f.begin(cloud.CapNetworks, "networks discover", valid)
	defer f.mu.Unlock()
	if err != nil {
		return cloud.ImportedNetwork{}, err
	}
	n, ok := f.imports.networks[ref.ID]
	if !ok {
		return cloud.ImportedNetwork{}, cloud.Wrap(f.name, "networks discover", notFound("network "+ref.ID))
	}
	n.Outputs = maps.Clone(n.Outputs)
	return n, nil
}

// Delete implements cloud.Networks.
func (p fakeNetworks) Delete(_ context.Context, n cloud.NetworkRef) (cloud.Progress, error) {
	f := p.f
	err := f.begin(cloud.CapNetworks, "networks delete", n.Valid())
	defer f.mu.Unlock()
	if err != nil {
		return cloud.Progress{}, err
	}
	return f.remove(f.networks, networkKey(n), "subnets"), nil
}
