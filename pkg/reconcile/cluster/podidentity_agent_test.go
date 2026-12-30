package cluster

import (
	"strings"
	"testing"

	xpv2 "github.com/crossplane/crossplane/apis/v2/core/v2"
	awseks "github.com/upbound/provider-aws/v2/apis/namespaced/eks/v1beta1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cloudv1alpha1 "github.com/yindia/cluster-vending/api/v1alpha1"
	"github.com/yindia/cluster-vending/pkg/component"
	contract "github.com/yindia/cluster-vending/pkg/component/backend"
	"github.com/yindia/cluster-vending/pkg/config"
	"github.com/yindia/cluster-vending/pkg/crossplane"
	crossplaneaws "github.com/yindia/cluster-vending/pkg/crossplane/aws"
	"github.com/yindia/cluster-vending/pkg/dag"
	"github.com/yindia/cluster-vending/pkg/database/model"
	cloudv1 "github.com/yindia/cluster-vending/pkg/gen/go/cloud/v1"
	"github.com/yindia/cluster-vending/pkg/reconcile"
	"github.com/yindia/cluster-vending/pkg/reconcile/walk"
)

// podIdentityAgentAddon records the cluster's eks-pod-identity-agent Addon
// and makes it Ready (or not).
func (w world) podIdentityAgentAddon(t *testing.T, ready bool) {
	t.Helper()
	prefix := crossplaneaws.ClusterPrefix(worldTenant, w.row.ID, w.row.Name)
	name := podIdentityAgentAddonName(prefix)
	addon := &awseks.Addon{}
	err := w.kube.Get(t.Context(), client.ObjectKey{Namespace: worldNS, Name: name}, addon)
	if err != nil {
		addon = &awseks.Addon{ObjectMeta: metav1.ObjectMeta{Namespace: worldNS, Name: name, Labels: crossplane.ClusterLabels(worldTenant, w.row.ID)}}
		addon.Spec.ForProvider.AddonName = ptr.To(crossplaneaws.PodIdentityAgent)
		if err := w.kube.Create(t.Context(), addon); err != nil {
			t.Fatal(err)
		}
		records, err := w.store.ManagedResources().ListByOwner(t.Context(), model.OwnerCluster, w.row.ID)
		if err != nil || len(records) == 0 {
			t.Fatalf("cluster records %v: %v", records, err)
		}
		if err := w.store.ManagedResources().Put(t.Context(), []model.ManagedResource{{TenantID: worldTenant,
			CloudAccountID: records[0].CloudAccountID, OwnerKind: model.OwnerCluster, OwnerID: w.row.ID,
			APIVersion: awseks.CRDGroupVersion.String(), Kind: awseks.Addon_Kind, Namespace: worldNS, Name: name}}); err != nil {
			t.Fatal(err)
		}
	}
	if ready {
		addon.SetConditions(xpv2.Available(), xpv2.ReconcileSuccess())
	} else {
		addon.SetConditions(xpv2.Creating(), xpv2.ReconcileSuccess())
	}
	if err := w.kube.Status().Update(t.Context(), addon); err != nil {
		if err := w.kube.Update(t.Context(), addon); err != nil {
			t.Fatal(err)
		}
	}
}

// podIdentityDef gives the definition at i of src a Pod Identity role.
func podIdentityDef(src *fakePlatform, i int) {
	d := &src.defs[i]
	d.Spec.CloudResources = &cloudv1alpha1.ComponentCloudResources{IAMRole: &cloudv1alpha1.ComponentIAMRole{
		Access:            cloudv1alpha1.ComponentIAMAccessPodIdentity,
		ServiceAccounts:   []cloudv1alpha1.ComponentServiceAccount{{Namespace: d.Spec.Namespace, Name: d.Name}},
		ManagedPolicyARNs: []string{"arn:aws:iam::aws:policy/ReadOnlyAccess"}}}
}

// The agent's node: Absent when the cluster's add-ons do not have it,
// else its Addon's state (Unknown before it is observed).
func TestPodIdentityAgentNodeState(t *testing.T) {
	prefix := "p"
	addon := func(st cloudv1.ManagedResourceState) []*cloudv1.ManagedResource {
		return []*cloudv1.ManagedResource{{Kind: awseks.Addon_Kind, Name: podIdentityAgentAddonName(prefix), State: st},
			{Kind: awseks.Addon_Kind, Name: prefix + "-addon-vpc-cni", State: cloudv1.ManagedResourceState_MANAGED_RESOURCE_STATE_FAILED}}
	}
	created := &model.Cluster{Resource: model.Resource{Spec: model.JSON(`{"aws":{}}`)}}
	imported := &model.Cluster{Imported: true, Resource: model.Resource{Spec: model.JSON(`{"aws":{"addons":[{"name":"vpc-cni"}]}}`)}}
	importedWith := &model.Cluster{Imported: true,
		Resource: model.Resource{Spec: model.JSON(`{"aws":{"addons":[{"name":"` + crossplaneaws.PodIdentityAgent + `"}]}}`)}}
	broken := &model.Cluster{Resource: model.Resource{Spec: model.JSON(`{`)}}
	// An adopted EBS CSI driver on IRSA needs no agent; one on Pod
	// Identity pulls it in.
	ebs := model.JSON(`{"aws":{"addons":[{"name":"aws-ebs-csi-driver"}]}}`)
	ebsOnIRSA := &model.Cluster{Imported: true, Resource: model.Resource{Spec: ebs},
		Adoption: model.JSON(`{"addonRoles":{"aws-ebs-csi-driver":{"serviceAccountRoleArn":"arn:aws:iam::1:role/ebs"}}}`)}
	ebsOnPodIdentity := &model.Cluster{Imported: true, Resource: model.Resource{Spec: ebs}}
	for _, tt := range []struct {
		name  string
		row   *model.Cluster
		views []*cloudv1.ManagedResource
		want  dag.State
	}{
		{"created: the defaults have it, Ready", created, addon(cloudv1.ManagedResourceState_MANAGED_RESOURCE_STATE_READY), dag.Ready},
		{"created, being made", created, addon(cloudv1.ManagedResourceState_MANAGED_RESOURCE_STATE_CREATING), dag.Progressing},
		{"created, failed", created, addon(cloudv1.ManagedResourceState_MANAGED_RESOURCE_STATE_FAILED), dag.Failed},
		{"created, not observed yet", created, nil, dag.Unknown},
		{"imported without it", imported, addon(cloudv1.ManagedResourceState_MANAGED_RESOURCE_STATE_READY), dag.Absent},
		{"imported with it", importedWith, addon(cloudv1.ManagedResourceState_MANAGED_RESOURCE_STATE_READY), dag.Ready},
		{"spec unreadable", broken, nil, dag.Unknown},
		{"imported, EBS CSI on IRSA: no agent needed", ebsOnIRSA, nil, dag.Absent},
		{"imported, EBS CSI on Pod Identity: the agent's Addon", ebsOnPodIdentity, addon(cloudv1.ManagedResourceState_MANAGED_RESOURCE_STATE_READY), dag.Ready},
	} {
		if got := podIdentityAgentNodeState(tt.row, prefix, tt.views); got != tt.want {
			t.Errorf("%s: %s, want %s", tt.name, got, tt.want)
		}
	}
}

// With the walk off, the gate does not write a Pod Identity component's
// chart before the agent's Addon is Ready, and says so; once it is, the
// chart is written.
func TestOffModePodIdentityWaitsForTheAgent(t *testing.T) {
	w, src := platformWorld(t)
	podIdentityDef(src, 1)
	w.helmConfig(t)
	w.podIdentityAgentAddon(t, false)

	// The role and its policy, then their attachments and associations.
	var p *platform
	for range 4 {
		w.iamReady(t, "base")
		p = w.install(t)
	}

	if w.release(t, "base") != nil {
		t.Fatal("base written before the Pod Identity agent is Ready")
	}
	base := componentOf(p, "base")
	if !strings.Contains(base.GetMessage(), "waits for eks-pod-identity-agent") {
		t.Fatalf("base = %s %q, want it to wait for eks-pod-identity-agent", base.GetPhase(), base.GetMessage())
	}

	w.podIdentityAgentAddon(t, true)
	w.install(t)
	if w.release(t, "base") == nil {
		t.Fatal("base not written once the agent is Ready")
	}
}

// An IRSA or role-less component does not wait for the agent.
func TestOffModeWithoutPodIdentityDoesNotWait(t *testing.T) {
	w, _ := platformWorld(t)
	w.helmConfig(t)

	w.install(t)

	if w.release(t, "base") == nil {
		t.Fatal("base held without a Pod Identity role")
	}
}

// With the walk on, a Pod Identity component waits for the agent's node:
// held with the walk's reason until its Addon is Ready.
func TestWalkOnPodIdentityWaitsForTheAgent(t *testing.T) {
	w, src := platformWorld(t, walkOnOpts(t), func(d *reconcile.Deps) {
		d.Components = crossplaneFactory(t, d.Kube, stateBackend{state: contract.Status{State: dag.Ready}})
	})
	podIdentityDef(src, 1)
	w.helmConfig(t)
	w.podIdentityAgentAddon(t, false)

	row := w.pass(t, w.cluster(t))

	if w.release(t, "base") != nil {
		t.Fatal("base written before the Pod Identity agent is Ready")
	}
	base := storedComponent(row, "base")
	if base.GetPhase() != cloudv1.ComponentPhase_COMPONENT_PHASE_PENDING ||
		!strings.Contains(base.GetMessage(), "waits for eks-pod-identity-agent") {
		t.Fatalf("base = %s %q, want PENDING waiting for eks-pod-identity-agent", base.GetPhase(), base.GetMessage())
	}

	w.podIdentityAgentAddon(t, true)
	w.pass(t, row)
	if w.release(t, "base") == nil {
		t.Fatal("base not written once the agent is Ready")
	}
}

// The walk names the agent by its add-on.
func TestWalkedReasonNamesTheAgent(t *testing.T) {
	g, err := component.Graph([]component.Definition{{Name: "dns", RequiresInfrastructure: []string{component.SystemNodes},
		CloudResources: component.CloudResources{IAMRole: &component.IAMRole{Access: component.PodIdentity}}}}, component.Infrastructure()...)
	if err != nil {
		t.Fatal(err)
	}
	ext := map[string]dag.State{component.ClusterNode: dag.Ready, component.SystemNodes: dag.Ready, component.PlatformPool: dag.Ready,
		component.PodIdentityAgentNode: dag.Absent}
	res := walkPlanOver(g, ext, map[string]dag.State{"dns": dag.Absent, component.CloudResourcesNode("dns"): dag.Ready})
	w := &walked{in: walkInputs{input: walk.Input{Graph: g, External: ext}}, result: res, below: map[string][]string{}}

	if got := w.reason("dns"); got != "waits for eks-pod-identity-agent (Pod Identity): the cluster's add-ons do not have it; add eks-pod-identity-agent to spec.aws.addons" {
		t.Errorf("reason = %q", got)
	}
}

// The gate and the walk wait for the agent alike: while it is not Ready
// the shadow finds no disagreement over a Pod Identity component, and
// once it is, none either.
func TestShadowAgreesOnThePodIdentityAgent(t *testing.T) {
	w := shadowWorld(t, config.ComponentWalkShadow, func(d *reconcile.Deps) {
		d.Components = crossplaneFactory(t, d.Kube, stateBackend{state: contract.Status{State: dag.Ready}})
	})
	podIdentityDef(w.src, 1)
	w.helmConfig(t)
	w.podIdentityAgentAddon(t, false)
	for range 4 {
		w.iamReady(t, "base")
		w.install(t)
	}
	if w.release(t, "base") != nil {
		t.Fatal("base written before the agent is Ready")
	}
	w.podIdentityAgentAddon(t, true)
	w.install(t)
	if w.release(t, "base") == nil {
		t.Fatal("base not written once the agent is Ready")
	}

	for _, r := range w.logs.shadow() {
		for _, key := range []string{"order", "state", "walk_ahead"} {
			if v := attr(r, key); v != "" && v != "[]" {
				t.Errorf("%s = %q", key, v)
			}
		}
	}
}
