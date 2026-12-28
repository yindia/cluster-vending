package backend

import (
	"errors"
	"math"
	"time"
)

// The retry defaults: the same policy Helm releases have today
// (--helm-backoff-max, --helm-max-failures).
const (
	DefaultBackoffMax  = 30 * time.Minute
	DefaultMaxFailures = 5
	firstDelay         = time.Minute
	// jitterShare is how much of a delay may be added at random, so the
	// nodes of a hundred clusters do not retry at the same second.
	jitterShare = 0.25
)

// RetryPolicy is how the loop retries a node whose action failed. Zero
// values are the defaults.
type RetryPolicy struct {
	BackoffMax  time.Duration
	MaxFailures int
}

func (p RetryPolicy) cap() time.Duration {
	if p.BackoffMax <= 0 {
		return DefaultBackoffMax
	}
	return p.BackoffMax
}

func (p RetryPolicy) limit() int32 {
	if p.MaxFailures <= 0 {
		return DefaultMaxFailures
	}
	return int32(min(p.MaxFailures, 1<<30))
}

// Retry is what the loop remembers of one node's failed actions, on the
// owner's status, for every kind alike: the walk only acts on a node that
// is Due. A success clears it (the zero Retry).
type Retry struct {
	// Key is what the failures were about: the digest of the node's
	// desired spec. A failure under a new key starts over.
	Key string
	// Attempts are the failures in a row, of any kind: they set the delay.
	Attempts int32
	// Counted are the ones that count toward giving up (not Transient).
	Counted int32
	// NextRetry is when the node is due again.
	NextRetry time.Time
	// GaveUp: Counted reached the limit. The node is not due again until
	// its spec changes or someone retries it (cluster retry clears Retry).
	GaveUp bool
	// LastError is the last failure, for the status.
	LastError string
}

// Fail is r after a failed action on the node with spec key: backed off
// 1m, 2m, 4m, ... up to the cap, plus up to a quarter at random (jitter in
// [0, 1]); given up after the policy's counted failures in a row.
func (r Retry) Fail(key string, err error, p RetryPolicy, now time.Time, jitter float64) Retry {
	if r.Key != "" && r.Key != key {
		r = Retry{}
	}
	r.Key = key
	r.Attempts++
	if err != nil {
		r.LastError = err.Error()
	}
	if !IsTransient(err) {
		r.Counted++
	}
	delay := backoff(int(r.Attempts), p.cap(), jitter)
	if r.Counted >= p.limit() {
		r.GaveUp = true
		delay = p.cap()
	}
	r.NextRetry = now.Add(delay)
	return r
}

// Due reports whether the walk may act on the node now, with spec key: it
// never failed, its pause is over, or its spec changed since. A node that
// gave up is due only after a spec change or a retry.
func (r Retry) Due(key string, now time.Time) bool {
	switch {
	case r.Key == "" || r.Key != key:
		return true
	case r.GaveUp:
		return false
	default:
		return !now.Before(r.NextRetry)
	}
}

// backoff is the delay after attempt (1 is the first failure).
func backoff(attempt int, limit time.Duration, jitter float64) time.Duration {
	// In float64, capped before converting: a large attempt would overflow
	// a Duration.
	d := capped(float64(firstDelay)*math.Pow(2, float64(max(attempt, 1)-1)), limit)
	return capped(float64(d)*(1+jitterShare*min(max(jitter, 0), 1)), limit)
}

func capped(f float64, limit time.Duration) time.Duration {
	if f >= float64(limit) {
		return limit
	}
	return min(time.Duration(f), limit)
}

// transient marks an error that does not count toward giving up.
type transient struct{ error }

func (t transient) Unwrap() error { return t.error }

// Transient marks err as one that does not count toward giving up: the
// target was briefly in the way (unreachable, throttled, a lock). Engines
// wrap such errors; every other error counts.
func Transient(err error) error {
	if err == nil {
		return nil
	}
	return transient{err}
}

// IsTransient reports whether err, or an error it wraps, was marked
// Transient.
func IsTransient(err error) bool {
	var t transient
	return errors.As(err, &t)
}
