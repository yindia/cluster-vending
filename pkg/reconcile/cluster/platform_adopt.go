package cluster

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/yindia/cluster-vending/pkg/component"
	"github.com/yindia/cluster-vending/pkg/crossplane"
	"github.com/yindia/cluster-vending/pkg/crossplane/sequence"
	"github.com/yindia/cluster-vending/pkg/dag"
	"github.com/yindia/cluster-vending/pkg/database/model"
	"github.com/yindia/cluster-vending/pkg/helmrel"
	"github.com/yindia/cluster-vending/pkg/reconcile"
)

// Adoption and re-checks of kept-off components (platform_existing.go),
// both asked through cluster retry (model.Retry):
//
//   - Adopt: the tenant hands a kept-off component's existing Helm release
//     to the platform, typically after removing it from the tool that
//     installed it. The entry moves from keptOff to adopted; from then on
//     the component is the platform's like any other. Its Release has the
//     release's name and namespace, so provider-helm upgrades the existing
//     release to the platform's chart, version and values, and uninstalls
//     it when the component or the cluster goes.
//   - Re-check (a retry naming a kept-off component, or a retry of
//     everything): whether the cluster's own release is still there is
//     read again. One that is gone is no longer kept off and the platform
//     installs its own in the same pass; one still there stays kept off,
//     and its import plan line and an event say it was checked again.

// adoptedInstall is a component once kept off whose existing release the
// platform took over: at At (RFC 3339), asked by By. Chart and Version are
// what it was adopted to.
type adoptedInstall struct {
	keptOff
	At string `json:"at"`
	By string `json:"by,omitempty"`
}

// why is the line the plan and the events say of a.
func (a adoptedInstall) why() string {
	return fmt.Sprintf("%s: adopted (asked by %s at %s): the existing Helm release %s in %s is upgraded to the platform's %s "+
		"and owned by the platform from then on (upgraded, removed and uninstalled with the cluster like any platform component)",
		a.Name, orAnonymous(a.By), a.At, a.Release, a.Namespace, chartPhrase(a.keptOff))
}

// KeptOffInstall is a component kept off a cluster because the cluster
// runs its own Helm release of it: what RetryCluster may adopt or check
// again.
type KeptOffInstall = keptOff

// KeptOffInstalls are the components kept off the cluster, as stored.
func KeptOffInstalls(row *model.Cluster) []KeptOffInstall {
	return slices.Clone(storedExisting(row).KeptOff)
}

// AdoptMessage is what adopting k does, as RetryCluster says it.
func AdoptMessage(k KeptOffInstall) string {
	return fmt.Sprintf("%s: the existing Helm release %s in %s will be upgraded to the platform's %s and owned by the platform "+
		"(upgrades, removal and the cluster's deletion uninstall it like any platform component)", k.Name, k.Release, k.Namespace, chartPhrase(k))
}

// RecheckMessage is what a retry does to kept-off k, as RetryCluster says
// it.
func RecheckMessage(k KeptOffInstall) string {
	return fmt.Sprintf("%s: kept off for the cluster's own Helm release %s in %s; checked again on the next pass: if it is gone the "+
		"platform installs its own, if not it stays kept off (cluster retry --adopt %s hands it to the platform)",
		k.Name, k.Release, k.Namespace, k.Name)
}

// chartPhrase is "chart karpenter 1.2.3", as far as k knows it.
func chartPhrase(k keptOff) string {
	switch {
	case k.Chart != "" && k.Version != "":
		return "chart " + k.Chart + " " + k.Version
	case k.Chart != "":
		return "chart " + k.Chart
	case k.Version != "":
		return "chart, version " + k.Version
	}
	return "chart"
}

func orAnonymous(by string) string {
	if by == "" {
		return "anonymous"
	}
	return by
}

// adoptExisting stores the pass's adoptions (retry's Adopt of a kept-off
// component) and the platform's chart of every kept-off component, and
// returns what is stored then. problem when it could not be stored.
func (s *Reconciler) adoptExisting(ctx context.Context, row *model.Cluster, in component.PlatformInput, retry *model.Retry) (existingInstalls, string) {
	stored := storedExisting(row)
	next := withPlatformCharts(adopting(stored, retry), in)
	var asked []string
	if retry != nil {
		asked = retry.Adopt
	}
	for _, name := range asked {
		if !slices.ContainsFunc(next.Adopted, func(a adoptedInstall) bool { return a.Name == name }) {
			s.logger().WarnContext(ctx, "adopt asked of a component that is not kept off: nothing to adopt", "cluster_id", row.ID, "component", name)
		}
	}
	if !existingChanged(stored, next) {
		return stored, ""
	}
	if err := s.recordExisting(ctx, row, next); err != nil {
		return stored, "what the check for existing Helm releases found could not be stored yet: " + err.Error()
	}
	s.noteExisting(ctx, row, stored, next)
	return next, ""
}

// adopting is e with every kept-off component retry adopts moved to
// Adopted.
func adopting(e existingInstalls, retry *model.Retry) existingInstalls {
	if retry == nil || len(retry.Adopt) == 0 {
		return e
	}
	out := e
	out.KeptOff, out.Adopted = nil, slices.Clone(e.Adopted)
	for _, k := range e.KeptOff {
		if !retry.Adopts(k.Name) {
			out.KeptOff = append(out.KeptOff, k)
			continue
		}
		k.Rechecked = ""
		out.Adopted = append(out.Adopted, adoptedInstall{keptOff: k, At: retry.At.UTC().Format(time.RFC3339), By: retry.By})
	}
	return out
}

// withPlatformCharts is e with each kept-off component's chart and version
// as the pass plans them (what an adoption would install).
func withPlatformCharts(e existingInstalls, in component.PlatformInput) existingInstalls {
	out := e
	out.KeptOff = slices.Clone(e.KeptOff)
	for i, k := range out.KeptOff {
		for _, entry := range in.Entries {
			if entry.Name != k.Name {
				continue
			}
			out.KeptOff[i].Chart = entry.Install.Main.Name
			if pin, ok := in.Pins[k.Name]; ok {
				out.KeptOff[i].Version = pin.Version
			}
		}
	}
	return out
}

// rechecking are the kept-off components retry checks again.
func rechecking(e existingInstalls, retry *model.Retry) map[string]keptOff {
	out := map[string]keptOff{}
	for _, k := range e.KeptOff {
		if retry.Has(k.Name) {
			out[k.Name] = k
		}
	}
	return out
}

// notChecked are the components the check for existing installs skips:
// the kept-off ones not checked again, and the adopted ones (the
// platform's: their release is the one it takes over).
func notChecked(e existingInstalls, recheck map[string]keptOff) map[string]bool {
	out := map[string]bool{}
	for _, k := range e.KeptOff {
		if _, again := recheck[k.Name]; !again {
			out[k.Name] = true
		}
	}
	for _, a := range e.Adopted {
		out[a.Name] = true
	}
	return out
}

// withoutKeptOffNames is e without the kept-off entries of names: they
// are kept off again only if the check finds them again.
func withoutKeptOffNames(e existingInstalls, names map[string]keptOff) existingInstalls {
	if len(names) == 0 {
		return e
	}
	out := e
	out.KeptOff = slices.DeleteFunc(slices.Clone(e.KeptOff), func(k keptOff) bool {
		_, ok := names[k.Name]
		return ok
	})
	return out
}

// markRechecked is e with each rechecked component found again marked
// with the retry's time.
func markRechecked(e existingInstalls, recheck map[string]keptOff, retry *model.Retry) existingInstalls {
	if len(recheck) == 0 {
		return e
	}
	out := e
	out.KeptOff = slices.Clone(e.KeptOff)
	for i, k := range out.KeptOff {
		if _, ok := recheck[k.Name]; ok {
			out.KeptOff[i].Rechecked = retry.At.UTC().Format(time.RFC3339)
		}
	}
	return out
}

// noteRechecked are the events of the re-checks: still kept off, or no
// longer.
func (s *Reconciler) noteRechecked(ctx context.Context, row *model.Cluster, recheck map[string]keptOff, next existingInstalls) {
	for _, name := range slices.Sorted(maps.Keys(recheck)) {
		k := recheck[name]
		if slices.ContainsFunc(next.KeptOff, func(o keptOff) bool { return o.Name == name }) {
			reconcile.AddNote(ctx, reconcile.Normal(reconcile.ReasonComponentKeptOff, fmt.Sprintf(
				"%s: still kept off after the retry: the cluster's own Helm release %s in %s is still there", name, k.Release, k.Namespace)))
			continue
		}
		reconcile.AddNote(ctx, reconcile.Normal(reconcile.ReasonComponentKeptOff, fmt.Sprintf(
			"%s: no longer kept off: the cluster's own Helm release %s in %s is gone; the platform installs its own", name, k.Release, k.Namespace)))
		s.logger().InfoContext(ctx, "platform component no longer kept off: the cluster's own release is gone", "cluster_id", row.ID,
			"component", name, "release", k.Release, "namespace", k.Namespace)
	}
}

// keptOffGate is the walk-off ReleaseGate that holds a component requiring
// a kept-off component back while the cluster's own release of it is not
// deployed, as the walk does (its reason: "waiting for base
// (Progressing)"). A Release that is already as rendered is left to
// inner.
func (s *Reconciler) keptOffGate(ctx context.Context, row *model.Cluster, in component.PlatformInput, kept map[string]keptOff, gate *helmGate,
	inner func(context.Context, *unstructured.Unstructured) sequence.Decision) func(context.Context, *unstructured.Unstructured) sequence.Decision {
	if len(kept) == 0 {
		return inner
	}
	var states map[string]dag.State
	waits := map[string]string{}
	for _, e := range in.Entries {
		for _, r := range e.Requires {
			if _, ok := kept[r]; !ok {
				continue
			}
			if states == nil {
				states = s.keptOffStates(ctx, row, kept)
			}
			if st := states[r]; st != dag.Ready {
				waits[e.Name] = fmt.Sprintf("%s (%s)", r, st)
				break
			}
		}
	}
	if len(waits) == 0 {
		return inner
	}
	return func(ctx context.Context, release *unstructured.Unstructured) sequence.Decision {
		if why := waits[release.GetLabels()[crossplane.LabelComponent]]; why != "" && !gate.asRendered(ctx, release) {
			return sequence.Decision{Hold: why}
		}
		if inner == nil {
			return sequence.Decision{}
		}
		return inner(ctx, release)
	}
}

// asRendered reports whether release's live Release has its digest.
func (g *helmGate) asRendered(ctx context.Context, release *unstructured.Unstructured) bool {
	g.load(ctx)
	g.mu.Lock()
	defer g.mu.Unlock()
	live := g.live[release.GetName()]
	return g.err == nil && live != nil && live.Digest != "" && live.Digest == release.GetAnnotations()[helmrel.DigestAnnotation]
}
