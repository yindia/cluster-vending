package backend

import (
	"errors"
	"fmt"

	contract "github.com/yindia/cluster-vending/pkg/component/backend"
	crossplaneaws "github.com/yindia/cluster-vending/pkg/crossplane/aws"
)

// FromPlan is the helm component of a component the reconciler plans
// today (pkg/component.PlanPlatform): render's inverse, so the engine
// writes the Releases crossplaneaws.PlatformSet writes for it. It is how
// the walk is given today's plans while both run (PROP-08 step 4).
//
// Only the charts are carried. The component's IAM role is not: it is a
// node of its own (PROP-08 step 4c). Its order (Requires, Sequence) is the
// graph's, not the component's.
//
// A plan the contract cannot carry is refused rather than rendered
// differently: one whose values still wait for something (WaitsFor),
// whose release names are not the component's, whose CRD chart has values
// or another version than the main chart, or whose charts have different
// timeouts.
func FromPlan(p crossplaneaws.PlatformComponentPlan) (contract.Component, error) {
	if err := carried(p); err != nil {
		return contract.Component{}, fmt.Errorf("component %s: %w", p.Name, err)
	}
	m := p.Main
	spec := &contract.HelmSpec{Chart: helmChart(m.Chart), Timeout: m.Timeout}
	if p.CRDs != nil {
		crds := helmChart(p.CRDs.Chart)
		spec.CRDs = &crds
	}
	for _, co := range p.Companions {
		spec.Companions = append(spec.Companions, contract.HelmCompanion{Name: co.Name,
			Chart: helmChart(co.Chart), Version: co.Chart.Version, Values: co.Values})
	}
	return contract.Component{Name: p.Name, Kind: contract.KindHelm, Namespace: p.Namespace,
		Version: m.Chart.Version, Values: m.Values, Helm: spec}, nil
}

func helmChart(c crossplaneaws.HelmChart) contract.HelmChart {
	return contract.HelmChart{Repository: c.Repository, Name: c.Name,
		InsecureSkipTLSVerify: c.InsecureSkipTLSVerify, PlainHTTP: c.PlainHTTP}
}

// carried is why render could not give back p's Releases from a component,
// nil when it can.
func carried(p crossplaneaws.PlatformComponentPlan) error {
	m := p.Main
	switch {
	case p.WaitsFor != "":
		return fmt.Errorf("its values still wait for %s", p.WaitsFor)
	case m.Name != p.Name:
		return fmt.Errorf("its main release is %s, not the component's name", m.Name)
	case m.SkipCRDs != (p.CRDs != nil):
		return errors.New("the main chart must skip its CRDs exactly when a CRD chart comes before it")
	}
	if c := p.CRDs; c != nil {
		switch {
		case c.Name != crossplaneaws.CRDsReleaseName(p.Name):
			return fmt.Errorf("its CRD release is %s, not %s", c.Name, crossplaneaws.CRDsReleaseName(p.Name))
		case c.Chart.Version != m.Chart.Version:
			return fmt.Errorf("its CRD chart is at version %s, the main chart at %s", c.Chart.Version, m.Chart.Version)
		case len(c.Values) > 0:
			return errors.New("its CRD chart has values")
		case c.SkipCRDs:
			return errors.New("its CRD chart would skip its own CRDs")
		case c.Timeout != m.Timeout:
			return fmt.Errorf("its CRD chart's timeout %s is not the main chart's %s", c.Timeout, m.Timeout)
		}
	}
	for _, co := range p.Companions {
		switch {
		case co.SkipCRDs:
			return fmt.Errorf("companion %s would skip its CRDs", co.Name)
		case co.Timeout != m.Timeout:
			return fmt.Errorf("companion %s's timeout %s is not the main chart's %s", co.Name, co.Timeout, m.Timeout)
		}
	}
	return nil
}
