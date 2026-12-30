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
	for _, mode := range []config.ComponentWalk{config.ComponentWalkShadow, config.ComponentWalkOn} {
		var d reconcile.Deps
		if err := withComponentWalk(&d, mode, fake.NewClientBuilder().Build(), discard); err != nil ||
			d.Components == nil || d.ComponentWalk != mode {
			t.Errorf("%s: %+v (%v), want the engines", mode, d.ComponentWalk, err)
		}
	}
	var d reconcile.Deps
	for _, mode := range []config.ComponentWalk{config.ComponentWalkShadow, config.ComponentWalkOn} {
		if err := withComponentWalk(&d, mode, nil, discard); err == nil {
			t.Errorf("%s without a management client: no error", mode)
		}
	}
}
