package config

import "fmt"

// ComponentWalk is how the component walk (PROP-08) runs in the cluster
// reconcile, next to the Helm gate that installs the platform components
// today (--component-walk).
type ComponentWalk string

const (
	// ComponentWalkOff: only the Helm gate installs (the default).
	ComponentWalkOff ComponentWalk = "off"
	// ComponentWalkShadow: each cluster pass also plans the walk, writes
	// nothing, and logs where it disagrees with what the gate did.
	ComponentWalkShadow ComponentWalk = "shadow"
)

// parseComponentWalk is the mode a --component-walk value names; the error
// completes "--component-walk ...".
func parseComponentWalk(v string) (ComponentWalk, error) {
	switch m := ComponentWalk(v); m {
	case ComponentWalkOff, ComponentWalkShadow:
		return m, nil
	}
	return "", fmt.Errorf("must be off or shadow, got %q", v)
}
