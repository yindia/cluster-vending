package cluster

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	protectionv1beta1 "github.com/crossplane/crossplane/apis/v2/protection/v1beta1"
	"github.com/stretchr/testify/require"
	awsiam "github.com/upbound/provider-aws/v2/apis/namespaced/iam/v1beta1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cloudv1alpha1 "github.com/yindia/cluster-vending/api/v1alpha1"
	"github.com/yindia/cluster-vending/pkg/config"
	"github.com/yindia/cluster-vending/pkg/crossplane"
	crossplaneaws "github.com/yindia/cluster-vending/pkg/crossplane/aws"
	"github.com/yindia/cluster-vending/pkg/database/model"
	"github.com/yindia/cluster-vending/pkg/database/repository"
)

// platformUsages records, for the platform components of newDelOrder, the
// Usages the platform apply renders between their Releases (a component's
// first Release uses the last of every lower sequence and of what it
// requires), as an on-mode install leaves them.
func (d *delOrder) platformUsages() {
	d.t.Helper()
	release := func(name string) crossplaneaws.UsageRef {
		return crossplaneaws.UsageRef{APIVersion: crossplaneaws.HelmReleaseGVK.GroupVersion().String(),
			Kind: crossplaneaws.HelmReleaseGVK.Kind, Name: crossplaneaws.HelmReleaseObjectName(d.prefix, name)}
	}
	// karpenter 0, early 10, base and mesh 100; mesh requires base.
	pairs := []crossplaneaws.UsagePair{
		{Of: release("karpenter"), By: release("early")},
		{Of: release("karpenter"), By: release("base")}, {Of: release("early"), By: release("base")},
		{Of: release("karpenter"), By: release("mesh")}, {Of: release("early"), By: release("mesh")}, {Of: release("base"), By: release("mesh")},
	}
	for _, u := range crossplaneaws.Usages(worldNS, d.prefix, crossplane.ClusterLabels(worldTenant, d.row.ID), pairs) {
		require.NoError(d.t, d.kube.Create(d.t.Context(), u))
		d.record(model.OwnerClusterComponents, d.row.ID, protectionv1beta1.SchemeGroupVersion.WithKind(protectionv1beta1.UsageKind), u.Name)
	}
}

// componentRole gives a platform component an IAM role, labelled for it and
// recorded, held by the provider like the rest; of rank.
func (d *delOrder) componentRole(component string, rank int) string {
	d.t.Helper()
	role := &awsiam.Role{ObjectMeta: metav1.ObjectMeta{Name: d.prefix + "-" + component + "-role"}}
	d.hold(role)
	role.SetLabels(crossplane.ComponentLabels(worldTenant, d.row.ID, component))
	require.NoError(d.t, d.kube.Create(d.t.Context(), role))
	d.record(model.OwnerClusterComponents, d.row.ID, awsiam.CRDGroupVersion.WithKind(awsiam.Role_Kind), role.Name)
	d.objects = append(d.objects, delObject{rank: rank, gvk: awsiam.CRDGroupVersion.WithKind(awsiam.Role_Kind), name: role.Name})
	return role.Name
}

// newWalkDelOrder is newDelOrder with --component-walk=on, the platform's
// Usages, and an IAM role of early's.
func newWalkDelOrder(t *testing.T) (*delOrder, string) {
	t.Helper()
	d := newDelOrder(t, walkOnOpts(t))
	d.platformUsages()
	role := d.componentRole("early", rankEarly)
	for _, name := range []string{"mesh", "base", "early", "karpenter", "dash"} {
		d.holds[crossplaneaws.HelmReleaseObjectName(d.prefix, name)] = 2
	}
	d.holds[d.prefix+"-addon-vpc-cni"] = 2
	d.holds[role] = 1
	return d, role
}

// leftovers are the cluster's component objects still in the management
// cluster: Releases, Usages and IAM roles.
func (d *delOrder) leftovers() []string {
	d.t.Helper()
	var out []string
	for _, gvk := range componentKinds {
		list := &unstructured.UnstructuredList{}
		list.SetGroupVersionKind(gvk.GroupVersion().WithKind(gvk.Kind + "List"))
		require.NoError(d.t, d.kube.List(d.t.Context(), list, client.InNamespace(worldNS), client.MatchingLabels{crossplane.LabelCluster: d.row.ID}))
		for _, u := range list.Items {
			out = append(out, gvk.Kind+"/"+u.GetName())
		}
	}
	return out
}

// done checks that the cluster is gone and nothing of its components is
// left, in the store or in the management cluster.
func (d *delOrder) done(messages []string) {
	d.t.Helper()
	last := ""
	if len(messages) > 0 {
		last = messages[len(messages)-1]
	}
	require.True(d.t, d.gone(), "the cluster is deleted; last message %q; log %v", last, d.log)
	_, err := d.store.Clusters().Get(d.t.Context(), worldTenant, d.row.ID)
	require.ErrorIs(d.t, err, repository.ErrNotFound)
	left, err := d.store.ManagedResources().ListByOwner(d.t.Context(), model.OwnerClusterComponents, d.row.ID)
	require.NoError(d.t, err)
	require.Empty(d.t, left, "component records left")
	require.Empty(d.t, d.leftovers(), "component objects left")
}

// logIndex is the position in the deletion log of the object named name.
func (d *delOrder) logIndex(name string) int {
	return slices.IndexFunc(d.log, func(entry string) bool { return strings.HasSuffix(entry, " "+name) })
}

// With the walk on, a cluster's deletion runs every stage in order, its
// platform components by the reverse walk: everything that runs on the
// platform pool is gone before the pools go (rank checks), Karpenter only
// once the pools and their nodes are gone, a component's IAM after its
// chart, the Usages' order kept (base before early, early before
// Karpenter); nothing is left, in the store or the management cluster.
func TestWalkOnDeletionRunsInTheReverseOfCreation(t *testing.T) {
	d, role := newWalkDelOrder(t)

	messages := d.run(120)

	d.done(messages)
	ranks := map[int]bool{}
	for _, entry := range d.log {
		var r int
		_, err := fmt.Sscanf(entry, "%d", &r)
		require.NoError(t, err)
		ranks[r] = true
	}
	for r := rankLoadBalancer; r <= rankRest; r++ {
		require.True(t, ranks[r], "rank %d was never deleted: %v", r, d.log)
	}
	early := d.logIndex(crossplaneaws.HelmReleaseObjectName(d.prefix, "early"))
	require.Greater(t, d.logIndex(role), early, "early's IAM after its chart: %v", d.log)
	require.Greater(t, early, d.logIndex(crossplaneaws.HelmReleaseObjectName(d.prefix, "base")), "base (which uses early) first: %v", d.log)
	joined := strings.Join(messages, "\n")
	for stage := 1; stage <= 6; stage++ {
		require.Contains(t, joined, fmt.Sprintf("stage %d of 7, %s", stage, stageNames[stage]), "no message for stage %d", stage)
	}
	require.Contains(t, joined, "stage 3 of 7, platform components: uninstalling through the component walk")
	require.Contains(t, joined, "waiting for Release "+crossplaneaws.HelmReleaseObjectName(d.prefix, "mesh")+" to be uninstalled")
	require.Contains(t, joined, "base waits for the components that require it")
	require.Contains(t, joined, "stage 5 of 7, Karpenter: uninstalling its chart and removing its IAM")
	require.Contains(t, joined, "karpenter stays until the platform pool and its nodes are gone (stage 4)")
}

// A catalog with no NodeProvisioner at deletion time (an old one, or one
// whose karpenter definition is gone) falls back to the shipped name:
// Karpenter still waits for the pools and their nodes (rank checks), and
// the deletion completes.
func TestWalkOnDeletionWithoutANodeProvisionerKeepsKarpenterForThePools(t *testing.T) {
	for name, edit := range map[string]func([]cloudv1alpha1.ComponentDefinition) []cloudv1alpha1.ComponentDefinition{
		"definition gone": func(defs []cloudv1alpha1.ComponentDefinition) []cloudv1alpha1.ComponentDefinition {
			return slices.DeleteFunc(defs, func(def cloudv1alpha1.ComponentDefinition) bool { return def.Name == "karpenter" })
		},
		"no role": func(defs []cloudv1alpha1.ComponentDefinition) []cloudv1alpha1.ComponentDefinition {
			for i := range defs {
				defs[i].Spec.Role = ""
			}
			return defs
		},
	} {
		t.Run(name, func(t *testing.T) {
			d, _ := newWalkDelOrder(t)
			d.src.defs = edit(d.src.defs)

			messages := d.run(120)

			d.done(messages)
			karpenter := d.logIndex(crossplaneaws.HelmReleaseObjectName(d.prefix, "karpenter"))
			pool := d.logIndex("platform-pool")
			require.GreaterOrEqual(t, pool, 0, "the pool was deleted: %v", d.log)
			require.Greater(t, karpenter, pool, "karpenter after the pools: %v", d.log)
		})
	}
}

// A controller restarted on every pass of the deletion (no state but the
// store's and the cluster's) deletes in the same order and finishes.
func TestWalkOnDeletionSurvivesARestartOnEveryPass(t *testing.T) {
	d, _ := newWalkDelOrder(t)
	var messages []string
	for i := 0; i < 120 && !d.gone(); i++ {
		d.svc = New(d.svc.deps)
		messages = append(messages, d.pass())
	}
	d.done(messages)
}

// Switching the walk off in the middle of the deletion (a rollback of the
// flag), in the platform stage or with Karpenter's pools going, strands
// nothing: the stages of the walk off finish it from the store records, in
// order; and switching it on again mid-way takes over as well.
func TestWalkOnDeletionSwitchedOffMidWay(t *testing.T) {
	for name, at := range map[string]string{"platform stage": "stage 3 of 7", "node groups": "stage 4 of 7"} {
		t.Run(name, func(t *testing.T) {
			d, _ := newWalkDelOrder(t)
			var messages []string
			switched := false
			for i := 0; i < 120 && !d.gone(); i++ {
				msg := d.pass()
				messages = append(messages, msg)
				if !switched && strings.Contains(msg, at) {
					d.svc.deps.ComponentWalk, d.svc.deps.Components = config.ComponentWalkOff, nil
					switched = true
				}
			}
			require.True(t, switched, "never reached %s: %v", at, messages)
			d.done(messages)
		})
	}
	t.Run("off then on", func(t *testing.T) {
		d, _ := newWalkDelOrder(t)
		components := d.svc.deps.Components
		d.svc.deps.ComponentWalk, d.svc.deps.Components = config.ComponentWalkOff, nil
		var messages []string
		for i := 0; i < 120 && !d.gone(); i++ {
			msg := d.pass()
			messages = append(messages, msg)
			if strings.Contains(msg, "stage 3 of 7") {
				d.svc.deps.ComponentWalk, d.svc.deps.Components = config.ComponentWalkOn, components
			}
		}
		d.done(messages)
	})
}

// A component whose definition leaves the catalog during the deletion is
// still uninstalled, from its live Releases, in the order its Usages say.
func TestWalkOnDeletionRemovesAComponentWhoseDefinitionIsGone(t *testing.T) {
	d, _ := newWalkDelOrder(t)
	d.src.defs = slices.DeleteFunc(d.src.defs, func(def cloudv1alpha1.ComponentDefinition) bool { return def.Name == "early" })

	messages := d.run(120)

	d.done(messages)
}

// The cluster that deadlocked in the past, with the walk on: every
// Release goes in the order the Usages enforce, the webhook is never asked
// for a deletion it would refuse, and the deletion completes.
func TestWalkOnDeletionNeverSendsADeleteTheUsageWebhookRefuses(t *testing.T) {
	d := newLiveDelOrder(t, walkOnOpts(t))
	for _, c := range liveComponents {
		d.holds[crossplaneaws.HelmReleaseObjectName(d.prefix, c.name)] = 1
	}

	messages := d.run(160)

	require.Empty(t, d.refused, "the walk sent deletes the Usage webhook refused")
	d.done(messages)
	require.Contains(t, strings.Join(messages, "\n"), "aws-load-balancer-controller waits for the components that require it")
}

// failingDefinitions is a catalog that cannot be read.
type failingDefinitions struct{ *fakePlatform }

func (failingDefinitions) Definitions(context.Context) ([]cloudv1alpha1.ComponentDefinition, error) {
	return nil, errors.New("catalog down")
}

// A pass that cannot read the catalog deletes nothing of the platform
// stage and fails; once it can, the deletion goes on.
func TestWalkOnDeletionNeverSkipsAheadOnAReadError(t *testing.T) {
	d, _ := newWalkDelOrder(t)
	for i := 0; i < 40 && !strings.Contains(d.pass(), "stage 3 of 7"); i++ {
	}
	d.svc.deps.Platform = failingDefinitions{d.src}
	logged := len(d.log)
	for range 3 {
		require.Error(t, d.svc.Reconcile(t.Context(), worldTenant, d.row.ID))
		d.provider()
	}
	for _, entry := range d.log[logged:] {
		var r int
		_, _ = fmt.Sscanf(entry, "%d", &r)
		require.Less(t, r, rankPool, "deleted %s while the catalog could not be read", entry)
	}
	d.svc.deps.Platform = d.src

	d.done(d.run(120))
}

// A cluster whose platform components the walk installed (Releases, IAM
// and Usages written by the engines) is deleted with the walk on through
// every stage, to nothing: no record and no object of its components is
// left.
func TestWalkOnDeletesAClusterItInstalled(t *testing.T) {
	log := &deleteLog{}
	w, _, installed := irsaCatalogWorld(t, log.counted, walkOnOpts(t))
	engines := &deleteLog{}
	w.countEngineDeletes(t, engines)
	require.NotEmpty(t, w.releaseUsageNames(t))
	row := w.cluster(t)
	st := storedStatus(installed)
	st.KubeconfigSecret = worldNS + "/" + kubeconfigSecret(w.prefix()+"-auth")
	raw, err := Encode(st)
	require.NoError(t, err)
	row.Status, row.State = raw, StateDeleting
	require.NoError(t, w.store.Clusters().Update(t.Context(), row))
	// Its kubeconfig (the ClusterAuth) is recorded, as the cluster's
	// pipeline records it: the workload cluster is reachable, so the
	// charts are uninstalled, not let go.
	account, err := w.store.Tenants().GetCloudAccount(t.Context(), worldTenant, model.ProviderAWS, "444455556666")
	require.NoError(t, err)
	require.NoError(t, w.store.ManagedResources().Put(t.Context(), []model.ManagedResource{{TenantID: worldTenant,
		CloudAccountID: account.ID, OwnerKind: model.OwnerCluster, OwnerID: row.ID, APIVersion: "eks.aws.m.upbound.io/v1beta1",
		Kind: "ClusterAuth", Namespace: worldNS, Name: w.prefix() + "-auth"}}))

	for i := 0; i < 40; i++ {
		_ = w.svc.Reconcile(t.Context(), worldTenant, row.ID)
		if _, err := w.store.Clusters().Get(t.Context(), worldTenant, row.ID); errors.Is(err, repository.ErrNotFound) {
			break
		}
	}

	_, err = w.store.Clusters().Get(t.Context(), worldTenant, row.ID)
	require.ErrorIs(t, err, repository.ErrNotFound, "the cluster is deleted")
	left, err := w.store.ManagedResources().ListByOwner(t.Context(), model.OwnerClusterComponents, row.ID)
	require.NoError(t, err)
	require.Empty(t, left)
	require.Empty(t, w.componentSnapshot(t), "component objects left")
	got := slices.Compact(engines.all())
	// mesh first; then its IAM and base, which wait for it only, together
	// (the walk's deletes of one pass run in parallel, in any order).
	first := onlyFirst(got)
	require.Len(t, first, 3, "the walk deleted %v", got)
	require.Equal(t, "mesh", first[0], "the walk deleted %v", got)
	require.ElementsMatch(t, []string{"mesh/cloud-resources", "base"}, first[1:], "the walk deleted %v", got)
	mesh := slices.Index(log.all(), "Release/"+crossplaneaws.HelmReleaseObjectName(w.prefix(), "mesh"))
	base := slices.Index(log.all(), "Release/"+crossplaneaws.HelmReleaseObjectName(w.prefix(), "base"))
	require.True(t, mesh >= 0 && base > mesh, "mesh (which requires base) first: %v", log.all())
}

// onlyFirst is names with each kept at its first place.
func onlyFirst(names []string) []string {
	var out []string
	for _, n := range names {
		if !slices.Contains(out, n) {
			out = append(out, n)
		}
	}
	return out
}

// A Karpenter Release that reads Failed (Helm gave up on it) does not keep
// the pools: the platform pool holds it whatever its state, so stage 3 is
// done once the rest is gone, stage 4 removes the pools and their nodes,
// and stage 5 removes Karpenter after them (rank checks).
func TestWalkOnDeletionAFailedKarpenterDoesNotHoldThePools(t *testing.T) {
	d, _ := newWalkDelOrder(t)
	u := d.releaseOf("karpenter")
	u.Object["status"] = map[string]any{
		"atProvider": map[string]any{"state": "failed"},
		"failed":     int64(crossplaneaws.HelmRollbackLimit),
		"conditions": []any{
			map[string]any{"type": "Ready", "status": "False", "reason": "Unavailable", "lastTransitionTime": "2026-12-01T00:00:00Z"},
			map[string]any{"type": "Synced", "status": "False", "reason": "ReconcileError", "message": gpuErr,
				"lastTransitionTime": "2026-12-01T00:00:00Z"},
		},
	}
	require.NoError(t, d.kube.Update(t.Context(), u))

	messages := d.run(120)

	d.done(messages)
	require.Contains(t, strings.Join(messages, "\n"), "stage 4 of 7")
}
