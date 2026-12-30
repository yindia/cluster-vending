package network

import (
	"strings"

	"github.com/yindia/cluster-vending/pkg/database/model"
	cloudv1 "github.com/yindia/cluster-vending/pkg/gen/go/cloud/v1"
)

// leftInPlace says what deleting row leaves in the cloud because its
// import plan found something outside the import using it (the VPC, a
// NAT gateway or route table other subnets use, a shared flow log group):
// owned without Delete since the takeover. Empty for a network that was
// not taken over (an import only observes: deleting it leaves everything)
// and for one whose resources only its import used.
func leftInPlace(row *model.Network) string {
	switch StoredImport(row).GetPhase() {
	case cloudv1.ImportPhase_IMPORT_PHASE_CONVERGING, cloudv1.ImportPhase_IMPORT_PHASE_CONVERGED:
	default:
		return ""
	}
	resources, ok, err := importedResources(row.Input)
	if err != nil || !ok {
		return ""
	}
	kept := resources.Kept()
	if len(kept) == 0 {
		return ""
	}
	return "left in place, used outside the import: " + strings.Join(kept, ", ")
}
