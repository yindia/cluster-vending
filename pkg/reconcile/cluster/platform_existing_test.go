package cluster

import (
	"errors"
	"strconv"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/yindia/cluster-vending/pkg/config"
	crossplaneaws "github.com/yindia/cluster-vending/pkg/crossplane/aws"
	"github.com/yindia/cluster-vending/pkg/dag"
	"github.com/yindia/cluster-vending/pkg/database/model"
	cloudv1 "github.com/yindia/cluster-vending/pkg/gen/go/cloud/v1"
	"github.com/yindia/cluster-vending/pkg/reconcile"
)

// helmRecord is a Helm release record as Helm's Secret driver stores it.
func helmRecord(namespace, release string, revision int, status string) *corev1.Secret {
	return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: namespace,
		Name:   "sh.helm.release.v1." + release + ".v" + strconv.Itoa(revision),
		Labels: map[string]string{"owner": "helm", "name": release, "status": status, "version": strconv.Itoa(revision)}},
		Type: "helm.sh/release.v1"}
}

// existingWorld is platformWorld (mesh requires base) with a workload
// cluster holding objects, the cluster taken over (imported, with its
// import plan converging).
func existingWorld(t *testing.T, mode config.ComponentWalk, objects ...client.Object) (world, *fakeWorkload, *model.Cluster) {
	t.Helper()
	fw := newFakeWorkload(interceptor.Funcs{}, objects...)
	opts := []func(*reconcile.Deps){func(d *reconcile.Deps) { d.NodeGroupClients = fw }}
	if mode == config.ComponentWalkOn {
		opts = append(opts, walkOnOpts(t))
	}
	w, _ := platformWorld(t, opts...)
	w.helmConfig(t)
	return w, fw, takenOver(t, w)
}

// takenOver stores the world's cluster as taken over: imported, its import
// plan converging with one line.
func takenOver(t *testing.T, w world) *model.Cluster {
	t.Helper()
	row := w.cluster(t)
	row.Imported = true
	raw, err := Encode(&cloudv1.ClusterStatus{Import: &cloudv1.ImportStatus{Phase: cloudv1.ImportPhase_IMPORT_PHASE_CONVERGING,
		Resources: []*cloudv1.ImportedResource{{Kind: "Cluster", ExternalName: row.Name, Disposition: cloudv1.Disposition_DISPOSITION_MATCHES}}}})
	if err != nil {
		t.Fatal(err)
	}
	row.Status = raw
	if err := w.store.Clusters().Update(t.Context(), row); err != nil {
		t.Fatal(err)
	}
	return w.cluster(t)
}

// An existing Helm release of a catalog component, in the component's
// namespace and not the platform's, keeps that component off: its Release
// is never written, in either mode, and what requires it is installed
// against the cluster's own. It is stored, listed in the import plan and
// told as a warning. A release of a component's name in another namespace
// is only a warning.
func TestAnExistingReleaseKeepsTheComponentOff(t *testing.T) {
	for _, mode := range []config.ComponentWalk{config.ComponentWalkOff, config.ComponentWalkOn} {
		t.Run(string(mode), func(t *testing.T) {
			w, _, row := existingWorld(t, mode,
				helmRecord("base-system", "base", 1, "superseded"), helmRecord("base-system", "base", 2, "deployed"),
				helmRecord("other", "mesh", 1, "deployed"))

			row, notes := w.passNotes(t, row)

			if w.release(t, "base") != nil {
				t.Fatal("the platform wrote a Release over the cluster's own base")
			}
			if w.release(t, "mesh") == nil {
				t.Error("mesh, which requires the kept-off base, was not installed")
			}
			stored := w.cluster(t)
			kept := keptOffComponents(stored)
			if k, ok := kept["base"]; !ok || k.Release != "base" || k.Namespace != "base-system" || len(kept) != 1 {
				t.Fatalf("kept off = %+v, want base (base in base-system)", kept)
			}
			e := storedExisting(stored)
			if !e.Checked || len(e.Elsewhere) != 1 || !strings.Contains(e.Elsewhere[0], "mesh") || !strings.Contains(e.Elsewhere[0], "other") {
				t.Errorf("stored = %+v, want the takeover checked and one warning for mesh in other", e)
			}
			want := "base: kept off, an existing Helm release base in base-system was not installed by the platform"
			var line bool
			for _, l := range StoredImport(stored).GetResources() {
				if l.GetKind() == helmReleaseKind && strings.HasPrefix(l.GetDetail(), want) &&
					l.GetDisposition() == cloudv1.Disposition_DISPOSITION_NOT_IMPORTED {
					line = true
				}
			}
			if !line || len(StoredImport(stored).GetResources()) != 3 {
				t.Errorf("import plan = %v, want the cluster's line, base kept off and the mesh warning", StoredImport(stored).GetResources())
			}
			var warned int
			for _, n := range notes {
				if n.Reason == reconcile.ReasonComponentKeptOff && n.Type == reconcile.EventWarning {
					warned++
				}
			}
			if warned != 2 {
				t.Errorf("notes = %+v, want two ComponentKeptOff warnings", notes)
			}

			// Later passes neither write base nor tell it again.
			_, notes = w.passNotes(t, row)
			if w.release(t, "base") != nil {
				t.Fatal("base written on a later pass")
			}
			for _, n := range notes {
				if n.Reason == reconcile.ReasonComponentKeptOff {
					t.Errorf("told again: %+v", n)
				}
			}
		})
	}
}

// A release the platform installed itself (its Release object of this
// cluster exists) is not an existing install: the component stays the
// platform's and is upgraded as before.
func TestThePlatformsOwnReleaseIsNotKeptOff(t *testing.T) {
	w, fw, row := existingWorld(t, config.ComponentWalkOff)
	row = w.pass(t, row)
	if w.release(t, "base") == nil {
		t.Fatal("base was not installed")
	}
	// Helm installed it: its record is in the workload cluster now.
	if err := fw.c.Create(t.Context(), helmRecord("base-system", "base", 1, "deployed")); err != nil {
		t.Fatal(err)
	}
	w.deployed(t, "base")

	w.pass(t, row)

	if kept := keptOffComponents(w.cluster(t)); len(kept) != 0 {
		t.Errorf("kept off = %+v, want none: base is the platform's", kept)
	}
	if w.release(t, "mesh") == nil {
		t.Error("mesh not installed after base")
	}
}

// A release installed after the takeover, before the platform wrote the
// component, is caught by the same check (the guard): provider-helm would
// adopt it by name.
func TestAReleaseInstalledAfterTheTakeoverIsKeptOff(t *testing.T) {
	w, fw, row := existingWorld(t, config.ComponentWalkOff)
	row = w.pass(t, row)
	if keptOffComponents(w.cluster(t))["mesh"] != (keptOff{}) || w.release(t, "mesh") != nil {
		t.Fatal("mesh kept off or written before base is Ready")
	}
	if err := fw.c.Create(t.Context(), helmRecord("mesh-system", "mesh", 1, "deployed")); err != nil {
		t.Fatal(err)
	}
	w.deployed(t, "base")

	w.pass(t, row)

	if w.release(t, "mesh") != nil {
		t.Fatal("the platform wrote a Release over a mesh installed after the takeover")
	}
	if _, ok := keptOffComponents(w.cluster(t))["mesh"]; !ok {
		t.Error("mesh not kept off")
	}
}

// While the workload cluster cannot be read, nothing new is installed: the
// check runs before any Release is written.
func TestNothingIsInstalledBeforeTheCheckRuns(t *testing.T) {
	w, fw, row := existingWorld(t, config.ComponentWalkOn)
	fw.err = errors.New("connection refused")

	row = w.pass(t, row)

	if w.release(t, "base") != nil || w.release(t, "mesh") != nil {
		t.Fatal("a Release was written while the check could not run")
	}
	if base := storedComponent(row, "base"); !strings.Contains(base.GetMessage(), "existing Helm releases") {
		t.Errorf("base = %s %q, want why it waits", base.GetPhase(), base.GetMessage())
	}
	fw.err = nil
	w.pass(t, row)
	if w.release(t, "base") == nil {
		t.Error("base not installed once the check ran")
	}
}

// A cluster the platform created is checked too, but the takeover's one
// time reads (NodePools, EC2NodeClasses) are not made, and nothing is
// stored when nothing is found.
func TestACreatedClusterWithNothingFoundStoresNothing(t *testing.T) {
	fw := newFakeWorkload(interceptor.Funcs{})
	w, _ := platformWorld(t, func(d *reconcile.Deps) { d.NodeGroupClients = fw })
	w.helmConfig(t)
	before := w.cluster(t)

	w.pass(t, w.cluster(t))

	if w.release(t, "base") == nil {
		t.Fatal("base not installed")
	}
	if after := w.cluster(t); string(after.Adoption) != string(before.Adoption) {
		t.Errorf("adoption = %s, want unchanged %s", after.Adoption, before.Adoption)
	}
}

// The takeover's check reads the NodePools and EC2NodeClasses the cluster
// came with and lists them; the platform's own are not listed.
func TestTheTakeoverListsTheClustersOwnNodePools(t *testing.T) {
	own := karpenterObject("NodePool", "default", nil)
	mine := karpenterObject("NodePool", crossplaneaws.PoolPlatform, map[string]string{crossplaneaws.LabelManagedBy: crossplaneaws.ManagedByPlatform})
	class := karpenterObject("EC2NodeClass", "default", nil)
	w, _, row := existingWorld(t, config.ComponentWalkOff, own, mine, class)

	w.pass(t, row)

	e := storedExisting(w.cluster(t))
	if got := strings.Join(e.NodeObjects, ","); got != "EC2NodeClass default,NodePool default" {
		t.Errorf("node objects = %q, want the cluster's own default NodePool and EC2NodeClass", got)
	}
}

func karpenterObject(kind, name string, labels map[string]string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(crossplaneaws.KarpenterNodePoolGVK)
	if kind == "EC2NodeClass" {
		u.SetGroupVersionKind(crossplaneaws.KarpenterNodeClassGVK)
	}
	u.SetName(name)
	u.SetLabels(labels)
	return u
}

// A kept-off component is an external node of the walk's graph, read from
// its existing release: deployed is Ready, failed Failed, pending
// Progressing, gone Absent. What requires it waits until it is Ready.
func TestKeptOffStates(t *testing.T) {
	tests := []struct {
		name    string
		records []client.Object
		want    dag.State
	}{
		{"deployed", []client.Object{helmRecord("base-system", "base", 1, "deployed")}, dag.Ready},
		{"failed upgrade", []client.Object{helmRecord("base-system", "base", 1, "deployed"), helmRecord("base-system", "base", 2, "failed")}, dag.Failed},
		{"pending", []client.Object{helmRecord("base-system", "base", 1, "pending-install")}, dag.Progressing},
		{"gone", nil, dag.Absent},
		{"in another namespace only", []client.Object{helmRecord("other", "base", 1, "deployed")}, dag.Absent},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w, _, row := existingWorld(t, config.ComponentWalkOff, tt.records...)
			kept := map[string]keptOff{"base": {Name: "base", Release: "base", Namespace: "base-system"}}

			got := w.svc.keptOffStates(t.Context(), row, kept)

			if got["base"] != tt.want {
				t.Errorf("state = %s, want %s", got["base"], tt.want)
			}
		})
	}
}

// With the walk on, what requires a kept-off component waits while the
// cluster's own install is not deployed, and is written once it is.
func TestWalkOnDependentsWaitForTheKeptOffRelease(t *testing.T) {
	w, fw, row := existingWorld(t, config.ComponentWalkOn, helmRecord("base-system", "base", 1, "pending-install"))

	row = w.pass(t, row)

	if w.release(t, "base") != nil || w.release(t, "mesh") != nil {
		t.Fatal("want nothing written while the cluster's own base is pending")
	}
	if mesh := storedComponent(row, "mesh"); !strings.Contains(mesh.GetMessage(), "waiting for base") {
		t.Errorf("mesh = %s %q, want waiting for base", mesh.GetPhase(), mesh.GetMessage())
	}
	if err := fw.c.Create(t.Context(), helmRecord("base-system", "base", 2, "deployed")); err != nil {
		t.Fatal(err)
	}
	w.pass(t, row)
	if w.release(t, "base") != nil || w.release(t, "mesh") == nil {
		t.Error("want mesh written once the cluster's own base is deployed, base never")
	}
}

// markKeptOff stores name as kept off, as a check would.
func markKeptOff(t *testing.T, w world, name string) *model.Cluster {
	t.Helper()
	row := w.cluster(t)
	raw, err := withExisting(row.Adoption, existingInstalls{Checked: true,
		KeptOff: []keptOff{{Name: name, Release: name, Namespace: name + "-system"}}})
	if err != nil {
		t.Fatal(err)
	}
	row.Adoption = raw
	if err := w.store.Clusters().Record(t.Context(), row); err != nil {
		t.Fatal(err)
	}
	return w.cluster(t)
}

// installedBoth is a walk-on world with base and mesh installed and Ready.
func installedBoth(t *testing.T) (world, *model.Cluster) {
	t.Helper()
	w, _ := platformWorld(t, walkOnOpts(t))
	w.helmConfig(t)
	row := w.pass(t, w.cluster(t))
	w.deployed(t, "base")
	row = w.pass(t, row)
	w.deployed(t, "mesh")
	w.pass(t, row)
	if w.release(t, "base") == nil || w.release(t, "mesh") == nil {
		t.Fatal("base and mesh not installed")
	}
	return w, w.cluster(t)
}

// The walk's removal never deletes a Release of a kept-off component,
// should one exist: deleting it would uninstall the cluster's own release.
func TestWalkRemovalSkipsAKeptOffComponent(t *testing.T) {
	w, _ := installedBoth(t)
	// Nothing requires mesh: without the guard the walk would remove it.
	row := markKeptOff(t, w, "mesh")

	for range 3 {
		row = w.pass(t, row)
	}

	if w.release(t, "mesh") == nil {
		t.Fatal("the walk removed a Release of the kept-off mesh")
	}
	if w.release(t, "base") == nil {
		t.Error("base, which stays, was removed")
	}
}

// The cluster's deletion (the reverse walk, stages 3 and 5) never deletes
// a Release of a kept-off component, and finishes without it.
func TestWalkDeletionSkipsAKeptOffComponent(t *testing.T) {
	w, _ := installedBoth(t)
	row := markKeptOff(t, w, "base")
	ctx := t.Context()

	for _, stage := range []int{stagePlatform, stageKarpenter} {
		done := false
		for i := 0; i < 10 && !done; i++ {
			p, err := w.svc.loadPlatformRemoval(ctx, row)
			if err != nil {
				t.Fatal(err)
			}
			if done, err = w.svc.walkDelete(ctx, row, p, stage); err != nil {
				t.Fatal(err)
			}
		}
		if !done {
			t.Fatalf("stage %d did not finish", stage)
		}
	}
	if w.release(t, "mesh") != nil {
		t.Error("mesh not deleted")
	}
	if w.release(t, "base") == nil {
		t.Error("the deletion removed a Release of the kept-off base")
	}
}

// Karpenter kept off: the platform pool is not applied (the cluster's own
// Karpenter has its own IAM and queue), it says why, and a component placed
// on the pool waits with that reason. Karpenter is never written.
func TestKarpenterKeptOffHoldsThePlatformPool(t *testing.T) {
	fw := newFakeWorkload(interceptor.Funcs{}, helmRecord("karpenter-system", "karpenter", 1, "deployed"))
	w := karpenterWorld(t, walkOnOpts(t), func(d *reconcile.Deps) {
		d.NodeGroupClients = fw
		d.NodeGroups.Platform.InstanceFamilies = []string{"m7i"}
	})
	row := takenOver(t, w)

	row = w.pass(t, row)
	if _, ok := keptOffComponents(w.cluster(t))["karpenter"]; !ok || w.release(t, "karpenter") != nil {
		t.Fatal("want karpenter kept off and never written")
	}
	res := passOf(w, w.cluster(t), storedPlatform(row))
	if res == nil || res.platformPool == nil || res.platformPool.GetPhase() != cloudv1.NodeGroupPhase_NODE_GROUP_PHASE_PENDING ||
		!strings.Contains(res.platformPool.GetMessage(), "karpenter is kept off") {
		t.Fatalf("platform pool = %v, want PENDING saying karpenter is kept off", res)
	}
	for _, kind := range []string{"NodePool", "EC2NodeClass"} {
		if fw.get(t, kind, "", crossplaneaws.PoolPlatform) != nil {
			t.Errorf("the platform pool's %s was applied", kind)
		}
	}
	if w.release(t, "base") != nil {
		t.Error("base, on the platform pool, was written")
	}
}

// Stage 4 of an imported cluster's deletion removes only the platform's
// Karpenter objects; on a cluster the platform created, all of them.
func TestPlatformNodeObjects(t *testing.T) {
	mine := map[string]string{crossplaneaws.LabelManagedBy: crossplaneaws.ManagedByPlatform}
	objs := []reconcile.WorkloadObject{
		{Kind: reconcile.KindNodePool, Name: crossplaneaws.PoolPlatform, Labels: mine},
		{Kind: reconcile.KindNodePool, Name: "default"},
		{Kind: reconcile.KindNodeClaim, Name: "p-1", Labels: map[string]string{crossplaneaws.KarpenterNodePoolLabel: crossplaneaws.PoolPlatform}},
		{Kind: reconcile.KindNodeClaim, Name: "d-1", Labels: map[string]string{crossplaneaws.KarpenterNodePoolLabel: "default"}},
		{Kind: reconcile.KindEC2NodeClass, Name: crossplaneaws.PoolPlatform, Labels: mine},
		{Kind: reconcile.KindEC2NodeClass, Name: "default"},
	}
	refs := func(in []reconcile.WorkloadObject) string {
		var out []string
		for _, o := range in {
			out = append(out, o.Ref())
		}
		return strings.Join(out, ",")
	}
	imported := &model.Cluster{Imported: true}
	if got, want := refs(platformNodeObjects(imported, objs)), "NodePool "+crossplaneaws.PoolPlatform+",NodeClaim p-1,EC2NodeClass "+crossplaneaws.PoolPlatform; got != want {
		t.Errorf("imported: %s, want %s", got, want)
	}
	if got := refs(platformNodeObjects(&model.Cluster{}, objs)); got != refs(objs) {
		t.Errorf("created: %s, want every object", got)
	}
	// A pool of the cluster's own named like the platform pool: neither it
	// nor its nodes are the platform's.
	theirs := []reconcile.WorkloadObject{{Kind: reconcile.KindNodePool, Name: crossplaneaws.PoolPlatform},
		{Kind: reconcile.KindNodeClaim, Name: "x", Labels: map[string]string{crossplaneaws.KarpenterNodePoolLabel: crossplaneaws.PoolPlatform}}}
	if got := refs(platformNodeObjects(imported, theirs)); got != "" {
		t.Errorf("their platform pool: %s, want nothing", got)
	}
}

// On an imported cluster the platform pool is not applied over a NodePool
// or EC2NodeClass of the cluster's own with the same name.
func TestThePlatformPoolIsNotAppliedOverTheClustersOwn(t *testing.T) {
	theirs := karpenterObject("NodePool", crossplaneaws.PoolPlatform, map[string]string{"team": "infra"})
	fw := newFakeWorkload(interceptor.Funcs{}, theirs)
	w, row := nodeGroupWorld(t, fw)
	withPlatformPool(w)
	row.Imported = true

	res := passOf(w, row, karpenterOf(cloudv1.ComponentPhase_COMPONENT_PHASE_READY))

	live := fw.get(t, "NodePool", "", crossplaneaws.PoolPlatform)
	if live == nil || live.GetLabels()["team"] != "infra" || live.GetLabels()[crossplaneaws.LabelManagedBy] != "" {
		t.Fatalf("the cluster's own NodePool was changed: %v", live)
	}
	if p := statusOf(res, crossplaneaws.PoolPlatform); p == nil || !strings.Contains(p.GetMessage(), "did not create") {
		t.Errorf("platform pool = %v, want why it is not applied", p)
	}
}
