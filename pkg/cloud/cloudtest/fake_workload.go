package cloudtest

import (
	"context"
	"errors"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/yindia/cluster-vending/pkg/cloud"
	"github.com/yindia/cluster-vending/pkg/component/backend"
	"github.com/yindia/cluster-vending/pkg/component/backend/backendtest"
)

// AddonEngine is the engine of backend.KindAddon the fake registers: a
// backendtest.Memory.
const AddonEngine backend.Engine = "cloudtest"

type (
	fakeIdentity struct{ f *Fake }
	fakeAccess   struct{ f *Fake }
	fakeSweeper  struct{ f *Fake }
	fakeAddons   struct{ f *Fake }
)

// Plan implements cloud.WorkloadIdentity: one fake role object.
func (p fakeIdentity) Plan(in cloud.IdentityInput) (backend.Component, error) {
	f := p.f
	err := f.begin(cloud.CapWorkloadIdentity, "workload identity plan", in.Valid())
	f.mu.Unlock()
	if err != nil {
		return backend.Component{}, err
	}
	role := &unstructured.Unstructured{}
	role.SetAPIVersion("cloudtest.fake/v1")
	role.SetKind("Role")
	role.SetNamespace(in.Cluster.TenantID)
	role.SetName(in.Cluster.ID + "-" + in.Component)
	return backend.Component{Name: in.Component + "-identity", Kind: backend.KindCrossplane, Objects: []*unstructured.Unstructured{role}}, nil
}

// Kubeconfig implements cloud.Access.
func (fakeAccess) Kubeconfig(c cloud.ClusterRef) cloud.SecretRef {
	return cloud.SecretRef{Namespace: c.TenantID, Name: c.ID + "-kubeconfig", Key: "kubeconfig"}
}

// Sweep implements cloud.Sweeper: DeleteSteps Waiting, then Done; Done
// every time after.
func (p fakeSweeper) Sweep(_ context.Context, c cloud.ClusterRef) (cloud.Progress, error) {
	f := p.f
	err := f.begin(cloud.CapSweeper, "sweep", c.Valid())
	defer f.mu.Unlock()
	if err != nil {
		return cloud.Progress{}, err
	}
	key := clusterKey(c)
	r, ok := f.sweeps[key]
	if !ok {
		r = &resource{}
		f.sweeps[key] = r
	}
	if r.deleting && r.left == 0 {
		return cloud.Progress{Done: true}, nil
	}
	return f.stage(r, func() {}, "leftovers"), nil
}

// Register implements cloud.AddonEngines: AddonEngine, a fresh
// backendtest.Memory per build.
func (p fakeAddons) Register(r *backend.Registry) error {
	f := p.f
	err := f.begin(cloud.CapAddonEngines, "addon engines register", nil)
	f.mu.Unlock()
	if err != nil {
		return err
	}
	if r == nil {
		return cloud.Wrap(f.name, "addon engines register", errors.New("no registry"))
	}
	return cloud.Wrap(f.name, "addon engines register", r.Register(backend.KindAddon, AddonEngine,
		func(backend.Deps) (backend.Backend, error) { return backendtest.NewMemory(), nil }))
}
