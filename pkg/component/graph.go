package component

import (
	"slices"
	"strings"

	"github.com/yindia/cluster-vending/pkg/dag"
)

// The cluster's infrastructure as the graph names it: made by the
// cluster's own pipeline (pkg/crossplane/aws, pkg/crossplane/sequence),
// observed by the walk, never created or deleted by it. Components order
// themselves against it with requires, like against any node.
const (
	// ClusterNode is the EKS cluster: Ready once it is ACTIVE and its
	// kubeconfig answers.
	ClusterNode = "cluster"
	// SystemNodes is the cluster's default managed node group, created
	// right after the cluster, so every add-on has a node to run on.
	SystemNodes = "system-nodes"
	// PlatformPool is Karpenter's platform pool (its NodePool and
	// EC2NodeClass), which the platform's components run on. The cluster's
	// pipeline applies it once Karpenter is Ready and reports it Ready only
	// then, so a component on it says requires: [platform-pool] (until the
	// pool is a component of its own, PROP-08 step 6). Not [karpenter, ...]
	// yet: the old install path reads component edges, and would leave the
	// component out whenever Karpenter is.
	PlatformPool = "platform-pool"
)

// Infrastructure are the external nodes of every cluster.
func Infrastructure() []dag.Node {
	return []dag.Node{
		{Name: ClusterNode, External: true},
		{Name: SystemNodes, External: true, Requires: []string{ClusterNode}},
		{Name: PlatformPool, External: true, Requires: []string{SystemNodes}},
	}
}

// IsInfrastructure reports whether name is one of the cluster's
// infrastructure nodes rather than a component.
func IsInfrastructure(name string) bool {
	return slices.ContainsFunc(Infrastructure(), func(n dag.Node) bool { return n.Name == name })
}

// SplitRequires is a definition's spec.requires as the components it
// requires and the infrastructure nodes it requires, each in the order
// given. Everything that orders or enables components reads the first;
// only the graph reads both.
func SplitRequires(requires []string) (components, infrastructure []string) {
	for _, r := range requires {
		if IsInfrastructure(r) {
			infrastructure = append(infrastructure, r)
		} else {
			components = append(components, r)
		}
	}
	return components, infrastructure
}

// cloudResourcesSuffix ends the graph name of a definition's cloud
// resources. A definition name is a DNS subdomain, which has no "/", so it
// never takes such a name.
const cloudResourcesSuffix = "/cloud-resources"

// CloudResourcesNode is the graph node of the cloud resources a definition
// asks for (spec.cloudResources: its IAM role), a crossplane node that the
// definition's own node requires. It requires the cluster only (an IRSA
// role trusts its OIDC provider, a pod identity association names it), not
// what the definition's charts wait for: a role is made while the charts
// still wait for their nodes, as before the graph. Its name is the graph's only: the objects are named and
// labelled for the definition.
func CloudResourcesNode(definition string) string { return definition + cloudResourcesSuffix }

// CloudResourcesOwner is the definition whose cloud resources node name
// is, and whether it is such a node.
func CloudResourcesOwner(name string) (string, bool) {
	return strings.CutSuffix(name, cloudResourcesSuffix)
}

// Graph is defs as a dag.Graph, with the external nodes given (usually
// Infrastructure()): each definition requires what it names, and a bundle
// requires its members (it is Ready once they are). The caller passes every
// definition the cluster has or still has installed, so one being removed
// keeps its edges until its uninstall is done.
func Graph(defs []Definition, external ...dag.Node) (*dag.Graph, error) {
	nodes := make([]dag.Node, 0, len(defs)+len(external))
	nodes = append(nodes, external...)
	for _, d := range defs {
		requires := slices.Concat(d.Requires, d.RequiresInfrastructure, d.Includes)
		if d.CloudResources.IAMRole != nil && !d.IsBundle() {
			cloud := CloudResourcesNode(d.Name)
			nodes = append(nodes, dag.Node{Name: cloud, Requires: []string{ClusterNode}})
			requires = append(requires, cloud)
		}
		nodes = append(nodes, dag.Node{Name: d.Name, Requires: requires, Bundle: d.IsBundle()})
	}
	return dag.Build(nodes)
}
