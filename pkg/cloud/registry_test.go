package cloud

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

func build(name Name) Constructor {
	return func(Deps) (Provider, error) { return Compose(name), nil }
}

func TestRegistryRegisterAndNew(t *testing.T) {
	r := NewRegistry()
	for _, n := range []Name{"gcp", "aws"} {
		if err := r.Register(n, build(n)); err != nil {
			t.Fatalf("Register %s: %v", n, err)
		}
	}
	if got := r.Names(); !slices.Equal(got, []Name{"aws", "gcp"}) {
		t.Errorf("Names = %v", got)
	}
	if _, err := r.For("aws"); err != nil {
		t.Errorf("For aws: %v", err)
	}
	p, err := r.New("aws", Deps{})
	if err != nil || p.Name() != "aws" {
		t.Fatalf("New aws = %v, %v", p, err)
	}
}

func TestRegistryRefuses(t *testing.T) {
	r := NewRegistry()
	if err := r.Register("aws", build("aws")); err != nil {
		t.Fatal(err)
	}
	for name, err := range map[string]error{
		"twice":            r.Register("aws", build("aws")),
		"empty name":       r.Register("", build("")),
		"nil constructor":  r.Register("gcp", nil),
		"name with spaces": r.Register("on prem", build("on prem")),
	} {
		if err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	if got := r.Names(); !slices.Equal(got, []Name{"aws"}) {
		t.Errorf("a refused Register changed the registry: %v", got)
	}
}

func TestRegistryUnknownNamesTheRegisteredOnes(t *testing.T) {
	r := NewRegistry()
	_ = r.Register("aws", build("aws"))
	_, err := r.For("gcp")
	if err == nil || !errors.Is(err, ErrUnknownProvider) || !strings.Contains(err.Error(), `"gcp"`) || !strings.Contains(err.Error(), "aws") {
		t.Errorf("For gcp = %v", err)
	}
	if _, err := r.New("gcp", Deps{}); err == nil {
		t.Error("New of an unknown provider: no error")
	}
	if _, err := NewRegistry().For("aws"); err == nil || !strings.Contains(err.Error(), "none") {
		t.Errorf("For on an empty registry = %v", err)
	}
}

func TestRegistryNewChecksTheConstructor(t *testing.T) {
	r := NewRegistry()
	_ = r.Register("aws", build("gcp"))
	_ = r.Register("bad", func(Deps) (Provider, error) { return nil, errors.New("no credentials") })
	_ = r.Register("nil", func(Deps) (Provider, error) { return nil, nil })
	if _, err := r.New("aws", Deps{}); err == nil || !strings.Contains(err.Error(), "gcp") {
		t.Errorf("a constructor building another provider = %v", err)
	}
	_, err := r.New("bad", Deps{})
	if err == nil || !strings.Contains(err.Error(), "no credentials") {
		t.Errorf("a failing constructor = %v", err)
	}
	if name, ok := ProviderOf(err); !ok || name != "bad" {
		t.Errorf("the constructor's error does not carry the provider: %q", name)
	}
	if _, err := r.New("nil", Deps{}); err == nil {
		t.Error("a constructor building nil: no error")
	}
}
