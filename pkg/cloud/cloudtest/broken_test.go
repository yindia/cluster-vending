package cloudtest

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/yindia/cluster-vending/pkg/cloud"
	"github.com/yindia/cluster-vending/pkg/component/backend"
)

// broken is a fresh fake with one part replaced by build's: As finds it
// first.
func broken(build func(f *Fake) any) func() cloud.Provider {
	return func() cloud.Provider {
		f := NewFake()
		return cloud.Compose(f.Name(), append([]any{build(f)}, f.Parts()...)...)
	}
}

// part is the fake's capability T.
func part[T any](f *Fake) T { t, _ := cloud.As[T](f); return t }

// Broken capabilities, each embedding the fake's and breaking one thing.
type (
	neverReadyNetworks struct{ cloud.Networks }
	plainErrNetworks   struct{ cloud.Networks }
	neverDoneNetworks  struct{ cloud.Networks }
	stillThereNetworks struct{ cloud.Networks }
	notServingClusters struct{ cloud.Clusters }
	wrongVersion       struct{ cloud.Clusters }
	downUpgrade        struct{ cloud.Clusters }
	badCatalog         struct{ cloud.Clusters }
	forgetfulAccounts  struct {
		cloud.Accounts
		n *int
	}
	failingAccounts     struct{ cloud.Accounts }
	acceptingAccounts   struct{ cloud.Accounts }
	failingPools        struct{ cloud.NodePools }
	waitingPools        struct{ cloud.NodePools }
	randomPlan          struct{ n *int }
	namelessPlan        struct{ cloud.WorkloadIdentity }
	failingPlan         struct{}
	sameKubeconfig      struct{}
	emptyKubeconfig     struct{}
	unstableKubeconfig  struct{ n *int }
	acceptingSweeper    struct{}
	failingSweeper      struct{}
	onceAddons          struct{ n *int }
	nameless            struct{}
	waitingDeleteOfNone struct{ cloud.Clusters }
)

func (b neverReadyNetworks) Observe(ctx context.Context, n cloud.NetworkRef) (cloud.NetworkResult, error) {
	r, err := b.Networks.Observe(ctx, n)
	r.Ready = false
	return r, err
}

func (b plainErrNetworks) Observe(context.Context, cloud.NetworkRef) (cloud.NetworkResult, error) {
	return cloud.NetworkResult{}, cloud.ErrNotFound
}

func (b neverDoneNetworks) Delete(context.Context, cloud.NetworkRef) (cloud.Progress, error) {
	return cloud.Progress{Waiting: "forever"}, nil
}

func (b stillThereNetworks) Delete(context.Context, cloud.NetworkRef) (cloud.Progress, error) {
	return cloud.Progress{Done: true}, nil
}

func (b notServingClusters) Observe(ctx context.Context, c cloud.ClusterRef) (cloud.ClusterResult, error) {
	r, err := b.Clusters.Observe(ctx, c)
	r.Serving = false
	return r, err
}

func (b wrongVersion) Observe(ctx context.Context, c cloud.ClusterRef) (cloud.ClusterResult, error) {
	r, err := b.Clusters.Observe(ctx, c)
	r.Version = "0.1"
	return r, err
}

func (b downUpgrade) Converge(ctx context.Context, c cloud.ClusterInput) (cloud.ClusterResult, error) {
	r, err := b.Clusters.Converge(ctx, c)
	if c.Version == "1.32" {
		r.Serving = false
	}
	return r, err
}

func (b badCatalog) Versions(context.Context, cloud.Account, string) (cloud.VersionCatalog, error) {
	return cloud.VersionCatalog{Versions: []string{"1.31"}, Default: "1.40"}, nil
}

func (b waitingDeleteOfNone) Delete(ctx context.Context, c cloud.ClusterRef) (cloud.Progress, error) {
	if c.ID == "unknown" {
		return cloud.Progress{Waiting: "nothing"}, nil
	}
	return b.Clusters.Delete(ctx, c)
}

func (b forgetfulAccounts) Converge(context.Context, cloud.Account) (cloud.AccountResult, error) {
	*b.n++
	return cloud.AccountResult{Ready: *b.n == 1}, nil
}

func (failingAccounts) Check(context.Context, cloud.Account) (cloud.AccessReport, error) {
	return cloud.AccessReport{}, errors.New("down")
}

func (failingAccounts) Converge(context.Context, cloud.Account) (cloud.AccountResult, error) {
	return cloud.AccountResult{}, errors.New("down")
}

func (acceptingAccounts) Check(context.Context, cloud.Account) (cloud.AccessReport, error) {
	return cloud.AccessReport{OK: true}, nil
}

func (b failingPools) ConvergeSystem(context.Context, cloud.ClusterRef, cloud.SystemPoolInput) (cloud.PoolResult, error) {
	return cloud.PoolResult{}, errors.New("down")
}

func (b failingPools) ConvergePlatform(context.Context, cloud.ClusterRef, cloud.PlatformPoolInput) (cloud.PoolResult, error) {
	return cloud.PoolResult{}, errors.New("down")
}

func (b waitingPools) Delete(context.Context, cloud.ClusterRef, cloud.PoolRef) (cloud.Progress, error) {
	return cloud.Progress{Waiting: "nodes"}, nil
}

func (b randomPlan) Plan(in cloud.IdentityInput) (backend.Component, error) {
	*b.n++
	return backend.Component{Name: strings.Repeat("x", *b.n), Kind: backend.KindCrossplane}, nil
}

func (namelessPlan) Plan(cloud.IdentityInput) (backend.Component, error) {
	return backend.Component{}, nil
}

func (failingPlan) Plan(cloud.IdentityInput) (backend.Component, error) {
	return backend.Component{}, errors.New("down")
}

func (sameKubeconfig) Kubeconfig(cloud.ClusterRef) cloud.SecretRef {
	return cloud.SecretRef{Name: "k", Key: "k"}
}

func (emptyKubeconfig) Kubeconfig(cloud.ClusterRef) cloud.SecretRef { return cloud.SecretRef{} }

func (b unstableKubeconfig) Kubeconfig(c cloud.ClusterRef) cloud.SecretRef {
	*b.n++
	return cloud.SecretRef{Name: c.ID + strings.Repeat("x", *b.n), Key: "k"}
}

func (acceptingSweeper) Sweep(context.Context, cloud.ClusterRef) (cloud.Progress, error) {
	return cloud.Progress{Done: true}, nil
}

func (failingSweeper) Sweep(context.Context, cloud.ClusterRef) (cloud.Progress, error) {
	return cloud.Progress{}, errors.New("down")
}

func (b onceAddons) Register(*backend.Registry) error {
	*b.n++
	if *b.n > 1 {
		return errors.New("registered already")
	}
	return nil
}

func (nameless) Name() cloud.Name { return "" }

func TestSuiteCatchesBrokenProviders(t *testing.T) {
	counter := func(wrap func(n *int) any) func(*Fake) any {
		return func(*Fake) any { return wrap(new(int)) }
	}
	fixed := func(p any) func(*Fake) any { return func(*Fake) any { return p } }
	for name, tc := range map[string]struct {
		build func(f *Fake) any
		want  string
	}{
		"never ready":            {func(f *Fake) any { return neverReadyNetworks{part[cloud.Networks](f)} }, "Networks/converge then observe"},
		"error without provider": {func(f *Fake) any { return plainErrNetworks{part[cloud.Networks](f)} }, "does not carry provider"},
		"delete never done":      {func(f *Fake) any { return neverDoneNetworks{part[cloud.Networks](f)} }, "Networks/delete: delete: not done"},
		"deleted but observable": {func(f *Fake) any { return stillThereNetworks{part[cloud.Networks](f)} }, "Observe after Delete"},
		"ready not serving":      {func(f *Fake) any { return notServingClusters{part[cloud.Clusters](f)} }, "Ready but not Serving"},
		"wrong version":          {func(f *Fake) any { return wrongVersion{part[cloud.Clusters](f)} }, `runs "0.1"`},
		"upgrade goes down":      {func(f *Fake) any { return downUpgrade{part[cloud.Clusters](f)} }, "stopped serving"},
		"bad catalog":            {func(f *Fake) any { return badCatalog{part[cloud.Clusters](f)} }, "Clusters/versions"},
		"unknown delete waits":   {func(f *Fake) any { return waitingDeleteOfNone{part[cloud.Clusters](f)} }, "Clusters/delete of an unknown cluster"},
		"converge forgets":       {func(f *Fake) any { return forgetfulAccounts{part[cloud.Accounts](f), new(int)} }, "converging a Ready account again"},
		"accounts down":          {func(f *Fake) any { return failingAccounts{part[cloud.Accounts](f)} }, "Accounts/check"},
		"accounts accept all":    {func(f *Fake) any { return acceptingAccounts{part[cloud.Accounts](f)} }, "Accounts/invalid input"},
		"pools down":             {func(f *Fake) any { return failingPools{part[cloud.NodePools](f)} }, "NodePools/converge system"},
		"pools never deleted":    {func(f *Fake) any { return waitingPools{part[cloud.NodePools](f)} }, "NodePools/delete"},
		"plan differs":           {counter(func(n *int) any { return randomPlan{n} }), "two plans"},
		"plan without name":      {func(f *Fake) any { return namelessPlan{part[cloud.WorkloadIdentity](f)} }, "no name or kind"},
		"plan fails":             {fixed(failingPlan{}), "WorkloadIdentity/plan is deterministic: plan"},
		"one kubeconfig":         {fixed(sameKubeconfig{}), "same kubeconfig"},
		"empty kubeconfig":       {fixed(emptyKubeconfig{}), "no name or key"},
		"unstable kubeconfig":    {counter(func(n *int) any { return unstableKubeconfig{n} }), "same cluster differ"},
		"sweep accepts all":      {fixed(acceptingSweeper{}), "Sweeper/invalid input"},
		"sweep fails":            {fixed(failingSweeper{}), "Sweeper/sweep"},
		"addons once":            {counter(func(n *int) any { return onceAddons{n} }), "register 2"},
	} {
		t.Run(name, func(t *testing.T) {
			h := harness()
			h.New, h.Passes = broken(tc.build), 5
			failed := Check(context.Background(), h)
			if !strings.Contains(strings.Join(failed, "\n"), tc.want) {
				t.Errorf("failures %q do not include %q", failed, tc.want)
			}
		})
	}
}

func TestSuiteCatchesANamelessProvider(t *testing.T) {
	h := harness()
	h.New = func() cloud.Provider { return nameless{} }
	if failed := Check(context.Background(), h); len(failed) != 1 || !strings.Contains(failed[0], "no name") {
		t.Errorf("failures %q", failed)
	}
}

func TestSuiteReportsASettleError(t *testing.T) {
	h := harness(WithReadyAfter(3))
	h.Settle = func(context.Context, cloud.Provider) error { return errors.New("stuck") }
	failed := Check(context.Background(), h)
	if !strings.Contains(strings.Join(failed, "\n"), "settle: stuck") {
		t.Errorf("failures %q", failed)
	}
}
