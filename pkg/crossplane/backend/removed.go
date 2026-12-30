package backend

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/yindia/cluster-vending/pkg/component"
	contract "github.com/yindia/cluster-vending/pkg/component/backend"
	"github.com/yindia/cluster-vending/pkg/crossplane"
	crossplaneaws "github.com/yindia/cluster-vending/pkg/crossplane/aws"
)

// The components of this file are for something installed that the
// cluster no longer wants (PROP-08 step 4d-2a, the walk's Removed): the
// walk deletes a removed component as it was last rendered, and a
// definition that is gone, disabled or no longer pinned renders nothing,
// so the last rendering is read back from the live objects. They carry
// what Status and Delete need: the object names and their order.

// FromReleases is the helm component name as its live Release objects
// (each carrying its labels and Helm release name) say it was installed:
// the Helm release "<name>-crds" is its chart of CRDs, <name> its main
// chart, every other one a companion, by Helm release name. The chart,
// version and values are the live main chart's. With no Release it is the
// bare component, which reads Absent.
func FromReleases(name string, releases []*unstructured.Unstructured) (contract.Component, error) {
	c := contract.Component{Name: name, Kind: contract.KindHelm, Helm: &contract.HelmSpec{}}
	byRelease := map[string]*unstructured.Unstructured{}
	for _, u := range releases {
		if got := u.GetLabels()[crossplane.LabelComponent]; got != name {
			return contract.Component{}, fmt.Errorf("component %s: Release %s is of component %q", name, u.GetName(), got)
		}
		release := u.GetAnnotations()[crossplaneaws.ExternalNameAnnotation]
		if release == "" {
			return contract.Component{}, fmt.Errorf("component %s: Release %s has no Helm release name", name, u.GetName())
		}
		byRelease[release] = u
	}
	crds := crossplaneaws.CRDsReleaseName(name)
	if u := byRelease[crds]; u != nil {
		ch := liveChart(u)
		c.Helm.CRDs = &ch
	}
	main := byRelease[name]
	if main == nil {
		main = byRelease[crds]
	}
	if main != nil {
		c.Helm.Chart = liveChart(main)
		c.Version, _, _ = unstructured.NestedString(main.Object, "spec", "forProvider", "chart", "version")
		c.Namespace, _, _ = unstructured.NestedString(main.Object, "spec", "forProvider", "namespace")
		if values, ok, _ := unstructured.NestedMap(main.Object, "spec", "forProvider", "values"); ok {
			c.Values = values
		}
	}
	for _, release := range slices.Sorted(maps.Keys(byRelease)) {
		if release == name || release == crds {
			continue
		}
		u := byRelease[release]
		version, _, _ := unstructured.NestedString(u.Object, "spec", "forProvider", "chart", "version")
		c.Helm.Companions = append(c.Helm.Companions, contract.HelmCompanion{Name: release, Chart: liveChart(u), Version: version})
	}
	return c, nil
}

// liveChart is a live Release's chart source.
func liveChart(u *unstructured.Unstructured) contract.HelmChart {
	get := func(field string) string {
		v, _, _ := unstructured.NestedString(u.Object, "spec", "forProvider", "chart", field)
		return v
	}
	insecure, _, _ := unstructured.NestedBool(u.Object, "spec", "forProvider", "insecureSkipTLSVerify")
	plain, _, _ := unstructured.NestedBool(u.Object, "spec", "forProvider", "plainHTTP")
	return contract.HelmChart{Repository: get("repository"), Name: get("name"), InsecureSkipTLSVerify: insecure, PlainHTTP: plain}
}

// iamRank is the creation order of a component IAM's kinds
// (crossplaneaws.ComponentIAMResources).
var iamRank = map[string]int{"Policy": 0, "Role": 1, "RolePolicyAttachment": 2, "PodIdentityAssociation": 3, "Usage": 4}

// FromRemovedIAM is the cloud resources node of a component the cluster no
// longer wants (component.CloudResourcesNode), from its live IAM objects:
// each object's identity (its Usages with their spec, which says what they
// protect) in creation order, owning every kind a component's IAM can be
// with the component's labels, so Delete takes them in reverse, as no
// Usage refuses. With no object it is the component's role alone, which
// reads Absent. An object of another component, or of a kind no
// component's IAM has, is refused.
func FromRemovedIAM(tenantID, clusterID, clusterPrefix, name string, objects []*unstructured.Unstructured) (contract.Component, error) {
	node := component.CloudResourcesNode(name)
	owns, err := iamKinds()
	if err != nil {
		return contract.Component{}, fmt.Errorf("component %s: %w", node, err)
	}
	selector := crossplane.ComponentLabels(tenantID, clusterID, name)
	var out []*unstructured.Unstructured
	for _, u := range objects {
		gvk := u.GroupVersionKind()
		if !slices.Contains(owns, gvk) {
			return contract.Component{}, fmt.Errorf("component %s: %s %s is no component IAM", node, gvk.Kind, u.GetName())
		}
		if !carriesLabels(u.GetLabels(), selector) {
			return contract.Component{}, fmt.Errorf("component %s: %s %s is not the component's", node, gvk.Kind, u.GetName())
		}
		id := &unstructured.Unstructured{Object: map[string]any{}}
		id.SetGroupVersionKind(gvk)
		id.SetNamespace(u.GetNamespace())
		id.SetName(u.GetName())
		id.SetLabels(maps.Clone(selector))
		if gvk.Kind == "Usage" {
			spec, ok, _ := unstructured.NestedMap(u.Object, "spec")
			if !ok {
				return contract.Component{}, fmt.Errorf("component %s: Usage %s has no spec", node, u.GetName())
			}
			id.Object["spec"] = runtime.DeepCopyJSON(spec)
		}
		out = append(out, id)
	}
	slices.SortStableFunc(out, func(a, b *unstructured.Unstructured) int {
		return cmp.Or(cmp.Compare(iamRank[a.GetKind()], iamRank[b.GetKind()]), strings.Compare(a.GetName(), b.GetName()))
	})
	if len(out) == 0 {
		i := slices.IndexFunc(owns, func(g schema.GroupVersionKind) bool { return g.Kind == "Role" })
		if i < 0 {
			return contract.Component{}, errors.New("component " + node + ": no IAM Role kind")
		}
		role := &unstructured.Unstructured{Object: map[string]any{}}
		role.SetGroupVersionKind(owns[i])
		role.SetName(crossplaneaws.ComponentRoleName(crossplaneaws.ComponentIAMPlan{ClusterPrefix: clusterPrefix, Component: name}))
		role.SetLabels(maps.Clone(selector))
		out = append(out, role)
	}
	return contract.Component{Name: node, Kind: contract.KindCrossplane, Objects: out, Owns: slices.Clone(owns), Selector: selector}, nil
}
