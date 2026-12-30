package backend

import (
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/yindia/cluster-vending/pkg/component"
	contract "github.com/yindia/cluster-vending/pkg/component/backend"
	"github.com/yindia/cluster-vending/pkg/crossplane"
	crossplaneaws "github.com/yindia/cluster-vending/pkg/crossplane/aws"
	"github.com/yindia/cluster-vending/pkg/dag"
)

// withCompanion is c with a companion chart.
func withCompanion(c contract.Component, name string) contract.Component {
	spec := *c.Helm
	spec.Companions = append(slices.Clone(spec.Companions), contract.HelmCompanion{Name: name, Version: "0.3.0",
		Chart: contract.HelmChart{Repository: "https://charts.example.com", Name: name}})
	c.Helm = &spec
	return c
}

// liveReleases are the world's Release objects of a component.
func liveReleases(t *testing.T, w world, h *Helm, name string) []*unstructured.Unstructured {
	t.Helper()
	live, err := h.list(t.Context(), reachable, name)
	if err != nil {
		t.Fatal(err)
	}
	var out []*unstructured.Unstructured
	for _, u := range live {
		out = append(out, u)
	}
	return out
}

// A component the cluster no longer wants, read back from its live
// Releases, renders the same Release names as it was installed with, and
// its Delete takes the companion, then the chart, then the CRDs.
func TestFromReleasesDeletesLikeTheInstalledComponent(t *testing.T) {
	w, h := newEnv(t)
	ctx := t.Context()
	installed := withCompanion(withCRDs(helmComponent("istio")), "istio-gateway")
	for range 3 {
		must(t, h.Update(ctx, reachable, installed))
		must(t, w.Settle(ctx))
	}
	if s, err := h.Status(ctx, reachable, installed); err != nil || s.State != dag.Ready {
		t.Fatalf("installed: %+v %v", s, err)
	}

	removed, err := FromReleases("istio", liveReleases(t, w, h, "istio"))
	if err != nil {
		t.Fatal(err)
	}
	got, err := render(reachable, removed)
	if err != nil {
		t.Fatal(err)
	}
	want, _ := render(reachable, installed)
	if !slices.Equal(got.names, want.names) {
		t.Fatalf("removed renders %v, installed %v", got.names, want.names)
	}
	if s, err := h.Status(ctx, reachable, removed); err != nil || s.State == dag.Absent || s.State == dag.Unknown {
		t.Fatalf("removed reads %+v %v, want present", s, err)
	}

	var order []string
	for range 4 {
		before := liveReleases(t, w, h, "istio")
		must(t, h.Delete(ctx, reachable, removed))
		for _, u := range liveReleases(t, w, h, "istio") {
			if u.GetDeletionTimestamp() != nil && !slices.Contains(order, u.GetName()) {
				order = append(order, u.GetName())
			}
		}
		must(t, w.Settle(ctx))
		if len(before) == 0 {
			break
		}
	}
	name := func(r string) string { return crossplaneaws.HelmReleaseObjectName(reachable.Prefix, r) }
	if wantOrder := []string{name("istio-gateway"), name("istio"), name("istio-crds")}; !slices.Equal(order, wantOrder) {
		t.Errorf("deleted %v, want %v", order, wantOrder)
	}
	if s, err := h.Status(ctx, reachable, removed); err != nil || s.State != dag.Absent {
		t.Errorf("after the deletes: %+v %v, want Absent", s, err)
	}
}

// With nothing live, the component is bare and Absent; a Release of
// another component, or one without its Helm release name, is refused.
func TestFromReleasesRefuses(t *testing.T) {
	_, h := newEnv(t)
	bare, err := FromReleases("gone", nil)
	if err != nil {
		t.Fatal(err)
	}
	if s, err := h.Status(t.Context(), reachable, bare); err != nil || s.State != dag.Absent {
		t.Errorf("bare = %+v %v, want Absent", s, err)
	}
	other := emptyRelease(worldNS, "x")
	other.SetLabels(map[string]string{crossplane.LabelComponent: "other"})
	other.SetAnnotations(map[string]string{crossplaneaws.ExternalNameAnnotation: "x"})
	if _, err := FromReleases("gone", []*unstructured.Unstructured{other}); err == nil {
		t.Error("a Release of another component is no error")
	}
	unnamed := emptyRelease(worldNS, "y")
	unnamed.SetLabels(map[string]string{crossplane.LabelComponent: "gone"})
	if _, err := FromReleases("gone", []*unstructured.Unstructured{unnamed}); err == nil {
		t.Error("a Release without its Helm release name is no error")
	}
}

// A component's IAM read back from its live objects is deleted as the
// installed one is (associations, attachments, then role and policy, no
// delete refused by a Usage), and without live objects it is its role,
// Absent.
func TestFromRemovedIAMDeletesTheLiveObjects(t *testing.T) {
	w, m := newManagedEnv(t)
	ctx := t.Context()
	plan := crossplaneaws.ComponentIAMPlan{Namespace: worldNS, ProviderConfigName: "aws", TenantID: reachable.TenantID,
		ClusterID: reachable.ClusterID, ClusterName: "prod", ClusterPrefix: reachable.Prefix, Region: "eu-west-1",
		Component: "karpenter", Access: crossplaneaws.ComponentAccessPodIdentity,
		ServiceAccounts: []crossplaneaws.ServiceAccountPlan{{Namespace: "kube-system", Name: "karpenter"}},
		Policy:          `{"Version":"2012-10-17","Statement":[]}`, ManagedPolicyARNs: []string{"arn:aws:iam::aws:policy/ReadOnlyAccess"}}
	installed, err := FromIAMPlan(plan)
	if err != nil {
		t.Fatal(err)
	}
	settled(t, w, m, installed)

	all, err := w.all(ctx)
	if err != nil {
		t.Fatal(err)
	}
	removed, err := FromRemovedIAM(reachable.TenantID, reachable.ClusterID, reachable.Prefix, "karpenter", all)
	if err != nil {
		t.Fatal(err)
	}
	if removed.Name != component.CloudResourcesNode("karpenter") || len(removed.Objects) != len(installed.Objects) {
		t.Fatalf("removed %s with %d objects, installed %d", removed.Name, len(removed.Objects), len(installed.Objects))
	}
	var kinds []string
	for _, u := range removed.Objects {
		kinds = append(kinds, u.GetKind())
	}
	if got := strings.Join(kinds, ","); !strings.HasPrefix(got, "Policy,Role,RolePolicyAttachment") || !strings.HasSuffix(got, "Usage") {
		t.Errorf("objects in order %s, want creation order", got)
	}
	wantState(t, m, removed, dag.Ready, "read back")
	for range len(removed.Objects) {
		must(t, m.Delete(ctx, reachable, removed))
		must(t, w.Settle(ctx))
	}
	wantState(t, m, removed, dag.Absent, "after deleting")
	if w.refused != 0 {
		t.Errorf("the Usage webhook refused %d deletes", w.refused)
	}

	bare, err := FromRemovedIAM(reachable.TenantID, reachable.ClusterID, reachable.Prefix, "karpenter", nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(bare.Objects) != 1 || bare.Objects[0].GetKind() != "Role" ||
		bare.Objects[0].GetName() != crossplaneaws.ComponentRoleName(crossplaneaws.ComponentIAMPlan{ClusterPrefix: reachable.Prefix, Component: "karpenter"}) {
		t.Errorf("bare = %v", bare.Objects)
	}
	wantState(t, m, bare, dag.Absent, "bare")
}

// An object of another component, or of a kind no component IAM has, is
// refused.
func TestFromRemovedIAMRefuses(t *testing.T) {
	foreign := sample(widgetGVK, "w", nil)
	foreign.SetLabels(crossplane.ComponentLabels(reachable.TenantID, reachable.ClusterID, "karpenter"))
	if _, err := FromRemovedIAM(reachable.TenantID, reachable.ClusterID, reachable.Prefix, "karpenter", []*unstructured.Unstructured{foreign}); err == nil {
		t.Error("an object of another kind is no error")
	}
	role := asUnstructured(t, runtime.Object(crossplaneaws.ComponentIAMResources(crossplaneaws.ComponentIAMPlan{Namespace: worldNS,
		TenantID: reachable.TenantID, ClusterID: reachable.ClusterID, ClusterPrefix: reachable.Prefix, Component: "other",
		Access: crossplaneaws.ComponentAccessPodIdentity})[0]))
	if _, err := FromRemovedIAM(reachable.TenantID, reachable.ClusterID, reachable.Prefix, "karpenter", role); err == nil {
		t.Error("an object of another component is no error")
	}
}
