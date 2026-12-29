package backend

import (
	"context"
	"errors"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	contract "github.com/yindia/cluster-vending/pkg/component/backend"
	crossplaneaws "github.com/yindia/cluster-vending/pkg/crossplane/aws"
	"github.com/yindia/cluster-vending/pkg/crossplane/managed"
	"github.com/yindia/cluster-vending/pkg/dag"
	"github.com/yindia/cluster-vending/pkg/helmrel"
	"github.com/yindia/cluster-vending/pkg/kube"
)

const desired = "d1"

// release is a Release object of chart "web" as provider-helm reports it,
// changed by edits.
func release(edits ...func(u *unstructured.Unstructured)) *unstructured.Unstructured {
	u := emptyRelease(worldNS, "prod-web")
	u.SetGeneration(1)
	u.SetAnnotations(map[string]string{crossplaneaws.ExternalNameAnnotation: "web", helmrel.DigestAnnotation: desired})
	u.Object["spec"] = map[string]any{"forProvider": map[string]any{"namespace": "web", "waitTimeout": "5m0s"}}
	deployed(u, 1)
	for _, e := range edits {
		e(u)
	}
	return u
}

func digest(d string) func(*unstructured.Unstructured) {
	return func(u *unstructured.Unstructured) {
		a := u.GetAnnotations()
		a[helmrel.DigestAnnotation] = d
		u.SetAnnotations(a)
	}
}

func annotate(k, v string) func(*unstructured.Unstructured) {
	return func(u *unstructured.Unstructured) {
		a := u.GetAnnotations()
		a[k] = v
		u.SetAnnotations(a)
	}
}

func state(s string) func(*unstructured.Unstructured) {
	return func(u *unstructured.Unstructured) {
		must2(unstructured.SetNestedField(u.Object, s, "status", "atProvider", "state"))
	}
}

// failing is a Synced False with message after failures attempts; Helm
// reports the release failed, so it is not Ready.
func failing(message string, failures int64) func(*unstructured.Unstructured) {
	return func(u *unstructured.Unstructured) {
		must2(unstructured.SetNestedField(u.Object, failures, "status", "failed"))
		must2(unstructured.SetNestedField(u.Object, "failed", "status", "atProvider", "state"))
		must2(unstructured.SetNestedSlice(u.Object, []any{
			map[string]any{"type": "Ready", "status": "False"},
			map[string]any{"type": "Synced", "status": "False", "message": message},
		}, "status", "conditions"))
	}
}

func must2(err error) {
	if err != nil {
		panic(err)
	}
}

// What the Release object alone says.
func TestHelmStatus(t *testing.T) {
	deleting := func(u *unstructured.Unstructured) { u.SetDeletionTimestamp(&metav1.Time{Time: time.Now()}) }
	behind := func(u *unstructured.Unstructured) { u.SetGeneration(2) }
	paused := annotate(managed.PausedAnnotation, "true")
	for name, tc := range map[string]struct {
		u    *unstructured.Unstructured
		want dag.State
		done bool
	}{
		"deployed: the workloads are left":            {release(), dag.Ready, false},
		"being deleted":                               {release(deleting), dag.Progressing, true},
		"deployed with another digest":                {release(digest("d0")), dag.OutOfDate, true},
		"failing with another digest":                 {release(digest("d0"), failing("hook failed", 1)), dag.OutOfDate, true},
		"mid-install with another digest":             {release(digest("d0"), state("pending-install")), dag.Progressing, true},
		"provider-helm has not acted on the new spec": {release(behind), dag.Progressing, true},
		"a release error Helm gave up on": {release(failing("hook post-install failed", crossplaneaws.HelmRollbackLimit)),
			dag.Failed, true},
		"a release error Helm still retries": {release(failing("hook post-install failed", 1)), dag.Progressing, true},
		"a chart that does not come":         {release(failing("failed to pull chart", 9)), dag.Progressing, true},
		"an unreachable workload cluster":    {release(failing("dial tcp: connection refused", 9)), dag.Progressing, true},
		"a paused release is not failed":     {release(paused, failing("hook failed", 9)), dag.Progressing, true},
		"deployed and paused":                {release(paused), dag.Ready, false},
		"not deployed yet":                   {release(state("pending-install")), dag.Progressing, true},
	} {
		t.Run(name, func(t *testing.T) {
			s, done := helmStatus(viewOf(tc.u), desired)
			if !done {
				s.State = dag.Ready
			}
			if s.State != tc.want || done != tc.done {
				t.Errorf("helmStatus = %+v, done %v; want %s, done %v", s, done, tc.want, tc.done)
			}
			if done && s.State != dag.Ready && s.Reason == "" {
				t.Error("no reason given")
			}
		})
	}
}

func deployment(available int32, release string) *appsv1.Deployment {
	d := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: "web", Name: "web", Generation: 1,
		Annotations: map[string]string{helmrel.ReleaseNameAnnotation: release, helmrel.ReleaseNamespaceAnnotation: "web"}}}
	d.Spec.Replicas = ptr.To(int32(2))
	d.Status = appsv1.DeploymentStatus{ObservedGeneration: 1, UpdatedReplicas: 2, AvailableReplicas: available}
	return d
}

// What the workloads add, with the install timeout run from the rollout
// mark the platform keeps.
func TestReleaseStatusJudgesTheWorkloads(t *testing.T) {
	scheme, err := kube.Scheme()
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	since := func(d time.Duration) string {
		return helmrel.RolloutMark{Digest: desired, Revision: 1, Since: at.Add(-d)}.String()
	}
	done := helmrel.RolloutMark{Digest: desired, Revision: 1, Done: true}.String()
	broken := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
		List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
			return errors.New("connection refused")
		}}).Build()
	workloads := func(objs ...client.Object) client.Reader {
		return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
	}
	for name, tc := range map[string]struct {
		u    *unstructured.Unstructured
		c    client.Reader
		want dag.State
	}{
		"no workload client: deployed is Ready":   {release(), nil, dag.Ready},
		"available":                               {release(), workloads(deployment(2, "web")), dag.Ready},
		"a chart without workloads":               {release(), workloads(deployment(0, "other")), dag.Ready},
		"rolling out":                             {release(), workloads(deployment(1, "web")), dag.Progressing},
		"rolling out within the install timeout":  {release(annotate(helmrel.RolloutAnnotation, since(time.Minute))), workloads(deployment(1, "web")), dag.Progressing},
		"past the install timeout":                {release(annotate(helmrel.RolloutAnnotation, since(6*time.Minute))), workloads(deployment(1, "web")), dag.Failed},
		"a mark of another revision runs nothing": {release(annotate(helmrel.RolloutAnnotation, helmrel.RolloutMark{Digest: desired, Revision: 7, Since: at.Add(-time.Hour)}.String())), workloads(deployment(1, "web")), dag.Progressing},
		"workloads that cannot be read":           {release(), broken, dag.Progressing},
		"a rollout recorded done is not read":     {release(annotate(helmrel.RolloutAnnotation, done)), broken, dag.Ready},
	} {
		t.Run(name, func(t *testing.T) {
			h := &Helm{now: func() time.Time { return at }}
			reader := &workloadReader{c: tc.c, byNamespace: map[string]namespaceWorkloads{}}
			s := h.releaseStatus(t.Context(), viewOf(tc.u), desired, reader)
			if s.State != tc.want {
				t.Errorf("releaseStatus = %+v, want %s", s, tc.want)
			}
		})
	}
}

// Status reads the workloads through the target's workload client.
func TestStatusUsesTheWorkloadClient(t *testing.T) {
	w, h := newEnv(t)
	c := helmComponent("web")
	c.Namespace = "web"
	must(t, h.Create(t.Context(), reachable, c))
	must(t, w.Settle(t.Context()))
	scheme, err := kube.Scheme()
	if err != nil {
		t.Fatal(err)
	}
	target := reachable
	target.Workload = fake.NewClientBuilder().WithScheme(scheme).WithObjects(deployment(1, "web")).Build()
	s, err := h.Status(t.Context(), target, c)
	if err != nil || s.State != dag.Progressing || s.Reason != "deployment/web: 1/2 available" {
		t.Errorf("Status = %+v (%v), want Progressing on the deployment", s, err)
	}
}

// Errors that do not count are Transient; others count.
func TestClassify(t *testing.T) {
	for msg, transient := range map[string]bool{
		"dial tcp: i/o timeout":                    true,
		"failed to pull chart":                     true,
		"admission webhook denied the request: no": false,
	} {
		if got := classify(errors.New(msg)); got == nil || contract.IsTransient(got) != transient {
			t.Errorf("classify(%q) transient = %v, want %v", msg, contract.IsTransient(got), transient)
		}
	}
	if classify(nil) != nil {
		t.Error("classify(nil) is an error")
	}
}
