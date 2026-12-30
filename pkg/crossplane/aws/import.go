package aws

import (
	"fmt"
	"hash/crc32"
	"maps"

	xpv2 "github.com/crossplane/crossplane/apis/v2/core/v2"
	awsec2 "github.com/upbound/provider-aws/v2/apis/namespaced/ec2/v1beta1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/yindia/cluster-vending/pkg/crossplane"
)

// ExternalNameAnnotation is the cloud ID of a managed resource.
const ExternalNameAnnotation = "crossplane.io/external-name"

// Management policies.
var (
	// PolicyObserve only reads the cloud resource (import).
	PolicyObserve = xpv2.ManagementPolicies{xpv2.ManagementActionObserve}
	// PolicyAll owns the cloud resource (takeover).
	PolicyAll = xpv2.ManagementPolicies{xpv2.ManagementActionAll}
)

// ImportedNetwork is an existing network to import: what discovery found,
// resolved to names. Everything becomes an Observe-only managed resource
// whose forProvider holds the current values (literal cloud IDs, existing
// tags), so a later takeover changes nothing it was not asked to.
type ImportedNetwork struct {
	Namespace, ProviderConfigName, TenantID string
	NetworkID, NetworkName, Prefix, Region  string

	VPC             ImportedVPC
	InternetGateway *ImportedInternetGateway
	Subnets         []ImportedSubnet
	NATGateways     []ImportedNAT
	RouteTables     []ImportedRouteTable
	// FlowLogs are the VPC's flow logs to CloudWatch Logs (CARRIED_OVER).
	FlowLogs []ImportedFlowLog
	// NetworkACLs are the VPC's default network ACL and the custom ones of
	// the imported subnets (CARRIED_OVER).
	NetworkACLs []ImportedNetworkACL
}

// Kept, on an imported resource, says why something outside the import
// uses it ("used by subnet-x, outside the import"); empty when only the
// import does. A kept resource is retained (RetainAnnotation): after a
// takeover it is owned without Delete, so deleting the network leaves it
// in the cloud. The import plan decides it, from what discovery saw of
// the whole VPC; it is not looked at again later.

// ImportedVPC is the network's VPC.
type ImportedVPC struct {
	ID, CIDRBlock string
	Tags          map[string]string
	Kept          string `json:",omitempty"`
}

// ImportedInternetGateway is the VPC's internet gateway.
type ImportedInternetGateway struct {
	ID   string
	Tags map[string]string
	Kept string `json:",omitempty"`
}

// ImportedSubnet is one subnet; Name is its managed resource name. A
// kept subnet keeps its route table association too.
type ImportedSubnet struct {
	Name, ID, CIDRBlock, ZoneID string
	Role                        SubnetRole
	MapPublicIPOnLaunch         bool
	Tags                        map[string]string
	Kept                        string `json:",omitempty"`
}

// ImportedNAT is a NAT gateway and its Elastic IP; Key names both
// ("<prefix>-nat-<key>", "<prefix>-eip-<key>"). Kept keeps both.
type ImportedNAT struct {
	Key, ID, SubnetID, AllocationID string
	// Private: a private NAT gateway, which has no Elastic IP.
	Private bool
	Tags    map[string]string
	Kept    string `json:",omitempty"`
}

// ImportedRouteTable is a route table with its subnet associations, its
// default route and its routes of specific CIDRs to the internet gateway;
// Key names it ("<prefix>-rt-<key>").
type ImportedRouteTable struct {
	Key, ID string
	Tags    map[string]string
	// Kept keeps the table and its routes.
	Kept         string `json:",omitempty"`
	Associations []ImportedAssociation
	DefaultRoute *ImportedRoute
	// GatewayRoutes are named "<prefix>-route-<key>-gw-<n>", n from 1 (not
	// "-<n>": a second table of the kind has the key "<key>-2").
	GatewayRoutes []ImportedRoute
}

// ImportedAssociation associates SubnetName (an ImportedSubnet) with the
// table.
type ImportedAssociation struct{ ID, SubnetID, SubnetName string }

// ImportedRoute is a route to an internet or NAT gateway. Destination is
// its IPv4 CIDR; empty means 0.0.0.0/0.
type ImportedRoute struct{ GatewayID, NATGatewayID, Destination string }

// RouteExternalName is the provider's ID of a route:
// "r-<route table ID><crc32 of the destination>".
func RouteExternalName(routeTableID, destination string) string {
	return fmt.Sprintf("r-%s%d", routeTableID, crc32.ChecksumIEEE([]byte(destination)))
}

// ImportedNetworkResources renders n as Observe-only managed resources, in
// creation order.
func ImportedNetworkResources(n ImportedNetwork) []client.Object {
	b := importBuilder{n: n}
	out := []client.Object{b.vpc()}
	if g := n.InternetGateway; g != nil {
		out = append(out, b.internetGateway(*g))
	}
	for _, s := range n.Subnets {
		out = append(out, b.subnet(s))
	}
	for _, g := range n.NATGateways {
		if !g.Private {
			out = append(out, b.eip(g))
		}
		out = append(out, b.nat(g))
	}
	for _, rt := range n.RouteTables {
		out = append(out, b.routeTable(rt))
	}
	for _, rt := range n.RouteTables {
		if rt.DefaultRoute != nil {
			out = append(out, b.route(rt, "route-"+rt.Key, *rt.DefaultRoute))
		}
		for i, r := range rt.GatewayRoutes {
			out = append(out, b.route(rt, fmt.Sprintf("route-%s-gw-%d", rt.Key, i+1), r))
		}
	}
	for _, rt := range n.RouteTables {
		for _, a := range rt.Associations {
			out = append(out, b.association(rt, a))
		}
	}
	out = append(out, b.networkACLs()...)
	return append(out, b.flowLogs()...)
}

type importBuilder struct{ n ImportedNetwork }

// kept is meta retained when why (an Imported* Kept) is set.
func kept(meta metav1.ObjectMeta, why string) metav1.ObjectMeta {
	retain(&meta, why != "")
	return meta
}

// subnetKept is the Kept of the imported subnet id.
func (b importBuilder) subnetKept(id string) string {
	for _, s := range b.n.Subnets {
		if s.ID == id {
			return s.Kept
		}
	}
	return ""
}

// Kept lists what deleting the taken-over network leaves in the cloud
// because something outside the import uses it, with why ("<Kind> <ID>
// (<why>)"), in render order: the resources with a Kept, and the shared
// log groups and roles of the flow logs.
func (n ImportedNetwork) Kept() []string {
	var out []string
	add := func(what, why string) {
		if why != "" {
			out = append(out, what+" ("+why+")")
		}
	}
	add("VPC "+n.VPC.ID, n.VPC.Kept)
	if g := n.InternetGateway; g != nil {
		add("InternetGateway "+g.ID, g.Kept)
	}
	for _, s := range n.Subnets {
		add("Subnet "+s.ID, s.Kept)
	}
	for _, g := range n.NATGateways {
		what := "NATGateway " + g.ID
		if !g.Private && g.AllocationID != "" {
			what += " with EIP " + g.AllocationID
		}
		add(what, g.Kept)
	}
	for _, rt := range n.RouteTables {
		add("RouteTable "+rt.ID+" with its routes", rt.Kept)
	}
	for _, a := range n.NetworkACLs {
		if !a.Default {
			add("NetworkACL "+a.ID+" with its rules", a.Kept)
		}
	}
	seen := map[string]bool{}
	for _, f := range n.FlowLogs {
		if f.Group.Shared && !seen["g"+f.Group.LogGroupName] {
			seen["g"+f.Group.LogGroupName] = true
			add("Group "+f.Group.LogGroupName, "other VPCs' flow logs use it")
		}
		if f.Role.Shared && !seen["r"+f.Role.RoleName] {
			seen["r"+f.Role.RoleName] = true
			add("Role "+f.Role.RoleName, "other VPCs' flow logs use it")
		}
	}
	return out
}

func (b importBuilder) meta(name, externalName string, extra map[string]string) metav1.ObjectMeta {
	labels := crossplane.NetworkLabels(b.n.TenantID, b.n.NetworkID)
	maps.Copy(labels, extra)
	// Carried over: never pruned. An imported network is not rendered from
	// its spec, and nothing may delete its objects for not being in one.
	return metav1.ObjectMeta{Name: name, Namespace: b.n.Namespace, Labels: labels,
		Annotations: map[string]string{ExternalNameAnnotation: externalName, crossplane.CarriedOverAnnotation: "true"}}
}

func (b importBuilder) spec() xpv2.ManagedResourceSpec {
	return xpv2.ManagedResourceSpec{ProviderConfigReference: ProviderConfigRef(b.n.ProviderConfigName),
		ManagementPolicies: PolicyObserve}
}

func (b importBuilder) name(suffix string) string { return b.n.Prefix + "-" + suffix }

func tagPtrs(tags map[string]string) map[string]*string {
	if len(tags) == 0 {
		return nil
	}
	out := make(map[string]*string, len(tags))
	for k, v := range tags {
		out[k] = ptr.To(v)
	}
	return out
}

func (b importBuilder) vpc() *awsec2.VPC {
	v := b.n.VPC
	return &awsec2.VPC{
		ObjectMeta: kept(b.meta(b.name("vpc"), v.ID, nil), v.Kept),
		Spec: awsec2.VPCSpec{ManagedResourceSpec: b.spec(), ForProvider: awsec2.VPCParameters_2{
			Region: ptr.To(b.n.Region), CidrBlock: ptr.To(v.CIDRBlock), Tags: tagPtrs(v.Tags),
		}},
	}
}

func (b importBuilder) internetGateway(g ImportedInternetGateway) *awsec2.InternetGateway {
	return &awsec2.InternetGateway{
		ObjectMeta: kept(b.meta(b.name("igw"), g.ID, nil), g.Kept),
		Spec: awsec2.InternetGatewaySpec{ManagedResourceSpec: b.spec(), ForProvider: awsec2.InternetGatewayParameters_2{
			Region: ptr.To(b.n.Region), VPCID: ptr.To(b.n.VPC.ID), Tags: tagPtrs(g.Tags),
		}},
	}
}

func (b importBuilder) subnet(s ImportedSubnet) *awsec2.Subnet {
	return &awsec2.Subnet{
		ObjectMeta: kept(b.meta(s.Name, s.ID, map[string]string{crossplane.LabelSubnetRole: string(s.Role), crossplane.LabelZone: s.ZoneID}),
			s.Kept),
		Spec: awsec2.SubnetSpec{ManagedResourceSpec: b.spec(), ForProvider: awsec2.SubnetParameters_2{
			Region: ptr.To(b.n.Region), VPCID: ptr.To(b.n.VPC.ID), CidrBlock: ptr.To(s.CIDRBlock),
			AvailabilityZoneID: ptr.To(s.ZoneID), MapPublicIPOnLaunch: ptr.To(s.MapPublicIPOnLaunch), Tags: tagPtrs(s.Tags),
		}},
	}
}

func (b importBuilder) eip(g ImportedNAT) *awsec2.EIP {
	return &awsec2.EIP{
		ObjectMeta: kept(b.meta(b.name("eip-"+g.Key), g.AllocationID, nil), g.Kept),
		Spec: awsec2.EIPSpec{ManagedResourceSpec: b.spec(), ForProvider: awsec2.EIPParameters{
			Region: ptr.To(b.n.Region), Domain: ptr.To("vpc"),
		}},
	}
}

func (b importBuilder) nat(g ImportedNAT) *awsec2.NATGateway {
	connectivity := "public"
	if g.Private {
		connectivity = "private"
	}
	return &awsec2.NATGateway{
		ObjectMeta: kept(b.meta(b.name("nat-"+g.Key), g.ID, nil), g.Kept),
		Spec: awsec2.NATGatewaySpec{ManagedResourceSpec: b.spec(), ForProvider: awsec2.NATGatewayParameters_2{
			Region: ptr.To(b.n.Region), SubnetID: ptr.To(g.SubnetID), AllocationID: optional(g.AllocationID),
			ConnectivityType: ptr.To(connectivity), Tags: tagPtrs(g.Tags),
		}},
	}
}

func (b importBuilder) routeTable(rt ImportedRouteTable) *awsec2.RouteTable {
	return &awsec2.RouteTable{
		ObjectMeta: kept(b.meta(b.name("rt-"+rt.Key), rt.ID, nil), rt.Kept),
		Spec: awsec2.RouteTableSpec{ManagedResourceSpec: b.spec(), ForProvider: awsec2.RouteTableParameters_2{
			Region: ptr.To(b.n.Region), VPCID: ptr.To(b.n.VPC.ID), Tags: tagPtrs(rt.Tags),
		}},
	}
}

func (b importBuilder) route(rt ImportedRouteTable, suffix string, r ImportedRoute) *awsec2.Route {
	destination := r.Destination
	if destination == "" {
		destination = anyIPv4
	}
	params := awsec2.RouteParameters_2{
		Region: ptr.To(b.n.Region), RouteTableID: ptr.To(rt.ID), DestinationCidrBlock: ptr.To(destination),
	}
	if id := r.GatewayID; id != "" {
		params.GatewayID = ptr.To(id)
	}
	if id := r.NATGatewayID; id != "" {
		params.NATGatewayID = ptr.To(id)
	}
	return &awsec2.Route{
		ObjectMeta: kept(b.meta(b.name(suffix), RouteExternalName(rt.ID, destination), nil), rt.Kept),
		Spec:       awsec2.RouteSpec{ManagedResourceSpec: b.spec(), ForProvider: params},
	}
}

func (b importBuilder) association(rt ImportedRouteTable, a ImportedAssociation) *awsec2.RouteTableAssociation {
	return &awsec2.RouteTableAssociation{
		ObjectMeta: kept(b.meta(a.SubnetName+"-rta", a.ID, nil), b.subnetKept(a.SubnetID)),
		Spec: awsec2.RouteTableAssociationSpec{ManagedResourceSpec: b.spec(), ForProvider: awsec2.RouteTableAssociationParameters{
			Region: ptr.To(b.n.Region), SubnetID: ptr.To(a.SubnetID), RouteTableID: ptr.To(rt.ID),
		}},
	}
}
