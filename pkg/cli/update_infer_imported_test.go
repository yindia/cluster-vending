package cli

import (
	"bytes"
	"strings"
	"testing"

	cloudv1 "github.com/yindia/cluster-vending/pkg/gen/go/cloud/v1"
)

// importedCluster is an imported cluster as GetCluster returns it (no
// input: the resolved spec): exactly the add-ons its import found, none
// of the defaults merged in, and its import plan in the status.
func importedCluster() *cloudv1.Cluster {
	c := storedCluster()
	c.Spec.GetAws().Addons = []*cloudv1.AwsAddon{{Name: "coredns"}}
	c.Status = &cloudv1.ClusterStatus{Import: &cloudv1.ImportStatus{Phase: cloudv1.ImportPhase_IMPORT_PHASE_CONVERGED}}
	return c
}

// A manifest naming an imported cluster's add-ons is not an add-on
// change: the server does not merge the defaults into an imported
// cluster's add-ons, so neither does the comparison.
func TestClusterUpdateOfAnImportedClusterDoesNotMergeTheDefaultAddons(t *testing.T) {
	api := &updateCluster{current: importedCluster()}
	var out, progress bytes.Buffer
	o := Options{Progress: &progress, Input: writeManifest(t, clusterHead+
		"spec: {region: us-west-1, controlPlane: {kubernetesVersion: \"1.36\"}, aws: {addons: [{name: coredns}]}}\n")}

	if err := Run(t.Context(), ClusterUpdate, Clients{Cluster: api}, o, &out, OutputTable); err != nil {
		t.Fatal(err)
	}

	if api.updated != nil {
		t.Errorf("UpdateCluster called with mask %v: progress %q", api.updated.GetUpdateMask().GetPaths(), progress.String())
	}
	if !strings.Contains(progress.String(), "nothing to change") {
		t.Errorf("progress %q, want nothing to change", progress.String())
	}
}
