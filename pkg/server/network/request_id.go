package network

import (
	"fmt"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	"github.com/yindia/cluster-vending/pkg/database/model"
	cloudv1 "github.com/yindia/cluster-vending/pkg/gen/go/cloud/v1"
	netreconcile "github.com/yindia/cluster-vending/pkg/reconcile/network"
)

func requestIDReused(rid string) error {
	return connect.NewError(connect.CodeInvalidArgument, fmt.Sprintf(
		"request_id %s was already used for a different request (another operation or another payload)", rid))
}

// imported reports whether row was stored by ImportNetwork: its VPC is its
// external ID from the import on, and its status keeps the import.
func imported(row *model.Network) bool {
	return row.ExternalID != nil || netreconcile.StoredImport(row) != nil
}

// updatedSince reports whether row was updated after it was stored: any
// Update gives it a new UpdatedAt (Record, the controller's progress, does
// not). The stored input is then no longer the request as sent.
func updatedSince(row *model.Network) bool {
	return row.Generation > 1 || row.UpdatedAt.After(row.CreatedAt)
}

// createMatches reports whether row, found by the request ID of req, is the
// network that very create stored: not an import, same name, account and
// region and, while the stored input is still as sent (no update since),
// the same payload.
func createMatches(row *model.Network, req *cloudv1.CreateNetworkRequest) bool {
	in := req.GetNetwork()
	if imported(row) || row.Name != in.GetName() || row.CloudAccountID != in.GetSpec().GetBootstrapId() ||
		row.Region != in.GetSpec().GetRegion() {
		return false
	}
	if updatedSince(row) || len(row.Input) == 0 {
		return true // edited since: only the immutable identity is comparable
	}
	stored := &cloudv1.Network{}
	if err := netreconcile.Lenient.Unmarshal(row.Input, stored); err != nil {
		return false
	}
	return proto.Equal(stored, in)
}

// importMatches is createMatches for ImportNetwork: same VPC, account and
// region; the stored input of an import is its request (what the lookup
// adds to it is not part of the request) until an update rewrites it.
func importMatches(row *model.Network, req *cloudv1.ImportNetworkRequest) bool {
	if !imported(row) || row.ExternalID == nil || *row.ExternalID != req.GetAws().GetVpcId() ||
		row.CloudAccountID != req.GetBootstrapId() || row.Region != req.GetRegion() {
		return false
	}
	if updatedSince(row) || len(row.Input) == 0 {
		return true
	}
	stored := &cloudv1.ImportNetworkRequest{}
	if err := netreconcile.Lenient.Unmarshal(row.Input, stored); err != nil {
		return false
	}
	return proto.Equal(stored, req)
}
