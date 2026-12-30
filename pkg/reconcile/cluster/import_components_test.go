package cluster

import (
	"reflect"
	"testing"

	corecluster "github.com/yindia/cluster-vending/pkg/cluster"
	"github.com/yindia/cluster-vending/pkg/component"
	crossplaneaws "github.com/yindia/cluster-vending/pkg/crossplane/aws"
)

// The import plan lists the platform components a takeover installs on
// the cluster's provider, with their releases and how their role is
// reached; disabled ones, bundles and other providers' are left out.
func TestTakeoverComponents(t *testing.T) {
	entry := func(name string, access component.IAMAccess, provider string) component.PlatformEntry {
		e := component.PlatformEntry{Install: component.Install{Namespace: name + "-system"}}
		e.Name, e.Provider = name, provider
		if access != "" {
			e.CloudResources.IAMRole = &component.IAMRole{Access: access}
		}
		return e
	}
	karpenter := entry("karpenter", component.IRSA, "aws")
	karpenter.Install.CRDs = &component.Chart{Name: "karpenter-crd"}
	policies := entry("policies", "", "aws")
	policies.Install.Companions = []component.Companion{{Name: "policies-rules"}}
	off := entry("off", "", "aws")
	off.Disabled = true
	entries := []component.PlatformEntry{karpenter, entry("lb", component.PodIdentity, "aws"), policies, off, entry("gcp-only", "", "gcp")}

	want := []corecluster.PlatformComponent{
		{Name: "karpenter", Namespace: "karpenter-system", CRDs: crossplaneaws.CRDsReleaseName("karpenter"), IAMAccess: crossplaneaws.ComponentAccessIRSA},
		{Name: "lb", Namespace: "lb-system", IAMAccess: crossplaneaws.ComponentAccessPodIdentity},
		{Name: "policies", Namespace: "policies-system", Companions: []string{"policies-rules"}},
	}
	if got := takeoverComponents(entries, "aws"); !reflect.DeepEqual(got, want) {
		t.Errorf("takeoverComponents = %+v, want %+v", got, want)
	}
}
