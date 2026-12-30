package cloud

import (
	"errors"
	"testing"
)

func TestValid(t *testing.T) {
	account := Account{TenantID: "t", ID: "a"}
	network := NetworkRef{TenantID: "t", ID: "n", Account: "a"}
	cluster := ClusterRef{TenantID: "t", ID: "c", Account: "a"}
	for name, err := range map[string]error{
		"account":       account.Valid(),
		"network":       network.Valid(),
		"network input": NetworkInput{Ref: network}.Valid(),
		"cluster":       cluster.Valid(),
		"cluster input": ClusterInput{Ref: cluster}.Valid(),
		"import":        ImportRef{ID: "vpc-1"}.Valid(),
		"pool":          PoolRef{Name: "system"}.Valid(),
		"system pool":   SystemPoolInput{Name: "system", Size: 2}.Valid(),
		"platform pool": PlatformPoolInput{Name: "platform"}.Valid(),
		"identity":      IdentityInput{Cluster: cluster, Component: "dns"}.Valid(),
	} {
		if err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, err := range map[string]error{
		"account without tenant":   Account{ID: "a"}.Valid(),
		"account without id":       Account{TenantID: "t"}.Valid(),
		"network without account":  NetworkRef{TenantID: "t", ID: "n"}.Valid(),
		"network input":            NetworkInput{}.Valid(),
		"cluster without id":       ClusterRef{TenantID: "t", Account: "a"}.Valid(),
		"cluster without tenant":   ClusterRef{ID: "c", Account: "a"}.Valid(),
		"cluster input":            ClusterInput{}.Valid(),
		"import":                   ImportRef{}.Valid(),
		"pool":                     PoolRef{}.Valid(),
		"system pool without name": SystemPoolInput{Size: 2}.Valid(),
		"system pool negative":     SystemPoolInput{Name: "s", Size: -1}.Valid(),
		"platform pool":            PlatformPoolInput{}.Valid(),
		"identity without cluster": IdentityInput{Component: "dns"}.Valid(),
		"identity without name":    IdentityInput{Cluster: cluster}.Valid(),
	} {
		if !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v is not ErrInvalid", name, err)
		}
	}
}

func TestRefs(t *testing.T) {
	c := ClusterRef{TenantID: "t", ID: "c", Account: "a"}
	if (SystemPoolInput{Name: "system"}).Ref() != (PoolRef{Name: "system"}) {
		t.Error("SystemPoolInput.Ref")
	}
	if (PlatformPoolInput{Name: "platform"}).Ref() != (PoolRef{Name: "platform"}) {
		t.Error("PlatformPoolInput.Ref")
	}
	if c.String() != "t/c" || (NetworkRef{TenantID: "t", ID: "n"}).String() != "t/n" {
		t.Errorf("String = %s", c)
	}
}
