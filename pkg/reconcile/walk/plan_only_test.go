package walk

import (
	"errors"
	"testing"

	"github.com/yindia/cluster-vending/pkg/component/backend"
	"github.com/yindia/cluster-vending/pkg/dag"
)

// Plan reads every status and says what a pass would do, and does none of
// it: no create, update or delete, and the retries come back unchanged.
func TestPlanChangesNothing(t *testing.T) {
	fx := newFixture(t, catalog)
	logs, err := Key(fx.desired["logs"])
	if err != nil {
		t.Fatal(err)
	}
	fx.retries = map[string]backend.Retry{"logs": {Key: logs, Attempts: 1, Counted: 1, NextRetry: t0.Add(-1)}}
	fx.w.fail("create", "coredns", errors.New("never called"))

	res, err := Plan(t.Context(), fx.f, fx.input())
	if err != nil {
		t.Fatal(err)
	}

	eq(t, "create", res.Step.Create, []string{"coredns", "logs", "metrics", "vpc-cni"})
	for _, op := range []string{"create", "update", "delete"} {
		for name := range fx.desired {
			if n := fx.w.count(op, name); n != 0 {
				t.Errorf("%s %s called %d times by Plan", op, name, n)
			}
		}
	}
	if n := fx.w.count("status", "coredns"); n != 1 {
		t.Errorf("coredns status read %d times, want 1", n)
	}
	if s := res.Statuses["coredns"]; s.State != dag.Absent {
		t.Errorf("coredns status = %+v, want Absent", s)
	}
	if r := res.Retries["logs"]; r.Key != logs || r.Attempts != 1 {
		t.Errorf("logs retry = %+v, want it unchanged", r)
	}
	if res.RequeueAfter != 0 {
		t.Errorf("requeue = %v, want 0: a plan schedules nothing", res.RequeueAfter)
	}

	// A real pass afterwards still finds everything to do.
	if got := fx.pass().Step.Create; len(got) != 4 {
		t.Errorf("Run after Plan creates %v", got)
	}
}

// Plan holds back what is not due, as Run does.
func TestPlanHoldsWhatBacksOff(t *testing.T) {
	fx := newFixture(t, catalog)
	key, err := Key(fx.desired["coredns"])
	if err != nil {
		t.Fatal(err)
	}
	fx.retries = map[string]backend.Retry{"coredns": {Key: key, Attempts: 1, Counted: 1, NextRetry: t0.Add(Poll)}}

	res, err := Plan(t.Context(), fx.f, fx.input())
	if err != nil {
		t.Fatal(err)
	}
	eq(t, "create", res.Step.Create, []string{"logs", "metrics", "vpc-cni"})
	eq(t, "backing off", res.Step.BackingOff, []string{"coredns"})
}

// Plan refuses the input Run refuses, before reading anything.
func TestPlanRefusesBadInput(t *testing.T) {
	fx := newFixture(t, catalog)
	in := fx.input()
	in.Graph = nil
	if _, err := Plan(t.Context(), fx.f, in); err == nil {
		t.Fatal("no error for a missing graph")
	}
	if n := fx.w.count("status", "coredns"); n != 0 {
		t.Errorf("status read %d times", n)
	}
}
