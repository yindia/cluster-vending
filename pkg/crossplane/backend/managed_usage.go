package backend

import (
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/yindia/cluster-vending/pkg/crossplane/managed"
	"github.com/yindia/cluster-vending/pkg/crossplane/sequence"
)

// usageGroups are the API groups of Crossplane's Usage: protection (v2)
// and apiextensions (v1, before it moved).
var usageGroups = []string{"protection.crossplane.io", "apiextensions.crossplane.io"}

// usage is a Crossplane Usage: of cannot be deleted while by exists. The
// Usage webhook refuses the deletion of of, and Crossplane owner-references
// the Usage to by, so it is garbage-collected with it. A Usage is Ready
// only once its controller resolved both objects; nothing waits for that.
type usage struct {
	ref managed.Ref
	// of and by are the objects named by resourceRef, in the Usage's
	// namespace; nil when it names none (a selector, or a Usage with a
	// reason and no user).
	of, by *managed.Ref
}

// usageOf is u as a Usage, when it is one.
func usageOf(u *unstructured.Unstructured) (usage, bool) {
	group, _, _ := strings.Cut(u.GetAPIVersion(), "/")
	if u.GetKind() != managed.UsageKind || !slices.Contains(usageGroups, group) {
		return usage{}, false
	}
	named := func(field string) *managed.Ref {
		apiVersion, _, _ := unstructured.NestedString(u.Object, "spec", field, "apiVersion")
		kind, _, _ := unstructured.NestedString(u.Object, "spec", field, "kind")
		name, _, _ := unstructured.NestedString(u.Object, "spec", field, "resourceRef", "name")
		if apiVersion == "" || kind == "" || name == "" {
			return nil
		}
		return &managed.Ref{APIVersion: apiVersion, Kind: kind, Namespace: u.GetNamespace(), Name: name}
	}
	return usage{ref: refOf(u), of: named("of"), by: named("by")}, true
}

// named are the objects the Usage names.
func (u usage) named() []managed.Ref {
	var out []managed.Ref
	for _, r := range []*managed.Ref{u.of, u.by} {
		if r != nil {
			out = append(out, *r)
		}
	}
	return out
}

// after is what the Usage is written after: every object it names exists
// (as pkg/crossplane/aws usagesAfterTheirUsers holds a Usage back with its
// user). Not Ready: a Usage written before its user would never be
// garbage-collected, and the object it protects could never be deleted.
func (u usage) after() []sequence.Condition {
	named := u.named()
	out := make([]sequence.Condition, 0, len(named))
	for _, r := range named {
		out = append(out, exists(r))
	}
	return out
}

// exists is a condition met once the object of r exists: its name is
// what the management cluster has.
func exists(r managed.Ref) sequence.Condition {
	return sequence.Field(emptyOf(r), r.Name, "metadata", "name")
}
