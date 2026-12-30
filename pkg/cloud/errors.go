package cloud

import (
	"errors"
	"fmt"
)

var (
	// ErrNotFound: what was asked for does not exist (Observe of a network
	// never converged or already deleted, Discover of an ID the cloud does
	// not have).
	ErrNotFound = errors.New("not found")
	// ErrInvalid: the input is not one the provider can act on (a missing
	// identifier, a spec of the wrong type, a version it does not offer).
	// Trying again with the same input does not help.
	ErrInvalid = errors.New("invalid input")
	// ErrUnsupported: the provider lacks the capability (Require).
	ErrUnsupported = errors.New("unsupported")
)

// Error is a provider's error: every error a capability returns is one, so
// the controller's events and conditions say which cloud failed.
type Error struct {
	Provider Name
	// Op is what failed ("networks converge"); may be empty.
	Op  string
	Err error
}

func (e *Error) Error() string {
	if e.Op == "" {
		return fmt.Sprintf("%s: %v", e.Provider, e.Err)
	}
	return fmt.Sprintf("%s: %s: %v", e.Provider, e.Op, e.Err)
}

func (e *Error) Unwrap() error { return e.Err }

// Wrap is err as provider p's error from op; nil stays nil, and an error
// already p's is returned as it is.
func Wrap(p Name, op string, err error) error {
	if err == nil {
		return nil
	}
	if name, ok := ProviderOf(err); ok && name == p {
		return err
	}
	return &Error{Provider: p, Op: op, Err: err}
}

// ProviderOf is the provider whose error err is, false when it is none's.
func ProviderOf(err error) (Name, bool) {
	var e *Error
	if errors.As(err, &e) {
		return e.Provider, true
	}
	return "", false
}

// DecodeSpec is an input's provider-specific spec as the provider's type
// T: the spec is T or a non-nil *T, anything else is provider p's
// ErrInvalid error. The specs of NetworkInput, ClusterInput and the others
// are opaque to the controllers: they carry what the provider's API block
// says (today the AWS rendering's inputs), and only the provider reads it.
func DecodeSpec[T any](p Name, spec any) (T, error) {
	switch s := spec.(type) {
	case *T:
		if s != nil {
			return *s, nil
		}
	case T:
		return s, nil
	}
	var zero T
	return zero, Wrap(p, "decode spec", fmt.Errorf("%w: spec is %T, want %T", ErrInvalid, spec, zero))
}

// invalid is an ErrInvalid error about what.
func invalid(what, problem string) error {
	return fmt.Errorf("%w: %s: %s", ErrInvalid, what, problem)
}
