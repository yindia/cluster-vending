package cluster

import (
	"context"

	corecluster "github.com/yindia/cluster-vending/pkg/cluster"
	"github.com/yindia/cluster-vending/pkg/component"
	crossplaneaws "github.com/yindia/cluster-vending/pkg/crossplane/aws"
)

// importComponents are the platform components the takeover of an
// imported cluster on provider installs, for its import plan
// (corecluster.ImportInput.PlatformComponents), and those of them whose
// role is reached through Pod Identity (PodIdentityComponents). None
// without a component catalog.
func (s *Reconciler) importComponents(ctx context.Context, provider string) ([]corecluster.PlatformComponent, []string, error) {
	entries, err := s.platformEntries(ctx)
	if err != nil {
		return nil, nil, err
	}
	return takeoverComponents(entries, provider), podIdentityUsers(entries, provider), nil
}

// takeoverComponents are the platform components of entries a cluster on
// provider gets (not disabled, not a bundle), as an import plan lists
// them.
func takeoverComponents(entries []component.PlatformEntry, provider string) []corecluster.PlatformComponent {
	var out []corecluster.PlatformComponent
	for _, e := range entries {
		if e.Disabled || e.IsBundle() || !e.Covers(provider) {
			continue
		}
		c := corecluster.PlatformComponent{Name: e.Name, Namespace: e.Install.Namespace}
		if e.Install.CRDs != nil {
			c.CRDs = crossplaneaws.CRDsReleaseName(e.Name)
		}
		for _, comp := range e.Install.Companions {
			c.Companions = append(c.Companions, comp.Name)
		}
		if r := e.CloudResources.IAMRole; r != nil {
			c.IAMAccess = crossplaneaws.ComponentAccessIRSA
			if !r.UsesIRSA() {
				c.IAMAccess = crossplaneaws.ComponentAccessPodIdentity
			}
		}
		out = append(out, c)
	}
	return out
}
