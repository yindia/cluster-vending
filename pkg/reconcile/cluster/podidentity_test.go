package cluster

import (
	"slices"
	"testing"

	"github.com/yindia/cluster-vending/pkg/component"
	"github.com/yindia/cluster-vending/pkg/database/model"
)

func TestPodIdentityUsersArePlatformComponentsWithPodIdentityRoles(t *testing.T) {
	entry := func(name string, access component.IAMAccess, disabled bool, provider ...string) component.PlatformEntry {
		e := component.PlatformEntry{}
		e.Name, e.Disabled, e.Provider = name, disabled, "aws"
		if len(provider) > 0 {
			e.Provider = provider[0]
		}
		if access != "" {
			e.CloudResources.IAMRole = &component.IAMRole{Access: access}
		}
		return e
	}
	entries := []component.PlatformEntry{
		entry("lb", component.IRSA, false),
		entry("pi", component.PodIdentity, false),
		entry("none", "", false),
		entry("off", component.PodIdentity, true),
		entry("gcp-only", component.PodIdentity, false, "gcp"),
	}
	if got := podIdentityUsers(entries, "aws"); !slices.Equal(got, []string{"pi"}) {
		t.Errorf("users = %v, want pi only", got)
	}
}

// The cluster's enabled tenant components with a Pod Identity role need
// the agent; one being removed, one on IRSA and one not enabled do not.
func TestTenantPodIdentityUsersAreTheEnabledOnes(t *testing.T) {
	entry := func(name string, access component.IAMAccess) component.PlatformEntry {
		e := component.PlatformEntry{}
		e.Name, e.Provider = name, "aws"
		e.CloudResources.IAMRole = &component.IAMRole{Access: access}
		return e
	}
	entries := []component.PlatformEntry{entry("s3-reader", component.PodIdentity), entry("lb", component.IRSA),
		entry("leaving", component.PodIdentity), entry("not-enabled", component.PodIdentity)}
	rows := []model.Component{{Component: "s3-reader"}, {Component: "lb"}, {Component: "leaving", State: componentDeleting}}
	if got := tenantPodIdentityUsers(entries, rows, "aws"); !slices.Equal(got, []string{"s3-reader"}) {
		t.Errorf("users = %v, want s3-reader only", got)
	}
	if got := tenantPodIdentityUsers(entries, nil, "aws"); got != nil {
		t.Errorf("users without components = %v, want none", got)
	}
}
