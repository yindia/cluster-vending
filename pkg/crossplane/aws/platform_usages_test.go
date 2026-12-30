package aws_test

import (
	"context"
	"maps"
	"reflect"
	"slices"
	"testing"

	protectionv1beta1 "github.com/crossplane/crossplane/apis/v2/protection/v1beta1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	crossplaneaws "github.com/yindia/cluster-vending/pkg/crossplane/aws"
	"github.com/yindia/cluster-vending/pkg/crossplane/sequence"
)

// releaseUsages are the Usages of the set whose user is a Helm Release,
// by name.
func releaseUsages(set sequence.Set) map[string]*protectionv1beta1.Usage {
	out := map[string]*protectionv1beta1.Usage{}
	for _, item := range set {
		if u, ok := item.Object.(*protectionv1beta1.Usage); ok && u.Spec.By != nil && u.Spec.By.Kind == crossplaneaws.HelmReleaseGVK.Kind {
			out[u.Name] = u
		}
	}
	return out
}

// ComponentUsages are, together, exactly the set's Usages between Releases
// and of a component's attachments (same names, labels and specs), each
// with its user among the component's own Releases; the walk's engines
// write them (PROP-08 step 4d-2b). The lower sequences' Usages are there
// too, as the set has them.
func TestComponentUsagesAreTheSetsUsagesByTheirUser(t *testing.T) {
	for name, plan := range map[string]crossplaneaws.PlatformPlan{
		"requires": platformPlan(),
		"sequence": func() crossplaneaws.PlatformPlan {
			p := platformPlan()
			p.Components[0].Sequence = 0
			for i := 1; i < len(p.Components); i++ {
				p.Components[i].Sequence = 100
			}
			return p
		}(),
		"ordered by requires": func() crossplaneaws.PlatformPlan { p := platformPlan(); p.OrderByRequires = true; return p }(),
	} {
		t.Run(name, func(t *testing.T) {
			want := releaseUsages(crossplaneaws.PlatformSet(plan))
			got := map[string]*protectionv1beta1.Usage{}
			for _, c := range plan.Components {
				own := plan.ReleaseObjectNames(c)
				for _, u := range plan.ComponentUsages(c) {
					if !slices.Contains(own, u.Spec.By.ResourceRef.Name) {
						t.Errorf("%s: Usage %s is used by %s, not one of its Releases", c.Name, u.Name, u.Spec.By.ResourceRef.Name)
					}
					if _, dup := got[u.Name]; dup {
						t.Errorf("Usage %s is two components'", u.Name)
					}
					got[u.Name] = u
				}
			}
			if !slices.Equal(slices.Sorted(maps.Keys(got)), slices.Sorted(maps.Keys(want))) {
				t.Fatalf("component Usages %v, the set's %v", slices.Sorted(maps.Keys(got)), slices.Sorted(maps.Keys(want)))
			}
			for n, u := range want {
				if !reflect.DeepEqual(u.Spec, got[n].Spec) || !reflect.DeepEqual(u.Labels, got[n].Labels) || u.Namespace != got[n].Namespace {
					t.Errorf("Usage %s differs:\n%+v\n%+v", n, u, got[n])
				}
			}
			if len(want) == 0 {
				t.Fatal("the plan has no Usages between Releases")
			}
		})
	}
}

// The UsageGate is the Gate of the set's Usages used by Releases, and of
// nothing else; without one they are ungated, as before.
func TestTheUsageGateIsOnlyOnReleaseUsages(t *testing.T) {
	plan := platformPlan()
	var asked []string
	plan.UsageGate = func(_ context.Context, obj client.Object) sequence.Decision {
		asked = append(asked, obj.GetName())
		return sequence.Decision{Skip: true}
	}

	set := crossplaneaws.PlatformSet(plan)

	usages := releaseUsages(set)
	for _, item := range set {
		_, gated := usages[item.Object.GetName()]
		_, isUsage := item.Object.(*protectionv1beta1.Usage)
		switch {
		case gated && isUsage:
			if item.Gate == nil {
				t.Errorf("Usage %s has no gate", item.Object.GetName())
			} else if d := item.Gate(t.Context(), item.Object); !d.Skip {
				t.Errorf("Usage %s: the UsageGate's decision was not used: %+v", item.Object.GetName(), d)
			}
		case isUsage && item.Gate != nil:
			t.Errorf("Usage %s (not used by a Release) is gated", item.Object.GetName())
		}
	}
	if len(asked) != len(usages) {
		t.Errorf("asked about %d Usages, the set has %d used by Releases", len(asked), len(usages))
	}
	for _, item := range crossplaneaws.PlatformSet(platformPlan()) {
		if _, ok := item.Object.(*protectionv1beta1.Usage); ok && item.Gate != nil {
			t.Errorf("without gates Usage %s is gated", item.Object.GetName())
		}
	}
}
