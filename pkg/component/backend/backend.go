// Package backend is what each install kind does to a component: create,
// update and delete it, and read its status. The DAG walk (pkg/dag) only
// decides which node to act on; a kind's backend knows how. Each kind has
// engines (how it is delivered), and a Factory gives every kind the backend
// of the engine the platform configures, so delivering a kind another way
// (a Helm release through Argo CD instead of provider-helm, Kubernetes
// objects through provider-kubernetes instead of a direct apply) is
// registering a backend and changing that setting: nothing else changes.
package backend

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/yindia/cluster-vending/pkg/dag"
)

// Kind is a component's install kind: what it is.
type Kind string

const (
	// KindCrossplane is Crossplane managed resources in the management
	// cluster: any cloud's objects (a VPC, an EKS cluster, an IAM role).
	KindCrossplane Kind = "crossplane"
	// KindAddon is a cloud's add-on of the cluster: on AWS an EKS add-on.
	KindAddon Kind = "addon"
	// KindHelm is a Helm release in the workload cluster.
	KindHelm Kind = "helm"
	// KindManifests is Kubernetes objects in the workload cluster.
	KindManifests Kind = "manifests"
)

// Kinds are every install kind.
func Kinds() []Kind { return []Kind{KindCrossplane, KindAddon, KindHelm, KindManifests} }

// Engine is how a kind is delivered.
type Engine string

const (
	// EngineCrossplane writes the objects as Crossplane managed resources.
	EngineCrossplane Engine = "crossplane"
	// EngineCrossplaneHelm writes a provider-helm Release.
	EngineCrossplaneHelm Engine = "crossplane-helm"
	// EngineApply server-side applies the objects through the workload
	// cluster's kubeconfig.
	EngineApply Engine = "apply"
)

// DefaultEngines are the engine of each kind when the platform's
// configuration names none.
var DefaultEngines = map[Kind]Engine{
	KindCrossplane: EngineCrossplane,
	KindAddon:      EngineCrossplane,
	KindHelm:       EngineCrossplaneHelm,
	KindManifests:  EngineApply,
}

// Status is a component as its backend observed it: a dag.State and, for
// anything but Ready and Absent, why.
type Status struct {
	State  dag.State
	Reason string
}

// Target is the cluster a component is on.
type Target struct {
	TenantID, ClusterID string
	// Prefix is the cluster's object-name prefix in the management cluster
	// (crossplaneaws.ClusterPrefix): what the names of its Crossplane
	// objects (a Helm Release, the Helm ProviderConfig) start with.
	Prefix string
	// Namespace is the tenant's namespace in the management cluster, where
	// the cluster's Crossplane objects are.
	Namespace string
	// Workload is a client of the workload cluster; nil while its API
	// cannot be reached or none is set up. An engine that cannot judge a
	// component without it (manifests) reports Unknown; one that can from
	// the management cluster alone judges with what it has (helm: a
	// deployed Release is Ready, its workloads are checked when it is set).
	Workload client.Client
}

// Component is a node of the cluster's graph as its definition renders
// for the cluster: placeholders filled, versions resolved.
// Backends only read it: Values and Objects are shared with the walk and
// with the other calls of the same reconcile, so an engine that must change
// one works on a copy (DeepCopy).
type Component struct {
	Name string
	Kind Kind
	// Namespace is where it goes in the workload cluster (helm, addon,
	// manifests).
	Namespace string
	// Version is the chart's (helm) or the add-on's (addon) version.
	Version string
	// Values are the chart's values (helm) or the add-on's configuration
	// (addon).
	Values map[string]any
	// Objects are the objects (crossplane, manifests), in the order they
	// are created: each once the one before it is Ready. They are deleted
	// in reverse.
	Objects []*unstructured.Unstructured
	// Owns are the kinds of object the component may have (crossplane,
	// manifests), whether Objects has one of them now or not; Selector
	// are the labels its objects carry. An object of these kinds with
	// these labels that Objects no longer has was the component's and is
	// deleted. Both are set together, or neither (nothing is pruned).
	Owns     []schema.GroupVersionKind
	Selector map[string]string
	// Helm is where a helm component's charts come from; nil for the
	// other kinds.
	Helm *HelmSpec
}

// HelmSpec is a helm component's charts. The main chart is installed as
// the Helm release Name, at Version, with Values.
type HelmSpec struct {
	Chart HelmChart
	// CRDs, when set, is a chart of the main chart's CustomResourceDefinitions,
	// installed before it at the same version and without values; the main
	// chart then skips its own crds/ directory.
	CRDs *HelmChart
	// Companions are installed after the main chart, in order.
	Companions []HelmCompanion
	// Timeout is how long each chart's workloads may take to roll out once
	// Helm deployed it; 0 is the engine's default.
	Timeout time.Duration
}

// HelmChart is where a chart comes from.
type HelmChart struct {
	// Repository is an https:// repository URL or an oci:// registry path.
	Repository, Name                 string
	InsecureSkipTLSVerify, PlainHTTP bool
}

// HelmCompanion is a chart installed after a component's main chart, as
// the Helm release Name, with its own version and values.
type HelmCompanion struct {
	Name    string
	Chart   HelmChart
	Version string
	Values  map[string]any
}

// Retrier is a Backend that can ask its delivery to try a Failed
// component again without writing its spec: what a caller that writes the
// spec itself (PROP-08 step 4d-1, today's applier) uses for the walk's
// retry instead of Update.
type Retrier interface {
	Retry(ctx context.Context, t Target, c Component) error
}

// Backend is what one engine does to a kind's components. Every method is
// idempotent: the walk calls them again on the next pass until the status
// says the step is done.
type Backend interface {
	// Status reads the component on the target: Absent, Progressing, Ready,
	// OutOfDate (exists, differs from c) or Failed. When it cannot tell
	// (an error, an unreachable target) it returns Unknown, never Absent:
	// the walk deletes nothing under an Unknown node.
	Status(ctx context.Context, t Target, c Component) (Status, error)
	// Create makes the component on the target.
	Create(ctx context.Context, t Target, c Component) error
	// Update makes the component on the target what c says.
	Update(ctx context.Context, t Target, c Component) error
	// Delete removes the component from the target.
	Delete(ctx context.Context, t Target, c Component) error
}

// Deps are what a backend is built with.
type Deps struct {
	// Management is the management cluster's client.
	Management client.Client
}

// Constructor builds an engine's backend.
type Constructor func(Deps) (Backend, error)

// Registry is the engines each kind has. The engines live next to what
// they wrap (pkg/crossplane/backend, the workload apply) and register
// themselves in the controller's setup; this package does no I/O.
type Registry struct {
	kinds map[Kind]map[Engine]Constructor
}

// NewRegistry is a registry with no engines.
func NewRegistry() *Registry { return &Registry{kinds: map[Kind]map[Engine]Constructor{}} }

// Register adds an engine of kind; one registered twice is an error.
func (r *Registry) Register(kind Kind, engine Engine, build Constructor) error {
	engines, ok := r.kinds[kind]
	if !ok {
		engines = map[Engine]Constructor{}
		r.kinds[kind] = engines
	}
	if _, dup := engines[engine]; dup {
		return fmt.Errorf("%s: engine %s is registered twice", kind, engine)
	}
	engines[engine] = build
	return nil
}

// constructor is kind's engine, or an error naming the ones registered.
func (r *Registry) constructor(kind Kind, engine Engine) (Constructor, error) {
	build, ok := r.kinds[kind][engine]
	if !ok {
		names := make([]string, 0, len(r.kinds[kind]))
		for _, e := range slices.Sorted(maps.Keys(r.kinds[kind])) {
			names = append(names, string(e))
		}
		return nil, fmt.Errorf("%s: no engine %q (registered: %s)", kind, engine, strings.Join(names, ", "))
	}
	return build, nil
}

// Factory is the backend of every kind, built once with the configured
// engines.
type Factory struct{ backends map[Kind]Backend }

// NewFactory builds the backend of every kind with its engine in engines,
// or its default one. A kind with no such engine registered is an error
// here, when the controller starts, not when a component first needs it.
func NewFactory(r *Registry, engines map[Kind]Engine, deps Deps) (*Factory, error) {
	f := &Factory{backends: map[Kind]Backend{}}
	for _, kind := range Kinds() {
		engine, ok := engines[kind]
		if !ok {
			engine = DefaultEngines[kind]
		}
		build, err := r.constructor(kind, engine)
		if err != nil {
			return nil, err
		}
		if f.backends[kind], err = build(deps); err != nil {
			return nil, fmt.Errorf("%s: engine %s: %w", kind, engine, err)
		}
	}
	for kind := range engines {
		if _, ok := DefaultEngines[kind]; !ok {
			return nil, fmt.Errorf("no install kind %s", kind)
		}
	}
	return f, nil
}

// For is the backend of kind.
func (f *Factory) For(kind Kind) (Backend, error) {
	b, ok := f.backends[kind]
	if !ok {
		return nil, fmt.Errorf("no install kind %s", kind)
	}
	return b, nil
}
