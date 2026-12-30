package backend

import (
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/yindia/cluster-vending/pkg/kube"
)

// difference says how live differs from want: empty when live has
// everything want sets. Only what want sets counts (its spec, labels and
// annotations), as a subset of live: Crossplane late-initializes the
// spec, providers and controllers add labels and annotations. A field the
// platform applied earlier (managedFields of kube.FieldOwner) that want
// no longer sets counts too: applying want removes it.
func difference(want, live *unstructured.Unstructured) string {
	for _, field := range []string{"labels", "annotations"} {
		w, set, _ := unstructured.NestedFieldNoCopy(want.Object, "metadata", field)
		if !set {
			continue
		}
		l, _, _ := unstructured.NestedFieldNoCopy(live.Object, "metadata", field)
		if path, ok := subset(w, l, "metadata."+field); !ok {
			return fmt.Sprintf("%s %s: %s differs", want.GetKind(), want.GetName(), path)
		}
	}
	for key, w := range want.Object {
		if key == "apiVersion" || key == "kind" || key == "metadata" || key == "status" {
			continue
		}
		if path, ok := subset(w, live.Object[key], key); !ok {
			return fmt.Sprintf("%s %s: %s differs", want.GetKind(), want.GetName(), path)
		}
	}
	if path := dropped(want, live); path != "" {
		return fmt.Sprintf("%s %s: %s is no longer set", want.GetKind(), want.GetName(), path)
	}
	return ""
}

// subset reports whether live has want: every key of a map (recursively),
// every element of a list (same length, each a subset), every other value
// equal (numbers by value). It returns the first path that differs.
func subset(want, live any, path string) (string, bool) {
	switch w := want.(type) {
	case nil:
		return path, live == nil
	case map[string]any:
		l, ok := live.(map[string]any)
		if !ok {
			return path, len(w) == 0 && live == nil
		}
		for _, k := range slices.Sorted(maps.Keys(w)) {
			if p, ok := subset(w[k], l[k], path+"."+k); !ok {
				return p, false
			}
		}
		return "", true
	case []any:
		l, ok := live.([]any)
		if !ok || len(l) != len(w) {
			return path, len(w) == 0 && live == nil
		}
		for i := range w {
			if p, ok := subset(w[i], l[i], fmt.Sprintf("%s[%d]", path, i)); !ok {
				return p, false
			}
		}
		return "", true
	}
	if a, ok := jsonNumber(want); ok {
		b, isNumber := jsonNumber(live)
		return path, isNumber && a == b
	}
	return path, reflect.DeepEqual(want, live)
}

// jsonNumber is v as a float64, when it is a JSON number.
func jsonNumber(v any) (float64, bool) {
	switch n := v.(type) {
	case int64:
		return float64(n), true
	case int:
		return float64(n), true
	case int32:
		return float64(n), true
	case float64:
		return n, true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	}
	return 0, false
}

// dropped is the first field the platform's applies own in live (its
// managedFields entry) that want does not set; empty when there is none.
// Fields inside a list element are left to subset, which compares lists
// element by element.
func dropped(want, live *unstructured.Unstructured) string {
	for _, entry := range live.GetManagedFields() {
		if entry.Manager != kube.FieldOwner || entry.Operation != metav1.ManagedFieldsOperationApply || entry.FieldsV1 == nil {
			continue
		}
		var owned map[string]any
		if err := json.Unmarshal(entry.FieldsV1.GetRawBytes(), &owned); err != nil {
			continue // unreadable: nothing to say
		}
		for _, top := range []string{"spec", "metadata"} {
			sub, ok := owned["f:"+top].(map[string]any)
			if !ok {
				continue
			}
			if top == "metadata" {
				sub = pick(sub, "f:labels", "f:annotations")
			}
			if path := ownedNotSet(sub, want.Object[top], top); path != "" {
				return path
			}
		}
	}
	return ""
}

// pick is the keys of m among keys.
func pick(m map[string]any, keys ...string) map[string]any {
	out := map[string]any{}
	for _, k := range keys {
		if v, ok := m[k]; ok {
			out[k] = v
		}
	}
	return out
}

// ownedNotSet walks a managedFields field set (FieldsV1: "f:<name>" per
// field, "." for the field itself, "k:", "v:", "i:" for list elements)
// along want, and returns the first owned field want does not have.
func ownedNotSet(owned map[string]any, want any, path string) string {
	w, _ := want.(map[string]any)
	for _, key := range slices.Sorted(maps.Keys(owned)) {
		name, field := strings.CutPrefix(key, "f:")
		if !field {
			continue // "." or a list element
		}
		value, ok := w[name]
		if !ok {
			return path + "." + name
		}
		if sub, ok := owned[key].(map[string]any); ok {
			if p := ownedNotSet(sub, value, path+"."+name); p != "" {
				return p
			}
		}
	}
	return ""
}
