package manager

import (
	"fmt"
	"log/slog"

	"sigs.k8s.io/controller-runtime/pkg/client"

	contract "github.com/yindia/cluster-vending/pkg/component/backend"
	"github.com/yindia/cluster-vending/pkg/config"
	crossplanebackend "github.com/yindia/cluster-vending/pkg/crossplane/backend"
	"github.com/yindia/cluster-vending/pkg/reconcile"
)

// withComponentWalk sets the component walk's mode on d and, unless it is
// off, the engines it reads through over the management cluster.
func withComponentWalk(d *reconcile.Deps, mode config.ComponentWalk, management client.Client, logger *slog.Logger) error {
	d.ComponentWalk = mode
	if mode == "" || mode == config.ComponentWalkOff {
		return nil
	}
	f, err := crossplanebackend.NewFactory(contract.Deps{Management: management})
	if err != nil {
		return fmt.Errorf("component walk engines: %w", err)
	}
	d.Components = f
	logger.Info("component walk", "mode", string(mode))
	return nil
}
