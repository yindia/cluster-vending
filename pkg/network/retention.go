package network

import (
	"fmt"
	"slices"
	"strings"

	awscloud "github.com/yindia/cluster-vending/pkg/cloud/aws"
)

// maxUsersNamed is how many users outside the import a reason names
// before "and N more".
const maxUsersNamed = 3

// keptOnDelete is the prefix of the plan line detail of a resource the
// network's deletion leaves in the cloud.
const keptOnDelete = "kept on delete"

// outsideUse is what something outside the import uses, by cloud ID, with
// why: the resources a takeover owns without Delete (Kept). Only the
// subnets the import names are inside it; every other subnet of the VPC,
// its network interfaces and all VPC endpoints are outside.
//
// It is decided when the import is planned, from what discovery saw of
// the whole VPC, and kept with the plan: the takeover applies the plan
// that was reviewed. Usage that goes away later leaves the resource kept
// (deleting the network leaves it, as the plan said); usage that appears
// after the import is not seen (import the VPC again to plan anew).
type outsideUse struct {
	vpc         string
	routeTables map[string]string
	nats        map[string]string
	subnets     map[string]string
	acls        map[string]string
}

// outsideUses classifies what d's resources are used by outside the
// import:
//
//   - a route table, by a subnet outside whose route table it is (its
//     explicit association, or the main table it falls back to) or by a
//     gateway endpoint;
//   - a NAT gateway, when it is in a subnet outside, or a route table a
//     subnet outside uses routes to it;
//   - an imported subnet, when a kept NAT gateway or an interface endpoint
//     is in it (it cannot be deleted under them), with its route table
//     association and its route table (and the table's routes);
//   - a custom network ACL, when a subnet outside or a kept subnet is
//     associated with it (deleting it re-associates them);
//   - the VPC and its internet gateway, whenever the VPC has subnets,
//     network interfaces or endpoints outside the import.
func outsideUses(d *awscloud.Network) outsideUse {
	u := outsideUse{routeTables: map[string]string{}, nats: map[string]string{}, subnets: map[string]string{}, acls: map[string]string{}}
	named := map[string]bool{}
	for _, s := range d.Subnets {
		named[s.ID] = true
	}
	tableUsers := map[string][]string{} // route table -> subnets outside on it
	var users []string
	for _, s := range d.OtherSubnets {
		if named[s.ID] {
			continue
		}
		users = append(users, s.ID)
		if s.RouteTableID != "" {
			tableUsers[s.RouteTableID] = append(tableUsers[s.RouteTableID], s.ID)
		}
	}
	for _, e := range d.VPCEndpoints {
		users = append(users, e.ID)
	}
	for _, n := range d.NetworkInterfaces {
		if !named[n.SubnetID] {
			users = append(users, n.ID)
		}
	}
	if len(users) > 0 {
		u.vpc = usedBy(users)
	}
	for _, rt := range d.RouteTables {
		by := slices.Clone(tableUsers[rt.ID])
		for _, e := range d.VPCEndpoints {
			if slices.Contains(e.RouteTableIDs, rt.ID) {
				by = append(by, e.ID)
			}
		}
		if len(by) > 0 {
			u.routeTables[rt.ID] = usedBy(by)
		}
	}
	u.classifyNATs(d, named, tableUsers)
	// Order matters: subnets after NAT gateways (a kept NAT keeps its
	// subnet), then the route tables of kept subnets, then network ACLs
	// (which see every kept subnet).
	for _, s := range d.Subnets {
		u.classifySubnet(d, s.ID)
	}
	for _, s := range d.Subnets {
		// A kept subnet keeps the route table in effect for it (its own, or
		// the main one it falls back to), with its routes: a kept NAT
		// gateway in it still reaches the internet gateway, and the table
		// is not deleted under the kept association.
		if u.subnets[s.ID] != "" && s.RouteTableID != "" && u.routeTables[s.RouteTableID] == "" {
			u.routeTables[s.RouteTableID] = "associated with " + s.ID + ", " + keptOnDelete
		}
	}
	for _, a := range d.NetworkACLs {
		if a.Default {
			continue
		}
		u.classifyACL(a, named)
	}
	return u
}

func (u outsideUse) classifyNATs(d *awscloud.Network, named map[string]bool, tableUsers map[string][]string) {
	for _, g := range d.NATGateways {
		if !named[g.SubnetID] {
			u.nats[g.ID] = "in " + g.SubnetID + ", outside the import"
			continue
		}
		for _, rt := range d.RouteTables {
			by := tableUsers[rt.ID]
			if len(by) == 0 || !slices.ContainsFunc(rt.Routes, func(r awscloud.Route) bool { return r.NATGatewayID == g.ID }) {
				continue
			}
			u.nats[g.ID] = fmt.Sprintf("routed to by %s of %s", rt.ID, strings.TrimPrefix(usedBy(by), "used by "))
			break
		}
	}
}

func (u outsideUse) classifySubnet(d *awscloud.Network, id string) {
	for _, g := range d.NATGateways {
		if g.SubnetID == id && u.nats[g.ID] != "" {
			u.subnets[id] = g.ID + " is in it, " + keptOnDelete
			return
		}
	}
	for _, e := range d.VPCEndpoints {
		if slices.Contains(e.SubnetIDs, id) {
			u.subnets[id] = e.ID + " is in it, outside the import"
			return
		}
	}
}

func (u outsideUse) classifyACL(a awscloud.NetworkACL, named map[string]bool) {
	for _, id := range a.SubnetIDs {
		if !named[id] {
			u.acls[a.ID] = "associated with " + id + ", outside the import"
			return
		}
	}
	for _, id := range a.SubnetIDs {
		if u.subnets[id] != "" {
			u.acls[a.ID] = "associated with " + id + ", " + keptOnDelete
			return
		}
	}
}

// usedBy is "used by a, b, c and N more, outside the import".
func usedBy(ids []string) string {
	named := ids[:min(maxUsersNamed, len(ids))]
	s := "used by " + strings.Join(named, ", ")
	if more := len(ids) - len(named); more > 0 {
		s += fmt.Sprintf(" and %d more", more)
	}
	return s + ", outside the import"
}

// withKept is a plan line's detail with why the resource is kept on
// delete; detail as it is when why is empty.
func withKept(detail, why string) string {
	if why == "" {
		return detail
	}
	if detail != "" {
		detail += "; "
	}
	return detail + keptOnDelete + ": " + why
}

// keptWith is the detail of a line that goes with a kept resource (a
// route of a kept table, the Elastic IP of a kept NAT gateway); detail
// as it is when the resource is not kept.
func keptWith(detail, id string, isKept bool) string {
	if !isKept {
		return detail
	}
	if detail != "" {
		detail += "; "
	}
	return detail + keptOnDelete + " with " + id
}
