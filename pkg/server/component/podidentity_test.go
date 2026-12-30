package component

import (
	"slices"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	cloudv1alpha1 "github.com/yindia/cluster-vending/api/v1alpha1"
	crossplaneaws "github.com/yindia/cluster-vending/pkg/crossplane/aws"
	"github.com/yindia/cluster-vending/pkg/database/model"
	cloudv1 "github.com/yindia/cluster-vending/pkg/gen/go/cloud/v1"
	reconcilecluster "github.com/yindia/cluster-vending/pkg/reconcile/cluster"
)

// importedSpec is an imported cluster's spec: the add-ons its import
// found, without the Pod Identity agent.
const importedSpec = `{"controlPlane":{"kubernetesVersion":"1.37"},"aws":{"addons":[{"name":"vpc-cni","version":"v1.19.0-eksbuild.1"}]}}`

// podIdentityWorld is newWorld with a tenant component whose role is
// reached through Pod Identity, and an imported cluster (taken over,
// RUNNING) without the agent.
func podIdentityWorld(t *testing.T) world {
	t.Helper()
	w := newWorld(t)
	w.catalog.defs = append(w.catalog.defs, cloudv1alpha1.ComponentDefinition{ObjectMeta: metav1.ObjectMeta{Name: "s3-reader"},
		Spec: cloudv1alpha1.ComponentDefinitionSpec{Description: "Reads S3.", Provider: cloudv1alpha1.CloudProviderAWS,
			Namespace: "s3-reader", Install: chart("s3-reader"),
			CloudResources: &cloudv1alpha1.ComponentCloudResources{IAMRole: &cloudv1alpha1.ComponentIAMRole{
				Access:            cloudv1alpha1.ComponentIAMAccessPodIdentity,
				ServiceAccounts:   []cloudv1alpha1.ComponentServiceAccount{{Namespace: "s3-reader", Name: "s3-reader"}},
				ManagedPolicyARNs: []string{"arn:aws:iam::aws:policy/AmazonS3ReadOnlyAccess"}}}}})
	w.catalog.release = release("karpenter", "mesh-base", "policies", "scanner", "s3-reader")
	c := &model.Cluster{TenantID: tenant, Name: "imported", NetworkID: w.network.ID, Provider: "aws", Region: "us-east-1", Imported: true,
		Resource: model.Resource{State: reconcilecluster.StateRunning, Spec: model.JSON(importedSpec)}}
	if err := w.store.Clusters().Create(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	w.cluster = c
	return w
}

func (w world) storedCluster(t *testing.T) *model.Cluster {
	t.Helper()
	row, err := w.store.Clusters().Get(t.Context(), tenant, w.cluster.ID)
	if err != nil {
		t.Fatal(err)
	}
	return row
}

func addonNames(t *testing.T, row *model.Cluster) []string {
	t.Helper()
	spec, err := reconcilecluster.SpecOf(row)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, a := range spec.GetAws().GetAddons() {
		out = append(out, a.GetName())
	}
	return out
}

const agentNote = "adds eks-pod-identity-agent: needed by s3-reader (Pod Identity)"

// Enabling a Pod Identity component on a cluster without the agent adds
// the agent to the cluster's spec, as a new generation the reconciler
// resolves like any add-on change, and says so.
func TestEnablePodIdentityAddsTheAgent(t *testing.T) {
	w := podIdentityWorld(t)
	before := w.storedCluster(t)

	c := w.enable(t, "s3-reader", nil)

	if msg := c.GetStatus().GetMessage(); !strings.Contains(msg, agentNote) {
		t.Errorf("message = %q, want %q", msg, agentNote)
	}
	after := w.storedCluster(t)
	if names := addonNames(t, after); !slices.Equal(names, []string{"vpc-cni", crossplaneaws.PodIdentityAgent}) {
		t.Errorf("add-ons = %v, want vpc-cni and the agent", names)
	}
	if after.Generation != before.Generation+1 || after.ResolvedGeneration != before.ResolvedGeneration ||
		after.State != reconcilecluster.StateUpdating {
		t.Errorf("generation %d (was %d), resolved %d (was %d), state %s", after.Generation, before.Generation,
			after.ResolvedGeneration, before.ResolvedGeneration, after.State)
	}
	spec, err := reconcilecluster.SpecOf(after)
	if err != nil {
		t.Fatal(err)
	}
	if v := spec.GetAws().GetAddons()[0].GetVersion(); v != "v1.19.0-eksbuild.1" {
		t.Errorf("vpc-cni version = %q: the other add-ons stay as they are", v)
	}

	// Disabling the last Pod Identity user keeps the agent.
	if _, err := w.svc.DisableComponent(t.Context(), &cloudv1.DisableComponentRequest{TenantId: tenant, ComponentId: c.GetId()}); err != nil {
		t.Fatal(err)
	}
	if names := addonNames(t, w.storedCluster(t)); !slices.Contains(names, crossplaneaws.PodIdentityAgent) {
		t.Errorf("add-ons = %v after the disable, want the agent kept", names)
	}
}

// validate_only says what the enable would add and changes nothing.
func TestEnablePodIdentityValidateOnlyChangesNothing(t *testing.T) {
	w := podIdentityWorld(t)
	before := w.storedCluster(t)

	res, err := w.svc.EnableComponent(t.Context(), &cloudv1.EnableComponentRequest{TenantId: tenant, ValidateOnly: true,
		Component: &cloudv1.Component{ClusterId: w.cluster.ID, Component: "s3-reader"}})

	if err != nil {
		t.Fatal(err)
	}
	if msg := res.GetComponent().GetStatus().GetMessage(); !strings.Contains(msg, "would add eks-pod-identity-agent: needed by s3-reader (Pod Identity)") {
		t.Errorf("message = %q", msg)
	}
	after := w.storedCluster(t)
	if after.Generation != before.Generation || string(after.Spec) != string(before.Spec) {
		t.Errorf("validate_only changed the cluster: generation %d -> %d", before.Generation, after.Generation)
	}
}

// A cluster that has the agent (every cluster the platform created: the
// default add-ons) is not changed; neither is one for an IRSA or role-less
// component.
func TestEnableWithTheAgentChangesNoCluster(t *testing.T) {
	w := podIdentityWorld(t)
	w.cluster = w.newCluster(t, "created", reconcilecluster.StateRunning, `{"controlPlane":{"kubernetesVersion":"1.37"},"aws":{}}`)
	before := w.storedCluster(t)

	c := w.enable(t, "s3-reader", nil)

	if strings.Contains(c.GetStatus().GetMessage(), "eks-pod-identity-agent") {
		t.Errorf("message = %q", c.GetStatus().GetMessage())
	}
	if after := w.storedCluster(t); after.Generation != before.Generation || string(after.Spec) != string(before.Spec) {
		t.Errorf("the cluster changed: generation %d -> %d", before.Generation, after.Generation)
	}

	w = podIdentityWorld(t)
	before = w.storedCluster(t)
	w.enable(t, "scanner", nil)
	if after := w.storedCluster(t); after.Generation != before.Generation {
		t.Errorf("a role-less component changed the cluster: generation %d -> %d", before.Generation, after.Generation)
	}
}

// An imported cluster whose EBS CSI driver keeps its IRSA role has no
// agent, and nothing there needs one. Enabling a Pod Identity component
// on it adds the agent.
func TestEnablePodIdentityAddsTheAgentBesideAnIRSAAddon(t *testing.T) {
	w := podIdentityWorld(t)
	row := w.storedCluster(t)
	row.Spec = model.JSON(`{"controlPlane":{"kubernetesVersion":"1.37"},"aws":{"addons":[{"name":"aws-ebs-csi-driver","version":"v1.40.0-eksbuild.1"}]}}`)
	row.Adoption = model.JSON(`{"addonRoles":{"aws-ebs-csi-driver":{"serviceAccountRoleArn":"arn:aws:iam::1:role/ebs"}}}`)
	if err := w.store.Clusters().Update(t.Context(), row); err != nil {
		t.Fatal(err)
	}

	c := w.enable(t, "s3-reader", nil)

	if msg := c.GetStatus().GetMessage(); !strings.Contains(msg, agentNote) {
		t.Errorf("message = %q, want %q", msg, agentNote)
	}
	if names := addonNames(t, w.storedCluster(t)); !slices.Equal(names, []string{"aws-ebs-csi-driver", crossplaneaws.PodIdentityAgent}) {
		t.Errorf("add-ons = %v, want the EBS driver and the agent", names)
	}
}
