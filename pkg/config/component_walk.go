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
	// ComponentWalkOn: the walk decides which platform component is
	// installed, updated or retried, and when; the Helm gate's apply
	// (PlatformSet) still writes the objects (PROP-08 step 4d-1). The walk
	// owns the retries of the components it walks.
	ComponentWalkOn ComponentWalk = "on"
)

// parseComponentWalk is the mode a --component-walk value names; the error
// completes "--component-walk ...".
func parseComponentWalk(v string) (ComponentWalk, error) {
	switch m := ComponentWalk(v); m {
	case ComponentWalkOff, ComponentWalkShadow, ComponentWalkOn:
		return m, nil
	}
	return "", fmt.Errorf("must be off, shadow or on, got %q", v)
}
