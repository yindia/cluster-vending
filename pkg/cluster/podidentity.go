package cluster

import (
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	crossplaneaws "github.com/yindia/cluster-vending/pkg/crossplane/aws"
	cloudv1 "github.com/yindia/cluster-vending/pkg/gen/go/cloud/v1"
)

// PodIdentityUsers are what needs the EKS Pod Identity agent on the
// cluster: the add-ons of addons whose setup reaches AWS through Pod
// Identity (crossplaneaws.AddonUsesPodIdentity), in their order, then
// components (the cluster's components whose IAM role is PodIdentity).
func PodIdentityUsers(addons []*cloudv1.AwsAddon, components []string) []string {
	return PodIdentityUsersAdopted(addons, components, nil)
}

// PodIdentityUsersAdopted is PodIdentityUsers but for the add-ons of irsa
// (IRSAAddons: an adopted add-on that keeps its serviceAccountRoleArn),
// which reach AWS through their IRSA role and need no agent.
func PodIdentityUsersAdopted(addons []*cloudv1.AwsAddon, components, irsa []string) []string {
	var out []string
	for _, a := range addons {
		if onPodIdentity(a.GetName(), irsa) {
			out = append(out, a.GetName())
		}
	}
	return append(out, components...)
}

// IRSAAddons are the adopted add-ons that keep their IRSA role
// (crossplaneaws.Adoption.AddonRoles with a ServiceAccountRoleARN), by
// name in order; nil when none does.
func IRSAAddons(roles map[string]crossplaneaws.AddonRole) []string {
	var out []string
	for name, r := range roles {
		if r.ServiceAccountRoleARN != "" {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}

// onPodIdentity: the add-on's setup reaches AWS through Pod Identity and
// it is not one of irsa.
func onPodIdentity(name string, irsa []string) bool {
	return crossplaneaws.AddonUsesPodIdentity(name) && !slices.Contains(irsa, name)
}

// WithPodIdentityAgent is addons with the Pod Identity agent pulled in
// when something needs it (PodIdentityUsers) and addons lacks it: a pod
// identity association gives pods no credentials without the agent. It
// goes before the first add-on that needs it (where the defaults have it),
// or last when only components do, with no version: the version is
// resolved like any add-on's. addons is not changed.
func WithPodIdentityAgent(addons []*cloudv1.AwsAddon, components []string) []*cloudv1.AwsAddon {
	return WithPodIdentityAgentAdopted(addons, components, nil)
}

// WithPodIdentityAgentAdopted is WithPodIdentityAgent where the add-ons of
// irsa (IRSAAddons) are no Pod Identity users (PodIdentityUsersAdopted).
func WithPodIdentityAgentAdopted(addons []*cloudv1.AwsAddon, components, irsa []string) []*cloudv1.AwsAddon {
	agent := crossplaneaws.PodIdentityAgent
	if agent == "" || hasAddon(addons, agent) || len(PodIdentityUsersAdopted(addons, components, irsa)) == 0 {
		return addons
	}
	at := slices.IndexFunc(addons, func(a *cloudv1.AwsAddon) bool { return onPodIdentity(a.GetName(), irsa) })
	if at < 0 {
		at = len(addons)
	}
	return slices.Insert(slices.Clone(addons), at, &cloudv1.AwsAddon{Name: agent})
}

// PodIdentityAgentReason says why the agent is on the cluster: "needed by
// aws-ebs-csi-driver (Pod Identity)"; empty without users.
func PodIdentityAgentReason(users []string) string {
	if len(users) == 0 {
		return ""
	}
	return "needed by " + strings.Join(users, ", ") + " (Pod Identity)"
}

// AddonCreateDetail is why a plan creates the Addon body: the agent's
// reason (PodIdentityAgentReason) when the render's add-ons (plans) need
// it; empty for any other object.
func AddonCreateDetail(body *unstructured.Unstructured, plans []crossplaneaws.AddonPlan) string {
	return AddonCreateDetailAdopted(body, plans, nil)
}

// AddonCreateDetailAdopted is AddonCreateDetail where the add-ons of irsa
// (IRSAAddons) do not count as needing the agent.
func AddonCreateDetailAdopted(body *unstructured.Unstructured, plans []crossplaneaws.AddonPlan, irsa []string) string {
	if body.GetKind() != "Addon" {
		return ""
	}
	name, _, _ := unstructured.NestedString(body.Object, "spec", "forProvider", "addonName")
	if name == "" || name != crossplaneaws.PodIdentityAgent {
		return ""
	}
	var users []string
	for _, a := range plans {
		if onPodIdentity(a.Name, irsa) {
			users = append(users, a.Name)
		}
	}
	return PodIdentityAgentReason(users)
}

func hasAddon(addons []*cloudv1.AwsAddon, name string) bool {
	return slices.ContainsFunc(addons, func(a *cloudv1.AwsAddon) bool { return a.GetName() == name })
}
