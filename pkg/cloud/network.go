package cloud

import "context"

// NetworkRef identifies a tenant's network (a Network) in its account.
type NetworkRef struct {
	TenantID string
	// ID is the platform's network ID.
	ID string
	// Account is the ID of the account the network is in.
	Account string
	Region  string
}

func (r NetworkRef) String() string { return r.TenantID + "/" + r.ID }

// Valid is an ErrInvalid error unless the network is identified.
func (r NetworkRef) Valid() error { return refValid("network", r.TenantID, r.ID, r.Account) }

// NetworkInput is what a network should be.
type NetworkInput struct {
	Ref NetworkRef
	// Spec is the network's provider-specific spec (today the AWS network
	// plan's input), opaque to the controllers: see DecodeSpec. Step E
	// fills it in.
	Spec any
}

// Valid is an ErrInvalid error unless the input's network is identified.
func (in NetworkInput) Valid() error { return in.Ref.Valid() }

// NetworkResult is a network as the provider observed it.
type NetworkResult struct {
	Ready  bool
	Reason string
	// CloudID is the network's ID in the cloud (a VPC ID); empty until
	// it is known.
	CloudID string
	// Outputs are what clusters on the network use, by name (subnets,
	// security groups). Step E names the keys.
	Outputs map[string]string
}

// ImportRef is something that exists in the cloud and is to be adopted:
// its ID there (a VPC ID, an EKS cluster's name) and region.
type ImportRef struct {
	ID     string
	Region string
}

// Valid is an ErrInvalid error unless the ref has an ID.
func (r ImportRef) Valid() error {
	if r.ID == "" {
		return invalid("import", "id is empty")
	}
	return nil
}

// ImportedNetwork is an existing network as Discover found it.
type ImportedNetwork struct {
	Ref ImportRef
	// Spec is what NetworkInput.Spec must be to adopt it as it is, opaque
	// like it.
	Spec    any
	Outputs map[string]string
}

// Networks is a provider's tenant networks.
type Networks interface {
	// Converge makes the network what n says, and reports it.
	Converge(ctx context.Context, n NetworkInput) (NetworkResult, error)
	// Observe reports the network; one that does not exist is ErrNotFound.
	Observe(ctx context.Context, n NetworkRef) (NetworkResult, error)
	// Discover finds an existing network to import; ErrNotFound when the
	// cloud has no such one.
	Discover(ctx context.Context, a Account, ref ImportRef) (ImportedNetwork, error)
	// Delete removes the network, in stages.
	Delete(ctx context.Context, n NetworkRef) (Progress, error)
}

// refValid is an ErrInvalid error about what unless tenant, id and
// account are set.
func refValid(what, tenant, id, account string) error {
	switch {
	case tenant == "":
		return invalid(what, "tenant is empty")
	case id == "":
		return invalid(what, "id is empty")
	case account == "":
		return invalid(what, "account is empty")
	}
	return nil
}
