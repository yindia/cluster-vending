package cluster

import (
	"context"

	"github.com/yindia/cluster-vending/pkg/component"
	"github.com/yindia/cluster-vending/pkg/fault"
)

// PodIdentityComponents are the platform components for provider whose
// IAM role is reached through EKS Pod Identity: installed with the
// takeover of an imported cluster, they pull in the Pod Identity agent
// (corecluster.ImportInput.PodIdentityComponents, WithPodIdentityAgent).
// None without a component catalog.
func (s *Reconciler) PodIdentityComponents(ctx context.Context, provider string) ([]string, error) {
	if s.deps.Platform == nil {
		return nil, nil
	}
	defs, err := s.deps.Platform.Definitions(ctx)
	if err != nil {
		return nil, fault.New(fault.Unavailable, "cannot read the component catalog; try again")
	}
	entries, err := component.PlatformEntries(defs)
	if err != nil {
		return nil, fault.New(fault.FailedPrecondition, "the component catalog is inconsistent: "+err.Error())
	}
	return podIdentityUsers(entries, provider), nil
}

// podIdentityUsers are the platform components for provider whose IAM
// role is reached through Pod Identity (the counterpart of irsaUsers).
func podIdentityUsers(entries []component.PlatformEntry, provider string) []string {
	var out []string
	for _, e := range entries {
		if e.Disabled || e.IsBundle() || !e.Covers(provider) {
			continue
		}
		if r := e.CloudResources.IAMRole; r != nil && !r.UsesIRSA() {
			out = append(out, e.Name)
		}
	}
	return out
}
