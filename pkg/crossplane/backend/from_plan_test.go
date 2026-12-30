package backend

import (
	"reflect"
	"strings"
	"testing"
	"time"

	crossplaneaws "github.com/yindia/cluster-vending/pkg/crossplane/aws"
)

// FromPlan is render's inverse: the component of each plan the reconciler
// makes today is the one that renders the same Releases.
func TestFromPlanIsRendersInverse(t *testing.T) {
	for name, tc := range goldenCases() {
		t.Run(name, func(t *testing.T) {
			got, err := FromPlan(tc.plan)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, tc.c) {
				t.Errorf("FromPlan =\n%+v\nwant\n%+v", got, tc.c)
			}
			r, err := render(reachable, got)
			if err != nil {
				t.Fatal(err)
			}
			want := today(tc.plan)
			if len(r.objects) != len(want) {
				t.Fatalf("%d Releases, today %d", len(r.objects), len(want))
			}
			for i := range want {
				if g, w := normal(t, r.objects[i]), normal(t, want[i]); g != w {
					t.Errorf("Release %d:\n%s\ntoday\n%s", i, g, w)
				}
			}
		})
	}
}

// A plan the contract cannot carry is refused, never rendered differently.
func TestFromPlanRefusesWhatTheContractCannotCarry(t *testing.T) {
	base := func() crossplaneaws.PlatformComponentPlan { return goldenCases()["crds, options and a companion"].plan }
	cases := map[string]struct {
		edit func(*crossplaneaws.PlatformComponentPlan)
		want string
	}{
		"main release named apart": {func(p *crossplaneaws.PlatformComponentPlan) { p.Main.Name = "other" }, "main release"},
		"crds at another version":  {func(p *crossplaneaws.PlatformComponentPlan) { p.CRDs.Chart.Version = "9.9.9" }, "version"},
		"crds with values":         {func(p *crossplaneaws.PlatformComponentPlan) { p.CRDs.Values = map[string]any{"a": 1} }, "values"},
		"crds named apart":         {func(p *crossplaneaws.PlatformComponentPlan) { p.CRDs.Name = "istio-base" }, "CRD release"},
		"crds without skip":        {func(p *crossplaneaws.PlatformComponentPlan) { p.Main.SkipCRDs = false }, "skip"},
		"skip without crds": {func(p *crossplaneaws.PlatformComponentPlan) {
			p.CRDs = nil
		}, "skip"},
		"crds timeout apart":      {func(p *crossplaneaws.PlatformComponentPlan) { p.CRDs.Timeout = time.Minute }, "timeout"},
		"companion timeout apart": {func(p *crossplaneaws.PlatformComponentPlan) { p.Companions[0].Timeout = time.Minute }, "timeout"},
		"companion skips crds":    {func(p *crossplaneaws.PlatformComponentPlan) { p.Companions[0].SkipCRDs = true }, "skip"},
		"waits for a value": {func(p *crossplaneaws.PlatformComponentPlan) {
			p.WaitsFor = "the platform pool"
		}, "wait for"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			p := base()
			tc.edit(&p)
			_, err := FromPlan(p)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want one about %q", err, tc.want)
			}
		})
	}
}
