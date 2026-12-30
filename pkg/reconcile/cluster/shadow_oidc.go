package cluster

import (
	"context"
	"fmt"
	"slices"

	awsiam "github.com/upbound/provider-aws/v2/apis/namespaced/iam/v1beta1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	crossplaneaws "github.com/yindia/cluster-vending/pkg/crossplane/aws"
)

// withOIDCProviderARN is plan with the cluster's IAM OIDC provider ARN in
// every IRSA role's plan that has none: what ComponentIAMSet reads when it
// applies, so the shadow walks the role it renders. arn is read once, only
// when such a plan exists; "" (no ARN yet) leaves the plans as they are.
// plan is not changed: the gate's plan is shared with the pass.
func withOIDCProviderARN(plan crossplaneaws.PlatformPlan, arn func() (string, error)) (crossplaneaws.PlatformPlan, error) {
	needs := func(c crossplaneaws.PlatformComponentPlan) bool {
		return c.IAM != nil && c.IAM.Access != crossplaneaws.ComponentAccessPodIdentity && c.IAM.OIDCProviderARN == ""
	}
	if !slices.ContainsFunc(plan.Components, needs) {
		return plan, nil
	}
	value, err := arn()
	if err != nil {
		return plan, err
	}
	if value == "" {
		return plan, nil
	}
	out := plan
	out.Components = slices.Clone(plan.Components)
	for i, c := range out.Components {
		if needs(c) {
			iam := *c.IAM
			iam.OIDCProviderARN = value
			out.Components[i].IAM = &iam
		}
	}
	return out, nil
}

// oidcProviderARN reads the cluster's IAM OIDC provider's ARN from the
// management cluster: "" while it has none or does not exist.
func (s *Reconciler) oidcProviderARN(ctx context.Context, plan crossplaneaws.PlatformPlan) func() (string, error) {
	return func() (string, error) {
		provider := &awsiam.OpenIDConnectProvider{}
		key := client.ObjectKey{Namespace: plan.Namespace, Name: crossplaneaws.OIDCProviderName(plan.ClusterPrefix)}
		if err := s.deps.Kube.Get(ctx, key, provider); err != nil {
			if client.IgnoreNotFound(err) == nil {
				return "", nil
			}
			return "", fmt.Errorf("read the cluster's IAM OIDC provider %s: %w", key.Name, err)
		}
		return crossplaneaws.OIDCProviderARN(provider), nil
	}
}
