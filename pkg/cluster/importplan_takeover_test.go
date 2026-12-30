package cluster

import (
	"slices"
	"strings"
	"testing"

	awscwl "github.com/upbound/provider-aws/v2/apis/namespaced/cloudwatchlogs/v1beta1"
	awseks "github.com/upbound/provider-aws/v2/apis/namespaced/eks/v1beta1"
	awsiam "github.com/upbound/provider-aws/v2/apis/namespaced/iam/v1beta1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	awscloud "github.com/yindia/cluster-vending/pkg/cloud/aws"
	crossplaneaws "github.com/yindia/cluster-vending/pkg/crossplane/aws"
	cloudv1 "github.com/yindia/cluster-vending/pkg/gen/go/cloud/v1"
	"github.com/yindia/cluster-vending/pkg/kube"
)

const (
	platformRole = "arn:aws:iam::444455556666:role/provisioner"
	ebsAddon     = "aws-ebs-csi-driver"
	ebsRoleARN   = "arn:aws:iam::444455556666:role/tf-ebs-csi"
	ebsTrust     = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"pods.eks.amazonaws.com"},"Action":["sts:AssumeRole","sts:TagSession"],"Sid":"tf"}]}`
	olderIssuer  = "https://oidc.eks.us-east-1.amazonaws.com/id/OLDER"
)

// planWith is planOlder with the platform's provider role given; blocked
// plans are returned too.
func planWith(t *testing.T, found *awscloud.Cluster, principal string) ImportPlan {
	t.Helper()
	scheme, err := kube.Scheme()
	if err != nil {
		t.Fatal(err)
	}
	return PlanImport(ImportInput{Found: found, Name: "older", NodeGroup: "default", NetworkID: "0190a3d2-0000-7000-8000-000000000001", Region: "us-east-1",
		Subnets: []PrivateSubnet{{ID: "subnet-a", Zone: "use1-az1", Name: "a"}, {ID: "subnet-b", Zone: "use1-az2", Name: "b"}},
		Base:    crossplaneaws.ClusterPlan{Namespace: "tenant-a", Prefix: importPrefix, ClusterName: "older"}, Scheme: scheme,
		PlatformPrincipal: principal})
}

func lineOf(plan ImportPlan, kind, name string) *cloudv1.ImportedResource {
	for _, l := range plan.Lines {
		if l.GetKind() == kind && l.GetName() == name {
			return l
		}
	}
	return nil
}

func renderedNamed(p crossplaneaws.ClusterPlan, name string) client.Object {
	for _, obj := range crossplaneaws.ClusterResources(p) {
		if obj.GetName() == name {
			return obj
		}
	}
	return nil
}

// ebsCluster runs the EBS CSI driver as an EKS add-on, its controller's
// service account associated with a role of its own.
func ebsCluster(associated bool) *awscloud.Cluster {
	c := olderCluster(awscloud.Addon{Name: ebsAddon, Version: "v1.37.0-eksbuild.1"})
	if associated {
		c.PodIdentityAssociations = []awscloud.PodIdentityAssociation{{ID: "a-ebs", Namespace: "kube-system", ServiceAccount: "ebs-csi-controller-sa",
			RoleARN: ebsRoleARN, Role: awscloud.Role{Name: "tf-ebs-csi", ARN: ebsRoleARN, AssumeRolePolicy: ebsTrust,
				Tags: map[string]string{"team": "storage"}}}}
	}
	return c
}

// F4: an adopted add-on whose Pod Identity association has a role keeps
// it: the role is adopted under its name (retained, its trust as found),
// the association keeps pointing at it, and no platform role or policy
// attachment is added for the add-on.
func TestPlanImportKeepsAnAddonsExistingPodIdentityRole(t *testing.T) {
	plan := planWith(t, ebsCluster(true), "")
	if plan.Blocked() {
		t.Fatalf("blocked: %v", plan.Lines)
	}
	if got := plan.Adoption.AddonRoles[ebsAddon]; got.RoleName != "tf-ebs-csi" || got.RoleTrust != ebsTrust {
		t.Fatalf("adopted add-on role = %+v, want tf-ebs-csi with its trust", got)
	}
	roleName := importPrefix + "-ebs-csi-role"
	role := lineOf(plan, "Role", roleName)
	if role == nil || role.GetExternalName() != "tf-ebs-csi" || role.GetDisposition() == cloudv1.Disposition_DISPOSITION_WILL_CREATE ||
		!strings.Contains(role.GetDetail(), "existing role is kept") {
		t.Errorf("role line = %v, want tf-ebs-csi adopted and kept", role)
	}
	assoc := lineOf(plan, "PodIdentityAssociation", importPrefix+"-ebs-csi-identity")
	if assoc == nil || assoc.GetExternalName() != "a-ebs" || !strings.Contains(assoc.GetDetail(), "tf-ebs-csi") {
		t.Errorf("association line = %v, want it adopted, keeping role tf-ebs-csi", assoc)
	}
	for _, l := range plan.Lines {
		if l.GetDisposition() == cloudv1.Disposition_DISPOSITION_WILL_CREATE && strings.HasPrefix(l.GetName(), importPrefix+"-ebs-csi-") {
			t.Errorf("WILL_CREATE %s %s: the add-on keeps its own role", l.GetKind(), l.GetName())
		}
		if l.GetKind() == "PodIdentityAssociation" && l.GetDisposition() == cloudv1.Disposition_DISPOSITION_CARRIED_OVER {
			t.Errorf("association carried over as well: %v", l)
		}
	}

	render := takeoverRender(plan)
	r, ok := renderedNamed(render, roleName).(*awsiam.Role)
	if !ok {
		t.Fatalf("takeover renders no role %s", roleName)
	}
	if r.GetAnnotations()[crossplaneaws.ExternalNameAnnotation] != "tf-ebs-csi" || r.GetAnnotations()[crossplaneaws.RetainAnnotation] != "true" ||
		ptr.Deref(r.Spec.ForProvider.AssumeRolePolicy, "") != ebsTrust {
		t.Errorf("takeover role = %v trust %s, want tf-ebs-csi, retained, its own trust", r.GetAnnotations(), ptr.Deref(r.Spec.ForProvider.AssumeRolePolicy, ""))
	}
	if renderedNamed(render, importPrefix+"-ebs-csi-policy") != nil {
		t.Error("takeover attaches the platform's policy to the add-on's own role")
	}
	a, ok := renderedNamed(render, importPrefix+"-ebs-csi-identity").(*awseks.PodIdentityAssociation)
	if !ok || a.Spec.ForProvider.RoleArnRef == nil || a.Spec.ForProvider.RoleArnRef.Name != roleName {
		t.Errorf("takeover association = %+v, want it to refer to the adopted role", a)
	}
}

// F4: an add-on with no association gets the platform's role, as before.
func TestPlanImportCreatesTheAddonRoleWithoutAnAssociation(t *testing.T) {
	plan := planWith(t, ebsCluster(false), "")
	if plan.Blocked() {
		t.Fatalf("blocked: %v", plan.Lines)
	}
	if _, ok := plan.Adoption.AddonRoles[ebsAddon]; ok {
		t.Errorf("adoption has a role for %s: %+v", ebsAddon, plan.Adoption.AddonRoles)
	}
	for _, name := range []string{"-ebs-csi-role", "-ebs-csi-policy", "-ebs-csi-identity"} {
		if l := lineOf(plan, map[string]string{"-ebs-csi-role": "Role", "-ebs-csi-policy": "RolePolicyAttachment",
			"-ebs-csi-identity": "PodIdentityAssociation"}[name], importPrefix+name); l.GetDisposition() != cloudv1.Disposition_DISPOSITION_WILL_CREATE {
			t.Errorf("%s line = %v, want WILL_CREATE", name, l)
		}
	}
}

// F4: an add-on on IRSA keeps its serviceAccountRoleArn at the takeover,
// and gets no Pod Identity role or association on top.
func TestPlanImportKeepsAnAddonsIRSARole(t *testing.T) {
	found := ebsCluster(false)
	found.Addons[0].ServiceAccountRoleARN = ebsRoleARN
	plan := planWith(t, found, "")
	if plan.Blocked() {
		t.Fatalf("blocked: %v", plan.Lines)
	}
	if got := plan.Adoption.AddonRoles[ebsAddon]; got.ServiceAccountRoleARN != ebsRoleARN {
		t.Fatalf("adopted add-on role = %+v, want the IRSA role", got)
	}
	l := lineOf(plan, "Addon", importPrefix+"-addon-"+ebsAddon)
	if l == nil || strings.Contains(l.GetDetail(), "serviceAccountRoleArn:") || !strings.Contains(l.GetDetail(), ebsRoleARN) {
		t.Errorf("add-on line = %v, want its IRSA role kept, unchanged", l)
	}
	for _, l := range plan.Lines {
		if strings.HasPrefix(l.GetName(), importPrefix+"-ebs-csi-") {
			t.Errorf("plan line %s %s: an IRSA add-on gets no Pod Identity setup", l.GetKind(), l.GetName())
		}
	}
	render := takeoverRender(plan)
	addon, ok := renderedNamed(render, importPrefix+"-addon-"+ebsAddon).(*awseks.Addon)
	if !ok || ptr.Deref(addon.Spec.ForProvider.ServiceAccountRoleArn, "") != ebsRoleARN {
		t.Errorf("takeover add-on = %+v, want serviceAccountRoleArn %s", addon, ebsRoleARN)
	}
	for _, obj := range crossplaneaws.ClusterResources(render) {
		if strings.HasPrefix(obj.GetName(), importPrefix+"-ebs-csi-") {
			t.Errorf("takeover renders %T %s for an IRSA add-on", obj, obj.GetName())
		}
	}
	// On IRSA it needs no Pod Identity agent: none is pulled in.
	if slices.ContainsFunc(plan.Spec.GetAws().GetAddons(), func(a *cloudv1.AwsAddon) bool { return a.GetName() == crossplaneaws.PodIdentityAgent }) {
		t.Errorf("spec add-ons %v pull in %s for an IRSA add-on", plan.Spec.GetAws().GetAddons(), crossplaneaws.PodIdentityAgent)
	}
	if l := lineOf(plan, "Addon", importPrefix+"-addon-"+crossplaneaws.PodIdentityAgent); l != nil {
		t.Errorf("plan line %v for the agent, want none", l)
	}
}

// An IRSA add-on next to one on Pod Identity: the agent is pulled in,
// needed by the Pod Identity one only.
func TestPlanImportAgentNeededOnlyByPodIdentityAddons(t *testing.T) {
	found := olderCluster(awscloud.Addon{Name: ebsAddon, Version: "v1.37.0-eksbuild.1", ServiceAccountRoleARN: ebsRoleARN},
		awscloud.Addon{Name: "aws-efs-csi-driver", Version: "v2.1.0-eksbuild.1"})
	plan := planWith(t, found, "")
	if plan.Blocked() {
		t.Fatalf("blocked: %v", plan.Lines)
	}
	l := lineOf(plan, "Addon", importPrefix+"-addon-"+crossplaneaws.PodIdentityAgent)
	if l == nil || l.GetDisposition() != cloudv1.Disposition_DISPOSITION_WILL_CREATE ||
		!strings.Contains(l.GetDetail(), "needed by aws-efs-csi-driver (Pod Identity)") {
		t.Errorf("agent line = %v, want WILL_CREATE needed by aws-efs-csi-driver only", l)
	}
}

// F4: the role of an add-on's association that cannot be read is not
// adopted blindly: the plan says why it blocks.
func TestPlanImportBlocksOnAnUnreadableAddonRole(t *testing.T) {
	found := ebsCluster(true)
	found.PodIdentityAssociations[0].Role = awscloud.Role{}
	found.PodIdentityAssociations[0].RoleUnreadable = "access denied"
	plan := planWith(t, found, "")
	if !plan.Blocked() {
		t.Fatal("plan not blocked")
	}
	if l := lineOf(plan, "Role", ""); l == nil || l.GetExternalName() != ebsRoleARN || !strings.Contains(l.GetDetail(), "access denied") {
		t.Errorf("blocking line = %v", plan.Lines)
	}
}

// F5: an imported cluster without an access entry for the platform's
// provider role gets an admin one at the takeover; one it has is adopted
// like any entry, and nothing is added.
func TestPlanImportGivesThePlatformAccess(t *testing.T) {
	plan := planWith(t, olderCluster(), platformRole)
	if plan.Blocked() {
		t.Fatalf("blocked: %v", plan.Lines)
	}
	if plan.Adoption.PlatformAdmin != platformRole {
		t.Errorf("adoption platform admin = %q", plan.Adoption.PlatformAdmin)
	}
	entry := lineOf(plan, "AccessEntry", importPrefix+"-platform-admin")
	policy := lineOf(plan, "AccessPolicyAssociation", importPrefix+"-platform-admin-policy")
	for _, l := range []*cloudv1.ImportedResource{entry, policy} {
		if l.GetDisposition() != cloudv1.Disposition_DISPOSITION_WILL_CREATE || !strings.Contains(l.GetDetail(), platformRole) ||
			!strings.Contains(l.GetDetail(), "Kubernetes API") {
			t.Errorf("platform access line = %v, want WILL_CREATE saying why", l)
		}
	}
	e, ok := renderedNamed(takeoverRender(plan), importPrefix+"-platform-admin").(*awseks.AccessEntry)
	if !ok || ptr.Deref(e.Spec.ForProvider.PrincipalArn, "") != platformRole {
		t.Errorf("takeover access entry = %+v", e)
	}

	found := olderCluster()
	found.AccessEntries = []awscloud.AccessEntry{{PrincipalARN: platformRole, Type: "STANDARD",
		Policies: []awscloud.AccessPolicy{{PolicyARN: "arn:aws:eks::aws:cluster-access-policy/AmazonEKSClusterAdminPolicy", Scope: "cluster"}}}}
	plan = planWith(t, found, platformRole)
	if plan.Adoption.PlatformAdmin != "" || lineOf(plan, "AccessEntry", importPrefix+"-platform-admin") != nil {
		t.Errorf("entry of the platform added though the cluster has one: %q", plan.Adoption.PlatformAdmin)
	}
	adopted := false
	for _, l := range plan.Lines {
		if l.GetKind() == "AccessEntry" && l.GetExternalName() == "older:"+platformRole {
			adopted = l.GetDisposition() != cloudv1.Disposition_DISPOSITION_WILL_CREATE
		}
	}
	if !adopted {
		t.Errorf("the platform's existing entry is not adopted: %v", plan.Lines)
	}
}

// F5: EKS refuses access entries on a CONFIG_MAP cluster, which the
// platform needs: the plan blocks with the reason. API_AND_CONFIG_MAP is
// fine.
func TestPlanImportBlocksAConfigMapCluster(t *testing.T) {
	found := olderCluster()
	found.AuthenticationMode = "CONFIG_MAP"
	plan := planWith(t, found, platformRole)
	if !plan.Blocked() {
		t.Fatal("CONFIG_MAP cluster not blocked")
	}
	blocking := ""
	for _, l := range plan.Lines {
		if l.GetDisposition() == cloudv1.Disposition_DISPOSITION_BLOCKING {
			blocking += l.GetDetail()
		}
	}
	if !strings.Contains(blocking, "CONFIG_MAP") || !strings.Contains(blocking, "API_AND_CONFIG_MAP") || !strings.Contains(blocking, "access entries") {
		t.Errorf("blocking detail %q, want the mode, why and what to switch to", blocking)
	}
	found.AuthenticationMode = "API_AND_CONFIG_MAP"
	if plan := planWith(t, found, platformRole); plan.Blocked() {
		t.Errorf("API_AND_CONFIG_MAP blocked: %v", plan.Lines)
	}
}

// F8: an imported cluster without an IAM OIDC provider gets one at the
// takeover, under the platform's name, so IRSA roles work; one it has is
// carried over as before.
func TestPlanImportCreatesAMissingOIDCProvider(t *testing.T) {
	found := olderCluster()
	found.OIDCIssuer = olderIssuer
	plan := planWith(t, found, "")
	if plan.Blocked() {
		t.Fatalf("blocked: %v", plan.Lines)
	}
	if !plan.Spec.GetAws().GetIrsa() {
		t.Error("spec.aws.irsa not on")
	}
	l := lineOf(plan, "OpenIDConnectProvider", importPrefix+"-oidc")
	if l.GetDisposition() != cloudv1.Disposition_DISPOSITION_WILL_CREATE || !strings.Contains(l.GetDetail(), "IRSA") {
		t.Errorf("OIDC provider line = %v, want WILL_CREATE for IRSA", l)
	}
	render := takeoverRender(plan)
	render.OIDCIssuer = olderIssuer
	p, ok := renderedNamed(render, importPrefix+"-oidc").(*awsiam.OpenIDConnectProvider)
	if !ok || ptr.Deref(p.Spec.ForProvider.URL, "") != olderIssuer {
		t.Errorf("takeover OIDC provider = %+v", p)
	}

	found.OIDCProviderARN = "arn:aws:iam::444455556666:oidc-provider/oidc.eks.us-east-1.amazonaws.com/id/OLDER"
	plan = planWith(t, found, "")
	if plan.Spec.GetAws().Irsa != nil {
		t.Error("spec.aws.irsa set for a cluster that has its provider")
	}
	if l := lineOf(plan, "OpenIDConnectProvider", importPrefix+"-oidc"); l.GetDisposition() != cloudv1.Disposition_DISPOSITION_CARRIED_OVER {
		t.Errorf("existing OIDC provider line = %v, want CARRIED_OVER", l)
	}
	// A provider list that could not be read creates nothing.
	found.OIDCProviderARN, found.OIDCProviderUnreadable = "", "access denied"
	if plan := planWith(t, found, ""); plan.Spec.GetAws().Irsa != nil || lineOf(plan, "OpenIDConnectProvider", importPrefix+"-oidc") != nil {
		t.Errorf("unreadable providers: irsa %v", plan.Spec.GetAws().Irsa)
	}
}

// F10: the control plane's log group a cluster is imported with is kept
// when the cluster is deleted, and the plan says so.
func TestPlanImportKeepsTheLogGroupOnDelete(t *testing.T) {
	found := olderCluster()
	found.LogGroup = &awscloud.LogGroup{Name: "/aws/eks/older/cluster", RetentionDays: 30}
	plan := planWith(t, found, "")
	l := lineOf(plan, "Group", importPrefix+"-logs")
	if l.GetDisposition() != cloudv1.Disposition_DISPOSITION_CARRIED_OVER || !strings.Contains(l.GetDetail(), "kept when the cluster is deleted") {
		t.Errorf("log group line = %v", l)
	}
	for _, obj := range plan.Objects {
		if g, ok := obj.(*awscwl.Group); ok && g.GetAnnotations()[crossplaneaws.RetainAnnotation] != "true" {
			t.Errorf("log group %s not retained: %v", g.Name, g.GetAnnotations())
		}
	}
}
