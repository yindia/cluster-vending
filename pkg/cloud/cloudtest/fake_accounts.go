package cloudtest

import (
	"context"
	"slices"

	"github.com/yindia/cluster-vending/pkg/cloud"
)

type fakeAccounts struct{ f *Fake }

func accountKey(a cloud.Account) string { return a.TenantID + "/" + a.ID }

// Check implements cloud.Accounts: OK unless SetMissing says otherwise.
func (p fakeAccounts) Check(_ context.Context, a cloud.Account) (cloud.AccessReport, error) {
	f := p.f
	err := f.begin(cloud.CapAccounts, "accounts check", a.Valid())
	defer f.mu.Unlock()
	if err != nil {
		return cloud.AccessReport{}, err
	}
	missing := slices.Clone(f.missing[a.ID])
	if len(missing) > 0 {
		return cloud.AccessReport{Missing: missing, Reason: "permissions are missing"}, nil
	}
	return cloud.AccessReport{OK: true}, nil
}

// Converge implements cloud.Accounts.
func (p fakeAccounts) Converge(_ context.Context, a cloud.Account) (cloud.AccountResult, error) {
	f := p.f
	err := f.begin(cloud.CapAccounts, "accounts converge", a.Valid())
	defer f.mu.Unlock()
	if err != nil {
		return cloud.AccountResult{}, err
	}
	r := converge(f.accounts, accountKey(a), a)
	if !r.ready(f.readyAfter) {
		return cloud.AccountResult{Reason: reason(r)}, nil
	}
	return cloud.AccountResult{Ready: true, Outputs: map[string]string{"credentials": a.ID}}, nil
}

// Delete implements cloud.Accounts.
func (p fakeAccounts) Delete(_ context.Context, a cloud.Account) (cloud.Progress, error) {
	f := p.f
	err := f.begin(cloud.CapAccounts, "accounts delete", a.Valid())
	defer f.mu.Unlock()
	if err != nil {
		return cloud.Progress{}, err
	}
	return f.remove(f.accounts, accountKey(a), "credentials"), nil
}
