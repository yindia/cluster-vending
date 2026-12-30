package cluster

import (
	"slices"
	"strings"
	"testing"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/yindia/cluster-vending/pkg/config"
	"github.com/yindia/cluster-vending/pkg/database/model"
	cloudv1 "github.com/yindia/cluster-vending/pkg/gen/go/cloud/v1"
	"github.com/yindia/cluster-vending/pkg/reconcile"
)

// retryPass is pass with the retry a person asked for (cluster retry).
func (w world) retryPass(t *testing.T, row *model.Cluster, r *model.Retry) (*model.Cluster, []reconcile.Note) {
	t.Helper()
	ctx := withRetry(reconcile.WithNotes(t.Context()), r)
	p, err := w.svc.installPlatform(ctx, row)
	if err != nil {
		t.Fatal(err)
	}
	st := &cloudv1.ClusterStatus{}
	withPlatform(st, p)
	if row.Status, err = Encode(st); err != nil {
		t.Fatal(err)
	}
	return row, reconcile.Notes(ctx)
}

func hasNote(notes []reconcile.Note, reason, text string) bool {
	return slices.ContainsFunc(notes, func(n reconcile.Note) bool {
		return n.Reason == reason && strings.Contains(n.Message, text)
	})
}

// Adopting a kept-off component (cluster retry --adopt) hands the
// cluster's Helm release to the platform: its Release is written (provider-
// helm upgrades the existing release of that name), the adoption is
// recorded and told, and later passes treat it as the platform's.
func TestAdoptAKeptOffComponent(t *testing.T) {
	for _, mode := range []config.ComponentWalk{config.ComponentWalkOff, config.ComponentWalkOn} {
		t.Run(string(mode), func(t *testing.T) {
			w, _, row := existingWorld(t, mode, helmRecord("base-system", "base", 1, "deployed"))
			row = w.pass(t, row)
			if _, ok := keptOffComponents(w.cluster(t))["base"]; !ok {
				t.Fatal("base not kept off")
			}

			row, notes := w.retryPass(t, row, &model.Retry{At: time.Now().UTC(), By: "alice", Adopt: []string{"base"}})

			if w.release(t, "base") == nil {
				t.Fatal("the adopted base has no Release")
			}
			e := storedExisting(w.cluster(t))
			if len(e.KeptOff) != 0 || len(e.Adopted) != 1 || e.Adopted[0].Name != "base" || e.Adopted[0].By != "alice" {
				t.Fatalf("stored = %+v, want base moved from keptOff to adopted", e)
			}
			if !hasNote(notes, reconcile.ReasonComponentAdopted, "base") {
				t.Errorf("notes = %+v, want ComponentAdopted for base", notes)
			}
			var line bool
			for _, l := range StoredImport(w.cluster(t)).GetResources() {
				if l.GetDisposition() == cloudv1.Disposition_DISPOSITION_CARRIED_OVER && strings.Contains(l.GetDetail(), "adopted") {
					line = true
				}
			}
			if !line {
				t.Errorf("import plan = %v, want base's adoption line", StoredImport(w.cluster(t)).GetResources())
			}

			// Later passes: the platform's, never kept off again.
			w.deployed(t, "base")
			for range 2 {
				row, notes = w.passNotes(t, row)
			}
			if _, ok := keptOffComponents(w.cluster(t))["base"]; ok || hasNote(notes, reconcile.ReasonComponentKeptOff, "base") {
				t.Error("the adopted base is kept off again")
			}
			if w.release(t, "base") == nil || w.release(t, "mesh") == nil {
				t.Error("want base and mesh the platform's")
			}
		})
	}
}

// The cluster's deletion uninstalls an adopted component like any of the
// platform's.
func TestTheDeletionRemovesAnAdoptedComponent(t *testing.T) {
	w, _, row := existingWorld(t, config.ComponentWalkOn, helmRecord("base-system", "base", 1, "deployed"))
	row = w.pass(t, row)
	row, _ = w.retryPass(t, row, &model.Retry{At: time.Now().UTC(), By: "alice", Adopt: []string{"base"}})
	w.deployed(t, "base")
	row = w.pass(t, row)
	w.deployed(t, "mesh")
	w.pass(t, row)
	row = w.cluster(t)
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
	if w.release(t, "base") != nil || w.release(t, "mesh") != nil {
		t.Error("want the adopted base deleted with mesh")
	}
}

// Adopting the kept-off Karpenter unblocks the platform pool: it no longer
// says Karpenter is kept off, and Karpenter's Release is written.
func TestAdoptingKarpenterUnblocksThePlatformPool(t *testing.T) {
	fw := newFakeWorkload(interceptor.Funcs{}, helmRecord("karpenter-system", "karpenter", 1, "deployed"))
	w := karpenterWorld(t, walkOnOpts(t), func(d *reconcile.Deps) {
		d.NodeGroupClients = fw
		d.NodeGroups.Platform.InstanceFamilies = []string{"m7i"}
	})
	row := takenOver(t, w)
	row = w.pass(t, row)
	if _, ok := keptOffComponents(w.cluster(t))["karpenter"]; !ok {
		t.Fatal("karpenter not kept off")
	}

	row, _ = w.retryPass(t, row, &model.Retry{At: time.Now().UTC(), By: "alice", Adopt: []string{"karpenter"}})

	if w.release(t, "karpenter") == nil {
		t.Fatal("the adopted karpenter has no Release")
	}
	res := passOf(w, w.cluster(t), storedPlatform(row))
	if res == nil || res.platformPool == nil || strings.Contains(res.platformPool.GetMessage(), "kept off") ||
		!strings.Contains(res.platformPool.GetMessage(), "Karpenter") {
		t.Errorf("platform pool = %v, want it waiting for the platform's Karpenter, no longer held for karpenter kept off", res)
	}
}

// A retry checks the kept-off components again: one whose release is gone
// is no longer kept off and the platform installs its own.
func TestRetryUnkeepsAComponentWhoseReleaseIsGone(t *testing.T) {
	record := helmRecord("base-system", "base", 1, "deployed")
	w, fw, row := existingWorld(t, config.ComponentWalkOff, record)
	row = w.pass(t, row)
	if err := fw.c.Delete(t.Context(), record); err != nil {
		t.Fatal(err)
	}
	// Without a retry it stays kept off.
	row = w.pass(t, row)
	if _, ok := keptOffComponents(w.cluster(t))["base"]; !ok || w.release(t, "base") != nil {
		t.Fatal("un-kept without a retry")
	}

	_, notes := w.retryPass(t, row, &model.Retry{At: time.Now().UTC(), By: "alice", Components: []string{"base"}})

	if _, ok := keptOffComponents(w.cluster(t))["base"]; ok {
		t.Fatal("base still kept off with its release gone")
	}
	if w.release(t, "base") == nil {
		t.Error("the platform did not install its own base")
	}
	if !hasNote(notes, reconcile.ReasonComponentKeptOff, "no longer kept off") {
		t.Errorf("notes = %+v, want base no longer kept off", notes)
	}
}

// A retry of a kept-off component whose release is still there keeps it
// off, and the status and the events say it was checked again.
func TestRetryKeepsAComponentStillPresent(t *testing.T) {
	w, _, row := existingWorld(t, config.ComponentWalkOff, helmRecord("base-system", "base", 1, "deployed"))
	row = w.pass(t, row)

	_, notes := w.retryPass(t, row, &model.Retry{At: time.Now().UTC(), By: "alice", Components: []string{"base"}})

	stored := w.cluster(t)
	k, ok := keptOffComponents(stored)["base"]
	if !ok || w.release(t, "base") != nil {
		t.Fatal("want base still kept off, never written")
	}
	if k.Rechecked == "" {
		t.Error("the recheck is not recorded")
	}
	if !hasNote(notes, reconcile.ReasonComponentKeptOff, "still kept off") {
		t.Errorf("notes = %+v, want base still kept off", notes)
	}
	var line bool
	for _, l := range StoredImport(stored).GetResources() {
		if strings.Contains(l.GetDetail(), "checked again") {
			line = true
		}
	}
	if !line {
		t.Errorf("import plan = %v, want the recheck said", StoredImport(stored).GetResources())
	}
}

// With the walk off, what requires a kept-off component waits while the
// cluster's own install is not deployed, with the walk's reason, and is
// written once it is.
func TestWalkOffDependentsWaitForTheKeptOffRelease(t *testing.T) {
	w, fw, row := existingWorld(t, config.ComponentWalkOff, helmRecord("base-system", "base", 1, "pending-install"))

	row = w.pass(t, row)

	if w.release(t, "base") != nil || w.release(t, "mesh") != nil {
		t.Fatal("want nothing written while the cluster's own base is pending")
	}
	if mesh := storedComponent(row, "mesh"); !strings.Contains(mesh.GetMessage(), "waiting for base (Progressing)") {
		t.Errorf("mesh = %s %q, want waiting for base (Progressing)", mesh.GetPhase(), mesh.GetMessage())
	}
	if err := fw.c.Create(t.Context(), helmRecord("base-system", "base", 2, "deployed")); err != nil {
		t.Fatal(err)
	}
	w.pass(t, row)
	if w.release(t, "base") != nil || w.release(t, "mesh") == nil {
		t.Error("want mesh written once the cluster's own base is deployed, base never")
	}
}
