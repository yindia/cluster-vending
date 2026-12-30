package cluster

import (
	"slices"
	"strings"
	"testing"

	awscloud "github.com/yindia/cluster-vending/pkg/cloud/aws"
	crossplaneaws "github.com/yindia/cluster-vending/pkg/crossplane/aws"
	cloudv1 "github.com/yindia/cluster-vending/pkg/gen/go/cloud/v1"
)

// The takeover of a Terraform cluster that runs the EBS CSI driver with a
// role of its own, and has no access entry for the platform's provider
// role (the world account's identity): the add-on keeps its role, the
// platform gets admin access, and the log group stays without Delete.
func TestTakeOverKeepsAddonRolesAndGivesThePlatformAccess(t *testing.T) {
	const ebsRole = "arn:aws:iam::444455556666:role/tf-ebs-csi"
	found := terraformCluster()
	found.Addons = append(found.Addons, awscloud.Addon{Name: "aws-ebs-csi-driver", Version: "v1.37.0-eksbuild.1"})
	found.PodIdentityAssociations = append(found.PodIdentityAssociations, awscloud.PodIdentityAssociation{ID: "a-ebs",
		Namespace: "kube-system", ServiceAccount: "ebs-csi-controller-sa", RoleARN: ebsRole,
		Role: awscloud.Role{Name: "tf-ebs-csi", ARN: ebsRole, AssumeRolePolicy: `{"Statement":[{"Sid":"tf"}]}`}})
	w := importWorld(t, found)
	c := importTF(t, w)
	if blocking := linesBy(c, cloudv1.Disposition_DISPOSITION_BLOCKING); len(blocking) != 0 {
		t.Fatalf("blocked: %v", keys(blocking))
	}
	prefix := crossplaneaws.ClusterPrefix(worldTenant, c.GetId(), "tf")
	created := linesBy(c, cloudv1.Disposition_DISPOSITION_WILL_CREATE)
	if created["AccessEntry/"+prefix+"-platform-admin"] == nil || created["AccessPolicyAssociation/"+prefix+"-platform-admin-policy"] == nil {
		t.Errorf("no WILL_CREATE platform access in %v", keys(created))
	}
	for k := range created {
		if strings.HasPrefix(k, "Role/"+prefix+"-ebs-csi") || strings.HasPrefix(k, "RolePolicyAttachment/"+prefix+"-ebs-csi") {
			t.Errorf("WILL_CREATE %s: the add-on keeps its role", k)
		}
	}

	if _, err := w.svc.TakeOverCluster(t.Context(), &cloudv1.TakeOverClusterRequest{TenantId: worldTenant, ClusterId: c.GetId(),
		AcknowledgeNotImported: true}); err != nil {
		t.Fatal(err)
	}
	reconcile(t, w, c.GetId())
	after := objectsOf(t, w, c.GetId())
	if after["AccessEntry/"+prefix+"-platform-admin"] == nil {
		t.Errorf("platform access entry not created at the takeover")
	}
	role := after["Role/"+prefix+"-ebs-csi-role"]
	if role == nil || role.GetAnnotations()[crossplaneaws.ExternalNameAnnotation] != "tf-ebs-csi" ||
		role.GetAnnotations()[crossplaneaws.RetainAnnotation] != "true" {
		t.Errorf("add-on role after the takeover = %v", role)
	}
	if after["RolePolicyAttachment/"+prefix+"-ebs-csi-policy"] != nil {
		t.Error("the platform's policy was attached to the add-on's own role")
	}
	logs := after["Group/"+prefix+"-logs"]
	if logs == nil || slices.Contains(policies(logs), "Delete") || slices.Contains(policies(logs), "*") {
		t.Errorf("log group after the takeover: %v", logs)
	}
}
