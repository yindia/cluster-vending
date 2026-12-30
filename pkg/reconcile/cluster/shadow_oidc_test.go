package cluster

import (
	"errors"
	"testing"

	crossplaneaws "github.com/yindia/cluster-vending/pkg/crossplane/aws"
)

const testOIDCARN = "arn:aws:iam::111122223333:oidc-provider/oidc.eks.us-east-1.amazonaws.com/id/ABC"

func oidcPlan() crossplaneaws.PlatformPlan {
	irsa := &crossplaneaws.ComponentIAMPlan{Component: "lb", Access: crossplaneaws.ComponentAccessIRSA}
	pod := &crossplaneaws.ComponentIAMPlan{Component: "dns", Access: crossplaneaws.ComponentAccessPodIdentity}
	return crossplaneaws.PlatformPlan{Components: []crossplaneaws.PlatformComponentPlan{
		{Name: "lb", IAM: irsa}, {Name: "dns", IAM: pod}, {Name: "plain"},
	}}
}

// The shadow fills an IRSA plan's OIDC provider ARN, as ComponentIAMSet
// does when it applies, on a copy: the gate's plan stays as it was.
func TestShadowFillsTheOIDCProviderARN(t *testing.T) {
	plan := oidcPlan()
	reads := 0

	got, err := withOIDCProviderARN(plan, func() (string, error) { reads++; return testOIDCARN, nil })

	if err != nil {
		t.Fatal(err)
	}
	if a := got.Components[0].IAM.OIDCProviderARN; a != testOIDCARN {
		t.Errorf("lb ARN = %q", a)
	}
	if a := got.Components[1].IAM.OIDCProviderARN; a != "" {
		t.Errorf("a pod identity plan got ARN %q", a)
	}
	if plan.Components[0].IAM.OIDCProviderARN != "" {
		t.Error("the gate's plan changed")
	}
	if reads != 1 {
		t.Errorf("read the provider %d times, want once", reads)
	}
}

// No IRSA plan without an ARN: the provider is not read.
func TestShadowReadsNoOIDCProviderWithoutIRSA(t *testing.T) {
	plan := oidcPlan()
	plan.Components[0].IAM.OIDCProviderARN = testOIDCARN

	_, err := withOIDCProviderARN(plan, func() (string, error) { t.Fatal("read"); return "", nil })

	if err != nil {
		t.Fatal(err)
	}
}

// A provider with no ARN yet leaves the plan as it is (FromIAMPlan then says
// why it is not comparable); a read error fails the shadow.
func TestShadowOIDCProviderWithoutARN(t *testing.T) {
	got, err := withOIDCProviderARN(oidcPlan(), func() (string, error) { return "", nil })
	if err != nil || got.Components[0].IAM.OIDCProviderARN != "" {
		t.Errorf("ARN %q, err %v", got.Components[0].IAM.OIDCProviderARN, err)
	}
	if _, err := withOIDCProviderARN(oidcPlan(), func() (string, error) { return "", errors.New("down") }); err == nil {
		t.Error("no error for a failed read")
	}
}
