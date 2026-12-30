# PROP-08: Components as a DAG, executed by a generic walker

| | |
|---|---|
| Status | Draft (2026-12-28) |
| Author | `<author>` |
| Date | 2026-12-28 |
| Reviewers | `<reviewers>` |
| Related | [architecture.md](../architecture.md): Platform components, Components and the catalog, Helm operations, Deletion; [PROP-03](PROP-03-component-placement.md) (phases, the platform pool); [PROP-06](PROP-06-argocd-component-delivery.md) (Argo CD: not now, a later engine behind the same interface) |

## 1. Summary

Everything installed on a cluster becomes a `ComponentDefinition` in YAML, a node of one DAG: the EKS
add-ons, the Helm releases and the native Kubernetes objects. Each node names what it `requires`.
Those edges are the only order there is: the code adds none, and it holds no install order of its own.

The cluster's infrastructure (network, EKS cluster, default managed node group, cluster IAM) stays
with its own pipeline (`pkg/crossplane/aws` rendering, `pkg/crossplane/sequence` applying), as today.
It appears in the graph as two **external** nodes, `cluster` and `system-nodes`. The walk observes
them and never creates or deletes them, and components order themselves against them in YAML
(`requires: [system-nodes]`).
Two more external nodes came later: `platform-pool` (§4.4) and `pod-identity-agent`, the cluster's
`eks-pod-identity-agent` Addon. A definition whose IAM role is reached through Pod Identity requires
`pod-identity-agent` without naming it: the graph adds the edge from its role (its cloud resources
node does not get it). The Helm gate holds such a component's charts on the same Addon.

The walker is generic. Each reconcile, it reads every node's status through its kind's backend and
acts on every node whose requirements are all Ready: it creates the Absent ones, updates the
OutOfDate ones, and waits for the ones in progress. So it moves from one step to the next only once
that step succeeded, and nodes that do not depend on each other go in parallel. Uninstall is the same
walk in reverse: a node is deleted once nothing present requires it, and what it requires waits
until it is gone.

Every install kind provides the same four methods, and a factory picks the engine for each kind:

```go
type Backend interface {
    Status(ctx, Target, Component) (Status, error) // Unknown, Absent, Progressing, Ready, OutOfDate, Failed
    Create(ctx, Target, Component) error
    Update(ctx, Target, Component) error
    Delete(ctx, Target, Component) error
}
```

| Install kind | What it is | Engine now | Later (same interface, not built now) |
|---|---|---|---|
| `addon` | the cloud's add-on of the cluster: on AWS an EKS add-on | `crossplane` (`eks.Addon`, as today) | another cloud's add-on API: one more engine |
| `helm` | a Helm release in the workload cluster | `crossplane-helm` (provider-helm `Release`, as today) | `argocd` (PROP-06) |
| `manifests` | Kubernetes objects in the workload cluster | `apply` (server-side apply through the workload kubeconfig, as the Karpenter pools today) | `crossplane-kubernetes` (provider-kubernetes `Object`) |
| `crossplane` | a component's own managed resources in the management cluster (a bucket, a queue) | `crossplane` (through `pkg/crossplane/sequence`) | none needed; not used by the shipped catalog yet |

Adding a component is adding a YAML file, and removing one is deleting it. Neither touches the
walker; Go changes only for a new install kind or engine.

## 2. How it works today

Checked against `main` (2026-12-28).

- **Ordering is re-derived five times.** `requires` is topo-sorted (`release.UpgradeOrder`,
  `pkg/release/catalog.go:173`) and stable-sorted by `sequence` (`component.PlatformComponents`,
  `pkg/component/management.go:265`). The same order is re-implemented by the Helm gate
  (`helm_gate.go`), release moves (`component.MoveOrder`), catalog changes (`catalogOrder`,
  `catalog_change.go:260`) and deletion (`definitionOrder`, `delete_stage.go:92`).
- **Only Helm is a component.** `spec.install` allows `helm` alone (CEL, `component_types.go:269`).
- **EKS add-ons are a separate path.** Their catalog is `pkg/crossplane/aws/addons.yaml`; they are
  rendered with the cluster (`addons.go`), released in the node groups' wave, watched by
  `watchAddons`, and deleted in stage 6.
- **Native objects are hard-coded.** The platform pool's `NodePool`/`EC2NodeClass` are applied from Go
  (`nodegroups.go:336`). "The platform pool is Ready" is a phase inferred from `${platform.*}`
  placeholders (`phase.go`, `platform_pool_gate.go`).
- **The pass order is Go**: `installPlatform`, then node groups, then `installTenant`
  (`reconcile.go:100`). **Deletion is seven fixed stages** (`delete.go:46`).

## 3. Goals and non-goals

### Goals

1. **One graph, one walker** for components. Create, update and delete all take their order from
   the DAG: install, uninstall, Kubernetes upgrades, release moves and catalog changes. There is no
   second ordering.
2. **Every edge is in YAML.** The code adds no implicit edges; the infrastructure is two named
   external nodes that components require explicitly.
3. **Every kind has the same four methods**, Create, Update, Delete and Status, behind a factory. A
   new engine (Argo CD) is a backend, not a change to the walker.
4. **Existing clusters keep their behaviour**: the same objects with the same names, in the same order
   where the graph says so. Nothing is reinstalled.

### Non-goals

- **The cluster's infrastructure as components.** Network, EKS, node groups and cluster IAM stay in
  their tested pipeline. Moving them into YAML would take templating (one subnet per zone), outputs
  between nodes and import adoption, to replace code that works. Decided 2026-12-28 (section 6).
- Argo CD. It stays a later engine (PROP-06); only the seam is built.
- A general workflow engine. Nodes have no steps, loops or conditions of their own; a component's
  internal parts stay ordered inside its backend (a chart's CRDs before the chart, as today).

## 4. Design

### 4.1 The component YAML

`spec.install` holds exactly one of `addon`, `helm`, `manifests` or `crossplane`, and `requires` is
the edge list. A bundle (`includes`) is a node with nothing of its own: it is Ready once its members
are, so `requires: [addons]` means every member of the `addons` bundle.

```yaml
# EKS add-ons, together, on the default node group (made right after the cluster).
metadata: {name: vpc-cni}
spec:
  provider: aws
  management: Platform
  namespace: kube-system
  requires: [system-nodes]
  install:
    addon:
      name: vpc-cni
      configuration: {enableNetworkPolicy: "true", nodeAgent: {enabled: true}}
---
metadata: {name: addons}
spec:
  management: Platform
  includes: [vpc-cni, kube-proxy, coredns, eks-pod-identity-agent, aws-ebs-csi-driver]
---
# A Helm release: the node provisioner, once every add-on is Ready.
metadata: {name: karpenter}
spec:
  management: Platform
  role: NodeProvisioner
  namespace: kube-system
  requires: [addons]
  install:
    helm: {repository: oci://public.ecr.aws/karpenter, chart: karpenter}
---
# Kubernetes objects: the platform pool, once Karpenter is Ready.
metadata: {name: platform-pool}
spec:
  management: Platform
  requires: [karpenter]
  install:
    manifests:
      objects:
        - {apiVersion: karpenter.k8s.aws/v1, kind: EC2NodeClass, metadata: {name: platform}, spec: {role: "${cluster.karpenterNodeRole}", ...}}
        - {apiVersion: karpenter.sh/v1, kind: NodePool, metadata: {name: platform}, spec: {...}}
---
# Charts on the pool require it, explicitly.
metadata: {name: istiod}
spec:
  management: Platform
  requires: [istio-base, platform-pool]
  install:
    helm: {repository: https://istio-release.storage.googleapis.com/charts, chart: istiod}
```

What changes in the API:

- **`spec.install`**: `addon`, `manifests` and `crossplane` join `helm` (CEL: exactly one).
- **`spec.sequence`**: removed, and so are `role`'s ordering effect and the phases inferred from
  placeholders. Each becomes a `requires`. `--check` refuses a component whose values use
  `${platform.*}` without (transitively) requiring the component that makes the platform pool.
- **Placeholders** stay as today (`${cluster.*}`, `${region}`, `${tenant.*}`, `${platform.*}`): the
  cluster's pipeline provides them, so no outputs pass between nodes.

Versions keep their sources: charts from the `Release` (`release.yaml`); add-ons from EKS for the
cluster's minor, or the tenant's pin. `manifests` and `crossplane` objects are part of the
definition, so changing them is a catalog change.

### 4.2 The walker (`pkg/dag`, built)

Pure code, no cluster calls. `Build([]Node)` refuses unknown requirements, cycles, duplicates,
self-requirements, empty bundles, a node both external and a bundle, and an external node requiring
a component (the infrastructure never waits for a component). It adds no edges.

```go
type Node struct { Name string; Requires []string; Bundle, External bool }

func (g *Graph) Install(observed map[string]State) Step   // towards every node Ready
func (g *Graph) Uninstall(observed map[string]State) Step // towards every component Absent

type Step struct {
    Create, Update, InProgress, Delete, Waiting, Blocked, Failed, Unknown []string
    Done bool
}
```

The walker keeps no cursor. Each reconcile calls `Status` on every component, takes the external
nodes' state from the cluster's pipeline, asks the graph for the step, and calls `Create`, `Update`
or `Delete` on the nodes in it. A restart, an edit or a failure is just a different set of
observations.

- **Install and update**: a node acts once everything it requires, directly or not, is Ready. If it
  is Absent it is created; if it is OutOfDate (a new chart or add-on version, an edited object) it is
  updated. The changed nodes of an upgrade or catalog change therefore go in DAG order, with no
  separate "change" walk. A Progressing node holds its dependents. A Failed node stops only its own
  branch.
- **Uninstall**: a present component is deleted once no present component requires it, directly or
  through a bundle. So the add-ons go after everything that runs on them. The cluster's pipeline
  deletes the node group, cluster and network once the walk is done (`Done`).
- **External nodes** are never in `Create`, `Update` or `Delete`. When they are not Ready (the
  cluster is still being made, or the node group is upgrading), they and what requires them wait.
- **Unknown is the zero state.** A node whose status could not be read, or that the caller left out,
  is `Unknown`, never `Absent`. Nothing that requires it is created, nothing it requires is deleted,
  and it is neither created nor deleted itself. A `Status` error means `Unknown`.
- **Failed is not retried by the walk.** A failed create, update or delete is reported in `Failed`
  and holds its branch. The loop owns the retry, the same for every kind
  (`backend.Retry`, built):
  - It keeps a node's failures in the owner's status: attempts, the next retry, give-up and the
    last error.
  - It backs off 1m, 2m, 4m… up to the cap (30m), with up to 25% added at random.
  - It gives up after 5 counted failures in a row. An error an engine wraps as `Transient`
    (unreachable, throttled) backs off but does not count.
  - A new spec digest starts over, and `cluster retry` clears it.
  - `Step.Hold(due)` moves the nodes not due yet from `Create`, `Update` and `Delete` to
    `BackingOff`.

  These are today's Helm defaults (`--helm-backoff-max`, `--helm-max-failures`).
- **Gates** (the channel, tier and maintenance window of upgrades, and the platform freeze) stay
  where they are. They decide when the controller may act; the graph decides in what order.

A property test over random graphs and observations checks that the walk never acts out of order.

### 4.3 Backends and the factory

Where the code goes, following the layering in architecture.md (logic packages make no cluster
call; engines sit next to the code they wrap):

| Package | What | Calls a cluster |
|---|---|---|
| `pkg/dag` | The graph and the walk. **Built.** | No |
| `pkg/component` (`graph.go`) | Definitions plus `Infrastructure()` to the graph. **Built.** | No |
| `pkg/component/backend` | The contract only: `Kind`, `Engine`, `Status`, `Backend`, `Registry`, `Factory`. **Built.** | No |
| `pkg/crossplane/backend` | The engines over the management cluster. `addon` takes the `eks.Addon` rendering and pod identity from `pkg/crossplane/aws`; `crossplane-helm` takes the provider-helm `Release` rendering plus `pkg/helmrel`; `crossplane` goes through `pkg/crossplane/sequence`. | Management |
| `pkg/kube/apply` | The `apply` engine: server-side apply through the workload kubeconfig. | Workload |
| `pkg/reconcile/walk` | The loop: Status → `dag.Install`/`Uninstall` → Create/Update/Delete, the per-node retry, and the step in the owner's status. | Through backends |

- **`Registry`**: engines are registered per kind. **`NewFactory(registry, engines, deps)`** builds
  every kind's backend with the engine that platform config `components.engines` names, or the
  default. A kind with no such engine is refused at startup.
- **Contract rules**, enforced by `backendtest` (built): an engine's package calls
  `backendtest.Run(t, harness)` over its own fake world, and must pass before the walk uses it.
  - A component never created is Absent.
  - Create makes it Ready once the world settles, and Create twice is harmless.
  - A changed component is OutOfDate, Update makes it Ready, and Update twice is harmless.
  - Delete makes it Absent. Deleting it again, or deleting one never created, is not an error.
  - On a target the engine cannot reach, Status is Unknown: never Absent, never Ready.
  - No method changes the component it is given.
  - Calls for different components may run at the same time.
  - Update of a Failed component tries again, even with the same spec, because that is how the
    walk retries.

  `backendtest.Memory` is a reference engine that passes. The suite's own tests check that it
  catches engines that break each rule, and the walk loop's tests use `Memory` as their fake.
- **What moves into engines, unchanged**: provider-helm rendering, CRD charts, companions,
  stuck-release recovery (`crossplane-helm`); the `eks.Addon` rendering, pod identity and hooks
  (`addon`); the `NodePool` apply (`apply`). The walker knows none of it.
- **`cloudResources`** (a component's IAM role) stays a definition field, and is its own node:
  `component.Graph` adds `<name>/cloud-resources` for every non-bundle definition with an IAM role.
  That node requires only `cluster` (an IRSA role trusts the cluster's OIDC provider, a pod identity
  association names the cluster), and the definition requires it, so the role is made while the
  charts still wait for their nodes and the charts wait for the role, as today. It is a `crossplane`
  component (`crossplanebackend.FromIAMPlan`): `Objects` are `ComponentIAMResources` in creation
  order (policy, role, attachments, associations, Usages), deleted in reverse. The `crossplane`
  engine is generic over managed objects: it creates each once the one before is Ready and reads
  the component's state from theirs. `Owns` (every kind the IAM can render, in either access mode)
  and `Selector` (the component's labels, which every object carries) let it delete an object the
  plan dropped. An IRSA plan is refused until the OIDC provider's ARN is known, rather than rendered
  without its role.
- **Concurrency comes from the graph.** The walker hands engines every node of the step, which
  replaces the Helm gate's "one Helm operation per cluster" check.

### 4.4 Safety requirements for the loop and the checks

1. **A removed definition keeps its edges until its uninstall is done** (`pkg/reconcile/walk`). The
   in-use finalizer already keeps the object; the loop builds the graph from every definition the
   cluster has or still has installed, so a removed one is uninstalled in DAG order.
2. **Components are anchored to the infrastructure** (`controller --check` and the `Valid`
   condition). Every add-on requires `system-nodes`, so none is created before the node group. A
   definition cannot use an infrastructure node's name; `Build` already refuses that as a duplicate.
   Karpenter is required: `--check` refuses a catalog that does not have exactly one enabled
   Platform NodeProvisioner (by `spec.role`, or the shipped name for a definition stored before
   it). In the graph the external node `platform-pool` requires that NodeProvisioner.
   `component.Graph` adds the edge from the definition's role, not from a name in ordering code.
   So what runs on the pool waits for Karpenter through the pool, and while the pool is present
   the reverse walk does not remove Karpenter or what it requires. An external node may require a
   component (not a bundle). On uninstall a present one, or an Unknown one, holds what it
   requires. A graph whose definitions have no NodeProvisioner has no such edge.

### 4.5 Multi-cloud

The components are cloud-neutral: `helm` and `manifests` do not name a cloud, and `provider:` on a
definition selects which clusters get it. A new cloud brings its own infrastructure pipeline, which
makes the `cluster` and `system-nodes` nodes, and its add-on engine if it has an add-on API.

### 4.6 Add-ons and the tenant API

The five default add-ons become Platform components and the seven optional ones Tenant components.
`Cluster.spec.aws.addons` stays the tenant's input: naming an optional add-on there enables it, a
version pins it, and its configuration is merged under the locked one. The CLI, console and update
masks do not change.

### 4.7 Deletion

| Today | With the DAG |
|---|---|
| 1. Load balancers (workload API) | Stays first: they are not components, workloads made them. |
| 2–5. Tenant components, platform components, Karpenter pools, Karpenter (and the cloud sweep right after) | The reverse walk. Pools go before `karpenter`, which they require; the `apply` engine's `Delete` waits until their nodes are gone. |
| 6. Add-ons | The reverse walk: they go after everything that requires the `addons` bundle. |
| 7. Node group, cluster, network | Stays with the cluster's pipeline, once the walk is `Done`. |

The rules for an unreachable cluster (let Releases go without an uninstall) stay a backend matter.
When the target is unreachable, `Delete` orphans; the walker does not change.

Status (step 4d-2b): with `--component-walk=on`, stages 3 and 5 are the reverse walk over the
platform components (`walk_delete.go`); stages 1, 2, 4, 6 and 7 are unchanged. The pools are not
a component yet, so they are the external node `platform-pool`, which requires the NodeProvisioner
(§4.4). The walk runs over every platform component in both stages. In stage 3 the pool is
present, so Karpenter and what it requires (its IAM) wait. The stage is done once only what the
pool holds is left. Stage 4 then removes the pools and waits for their nodes. In stage 5 the walk
sees the pool Absent and removes the rest (Karpenter's chart, then its IAM), and the cloud sweep
follows. With no NodeProvisioner in the catalog at deletion time, the shipped name (`karpenter`)
plays the role, so Karpenter never goes before the pools.

### 4.8 Components the cluster already runs

An imported cluster may already run a catalog component under the platform's
own Helm release name and namespace, for example a Terraform install of
Karpenter in `kube-system`. provider-helm finds a release by name, so the
platform's Release would adopt that install and later uninstall it. Such a
component is kept off until the tenant changes it with `cluster retry`. It is found before its first Release is
written, by reading the cluster's Helm storage, and stored with the cluster
(docs/architecture.md, takeover). The walk treats it as provided by the
cluster:

- It is not in `Desired` or `Removed`, and it is never handed to an engine. The
  walk's removal keeps it, and the reverse walk of a deletion leaves it out. A
  removal and a deletion only delete IAM the platform recorded for it, never a
  Release.
- It is an external node of the graph, so what requires it is still walked. Its
  state is read from the existing release's latest revision: `deployed` is
  Ready, `failed` Failed, any other status Progressing, no release Absent, and
  an unreadable cluster Unknown. So what requires it waits until the cluster's
  own install is deployed. With the walk off the Helm gate holds what requires
  it the same way, with the walk's reason ("waiting for karpenter
  (Progressing)").
- A kept-off NodeProvisioner takes the platform pool with it. The pool is not
  applied, because its node class and NodePool rely on the platform's Karpenter
  IAM and queue. `platform-pool` stays not Ready, with the reason, and what is
  placed on it waits.
- `cluster retry` checks a kept-off component again: one whose release is gone
  is a platform component again in the same pass. `cluster retry --adopt
  <name>` moves it from `keptOff` to `adopted`: from then on it is an ordinary
  node, written by its engine over the existing release (provider-helm
  upgrades it), removed and deleted like any other. Adopting a kept-off
  NodeProvisioner unblocks the platform pool.

## 5. Migration

Each phase is one change on `main` that keeps behaviour, with the existing tests green. Pure packages
come first and the controller last.

1. **Built:**
   - `pkg/dag`: the graph, validation, Install/Uninstall and external nodes.
   - `pkg/component.Graph` and `Infrastructure()`, with a test that the shipped catalog is a graph.
   - `pkg/component/backend`: Backend, Registry, Factory.
2. **Built:** per-node retry state (`backend.Retry`, `Step.Hold`) and **`backendtest`**, the
   conformance suite every engine passes, with the `Memory` reference engine.
3. **Built:** `pkg/reconcile/walk` (one pass: mixed install and removal, retries, `RequeueAfter`)
   and the `crossplane-helm` engine in `pkg/crossplane/backend`. The engine renders through
   `PlatformPlan.ComponentReleases` (golden-tested identical to `PlatformSet`), chains the CRDs
   Release before the chart, and retries a failed Release with today's `retried-at` nudge.
   Transient and chart errors are `Transient`.
4. **The walker drives Helm components.** Before the switch, these move out of
   `pkg/reconcile/cluster`:
   - writing the rollout mark, which the engine only reads;
   - lifting the platform's own pause and backoff annotations, which `backend.Retry` replaces;
   - stuck-release recovery and failed-hook cleanup, which run before a retry nudge;
   - the component IAM (`cloudResources`) and its Usages;
   - one copy of the Release-detail and workload readers. They now exist twice; the reconciler
     should use the engine's.

   The order is in the YAML already: the external node `platform-pool` (Karpenter's NodePool and
   EC2NodeClass, still applied by the cluster's pipeline, which reports it Ready only once Karpenter
   is) requires `system-nodes`; Karpenter requires `system-nodes`, and every definition placed with
   `${platform.*}` requires `platform-pool`. `--check` refuses an install that does not reach
   `system-nodes`, a `${platform.*}` one that does not reach `platform-pool`, and a NodeProvisioner
   that does. A component edge to `karpenter` is not added yet: the old path
   (`component.PlanPlatform`, `PlanTenant`) reads component edges and would leave a component out
   whenever Karpenter is (a cluster without IRSA). Instead `platform-pool` requires the
   NodeProvisioner in the graph (§4.4), which only the walk reads.

   **4a, built:** `--component-walk=shadow` plans the walk next to the gate, writes nothing and
   logs where the two differ. **4c:** the shadow walks each component's cloud resources node too.
   A component whose plan has no IAM while its definition asks for a role (or the reverse), or whose
   IRSA plan has no OIDC provider ARN, is not comparable, with what requires it. The gate's reading
   of the node is `componentIAMFailure` (Failed or not) and its order the chart, held until the
   attachments are Ready: a chart written while the node is not Ready is an order disagreement, a
   Failed read by one side only a state one. Until the `crossplane` engine is registered the node is
   Unknown ("no engine"), which is by design, not a disagreement.

   **4d** is the switch, in two steps, because the store inventory, component removal, deletion
   and the cross-component Usages all hang off today's `PlatformSet` apply.

   **4d-1, built: `--component-walk=on`, the walk decides, the apply writes.** Each pass builds
   the walk's input as the shadow does and runs `walk.Run` before `PlatformSet` is applied,
   through a recorder over the real engines (`walk_recorder.go`): `Status` is the engine's (a
   helm component also judged by the reconciler's rollout), `Create`/`Update` of a helm
   component only permit the apply to write its Releases this pass, of a cloud resources node
   they do nothing (the apply writes the IAM, as today), the `Update` of a node read Failed (the
   walk's retry) also goes to the engine for its retry nudge, and `Delete` is refused: no
   component is in `Removed`. The `ReleaseGate` writes a Release when its component was
   permitted and its digest is not the live one; `PlatformSet` orders by `requires` only
   (`OrderByRequires`). Release moves and catalog changes stay upstream of the apply and keep
   one changed component at a time. A component that is not comparable this pass is not
   written and says why. The walk owns the retries of platform components: the backoff pause,
   failed-hook cleanup and automatic stuck-release recovery are off for them, a pause the
   backoff set before is lifted once, and `cluster retry --component` clears the walk's retry
   and still recovers a stuck release. The retries are kept per node in the status
   (`PlatformComponent.walk_retries`: node, key, attempts, counted failures, next retry, last
   error; given up once counted reaches `--helm-max-failures`), repeated in the component's own
   attempts and next-retry fields for the console and the requeue (`PlatformRetryAt`).
   Inventory, status, events, describe, removal, deletion and tenant components are unchanged.

   **4d-2a, built: the engines write.** With `--component-walk=on` the recorder hands `Create`,
   `Update` and `Delete` to the real engines: the `crossplane-helm` engine writes a platform
   component's Releases and the `crossplane` engine its IAM (policy, role, attachments, pod
   identity associations, the IAM Usages), as `FromPlan`/`FromIAMPlan` render them, with the same
   names, labels, annotations, specs and field owner as `PlatformSet`, so a cluster installed with
   the walk off is adopted without a delete, a Helm upgrade or a spec change, and can go back to
   off. The retry of a failed node is the engine's real `Update`; only a helm component whose
   change waits its turn in the catalog change is not written (its retry is the engine's nudge).
   `PlatformSet` is still applied, reduced: its `ReleaseGate` and `IAMGate` (`walk_on.go`) record
   what the engines wrote (`Skip`) and write no Release or IAM of a walked node; it still writes
   the cross-component Usages (attachment before release, requires, release before release) and,
   as in 4d-1, the IAM of a component the walk cannot compare this pass or of a pass whose walk
   could not run. The store inventory (`OwnerClusterComponents`) stays the source the status,
   describe, takeover, deletion stages and the switch back to off read: the apply still records
   every object, and a wrapper (`walkInventory`) keeps it from deleting what the walk owns (an
   object of a walked node, of a component no longer planned, a Usage while an uninstall runs)
   and forgets an object once it is gone. The walk's `Removed` (`walk_removed.go`) are the
   platform components the cluster has (store records, Releases of a platform definition) that
   the plan no longer has, read back from their live objects (`backend.FromReleases`,
   `backend.FromRemovedIAM`) and deleted in reverse graph order, chart before cloud resources.
   Nothing is removed when the plan is partial, nothing is walked, the catalog, the store or the
   Releases cannot be read, the component's definition is gone from the catalog, its change waits
   in the catalog change, or a staying component requires it; a component not comparable this
   pass is still planned, so it is never removed.

   **4d-2b, built: the engines write the Usages, and the walk deletes.**

   *Usages.* With `--component-walk=on`, a platform component's `crossplane-helm` engine writes
   every Usage whose user (`spec.by`) is one of its Releases: release before release within the
   component, its first Release before its attachments, and its first Release before the last
   Release of every lower sequence and every component it requires. The Usages come from
   `PlatformPlan.ComponentUsages` and `backend.WithUsages`, with the same names, labels and specs as
   `PlatformSet`, so an off cluster switched to on adopts them in place. The engine finds them by
   `spec.by`, not by a new label. It lists them in its inventory and prunes the ones it no longer
   renders. In its `Delete`, it releases the ones whose user is gone. A Usage belongs to its user
   because Kubernetes collects a Usage together with its user. `PlatformSet` is still applied in
   reduced form: its `ReleaseGate`, `IAMGate` and `UsageGate` record what the engines wrote
   (`Skip`), so the store inventory (`OwnerClusterComponents`) stays complete for status, describe,
   takeover, deletion and the switch back to off. It writes only the objects of a component the
   walk does not walk this pass (not comparable, or the walk could not run). The IAM Usages
   (attachment uses role and policy) are the `crossplane` engine's, as in 4d-2a.

   *Deletion.* Stages 3 and 5 of a cluster's deletion are the reverse walk (`walk_delete.go`).
   Desired is empty and Removed holds every platform component the cluster still has, read back
   from its live objects (`FromReleases`, `FromRemovedIAM`). The order comes from the definitions'
   requires, restricted to what is being removed, plus the edges that the live Usages between the
   components' Releases imply, so a component whose definition is gone keeps its place. The
   external node `platform-pool` requires the NodeProvisioner (§4.4). Stage 3 sees it present:
   the walk removes everything nothing present requires, and is done once only Karpenter and what
   it requires are left, held by the pool. Stage 4 (the pools and their nodes) runs unchanged.
   Stage 5 sees the pool Absent and removes the rest. A catalog without a NodeProvisioner falls
   back to the shipped name. No split is computed outside the graph. Every pass is worked out again from the store records and
   the live objects. No retry is carried between passes, so a deletion never gives up. Because the
   records stay until the end, the stages of the walk off finish the deletion if the flag is
   switched back. A read error of the catalog, a record, an object or the Usages fails the pass.
   Nothing is deleted on that pass.

   **4e (next).** The store inventory is fed from the engines' label inventories, and `PlatformSet`
   is no longer applied for platform components. Then these go: the gate's ordering
   (`helm_gate.go`), `platform_pool_gate.go`, the phase inference, `sequence` for platform
   components, the sequence-based deletion of stage 3 and `removeKarpenterChart`. Then
   `--component-walk` defaults to on.
5. **Add-ons as components**: the add-on engine, the definitions from `addons.yaml`, the `addons`
   bundle. The `eks.Addon` objects keep their names.
6. **The platform pool as `manifests`**: the `apply` engine in `pkg/kube/apply`.
7. **Uninstall by the reverse walk**; deletion stages 2 to 6 fold into it. Requires §4.4 (1).
   Status: stages 3 and 5 are folded in, with `--component-walk=on` only (4d-2b, §4.7). Stages 2
   (tenant components), 4 (the pools, once the platform pool is a `manifests` node, step 6) and
   6 (add-ons, step 5) are still to be folded in.
8. **Updates through the walk**: release moves, catalog changes and upgrades mark nodes OutOfDate.
   `MoveOrder`, `catalogOrder` and `definitionOrder` go.

## 6. Alternatives considered

- **Keep `sequence` beside `requires`.** Two orderings is today's problem.
- **Built-in roots with implicit edges** (every add-on silently requiring the nodes). That puts order
  back into code. The external nodes are named, and every edge to them is in YAML.
- **The infrastructure as `crossplane` components too.** Considered (2026-12-28) and left out. It
  needs templating for repeated objects, outputs between nodes and import adoption in YAML, or
  Crossplane Compositions per cloud, all to replace a tested pipeline. Revisit when a second cloud's
  infrastructure is built.
- **Argo CD now.** Out of scope by decision (2026-12-28); the factory keeps the door open.

## 7. Open questions

1. Should there be a per-cluster limit on the step's size? None for now (about 15 components).
2. Should `system-nodes` going OutOfDate (a node group upgrade) hold component updates? With the
   walk as designed it does, since dependents wait for Ready. That matches today's upgrade phase
   order.
