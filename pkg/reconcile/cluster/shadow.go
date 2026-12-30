package cluster

import (
	"context"
	"fmt"
	"maps"
	"time"

	awseks "github.com/upbound/provider-aws/v2/apis/namespaced/eks/v1beta1"
	awsiam "github.com/upbound/provider-aws/v2/apis/namespaced/iam/v1beta1"

	"github.com/yindia/cluster-vending/pkg/component"
	contract "github.com/yindia/cluster-vending/pkg/component/backend"
	"github.com/yindia/cluster-vending/pkg/config"
	crossplaneaws "github.com/yindia/cluster-vending/pkg/crossplane/aws"
	"github.com/yindia/cluster-vending/pkg/dag"
	"github.com/yindia/cluster-vending/pkg/database/model"
	cloudv1 "github.com/yindia/cluster-vending/pkg/gen/go/cloud/v1"
	"github.com/yindia/cluster-vending/pkg/reconcile/walk"
)

// shadowTimeout bounds the shadow's reads, so a slow management cluster
// never holds a pass up for long.
const shadowTimeout = 30 * time.Second

// shadowPass is what the Helm gate did in one pass, for the component walk
// to be compared with (PROP-08 step 4a).
type shadowPass struct {
	row        *model.Cluster
	in         component.PlatformInput
	plan       crossplaneaws.PlatformPlan
	components []*cloudv1.PlatformComponent
	// views are the cluster's component objects as this pass observed
	// them: what the gate reads IAM failures from.
	views []*cloudv1.ManagedResource
	gate  *helmGate
}

// shadowWalk, with --component-walk=shadow, plans the component walk over
// what this pass planned and the gate applied, and logs one line saying
// where the two differ. It writes nothing (walk.Plan calls no Create,
// Update or Delete) and its failure is a warning: the pass goes on as if
// it had not run.
func (s *Reconciler) shadowWalk(ctx context.Context, p shadowPass) {
	if s.deps.ComponentWalk != config.ComponentWalkShadow || s.deps.Components == nil {
		return
	}
	log := s.logger().With("cluster_id", p.row.ID, "mode", string(config.ComponentWalkShadow))
	defer func() {
		if r := recover(); r != nil {
			log.WarnContext(ctx, "component walk shadow failed", "error", fmt.Sprint(r))
		}
	}()
	ctx, cancel := context.WithTimeout(ctx, shadowTimeout)
	defer cancel()
	report, err := s.shadowReport(ctx, p)
	if err != nil {
		log.WarnContext(ctx, "component walk shadow failed", "error", err.Error())
		return
	}
	attrs := []any{"order", report.order, "state", report.state, "walk_ahead", report.walkAhead,
		"by_design", report.byDesign, "not_comparable", report.notComparable}
	if report.disagrees() {
		log.InfoContext(ctx, "component walk disagrees with the Helm gate", attrs...)
		return
	}
	log.DebugContext(ctx, "component walk agrees with the Helm gate", attrs...)
}

// shadowReport plans the walk and compares it with the pass.
func (s *Reconciler) shadowReport(ctx context.Context, p shadowPass) (shadowReport, error) {
	in, err := s.walkInput(ctx, p.row, p.in, p.plan)
	if err != nil {
		return shadowReport{}, err
	}
	res, err := walk.Plan(ctx, s.deps.Components, in.input)
	if err != nil {
		return shadowReport{}, err
	}
	report := compareShadow(shadowCompare{graph: in.input.Graph, result: res, external: in.input.External, components: p.components,
		written: p.gate.writtenComponents(), rolloutJudged: in.input.Target.Workload != nil,
		iamFailures: iamFailures(in.plan, in.set.desired, p.views), attachmentsReady: attachmentsReady(in.plan, p.views)})
	report.notComparable = in.set.notComparable
	return report, nil
}

// walkInput is what the component walk is given over a pass's plan, the
// same for the shadow and for --component-walk=on: the plan with the
// cluster's OIDC provider ARN in its IRSA roles (a copy), the comparable
// set (comparableSet), its graph with the infrastructure nodes and their
// states (shadowExternal). Retries, the policy and the clock are the
// caller's.
type walkInputs struct {
	plan  crossplaneaws.PlatformPlan
	set   shadowSet
	input walk.Input
}

func (s *Reconciler) walkInput(ctx context.Context, row *model.Cluster, in component.PlatformInput,
	plan crossplaneaws.PlatformPlan) (walkInputs, error) {
	plan, err := withOIDCProviderARN(plan, s.oidcProviderARN(ctx, plan))
	if err != nil {
		return walkInputs{}, err
	}
	// A kept-off component (platform_existing.go) is provided by the
	// cluster: an external node observed from its existing release, so
	// what requires it is walked.
	kept := keptOffComponents(row)
	set, err := comparableSetProvided(in.Entries, plan, func() ([]component.Definition, error) {
		defs, err := s.deps.Platform.Definitions(ctx)
		if err != nil {
			return nil, fmt.Errorf("read the component catalog: %w", err)
		}
		return component.DefinitionsOf(defs), nil
	}, kept)
	if err != nil {
		return walkInputs{}, err
	}
	graph, err := component.Graph(set.defs, set.external()...)
	if err != nil {
		return walkInputs{}, fmt.Errorf("component graph: %w", err)
	}
	external, err := s.shadowExternal(ctx, row)
	if err != nil {
		return walkInputs{}, err
	}
	maps.Copy(external, s.keptOffStates(ctx, row, kept))
	target := contract.Target{TenantID: row.TenantID, ClusterID: row.ID, Prefix: in.Plan.ClusterPrefix, Namespace: in.Plan.Namespace}
	return walkInputs{plan: plan, set: set, input: walk.Input{Graph: graph, Desired: set.desired, External: external,
		Target: target, Now: now()}}, nil
}

// shadowExternal are the infrastructure nodes' states as this pass knows
// them: the cluster from its EKS cluster and own ClusterAuth (Ready on a
// RUNNING cluster, as platformCanStart), the system nodes from the
// default node group the components are planned against, the platform
// pool from what holds the ${platform.*} values back (platformPoolWait),
// the Pod Identity agent from its Addon (podIdentityAgentNodeState).
// Unknown where nothing says.
func (s *Reconciler) shadowExternal(ctx context.Context, row *model.Cluster) (map[string]dag.State, error) {
	records, err := s.deps.Store.ManagedResources().ListByOwner(ctx, model.OwnerCluster, row.ID)
	if err != nil {
		return nil, fmt.Errorf("list cluster resources: %w", err)
	}
	views, err := s.deps.Observe(ctx, records)
	if err != nil {
		return nil, fmt.Errorf("observe cluster resources: %w", err)
	}
	running := row.State == StateRunning
	prefix := crossplaneaws.ClusterPrefix(row.TenantID, row.ID, row.Name)
	return map[string]dag.State{
		component.ClusterNode:  clusterNodeState(running, prefix, views),
		component.SystemNodes:  systemNodesState(running, nodeGroupRecords(records), views),
		component.PlatformPool: s.platformPoolState(ctx, row),
		// The same reading as the gate's (helmGate.podIdentityHold).
		component.PodIdentityAgentNode: podIdentityAgentNodeState(row, prefix, views),
	}, nil
}

// clusterNodeState is the cluster node: Ready once the cluster runs or
// its EKS cluster and own ClusterAuth are Ready.
func clusterNodeState(running bool, prefix string, views []*cloudv1.ManagedResource) dag.State {
	var eks, auth *cloudv1.ManagedResource
	for _, v := range views {
		switch v.GetKind() {
		case awseks.Cluster_Kind:
			eks = v
		case awseks.ClusterAuth_Kind:
			if !crossplaneaws.IsLiveIdentity(prefix, v.GetName()) {
				auth = v
			}
		}
	}
	switch {
	case running || viewState(eks) == dag.Ready && viewState(auth) == dag.Ready:
		return dag.Ready
	case viewState(eks) == dag.Failed || viewState(auth) == dag.Failed:
		return dag.Failed
	case eks != nil:
		return dag.Progressing
	}
	return dag.Unknown
}

// systemNodesState is the default node group's state: the last recorded
// one, as platformInput plans against it. With none recorded the plan
// waits for none either, so a running cluster's is Ready.
func systemNodesState(running bool, groups []model.ManagedResource, views []*cloudv1.ManagedResource) dag.State {
	if len(groups) == 0 {
		if running {
			return dag.Ready
		}
		return dag.Unknown
	}
	name := groups[len(groups)-1].Name
	for _, v := range views {
		if v.GetKind() == awseks.NodeGroup_Kind && v.GetName() == name {
			return viewState(v)
		}
	}
	return dag.Unknown
}

// platformPoolState is Ready when nothing waits for the platform pool
// (it is Ready, or the cluster has none), else what its recorded phase
// says. platformVars passes imported false too: its spec conversion
// carries no importFrom.
func (s *Reconciler) platformPoolState(ctx context.Context, row *model.Cluster) dag.State {
	if s.platformPoolWait(ctx, row, false) == "" {
		return dag.Ready
	}
	pool := storedPlatformPool(storedStatus(row))
	if r := nodeGroupsOfPass(ctx); r != nil && r.platformPool != nil {
		pool = r.platformPool
	}
	switch pool.GetPhase() {
	case cloudv1.NodeGroupPhase_NODE_GROUP_PHASE_FAILED:
		return dag.Failed
	case cloudv1.NodeGroupPhase_NODE_GROUP_PHASE_UNSPECIFIED:
		return dag.Unknown
	default:
		return dag.Progressing
	}
}

// viewState is a managed resource's state as a graph node's; Unknown for
// none.
func viewState(v *cloudv1.ManagedResource) dag.State {
	switch {
	case v == nil:
		return dag.Unknown
	case v.GetState() == cloudv1.ManagedResourceState_MANAGED_RESOURCE_STATE_READY:
		return dag.Ready
	case v.GetState() == cloudv1.ManagedResourceState_MANAGED_RESOURCE_STATE_FAILED:
		return dag.Failed
	case v.GetState() == cloudv1.ManagedResourceState_MANAGED_RESOURCE_STATE_UNSPECIFIED:
		return dag.Unknown
	}
	return dag.Progressing
}

// writtenComponents are the components the gate let a Release of be
// written this pass.
func (g *helmGate) writtenComponents() map[string]bool {
	g.rmu.Lock()
	names := make([]string, 0, len(g.written))
	for n := range g.written {
		names = append(names, n)
	}
	g.rmu.Unlock()
	g.mu.Lock()
	defer g.mu.Unlock()
	out := map[string]bool{}
	for _, n := range names {
		if it, ok := g.items[n]; ok {
			out[it.component] = true
		}
	}
	return out
}

// iamFailures are, for each planned component whose cloud resources node
// is in desired, what the gate reads of its IAM: componentIAMFailure.
func iamFailures(plan crossplaneaws.PlatformPlan, desired map[string]contract.Component,
	views []*cloudv1.ManagedResource) map[string]string {
	out := map[string]string{}
	for _, c := range plan.Components {
		if _, ok := desired[component.CloudResourcesNode(c.Name)]; ok {
			out[c.Name] = componentIAMFailure(c, views)
		}
	}
	return out
}

// attachmentsReady are the components of plan with IAM whose role policy
// attachments the views all have Ready: the gate's wait for its charts.
func attachmentsReady(plan crossplaneaws.PlatformPlan, views []*cloudv1.ManagedResource) map[string]bool {
	ready := map[string]bool{}
	for _, v := range views {
		if v.GetKind() == awsiam.RolePolicyAttachment_Kind && v.GetState() == cloudv1.ManagedResourceState_MANAGED_RESOURCE_STATE_READY {
			ready[v.GetName()] = true
		}
	}
	out := map[string]bool{}
	for _, c := range plan.Components {
		if c.IAM == nil {
			continue
		}
		all, some := true, false
		for _, obj := range crossplaneaws.ComponentIAMResources(*c.IAM) {
			if _, ok := obj.(*awsiam.RolePolicyAttachment); ok {
				some = true
				all = all && ready[obj.GetName()]
			}
		}
		out[c.Name] = some && all
	}
	return out
}
