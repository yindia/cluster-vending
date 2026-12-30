package cluster

import (
	"context"
	"slices"
	"testing"

	crossplaneaws "github.com/yindia/cluster-vending/pkg/crossplane/aws"
	"github.com/yindia/cluster-vending/pkg/database/model"
	cloudv1 "github.com/yindia/cluster-vending/pkg/gen/go/cloud/v1"
)

func addonNames(spec *cloudv1.ClusterSpec) []string {
	var out []string
	for _, a := range spec.GetAws().GetAddons() {
		out = append(out, a.GetName())
	}
	return out
}

func versionSpec(addons ...string) *cloudv1.ClusterSpec {
	aws := &cloudv1.AwsClusterSpec{}
	for _, name := range addons {
		aws.Addons = append(aws.Addons, &cloudv1.AwsAddon{Name: name})
	}
	return &cloudv1.ClusterSpec{ControlPlane: &cloudv1.ControlPlaneSpec{KubernetesVersion: "1.31"},
		Provider: &cloudv1.ClusterSpec_Aws{Aws: aws}}
}

// An update of an imported cluster's version or add-ons keeps its add-ons
// as they are: the defaults it does not run are not added by the update.
func TestPrepareVersionsAddsNoDefaultAddonToAnImportedCluster(t *testing.T) {
	spec := versionSpec("coredns")
	if err := (&ClusterService{}).prepareVersions(context.Background(), &model.Cluster{Imported: true}, spec); err != nil {
		t.Fatal(err)
	}
	if got := addonNames(spec); !slices.Equal(got, []string{"coredns"}) {
		t.Errorf("add-ons = %v, want coredns only", got)
	}
}

// A cluster the platform created still has every default add-on.
func TestPrepareVersionsMergesTheDefaultsOfACreatedCluster(t *testing.T) {
	spec := versionSpec("coredns")
	if err := (&ClusterService{}).prepareVersions(context.Background(), &model.Cluster{}, spec); err != nil {
		t.Fatal(err)
	}
	if got := addonNames(spec); !slices.Equal(got, crossplaneaws.DefaultAddons) {
		t.Errorf("add-ons = %v, want the defaults %v", got, crossplaneaws.DefaultAddons)
	}
}
