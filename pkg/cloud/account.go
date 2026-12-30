package cloud

import "context"

// Account is a tenant's cloud account (a CloudAccount) as a provider sees
// it.
type Account struct {
	TenantID string
	// ID is the platform's account ID (the CloudAccount's name).
	ID string
	// Region is the account's default region; may be empty (on-prem).
	Region string
	// Spec is the account's provider block (CloudAccount.spec.aws today),
	// opaque to the controllers: see DecodeSpec. Step D fills it in.
	Spec any
}

// Valid is an ErrInvalid error unless the account is identified.
func (a Account) Valid() error {
	switch {
	case a.TenantID == "":
		return invalid("account", "tenant is empty")
	case a.ID == "":
		return invalid("account", "id is empty")
	}
	return nil
}

// AccessReport is whether the platform can do its work in an account.
type AccessReport struct {
	OK bool
	// Missing are the permissions the platform lacks there, in the
	// provider's terms ("ec2:CreateVpc"); empty when OK.
	Missing []string
	// Reason explains a report that is not OK, for the condition.
	Reason string
}

// AccountResult is an account as Converge left it.
type AccountResult struct {
	// Ready: the credentials the platform uses there (Crossplane's
	// ProviderConfig on AWS) are in place.
	Ready  bool
	Reason string
	// Outputs are what other steps use, by name (the ProviderConfig's
	// name). Step D names the keys.
	Outputs map[string]string
}

// Accounts is a provider's account onboarding and checks.
type Accounts interface {
	// Check is whether the platform can do its work in the account.
	Check(ctx context.Context, a Account) (AccessReport, error)
	// Converge puts in place what the platform needs there (credentials
	// for Crossplane, onboarding).
	Converge(ctx context.Context, a Account) (AccountResult, error)
	// Delete removes what Converge put in place.
	Delete(ctx context.Context, a Account) (Progress, error)
}
