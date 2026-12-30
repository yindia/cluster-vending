package aws_test

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	awseks "github.com/upbound/provider-aws/v2/apis/namespaced/eks/v1beta1"
	awsiam "github.com/upbound/provider-aws/v2/apis/namespaced/iam/v1beta1"
	"k8s.io/utils/ptr"

	crossplaneaws "github.com/yindia/cluster-vending/pkg/crossplane/aws"
)

const (
	ebs        = "aws-ebs-csi-driver"
	ebsIRSA    = "arn:aws:iam::444455556666:role/tf-ebs-irsa"
	adminRole  = "arn:aws:iam::444455556666:role/provisioner"
	ebsTrustTF = `{"Version":"2012-10-17","Statement":[{"Sid":"tf"}]}`
)

func importedPlan() crossplaneaws.ClusterPlan {
	p := clusterPlan()
	p.ClusterRoleName, p.NodeRoleName = "tf-cluster", "tf-node"
	p.Addons = []crossplaneaws.AddonPlan{{Name: "coredns"}, {Name: ebs}}
	return p
}

// An adopted add-on whose association has its own role renders that role
// under its IAM name, retained and with its trust, and no platform policy
// attachment; the association refers to it.
func TestAdoptedAddonPodIdentityRole(t *testing.T) {
	p := importedPlan()
	p.AddonRoles = map[string]crossplaneaws.AddonRole{ebs: {RoleName: "tf-ebs", RoleTrust: ebsTrustTF}}
	objects := byName(crossplaneaws.ClusterResources(p))
	role, ok := objects["prod-1a2b3c4d-ebs-csi-role"].(*awsiam.Role)
	if !ok {
		t.Fatal("no add-on role")
	}
	if role.Annotations[crossplaneaws.ExternalNameAnnotation] != "tf-ebs" || role.Annotations[crossplaneaws.RetainAnnotation] != "true" ||
		ptr.Deref(role.Spec.ForProvider.AssumeRolePolicy, "") != ebsTrustTF {
		t.Errorf("add-on role = %v, trust %s", role.Annotations, ptr.Deref(role.Spec.ForProvider.AssumeRolePolicy, ""))
	}
	if objects["prod-1a2b3c4d-ebs-csi-policy"] != nil {
		t.Error("platform policy attached to the add-on's own role")
	}
	a, ok := objects["prod-1a2b3c4d-ebs-csi-identity"].(*awseks.PodIdentityAssociation)
	if !ok || a.Spec.ForProvider.RoleArnRef.Name != role.Name {
		t.Errorf("association = %+v", a)
	}
}

// An adopted add-on on IRSA keeps its serviceAccountRoleArn and renders no
// Pod Identity setup.
func TestAdoptedAddonIRSARole(t *testing.T) {
	p := importedPlan()
	p.AddonRoles = map[string]crossplaneaws.AddonRole{ebs: {ServiceAccountRoleARN: ebsIRSA}}
	objects := byName(crossplaneaws.ClusterResources(p))
	addon, ok := objects["prod-1a2b3c4d-addon-"+ebs].(*awseks.Addon)
	if !ok || ptr.Deref(addon.Spec.ForProvider.ServiceAccountRoleArn, "") != ebsIRSA {
		t.Errorf("add-on = %+v", addon)
	}
	for name := range objects {
		if strings.HasPrefix(name, "prod-1a2b3c4d-ebs-csi-") {
			t.Errorf("renders %s for an IRSA add-on", name)
		}
	}
	if coredns := objects["prod-1a2b3c4d-addon-coredns"].(*awseks.Addon); coredns.Spec.ForProvider.ServiceAccountRoleArn != nil {
		t.Error("another add-on got the role")
	}
}

// The platform's admin access entry of an imported cluster.
func TestPlatformAdminAccessEntry(t *testing.T) {
	p := importedPlan()
	p.PlatformAdmin = adminRole
	objects := byName(crossplaneaws.ClusterResources(p))
	e, ok := objects["prod-1a2b3c4d-platform-admin"].(*awseks.AccessEntry)
	if !ok || ptr.Deref(e.Spec.ForProvider.PrincipalArn, "") != adminRole || ptr.Deref(e.Spec.ForProvider.Type, "") != "STANDARD" {
		t.Errorf("platform entry = %+v", e)
	}
	pol, ok := objects["prod-1a2b3c4d-platform-admin-policy"].(*awseks.AccessPolicyAssociation)
	if !ok || !strings.HasSuffix(ptr.Deref(pol.Spec.ForProvider.PolicyArn, ""), "/AmazonEKSClusterAdminPolicy") ||
		ptr.Deref(pol.Spec.ForProvider.AccessScope.Type, "") != "cluster" {
		t.Errorf("platform policy = %+v", pol)
	}
}

// A cluster the platform created renders exactly what it rendered before
// the adoption fields: they are zero, and a stored adoption without them
// reads back the same.
func TestCreatedClustersRenderNoAdoptionObjects(t *testing.T) {
	before := crossplaneaws.ClusterResources(clusterPlan())
	p := clusterPlan()
	p.AddonRoles, p.PlatformAdmin = nil, ""
	if after := crossplaneaws.ClusterResources(p); !reflect.DeepEqual(before, after) {
		t.Error("render changed")
	}
	for _, obj := range before {
		if strings.Contains(obj.GetName(), "platform-admin") {
			t.Errorf("created cluster renders %s", obj.GetName())
		}
	}
	raw, err := json.Marshal(crossplaneaws.Adoption{})
	if err != nil || string(raw) != "{}" {
		t.Errorf("empty adoption = %s, %v", raw, err)
	}
}
