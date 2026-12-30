package cloud

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
)

// sweeper is a part that only sweeps.
type sweeper struct{}

func (sweeper) Sweep(context.Context, ClusterRef) (Progress, error) { return Progress{Done: true}, nil }

// access is a part that only gives kubeconfigs.
type access struct{}

func (access) Kubeconfig(c ClusterRef) SecretRef { return SecretRef{Name: c.ID} }

// direct is a provider that implements Sweeper itself, with no parts.
type direct struct{ sweeper }

func (direct) Name() Name { return "direct" }

func TestAsFindsTheProviderItselfAndItsParts(t *testing.T) {
	if _, ok := As[Sweeper](direct{}); !ok {
		t.Error("As[Sweeper] on a provider that sweeps: false")
	}
	if _, ok := As[Access](direct{}); ok {
		t.Error("As[Access] on a provider without it: true")
	}
	p := Compose("onprem", access{}, sweeper{})
	if p.Name() != "onprem" {
		t.Errorf("Name = %q", p.Name())
	}
	a, ok := As[Access](p)
	if !ok || a.Kubeconfig(ClusterRef{ID: "c"}).Name != "c" {
		t.Errorf("As[Access] on a composed provider = %v, %v", a, ok)
	}
	if _, ok := As[Networks](p); ok {
		t.Error("As[Networks] on a provider without it: true")
	}
	if _, ok := As[Sweeper](nil); ok {
		t.Error("As on a nil provider: true")
	}
}

func TestComposeSkipsNilParts(t *testing.T) {
	p := Compose("x", nil, sweeper{})
	if got := len(p.(Composite).Parts()); got != 1 {
		t.Errorf("parts = %d, want 1", got)
	}
}

func TestComposeCopiesItsParts(t *testing.T) {
	parts := []any{sweeper{}}
	p := Compose("x", parts...)
	parts[0] = access{}
	if _, ok := As[Sweeper](p); !ok {
		t.Error("changing the caller's slice changed the provider")
	}
	got := p.(Composite).Parts()
	got[0] = access{}
	if _, ok := As[Sweeper](p); !ok {
		t.Error("changing Parts' result changed the provider")
	}
}

func TestCapabilities(t *testing.T) {
	if got := Capabilities(Compose("x", sweeper{}, access{})); !slices.Equal(got, []string{CapAccess, CapSweeper}) {
		t.Errorf("Capabilities = %v", got)
	}
	if got := Capabilities(nil); len(got) != 0 {
		t.Errorf("Capabilities(nil) = %v", got)
	}
	if got := CapabilityNames(); len(got) != 8 || got[0] != CapAccounts || got[7] != CapAddonEngines {
		t.Errorf("CapabilityNames = %v", got)
	}
	names := CapabilityNames()
	names[0] = "changed"
	if CapabilityNames()[0] != CapAccounts {
		t.Error("CapabilityNames returns shared state")
	}
}

func TestRequire(t *testing.T) {
	p := Compose("onprem", access{})
	if _, err := Require[Access](p, "the helm engine"); err != nil {
		t.Fatalf("Require[Access] = %v", err)
	}
	_, err := Require[Sweeper](p, "deleting a cluster")
	if err == nil {
		t.Fatal("Require[Sweeper] on a provider without it: no error")
	}
	if !errors.Is(err, ErrUnsupported) {
		t.Errorf("error %v is not ErrUnsupported", err)
	}
	if name, ok := ProviderOf(err); !ok || name != "onprem" {
		t.Errorf("ProviderOf = %q, %v", name, ok)
	}
	for _, want := range []string{"onprem", "Sweeper", "deleting a cluster"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not say %q", err, want)
		}
	}
	if _, err := Require[Sweeper](nil, "x"); err == nil || !strings.Contains(err.Error(), "no provider") {
		t.Errorf("Require on nil = %v", err)
	}
}
