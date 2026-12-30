package cluster

import (
	"context"
	"slices"

	awseks "github.com/upbound/provider-aws/v2/apis/namespaced/eks/v1beta1"

	corecluster "github.com/yindia/cluster-vending/pkg/cluster"
	crossplaneaws "github.com/yindia/cluster-vending/pkg/crossplane/aws"
	"github.com/yindia/cluster-vending/pkg/dag"
	"github.com/yindia/cluster-vending/pkg/database/model"
	cloudv1 "github.com/yindia/cluster-vending/pkg/gen/go/cloud/v1"
)

// The EKS Pod Identity agent is what a component whose role is reached
// through Pod Identity waits for: its pods get no credentials before the
// agent runs. The walk has it as the external node
// component.PodIdentityAgentNode, which such a component requires
// (component.Graph); with the walk off the Helm gate holds the
// component's charts while the agent is not Ready (helmGate.decide). Both
// read the same state, the cluster's eks-pod-identity-agent Addon.

// podIdentityAgentWait is what a Pod Identity component's charts wait for
// while the agent is not Ready.
const podIdentityAgentWait = "waits for eks-pod-identity-agent (Pod Identity)"

// podIdentityAgentAddonName is the name of the cluster's Pod Identity
// agent Addon object.
func podIdentityAgentAddonName(prefix string) string {
	return prefix + "-addon-" + crossplaneaws.PodIdentityAgent
}

// podIdentityAgentNodeState is the agent's state: Absent when the cluster's
// add-ons do not have it (an imported cluster that runs none:
// corecluster.ResolveAddons), else its Addon's (viewState: Unknown while
// it is not observed). Unknown when the spec cannot be read.
func podIdentityAgentNodeState(row *model.Cluster, prefix string, views []*cloudv1.ManagedResource) dag.State {
	spec, err := SpecOf(row)
	if err != nil {
		return dag.Unknown
	}
	addons := corecluster.ResolveAddonsAdopted(spec.GetAws().GetAddons(), row.Imported, corecluster.IRSAAddons(Adoption(row).AddonRoles))
	if !slices.ContainsFunc(addons, func(a *cloudv1.AwsAddon) bool { return a.GetName() == crossplaneaws.PodIdentityAgent }) {
		return dag.Absent
	}
	name := podIdentityAgentAddonName(prefix)
	for _, v := range views {
		if v.GetKind() == awseks.Addon_Kind && v.GetName() == name {
			return viewState(v)
		}
	}
	return dag.Unknown
}

// podIdentityAgentState is podIdentityAgentNodeState over the cluster's
// recorded objects as observed now; Unknown when they cannot be read.
func (s *Reconciler) podIdentityAgentState(ctx context.Context, row *model.Cluster) dag.State {
	records, err := s.deps.Store.ManagedResources().ListByOwner(ctx, model.OwnerCluster, row.ID)
	if err != nil {
		return dag.Unknown
	}
	views, err := s.deps.Observe(ctx, records)
	if err != nil {
		return dag.Unknown
	}
	return podIdentityAgentNodeState(row, crossplaneaws.ClusterPrefix(row.TenantID, row.ID, row.Name), views)
}

// podIdentityAgentHold is why a Pod Identity component's chart is held
// while the agent is in state; "" once it is Ready.
func podIdentityAgentHold(state dag.State) string {
	switch state {
	case dag.Ready:
		return ""
	case dag.Absent:
		return podIdentityAgentWait + ": the cluster's add-ons do not have it; add " + crossplaneaws.PodIdentityAgent + " to spec.aws.addons"
	case dag.Unknown, dag.Progressing, dag.OutOfDate, dag.Failed:
	}
	return podIdentityAgentWait + ": its add-on is " + state.String()
}

// usesPodIdentity reports whether a planned component's role is reached
// through Pod Identity.
func usesPodIdentity(c crossplaneaws.PlatformComponentPlan) bool {
	return c.IAM != nil && c.IAM.Access == crossplaneaws.ComponentAccessPodIdentity
}
