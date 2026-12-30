package cluster

import (
	"slices"
	"testing"

	"github.com/yindia/cluster-vending/pkg/component"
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
