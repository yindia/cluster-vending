package backend

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	protectionv1beta1 "github.com/crossplane/crossplane/apis/v2/protection/v1beta1"
	awseks "github.com/upbound/provider-aws/v2/apis/namespaced/eks/v1beta1"
	awsiam "github.com/upbound/provider-aws/v2/apis/namespaced/iam/v1beta1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"

	"github.com/yindia/cluster-vending/pkg/component"
	contract "github.com/yindia/cluster-vending/pkg/component/backend"
	"github.com/yindia/cluster-vending/pkg/crossplane"
	crossplaneaws "github.com/yindia/cluster-vending/pkg/crossplane/aws"
)

// errNoOIDCProviderARN refuses an IRSA plan rendered before the cluster's
// IAM OIDC provider has an ARN: its role could not be rendered, and a set
// without it is not the component's.
var errNoOIDCProviderARN = errors.New("the cluster's IAM OIDC provider has no ARN yet")

// FromIAMPlan is the crossplane component of a component's IAM role
// (PROP-08 step 4c): the node component.CloudResourcesNode(p.Component),
// whose Objects are what crossplaneaws.ComponentIAMSet(p) applies today, in
// its order, which is creation order: its stateful objects protected from
// deletion (managementPolicies without Delete), so the engine's apply
// keeps them so. Owns are every kind those objects can be, for
// either access mode, and Selector the component's labels, which every
// object carries, so a policy or association the plan drops is pruned.
//
// An IRSA plan whose OIDCProviderARN is empty is refused:
// its role could not be rendered (today ComponentIAMSet builds it at apply
// time from the provider the
// management cluster has).
func FromIAMPlan(p crossplaneaws.ComponentIAMPlan) (contract.Component, error) {
	name := component.CloudResourcesNode(p.Component)
	if p.Access != crossplaneaws.ComponentAccessPodIdentity && p.OIDCProviderARN == "" {
		return contract.Component{}, fmt.Errorf("component %s: %w", name, errNoOIDCProviderARN)
	}
	owns, err := iamKinds()
	if err != nil {
		return contract.Component{}, fmt.Errorf("component %s: %w", name, err)
	}
	selector := crossplane.ComponentLabels(p.TenantID, p.ClusterID, p.Component)
	rendered := crossplaneaws.ComponentIAMSet(p).Objects()
	objects := make([]*unstructured.Unstructured, 0, len(rendered))
	for _, obj := range rendered {
		u, err := toUnstructured(obj)
		if err != nil {
			return contract.Component{}, fmt.Errorf("component %s: %w", name, err)
		}
		if !carriesLabels(u.GetLabels(), selector) {
			return contract.Component{}, fmt.Errorf("component %s: %s %s does not carry the component's labels", name, u.GetKind(), u.GetName())
		}
		objects = append(objects, u)
	}
	return contract.Component{Name: name, Kind: contract.KindCrossplane, Objects: objects,
		Owns: slices.Clone(owns), Selector: selector}, nil
}

// iamScheme knows the kinds ComponentIAMResources renders.
var iamScheme = sync.OnceValues(func() (*runtime.Scheme, error) {
	s := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{awsiam.AddToScheme, awseks.AddToScheme, protectionv1beta1.AddToScheme} {
		if err := add(s); err != nil {
			return nil, fmt.Errorf("IAM scheme: %w", err)
		}
	}
	return s, nil
})

// iamKinds are the kinds ComponentIAMResources renders for a plan with
// everything (a policy, a managed policy, a service account) in either
// access mode, sorted: what a component's IAM may own.
var iamKinds = sync.OnceValues(func() ([]schema.GroupVersionKind, error) {
	full := crossplaneaws.ComponentIAMPlan{Component: "c", ClusterPrefix: "p", Policy: "{}",
		ManagedPolicyARNs: []string{"arn:aws:iam::aws:policy/p"},
		ServiceAccounts:   []crossplaneaws.ServiceAccountPlan{{Namespace: "n", Name: "s"}},
		OIDCProviderARN:   "arn:aws:iam::000000000000:oidc-provider/example",
	}
	seen := map[schema.GroupVersionKind]bool{}
	for _, access := range []string{crossplaneaws.ComponentAccessIRSA, crossplaneaws.ComponentAccessPodIdentity} {
		p := full
		p.Access = access
		for _, obj := range crossplaneaws.ComponentIAMResources(p) {
			gvk, err := gvkOf(obj)
			if err != nil {
				return nil, err
			}
			seen[gvk] = true
		}
	}
	return slices.SortedFunc(maps.Keys(seen), func(a, b schema.GroupVersionKind) int {
		return strings.Compare(a.String(), b.String())
	}), nil
})

// IAMKinds are the kinds a component's IAM can be (in either access
// mode), sorted: what its cloud resources node owns.
func IAMKinds() ([]schema.GroupVersionKind, error) {
	kinds, err := iamKinds()
	return slices.Clone(kinds), err
}

func gvkOf(obj client.Object) (schema.GroupVersionKind, error) {
	s, err := iamScheme()
	if err != nil {
		return schema.GroupVersionKind{}, err
	}
	gvk, err := apiutil.GVKForObject(obj, s)
	if err != nil {
		return schema.GroupVersionKind{}, fmt.Errorf("kind of %s: %w", obj.GetName(), err)
	}
	return gvk, nil
}

// toUnstructured is obj with its apiVersion and kind, without the
// creation timestamp and status a typed object renders empty: a desired
// object has neither.
func toUnstructured(obj client.Object) (*unstructured.Unstructured, error) {
	gvk, err := gvkOf(obj)
	if err != nil {
		return nil, err
	}
	m, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
	if err != nil {
		return nil, fmt.Errorf("convert %s %s: %w", gvk.Kind, obj.GetName(), err)
	}
	u := &unstructured.Unstructured{Object: m}
	u.SetGroupVersionKind(gvk)
	unstructured.RemoveNestedField(u.Object, "metadata", "creationTimestamp")
	unstructured.RemoveNestedField(u.Object, "status")
	return u, nil
}

// carriesLabels reports whether labels has every one of selector.
func carriesLabels(labels, selector map[string]string) bool {
	for k, v := range selector {
		if got, ok := labels[k]; !ok || got != v {
			return false
		}
	}
	return true
}
