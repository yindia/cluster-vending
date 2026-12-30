package cloudtest

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/yindia/cluster-vending/pkg/cloud"
	"github.com/yindia/cluster-vending/pkg/component/backend"
)

var (
	account = cloud.Account{TenantID: "t", ID: "a"}
	cref    = cloud.ClusterRef{TenantID: "t", ID: "c", Account: "a"}
)

func TestFakeOptions(t *testing.T) {
	f := NewFake(WithName("onprem"), WithVersions(cloud.VersionCatalog{Versions: []string{"1.29"}, Default: "1.29"}),
		Without(cloud.CapNetworks, cloud.CapSweeper))
	if f.Name() != "onprem" {
		t.Errorf("Name = %s", f.Name())
	}
	want := []string{cloud.CapAccounts, cloud.CapClusters, cloud.CapNodePools, cloud.CapWorkloadIdentity, cloud.CapAccess, cloud.CapAddonEngines}
	if got := cloud.Capabilities(f); !slices.Equal(got, want) {
		t.Errorf("Capabilities = %v", got)
	}
	vc, err := part[cloud.Clusters](f).Versions(t.Context(), account, "")
	if err != nil || vc.Default != "1.29" {
		t.Errorf("Versions = %+v, %v", vc, err)
	}
	defer func() {
		if recover() == nil {
			t.Error("Without of an unknown capability did not panic")
		}
	}()
	NewFake(Without("Teleport"))
}

func TestFakeSetError(t *testing.T) {
	f := NewFake()
	down := errors.New("throttled")
	f.SetError(cloud.CapClusters, down)
	_, err := part[cloud.Clusters](f).Observe(t.Context(), cref)
	if !errors.Is(err, down) {
		t.Fatalf("Observe = %v", err)
	}
	if name, _ := cloud.ProviderOf(err); name != "fake" {
		t.Errorf("provider = %q", name)
	}
	if err := part[cloud.AddonEngines](fakeFailing(cloud.CapAddonEngines, down)).Register(backend.NewRegistry()); !errors.Is(err, down) {
		t.Errorf("Register = %v", err)
	}
	if _, err := part[cloud.WorkloadIdentity](fakeFailing(cloud.CapWorkloadIdentity, down)).Plan(cloud.IdentityInput{Cluster: cref, Component: "x"}); !errors.Is(err, down) {
		t.Errorf("Plan = %v", err)
	}
	f.SetError(cloud.CapClusters, nil)
	if _, err := part[cloud.Clusters](f).Observe(t.Context(), cref); !errors.Is(err, cloud.ErrNotFound) {
		t.Errorf("after clearing: %v", err)
	}
}

// fakeFailing is a fake whose capability fails with err.
func fakeFailing(capability string, err error) *Fake {
	f := NewFake()
	f.SetError(capability, err)
	return f
}

func TestFakeAccountsCheckReportsMissingPermissions(t *testing.T) {
	f := NewFake()
	f.SetMissing("a", "ec2:CreateVpc")
	r, err := part[cloud.Accounts](f).Check(t.Context(), account)
	if err != nil || r.OK || !slices.Equal(r.Missing, []string{"ec2:CreateVpc"}) || r.Reason == "" {
		t.Errorf("Check = %+v, %v", r, err)
	}
}

func TestFakeDiscover(t *testing.T) {
	f := NewFake()
	f.SeedNetwork(cloud.ImportedNetwork{Ref: cloud.ImportRef{ID: "vpc-1"}, Outputs: map[string]string{"subnets": "a,b"}})
	f.SeedCluster(cloud.ImportedCluster{Ref: cloud.ImportRef{ID: "eks-1"}, Version: "1.31"})
	n, err := part[cloud.Networks](f).Discover(t.Context(), account, cloud.ImportRef{ID: "vpc-1"})
	if err != nil || n.Outputs["subnets"] != "a,b" {
		t.Errorf("Discover network = %+v, %v", n, err)
	}
	n.Outputs["subnets"] = "changed"
	if again, _ := part[cloud.Networks](f).Discover(t.Context(), account, cloud.ImportRef{ID: "vpc-1"}); again.Outputs["subnets"] != "a,b" {
		t.Error("Discover returns the fake's state")
	}
	c, err := part[cloud.Clusters](f).Discover(t.Context(), account, cloud.ImportRef{ID: "eks-1"})
	if err != nil || c.Version != "1.31" {
		t.Errorf("Discover cluster = %+v, %v", c, err)
	}
	if _, err := part[cloud.Clusters](f).Discover(t.Context(), cloud.Account{}, cloud.ImportRef{ID: "eks-1"}); !errors.Is(err, cloud.ErrInvalid) {
		t.Errorf("Discover without an account = %v", err)
	}
	if _, err := part[cloud.Networks](f).Discover(t.Context(), cloud.Account{}, cloud.ImportRef{ID: "vpc-1"}); !errors.Is(err, cloud.ErrInvalid) {
		t.Errorf("Discover without an account = %v", err)
	}
}

func TestFakeClusterLifecycle(t *testing.T) {
	ctx := t.Context()
	f := NewFake(WithReadyAfter(1), WithDeleteSteps(1))
	c := part[cloud.Clusters](f)
	in := cloud.ClusterInput{Ref: cref}
	r, err := c.Converge(ctx, in)
	if err != nil || r.Serving || r.Ready || r.Reason != "converging" {
		t.Fatalf("new cluster = %+v, %v", r, err)
	}
	if r, _ = c.Observe(ctx, cref); !r.Ready || r.Version != "1.32" {
		t.Fatalf("Ready cluster = %+v (the catalog's default version)", r)
	}
	// An update that is not an upgrade: serving, not Ready, not upgrading.
	in.Spec = "bigger"
	if r, _ = c.Converge(ctx, in); !r.Serving || r.Ready || r.Upgrading {
		t.Errorf("updating cluster = %+v", r)
	}
	if _, err := c.Converge(ctx, cloud.ClusterInput{Ref: cref, Version: "1.10"}); !errors.Is(err, cloud.ErrInvalid) {
		t.Errorf("a version not offered = %v", err)
	}
	// Pools go with their cluster.
	pools := part[cloud.NodePools](f)
	if _, err := pools.ConvergeSystem(ctx, cref, cloud.SystemPoolInput{Name: "system"}); err != nil {
		t.Fatal(err)
	}
	if p, _ := c.Delete(ctx, cref); p.Done || p.Waiting == "" {
		t.Errorf("first Delete = %+v", p)
	}
	if r, _ = c.Observe(ctx, cref); r.Serving || r.Ready || r.Reason != "deleting" {
		t.Errorf("deleting cluster = %+v", r)
	}
	if r, _ = c.Converge(ctx, in); r.Ready {
		t.Errorf("converging a deleting cluster = %+v", r)
	}
	if p, _ := c.Delete(ctx, cref); !p.Done {
		t.Errorf("second Delete = %+v", p)
	}
	if _, err := pools.ConvergeSystem(ctx, cref, cloud.SystemPoolInput{Name: "system"}); !errors.Is(err, cloud.ErrNotFound) {
		t.Errorf("a pool of a deleted cluster = %v", err)
	}
	if len(f.pools) != 0 {
		t.Errorf("pools left: %v", f.pools)
	}
}

func TestFakePoolsWithoutClustersNeedNoCluster(t *testing.T) {
	f := NewFake(Without(cloud.CapClusters), WithReadyAfter(0))
	r, err := part[cloud.NodePools](f).ConvergePlatform(t.Context(), cref, cloud.PlatformPoolInput{Name: "platform"})
	if err != nil || !r.Ready {
		t.Errorf("ConvergePlatform = %+v, %v", r, err)
	}
}

func TestFakeAddonEngine(t *testing.T) {
	r := backend.NewRegistry()
	if err := part[cloud.AddonEngines](NewFake()).Register(r); err != nil {
		t.Fatal(err)
	}
	err := part[cloud.AddonEngines](NewFake()).Register(r)
	if err == nil {
		t.Error("registering into the same registry twice: no error")
	}
	if name, _ := cloud.ProviderOf(err); name != "fake" {
		t.Errorf("the registry's error does not carry the provider: %v", err)
	}
	if err := part[cloud.AddonEngines](NewFake()).Register(nil); err == nil {
		t.Error("Register(nil): no error")
	}
}

func TestFakeIsSafeForConcurrentUse(t *testing.T) {
	f := NewFake()
	ctx := context.Background()
	done := make(chan struct{})
	for range 4 {
		go func() {
			defer func() { done <- struct{}{} }()
			_, _ = part[cloud.Clusters](f).Converge(ctx, cloud.ClusterInput{Ref: cref})
			_, _ = part[cloud.Clusters](f).Observe(ctx, cref)
			_, _ = part[cloud.Sweeper](f).Sweep(ctx, cref)
			f.SetMissing("a")
		}()
	}
	for range 4 {
		<-done
	}
}
