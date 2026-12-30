package aws_test

import (
	"slices"
	"testing"

	xpv2 "github.com/crossplane/crossplane/apis/v2/core/v2"

	crossplaneaws "github.com/yindia/cluster-vending/pkg/crossplane/aws"
)

// sharedVPC is a taken-over network whose VPC, internet gateway, one
// route table (with its routes), one NAT gateway (with its Elastic IP and
// the subnet it is in) and one network ACL (with its rules) are used by
// something outside the import.
func sharedVPC() crossplaneaws.ImportedNetwork {
	outside := "used by subnet-legacy, outside the import"
	return crossplaneaws.ImportedNetwork{
		Namespace: "tenant-acme", ProviderConfigName: "aws-1", TenantID: "acme", NetworkID: "id1", Prefix: "tf", Region: "us-east-1",
		VPC:             crossplaneaws.ImportedVPC{ID: "vpc-1", CIDRBlock: "10.0.0.0/16", Kept: outside},
		InternetGateway: &crossplaneaws.ImportedInternetGateway{ID: "igw-1", Kept: outside},
		Subnets: []crossplaneaws.ImportedSubnet{
			{Name: "tf-public-use1-az1", ID: "subnet-1", CIDRBlock: "10.0.0.0/24", ZoneID: "use1-az1", Role: crossplaneaws.SubnetPublic,
				Kept: "nat-1 is in it, kept on delete"},
			{Name: "tf-private-use1-az1", ID: "subnet-2", CIDRBlock: "10.0.16.0/20", ZoneID: "use1-az1", Role: crossplaneaws.SubnetPrivate},
		},
		NATGateways: []crossplaneaws.ImportedNAT{
			{Key: "use1-az1", ID: "nat-1", SubnetID: "subnet-1", AllocationID: "eipalloc-1", Kept: outside},
			{Key: "use1-az2", ID: "nat-2", SubnetID: "subnet-1", AllocationID: "eipalloc-2"},
		},
		RouteTables: []crossplaneaws.ImportedRouteTable{
			{Key: "public", ID: "rtb-1", Kept: outside,
				Associations:  []crossplaneaws.ImportedAssociation{{ID: "rtbassoc-1", SubnetID: "subnet-1", SubnetName: "tf-public-use1-az1"}},
				DefaultRoute:  &crossplaneaws.ImportedRoute{GatewayID: "igw-1"},
				GatewayRoutes: []crossplaneaws.ImportedRoute{{GatewayID: "igw-1", Destination: "203.0.113.0/24"}}},
			{Key: "private-use1-az1", ID: "rtb-2",
				Associations: []crossplaneaws.ImportedAssociation{{ID: "rtbassoc-2", SubnetID: "subnet-2", SubnetName: "tf-private-use1-az1"}},
				DefaultRoute: &crossplaneaws.ImportedRoute{NATGatewayID: "nat-1"}},
		},
		NetworkACLs: []crossplaneaws.ImportedNetworkACL{{Name: "tf-nacl", ID: "acl-1", SubnetIDs: []string{"subnet-2", "subnet-legacy"},
			Kept: "associated with subnet-legacy, outside the import",
			Rules: []crossplaneaws.ImportedNetworkACLRule{{Name: "tf-nacl-in-100", Number: 100, Protocol: "-1", Action: "allow",
				CIDRBlock: "0.0.0.0/0"}}}},
	}
}

// What something outside the import uses is retained: owned without
// Delete after the takeover, so deleting the network leaves it in the
// cloud. Everything only the import uses keeps Delete.
func TestOwnedNetworkKeepsWhatOthersUse(t *testing.T) {
	kept := []string{"tf-vpc", "tf-igw", "tf-public-use1-az1", "tf-eip-use1-az1", "tf-nat-use1-az1", "tf-rt-public",
		"tf-route-public", "tf-route-public-gw-1", "tf-nacl", "tf-nacl-in-100",
		// A subnet left in place keeps its route table: its NAT gateway
		// still routes through the internet gateway.
		"tf-public-use1-az1-rta"}
	deleted := []string{"tf-private-use1-az1", "tf-eip-use1-az2", "tf-nat-use1-az2", "tf-rt-private-use1-az1",
		"tf-route-private-use1-az1", "tf-private-use1-az1-rta"}
	objects := crossplaneaws.OwnedNetworkResources(sharedVPC(), map[string]string{"team": "platform"})
	if len(objects) != len(kept)+len(deleted) {
		t.Fatalf("got %d objects, want %d", len(objects), len(kept)+len(deleted))
	}
	for _, o := range objects {
		retained := o.GetAnnotations()[crossplaneaws.RetainAnnotation] == "true"
		policies := policiesOf(t, o)
		switch {
		case slices.Contains(kept, o.GetName()):
			if !retained || !slices.Equal(policies, crossplaneaws.PolicyNoDelete) {
				t.Errorf("%s: retained %t, policies %v; want kept on delete", o.GetName(), retained, policies)
			}
		case slices.Contains(deleted, o.GetName()):
			if retained || !slices.Equal(policies, xpv2.ManagementPolicies{xpv2.ManagementActionAll}) {
				t.Errorf("%s: retained %t, policies %v; want deleted with the network", o.GetName(), retained, policies)
			}
		default:
			t.Errorf("unexpected object %s", o.GetName())
		}
	}
}

// A network nothing outside the import uses renders as before: no object
// is retained (the default network ACL aside, which is always).
func TestOwnedNetworkWithoutOutsideUseRetainsNothing(t *testing.T) {
	for _, o := range crossplaneaws.OwnedNetworkResources(importedForOwning(), nil) {
		if o.GetAnnotations()[crossplaneaws.RetainAnnotation] == "true" && o.GetName() != "tf-flow-logs" {
			t.Errorf("%s is retained", o.GetName())
		}
	}
}

// Kept lists what deleting the taken-over network leaves in the cloud,
// with why: what outside the import uses, and shared flow log groups and
// roles.
func TestImportedNetworkKept(t *testing.T) {
	n := sharedVPC()
	n.FlowLogs = importedForOwning().FlowLogs
	got := n.Kept()
	want := []string{
		"VPC vpc-1 (used by subnet-legacy, outside the import)",
		"InternetGateway igw-1 (used by subnet-legacy, outside the import)",
		"Subnet subnet-1 (nat-1 is in it, kept on delete)",
		"NATGateway nat-1 with EIP eipalloc-1 (used by subnet-legacy, outside the import)",
		"RouteTable rtb-1 with its routes (used by subnet-legacy, outside the import)",
		"NetworkACL acl-1 with its rules (associated with subnet-legacy, outside the import)",
		"Group /vpc/tf (other VPCs' flow logs use it)",
	}
	if !slices.Equal(got, want) {
		t.Errorf("Kept() =\n%q\nwant\n%q", got, want)
	}
	if k := importedForOwning(); len(k.Kept()) != 1 {
		t.Errorf("Kept() of a network only its import uses = %q, want the shared log group only", k.Kept())
	}
}
