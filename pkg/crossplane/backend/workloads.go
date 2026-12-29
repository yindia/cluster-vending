package backend

import (
	"context"
	"fmt"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/yindia/cluster-vending/pkg/helmrel"
)

// The bounds of one list of a workload kind in a namespace, as the
// reconciler's: a namespace with more is not read (its charts stay
// Progressing, and say why).
const (
	workloadPageSize = 250
	maxWorkloadPages = 4
)

// workloadReader reads a workload cluster's Deployments, StatefulSets and
// DaemonSets for one Status call, each namespace once. A nil client reads
// nothing.
type workloadReader struct {
	c           client.Reader
	byNamespace map[string]namespaceWorkloads
}

type namespaceWorkloads struct {
	w   helmrel.Workloads
	err error
}

// unavailable is helmrel.Unavailable for release in namespace.
func (r *workloadReader) unavailable(ctx context.Context, namespace, release string) (string, error) {
	got, ok := r.byNamespace[namespace]
	if !ok {
		got.w, got.err = readWorkloads(ctx, r.c, namespace)
		r.byNamespace[namespace] = got
	}
	if got.err != nil {
		return "", got.err
	}
	return helmrel.Unavailable(got.w, release, namespace), nil
}

// workloadOf is the workload a helmrel.Unavailable problem names, as a
// stable name ("deployment/x").
func workloadOf(problem string) string {
	what, _, _ := strings.Cut(problem, ": ")
	return what
}

func readWorkloads(ctx context.Context, c client.Reader, namespace string) (helmrel.Workloads, error) {
	var out helmrel.Workloads
	deployments := &appsv1.DeploymentList{}
	if err := listPaged(ctx, c, namespace, deployments, func() { out.Deployments = append(out.Deployments, deployments.Items...) }); err != nil {
		return out, fmt.Errorf("list deployments: %w", err)
	}
	statefulSets := &appsv1.StatefulSetList{}
	if err := listPaged(ctx, c, namespace, statefulSets, func() { out.StatefulSets = append(out.StatefulSets, statefulSets.Items...) }); err != nil {
		return out, fmt.Errorf("list statefulsets: %w", err)
	}
	daemonSets := &appsv1.DaemonSetList{}
	if err := listPaged(ctx, c, namespace, daemonSets, func() { out.DaemonSets = append(out.DaemonSets, daemonSets.Items...) }); err != nil {
		return out, fmt.Errorf("list daemonsets: %w", err)
	}
	return out, nil
}

// listPaged lists a kind in namespace, workloadPageSize at a time, calling
// collect after each page; more than maxWorkloadPages pages is an error.
func listPaged(ctx context.Context, c client.Reader, namespace string, list client.ObjectList, collect func()) error {
	token := ""
	for range maxWorkloadPages {
		opts := []client.ListOption{client.InNamespace(namespace), client.Limit(workloadPageSize)}
		if token != "" {
			opts = append(opts, client.Continue(token))
		}
		if err := c.List(ctx, list, opts...); err != nil {
			return err
		}
		collect()
		if token = list.GetContinue(); token == "" {
			return nil
		}
	}
	return fmt.Errorf("more than %d in namespace %s", workloadPageSize*maxWorkloadPages, namespace)
}
