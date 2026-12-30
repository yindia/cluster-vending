package manager

import (
	"log/slog"
	"testing"

	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/yindia/cluster-vending/pkg/config"
	"github.com/yindia/cluster-vending/pkg/reconcile"
)

func TestWithComponentWalk(t *testing.T) {
	discard := slog.New(slog.DiscardHandler)
	for _, mode := range []config.ComponentWalk{"", config.ComponentWalkOff} {
		var d reconcile.Deps
		if err := withComponentWalk(&d, mode, fake.NewClientBuilder().Build(), discard); err != nil || d.Components != nil {
			t.Errorf("%q: engines %v (%v), want none", mode, d.Components, err)
		}
	}
	var d reconcile.Deps
	if err := withComponentWalk(&d, config.ComponentWalkShadow, fake.NewClientBuilder().Build(), discard); err != nil ||
		d.Components == nil || d.ComponentWalk != config.ComponentWalkShadow {
		t.Errorf("shadow: %+v (%v), want the engines", d.ComponentWalk, err)
	}
	if err := withComponentWalk(&d, config.ComponentWalkShadow, nil, discard); err == nil {
		t.Error("shadow without a management client: no error")
	}
}
