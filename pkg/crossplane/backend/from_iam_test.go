package backend

import (
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/yindia/cluster-vending/pkg/component"
	contract "github.com/yindia/cluster-vending/pkg/component/backend"
	"github.com/yindia/cluster-vending/pkg/crossplane"
	crossplaneaws "github.com/yindia/cluster-vending/pkg/crossplane/aws"
)

func iamPlan(access string) crossplaneaws.ComponentIAMPlan {
	return crossplaneaws.ComponentIAMPlan{Namespace: "tenant-t1", ProviderConfigName: "pc", TenantID: "t1", ClusterID: "c1",
		ClusterName: "prod", ClusterPrefix: "t1-prod", Region: "eu-west-1", Tags: map[string]string{"team": "a"},
		Component: "external-dns", Access: access, Policy: `{"Version":"2012-10-17"}`,
		ManagedPolicyARNs: []string{"arn:aws:iam::aws:policy/ReadOnly"},
		ServiceAccounts:   []crossplaneaws.ServiceAccountPlan{{Namespace: "dns", Name: "external-dns"}},
		OIDCProviderARN:   "arn:aws:iam::123456789012:oidc-provider/oidc.eks.eu-west-1.amazonaws.com/id/X"}
}

// The component's objects are what ComponentIAMSet applies today (its
// objects, protected: the stateful ones without Delete), in its order, with
// apiVersion and kind; every one carries the selector, and Owns has every
// kind either access mode renders.
func TestFromIAMPlanIsTodaysObjects(t *testing.T) {
	for access, kinds := range map[string]string{
		crossplaneaws.ComponentAccessIRSA: "Policy,Role,RolePolicyAttachment,RolePolicyAttachment,Usage,Usage,Usage",
		crossplaneaws.ComponentAccessPodIdentity: "Policy,Role,RolePolicyAttachment,RolePolicyAttachment,PodIdentityAssociation," +
			"Usage,Usage,Usage,Usage,Usage",
	} {
		t.Run(access, func(t *testing.T) {
			p := iamPlan(access)
			c, err := FromIAMPlan(p)
			if err != nil {
				t.Fatal(err)
			}
			if c.Name != component.CloudResourcesNode("external-dns") || c.Kind != contract.KindCrossplane {
				t.Errorf("name %s kind %s", c.Name, c.Kind)
			}
			want := crossplaneaws.ComponentIAMSet(p).Objects()
			if len(c.Objects) != len(want) {
				t.Fatalf("%d objects, today %d", len(c.Objects), len(want))
			}
			var got []string
			for i, u := range c.Objects {
				got = append(got, u.GetKind())
				typed, err := runtime.DefaultUnstructuredConverter.ToUnstructured(want[i])
				if err != nil {
					t.Fatal(err)
				}
				w := &unstructured.Unstructured{Object: typed}
				unstructured.RemoveNestedField(w.Object, "metadata", "creationTimestamp")
				unstructured.RemoveNestedField(w.Object, "status")
				w.SetGroupVersionKind(u.GroupVersionKind())
				if !reflect.DeepEqual(u.Object, w.Object) {
					t.Errorf("object %d %s:\n%v\ntoday\n%v", i, u.GetName(), u.Object, w.Object)
				}
				if u.GetAPIVersion() == "" || u.GetName() != want[i].GetName() {
					t.Errorf("object %d: apiVersion %q name %q", i, u.GetAPIVersion(), u.GetName())
				}
				if k := u.GetKind(); k == "Role" || k == "Policy" {
					policies, _, _ := unstructured.NestedStringSlice(u.Object, "spec", "managementPolicies")
					if len(policies) == 0 || slices.Contains(policies, "Delete") || slices.Contains(policies, "*") {
						t.Errorf("%s %s managementPolicies %v: want it protected from deletion", k, u.GetName(), policies)
					}
				}
				for k, v := range c.Selector {
					if u.GetLabels()[k] != v {
						t.Errorf("%s %s lacks label %s=%s", u.GetKind(), u.GetName(), k, v)
					}
				}
			}
			if g := strings.Join(got, ","); g != kinds {
				t.Errorf("kinds %s, want %s", g, kinds)
			}
			if !reflect.DeepEqual(c.Selector, crossplane.ComponentLabels("t1", "c1", "external-dns")) {
				t.Errorf("selector %v", c.Selector)
			}
			var owns []string
			for _, gvk := range c.Owns {
				owns = append(owns, gvk.Kind)
			}
			if g := strings.Join(owns, ","); g != "PodIdentityAssociation,Policy,Role,RolePolicyAttachment,Usage" {
				t.Errorf("owns %s", g)
			}
		})
	}
}

// A component with only a role still owns every kind, so a policy it drops
// is pruned.
func TestFromIAMPlanOwnsWhatItHasNot(t *testing.T) {
	p := iamPlan(crossplaneaws.ComponentAccessPodIdentity)
	p.Policy, p.ManagedPolicyARNs, p.ServiceAccounts = "", nil, nil
	c, err := FromIAMPlan(p)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Objects) != 1 || c.Objects[0].GetKind() != "Role" || len(c.Owns) != 5 {
		t.Errorf("objects %d owns %v", len(c.Objects), c.Owns)
	}
}

// An IRSA plan without its OIDC provider's ARN is refused, not rendered
// without its role; a pod identity plan needs none.
func TestFromIAMPlanRefusesIRSAWithoutARN(t *testing.T) {
	p := iamPlan(crossplaneaws.ComponentAccessIRSA)
	p.OIDCProviderARN = ""
	_, err := FromIAMPlan(p)
	if !errors.Is(err, errNoOIDCProviderARN) || !strings.Contains(err.Error(), "external-dns/cloud-resources") {
		t.Errorf("err = %v", err)
	}
	p.Access = crossplaneaws.ComponentAccessPodIdentity
	if _, err := FromIAMPlan(p); err != nil {
		t.Errorf("pod identity: %v", err)
	}
}

func TestCarriesLabels(t *testing.T) {
	sel := map[string]string{"a": "1", "b": "2"}
	for _, tt := range []struct {
		labels map[string]string
		want   bool
	}{
		{map[string]string{"a": "1", "b": "2", "c": "3"}, true},
		{map[string]string{"a": "1"}, false},
		{map[string]string{"a": "1", "b": "x"}, false},
		{nil, false},
	} {
		if got := carriesLabels(tt.labels, sel); got != tt.want {
			t.Errorf("%v: %v", tt.labels, got)
		}
	}
}
