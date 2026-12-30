package walk

import (
	"errors"
	"testing"
	"time"

	"github.com/yindia/cluster-vending/pkg/component/backend"
	"github.com/yindia/cluster-vending/pkg/dag"
)

// Removing components deletes them in reverse order among themselves (the
// removed dependent first) while the rest stays, and a component added in
// the same edit installs in the same passes.
func TestRemoveWhileInstalling(t *testing.T) {
	nodes, kinds := catalog()
	nodes = append(nodes, dag.Node{Name: "kyverno", Requires: []string{"system-nodes"}})
	kinds["kyverno"] = backend.KindHelm
	fx := newFixture(t, func() ([]dag.Node, map[string]backend.Kind) { return nodes, kinds })
	kyverno := fx.desired["kyverno"]
	delete(fx.desired, "kyverno")
	fx.removed["kyverno"] = kyverno // not installed yet: removed and Absent
	fx.install()
	fx.removed = map[string]backend.Component{}
	fx.desired["kyverno"] = kyverno
	fx.remove("cert-manager", "app", "dashboards")

	res := fx.pass()
	eq(t, "delete", res.Step.Delete, []string{"app", "dashboards"})
	eq(t, "waiting", res.Step.Waiting, []string{"cert-manager"})
	eq(t, "create in the same pass", res.Step.Create, []string{"kyverno"})
	eqv(t, "requeue", res.RequeueAfter, Poll)

	res = fx.pass()
	eq(t, "delete again while deleting", res.Step.Delete, []string{"app", "dashboards"})
	eq(t, "still waiting", res.Step.Waiting, []string{"cert-manager"})

	fx.settle()
	res = fx.pass()
	eq(t, "delete", res.Step.Delete, []string{"cert-manager"})
	fx.settle()
	res = fx.pass()
	if !res.Step.Done || res.RequeueAfter != 0 {
		t.Errorf("done %v, requeue %v: %+v", res.Step.Done, res.RequeueAfter, res.Step)
	}
	for _, n := range []string{"coredns", "vpc-cni", "metrics", "logs", "kyverno"} {
		if s := fx.state(n); s != dag.Ready {
			t.Errorf("%s = %v, want Ready", n, s)
		}
	}
	for _, n := range []string{"cert-manager", "app", "dashboards"} {
		if s := res.Statuses[n].State; s != dag.Absent {
			t.Errorf("%s = %v, want Absent", n, s)
		}
		if n := fx.w.count("update", n); n != 0 {
			t.Errorf("removed node updated %d times", n)
		}
	}
}

// Removing everything uninstalls in reverse DAG order; the infrastructure
// is never read or acted on, and the walk is done once every component is
// gone, whatever state the infrastructure is in.
func TestFullUninstall(t *testing.T) {
	fx := newFixture(t, catalog)
	fx.install()
	for n := range fx.desired {
		fx.remove(n)
	}
	fx.external["system-nodes"] = dag.Progressing

	want := [][]string{{"app", "dashboards"}, {"logs", "metrics", "cert-manager"}, {"coredns", "vpc-cni"}}
	for i, del := range want {
		res := fx.pass()
		eq(t, "delete", res.Step.Delete, del)
		if res.Step.Done {
			t.Fatalf("done at pass %d", i+1)
		}
		fx.settle()
	}
	res := fx.pass()
	if !res.Step.Done || res.RequeueAfter != 0 || len(res.Retries) != 0 {
		t.Errorf("done %v, requeue %v, retries %v", res.Step.Done, res.RequeueAfter, res.Retries)
	}
	for _, n := range []string{"cluster", "system-nodes"} {
		if c := fx.w.count("status", n) + fx.w.count("delete", n); c != 0 {
			t.Errorf("external %s called %d times", n, c)
		}
	}
}

// A failing Delete backs off like a failing Create; Absent clears it.
func TestDeleteFailureBacksOff(t *testing.T) {
	fx := newFixture(t, small)
	fx.install()
	fx.remove("coredns")
	fx.w.fail("delete", "coredns", errors.New("finalizer stuck"))

	res := fx.pass()
	if r := res.Retries["coredns"]; r.Attempts != 1 || r.LastError != "finalizer stuck" {
		t.Errorf("retry = %+v", r)
	}
	eqv(t, "requeue", res.RequeueAfter, time.Minute)
	res = fx.pass()
	eq(t, "backing off", res.Step.BackingOff, []string{"coredns"})

	fx.w.fail("delete", "coredns", nil)
	fx.now = t0.Add(time.Minute)
	fx.pass()
	fx.settle()
	res = fx.pass()
	if _, ok := res.Retries["coredns"]; ok || !res.Step.Done {
		t.Errorf("retries %v, done %v", res.Retries, res.Step.Done)
	}
}

// A removed component its engine reports Failed is retried with Delete
// when due, once nothing removed and present requires it.
func TestFailedRemovalRetriedWithDelete(t *testing.T) {
	fx := newFixture(t, small)
	fx.install()
	fx.w.mem.Fail(fx.target, fx.desired["vpc-cni"])
	fx.remove("vpc-cni", "cert-manager")

	res := fx.pass()
	eq(t, "delete", res.Step.Delete, []string{"cert-manager"})
	eq(t, "failed", res.Step.Failed, []string{"vpc-cni"})
	if n := fx.w.count("delete", "vpc-cni"); n != 0 {
		t.Errorf("vpc-cni deleted %d times under a present cert-manager", n)
	}
	fx.settle() // cert-manager goes; vpc-cni settles Ready
	fx.w.mem.Fail(fx.target, fx.removed["vpc-cni"])

	res = fx.pass()
	if n := fx.w.count("delete", "vpc-cni"); n != 1 || fx.w.count("update", "vpc-cni") != 0 {
		t.Errorf("Failed removed node: %d deletes, %d updates; want a Delete", n, fx.w.count("update", "vpc-cni"))
	}
	if r := res.Retries["vpc-cni"]; r.Attempts != 1 {
		t.Errorf("retry = %+v", r)
	}
}

// poolCatalog is a cluster whose platform pool requires the NodeProvisioner
// (as component.Graph builds it): karpenter on the node group with its
// IAM, a chart on the pool.
func poolCatalog() ([]dag.Node, map[string]backend.Kind) {
	nodes := []dag.Node{
		{Name: "cluster", External: true},
		{Name: "system-nodes", External: true, Requires: []string{"cluster"}},
		{Name: "karpenter/cloud-resources", Requires: []string{"cluster"}},
		{Name: "karpenter", Requires: []string{"system-nodes", "karpenter/cloud-resources"}},
		{Name: "platform-pool", External: true, Requires: []string{"system-nodes", "karpenter"}},
		{Name: "istiod", Requires: []string{"platform-pool"}},
	}
	return nodes, map[string]backend.Kind{"karpenter/cloud-resources": backend.KindCrossplane,
		"karpenter": backend.KindHelm, "istiod": backend.KindHelm}
}

// Removing everything while the platform pool is present removes what runs
// on it and holds the NodeProvisioner and its IAM, a failed one's retry
// too; once the pool is Absent they go, the chart before its IAM.
func TestThePlatformPoolHoldsTheNodeProvisioner(t *testing.T) {
	fx := newFixture(t, poolCatalog)
	fx.install()
	for n := range fx.desired {
		fx.remove(n)
	}

	res := fx.pass()
	eq(t, "delete", res.Step.Delete, []string{"istiod"})
	eq(t, "waiting", res.Step.Waiting, []string{"karpenter/cloud-resources", "karpenter"})
	fx.settle()
	fx.w.mem.Fail(fx.target, fx.removed["karpenter"])
	fx.now = t0.Add(time.Hour)
	for range 2 {
		res = fx.pass()
		eq(t, "nothing while the pool is present", res.Step.Delete, nil)
		if res.Step.Done || fx.w.count("delete", "karpenter") != 0 {
			t.Fatalf("done %v, karpenter deleted %d times while the pool is present", res.Step.Done, fx.w.count("delete", "karpenter"))
		}
	}
	delete(fx.external, "platform-pool") // not observed: Unknown holds as well
	res = fx.pass()
	if fx.w.count("delete", "karpenter") != 0 {
		t.Fatalf("karpenter deleted while the pool is Unknown: %+v", res.Step)
	}

	fx.external["platform-pool"] = dag.Absent
	res = fx.pass()
	if fx.w.count("delete", "karpenter") != 1 {
		t.Fatalf("karpenter not deleted once the pool is gone: %+v", res.Step)
	}
	eq(t, "its IAM after it", res.Step.Waiting, []string{"karpenter/cloud-resources"})
	fx.settle()
	res = fx.pass()
	eq(t, "then its IAM", res.Step.Delete, []string{"karpenter/cloud-resources"})
	fx.settle()
	if res = fx.pass(); !res.Step.Done {
		t.Errorf("not done: %+v", res.Step)
	}
}
