package walk

import (
	"errors"
	"testing"
	"time"

	"github.com/yindia/cluster-vending/pkg/component/backend"
	"github.com/yindia/cluster-vending/pkg/dag"
)

// small is two add-ons on the node group and a chart on one of them.
func small() ([]dag.Node, map[string]backend.Kind) {
	nodes := []dag.Node{
		{Name: "cluster", External: true},
		{Name: "system-nodes", External: true, Requires: []string{"cluster"}},
		{Name: "vpc-cni", Requires: []string{"system-nodes"}},
		{Name: "coredns", Requires: []string{"system-nodes"}},
		{Name: "cert-manager", Requires: []string{"vpc-cni"}},
	}
	kinds := map[string]backend.Kind{
		"vpc-cni": backend.KindAddon, "coredns": backend.KindAddon, "cert-manager": backend.KindHelm,
	}
	return nodes, kinds
}

// A failing Create backs off 1m, 2m, ... and is held until due; it is
// retried when due and given up after the limit. Its sibling goes on.
func TestCreateFailureBacksOff(t *testing.T) {
	fx := newFixture(t, small)
	fx.policy = backend.RetryPolicy{MaxFailures: 3}
	fx.w.fail("create", "vpc-cni", errors.New("quota exceeded"))

	res := fx.pass()
	eq(t, "create", res.Step.Create, []string{"coredns", "vpc-cni"})
	r := res.Retries["vpc-cni"]
	if r.Attempts != 1 || r.LastError != "quota exceeded" || !r.NextRetry.Equal(t0.Add(time.Minute)) {
		t.Errorf("retry after the first failure = %+v", r)
	}
	eqv(t, "requeue with coredns in progress", res.RequeueAfter, Poll)

	fx.settle()
	fx.now = t0.Add(10 * time.Second)
	res = fx.pass()
	eq(t, "backing off", res.Step.BackingOff, []string{"vpc-cni"})
	eq(t, "create while backing off", res.Step.Create, nil)
	eqv(t, "requeue at the next retry", res.RequeueAfter, 50*time.Second)
	if n := fx.w.count("create", "vpc-cni"); n != 1 {
		t.Errorf("created %d times while backing off, want 1", n)
	}

	fx.now = t0.Add(time.Minute)
	res = fx.pass()
	if n := fx.w.count("create", "vpc-cni"); n != 2 {
		t.Errorf("created %d times when due, want 2", n)
	}
	if r := res.Retries["vpc-cni"]; r.Attempts != 2 || !r.NextRetry.Equal(fx.now.Add(2*time.Minute)) {
		t.Errorf("retry after the second failure = %+v", r)
	}

	fx.now = fx.now.Add(2 * time.Minute)
	res = fx.pass()
	if r := res.Retries["vpc-cni"]; !r.GaveUp || r.Counted != 3 {
		t.Errorf("retry after the limit = %+v, want given up", r)
	}
	eqv(t, "requeue once given up", res.RequeueAfter, time.Duration(0))

	fx.now = fx.now.Add(time.Hour)
	res = fx.pass()
	eq(t, "given up is held", res.Step.BackingOff, []string{"vpc-cni"})
	if n := fx.w.count("create", "vpc-cni"); n != 3 {
		t.Errorf("created %d times after giving up, want 3", n)
	}

	// cluster retry clears the retry; the next pass creates it again.
	fx.w.fail("create", "vpc-cni", nil)
	delete(fx.retries, "vpc-cni")
	res = fx.pass()
	eq(t, "create after a retry", res.Step.Create, []string{"vpc-cni"})
	fx.settle()
	res = fx.pass()
	if _, ok := res.Retries["vpc-cni"]; ok {
		t.Errorf("retry kept after the node went Ready: %+v", res.Retries)
	}
}

// A Transient error backs off but never gives up.
func TestTransientBacksOffWithoutCounting(t *testing.T) {
	fx := newFixture(t, small)
	fx.policy = backend.RetryPolicy{MaxFailures: 2, BackoffMax: 4 * time.Minute}
	fx.w.fail("create", "coredns", backend.Transient(errors.New("connection refused")))

	for range 6 {
		res := fx.pass()
		fx.now = res.Retries["coredns"].NextRetry
	}
	r := fx.retries["coredns"]
	if r.Attempts != 6 || r.Counted != 0 || r.GaveUp {
		t.Errorf("retry = %+v, want 6 attempts, none counted", r)
	}
	if !r.NextRetry.Equal(fx.now) || fx.w.count("create", "coredns") != 6 {
		t.Errorf("retry = %+v, %d creates", r, fx.w.count("create", "coredns"))
	}
}

// Jitter is added to the delay; it comes from the caller.
func TestJitterFromCaller(t *testing.T) {
	fx := newFixture(t, small)
	fx.w.fail("create", "coredns", errors.New("x"))
	in := fx.input()
	in.Jitter = func() float64 { return 1 }

	res, err := Run(t.Context(), fx.f, in)
	if err != nil {
		t.Fatal(err)
	}
	if d := res.Retries["coredns"].NextRetry.Sub(t0); d != time.Minute+15*time.Second {
		t.Errorf("delay = %v, want 1m15s", d)
	}
}

// A component its engine reports Failed is retried with Update when due;
// the attempt backs off like a failed call, and Ready clears it.
func TestFailedStatusRetriedWhenDue(t *testing.T) {
	fx := newFixture(t, small)
	fx.install()
	fx.w.mem.Fail(fx.target, fx.desired["coredns"])

	res := fx.pass()
	eq(t, "failed", res.Step.Failed, []string{"coredns"})
	if n := fx.w.count("update", "coredns"); n != 1 {
		t.Errorf("Failed node updated %d times, want 1", n)
	}
	r := res.Retries["coredns"]
	if r.Attempts != 1 || r.LastError == "" || !r.NextRetry.Equal(t0.Add(time.Minute)) {
		t.Errorf("retry = %+v", r)
	}
	eqv(t, "requeue at the next retry", res.RequeueAfter, time.Minute)

	// The retry re-applied it; it fails again.
	fx.w.mem.Fail(fx.target, fx.desired["coredns"])
	fx.now = t0.Add(30 * time.Second)
	res = fx.pass()
	eq(t, "failed, not due", res.Step.Failed, []string{"coredns"})
	if n := fx.w.count("update", "coredns"); n != 1 {
		t.Errorf("updated %d times before due, want 1", n)
	}

	fx.now = t0.Add(time.Minute)
	res = fx.pass()
	if n := fx.w.count("update", "coredns"); n != 2 {
		t.Errorf("updated %d times when due, want 2", n)
	}
	if r := res.Retries["coredns"]; r.Attempts != 2 {
		t.Errorf("retry = %+v, want 2 attempts", r)
	}

	// This time the retry works.
	fx.settle()
	res = fx.pass()
	if _, ok := res.Retries["coredns"]; ok || !res.Step.Done {
		t.Errorf("after recovery: retries %v, done %v", res.Retries, res.Step.Done)
	}
}

// A Failed node whose requirements are not Ready waits for them before it
// is retried; an Update error on the retry is what is recorded.
func TestFailedRetryWaitsForRequirements(t *testing.T) {
	fx := newFixture(t, small)
	fx.install()
	fx.w.mem.Fail(fx.target, fx.desired["cert-manager"])
	fx.desired["vpc-cni"] = comp("vpc-cni", backend.KindAddon, "2")

	fx.pass()
	if n := fx.w.count("update", "cert-manager"); n != 0 {
		t.Errorf("Failed node retried under an OutOfDate requirement (%d calls)", n)
	}
	fx.settle()
	fx.w.mem.Fail(fx.target, fx.desired["cert-manager"])
	fx.w.fail("update", "cert-manager", errors.New("hook timed out"))
	res := fx.pass()
	if r := res.Retries["cert-manager"]; r.LastError != "hook timed out" {
		t.Errorf("retry = %+v, want the Update error", r)
	}
}

// A changed spec is a new key: the node is updated at once, whatever its
// backoff, and its retry starts over.
func TestChangedSpecStartsOver(t *testing.T) {
	fx := newFixture(t, small)
	fx.policy = backend.RetryPolicy{MaxFailures: 2}
	fx.install()
	fx.w.fail("update", "coredns", errors.New("bad values"))

	fx.desired["coredns"] = comp("coredns", backend.KindAddon, "2")
	fx.pass()
	fx.now = fx.retries["coredns"].NextRetry
	res := fx.pass()
	if r := res.Retries["coredns"]; !r.GaveUp {
		t.Fatalf("retry = %+v, want given up", r)
	}
	oldKey := res.Retries["coredns"].Key

	fx.desired["coredns"] = comp("coredns", backend.KindAddon, "3")
	res = fx.pass()
	eq(t, "update with a new spec", res.Step.Update, []string{"coredns"})
	r := res.Retries["coredns"]
	if r.Key == oldKey || r.Attempts != 1 || r.GaveUp {
		t.Errorf("retry under the new spec = %+v, want a fresh one", r)
	}

	fx.w.fail("update", "coredns", nil)
	fx.desired["coredns"] = comp("coredns", backend.KindAddon, "4")
	res = fx.pass()
	if _, ok := res.Retries["coredns"]; ok {
		t.Errorf("stale retry kept after a spec change: %+v", res.Retries["coredns"])
	}
	fx.settle()
	if res = fx.pass(); !res.Step.Done {
		t.Errorf("not done: %+v", res.Step)
	}
}
