package backend

import (
	"errors"
	"fmt"
	"testing"
	"time"
)

var t0 = time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)

// Failures back off 1m, 2m, 4m, ... up to the cap.
func TestFailBacksOff(t *testing.T) {
	p := RetryPolicy{BackoffMax: 5 * time.Minute, MaxFailures: 10}
	var r Retry
	var got []time.Duration
	for range 5 {
		r = r.Fail("spec-1", errors.New("hook failed"), p, t0, 0)
		got = append(got, r.NextRetry.Sub(t0))
	}

	want := []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute, 5 * time.Minute, 5 * time.Minute}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("delays = %v, want %v", got, want)
	}
	if r.Attempts != 5 || r.Counted != 5 || r.LastError != "hook failed" {
		t.Errorf("retry = %+v", r)
	}
}

// Jitter adds up to a quarter of the delay; the cap still holds.
func TestFailJitter(t *testing.T) {
	r := Retry{}.Fail("k", errors.New("x"), RetryPolicy{}, t0, 1)
	if d := r.NextRetry.Sub(t0); d != time.Minute+15*time.Second {
		t.Errorf("delay = %v", d)
	}
	r = Retry{Attempts: 40}.Fail("k", errors.New("x"), RetryPolicy{BackoffMax: time.Hour, MaxFailures: 100}, t0, 1)
	if d := r.NextRetry.Sub(t0); d != time.Hour {
		t.Errorf("capped delay = %v", d)
	}
}

// A transient failure (the cluster was briefly unreachable) backs off but
// does not count toward giving up.
func TestTransientDoesNotCount(t *testing.T) {
	r := Retry{}.Fail("k", Transient(errors.New("connection refused")), RetryPolicy{MaxFailures: 1}, t0, 0)

	if r.Attempts != 1 || r.Counted != 0 || r.GaveUp {
		t.Errorf("retry = %+v", r)
	}
	if r.LastError != "connection refused" {
		t.Errorf("last error = %q", r.LastError)
	}
}

// After MaxFailures counted failures in a row the node gives up: it is not
// due again until its spec changes or someone retries it (Retry{}).
func TestGivesUp(t *testing.T) {
	p := RetryPolicy{MaxFailures: 2}
	r := Retry{}.Fail("k", errors.New("x"), p, t0, 0)
	if r.GaveUp {
		t.Fatal("gave up after one")
	}
	r = r.Fail("k", errors.New("x"), p, t0, 0)
	if !r.GaveUp {
		t.Fatal("did not give up after two")
	}
	if r.Due("k", t0.Add(24*time.Hour)) {
		t.Error("a node that gave up is due again by itself")
	}
	if !r.Due("k2", t0) {
		t.Error("a new spec is not due")
	}
	if !(Retry{}).Due("k", t0) {
		t.Error("a cleared retry is not due")
	}
}

// A failure of a new spec starts the count over.
func TestNewSpecStartsOver(t *testing.T) {
	r := Retry{}.Fail("k1", errors.New("x"), RetryPolicy{}, t0, 0)
	r = r.Fail("k1", errors.New("x"), RetryPolicy{}, t0, 0)

	r = r.Fail("k2", errors.New("y"), RetryPolicy{}, t0, 0)

	if r.Key != "k2" || r.Attempts != 1 || r.Counted != 1 || r.NextRetry.Sub(t0) != time.Minute {
		t.Errorf("retry = %+v", r)
	}
}

// A node is due once its pause is over, or when its spec changed.
func TestDue(t *testing.T) {
	r := Retry{}.Fail("k", errors.New("x"), RetryPolicy{}, t0, 0)

	if r.Due("k", t0.Add(30*time.Second)) {
		t.Error("due during the pause")
	}
	if !r.Due("k", t0.Add(time.Minute)) {
		t.Error("not due when the pause ends")
	}
	if !r.Due("other", t0) {
		t.Error("not due after a spec change")
	}
}

func TestDefaults(t *testing.T) {
	var p RetryPolicy
	if p.cap() != 30*time.Minute || p.limit() != 5 {
		t.Errorf("defaults = %v, %d", p.cap(), p.limit())
	}
}

// Transient survives wrapping; nil stays nil.
func TestIsTransient(t *testing.T) {
	wrapped := fmt.Errorf("apply istiod: %w", Transient(errors.New("i/o timeout")))

	if !IsTransient(wrapped) || IsTransient(errors.New("hook failed")) || Transient(nil) != nil {
		t.Error("IsTransient")
	}
}
