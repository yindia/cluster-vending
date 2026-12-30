package network

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"

	"connectrpc.com/connect/v2"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	awscloud "github.com/yindia/cluster-vending/pkg/cloud/aws"
	crossplaneaws "github.com/yindia/cluster-vending/pkg/crossplane/aws"
	cloudv1 "github.com/yindia/cluster-vending/pkg/gen/go/cloud/v1"
	"github.com/yindia/cluster-vending/pkg/reconcile"
)

// deletedByExternalName records, for every object deleted from the
// management cluster, its management policies at that moment, by
// "<Kind>/<external name>".
type deletedByExternalName struct {
	mu       sync.Mutex
	policies map[string][]string
}

func (d *deletedByExternalName) funcs() interceptor.Funcs {
	return interceptor.Funcs{Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
		live := &unstructured.Unstructured{}
		if gvks, _, err := c.Scheme().ObjectKinds(obj); err == nil && len(gvks) > 0 {
			live.SetGroupVersionKind(gvks[0])
		}
		if err := c.Get(ctx, client.ObjectKeyFromObject(obj), live); err == nil {
			p, _, _ := unstructured.NestedStringSlice(live.Object, "spec", "managementPolicies")
			d.mu.Lock()
			d.policies[live.GetKind()+"/"+live.GetAnnotations()[crossplaneaws.ExternalNameAnnotation]] = p
			d.mu.Unlock()
		}
		return c.Delete(ctx, obj, opts...)
	}}
}

// sharedVPC is existingVPC with a subnet the import does not name, on the
// private route table of zone a: that table, the NAT gateway it routes to
// (with its Elastic IP and the public subnet it is in, with that subnet's
// association, route table and route to the internet gateway) and the VPC
// with its internet gateway are used outside the import.
func sharedVPC() *awscloud.Network {
	d := existingVPC()
	d.OtherSubnets = []awscloud.Subnet{{ID: "subnet-legacy", CIDRBlock: "10.1.200.0/24", ZoneID: "use1-az1", RouteTableID: "rtb-a"}}
	for i := range d.RouteTables {
		if d.RouteTables[i].ID == "rtb-a" {
			d.RouteTables[i].Associations = append(d.RouteTables[i].Associations,
				awscloud.RouteTableAssociation{ID: "rtbassoc-legacy", SubnetID: "subnet-legacy"})
		}
	}
	return d
}

// Deleting a taken-over network whose NAT gateway and route table a subnet
// outside the import uses finishes: the platform's objects go, the cloud
// resources only the import used are deleted, and the ones used outside
// it are left in place, as the plan said, and the deletion says so.
func TestDeleteTakenOverNetworkKeepsWhatOthersUse(t *testing.T) {
	d := &deletedByExternalName{policies: map[string][]string{}}
	f := newFixture(t, d.funcs())
	events := &reconcile.RecordedEvents{}
	f.svc.deps.Events = events
	f.svc.deps.AWSDiscovery = fakeDiscoverer{network: sharedVPC()}
	n := f.takenOver(t)

	lines := planLines(n)
	if l := lines["VPC/vpc-1"]; !strings.Contains(l.GetDetail(), "kept on delete: used by subnet-legacy, outside the import") {
		t.Errorf("VPC line = %v, want it kept on delete", l)
	}
	if l := lines["NATGateway/nat-a"]; !strings.Contains(l.GetDetail(), "routed to by rtb-a of subnet-legacy") {
		t.Errorf("NAT line = %v, want it kept on delete", l)
	}
	if l := lines["NATGateway/nat-b"]; l.GetDetail() != "" {
		t.Errorf("NAT line of zone b = %v, want nothing kept", l)
	}

	if _, err := f.svc.DeleteNetwork(t.Context(), &cloudv1.DeleteNetworkRequest{TenantId: tenant, NetworkId: n.GetId()}); err != nil {
		t.Fatalf("DeleteNetwork: %v", err)
	}
	for i := 0; ; i++ {
		_, err := f.svc.GetNetwork(t.Context(), &cloudv1.GetNetworkRequest{TenantId: tenant, NetworkId: n.GetId()})
		if connect.CodeOf(err) == connect.CodeNotFound {
			break
		}
		if err != nil || i > 12 {
			t.Fatalf("the deletion does not finish (pass %d): %v", i, err)
		}
		f.reconcile(t, n.GetId())
	}

	kept := []string{"VPC/vpc-1", "InternetGateway/igw-1", "RouteTable/rtb-a", "NATGateway/nat-a", "EIP/eipalloc-a",
		"Subnet/subnet-pa", "RouteTableAssociation/rtbassoc-pa", "Route/" + crossplaneaws.RouteExternalName("rtb-a", "0.0.0.0/0"),
		// The kept NAT gateway's subnet keeps its route table and its route
		// to the internet gateway: its egress goes on.
		"RouteTable/rtb-pub", "Route/" + crossplaneaws.RouteExternalName("rtb-pub", "0.0.0.0/0")}
	deleted := []string{"Subnet/subnet-pb", "Subnet/subnet-xa", "Subnet/subnet-xb", "RouteTable/rtb-b",
		"NATGateway/nat-b", "EIP/eipalloc-b", "RouteTableAssociation/rtbassoc-xa", "RouteTableAssociation/rtbassoc-pb"}
	for _, k := range kept {
		p, ok := d.policies[k]
		if !ok || slices.Contains(p, "Delete") || slices.Contains(p, "*") {
			t.Errorf("%s deleted with policies %v (seen %t), want it left in the cloud", k, p, ok)
		}
	}
	for _, k := range deleted {
		if p := d.policies[k]; !slices.Equal(p, []string{"*"}) {
			t.Errorf("%s deleted with policies %v, want it deleted in the cloud", k, p)
		}
	}

	var deleting, gone string
	for _, e := range events.All() {
		switch e.Reason {
		case reconcile.ReasonDeleting:
			deleting = e.Message
		case reconcile.ReasonDeleted:
			gone = e.Message
		}
	}
	for _, msg := range []string{deleting, gone} {
		if !strings.Contains(msg, "left in place") || !strings.Contains(msg, "VPC vpc-1") || !strings.Contains(msg, "NATGateway nat-a") ||
			strings.Contains(msg, "nat-b") {
			t.Errorf("event %q does not say what was left in place", msg)
		}
	}
}

// A taken-over network that only the import used leaves nothing in
// place, and its deletion says nothing about it.
func TestDeleteTakenOverNetworkOnlyTheImportUses(t *testing.T) {
	f := newFixture(t)
	events := &reconcile.RecordedEvents{}
	f.svc.deps.Events = events
	f.svc.deps.AWSDiscovery = fakeDiscoverer{network: existingVPC()}
	n := f.takenOver(t)
	if _, err := f.svc.DeleteNetwork(t.Context(), &cloudv1.DeleteNetworkRequest{TenantId: tenant, NetworkId: n.GetId()}); err != nil {
		t.Fatalf("DeleteNetwork: %v", err)
	}
	for range 12 {
		f.reconcile(t, n.GetId())
	}
	for _, e := range events.All() {
		if strings.Contains(e.Message, "left in place") {
			t.Errorf("event %s %q", e.Reason, e.Message)
		}
	}
}
