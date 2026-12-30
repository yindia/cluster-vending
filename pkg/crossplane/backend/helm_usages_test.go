package backend

import (
	"testing"

	protectionv1beta1 "github.com/crossplane/crossplane/apis/v2/protection/v1beta1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	contract "github.com/yindia/cluster-vending/pkg/component/backend"
	"github.com/yindia/cluster-vending/pkg/crossplane"
	crossplaneaws "github.com/yindia/cluster-vending/pkg/crossplane/aws"
	"github.com/yindia/cluster-vending/pkg/dag"
)

func releaseRef(chart string) crossplaneaws.UsageRef {
	return crossplaneaws.UsageRef{APIVersion: crossplaneaws.HelmReleaseGVK.GroupVersion().String(),
		Kind: crossplaneaws.HelmReleaseGVK.Kind, Name: crossplaneaws.HelmReleaseObjectName(reachable.Prefix, chart)}
}

// usagesOf are the Usages of the pairs, as pkg/crossplane/aws renders them
// for the reachable target.
func usagesOf(pairs ...crossplaneaws.UsagePair) []*protectionv1beta1.Usage {
	return crossplaneaws.Usages(reachable.Namespace, reachable.Prefix, crossplane.ClusterLabels(reachable.TenantID, reachable.ClusterID), pairs)
}

func withUsages(t *testing.T, c contract.Component, pairs ...crossplaneaws.UsagePair) contract.Component {
	t.Helper()
	out, err := WithUsages(c, reachable.Prefix, usagesOf(pairs...))
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func (w world) usage(t *testing.T, name string) *unstructured.Unstructured {
	t.Helper()
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(protectionv1beta1.SchemeGroupVersion.WithKind(protectionv1beta1.UsageKind))
	err := w.kube.Get(t.Context(), client.ObjectKey{Namespace: worldNS, Name: name}, u)
	if client.IgnoreNotFound(err) != nil {
		t.Fatal(err)
	}
	if err != nil {
		return nil
	}
	return u
}

func status(t *testing.T, h *Helm, c contract.Component) contract.Status {
	t.Helper()
	s, err := h.Status(t.Context(), reachable, c)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// A component's Usages (its Releases using one another and other
// components' objects) are written by its engine once every object they
// name exists: until then the component is not Ready when it could write
// one; a Usage of an object that does not exist yet waits without holding
// the component; written, the component is Ready and a second Update
// writes nothing.
func TestHelmWritesTheComponentsUsages(t *testing.T) {
	w, h := newEnv(t)
	ctx := t.Context()
	base := helmComponent("base")
	inner := crossplaneaws.UsagePair{Of: releaseRef(crossplaneaws.CRDsReleaseName("mesh")), By: releaseRef("mesh")}
	onBase := crossplaneaws.UsagePair{Of: releaseRef("base"), By: releaseRef(crossplaneaws.CRDsReleaseName("mesh"))}
	mesh := withUsages(t, withCRDs(helmComponent("mesh")), onBase, inner)
	names := map[string]string{}
	for _, u := range usagesOf(onBase, inner) {
		names[u.Spec.Of.ResourceRef.Name] = u.Name
	}

	for range 3 {
		must(t, h.Update(ctx, reachable, mesh))
		must(t, w.Settle(ctx))
	}
	if w.usage(t, names[releaseRef(crossplaneaws.CRDsReleaseName("mesh")).Name]) == nil {
		t.Fatal("the Usage between mesh's own Releases was not written")
	}
	if w.usage(t, names[releaseRef("base").Name]) != nil {
		t.Fatal("a Usage of base's Release was written before base had one")
	}
	if s := status(t, h, mesh); s.State != dag.Ready {
		t.Fatalf("with base absent, mesh = %+v, want Ready (its Usage of base waits)", s)
	}

	for range 2 {
		must(t, h.Update(ctx, reachable, base))
		must(t, w.Settle(ctx))
	}
	if s := status(t, h, mesh); s.State != dag.OutOfDate {
		t.Fatalf("base's Release exists: mesh = %+v, want OutOfDate (its Usage to be written)", s)
	}
	must(t, h.Update(ctx, reachable, mesh))
	written := w.usage(t, names[releaseRef("base").Name])
	if written == nil {
		t.Fatal("mesh's Usage of base was not written")
	}
	if s := status(t, h, mesh); s.State != dag.Ready {
		t.Fatalf("mesh = %+v, want Ready", s)
	}
	must(t, h.Update(ctx, reachable, mesh))
	if again := w.usage(t, written.GetName()); again.GetResourceVersion() != written.GetResourceVersion() {
		t.Error("an unchanged Usage was written again")
	}
	if got := w.usage(t, written.GetName()).GetLabels(); got[crossplane.LabelComponent] != "" ||
		got[crossplane.LabelCluster] != reachable.ClusterID {
		t.Errorf("labels %v: want the cluster's, as the platform apply writes them", got)
	}
}

// A Usage the component's Releases no longer use (a requirement dropped)
// makes it OutOfDate, and Update deletes it; another component's Usage is
// left alone.
func TestHelmPrunesAUsageItNoLongerHas(t *testing.T) {
	w, h := newEnv(t)
	ctx := t.Context()
	onBase := crossplaneaws.UsagePair{Of: releaseRef("base"), By: releaseRef("mesh")}
	others := crossplaneaws.UsagePair{Of: releaseRef("base"), By: releaseRef("edge")}
	for _, c := range []contract.Component{helmComponent("base"), withUsages(t, helmComponent("mesh"), onBase),
		withUsages(t, helmComponent("edge"), others)} {
		for range 3 {
			must(t, h.Update(ctx, reachable, c))
			must(t, w.Settle(ctx))
		}
	}
	mesh := helmComponent("mesh")
	if s := status(t, h, mesh); s.State != dag.OutOfDate {
		t.Fatalf("mesh without its Usage = %+v, want OutOfDate", s)
	}
	must(t, h.Update(ctx, reachable, mesh))
	if w.usage(t, usagesOf(onBase)[0].Name) != nil {
		t.Error("the dropped Usage is still there")
	}
	if w.usage(t, usagesOf(others)[0].Name) == nil {
		t.Error("edge's Usage was deleted with mesh's")
	}
	if s := status(t, h, mesh); s.State != dag.Ready {
		t.Errorf("mesh = %+v, want Ready", s)
	}
}

// Delete releases a Usage of the component once the Release using it is
// gone (Kubernetes collects it with its user; one not collected yet would
// keep what it protects forever), and keeps one whose user is still there.
func TestHelmDeleteReleasesItsUsagesOnceTheirUserIsGone(t *testing.T) {
	w, h := newEnv(t)
	ctx := t.Context()
	inner := crossplaneaws.UsagePair{Of: releaseRef(crossplaneaws.CRDsReleaseName("mesh")), By: releaseRef("mesh")}
	mesh := withUsages(t, withCRDs(helmComponent("mesh")), inner)
	for range 4 {
		must(t, h.Update(ctx, reachable, mesh))
		must(t, w.Settle(ctx))
	}
	name := usagesOf(inner)[0].Name
	if w.usage(t, name) == nil {
		t.Fatal("not installed")
	}
	must(t, h.Delete(ctx, reachable, mesh)) // the chart
	if w.usage(t, name) == nil {
		t.Fatal("the Usage was released while its user was there")
	}
	must(t, w.Settle(ctx))
	for i := 0; i < 4 && status(t, h, mesh).State != dag.Absent; i++ {
		must(t, h.Delete(ctx, reachable, mesh))
		must(t, w.Settle(ctx))
	}
	if s := status(t, h, mesh); s.State != dag.Absent {
		t.Fatalf("mesh = %+v, want Absent", s)
	}
	if w.usage(t, name) != nil {
		t.Error("the Usage of a gone Release is left")
	}
}

// WithUsages takes Usages only, each used by one of the component's
// Releases.
func TestWithUsagesRefusesWhatIsNotTheComponents(t *testing.T) {
	c := helmComponent("mesh")
	if _, err := WithUsages(c, reachable.Prefix, usagesOf(crossplaneaws.UsagePair{Of: releaseRef("base"), By: releaseRef("edge")})); err == nil {
		t.Error("a Usage used by another component's Release was taken")
	}
	got, err := WithUsages(c, reachable.Prefix, nil)
	if err != nil || len(got.Objects) != 0 {
		t.Errorf("no Usages: %v, %v", got.Objects, err)
	}
	if len(c.Objects) != 0 {
		t.Error("WithUsages changed the component it was given")
	}
}
