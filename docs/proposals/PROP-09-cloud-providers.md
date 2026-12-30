# PROP-09: Cloud providers behind a generic interface

| | |
|---|---|
| Status | Draft (2026-12-30) |
| Author | `<author>` |
| Date | 2026-12-30 |
| Reviewers | `<reviewers>` |
| Related | [PROP-08](PROP-08-component-dag.md) (§4.5 multi-cloud: the infrastructure makes the `cluster`, `system-nodes` and `platform-pool` external nodes; the add-on engine); [architecture.md](../architecture.md): Accounts, Networks, Clusters, Deletion |

## 1. Summary

The controllers call AWS directly: about 90 non-test files import `pkg/crossplane/aws` or
`pkg/cloud/aws`. This proposal puts the cloud behind a **provider**: a small set of capability
interfaces in `pkg/cloud`, a registry, and one implementation, `pkg/cloud/aws`, built from
today's code. The controllers keep what is generic (phases, the store, events, gating, freeze,
retries, the component walk) and ask the provider for the rest. GCP, Azure or an on-prem provider
can be added later as another implementation, without changing the controllers. Only AWS is
built now, and behaviour does not change.

## 2. How it works today

| Capability | AWS code | Callers | How AWS-specific the caller is |
|---|---|---|---|
| Account access and checks | `awscloud.Access`, `AccessChecker`, `crossplaneaws.ProviderConfig`, `pkg/cloudformation` | `reconcile/account`, `reconcile/access.go`, `server/tenant/onboarding.go`, CLI | High: IAM action lists, CloudFormation onboarding |
| Network | `NetworkPlan`, `NetworkSet`, `NetworkDeleteOrder`, `ImportedNetwork*`, `awscloud.NetworkDiscoverer` | `reconcile/network` (10 files), `pkg/network`, `server/network` | Medium: `status.go` reads upjet EC2 objects |
| Cluster | `ClusterPlan`, `ClusterSet`, `EKSActive`, `AfterActiveKinds`, adoption, `awscloud.ClusterDiscoverer` | `reconcile/cluster` (stage, upgrade, import, resolve), `pkg/cluster`, `server/cluster` | High: `stage.go:eksStatus` compares EKS's `ACTIVE`/`UPDATING` |
| Node groups and pools | `SystemNodeGroup`, `Pool*`, `Karpenter*`, `TaintPlan` | `reconcile/cluster/nodegroup*.go`, `platform_placement.go`, `platform_pool_gate.go` | High |
| Add-ons | `addons.yaml`, `addon_catalog.go`, `addons.go` | the cluster render, `resolve.go`, `server/cluster/versions.go` | High, but isolated in the render |
| Workload identity | `ComponentIAMPlan`, `ComponentIAMSet`, `OIDCProvider*` | `crossplane/backend/from_iam.go`, `shadow_oidc.go`, `pkg/component` placeholders | High: IRSA and Pod Identity |
| Workload access | `KubeconfigSecretName`, `LiveReaderObjects` | `reconcile/workload.go`, `pkg/live`, `pkg/management` | Medium: in the end, a Secret with a kubeconfig |
| Versions | `awscloud.VersionRequest`, `AddonVersionRequest` | `resolve.go`, `controller/release_*.go` | Medium |
| Deletion | `ClusterDeleteStage`, `awscloud.SweepCluster`, `ReleaseKarpenterRole` | `reconcile/cluster/delete*.go` | High: ENI/ELB sweep, instance profiles |

About 40% of those imports are not AWS at all: the provider-helm `Release` rendering and readers
(`HelmReleaseGVK`, `PlatformSet`, `PlatformComponentPlan`, ...) and neutral labels and annotations
(`ExternalNameAnnotation`, `AdoptionAnnotation`, `LabelManagedBy`, `ManagedObjects`) happen to
live in `pkg/crossplane/aws`.

The API already treats the cloud as a choice of one: `CloudAccount.spec.aws` with the rule
"exactly one provider must be set", and the `CloudProvider` enum (`aws`, `gcp`, `azure`) on
component definitions.

## 3. Goals and non-goals

Goals:

1. The controllers (`pkg/reconcile/**`, `pkg/controller`) import no cloud-specific package; a test
   enforces it.
2. Adding a cloud is adding a package that implements the capabilities it supports and registers
   itself. An on-prem provider is possible.
3. A provider that lacks a capability says so, and what needs it is refused early (`--check`,
   API validation), not at run time.
4. AWS behaviour, object names and the API stay exactly as they are; golden tests stay
   byte-identical through every step.

Non-goals:

- Building GCP, Azure or on-prem now.
- Adding `spec.gcp`, `spec.azure` or `spec.onprem` before a second provider is real.
- Changing how components are delivered (PROP-08 engines).

## 4. Design

### 4.1 Decisions (2026-12-30)

| Question | Decision |
|---|---|
| How a network or cluster knows its provider | From its **account**: the `CloudAccount`'s provider block (`spec.aws` today). Networks and clusters inherit it; a read-only `status.provider` records it. |
| Shape of the interface | **Small capability interfaces**, not one large one. A provider implements what it supports. |
| What the controller gets from a provider | **The provider applies.** Each capability converges, observes and deletes its own resources; the controller sees normalised results. |
| API fields for other clouds | **Only when one is real.** Now only `status.provider` is added. |

### 4.2 Packages

| Package | Holds | Depends on |
|---|---|---|
| `pkg/cloud` | The contract: capability interfaces, normalised inputs and results, the registry, `As[T]`. Pure: no SDK, no upjet types. | nothing cloud-specific |
| `pkg/cloud/cloudtest` | A conformance suite every provider passes, and an in-memory fake provider for controller tests (like `component/backend/backendtest`). | `pkg/cloud` |
| `pkg/cloud/toolkit` | What providers share so "the provider applies" does not mean each one rewrites it: apply a set of managed objects in order with the store inventory (`crossplane/sequence`), freeze checks, adoption of imported objects, staged deletion. | `crossplane/sequence`, `crossplane/managed`, the store interface |
| `pkg/cloud/aws` | The AWS provider: today's SDK code (`pkg/cloud/aws`) plus the rendering in `pkg/crossplane/aws`, behind the capabilities. | upjet AWS, AWS SDK |
| `pkg/crossplane/helm` | The provider-helm `Release` rendering and readers, moved out of `crossplane/aws` (cloud-neutral). | `crossplane/managed` |

### 4.3 The contract

```go
package cloud

type Name string // "aws"; later "gcp", "azure", "onprem"

type Provider interface {
	Name() Name
}

// As returns the provider's capability T, false when it has none.
func As[T any](p Provider) (T, bool)

type Accounts interface {
	Check(ctx context.Context, a Account) (AccessReport, error)       // can the platform do its work there
	Converge(ctx context.Context, a Account) (AccountResult, error)   // credentials for Crossplane, onboarding
	Delete(ctx context.Context, a Account) (Progress, error)
}

type Networks interface {
	Converge(ctx context.Context, n NetworkInput) (NetworkResult, error) // Ready, outputs (subnets, ...)
	Observe(ctx context.Context, n NetworkRef) (NetworkResult, error)
	Discover(ctx context.Context, a Account, ref ImportRef) (ImportedNetwork, error)
	Delete(ctx context.Context, n NetworkRef) (Progress, error)
}

type Clusters interface {
	Converge(ctx context.Context, c ClusterInput) (ClusterResult, error) // Serving, Upgrading, Ready, version
	Observe(ctx context.Context, c ClusterRef) (ClusterResult, error)
	Discover(ctx context.Context, a Account, ref ImportRef) (ImportedCluster, error)
	Versions(ctx context.Context, a Account, region string) (VersionCatalog, error)
	Delete(ctx context.Context, c ClusterRef) (Progress, error)
}

type NodePools interface {
	ConvergeSystem(ctx context.Context, c ClusterRef, in SystemPoolInput) (PoolResult, error)
	ConvergePlatform(ctx context.Context, c ClusterRef, in PlatformPoolInput) (PoolResult, error)
	Delete(ctx context.Context, c ClusterRef, pool PoolRef) (Progress, error)
}

type WorkloadIdentity interface { // component IAM: feeds the PROP-08 cloud-resources nodes
	Plan(in IdentityInput) (contract.Component, error)
}

type Access interface { // how the platform reaches the workload cluster
	Kubeconfig(c ClusterRef) SecretRef
}

type Sweeper interface { // cloud leftovers after the cluster's own objects are gone
	Sweep(ctx context.Context, c ClusterRef) (Progress, error)
}

type AddonEngines interface { // PROP-08 step 5: the provider's add-on engine
	Register(r *contract.Registry) error
}
```

- **A provider is made of parts.** The capabilities share method names with different signatures
  (`Converge`, `Observe`, `Delete`), so one Go type cannot implement more than one. A provider is
  `cloud.Compose(name, parts...)`; `As[T]` and `Require[T]` look at the provider, then its parts.
  A provider package has one file (part) per capability, and leaving a capability out is leaving
  its part out.
- **Normalised results.** `ClusterResult{Serving, Upgrading, Ready bool; Version string; Reason string}`
  replaces reading `eks.Cluster.Status.AtProvider.Status` in `stage.go`. `Progress{Done bool;
  Waiting string}` is what every staged delete reports. The controller's phases are decided from
  these only.
- **The provider applies**, with `pkg/cloud/toolkit` for what is shared. The AWS provider keeps
  today's rendering and calls the toolkit with it, so its store inventory, freeze checks, adoption
  and deletion order are today's code, moved, not rewritten. A provider that does not use
  Crossplane (e.g. on-prem talking to an existing cluster) implements the same interfaces without
  the toolkit.
- **Platform freeze** stays one switch: the controller does not call any provider's `Converge` or
  `Delete` while frozen, and the toolkit refuses to write while frozen, so a provider cannot skip it.
- **Missing capabilities.** `As[T]` returning false means the provider does not do that. The
  controller skips the stage that needs it (no `Sweeper`: no sweep) or refuses what requires it:
  a component definition with `cloudResources` cannot be installed on a cluster whose provider has
  no `WorkloadIdentity` (`--check` and the definition's `Valid` condition).

### 4.4 Selecting the provider

- The `CloudAccount` names the provider by which block it sets: `spec.aws` today. The rule
  "exactly one provider must be set" stays.
- A network or cluster gets its account's provider. It is written once to `status.provider` and to
  a `provider` column in the store, so a pass does not depend on reading the account, and so an
  account change cannot move a live cluster to another cloud.
- Component definitions' `provider:` is matched against the cluster's provider (today: always
  `aws`).

### 4.5 Relation to PROP-08

- The provider's cluster and pool results are what the DAG's external nodes report: `cluster`
  from `Clusters`, `system-nodes` and `platform-pool` from `NodePools`.
- `WorkloadIdentity.Plan` replaces the direct `crossplaneaws.ComponentIAMPlan` call in
  `crossplane/backend/from_iam.go`; the `crossplane` engine stays generic.
- The `addon` engine (PROP-08 step 5) is registered by the provider (`AddonEngines`); a cluster's
  walk uses its provider's engines.
- The Helm and manifests engines are cloud-neutral and need nothing from the provider except
  `Access` (the kubeconfig Secret).

### 4.6 An on-prem provider

| Capability | On-prem |
|---|---|
| Accounts | The credential is a kubeconfig Secret; `Check` is "the API server answers and the platform's permissions are there". |
| Clusters | Bring your own cluster: `Converge` creates nothing, `Observe` reads `/version` and node readiness, `Versions` is the version it runs. |
| NodePools | None: `system-nodes` reads Ready from the existing nodes; no platform pool unless Karpenter-like provisioning exists. |
| Access | The Secret the tenant gave. |
| Networks, WorkloadIdentity, Sweeper, AddonEngines | Not implemented: components with `cloudResources` and add-ons are refused for its clusters. |

## 5. Migration

Every step is one commit on main, AWS only, behaviour-preserving, golden tests unchanged.

| # | Step | Size |
|---|---|---|
| A | Move the provider-helm code from `crossplane/aws` to `crossplane/helm` (aliases first, then repoint callers). | M, mechanical (~25 callers) |
| B | Move the neutral labels, annotations, `ManagedObjects`, `Recreatable` to `crossplane/managed`. | S |
| C | `pkg/cloud`: the contract, registry, `As[T]`; `cloudtest` conformance suite and fake. Pure. | M |
| D | `pkg/cloud/toolkit` from today's apply, inventory, freeze and staged-delete code; AWS `Accounts` and `Sweeper`; `reconcile.Deps`' `AWS*` fields and func types become one `Providers` registry. | M |
| E | `Networks`: `reconcile/network` calls the provider; its status reading moves into the AWS provider. | M–L |
| F | `WorkloadIdentity`, with PROP-08 4e. | M |
| G | PROP-08 step 5 builds the add-on engine as `AddonEngines`; step 6 the platform pool. | (PROP-08) |
| H | `NodePools`: system node group and Karpenter pools. | L |
| I | `Clusters`: plan, live values, upgrades, import adoption, versions, deletion stages. The riskiest step. | L |
| J | Access, the results bucket, `status.provider` and the store column; naming (`ClusterPrefix`) stays byte-identical. | M |
| K | An architecture test: `pkg/reconcile/**` and `pkg/controller` import no `crossplane/aws`, `cloud/aws` or upjet AWS package. | S |

Order: PROP-08 4d-2b first (it is in `pkg/reconcile/cluster` now), then A–C, D–E, F with 4e,
G, H, I, J, K. A, B and C can run beside other work because they touch other packages; A's
callers are in `reconcile/cluster`, so it lands right after 4d-2b.

Risks:

- **Cluster (I):** live values (`ClusterPlan.FillLive`), pruning during an upgrade
  (`AfterActiveKinds`), import adoption (`OwnCarriedOver`).
- **Deletion (D, E, H, I):** the staged order must stay the same; the toolkit's staged delete is
  today's code moved, with today's tests.
- **Naming (J):** any change to `ClusterPrefix` or `eks_name.go` renames live objects. Forbidden.
- **"The provider applies"** moves inventory and deletion into the provider's side. The toolkit
  keeps one implementation; the conformance suite checks that a provider leaves no store record
  without an object and no object without a record.

## 6. Alternatives considered

- **Object plans (the controller applies what the provider renders).** Keeps inventory, freeze
  and deletion in the controller with no toolkit, but fits only Crossplane-style providers.
  Not chosen (2026-12-30): the provider applies; the toolkit removes the duplication.
- **One large `Provider` interface** with `ErrUnsupported`. A missing capability would only show
  at run time.
- **`spec.provider` on networks and clusters.** A second place to name the cloud, which must agree
  with the account.

## 7. Open questions

1. Does on-prem need its own account type now, or only with the provider (decision: API fields
   when real)?
2. Should a provider be allowed to bring its own component engines beyond the add-on engine
   (e.g. a cloud's managed Helm)? Not needed now.
