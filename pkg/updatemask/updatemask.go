// Package updatemask holds the update mask paths the API accepts and works
// out the mask of an update from a manifest: the fields the manifest
// states that differ from the object now (Diff), the way kubectl apply
// does. The servers name these paths in their errors; a server test keeps
// each list equal to the fields the server can copy.
package updatemask

import (
	"fmt"
	"slices"
	"strings"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// Cluster are the paths UpdateCluster accepts.
var Cluster = []string{
	"display_name",
	"labels",
	"spec.access.access_entries",
	"spec.access.admin_principals",
	"spec.access.oidc",
	"spec.aws.addons",
	"spec.aws.control_plane_log_group",
	"spec.aws.enabled_cluster_log_types",
	"spec.aws.irsa",
	"spec.aws.upgrade_policy.support_type",
	"spec.control_plane.endpoint_access.endpoint_private_access",
	"spec.control_plane.endpoint_access.endpoint_public_access",
	"spec.control_plane.endpoint_access.public_access_cidrs",
	"spec.control_plane.kubernetes_version",
	"spec.control_plane.secrets_encryption",
	"spec.maintenance_window",
	"spec.release_channel",
	"spec.upgrade_mode",
}

// Network are the paths UpdateNetwork accepts.
var Network = []string{"display_name", "labels", "spec.flow_logs", "spec.tier"}

// fixedWhy says why a field that is set at creation cannot change.
var fixedWhy = map[string]string{
	"name":              "it names the object's resources; create another",
	"spec.region":       "it is set when the object is created",
	"spec.network":      "a cluster stays in the network it was created in",
	"spec.bootstrap_id": "a network stays in its account",
	"spec.layout":       "a network's layout is set when it is created",
}

// skipped are the fields of the object itself that are not the client's
// to change: identity and output only. A manifest may state them.
var skipped = map[string]bool{
	"tenant_id": true, "id": true, "status": true, "generation": true,
	"etag": true, "create_time": true, "update_time": true,
}

// Change is one field an update changes: its mask path, its value now
// (WasSet false: unset) and the value it gets.
type Change struct {
	Path     string
	Field    protoreflect.FieldDescriptor
	From, To protoreflect.Value
	WasSet   bool
}

// Paths are the mask paths of changes.
func Paths(changes []Change) []string {
	out := make([]string, 0, len(changes))
	for _, c := range changes {
		out = append(out, c.Path)
	}
	return out
}

// FixedError names the fields a manifest changes that no update may.
type FixedError struct{ Paths []string }

func (e *FixedError) Error() string {
	parts := make([]string, 0, len(e.Paths))
	for _, p := range e.Paths {
		parts = append(parts, fmt.Sprintf("%s cannot be changed (%s)", p, why(p)))
	}
	return strings.Join(parts, "; ")
}

func why(path string) string {
	for p := path; p != ""; p = parent(p) {
		if w, ok := fixedWhy[p]; ok {
			return w
		}
	}
	return "no update changes it"
}

// Diff is what an update of current to desired changes, as mask paths of
// accepted, in path order. Only what desired states counts: a field it
// leaves unset is not mentioned and stays as it is (a list or map is
// cleared by stating it empty, see emptied). A changed field that accepted does not cover is a
// *FixedError. Repeated and map fields are compared whole.
//
// emptied are the paths of the lists and maps the manifest states as empty
// (Emptied): desired cannot say so itself, as an empty list or map is
// unset in a message. Each one that is not empty now is cleared.
func Diff(current, desired proto.Message, accepted, emptied []string) ([]Change, error) {
	d := differ{accepted: accepted}
	d.walk("", current.ProtoReflect(), desired.ProtoReflect())
	for _, path := range emptied {
		d.emptied(path, current.ProtoReflect())
	}
	if len(d.fixed) > 0 {
		slices.Sort(d.fixed)
		return nil, &FixedError{Paths: d.fixed}
	}
	slices.SortFunc(d.changes, func(a, b Change) int { return strings.Compare(a.Path, b.Path) })
	return d.changes, nil
}

type differ struct {
	accepted []string
	changes  []Change
	fixed    []string
}

func (d *differ) walk(prefix string, cur, des protoreflect.Message) {
	des.Range(func(fd protoreflect.FieldDescriptor, to protoreflect.Value) bool {
		path := string(fd.Name())
		if prefix != "" {
			path = prefix + "." + path
		} else if skipped[path] {
			return true
		}
		from, wasSet := cur.Get(fd), cur.Has(fd)
		changed := !wasSet || !from.Equal(to)
		switch {
		case slices.Contains(d.accepted, path):
			if changed {
				d.changes = append(d.changes, Change{Path: path, Field: fd, From: from, To: to, WasSet: wasSet})
			}
		case fd.Message() != nil && !fd.IsList() && !fd.IsMap() && d.covers(path):
			d.walk(path, from.Message(), to.Message())
		case changed:
			d.fixed = append(d.fixed, path)
		}
		return true
	})
}

// emptied records the clearing of the list or map at path, when it is not
// empty now. A path inside an accepted field is not one: that field is
// compared whole by walk.
func (d *differ) emptied(path string, cur protoreflect.Message) {
	names := strings.Split(path, ".")
	if skipped[names[0]] || slices.ContainsFunc(d.accepted, func(p string) bool { return strings.HasPrefix(path, p+".") }) {
		return
	}
	for i, name := range names {
		fd := cur.Descriptor().Fields().ByName(protoreflect.Name(name))
		if fd == nil || !cur.Has(fd) {
			return // unknown, or not set now: nothing to clear
		}
		if i < len(names)-1 {
			if fd.Message() == nil || fd.IsList() || fd.IsMap() {
				return
			}
			cur = cur.Get(fd).Message()
			continue
		}
		switch {
		case !fd.IsList() && !fd.IsMap():
		case slices.Contains(d.accepted, path):
			d.changes = append(d.changes, Change{Path: path, Field: fd, From: cur.Get(fd), To: cur.NewField(fd), WasSet: true})
		default:
			d.fixed = append(d.fixed, path)
		}
	}
}

// Emptied are the mask paths of the lists and maps doc, a manifest decoded
// as JSON (protojson or proto field names), states as empty: [] or {}.
func Emptied(md protoreflect.MessageDescriptor, doc map[string]any) []string {
	var out []string
	emptiedIn(md, "", doc, &out)
	slices.Sort(out)
	return out
}

func emptiedIn(md protoreflect.MessageDescriptor, prefix string, doc map[string]any, out *[]string) {
	for key, value := range doc {
		fd := md.Fields().ByJSONName(key)
		if fd == nil {
			fd = md.Fields().ByName(protoreflect.Name(key))
		}
		if fd == nil {
			continue
		}
		path := string(fd.Name())
		if prefix != "" {
			path = prefix + "." + path
		}
		switch v := value.(type) {
		case []any:
			if fd.IsList() && len(v) == 0 {
				*out = append(*out, path)
			}
		case map[string]any:
			switch {
			case fd.IsMap():
				if len(v) == 0 {
					*out = append(*out, path)
				}
			case fd.Message() != nil && !fd.IsList():
				emptiedIn(fd.Message(), path, v, out)
			}
		}
	}
}

// covers reports whether an accepted path is inside path.
func (d *differ) covers(path string) bool {
	return slices.ContainsFunc(d.accepted, func(p string) bool { return strings.HasPrefix(p, path+".") })
}

func parent(path string) string {
	if i := strings.LastIndex(path, "."); i >= 0 {
		return path[:i]
	}
	return ""
}
