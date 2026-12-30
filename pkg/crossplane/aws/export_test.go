package aws

import "slices"

// IdentityProviderAssociationName is the name of the EKS association a
// managed identity provider gets: "<name>-<hash8 of its settings>"; for
// the tests.
func IdentityProviderAssociationName(idp IdentityProviderPlan) string {
	return idp.Name + "-" + idp.hash()
}

// AddonCatalogFile is addons.yaml as shipped; for the tests.
func AddonCatalogFile() []byte { return slices.Clone(addonsFile) }

// KnownAddons are the EKS add-ons the platform knows (addons.yaml), in
// its order: the names the API accepts; for the tests.
func KnownAddons() []string { return addonCatalog.Names() }
