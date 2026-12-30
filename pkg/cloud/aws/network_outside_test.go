package aws

import (
	"context"
	"slices"
	"sort"
	"testing"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"
)

// vpcSubnets is DescribeSubnets by VPC: allSubnets of the VPC, then
// otherSubnets, one subnet a page.
func (f *fakeEC2) vpcSubnets(in *ec2.DescribeSubnetsInput) (*ec2.DescribeSubnetsOutput, error) {
	f.vpcSubnetCalls++
	f.record(in.Filters)
	var all []types.Subnet
	for _, s := range allSubnets {
		if awssdk.ToString(s.VpcId) == in.Filters[0].Values[0] {
			all = append(all, s)
		}
	}
	sort.Slice(all, func(i, j int) bool { return awssdk.ToString(all[i].SubnetId) < awssdk.ToString(all[j].SubnetId) })
	all = append(all, f.otherSubnets...)
	return page(all, in.NextToken, func(s []types.Subnet, next *string) *ec2.DescribeSubnetsOutput {
		return &ec2.DescribeSubnetsOutput{Subnets: s, NextToken: next}
	}), nil
}

// page serves items one a page; the token is the index of the next one.
func page[T, O any](items []T, token *string, out func([]T, *string) O) O {
	i := 0
	if token != nil {
		i = int((*token)[0] - '0')
	}
	if i >= len(items) {
		return out(nil, nil)
	}
	var next *string
	if i+1 < len(items) {
		next = awssdk.String(string(rune('0' + i + 1)))
	}
	return out(items[i:i+1], next)
}

func (f *fakeEC2) DescribeVpcEndpoints(_ context.Context, in *ec2.DescribeVpcEndpointsInput, _ ...func(*ec2.Options)) (*ec2.DescribeVpcEndpointsOutput, error) {
	f.record(in.Filters)
	return page(f.endpoints, in.NextToken, func(e []types.VpcEndpoint, next *string) *ec2.DescribeVpcEndpointsOutput {
		return &ec2.DescribeVpcEndpointsOutput{VpcEndpoints: e, NextToken: next}
	}), nil
}

// The VPC around the import: discovery reads all of it, read-only, and
// keeps what is not part of the import (subnets not named, the network
// interfaces in them, the VPC endpoints).
func TestDiscoverNetworkSeesWhatElseUsesTheVPC(t *testing.T) {
	other := subnet("subnet-000000000000000f1", "10.0.240.0/24", "use1-az1", "us-east-1a")
	other.Tags = []types.Tag{tag("Name", "legacy")}
	api := &fakeEC2{
		otherSubnets: []types.Subnet{other},
		vpcInterfaces: []types.NetworkInterface{
			{NetworkInterfaceId: awssdk.String("eni-in"), SubnetId: awssdk.String("subnet-0000000000000000c"),
				InterfaceType: types.NetworkInterfaceTypeInterface, Description: awssdk.String("node")},
			{NetworkInterfaceId: awssdk.String("eni-out"), SubnetId: awssdk.String("subnet-000000000000000f1"),
				InterfaceType: types.NetworkInterfaceTypeInterface, Description: awssdk.String("legacy app")},
		},
		endpoints: []types.VpcEndpoint{
			{VpcEndpointId: awssdk.String("vpce-s3"), VpcEndpointType: types.VpcEndpointTypeGateway,
				ServiceName: awssdk.String("com.amazonaws.us-east-1.s3"), RouteTableIds: []string{"rtb-private-a"}, State: types.StateAvailable},
			{VpcEndpointId: awssdk.String("vpce-gone"), VpcEndpointType: types.VpcEndpointTypeInterface, State: types.StateDeleted},
			{VpcEndpointId: awssdk.String("vpce-ecr"), VpcEndpointType: types.VpcEndpointTypeInterface,
				ServiceName: awssdk.String("com.amazonaws.us-east-1.ecr.api"), SubnetIds: []string{"subnet-0000000000000000c"},
				State: types.StateAvailable},
		},
	}
	n, err := fakeTenant(api).DiscoverNetwork(t.Context(), vpcID, platformSubnets[:4])
	if err != nil {
		t.Fatal(err)
	}
	var others []string
	for _, s := range n.OtherSubnets {
		others = append(others, s.ID)
	}
	// e is in the VPC and not named; f1 is on the second page.
	if !slices.Equal(others, []string{"subnet-0000000000000000e", "subnet-000000000000000f1"}) {
		t.Fatalf("other subnets = %v, want the VPC's subnets not named, from every page", others)
	}
	if e := n.OtherSubnets[0]; e.RouteTableID != "rtb-main" || e.Role != SubnetRoleIsolated {
		t.Errorf("other subnet = %+v, want its route table in effect", e)
	}
	if n.OtherSubnets[1].Tags["Name"] != "legacy" {
		t.Errorf("other subnet tags = %v", n.OtherSubnets[1].Tags)
	}
	if len(n.Subnets) != 4 {
		t.Errorf("subnets = %d, want the four named only", len(n.Subnets))
	}
	if len(n.NetworkInterfaces) != 1 || n.NetworkInterfaces[0].ID != "eni-out" ||
		n.NetworkInterfaces[0].SubnetID != "subnet-000000000000000f1" || n.NetworkInterfaces[0].Description != "legacy app" {
		t.Errorf("network interfaces = %+v, want only the one outside the named subnets", n.NetworkInterfaces)
	}
	if len(n.VPCEndpoints) != 2 || n.VPCEndpoints[0].ID != "vpce-ecr" || n.VPCEndpoints[1].ID != "vpce-s3" {
		t.Fatalf("endpoints = %+v, want the two not deleted, by ID", n.VPCEndpoints)
	}
	if s3 := n.VPCEndpoints[1]; s3.Type != "Gateway" || !slices.Equal(s3.RouteTableIDs, []string{"rtb-private-a"}) {
		t.Errorf("gateway endpoint = %+v", s3)
	}
	if ecr := n.VPCEndpoints[0]; !slices.Equal(ecr.SubnetIDs, []string{"subnet-0000000000000000c"}) || ecr.ServiceName == "" {
		t.Errorf("interface endpoint = %+v", ecr)
	}
	for _, f := range api.filters {
		if f != "vpc-id="+vpcID && f != "attachment.vpc-id="+vpcID && f != "group-name=default" {
			t.Errorf("call not scoped to the VPC: filter %s", f)
		}
	}
}

// A VPC whose subnets are all named has nothing outside the import, and
// no network interfaces are read (they can only be in other subnets).
func TestDiscoverNetworkAllSubnetsNamed(t *testing.T) {
	api := &fakeEC2{vpcInterfaces: []types.NetworkInterface{{NetworkInterfaceId: awssdk.String("eni-in"),
		SubnetId: awssdk.String("subnet-0000000000000000c")}}}
	n, err := fakeTenant(api).DiscoverNetwork(t.Context(), vpcID, platformSubnets)
	if err != nil {
		t.Fatal(err)
	}
	if len(n.OtherSubnets)+len(n.NetworkInterfaces)+len(n.VPCEndpoints) != 0 {
		t.Errorf("outside = %+v %+v %+v, want nothing", n.OtherSubnets, n.NetworkInterfaces, n.VPCEndpoints)
	}
	if api.vpcSubnetCalls == 0 {
		t.Error("the VPC's subnets were not listed")
	}
}
