package cloud

import (
	"errors"
	"fmt"
	"testing"
)

func TestWrap(t *testing.T) {
	if Wrap("aws", "op", nil) != nil {
		t.Error("Wrap of nil is not nil")
	}
	base := errors.New("throttled")
	err := Wrap("aws", "networks converge", base)
	if err.Error() != "aws: networks converge: throttled" {
		t.Errorf("Error = %q", err)
	}
	if !errors.Is(err, base) {
		t.Error("Wrap loses the cause")
	}
	if got := Wrap("aws", "", base).Error(); got != "aws: throttled" {
		t.Errorf("without op: %q", got)
	}
	// Wrapping again for the same provider does not repeat it.
	if again := Wrap("aws", "clusters", err); again.Error() != err.Error() {
		t.Errorf("re-wrap = %q", again)
	}
	// A cause wrapped by the caller still carries the provider.
	if name, ok := ProviderOf(fmt.Errorf("pass: %w", err)); !ok || name != "aws" {
		t.Errorf("ProviderOf = %q, %v", name, ok)
	}
	if _, ok := ProviderOf(base); ok {
		t.Error("ProviderOf a plain error: true")
	}
	// Another provider's error is wrapped, not passed through.
	other := Wrap("gcp", "", err)
	if name, ok := ProviderOf(other); !ok || name != "gcp" || !errors.Is(other, err) {
		t.Errorf("another provider's error was not wrapped: %q", other)
	}
}

type spec struct{ CIDR string }

func TestDecodeSpec(t *testing.T) {
	got, err := DecodeSpec[spec]("aws", spec{CIDR: "10.0.0.0/16"})
	if err != nil || got.CIDR != "10.0.0.0/16" {
		t.Errorf("value = %v, %v", got, err)
	}
	got, err = DecodeSpec[spec]("aws", &spec{CIDR: "10.1.0.0/16"})
	if err != nil || got.CIDR != "10.1.0.0/16" {
		t.Errorf("pointer = %v, %v", got, err)
	}
	for name, in := range map[string]any{"nil": nil, "nil pointer": (*spec)(nil), "other type": "x"} {
		_, err := DecodeSpec[spec]("aws", in)
		if !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v is not ErrInvalid", name, err)
		}
		if p, _ := ProviderOf(err); p != "aws" {
			t.Errorf("%s: provider %q", name, p)
		}
	}
}
