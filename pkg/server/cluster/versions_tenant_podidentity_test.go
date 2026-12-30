package cluster

import (
	"context"
	"slices"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	cloudv1alpha1 "github.com/yindia/cluster-vending/api/v1alpha1"
	"github.com/yindia/cluster-vending/pkg/database/model"
	recon "github.com/yindia/cluster-vending/pkg/reconcile"
)

// tenantCatalog is a component catalog of one tenant component whose role
// is reached through Pod Identity, and no platform component.
type tenantCatalog struct{ recon.ReleaseReader }

func (tenantCatalog) Definitions(context.Context) ([]cloudv1alpha1.ComponentDefinition, error) {
	return []cloudv1alpha1.ComponentDefinition{{ObjectMeta: metav1.ObjectMeta{Name: "s3-reader"},
		Spec: cloudv1alpha1.ComponentDefinitionSpec{Description: "Reads S3.", Provider: cloudv1alpha1.CloudProviderAWS,
			Namespace: "s3-reader", Install: &cloudv1alpha1.ComponentInstall{Helm: &cloudv1alpha1.HelmInstall{
				HelmChartSource: cloudv1alpha1.HelmChartSource{Repository: "https://charts.example.com", Chart: "s3-reader"}}},
			CloudResources: &cloudv1alpha1.ComponentCloudResources{IAMRole: &cloudv1alpha1.ComponentIAMRole{
				Access:            cloudv1alpha1.ComponentIAMAccessPodIdentity,
				ServiceAccounts:   []cloudv1alpha1.ComponentServiceAccount{{Namespace: "s3-reader", Name: "s3-reader"}},
				ManagedPolicyARNs: []string{"arn:aws:iam::aws:policy/AmazonS3ReadOnlyAccess"}}}}}}, nil
}

// An update of an imported cluster that leaves the Pod Identity agent out
// keeps it while a tenant component that uses Pod Identity is enabled.
func TestPrepareVersionsKeepsTheAgentForATenantPodIdentityComponent(t *testing.T) {
	w := newWorld(t, interceptor.Funcs{}, nil, func(d *recon.Deps) { d.Platform = tenantCatalog{} })
	row := w.cluster(t)
	row.Imported = true
	if err := w.store.Components().Create(t.Context(), &model.Component{TenantID: worldTenant, ClusterID: row.ID, Component: "s3-reader"}); err != nil {
		t.Fatal(err)
	}

	spec := versionSpec("coredns")
	if err := w.svc.prepareVersions(t.Context(), row, spec); err != nil {
		t.Fatal(err)
	}
	if got := addonNames(spec); !slices.Equal(got, []string{"coredns", "eks-pod-identity-agent"}) {
		t.Errorf("add-ons = %v, want the agent kept for s3-reader", got)
	}

	// Without the component, nothing pulls it in.
	none := newWorld(t, interceptor.Funcs{}, nil, func(d *recon.Deps) { d.Platform = tenantCatalog{} })
	other := none.cluster(t)
	other.Imported = true
	spec = versionSpec("coredns")
	if err := none.svc.prepareVersions(t.Context(), other, spec); err != nil {
		t.Fatal(err)
	}
	if got := addonNames(spec); !slices.Equal(got, []string{"coredns"}) {
		t.Errorf("add-ons = %v, want coredns only", got)
	}
}

// An update of an imported cluster whose adopted EBS CSI driver keeps its
// IRSA role does not pull in the agent for it.
func TestPrepareVersionsPullsInNoAgentForAnIRSAAddon(t *testing.T) {
	row := &model.Cluster{Imported: true,
		Adoption: model.JSON(`{"addonRoles":{"aws-ebs-csi-driver":{"serviceAccountRoleArn":"arn:aws:iam::1:role/ebs"}}}`)}
	spec := versionSpec("coredns", "aws-ebs-csi-driver")
	if err := (&ClusterService{}).prepareVersions(context.Background(), row, spec); err != nil {
		t.Fatal(err)
	}
	if got := addonNames(spec); !slices.Equal(got, []string{"coredns", "aws-ebs-csi-driver"}) {
		t.Errorf("add-ons = %v, want no agent for an add-on on IRSA", got)
	}
}
