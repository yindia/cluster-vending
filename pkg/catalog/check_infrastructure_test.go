package catalog

import (
	"slices"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	cloudv1alpha1 "github.com/yindia/cluster-vending/api/v1alpha1"
	"github.com/yindia/cluster-vending/pkg/component"
)

// onPool are platform values that place a definition on the platform pool.
var onPool = component.Values{"nodeSelector": "${platform.nodeSelector}", "tolerations": "${platform.tolerations}"}

// karpenterDef is the NodeProvisioner as the infrastructure rules want it.
func karpenterDef() component.Definition {
	return component.Definition{Name: "karpenter", Provider: "aws", Management: component.Platform, HasInstall: true,
		Role: component.RoleNodeProvisioner, RequiresInfrastructure: []string{component.SystemNodes},
		PlatformValues: component.Values{"nodeSelector": "${system.nodeSelector}"}}
}

func installDef(name string, requires []string, infrastructure []string, values component.Values) component.Definition {
	return component.Definition{Name: name, Provider: "aws", Management: component.Platform, HasInstall: true,
		Requires: requires, RequiresInfrastructure: infrastructure, PlatformValues: values}
}

func TestCheckInfrastructure(t *testing.T) {
	tests := []struct {
		name string
		defs []component.Definition
		pool map[string]bool // pinned values on the pool, by definition
		want []string        // substrings of the problems; none: no problem
	}{
		{"the NodeProvisioner on the system nodes and a pool component after both", []component.Definition{
			karpenterDef(),
			installDef("istiod", nil, []string{component.PlatformPool}, onPool),
		}, nil, nil},
		{"requirements reach the system nodes through components and the pool", []component.Definition{
			karpenterDef(),
			installDef("istiod", nil, []string{component.PlatformPool}, onPool),
			installDef("istio-cni", []string{"istiod"}, nil, nil),
		}, nil, nil},
		{"a bundle needs no infrastructure of its own", []component.Definition{
			karpenterDef(),
			installDef("istiod", nil, []string{component.PlatformPool}, onPool),
			{Name: "istio", Provider: "aws", Management: component.Platform, Includes: []string{"istiod"}},
			installDef("app", []string{"istio"}, nil, nil),
		}, nil, nil},
		{"a definition named like an infrastructure node", []component.Definition{
			karpenterDef(),
			installDef(component.PlatformPool, nil, []string{component.SystemNodes}, nil),
		}, nil, []string{"ComponentDefinition/platform-pool: platform-pool is the name of an infrastructure node"}},
		{"an install that does not reach the system nodes", []component.Definition{
			karpenterDef(),
			installDef("tool", nil, nil, nil),
		}, nil, []string{"ComponentDefinition/tool: spec.requires does not reach system-nodes"}},
		{"a requirement cycle does not loop", []component.Definition{
			karpenterDef(),
			installDef("a", []string{"b"}, nil, nil),
			installDef("b", []string{"a"}, nil, nil),
		}, nil, []string{"ComponentDefinition/a: spec.requires does not reach system-nodes", "ComponentDefinition/b: spec.requires does not reach system-nodes"}},
		{"a pool component without the pool", []component.Definition{
			karpenterDef(),
			installDef("istiod", nil, nil, onPool),
		}, nil, []string{"ComponentDefinition/istiod: it runs on the platform pool (${platform.*} in its values): spec.requires must reach platform-pool"}},
		{"pinned values on the pool count", []component.Definition{
			karpenterDef(),
			installDef("tool", nil, []string{component.SystemNodes}, nil),
		}, map[string]bool{"tool": true}, []string{"ComponentDefinition/tool: it runs on the platform pool (${platform.*} in its values): spec.requires must reach platform-pool"}},
		{"the NodeProvisioner on the pool", []component.Definition{
			func() component.Definition {
				d := karpenterDef()
				d.RequiresInfrastructure = []string{component.PlatformPool}
				return d
			}(),
		}, nil, []string{"ComponentDefinition/karpenter: the NodeProvisioner must not require platform-pool, directly or through what it requires"}},
		{"the NodeProvisioner without the system nodes", []component.Definition{
			func() component.Definition {
				d := karpenterDef()
				d.RequiresInfrastructure = nil
				return d
			}(),
		}, nil, []string{"ComponentDefinition/karpenter: spec.requires does not reach system-nodes"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := checkInfrastructure(tt.defs, func(name string) bool { return tt.pool[name] })
			var lines []string
			for _, p := range got {
				lines = append(lines, p.String())
			}
			text := strings.Join(lines, "\n")
			if len(tt.want) == 0 && len(got) > 0 {
				t.Fatalf("problems = %s, want none", text)
			}
			for _, w := range tt.want {
				if !strings.Contains(text, w) {
					t.Errorf("problems =\n%s\nwant one with %q", text, w)
				}
			}
		})
	}
}

// The release checks take components only: pkg/release refuses a
// requirement it does not know, and an infrastructure node is none.
func TestCatalogEntriesLeaveOutInfrastructure(t *testing.T) {
	def := cloudv1alpha1.ComponentDefinition{ObjectMeta: metav1.ObjectMeta{Name: "istiod"},
		Spec: cloudv1alpha1.ComponentDefinitionSpec{Requires: []string{"karpenter", component.PlatformPool, component.SystemNodes}}}

	got := catalogEntries([]cloudv1alpha1.ComponentDefinition{def})

	if len(got) != 1 || !slices.Equal(got[0].Requires, []string{"karpenter"}) {
		t.Errorf("entries = %+v", got)
	}
	if len(def.Spec.Requires) != 3 {
		t.Errorf("the definition changed: %v", def.Spec.Requires)
	}
}
