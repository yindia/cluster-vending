package component

import "github.com/yindia/cluster-vending/pkg/dag"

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
)

// Infrastructure are the external nodes of every cluster.
func Infrastructure() []dag.Node {
	return []dag.Node{
		{Name: ClusterNode, External: true},
		{Name: SystemNodes, External: true, Requires: []string{ClusterNode}},
	}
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
		requires := append(append([]string{}, d.Requires...), d.Includes...)
		nodes = append(nodes, dag.Node{Name: d.Name, Requires: requires, Bundle: d.IsBundle()})
	}
	return dag.Build(nodes)
}
