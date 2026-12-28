package backend

import (
	"context"
	"strings"
	"testing"
)

type fake struct{ engine Engine }

func (fake) Status(context.Context, Target, Component) (Status, error) { return Status{}, nil }
func (fake) Create(context.Context, Target, Component) error           { return nil }
func (fake) Update(context.Context, Target, Component) error           { return nil }
func (fake) Delete(context.Context, Target, Component) error           { return nil }

func engines(t *testing.T) *Registry {
	t.Helper()
	r := NewRegistry()
	for _, e := range []struct {
		kind   Kind
		engine Engine
	}{{KindHelm, EngineCrossplaneHelm}, {KindHelm, "argocd"}, {KindManifests, EngineApply}, {KindAddon, EngineCrossplane}, {KindCrossplane, EngineCrossplane}} {
		engine := e.engine
		if err := r.Register(e.kind, engine, func(Deps) (Backend, error) { return fake{engine: engine}, nil }); err != nil {
			t.Fatal(err)
		}
	}
	return r
}

// The factory gives each kind the backend of its configured engine, the
// default one when the configuration leaves the kind out.
func TestFactoryPicksTheConfiguredEngine(t *testing.T) {
	f, err := NewFactory(engines(t), map[Kind]Engine{KindHelm: "argocd"}, Deps{})
	if err != nil {
		t.Fatal(err)
	}

	for kind, want := range map[Kind]Engine{KindHelm: "argocd", KindManifests: EngineApply, KindAddon: EngineCrossplane, KindCrossplane: EngineCrossplane} {
		b, err := f.For(kind)
		if err != nil {
			t.Fatal(err)
		}
		if got := b.(fake).engine; got != want {
			t.Errorf("%s: engine %s, want %s", kind, got, want)
		}
	}
	if _, err := f.For("terraform"); err == nil || !strings.Contains(err.Error(), "no install kind terraform") {
		t.Errorf("unknown kind: %v", err)
	}
}

// A configured engine nobody registered is refused when the factory is
// made, not when a component first needs it.
func TestFactoryRefusesAnUnregisteredEngine(t *testing.T) {
	_, err := NewFactory(engines(t), map[Kind]Engine{KindManifests: "crossplane-kubernetes"}, Deps{})

	if err == nil || !strings.Contains(err.Error(), `manifests: no engine "crossplane-kubernetes" (registered: apply)`) {
		t.Fatalf("err = %v", err)
	}
}

// An engine registered twice for a kind is refused.
func TestRegisterRefusesADuplicate(t *testing.T) {
	r := engines(t)

	err := r.Register(KindHelm, EngineCrossplaneHelm, func(Deps) (Backend, error) { return fake{}, nil })

	if err == nil || !strings.Contains(err.Error(), "helm: engine crossplane-helm is registered twice") {
		t.Fatalf("err = %v", err)
	}
}

// Every kind has a default engine, and a definition's install names its
// kind.
func TestKinds(t *testing.T) {
	for _, k := range Kinds() {
		if DefaultEngines[k] == "" {
			t.Errorf("%s has no default engine", k)
		}
	}
}

// A kind with no engine registered is refused when the factory is made.
func TestFactoryRefusesAKindWithNoEngine(t *testing.T) {
	r := NewRegistry()
	_ = r.Register(KindHelm, EngineCrossplaneHelm, func(Deps) (Backend, error) { return fake{}, nil })

	_, err := NewFactory(r, nil, Deps{})

	if err == nil || !strings.Contains(err.Error(), "crossplane: no engine") {
		t.Fatalf("err = %v", err)
	}
}
