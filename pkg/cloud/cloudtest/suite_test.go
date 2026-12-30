package cloudtest

import (
	"context"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/yindia/cluster-vending/pkg/cloud"
)

// harness is the suite's harness over fakes built with opts.
func harness(opts ...Option) Harness {
	account := cloud.Account{TenantID: "t", ID: "a", Region: "eu-west-1"}
	cluster := func(id string) cloud.ClusterInput {
		return cloud.ClusterInput{Ref: cloud.ClusterRef{TenantID: "t", ID: id, Account: "a", Region: "eu-west-1"}, Version: "1.31"}
	}
	return Harness{
		New:     func() cloud.Provider { return NewFake(opts...) },
		Account: account,
		Network: func(id string) cloud.NetworkInput {
			return cloud.NetworkInput{Ref: cloud.NetworkRef{TenantID: "t", ID: id, Account: "a"}, Spec: map[string]any{"cidr": "10.0.0.0/16"}}
		},
		Cluster: cluster,
		Upgrade: func(c cloud.ClusterInput) cloud.ClusterInput {
			c.Version = "1.32"
			return c
		},
		SystemPool:   cloud.SystemPoolInput{Name: "system", Size: 2},
		PlatformPool: cloud.PlatformPoolInput{Name: "platform"},
		Identity: func(c cloud.ClusterRef, component string) cloud.IdentityInput {
			return cloud.IdentityInput{Cluster: c, Component: component}
		},
		UnknownImport: cloud.ImportRef{ID: "vpc-unknown"},
	}
}

func TestFakeMeetsTheContract(t *testing.T) {
	Run(t, harness())
}

func TestFakeMeetsTheContractWithOtherTimings(t *testing.T) {
	for name, opts := range map[string][]Option{
		"at once": {WithReadyAfter(0), WithDeleteSteps(0)},
		"slow":    {WithReadyAfter(4), WithDeleteSteps(3)},
	} {
		t.Run(name, func(t *testing.T) { Run(t, harness(opts...)) })
	}
}

func TestPartialFakesMeetTheContractForWhatTheyHave(t *testing.T) {
	onprem := []string{cloud.CapNetworks, cloud.CapNodePools, cloud.CapWorkloadIdentity, cloud.CapSweeper, cloud.CapAddonEngines}
	for name, without := range map[string][]string{
		"on-prem":          onprem,
		"pools only":       {cloud.CapAccounts, cloud.CapNetworks, cloud.CapClusters, cloud.CapWorkloadIdentity, cloud.CapAccess, cloud.CapSweeper, cloud.CapAddonEngines},
		"no capabilities":  cloud.CapabilityNames(),
		"no upgrade check": nil,
	} {
		t.Run(name, func(t *testing.T) {
			h := harness(Without(without...))
			if name == "no upgrade check" {
				h.Upgrade, h.UnknownImport = nil, cloud.ImportRef{}
			}
			if failed := Check(t.Context(), h); len(failed) > 0 {
				t.Fatalf("failed: %v", failed)
			}
			Run(t, h)
		})
	}
}

func TestSuiteRunsOnlyTheChecksOfTheCapabilitiesThere(t *testing.T) {
	h := harness(Without(cloud.CapNetworks))
	cs, err := h.plan()
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cs {
		if c.capability == cloud.CapNetworks {
			t.Errorf("check %s runs on a provider without networks", c.label())
		}
	}
	if len(cs) == 0 || cs[0].label() != "name" {
		t.Errorf("checks = %d, first %v", len(cs), cs)
	}
}

func TestSuiteRefusesAnIncompleteHarness(t *testing.T) {
	full := harness()
	for name, h := range map[string]Harness{
		"no New":      {},
		"New of nil":  {New: func() cloud.Provider { return nil }},
		"no account":  func() Harness { h := full; h.Account = cloud.Account{}; return h }(),
		"no network":  func() Harness { h := full; h.Network = nil; return h }(),
		"no cluster":  func() Harness { h := full; h.Cluster = nil; return h }(),
		"no pools":    func() Harness { h := full; h.SystemPool = cloud.SystemPoolInput{}; return h }(),
		"no identity": func() Harness { h := full; h.Identity = nil; return h }(),
	} {
		failed := Check(context.Background(), h)
		if len(failed) != 1 || !strings.Contains(failed[0], "harness") {
			t.Errorf("%s: %v", name, failed)
		}
	}
	// What the provider lacks, the harness need not have.
	h := harness(Without(cloud.CapNetworks))
	h.Network = nil
	if failed := Check(context.Background(), h); len(failed) > 0 {
		t.Errorf("a harness without what the provider lacks: %v", failed)
	}
}

func TestSuiteSettlesBetweenPasses(t *testing.T) {
	h := harness(WithReadyAfter(2))
	var settled atomic.Int32
	h.Settle = func(context.Context, cloud.Provider) error { settled.Add(1); return nil }
	if failed := Check(context.Background(), h); len(failed) > 0 {
		t.Fatal(failed)
	}
	if settled.Load() == 0 {
		t.Error("Settle was never called")
	}
}

func TestSuiteMustAndPassesDefaults(t *testing.T) {
	if (Harness{}).passes() != defaultPasses || (Harness{Passes: 3}).passes() != 3 {
		t.Error("passes")
	}
	defer func() {
		if recover() == nil {
			t.Error("must of a missing capability did not panic")
		}
	}()
	must[cloud.Networks](NewFake(Without(cloud.CapNetworks)))
}

func TestCheckLabels(t *testing.T) {
	var labels []string
	for _, c := range checks() {
		labels = append(labels, c.label())
	}
	for _, want := range []string{"name", "Networks/concurrent", "Clusters/upgrade", "Sweeper/sweep", "AddonEngines/register"} {
		if !slices.Contains(labels, want) {
			t.Errorf("no check %s in %v", want, labels)
		}
	}
}
