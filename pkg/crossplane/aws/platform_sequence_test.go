package aws_test

import (
	"context"
	"strings"
	"testing"

	protectionv1beta1 "github.com/crossplane/crossplane/apis/v2/protection/v1beta1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	crossplaneaws "github.com/yindia/cluster-vending/pkg/crossplane/aws"
	"github.com/yindia/cluster-vending/pkg/crossplane/sequence"
)

// A component of a higher sequence waits for the last Release of every
// component of a lower sequence (Ready and deployed), and keeps it with a
// Usage; a component of the same sequence does not.
func TestPlatformSetWaitsForLowerSequences(t *testing.T) {
	c := clusterPlanForNames()
	plan := crossplaneaws.PlatformPlan{Namespace: c.Namespace, TenantID: c.TenantID, ClusterID: c.ClusterID, ClusterPrefix: c.Prefix,
		Components: []crossplaneaws.PlatformComponentPlan{
			{Name: "karp", Namespace: "k", Sequence: 0, Main: crossplaneaws.HelmReleasePlan{Name: "karp", Chart: chart("karp", "1")}},
			{Name: "one", Namespace: "o", Sequence: 100, Main: crossplaneaws.HelmReleasePlan{Name: "one", Chart: chart("one", "1")}},
			{Name: "two", Namespace: "t", Sequence: 100, Main: crossplaneaws.HelmReleasePlan{Name: "two", Chart: chart("two", "1")}},
		}}

	set := crossplaneaws.PlatformSet(plan)

	after := map[string]int{}
	pairs := map[string]bool{}
	for _, item := range set {
		switch o := item.Object.(type) {
		case *unstructured.Unstructured:
			after[strings.TrimPrefix(o.GetName(), plan.ClusterPrefix+"-")] = len(item.After)
		case *protectionv1beta1.Usage:
			if o.Spec.By.Kind == "Release" {
				pairs[strings.TrimPrefix(o.Spec.Of.ResourceRef.Name, plan.ClusterPrefix+"-")+"<-"+strings.TrimPrefix(o.Spec.By.ResourceRef.Name, plan.ClusterPrefix+"-")] = true
			}
		}
	}
	if after["karp"] != 1 || after["one"] != 3 || after["two"] != 3 {
		t.Errorf("conditions karp/one/two = %d/%d/%d, want 1/3/3", after["karp"], after["one"], after["two"])
	}
	if !pairs["karp<-one"] || !pairs["karp<-two"] || len(pairs) != 2 {
		t.Errorf("usages %v", pairs)
	}
}

// OrderByRequires (the component walk orders the components): a component
// waits for the components it requires only, not for a lower sequence.
// The Usages that order the deletion stay, each written once the owner
// has both of its Releases.
func TestPlatformSetOrderByRequiresIgnoresSequence(t *testing.T) {
	c := clusterPlanForNames()
	plan := crossplaneaws.PlatformPlan{Namespace: c.Namespace, TenantID: c.TenantID, ClusterID: c.ClusterID, ClusterPrefix: c.Prefix,
		OrderByRequires: true, ReleaseGate: func(context.Context, *unstructured.Unstructured) sequence.Decision { return sequence.Decision{} },
		Components: []crossplaneaws.PlatformComponentPlan{
			{Name: "karp", Namespace: "k", Sequence: 0, Main: crossplaneaws.HelmReleasePlan{Name: "karp", Chart: chart("karp", "1")}},
			{Name: "one", Namespace: "o", Sequence: 100, Main: crossplaneaws.HelmReleasePlan{Name: "one", Chart: chart("one", "1")}},
			{Name: "two", Namespace: "t", Sequence: 100, Requires: []string{"one"}, Main: crossplaneaws.HelmReleasePlan{Name: "two", Chart: chart("two", "1")}},
		}}

	set := crossplaneaws.PlatformSet(plan)

	after := map[string]int{}
	usages := map[string]sequence.Item{}
	for _, item := range set {
		switch o := item.Object.(type) {
		case *unstructured.Unstructured:
			after[strings.TrimPrefix(o.GetName(), plan.ClusterPrefix+"-")] = len(item.After)
		case *protectionv1beta1.Usage:
			if o.Spec.By.Kind == "Release" {
				usages[strings.TrimPrefix(o.Spec.Of.ResourceRef.Name, plan.ClusterPrefix+"-")+"<-"+strings.TrimPrefix(o.Spec.By.ResourceRef.Name, plan.ClusterPrefix+"-")] = item
			}
		}
	}
	if after["karp"] != 1 || after["one"] != 1 || after["two"] != 3 {
		t.Errorf("conditions karp/one/two = %d/%d/%d, want 1/1/3", after["karp"], after["one"], after["two"])
	}
	if len(usages) != 3 {
		t.Fatalf("usages %v, want karp<-one, karp<-two, one<-two", usages)
	}
	u, ok := usages["karp<-one"]
	if !ok || u.Build == nil {
		t.Fatalf("karp<-one: %+v", u)
	}
	onlyOne := ownedSet{crossplaneaws.HelmReleaseObjectName(plan.ClusterPrefix, "one"): true}
	if obj, waits, err := u.Build(t.Context(), onlyOne); err != nil || obj != nil || !strings.Contains(waits, "karp") {
		t.Errorf("karp<-one with only one written: %v %q %v, want a wait for karp", obj, waits, err)
	}
	both := ownedSet{crossplaneaws.HelmReleaseObjectName(plan.ClusterPrefix, "one"): true, crossplaneaws.HelmReleaseObjectName(plan.ClusterPrefix, "karp"): true}
	if obj, waits, err := u.Build(t.Context(), both); err != nil || obj == nil || waits != "" {
		t.Errorf("karp<-one with both written: %v %q %v, want the Usage", obj, waits, err)
	}
}

// ownedSet is an Observed whose owner has the objects named in it.
type ownedSet map[string]bool

func (o ownedSet) Owned(obj client.Object) bool { return o[obj.GetName()] }

func (ownedSet) Get(context.Context, client.Object) (bool, error)   { return false, nil }
func (ownedSet) Ready(context.Context, client.Object) (bool, error) { return false, nil }
