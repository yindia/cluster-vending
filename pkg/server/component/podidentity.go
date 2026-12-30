package component

import (
	"context"
	"errors"
	"slices"

	"connectrpc.com/connect/v2"

	corecluster "github.com/yindia/cluster-vending/pkg/cluster"
	crossplaneaws "github.com/yindia/cluster-vending/pkg/crossplane/aws"
	"github.com/yindia/cluster-vending/pkg/database/model"
	"github.com/yindia/cluster-vending/pkg/database/repository"
	cloudv1 "github.com/yindia/cluster-vending/pkg/gen/go/cloud/v1"
	reconcilecluster "github.com/yindia/cluster-vending/pkg/reconcile/cluster"
	"github.com/yindia/cluster-vending/pkg/server/service"
)

// agentChange is what enabling a component whose IAM role is reached
// through EKS Pod Identity does to a cluster without the Pod Identity
// agent: its pods get no credentials without it, so the enable adds
// eks-pod-identity-agent to the cluster's add-ons (spec, the spec with
// it) and says so (reason). A cluster the platform created has it
// already (the default add-ons); an imported one has the add-ons its
// import found. Disabling the component later keeps the agent.
type agentChange struct {
	spec   *cloudv1.ClusterSpec
	reason string
}

// podIdentityAgentChange is the change a's enable makes; none when the
// component does not use Pod Identity or the cluster has the agent. A
// spec without a Kubernetes version is left as it is (an add-on change
// would resolve the version again): the reason then says to add the
// agent.
func podIdentityAgentChange(a *accepted) (agentChange, error) {
	if a.entry == nil || a.clusterRow == nil || a.entry.IsBundle() {
		return agentChange{}, nil
	}
	if r := a.entry.CloudResources.IAMRole; r == nil || r.UsesIRSA() {
		return agentChange{}, nil
	}
	row := a.clusterRow
	spec, err := reconcilecluster.SpecOf(row)
	if err != nil {
		return agentChange{}, connect.NewError(connect.CodeInternal, err.Error())
	}
	agent := crossplaneaws.PodIdentityAgent
	irsa := corecluster.IRSAAddons(reconcilecluster.Adoption(row).AddonRoles)
	addons := corecluster.ResolveAddonsAdopted(spec.GetAws().GetAddons(), row.Imported, irsa)
	if agent == "" || slices.ContainsFunc(addons, func(x *cloudv1.AwsAddon) bool { return x.GetName() == agent }) {
		return agentChange{}, nil
	}
	why := corecluster.PodIdentityAgentReason([]string{a.entry.Name})
	if spec.GetControlPlane().GetKubernetesVersion() == "" {
		return agentChange{reason: "needs " + agent + ": " + why + "; add it to the cluster's spec.aws.addons"}, nil
	}
	if spec.GetAws() == nil {
		spec.Provider = &cloudv1.ClusterSpec_Aws{Aws: &cloudv1.AwsClusterSpec{}}
	}
	spec.GetAws().Addons = corecluster.WithPodIdentityAgentAdopted(addons, []string{a.entry.Name}, irsa)
	return agentChange{spec: spec, reason: "adds " + agent + ": " + why}, nil
}

// addPodIdentityAgent stores c's spec as the cluster's next generation,
// an add-on change: the reconciler resolves the agent's version before it
// applies it, as for an UpdateCluster of spec.aws.addons.
func (s *Service) addPodIdentityAgent(ctx context.Context, row *model.Cluster, c agentChange) error {
	if c.spec == nil {
		return nil
	}
	raw, err := reconcilecluster.Encode(c.spec)
	if err != nil {
		return connect.NewError(connect.CodeInternal, err.Error())
	}
	next := *row
	next.Spec = raw
	next.Generation++
	next.State = reconcilecluster.StateUpdating
	reconcilecluster.ClearFailure(&next)
	if err := s.deps.Store.Clusters().Update(ctx, &next); err != nil {
		if errors.Is(err, repository.ErrConflict) {
			return connect.NewError(connect.CodeAborted, "cluster "+row.Name+" changed while its Pod Identity agent was added; try again")
		}
		return service.ToConnect(err)
	}
	s.logger().InfoContext(ctx, "cluster add-on added for a component", "tenant_id", row.TenantID, "cluster_id", row.ID,
		"addon", crossplaneaws.PodIdentityAgent, "reason", c.reason)
	return nil
}
