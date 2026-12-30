package backend

import (
	"strings"
	"testing"

	contract "github.com/yindia/cluster-vending/pkg/component/backend"
	"github.com/yindia/cluster-vending/pkg/dag"
)

// The factory of this build: crossplane-helm for helm, crossplane for
// crossplane, and every kind with no engine yet refuses each call instead
// of the factory refusing to start.
func TestNewFactory(t *testing.T) {
	w := newWorld(t)
	f, err := NewFactory(contract.Deps{Management: w.kube})
	if err != nil {
		t.Fatal(err)
	}
	b, err := f.For(contract.KindHelm)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := b.(*Helm); !ok {
		t.Errorf("helm: %T, want the crossplane-helm engine", b)
	}
	b, err = f.For(contract.KindCrossplane)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := b.(*Managed); !ok {
		t.Errorf("crossplane: %T, want the crossplane engine", b)
	}
	for _, kind := range []contract.Kind{contract.KindAddon, contract.KindManifests} {
		b, err := f.For(kind)
		if err != nil {
			t.Fatal(err)
		}
		c := contract.Component{Name: "x", Kind: kind}
		st, err := b.Status(t.Context(), reachable, c)
		if err == nil || st.State != dag.Unknown || !strings.Contains(err.Error(), "no engine for "+string(kind)) {
			t.Errorf("%s: status %+v, %v; want Unknown and an error", kind, st, err)
		}
		for name, call := range map[string]func() error{
			"create": func() error { return b.Create(t.Context(), reachable, c) },
			"update": func() error { return b.Update(t.Context(), reachable, c) },
			"delete": func() error { return b.Delete(t.Context(), reachable, c) },
		} {
			if err := call(); err == nil {
				t.Errorf("%s %s: no error", kind, name)
			}
		}
	}
}

func TestNewFactoryNeedsTheManagementCluster(t *testing.T) {
	if _, err := NewFactory(contract.Deps{}); err == nil || !strings.Contains(err.Error(), "no management cluster client") {
		t.Errorf("err = %v", err)
	}
}
