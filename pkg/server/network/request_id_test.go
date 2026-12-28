package network

import (
	"testing"

	"connectrpc.com/connect/v2"
	"github.com/google/uuid"

	cloudv1 "github.com/yindia/cluster-vending/pkg/gen/go/cloud/v1"
)

func wantRejectedReuse(t *testing.T, err error) {
	t.Helper()
	if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("a request ID reused for another request must be INVALID_ARGUMENT, got %v", err)
	}
}

func TestCreateNetworkRejectsRequestIDOfAnImport(t *testing.T) {
	f := newFixture(t)
	rid := uuid.NewString()
	imp := importRequest(f.accountID)
	imp.RequestId = rid
	if _, err := f.svc.ImportNetwork(t.Context(), imp); err != nil {
		t.Fatal(err)
	}
	create := f.request("prod", nil)
	create.RequestId = rid
	res, err := f.svc.CreateNetwork(t.Context(), create)
	if err == nil {
		t.Fatalf("create returned %s for an import's request ID", res.GetNetwork().GetName())
	}
	wantRejectedReuse(t, err)
}

func TestImportNetworkRejectsRequestIDOfACreate(t *testing.T) {
	f := newFixture(t)
	rid := uuid.NewString()
	create := f.request("prod", nil)
	create.RequestId = rid
	if _, err := f.svc.CreateNetwork(t.Context(), create); err != nil {
		t.Fatal(err)
	}
	imp := importRequest(f.accountID)
	imp.RequestId = rid
	res, err := f.svc.ImportNetwork(t.Context(), imp)
	if err == nil {
		t.Fatalf("import returned %s for a create's request ID", res.GetNetwork().GetName())
	}
	wantRejectedReuse(t, err)
}

func TestNetworkRequestIDReuseWithAnotherPayloadIsRejectedAndSamePayloadReturnsTheNetwork(t *testing.T) {
	f := newFixture(t)
	rid := uuid.NewString()
	first := f.request("prod", nil)
	first.RequestId = rid
	created, err := f.svc.CreateNetwork(t.Context(), first)
	if err != nil {
		t.Fatal(err)
	}
	same := f.request("prod", nil)
	same.RequestId = rid
	if again, err := f.svc.CreateNetwork(t.Context(), same); err != nil || again.GetNetwork().GetId() != created.GetNetwork().GetId() {
		t.Fatalf("identical retry = %v", err)
	}
	for name, change := range map[string]func(*cloudv1.CreateNetworkRequest){
		"name":         func(r *cloudv1.CreateNetworkRequest) { r.Network.Name = "staging" },
		"region":       func(r *cloudv1.CreateNetworkRequest) { r.Network.Spec.Region = "us-west-2" },
		"layout":       func(r *cloudv1.CreateNetworkRequest) { r.Network.Spec.Layout.CidrBlock = "10.9.0.0/16" },
		"display name": func(r *cloudv1.CreateNetworkRequest) { r.Network.DisplayName = "Other" },
	} {
		other := f.request("prod", nil)
		other.RequestId = rid
		change(other)
		_, err := f.svc.CreateNetwork(t.Context(), other)
		if connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Errorf("another %s with the same request ID = %v, want INVALID_ARGUMENT", name, err)
		}
	}

	rid2 := uuid.NewString()
	imp := importRequest(f.accountID)
	imp.RequestId = rid2
	stored, err := f.svc.ImportNetwork(t.Context(), imp)
	if err != nil {
		t.Fatal(err)
	}
	if back, err := f.svc.ImportNetwork(t.Context(), imp); err != nil || back.GetNetwork().GetId() != stored.GetNetwork().GetId() {
		t.Fatalf("identical import retry = %v", err)
	}
	otherVPC := importRequest(f.accountID)
	otherVPC.RequestId = rid2
	otherVPC.GetAws().VpcId = "vpc-0ffffffffffffffff"
	_, err = f.svc.ImportNetwork(t.Context(), otherVPC)
	wantRejectedReuse(t, err)
}

// An update since the create changes the stored input: a retry of the
// create is still the same request.
func TestCreateNetworkRetryAfterAnUpdateReturnsTheNetwork(t *testing.T) {
	f := newFixture(t)
	req := f.request("prod", nil)
	req.RequestId = uuid.NewString()
	created, err := f.svc.CreateNetwork(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.UpdateNetwork(t.Context(), &cloudv1.UpdateNetworkRequest{TenantId: tenant,
		Network: &cloudv1.Network{Id: created.GetNetwork().GetId(), DisplayName: "Renamed"}, UpdateMask: mask("display_name")}); err != nil {
		t.Fatal(err)
	}
	again, err := f.svc.CreateNetwork(t.Context(), req)
	if err != nil || again.GetNetwork().GetId() != created.GetNetwork().GetId() {
		t.Fatalf("retry after an update = %v, want the network", err)
	}
}
