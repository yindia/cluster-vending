package cluster

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/yindia/cluster-vending/pkg/component"
	contract "github.com/yindia/cluster-vending/pkg/component/backend"
	"github.com/yindia/cluster-vending/pkg/config"
	crossplaneaws "github.com/yindia/cluster-vending/pkg/crossplane/aws"
	"github.com/yindia/cluster-vending/pkg/dag"
	"github.com/yindia/cluster-vending/pkg/database/model"
	cloudv1 "github.com/yindia/cluster-vending/pkg/gen/go/cloud/v1"
	"github.com/yindia/cluster-vending/pkg/reconcile"
	"github.com/yindia/cluster-vending/pkg/reconcile/walk"
)

const (
	ready      = cloudv1.ComponentPhase_COMPONENT_PHASE_READY
	installing = cloudv1.ComponentPhase_COMPONENT_PHASE_INSTALLING
	pending    = cloudv1.ComponentPhase_COMPONENT_PHASE_PENDING
)

// shadowGraph is karpenter, then istio-base and istiod (which requires
// it and the platform pool), and metrics with no edge.
func shadowGraph(t *testing.T) *dag.Graph {
	t.Helper()
	g, err := component.Graph([]component.Definition{
		{Name: "karpenter", RequiresInfrastructure: []string{component.SystemNodes}},
		{Name: "istio-base"},
		{Name: "istiod", Requires: []string{"istio-base"}, RequiresInfrastructure: []string{component.PlatformPool}},
		{Name: "metrics"},
	}, component.Infrastructure()...)
	if err != nil {
		t.Fatal(err)
	}
	return g
}

func infraReady() map[string]dag.State {
	return map[string]dag.State{component.ClusterNode: dag.Ready, component.SystemNodes: dag.Ready, component.PlatformPool: dag.Ready}
}

// walkPlanOver is the walk's plan over states (name -> state).
func walkPlanOver(g *dag.Graph, external map[string]dag.State, states map[string]dag.State) walk.Result {
	all := map[string]dag.State{}
	statuses := map[string]contract.Status{}
	for n, s := range external {
		all[n] = s
	}
	for n, s := range states {
		all[n], statuses[n] = s, contract.Status{State: s}
	}
	return walk.Result{Step: g.Install(all), Statuses: statuses}
}

func phase(name string, p cloudv1.ComponentPhase, message string) *cloudv1.PlatformComponent {
	return &cloudv1.PlatformComponent{Name: name, Phase: p, Message: message}
}

func TestCompareShadow(t *testing.T) {
	g := shadowGraph(t)
	held := "waiting for Helm release x to settle (" + oneHelmOperation + ")"
	for _, tt := range []struct {
		name       string
		external   map[string]dag.State
		states     map[string]dag.State
		components []*cloudv1.PlatformComponent
		written    []string
		judged     bool
		want       string
	}{
		{name: "agree", states: map[string]dag.State{"karpenter": dag.Ready, "istio-base": dag.Ready, "istiod": dag.Ready, "metrics": dag.Ready},
			components: []*cloudv1.PlatformComponent{phase("karpenter", ready, ""), phase("istio-base", ready, ""), phase("istiod", ready, ""), phase("metrics", ready, "")},
			want:       "order=[] state=[] ahead=[] design=[]"},
		{name: "one Helm operation at a time",
			states:     map[string]dag.State{"karpenter": dag.Ready, "istio-base": dag.Progressing, "istiod": dag.Absent, "metrics": dag.Absent},
			components: []*cloudv1.PlatformComponent{phase("karpenter", ready, ""), phase("istio-base", installing, ""), phase("istiod", pending, "waiting for istio-base"), phase("metrics", pending, held)},
			written:    []string{"istio-base"},
			want:       "order=[] state=[] ahead=[] design=[metrics: walk would create it, gate held it (" + held + ")]"},
		{name: "written out of order",
			external:   map[string]dag.State{component.ClusterNode: dag.Ready, component.SystemNodes: dag.Ready, component.PlatformPool: dag.Progressing},
			states:     map[string]dag.State{"karpenter": dag.Ready, "istio-base": dag.Ready, "istiod": dag.Progressing, "metrics": dag.Ready},
			components: []*cloudv1.PlatformComponent{phase("karpenter", ready, ""), phase("istio-base", ready, ""), phase("istiod", installing, ""), phase("metrics", ready, "")},
			written:    []string{"istiod"},
			want:       "order=[istiod: written while platform-pool is Progressing] state=[] ahead=[] design=[]"},
		{name: "held by an order the graph does not have",
			states:     map[string]dag.State{"karpenter": dag.Progressing, "istio-base": dag.Absent, "istiod": dag.Absent, "metrics": dag.Ready},
			components: []*cloudv1.PlatformComponent{phase("karpenter", installing, ""), phase("istio-base", pending, "waiting for karpenter"), phase("istiod", pending, ""), phase("metrics", ready, "")},
			written:    []string{"karpenter"},
			want:       "order=[] state=[] ahead=[istio-base: walk would create it, gate held it (waiting for karpenter)] design=[]"},
		{name: "readiness read differently",
			states:     map[string]dag.State{"karpenter": dag.Ready, "istio-base": dag.Ready, "istiod": dag.Ready, "metrics": dag.Progressing},
			components: []*cloudv1.PlatformComponent{phase("karpenter", ready, ""), phase("istio-base", ready, ""), phase("istiod", ready, ""), phase("metrics", ready, "")},
			want:       "order=[] state=[metrics: gate READY, walk Progressing] ahead=[] design=[]"},
		{name: "rollout not judged without a workload client",
			states:     map[string]dag.State{"karpenter": dag.Ready, "istio-base": dag.Ready, "istiod": dag.Absent, "metrics": dag.Ready},
			components: []*cloudv1.PlatformComponent{phase("karpenter", ready, ""), phase("istio-base", installing, "waiting for deployment/x"), phase("istiod", pending, "waiting for chart istio-base to roll out"), phase("metrics", ready, "")},
			want: "order=[] state=[] ahead=[] design=[istio-base: gate INSTALLING, walk Ready (the walk judges no rollout without a workload client) " +
				"istiod: walk would create it, gate held it (waiting for chart istio-base to roll out) (a requirement rolls out, which the walk does not judge)]"},
		{name: "rollout judged: a real disagreement",
			states:     map[string]dag.State{"karpenter": dag.Ready, "istio-base": dag.Ready, "istiod": dag.Ready, "metrics": dag.Ready},
			components: []*cloudv1.PlatformComponent{phase("karpenter", ready, ""), phase("istio-base", installing, ""), phase("istiod", ready, ""), phase("metrics", ready, "")},
			judged:     true,
			want:       "order=[] state=[istio-base: gate INSTALLING, walk Ready] ahead=[] design=[]"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ext := tt.external
			if ext == nil {
				ext = infraReady()
			}
			written := map[string]bool{}
			for _, n := range tt.written {
				written[n] = true
			}
			r := compareShadow(shadowCompare{graph: g, result: walkPlanOver(g, ext, tt.states), external: ext,
				components: tt.components, written: written, rolloutJudged: tt.judged})

			got := fmt.Sprintf("order=%v state=%v ahead=%v design=%v", r.order, r.state, r.walkAhead, r.byDesign)
			if got != tt.want {
				t.Errorf("got  %s\nwant %s", got, tt.want)
			}
			if r.disagrees() != (len(r.order)+len(r.state)+len(r.walkAhead) > 0) {
				t.Error("disagrees")
			}
		})
	}
}

func planOf(name string, requires ...string) (component.PlatformEntry, crossplaneaws.PlatformComponentPlan) {
	return component.PlatformEntry{Definition: component.Definition{Name: name, Requires: requires}},
		crossplaneaws.PlatformComponentPlan{Name: name, Requires: requires, Main: chartPlan(name)}
}

// The set leaves out what FromPlan refuses and, transitively, what
// requires it or a component the plan does not have; a bundle is in only
// when all its members are; the catalog is read only for a requirement
// that is no planned component.
func TestComparableSet(t *testing.T) {
	entries, plan := []component.PlatformEntry{}, crossplaneaws.PlatformPlan{}
	add := func(e component.PlatformEntry, p crossplaneaws.PlatformComponentPlan) {
		entries, plan.Components = append(entries, e), append(plan.Components, p)
	}
	add(planOf("a"))
	add(planOf("b", "a"))
	e, waits := planOf("w")
	waits.WaitsFor = "cluster.endpoint"
	add(e, waits)
	add(planOf("x", "w"))
	add(planOf("y", "x"))
	add(planOf("z", "gone"))
	add(planOf("u", "ab"))
	add(planOf("v", "aw"))
	reads := 0
	catalog := func() ([]component.Definition, error) {
		reads++
		return []component.Definition{{Name: "ab", Includes: []string{"a", "b"}}, {Name: "aw", Includes: []string{"a", "w"}}}, nil
	}

	set, err := comparableSet(entries, plan, catalog)
	if err != nil {
		t.Fatal(err)
	}

	var names []string
	for _, d := range set.defs {
		names = append(names, d.Name)
	}
	if got := strings.Join(names, ","); got != "a,b,u,ab" {
		t.Errorf("graph = %s", got)
	}
	if len(set.desired) != 3 || set.desired["u"].Kind != contract.KindHelm {
		t.Errorf("desired = %v", set.desired)
	}
	want := "v: requires bundle aw, not all of whose members are comparable|w: its values still wait for cluster.endpoint|" +
		"x: requires w, which is not comparable|y: requires x, which is not comparable|z: requires gone, which is not planned"
	if got := strings.Join(set.notComparable, "|"); got != want {
		t.Errorf("not comparable\n got %s\nwant %s", got, want)
	}
	if reads != 1 {
		t.Errorf("catalog read %d times", reads)
	}

	if _, err := comparableSet(entries[:2], crossplaneaws.PlatformPlan{Components: plan.Components[:2]}, func() ([]component.Definition, error) {
		return nil, errors.New("must not be read")
	}); err != nil {
		t.Errorf("catalog read with every requirement planned: %v", err)
	}
	if _, err := comparableSet(entries, plan, func() ([]component.Definition, error) { return nil, errors.New("down") }); err == nil {
		t.Error("a catalog error is not returned")
	}
}

func TestExternalStates(t *testing.T) {
	prefix := "p"
	view := func(kind, name string, st cloudv1.ManagedResourceState) *cloudv1.ManagedResource {
		return &cloudv1.ManagedResource{Kind: kind, Name: name, State: st}
	}
	readyEKS := view("Cluster", prefix, cloudv1.ManagedResourceState_MANAGED_RESOURCE_STATE_READY)
	readyAuth := view("ClusterAuth", prefix+"-auth", cloudv1.ManagedResourceState_MANAGED_RESOURCE_STATE_READY)
	creating := view("Cluster", prefix, cloudv1.ManagedResourceState_MANAGED_RESOURCE_STATE_CREATING)
	failed := view("Cluster", prefix, cloudv1.ManagedResourceState_MANAGED_RESOURCE_STATE_FAILED)
	for _, tt := range []struct {
		running bool
		views   []*cloudv1.ManagedResource
		want    dag.State
	}{
		{true, nil, dag.Ready},
		{false, []*cloudv1.ManagedResource{readyEKS, readyAuth}, dag.Ready},
		{false, []*cloudv1.ManagedResource{readyEKS}, dag.Progressing},
		{false, []*cloudv1.ManagedResource{creating}, dag.Progressing},
		{false, []*cloudv1.ManagedResource{failed}, dag.Failed},
		{false, nil, dag.Unknown},
	} {
		if got := clusterNodeState(tt.running, prefix, tt.views); got != tt.want {
			t.Errorf("cluster running=%v %v: %s, want %s", tt.running, tt.views, got, tt.want)
		}
	}
	groups := []model.ManagedResource{{Kind: KindNodeGroup, Name: "old"}, {Kind: KindNodeGroup, Name: "ng"}}
	for _, tt := range []struct {
		running bool
		groups  []model.ManagedResource
		views   []*cloudv1.ManagedResource
		want    dag.State
	}{
		{true, nil, nil, dag.Ready},
		{false, nil, nil, dag.Unknown},
		{true, groups, []*cloudv1.ManagedResource{view("NodeGroup", "ng", cloudv1.ManagedResourceState_MANAGED_RESOURCE_STATE_UPDATING)}, dag.Progressing},
		{false, groups, []*cloudv1.ManagedResource{view("NodeGroup", "ng", cloudv1.ManagedResourceState_MANAGED_RESOURCE_STATE_READY)}, dag.Ready},
		{false, groups, []*cloudv1.ManagedResource{view("NodeGroup", "old", cloudv1.ManagedResourceState_MANAGED_RESOURCE_STATE_READY)}, dag.Unknown},
	} {
		if got := systemNodesState(tt.running, tt.groups, tt.views); got != tt.want {
			t.Errorf("system nodes running=%v %v: %s, want %s", tt.running, tt.views, got, tt.want)
		}
	}
}

// The platform pool is Ready when nothing waits for it, else its recorded
// phase.
func TestPlatformPoolState(t *testing.T) {
	rowWith := func(pool *cloudv1.NodeGroupStatus) *model.Cluster {
		st := &cloudv1.ClusterStatus{}
		if pool != nil {
			st.NodeGroups = []*cloudv1.NodeGroupStatus{pool}
		}
		raw, err := Encode(st)
		if err != nil {
			t.Fatal(err)
		}
		return &model.Cluster{Resource: model.Resource{Status: raw}}
	}
	pool := func(p cloudv1.NodeGroupPhase) *cloudv1.NodeGroupStatus {
		return &cloudv1.NodeGroupStatus{Name: crossplaneaws.PoolPlatform, PlatformManaged: true, Phase: p}
	}
	off := New(reconcile.Deps{})
	on := New(reconcile.Deps{NodeGroups: config.NodeGroups{Platform: config.PlatformNodePool{InstanceFamilies: []string{"m7i"}}}})
	for _, tt := range []struct {
		s    *Reconciler
		pool *cloudv1.NodeGroupStatus
		want dag.State
	}{
		{off, nil, dag.Ready},
		{on, nil, dag.Unknown},
		{on, pool(cloudv1.NodeGroupPhase_NODE_GROUP_PHASE_READY), dag.Ready},
		{on, pool(cloudv1.NodeGroupPhase_NODE_GROUP_PHASE_PENDING), dag.Progressing},
		{on, pool(cloudv1.NodeGroupPhase_NODE_GROUP_PHASE_FAILED), dag.Failed},
	} {
		if got := tt.s.platformPoolState(t.Context(), rowWith(tt.pool)); got != tt.want {
			t.Errorf("pool %v: %s, want %s", tt.pool, got, tt.want)
		}
	}
}
