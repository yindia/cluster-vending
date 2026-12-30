package cluster

import (
	"context"
	"slices"

	"github.com/yindia/cluster-vending/pkg/component"
	"github.com/yindia/cluster-vending/pkg/database/model"
	"github.com/yindia/cluster-vending/pkg/fault"
)

// PodIdentityComponents are the platform components for provider whose
// IAM role is reached through EKS Pod Identity: installed with the
// takeover of an imported cluster, they pull in the Pod Identity agent
// (corecluster.ImportInput.PodIdentityComponents, WithPodIdentityAgent).
// None without a component catalog.
func (s *Reconciler) PodIdentityComponents(ctx context.Context, provider string) ([]string, error) {
	entries, err := s.platformEntries(ctx)
	if err != nil {
		return nil, err
	}
	return podIdentityUsers(entries, provider), nil
}

// platformEntries are the catalog's platform components in install order
// (component.PlatformEntries); none without a component catalog.
func (s *Reconciler) platformEntries(ctx context.Context) ([]component.PlatformEntry, error) {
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
	return entries, nil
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

// TenantPodIdentityComponents are the cluster's enabled tenant components
// (not being removed) whose IAM role is reached through EKS Pod Identity:
// like the platform's, they need the Pod Identity agent on the cluster.
// None without a component catalog.
func (s *Reconciler) TenantPodIdentityComponents(ctx context.Context, row *model.Cluster) ([]string, error) {
	if s.deps.Platform == nil {
		return nil, nil
	}
	rows, err := s.deps.Store.Components().ListByCluster(ctx, row.TenantID, row.ID)
	if err != nil {
		return nil, fault.New(fault.Unavailable, "cannot read the cluster's components; try again")
	}
	if len(rows) == 0 {
		return nil, nil
	}
	defs, err := s.deps.Platform.Definitions(ctx)
	if err != nil {
		return nil, fault.New(fault.Unavailable, "cannot read the component catalog; try again")
	}
	return tenantPodIdentityUsers(component.TenantEntries(defs), rows, string(row.Provider)), nil
}

// tenantPodIdentityUsers are the tenant components of entries for
// provider whose IAM role is reached through Pod Identity and that rows
// (the cluster's components) enable, in catalog order.
func tenantPodIdentityUsers(entries []component.PlatformEntry, rows []model.Component, provider string) []string {
	var out []string
	for _, name := range podIdentityUsers(entries, provider) {
		if slices.ContainsFunc(rows, func(c model.Component) bool { return c.Component == name && c.State != componentDeleting }) {
			out = append(out, name)
		}
	}
	return out
}
