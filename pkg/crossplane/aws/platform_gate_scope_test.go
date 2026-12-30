package aws_test

import (
	"context"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	crossplaneaws "github.com/yindia/cluster-vending/pkg/crossplane/aws"
	"github.com/yindia/cluster-vending/pkg/crossplane/sequence"
)

// The Helm gate governs Helm Release objects only: whatever it answers, a
// component's IAM objects (role, policy, attachments, pod identity) carry
// no gate, so an unsettled Release of the cluster never holds them back.
func TestTheReleaseGateIsOnlyOnHelmReleases(t *testing.T) {
	plan := platformPlan()
	plan.ReleaseGate = func(context.Context, *unstructured.Unstructured) sequence.Decision {
		return sequence.Decision{Hold: "Helm release other to settle"}
	}

	set := crossplaneaws.PlatformSet(plan)

	releases, others := 0, 0
	for _, item := range set {
		isRelease := item.Object.GetObjectKind().GroupVersionKind().Kind == crossplaneaws.HelmReleaseGVK.Kind
		if isRelease {
			releases++
			if item.Gate == nil {
				t.Errorf("Release %s has no gate", item.Object.GetName())
			}
			continue
		}
		others++
		if item.Gate != nil {
			t.Errorf("%T %s is gated by the Helm gate", item.Object, item.Object.GetName())
		}
	}
	if releases == 0 || others == 0 {
		t.Fatalf("the plan has %d Releases and %d other objects", releases, others)
	}
}

// The IAMGate (the component walk writes the IAM: PROP-08 step 4d-2a) is
// the Gate of every object of a component's IAM set, its Usages included,
// and of nothing else; without one the IAM is ungated, as before.
func TestTheIAMGateIsOnlyOnComponentIAM(t *testing.T) {
	plan := platformPlan()
	var asked []string
	plan.IAMGate = func(_ context.Context, obj client.Object) sequence.Decision {
		asked = append(asked, obj.GetName())
		return sequence.Decision{Skip: true}
	}

	set := crossplaneaws.PlatformSet(plan)

	iam := map[string]bool{}
	for _, c := range plan.Components {
		if c.IAM != nil {
			for _, obj := range crossplaneaws.ComponentIAMSet(*c.IAM).Objects() {
				iam[obj.GetName()] = true
			}
		}
	}
	if len(iam) == 0 {
		t.Fatal("the plan has no component IAM")
	}
	for _, item := range set {
		isRelease := item.Object.GetObjectKind().GroupVersionKind().Kind == crossplaneaws.HelmReleaseGVK.Kind
		switch name := item.Object.GetName(); {
		case iam[name]:
			if item.Gate == nil {
				t.Errorf("IAM %T %s has no gate", item.Object, name)
			} else if d := item.Gate(t.Context(), item.Object); !d.Skip {
				t.Errorf("IAM %s: the IAMGate's decision was not used: %+v", name, d)
			}
		case !isRelease && item.Gate != nil:
			t.Errorf("%T %s is gated", item.Object, name)
		}
	}
	if len(asked) != len(iam) {
		t.Errorf("asked about %d IAM objects, the plan has %d", len(asked), len(iam))
	}
	for _, item := range crossplaneaws.PlatformSet(platformPlan()) {
		if iam[item.Object.GetName()] && item.Gate != nil {
			t.Error("without an IAMGate the IAM is gated")
		}
	}
}
