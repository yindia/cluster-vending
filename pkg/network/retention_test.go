package network

import (
	"maps"
	"strings"
	"testing"

	awscloud "github.com/yindia/cluster-vending/pkg/cloud/aws"
	crossplaneaws "github.com/yindia/cluster-vending/pkg/crossplane/aws"
	cloudv1 "github.com/yindia/cluster-vending/pkg/gen/go/cloud/v1"
)

var retentionBase = crossplaneaws.ImportedNetwork{Namespace: "tenant-acme", ProviderConfigName: "aws-1", TenantID: "acme",
	NetworkID: "id1", NetworkName: "tf", Prefix: "tf", Region: "us-east-1"}

// kept is what a plan keeps on delete: cloud ID -> why.
func kept(r crossplaneaws.ImportedNetwork) map[string]string {
	out := map[string]string{}
	add := func(id, why string) {
		if why != "" {
			out[id] = why
		}
	}
	add(r.VPC.ID, r.VPC.Kept)
	if g := r.InternetGateway; g != nil {
		add(g.ID, g.Kept)
	}
	for _, s := range r.Subnets {
		add(s.ID, s.Kept)
	}
	for _, g := range r.NATGateways {
		add(g.ID, g.Kept)
	}
	for _, rt := range r.RouteTables {
		add(rt.ID, rt.Kept)
	}
	for _, a := range r.NetworkACLs {
		add(a.ID, a.Kept)
	}
	return out
}

func legacySubnet(routeTable string) awscloud.Subnet {
	return awscloud.Subnet{ID: "subnet-legacy", CIDRBlock: "10.1.200.0/24", ZoneID: "use1-az1", RouteTableID: routeTable}
}

// Retention: a resource the import adopts is kept on delete when anything
// outside the import uses it; what only the import uses is not.
func TestImportRetention(t *testing.T) {
	const outside = "used by subnet-legacy, outside the import"
	withMain := func(d *awscloud.Network) {
		d.RouteTables = append(d.RouteTables, awscloud.RouteTable{ID: "rtb-main", Main: true,
			Associations: []awscloud.RouteTableAssociation{{ID: "rtbassoc-main", Main: true}},
			Routes:       []awscloud.Route{{DestinationCIDRBlock: "0.0.0.0/0", NATGatewayID: "nat-b"}}})
	}
	tests := []struct {
		name   string
		change func(d *awscloud.Network)
		want   map[string]string
	}{
		{"only the import uses the VPC", func(*awscloud.Network) {}, map[string]string{}},
		{"a subnet outside shares a private route table", func(d *awscloud.Network) {
			d.OtherSubnets = []awscloud.Subnet{legacySubnet("rtb-a")}
			d.RouteTables[1].Associations = append(d.RouteTables[1].Associations,
				awscloud.RouteTableAssociation{ID: "rtbassoc-legacy", SubnetID: "subnet-legacy"})
		}, map[string]string{
			"vpc-1": outside, "igw-1": outside, "rtb-a": outside,
			"nat-a":     "routed to by rtb-a of subnet-legacy, outside the import",
			"subnet-pa": "nat-a is in it, kept on delete",
			// The kept NAT gateway's subnet keeps its route to the internet.
			"rtb-pub": "associated with subnet-pa, kept on delete",
		}},
		{"a subnet outside on the main route table, which routes to a NAT gateway", func(d *awscloud.Network) {
			withMain(d)
			d.OtherSubnets = []awscloud.Subnet{legacySubnet("rtb-main")}
		}, map[string]string{
			"vpc-1": outside, "igw-1": outside,
			"nat-b":     "routed to by rtb-main of subnet-legacy, outside the import",
			"subnet-pb": "nat-b is in it, kept on delete",
			"rtb-pub":   "associated with subnet-pb, kept on delete",
		}},
		{"the main route table routes to a NAT gateway, no subnet uses it", withMain, map[string]string{}},
		{"a NAT gateway in a subnet outside", func(d *awscloud.Network) {
			d.OtherSubnets = []awscloud.Subnet{legacySubnet("rtb-other")}
			d.NATGateways[0].SubnetID = "subnet-legacy"
		}, map[string]string{
			"vpc-1": outside, "igw-1": outside, "nat-a": "in subnet-legacy, outside the import",
		}},
		{"a gateway endpoint on an imported route table", func(d *awscloud.Network) {
			d.VPCEndpoints = []awscloud.VPCEndpoint{{ID: "vpce-s3", Type: "Gateway", RouteTableIDs: []string{"rtb-b"}}}
		}, map[string]string{
			"vpc-1": "used by vpce-s3, outside the import", "igw-1": "used by vpce-s3, outside the import",
			"rtb-b": "used by vpce-s3, outside the import",
		}},
		{"an interface endpoint in an imported subnet", func(d *awscloud.Network) {
			d.VPCEndpoints = []awscloud.VPCEndpoint{{ID: "vpce-ecr", Type: "Interface", SubnetIDs: []string{"subnet-xa"}}}
		}, map[string]string{
			"vpc-1": "used by vpce-ecr, outside the import", "igw-1": "used by vpce-ecr, outside the import",
			"subnet-xa": "vpce-ecr is in it, outside the import",
			"rtb-a":     "associated with subnet-xa, kept on delete",
		}},
		{"many users outside", func(d *awscloud.Network) {
			for _, id := range []string{"subnet-o1", "subnet-o2", "subnet-o3"} {
				d.OtherSubnets = append(d.OtherSubnets, awscloud.Subnet{ID: id, RouteTableID: "rtb-other"})
			}
			d.NetworkInterfaces = []awscloud.NetworkInterface{{ID: "eni-1", SubnetID: "subnet-o1"}}
			d.VPCEndpoints = []awscloud.VPCEndpoint{{ID: "vpce-1", Type: "Interface", SubnetIDs: []string{"subnet-o1"}}}
		}, map[string]string{
			"vpc-1": "used by subnet-o1, subnet-o2, subnet-o3 and 2 more, outside the import",
			"igw-1": "used by subnet-o1, subnet-o2, subnet-o3 and 2 more, outside the import",
		}},
		{"a kept NAT gateway's subnet on a route table only the import uses", func(d *awscloud.Network) {
			d.OtherSubnets = []awscloud.Subnet{legacySubnet("rtb-main")}
			d.RouteTables = append(d.RouteTables, awscloud.RouteTable{ID: "rtb-main", Main: true,
				Routes: []awscloud.Route{{DestinationCIDRBlock: "0.0.0.0/0", NATGatewayID: "nat-a"}}})
			d.NetworkACLs = []awscloud.NetworkACL{{ID: "acl-pub", SubnetIDs: []string{"subnet-pa", "subnet-pb"}}}
		}, map[string]string{
			"vpc-1": outside, "igw-1": outside,
			"nat-a":     "routed to by rtb-main of subnet-legacy, outside the import",
			"subnet-pa": "nat-a is in it, kept on delete",
			"rtb-pub":   "associated with subnet-pa, kept on delete",
			"acl-pub":   "associated with subnet-pa, kept on delete",
		}},
		{"a network ACL shared with a subnet outside", func(d *awscloud.Network) {
			d.OtherSubnets = []awscloud.Subnet{legacySubnet("rtb-other")}
			d.NetworkACLs = []awscloud.NetworkACL{{ID: "acl-1", SubnetIDs: []string{"subnet-xa", "subnet-legacy"}},
				{ID: "acl-2", SubnetIDs: []string{"subnet-xb"}}}
		}, map[string]string{
			"vpc-1": outside, "igw-1": outside, "acl-1": "associated with subnet-legacy, outside the import",
		}},
		{"a network ACL of a subnet that is kept", func(d *awscloud.Network) {
			d.OtherSubnets = []awscloud.Subnet{legacySubnet("rtb-a")}
			d.RouteTables[1].Associations = append(d.RouteTables[1].Associations,
				awscloud.RouteTableAssociation{ID: "rtbassoc-legacy", SubnetID: "subnet-legacy"})
			d.NetworkACLs = []awscloud.NetworkACL{{ID: "acl-1", SubnetIDs: []string{"subnet-pa"}}}
		}, map[string]string{
			"vpc-1": outside, "igw-1": outside, "rtb-a": outside,
			"nat-a":     "routed to by rtb-a of subnet-legacy, outside the import",
			"subnet-pa": "nat-a is in it, kept on delete",
			"rtb-pub":   "associated with subnet-pa, kept on delete",
			"acl-1":     "associated with subnet-pa, kept on delete",
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := twoZoneVPC()
			tt.change(d)
			plan := PlanImport(d, retentionBase)
			if plan.Blocked() {
				t.Fatalf("blocked: %v", plan.Lines)
			}
			if got := kept(plan.Resources); !maps.Equal(got, tt.want) {
				t.Errorf("kept =\n%v\nwant\n%v", got, tt.want)
			}
		})
	}
}

// The plan says which resources are kept on delete and why; a resource
// that goes with a kept one says so.
func TestImportPlanLinesSayWhatIsKept(t *testing.T) {
	d := twoZoneVPC()
	d.OtherSubnets = []awscloud.Subnet{legacySubnet("rtb-a")}
	d.RouteTables[1].Associations = append(d.RouteTables[1].Associations,
		awscloud.RouteTableAssociation{ID: "rtbassoc-legacy", SubnetID: "subnet-legacy"})
	plan := PlanImport(d, retentionBase)
	details := map[string]string{}
	for _, l := range plan.Lines {
		details[l.GetKind()+"/"+l.GetExternalName()] = l.GetDetail()
		if strings.Contains(l.GetDetail(), "kept on delete") && l.GetDisposition() == cloudv1.Disposition_DISPOSITION_BLOCKING {
			t.Errorf("%s %s: a kept resource blocks", l.GetKind(), l.GetExternalName())
		}
	}
	want := map[string]string{
		"VPC/vpc-1":             "kept on delete: used by subnet-legacy, outside the import",
		"InternetGateway/igw-1": "kept on delete: used by subnet-legacy, outside the import",
		"RouteTable/rtb-a":      "kept on delete: used by subnet-legacy, outside the import",
		"Route/" + crossplaneaws.RouteExternalName("rtb-a", "0.0.0.0/0"): "kept on delete with rtb-a",
		"NATGateway/nat-a":                  "kept on delete: routed to by rtb-a of subnet-legacy, outside the import",
		"EIP/eipalloc-a":                    "kept on delete with nat-a",
		"Subnet/subnet-pa":                  "adds tag kubernetes.io/role/elb=1; kept on delete: nat-a is in it, kept on delete",
		"RouteTableAssociation/rtbassoc-pa": "kept on delete with subnet-pa",
		"RouteTable/rtb-pub":                "kept on delete: associated with subnet-pa, kept on delete",
		"Route/" + crossplaneaws.RouteExternalName("rtb-pub", "0.0.0.0/0"): "kept on delete with rtb-pub",
		// Only the import uses these.
		"RouteTable/rtb-b":                  "",
		"NATGateway/nat-b":                  "",
		"Subnet/subnet-xa":                  "adds tag kubernetes.io/role/internal-elb=1",
		"RouteTableAssociation/rtbassoc-xa": "",
		"RouteTableAssociation/rtbassoc-pb": "",
	}
	for k, w := range want {
		if got, ok := details[k]; !ok || got != w {
			t.Errorf("%s: detail %q (line %t), want %q", k, got, ok, w)
		}
	}
	// Associations of subnets outside the import are not the import's.
	if _, ok := details["RouteTableAssociation/rtbassoc-legacy"]; ok {
		t.Error("the association of the subnet outside is in the plan")
	}
}
