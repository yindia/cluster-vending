package cluster

import (
	"context"
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/types/known/fieldmaskpb"

	"github.com/yindia/cluster-vending/pkg/database/model"
	cloudv1 "github.com/yindia/cluster-vending/pkg/gen/go/cloud/v1"
)

// An update that adds an add-on with a Pod Identity setup to an imported
// cluster pulls in the agent; one that adds nothing needing it does not.
func TestPrepareVersionsPullsInThePodIdentityAgentOfAnImportedCluster(t *testing.T) {
	spec := versionSpec("coredns", "aws-ebs-csi-driver")
	if err := (&ClusterService{}).prepareVersions(context.Background(), &model.Cluster{Imported: true}, spec); err != nil {
		t.Fatal(err)
	}
	if got := addonNames(spec); !slices.Equal(got, []string{"coredns", "eks-pod-identity-agent", "aws-ebs-csi-driver"}) {
		t.Errorf("add-ons = %v, want the agent pulled in before aws-ebs-csi-driver", got)
	}
}

// The plan of such an update shows the agent created, and why.
func TestUpdatePlanShowsThePodIdentityAgentPulledIn(t *testing.T) {
	w := importWorld(t, terraformCluster())
	c := importTF(t, w)
	if _, err := w.svc.TakeOverCluster(t.Context(), &cloudv1.TakeOverClusterRequest{TenantId: worldTenant, ClusterId: c.GetId(),
		AcknowledgeNotImported: true}); err != nil {
		t.Fatalf("TakeOverCluster: %v", err)
	}
	reconcile(t, w, c.GetId())
	observeAll(t, w, c.GetId())
	reconcile(t, w, c.GetId())

	stored := storedCluster(t, w, c.GetId())
	if slices.Contains(addonNames(stored.GetSpec()), "eks-pod-identity-agent") {
		t.Fatalf("the taken-over cluster has the agent already (%v): the test does not exercise the case", addonNames(stored.GetSpec()))
	}
	addons := append(stored.GetSpec().GetAws().GetAddons(), &cloudv1.AwsAddon{Name: "aws-ebs-csi-driver"})
	req := &cloudv1.UpdateClusterRequest{TenantId: worldTenant, ValidateOnly: true,
		Cluster: &cloudv1.Cluster{Id: c.GetId(), Spec: &cloudv1.ClusterSpec{Provider: &cloudv1.ClusterSpec_Aws{
			Aws: &cloudv1.AwsClusterSpec{Addons: addons}}}},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{pathAddons}}}
	res, err := update(t, w, req)
	if err != nil {
		t.Fatalf("UpdateCluster: %v", err)
	}
	var agent *cloudv1.PlannedChange
	for _, ch := range changesOf(res.GetPlan(), "Addon", cloudv1.PlannedAction_PLANNED_ACTION_CREATE) {
		if strings.HasSuffix(ch.GetName(), "-addon-eks-pod-identity-agent") {
			agent = ch
		}
	}
	if agent == nil {
		t.Fatalf("no CREATE of the agent in the plan: %v", res.GetPlan().GetChanges())
	}
	if !strings.Contains(agent.GetDetail(), "needed by aws-ebs-csi-driver (Pod Identity)") {
		t.Errorf("agent change detail = %q, want the reason", agent.GetDetail())
	}
}
