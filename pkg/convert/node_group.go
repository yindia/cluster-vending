package convert

import (
	cloudv1alpha1 "github.com/yindia/cluster-vending/api/v1alpha1"
	cloudv1 "github.com/yindia/cluster-vending/pkg/gen/go/cloud/v1"
)

const prefixNodeGroupPhase = "NODE_GROUP_PHASE_"

// nodeGroupStatuses are the contract's node group statuses as the kind
// lists them; nil for none.
func nodeGroupStatuses(in []*cloudv1.NodeGroupStatus) []cloudv1alpha1.NodeGroupStatus {
	if len(in) == 0 {
		return nil
	}
	out := make([]cloudv1alpha1.NodeGroupStatus, 0, len(in))
	for _, g := range in {
		out = append(out, cloudv1alpha1.NodeGroupStatus{
			Name: g.GetName(), PlatformManaged: g.GetPlatformManaged(),
			Phase:   cloudv1alpha1.NodeGroupPhase(camel(g.GetPhase(), prefixNodeGroupPhase)),
			Message: g.GetMessage(), Nodes: g.GetNodes(), NodesNotice: g.GetNodesNotice(),
		})
	}
	return out
}
