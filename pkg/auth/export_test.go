package auth

import (
	"net/http"
	"time"
)

// WithHTTPClient sets the client that reads discovery documents and keys.
func WithHTTPClient(c *http.Client) VerifierOption { return func(v *Verifier) { v.client = c } }

// WithClock sets the clock tokens are checked against.
func WithClock(now func() time.Time) VerifierOption { return func(v *Verifier) { v.now = now } }
