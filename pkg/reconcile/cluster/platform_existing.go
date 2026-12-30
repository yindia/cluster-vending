package cluster

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/yindia/cluster-vending/pkg/component"
	crossplaneaws "github.com/yindia/cluster-vending/pkg/crossplane/aws"
	"github.com/yindia/cluster-vending/pkg/dag"
	"github.com/yindia/cluster-vending/pkg/database/model"
	cloudv1 "github.com/yindia/cluster-vending/pkg/gen/go/cloud/v1"
	"github.com/yindia/cluster-vending/pkg/kube"
	"github.com/yindia/cluster-vending/pkg/reconcile"
)

// Existing installs (audit G1, G7). A cluster the platform did not create
// may already run a catalog component: a Terraform or EKS Blueprints
// install of Karpenter or the AWS Load Balancer Controller uses the same
// Helm release name in the same namespace as the platform's. provider-helm
// looks a Release's Helm release up by its external name in its namespace
// (GetLastRelease, the Secret storage driver), so a Release the platform
// wrote would take that install over: helm upgrade it to the platform's
// chart and values, and uninstall it when the component or the cluster
// goes. provider-helm has no setting that refuses an existing release
// (takeOwnership is about the release's resources, not the release).
//
// So before a component's first Release is written, the cluster's Helm
// storage is read for every Helm release the component would install
// (main chart, CRD chart, companions). One in the component's namespace
// that is not the platform's (no Release object of this cluster names it)
// keeps the component OFF for good: it is never installed, upgraded or
// uninstalled, by the Helm gate, the walk, a removal or the cluster's
// deletion, and what requires it is installed against the cluster's own
// (it is provided by the cluster). One of the same name in another
// namespace is only a warning. A taken-over cluster is checked at its
// first install; every cluster is checked again whenever a component has
// no Release object yet (a release installed after the takeover).
//
// What was found is stored in the row's adoption, next to the takeover's
// skipPlatformComponents mark (existingKey), and listed in the import
// plan (status.import, NOT_IMPORTED lines) and as events.

// existingKey is the key, in the stored adoption (a JSON object), of what
// the checks for existing installs found (existingInstalls).
const existingKey = "existingInstalls"

// helmStorage labels of a release record (helm.sh/helm/v4
// pkg/storage/driver/secrets.go), the driver provider-helm uses.
const (
	helmRecordOwner   = "owner"
	helmRecordName    = "name"
	helmRecordStatus  = "status"
	helmRecordVersion = "version"
	helmOwnerValue    = "helm"
	helmDeployedState = "deployed"
	helmFailedState   = "failed"
)

// helmReleaseKind is how an existing Helm release shows in the import plan.
const helmReleaseKind = "HelmRelease"

// keptOff is a component the platform keeps off a cluster: the cluster
// runs its own install of it.
type keptOff struct {
	// Name is the catalog component; Release and Namespace the Helm
	// release found (the first of the component's releases that exists).
	Name      string `json:"name"`
	Release   string `json:"release"`
	Namespace string `json:"namespace"`
	// Chart and Version are the platform's chart and its version an
	// adoption would install over the release, as of the last pass.
	Chart   string `json:"chart,omitempty"`
	Version string `json:"version,omitempty"`
	// Rechecked is when a retry last found the release still there (RFC
	// 3339); "" when none has.
	Rechecked string `json:"rechecked,omitempty"`
}

// why is the line the plan and the events say of k.
func (k keptOff) why() string {
	out := fmt.Sprintf("%s: kept off, an existing Helm release %s in %s was not installed by the platform; "+
		"the platform does not install, upgrade or uninstall it (cluster retry --adopt %s hands it to the platform)",
		k.Name, k.Release, k.Namespace, k.Name)
	if k.Rechecked != "" {
		out += fmt.Sprintf("; checked again at %s (cluster retry): still there", k.Rechecked)
	}
	return out
}

// existingInstalls is what the checks found, as stored.
type existingInstalls struct {
	// Checked: the takeover's check ran (the NodePools and EC2NodeClasses
	// were read once).
	Checked bool      `json:"checked,omitempty"`
	KeptOff []keptOff `json:"keptOff,omitempty"`
	// Adopted are the components once kept off whose existing release the
	// tenant handed to the platform (cluster retry --adopt,
	// platform_adopt.go): the platform's from then on.
	Adopted []adoptedInstall `json:"adopted,omitempty"`
	// Elsewhere are the warnings for a release of a component's name in
	// another namespace.
	Elsewhere []string `json:"elsewhere,omitempty"`
	// NodeObjects are the NodePools and EC2NodeClasses the cluster came
	// with ("NodePool default"): the platform never changes or deletes
	// them.
	NodeObjects []string `json:"nodeObjects,omitempty"`
}

// storedExisting is what the row's adoption records; zero for none.
func storedExisting(row *model.Cluster) existingInstalls {
	var out existingInstalls
	if len(row.Adoption) == 0 {
		return out
	}
	fields := map[string]json.RawMessage{}
	if json.Unmarshal(row.Adoption, &fields) != nil || len(fields[existingKey]) == 0 {
		return out
	}
	if json.Unmarshal(fields[existingKey], &out) != nil {
		return existingInstalls{}
	}
	return out
}

// withExisting is adoption with e stored under existingKey.
func withExisting(adoption model.JSON, e existingInstalls) (model.JSON, error) {
	fields := map[string]json.RawMessage{}
	if len(adoption) > 0 {
		if err := json.Unmarshal(adoption, &fields); err != nil {
			return nil, fmt.Errorf("stored adoption: %w", err)
		}
	}
	raw, err := json.Marshal(e)
	if err != nil {
		return nil, err
	}
	fields[existingKey] = raw
	out, err := json.Marshal(fields)
	if err != nil {
		return nil, err
	}
	return model.JSON(out), nil
}

// keptOffComponents are the components kept off the cluster, by name.
func keptOffComponents(row *model.Cluster) map[string]keptOff {
	out := map[string]keptOff{}
	for _, k := range storedExisting(row).KeptOff {
		out[k.Name] = k
	}
	return out
}

// entryReleases are the Helm release names a definition installs: its main
// chart, its CRD chart, its companions.
func entryReleases(e component.PlatformEntry) []string {
	out := []string{e.Name}
	if e.Install.CRDs != nil {
		out = append(out, crossplaneaws.CRDsReleaseName(e.Name))
	}
	for _, c := range e.Install.Companions {
		out = append(out, c.Name)
	}
	return out
}

// existingRelease is one Helm release in a workload cluster: its namespace and
// the status of its latest revision.
type existingRelease struct {
	namespace, status string
	revision          int
}

// existingReleases reads the cluster's Helm storage for names: by release
// name, every namespace that has one.
func existingReleases(ctx context.Context, c client.Reader, names []string) (map[string][]existingRelease, error) {
	if len(names) == 0 {
		return nil, nil
	}
	req, err := labels.NewRequirement(helmRecordName, selection.In, names)
	if err != nil {
		return nil, err
	}
	owner, err := labels.NewRequirement(helmRecordOwner, selection.Equals, []string{helmOwnerValue})
	if err != nil {
		return nil, err
	}
	secrets := &corev1.SecretList{}
	if err := c.List(ctx, secrets, client.MatchingLabelsSelector{Selector: labels.NewSelector().Add(*owner, *req)}); err != nil {
		return nil, fmt.Errorf("list the Helm releases: %w", err)
	}
	latest := map[[2]string]existingRelease{}
	for _, s := range secrets.Items {
		revision, err := strconv.Atoi(s.Labels[helmRecordVersion])
		if err != nil {
			continue // not a record Helm wrote
		}
		key := [2]string{s.Labels[helmRecordName], s.Namespace}
		if r, ok := latest[key]; !ok || revision > r.revision {
			latest[key] = existingRelease{namespace: s.Namespace, status: s.Labels[helmRecordStatus], revision: revision}
		}
	}
	out := map[string][]existingRelease{}
	for _, key := range slices.SortedFunc(maps.Keys(latest), func(a, b [2]string) int {
		return strings.Compare(a[0]+"/"+a[1], b[0]+"/"+b[1])
	}) {
		out[key[0]] = append(out[key[0]], latest[key])
	}
	return out, nil
}

// foreignNodeObjects are the cluster's NodePools and EC2NodeClasses the
// platform did not apply (no LabelManagedBy of the platform's).
func foreignNodeObjects(ctx context.Context, c client.Reader) ([]string, error) {
	var out []string
	for _, gvk := range []struct{ kind, list string }{
		{"NodePool", crossplaneaws.KarpenterNodePoolGVK.Kind + "List"},
		{"EC2NodeClass", crossplaneaws.KarpenterNodeClassGVK.Kind + "List"},
	} {
		list := &unstructured.UnstructuredList{}
		gv := crossplaneaws.KarpenterNodePoolGVK.GroupVersion()
		if gvk.kind == "EC2NodeClass" {
			gv = crossplaneaws.KarpenterNodeClassGVK.GroupVersion()
		}
		list.SetGroupVersionKind(gv.WithKind(gvk.list))
		err := c.List(ctx, list)
		if meta.IsNoMatchError(err) {
			continue // Karpenter's CRDs are not installed
		}
		if err != nil {
			return nil, fmt.Errorf("list %s: %w", gvk.kind, err)
		}
		for _, u := range list.Items {
			if u.GetLabels()[crossplaneaws.LabelManagedBy] != crossplaneaws.ManagedByPlatform {
				out = append(out, gvk.kind+" "+u.GetName())
			}
		}
	}
	slices.Sort(out)
	return out, nil
}

// existingCheck is what one pass found and why it holds the install.
type existingCheck struct {
	// keptOff are every component kept off, the ones found this pass
	// included.
	keptOff map[string]keptOff
	// problem, when set, holds the whole install this pass: the check
	// could not run or its result could not be stored.
	problem string
}

// checkExisting checks the components of in that have no Release object
// of the cluster yet for an existing Helm release, keeps those found off
// (stored, listed in the import plan, an event each) and returns every
// component kept off. A taken-over cluster's first check also reads its
// NodePools and EC2NodeClasses. Nothing is read when every component has a
// Release object and the takeover's check ran, or when the reconciler
// reaches no workload cluster (NodeGroupClients nil: tests, a deployment
// without workload access).
func (s *Reconciler) checkExisting(ctx context.Context, row *model.Cluster, in component.PlatformInput, gate *helmGate) existingCheck {
	retry, _ := ctx.Value(retryKey{}).(*model.Retry)
	stored, problem := s.adoptExisting(ctx, row, in, retry)
	out := existingCheck{keptOff: keptOffComponents(row), problem: problem}
	if problem != "" {
		return out
	}
	recheck := rechecking(stored, retry)
	first := row.Imported && !stored.Checked
	candidates := s.uncreated(ctx, in, gate, notChecked(stored, recheck))
	if len(candidates) == 0 && !first {
		return out
	}
	if s.deps.NodeGroupClients == nil {
		return out
	}
	c, err := s.deps.NodeGroupClients.Client(ctx, kube.TenantNamespace(row.TenantID), storedStatus(row).GetKubeconfigSecret())
	if err != nil {
		out.problem = "the workload cluster cannot be read to check for existing Helm releases: " + err.Error()
		return out
	}
	found, err := s.findExisting(ctx, c, candidates, first)
	if err != nil {
		out.problem = "the workload cluster cannot be read to check for existing Helm releases: " + err.Error()
		return out
	}
	next := withPlatformCharts(markRechecked(merged(withoutKeptOffNames(stored, recheck), found, first), recheck, retry), in)
	if !existingChanged(stored, next) {
		return out
	}
	if err := s.recordExisting(ctx, row, next); err != nil {
		out.problem = "what the check for existing Helm releases found could not be stored yet: " + err.Error()
		return out
	}
	s.noteExisting(ctx, row, stored, next)
	s.noteRechecked(ctx, row, recheck, next)
	out.keptOff = keptOffComponents(row)
	return out
}

// uncreated are the entries not skipped (kept off, adopted) none of whose Release objects
// exist on the management cluster: a component the platform has not
// started to install. All of them when the Releases cannot be read.
func (s *Reconciler) uncreated(ctx context.Context, in component.PlatformInput, gate *helmGate, skip map[string]bool) []component.PlatformEntry {
	gate.load(ctx)
	gate.mu.Lock()
	defer gate.mu.Unlock()
	var out []component.PlatformEntry
	for _, e := range in.Entries {
		if skip[e.Name] {
			continue
		}
		started := false
		for _, release := range entryReleases(e) {
			if gate.err == nil && gate.live[crossplaneaws.HelmReleaseObjectName(in.Plan.ClusterPrefix, release)] != nil {
				started = true
			}
		}
		if !started {
			out = append(out, e)
		}
	}
	return out
}

// findExisting reads what the candidates would collide with, and with
// nodes the NodePools and EC2NodeClasses.
func (s *Reconciler) findExisting(ctx context.Context, c client.Reader, candidates []component.PlatformEntry, nodes bool) (existingInstalls, error) {
	names := make([]string, 0, len(candidates))
	for _, e := range candidates {
		names = append(names, entryReleases(e)...)
	}
	releases, err := existingReleases(ctx, c, names)
	if err != nil {
		return existingInstalls{}, err
	}
	var out existingInstalls
	for _, e := range candidates {
		var here *keptOff
		for _, name := range entryReleases(e) {
			for _, r := range releases[name] {
				if r.namespace == e.Install.Namespace {
					if here == nil {
						here = &keptOff{Name: e.Name, Release: name, Namespace: r.namespace}
					}
					continue
				}
				out.Elsewhere = append(out.Elsewhere, fmt.Sprintf(
					"%s: a Helm release %s exists in %s; the platform installs its own in %s, and two installs of the same chart may conflict",
					e.Name, name, r.namespace, e.Install.Namespace))
			}
		}
		if here != nil {
			out.KeptOff = append(out.KeptOff, *here)
		}
	}
	if nodes {
		if out.NodeObjects, err = foreignNodeObjects(ctx, c); err != nil {
			return existingInstalls{}, err
		}
	}
	return out, nil
}

// merged is stored with what a pass found.
func merged(stored, found existingInstalls, first bool) existingInstalls {
	out := existingInstalls{Checked: stored.Checked || first, KeptOff: slices.Clone(stored.KeptOff),
		Adopted: slices.Clone(stored.Adopted), Elsewhere: slices.Clone(stored.Elsewhere), NodeObjects: slices.Clone(stored.NodeObjects)}
	for _, k := range found.KeptOff {
		if !slices.ContainsFunc(out.KeptOff, func(o keptOff) bool { return o.Name == k.Name }) {
			out.KeptOff = append(out.KeptOff, k)
		}
	}
	for _, w := range found.Elsewhere {
		if !slices.Contains(out.Elsewhere, w) {
			out.Elsewhere = append(out.Elsewhere, w)
		}
	}
	if first {
		out.NodeObjects = found.NodeObjects
	}
	return out
}

func existingChanged(a, b existingInstalls) bool {
	ra, _ := json.Marshal(a)
	rb, _ := json.Marshal(b)
	return !bytes.Equal(ra, rb)
}

// recordExisting stores e in the row's adoption and its lines in the
// stored import plan, on the stored row (Record: the etag stays), and
// gives row what was stored.
func (s *Reconciler) recordExisting(ctx context.Context, row *model.Cluster, e existingInstalls) error {
	cur, err := s.deps.Store.Clusters().Get(ctx, row.TenantID, row.ID)
	if err != nil {
		return err
	}
	if cur.Adoption, err = withExisting(cur.Adoption, e); err != nil {
		return err
	}
	if st := storedStatus(cur); st.GetImport() != nil {
		st.Import.Resources = withExistingLines(st.GetImport().GetResources(), e)
		if cur.Status, err = Encode(st); err != nil {
			return err
		}
	}
	if err := s.deps.Store.Clusters().Record(ctx, cur); err != nil {
		return err
	}
	row.Adoption, row.Seen, row.SeenGeneration = cur.Adoption, cur.Seen, cur.SeenGeneration
	if st := storedStatus(cur); st.GetImport() != nil {
		// The import plan of the status this pass writes is the row's.
		mine := storedStatus(row)
		mine.Import = st.GetImport()
		if raw, err := Encode(mine); err == nil {
			row.Status = raw
		}
	}
	return nil
}

// withExistingLines are the import plan's lines with one NOT_IMPORTED line
// for each existing install found (a kept-off component, a release in
// another namespace, a NodePool or EC2NodeClass the cluster came with),
// replacing the ones a check wrote before.
func withExistingLines(lines []*cloudv1.ImportedResource, e existingInstalls) []*cloudv1.ImportedResource {
	out := slices.DeleteFunc(slices.Clone(lines), func(l *cloudv1.ImportedResource) bool {
		return l.GetSpecPath() == existingSpecPath
	})
	add := func(kind, name, detail string) {
		out = append(out, &cloudv1.ImportedResource{Kind: kind, ExternalName: name, SpecPath: existingSpecPath,
			Disposition: cloudv1.Disposition_DISPOSITION_NOT_IMPORTED, Detail: detail})
	}
	for _, k := range e.KeptOff {
		add(helmReleaseKind, k.Namespace+"/"+k.Release, k.why())
	}
	for _, a := range e.Adopted {
		out = append(out, &cloudv1.ImportedResource{Kind: helmReleaseKind, ExternalName: a.Namespace + "/" + a.Release,
			SpecPath: existingSpecPath, Disposition: cloudv1.Disposition_DISPOSITION_CARRIED_OVER, Detail: a.why()})
	}
	for _, w := range e.Elsewhere {
		add(helmReleaseKind, "", "warning: "+w)
	}
	for _, o := range e.NodeObjects {
		kind, name, _ := strings.Cut(o, " ")
		add(kind, name, "the cluster's own: the platform never changes or deletes it")
	}
	return out
}

// existingSpecPath marks the import plan's lines of existing installs.
const existingSpecPath = "status.platformComponents"

// noteExisting are the events of what is new in next.
func (s *Reconciler) noteExisting(ctx context.Context, row *model.Cluster, before, next existingInstalls) {
	for _, k := range next.KeptOff {
		if slices.ContainsFunc(before.KeptOff, func(o keptOff) bool { return o.Name == k.Name }) {
			continue
		}
		reconcile.AddNote(ctx, reconcile.Warning(reconcile.ReasonComponentKeptOff, k.why()))
		s.logger().WarnContext(ctx, "platform component kept off: the cluster runs its own", "cluster_id", row.ID,
			"component", k.Name, "release", k.Release, "namespace", k.Namespace)
	}
	for _, a := range next.Adopted {
		if slices.ContainsFunc(before.Adopted, func(o adoptedInstall) bool { return o.Name == a.Name }) {
			continue
		}
		reconcile.AddNote(ctx, reconcile.Normal(reconcile.ReasonComponentAdopted, a.why()))
		s.logger().InfoContext(ctx, "platform component adopted: the platform takes the cluster's own release over", "cluster_id", row.ID,
			"component", a.Name, "release", a.Release, "namespace", a.Namespace, "by", a.By)
	}
	for _, w := range next.Elsewhere {
		if !slices.Contains(before.Elsewhere, w) {
			reconcile.AddNote(ctx, reconcile.Warning(reconcile.ReasonComponentKeptOff, w))
		}
	}
	if !before.Checked && len(next.NodeObjects) > 0 {
		reconcile.AddNote(ctx, reconcile.Normal(reconcile.ReasonComponentKeptOff, fmt.Sprintf(
			"the cluster came with %s: the platform never changes or deletes them", listNames(next.NodeObjects))))
	}
}

// withoutKeptOff is in without the kept-off components' entries. What
// requires one keeps the requirement: the cluster provides it (the walk
// has it as an external node, keptOffNodes; the apply orders nothing by a
// requirement that is not in the plan).
func withoutKeptOff(in component.PlatformInput, kept map[string]keptOff) component.PlatformInput {
	if len(kept) == 0 {
		return in
	}
	out := in
	out.Entries = slices.DeleteFunc(slices.Clone(in.Entries), func(e component.PlatformEntry) bool {
		_, ok := kept[e.Name]
		return ok
	})
	return out
}

// keptOffNodes are the graph's external nodes for the kept-off components:
// provided by the cluster, after the cluster itself.
func keptOffNodes(kept map[string]keptOff) []dag.Node {
	out := make([]dag.Node, 0, len(kept))
	for _, name := range slices.Sorted(maps.Keys(kept)) {
		out = append(out, dag.Node{Name: name, External: true, Requires: []string{component.ClusterNode}})
	}
	return out
}

// keptOffStates are the kept-off components' states as external nodes,
// read from their existing Helm releases: deployed is Ready, failed
// Failed, any other status (pending-install, pending-upgrade,
// uninstalling, ...) Progressing, gone Absent; Unknown when the workload
// cluster cannot be read. So what requires one waits while the cluster's
// own install is not deployed.
func (s *Reconciler) keptOffStates(ctx context.Context, row *model.Cluster, kept map[string]keptOff) map[string]dag.State {
	out := map[string]dag.State{}
	if len(kept) == 0 {
		return out
	}
	for name := range kept {
		out[name] = dag.Unknown
	}
	if s.deps.NodeGroupClients == nil {
		return out
	}
	c, err := s.deps.NodeGroupClients.Client(ctx, kube.TenantNamespace(row.TenantID), storedStatus(row).GetKubeconfigSecret())
	if err != nil {
		return out
	}
	var names []string
	for _, k := range kept {
		names = append(names, k.Release)
	}
	releases, err := existingReleases(ctx, c, names)
	if err != nil {
		return out
	}
	for name, k := range kept {
		out[name] = dag.Absent
		for _, r := range releases[k.Release] {
			if r.namespace != k.Namespace {
				continue
			}
			switch r.status {
			case helmDeployedState:
				out[name] = dag.Ready
			case helmFailedState:
				out[name] = dag.Failed
			default:
				out[name] = dag.Progressing
			}
		}
	}
	return out
}

// errKeptOff is why a kept-off component is not removed or deleted.
var errKeptOff = errors.New("kept off: the cluster runs its own install, which the platform never uninstalls")

// karpenterKeptOff is the node pass of a cluster whose NodeProvisioner is
// kept off (k): the platform pool is not applied. Its EC2NodeClass names
// the platform's node role and its NodePool relies on the platform's
// Karpenter (its controller role passes that node role, its interruption
// queue is the platform's); the cluster's own Karpenter has its own IAM
// and queue and cannot be relied on to serve them. The pool stays PENDING
// and says why, so what is placed on it waits with that reason.
func (s *Reconciler) karpenterKeptOff(ctx context.Context, row *model.Cluster, k keptOff) {
	holder, _ := ctx.Value(nodeGroupsKey{}).(*nodeGroupsHolder)
	if holder == nil {
		return
	}
	stored := storedStatus(row).GetNodeGroups()
	holder.r = &nodeGroupsResult{removed: recordedRemoved(stored)}
	if s.platformPoolOn() {
		holder.r.platformPool = recordedPool(stored, karpenterKeptOffMessage(k))
	}
}

// karpenterKeptOffMessage is the platform pool's message while the
// NodeProvisioner is kept off.
func karpenterKeptOffMessage(k keptOff) string {
	return fmt.Sprintf("not applied: %s is kept off (the cluster runs its own Helm release %s in %s), and the platform pool "+
		"needs the platform's own %s (its IAM role, node role and interruption queue)", k.Name, k.Release, k.Namespace, k.Name)
}

// foreignNodeObject is why the platform does not apply obj (its platform
// pool's NodePool or EC2NodeClass) on an imported cluster: the cluster
// has its own object of that name, without the platform's
// LabelManagedBy, which a server-side apply with ForceOwnership would take
// over. "" when it may apply it. A read error holds it too.
func (s *Reconciler) foreignNodeObject(ctx context.Context, c client.Client, row *model.Cluster, obj *unstructured.Unstructured) string {
	if !row.Imported {
		return ""
	}
	live := &unstructured.Unstructured{}
	live.SetGroupVersionKind(obj.GroupVersionKind())
	err := call(ctx, func(ctx context.Context) error {
		return c.Get(ctx, client.ObjectKeyFromObject(obj), live)
	})
	switch {
	case apierrors.IsNotFound(err) || meta.IsNoMatchError(err):
		return ""
	case err != nil:
		return "read " + objectRef(obj) + ": " + err.Error()
	case live.GetLabels()[crossplaneaws.LabelManagedBy] == crossplaneaws.ManagedByPlatform:
		return ""
	}
	return fmt.Sprintf("not applied: the cluster has its own %s, which the platform did not create and never changes or deletes",
		objectRef(obj))
}

// looseIAMWith adds the recorded IAM of kept-off component name to loose,
// never its Releases: a Release of its name would uninstall the cluster's
// own Helm release (the platform writes none for a kept-off component;
// this guards one that exists anyway). The IAM is what the platform wrote
// before the component was kept off.
func looseIAMWith(loose *removalComponent, p *platformRemoval, name string) *removalComponent {
	for _, c := range p.components {
		if c.name != name || len(c.iam) == 0 {
			continue
		}
		if loose == nil {
			loose = &removalComponent{name: ""}
		}
		loose.iam = append(loose.iam, c.iam...)
	}
	return loose
}
