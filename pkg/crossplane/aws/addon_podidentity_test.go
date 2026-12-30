package aws_test

import (
	"strings"
	"testing"

	crossplaneaws "github.com/yindia/cluster-vending/pkg/crossplane/aws"
)

// The add-on that gives pods their Pod Identity credentials is named by
// the catalog (podIdentityAgent), not by Go code.
func TestTheCatalogNamesThePodIdentityAgent(t *testing.T) {
	if crossplaneaws.PodIdentityAgent != "eks-pod-identity-agent" {
		t.Errorf("PodIdentityAgent = %q, want eks-pod-identity-agent", crossplaneaws.PodIdentityAgent)
	}
}

// An add-on whose setup renders a Pod Identity role and association needs
// the agent; the others do not.
func TestAddonUsesPodIdentityFollowsTheSetup(t *testing.T) {
	for name, want := range map[string]bool{
		"aws-ebs-csi-driver": true, "aws-efs-csi-driver": true, "aws-fsx-csi-driver": true,
		"aws-mountpoint-s3-csi-driver": true,
		"coredns":                      false, "vpc-cni": false, "kube-proxy": false, "eks-pod-identity-agent": false,
		"metrics-server": false, "not-an-addon": false,
	} {
		if got := crossplaneaws.AddonUsesPodIdentity(name); got != want {
			t.Errorf("AddonUsesPodIdentity(%s) = %v, want %v", name, got, want)
		}
	}
}

func TestParseAddonCatalogRefusesABadPodIdentityAgent(t *testing.T) {
	tests := []struct{ name, yaml, want string }{
		{name: "two agents", want: "podIdentityAgent",
			yaml: "addons:" + validEntry + "  - name: a\n    podIdentityAgent: true\n  - name: b\n    podIdentityAgent: true\n"},
		{name: "an agent with a setup", want: "podIdentityAgent",
			yaml: "addons:" + validEntry + "  - name: a\n    podIdentityAgent: true\n" +
				"    setup: {short: a, namespace: n, serviceAccount: s, managedPolicies: [p]}\n"},
		{name: "a setup without an agent", want: "podIdentityAgent",
			yaml: "addons:" + validEntry + "  - name: x\n    setup: {short: x, namespace: n, serviceAccount: s, managedPolicies: [p]}\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := crossplaneaws.ParseAddonCatalog([]byte(tt.yaml))
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("err = %v, want one naming %q", err, tt.want)
			}
		})
	}
}
