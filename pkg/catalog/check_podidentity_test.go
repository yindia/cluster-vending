package catalog_test

import (
	"slices"
	"testing"

	cloudv1alpha1 "github.com/yindia/cluster-vending/api/v1alpha1"
	"github.com/yindia/cluster-vending/pkg/catalog"
	"github.com/yindia/cluster-vending/pkg/component"
)

// A definition may name the Pod Identity agent in spec.requires: it is an
// infrastructure node of every cluster, like system-nodes. A Pod Identity
// definition that does not name it passes too: the graph adds the edge.
func TestCheckAcceptsThePodIdentityAgent(t *testing.T) {
	for _, named := range []bool{true, false} {
		set := goodSet()
		set.Definitions[2] = mkDef("tool", func(d *cloudv1alpha1.ComponentDefinition) {
			d.Spec.Management = cloudv1alpha1.ComponentManagementTenant
			d.Spec.Requires = []string{"system-nodes"}
			if named {
				d.Spec.Requires = append(d.Spec.Requires, component.PodIdentityAgentNode)
			}
			d.Spec.CloudResources = &cloudv1alpha1.ComponentCloudResources{IAMRole: &cloudv1alpha1.ComponentIAMRole{
				Access:          cloudv1alpha1.ComponentIAMAccessPodIdentity,
				ServiceAccounts: []cloudv1alpha1.ComponentServiceAccount{{Namespace: "tool", Name: "tool"}},
				Policy:          `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"s3:GetObject","Resource":"*"}]}`,
			}}
		})
		if problems := catalog.Check(set, checkOptions); len(problems) > 0 {
			t.Fatalf("named %v: problems %v", named, problems)
		}
	}
}

// No shipped definition reaches AWS through Pod Identity, so the shipped
// graph has no edge to the agent: its order is what it was.
func TestShippedCatalogHasNoPodIdentityEdge(t *testing.T) {
	objs, err := catalog.Definitions()
	if err != nil {
		t.Fatal(err)
	}
	var defs []component.Definition
	for _, o := range objs {
		d, err := component.DefinitionOf(o)
		if err != nil {
			t.Fatal(err)
		}
		defs = append(defs, d)
	}
	g, err := component.Graph(defs, component.Infrastructure()...)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range defs {
		if slices.Contains(g.Requires(d.Name), component.PodIdentityAgentNode) {
			t.Errorf("%s requires %s", d.Name, component.PodIdentityAgentNode)
		}
	}
}
