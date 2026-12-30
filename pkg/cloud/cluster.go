package cloud

import "context"

// ClusterRef identifies a tenant's cluster (a Cluster) in its account.
type ClusterRef struct {
	TenantID string
	// ID is the platform's cluster ID.
	ID string
	// Account is the ID of the account the cluster is in.
	Account string
	Region  string
	// Network is the ID of the platform network the cluster is on; empty
	// when it has none (on-prem).
	Network string
}

func (r ClusterRef) String() string { return r.TenantID + "/" + r.ID }

// Valid is an ErrInvalid error unless the cluster is identified.
func (r ClusterRef) Valid() error { return refValid("cluster", r.TenantID, r.ID, r.Account) }

// ClusterInput is what a cluster should be.
type ClusterInput struct {
	Ref ClusterRef
	// Version is the Kubernetes minor it should run ("1.31"); empty is
	// the provider's default (VersionCatalog.Default).
	Version string
	// Spec is the cluster's provider-specific spec (today the AWS cluster
	// plan's input), opaque to the controllers: see DecodeSpec. Step I
	// fills it in.
	Spec any
}

// Valid is an ErrInvalid error unless the input's cluster is identified.
func (in ClusterInput) Valid() error { return in.Ref.Valid() }

// ClusterResult is a cluster as the provider observed it, normalised: the
// controller's phases are decided from it only (it replaces reading EKS's
// ACTIVE and UPDATING). Ready implies Serving and not Upgrading.
type ClusterResult struct {
	// Serving: the cluster's API answers.
	Serving bool
	// Upgrading: its version is changing; it serves meanwhile.
	Upgrading bool
	// Ready: it is what the input said, and serves.
	Ready bool
	// Version is the Kubernetes minor it runs now; empty until known.
	Version string
	Reason  string
}

// ImportedCluster is an existing cluster as Discover found it.
type ImportedCluster struct {
	Ref     ImportRef
	Version string
	// Spec is what ClusterInput.Spec must be to adopt it as it is, opaque
	// like it.
	Spec any
}

// VersionCatalog is the Kubernetes minors a provider offers in a region.
type VersionCatalog struct {
	// Versions are the minors offered, newest first.
	Versions []string
	// Default is the one a cluster gets when its input names none; one of
	// Versions.
	Default string
}

// Clusters is a provider's tenant clusters.
type Clusters interface {
	// Converge makes the cluster what c says, and reports it.
	Converge(ctx context.Context, c ClusterInput) (ClusterResult, error)
	// Observe reports the cluster; one that does not exist is ErrNotFound.
	Observe(ctx context.Context, c ClusterRef) (ClusterResult, error)
	// Discover finds an existing cluster to import; ErrNotFound when the
	// cloud has no such one.
	Discover(ctx context.Context, a Account, ref ImportRef) (ImportedCluster, error)
	// Versions are the minors offered in the account's region.
	Versions(ctx context.Context, a Account, region string) (VersionCatalog, error)
	// Delete removes the cluster, in stages.
	Delete(ctx context.Context, c ClusterRef) (Progress, error)
}
