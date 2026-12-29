package walk

import (
	"errors"
	"strings"
	"testing"

	"github.com/yindia/cluster-vending/pkg/dag"
)

// A fresh cluster installs in DAG order over several passes: nodes that do
// not depend on each other go in the same pass, and nothing goes before
// what it requires is Ready.
func TestFreshClusterInstallsInOrder(t *testing.T) {
	fx := newFixture(t, catalog)

	res := fx.pass()
	eq(t, "pass 1 create", res.Step.Create, []string{"coredns", "logs", "metrics", "vpc-cni"})
	eqv(t, "pass 1 requeue", res.RequeueAfter, Poll)

	res = fx.pass()
	eq(t, "unsettled create", res.Step.Create, nil)
	eq(t, "unsettled in progress", res.Step.InProgress, []string{"coredns", "logs", "metrics", "vpc-cni"})
	eqv(t, "unsettled requeue", res.RequeueAfter, Poll)
	if n := fx.w.count("create", "coredns"); n != 1 {
		t.Errorf("coredns created %d times, want 1", n)
	}

	fx.settle()
	res = fx.pass()
	eq(t, "pass 3 create", res.Step.Create, []string{"cert-manager"})

	fx.settle()
	res = fx.pass()
	eq(t, "pass 4 create", res.Step.Create, []string{"app", "dashboards"})

	fx.settle()
	res = fx.pass()
	if !res.Step.Done || res.RequeueAfter != 0 {
		t.Errorf("last pass: done %v, requeue %v; want done, 0", res.Step.Done, res.RequeueAfter)
	}
	if len(res.Retries) != 0 {
		t.Errorf("retries = %v, want none", res.Retries)
	}
	if s := res.Statuses["app"]; s.State != dag.Ready {
		t.Errorf("app status = %+v", s)
	}
	if s := res.Statuses["system-nodes"]; s.State != dag.Ready {
		t.Errorf("system-nodes status = %+v", s)
	}
}

// While the node group is not Ready, nothing on it is created.
func TestExternalNotReadyHolds(t *testing.T) {
	fx := newFixture(t, catalog)
	fx.external["system-nodes"] = dag.Progressing

	res := fx.pass()
	eq(t, "create", res.Step.Create, nil)
	eq(t, "in progress", res.Step.InProgress, []string{"system-nodes"})
	eqv(t, "requeue", res.RequeueAfter, Poll)

	delete(fx.external, "cluster") // left out: Unknown
	res = fx.pass()
	eq(t, "unknown", res.Step.Unknown, []string{"cluster"})
	eq(t, "create", res.Step.Create, nil)
}

// A status that cannot be read is Unknown, never Absent: it is not created,
// and nothing above it is.
func TestUnknownHoldsWhatRequiresIt(t *testing.T) {
	fx := newFixture(t, catalog)
	fx.pass()
	fx.settle()
	fx.w.fail("status", "coredns", errors.New("throttled"))

	res := fx.pass()
	eq(t, "create", res.Step.Create, nil)
	eq(t, "unknown", res.Step.Unknown, []string{"coredns"})
	if s := res.Statuses["coredns"]; s.State != dag.Unknown || !strings.Contains(s.Reason, "throttled") {
		t.Errorf("coredns status = %+v, want Unknown, throttled", s)
	}
	eqv(t, "requeue", res.RequeueAfter, Poll)
	if n := fx.w.count("create", "cert-manager"); n != 0 {
		t.Errorf("cert-manager created %d times above an Unknown node", n)
	}
	if n := fx.w.count("create", "coredns"); n != 1 {
		t.Errorf("Unknown coredns created again (%d calls)", n)
	}
}

// On a cluster the engines cannot reach, every node is Unknown: nothing is
// created, and nothing removed is deleted.
func TestUnreachableTarget(t *testing.T) {
	fx := newFixture(t, catalog)
	fx.install()
	fx.remove("app")
	fx.w.mem.Unreachable["c1"] = true

	res := fx.pass()
	if len(res.Step.Create)+len(res.Step.Update)+len(res.Step.Delete) != 0 {
		t.Errorf("acted on an unreachable cluster: %+v", res.Step)
	}
	eq(t, "unknown", res.Step.Unknown, []string{"coredns", "logs", "metrics", "vpc-cni", "cert-manager", "app", "dashboards"})
	if n := fx.w.count("delete", "app"); n != 0 {
		t.Errorf("app deleted %d times while Unknown", n)
	}
}

// A changed spec is updated in DAG order: the changed node below first.
func TestChangedSpecUpdatesInOrder(t *testing.T) {
	fx := newFixture(t, catalog)
	fx.install()
	fx.desired["coredns"] = comp("coredns", "addon", "2")
	fx.desired["app"] = comp("app", "manifests", "2")

	res := fx.pass()
	eq(t, "update", res.Step.Update, []string{"coredns"})
	eq(t, "waiting", res.Step.Waiting, []string{"app"})
	fx.settle()
	res = fx.pass()
	eq(t, "update", res.Step.Update, []string{"app"})
	fx.settle()
	if res = fx.pass(); !res.Step.Done {
		t.Errorf("not done: %+v", res.Step)
	}
}
