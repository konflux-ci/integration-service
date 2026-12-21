# AGENTS.md
## Overview

Integration Service is a Kubernetes operator that orchestrates integration testing pipelines in Konflux CI. It watches specific Tekton PipelineRun and Snapshot CRs, validates them, creates integration testing Tekton PipelineRuns, tracks their progress, records results, and reports them to the associated git provider if available. It also optionally creates Release CRs which start the automated release process for the given Snapshot. 
The [Konflux architecture documentation](https://github.com/konflux-ci/architecture) contains information about the broader scope of Konflux CI, while the [Konflux user documentation](https://github.com/konflux-ci/docs) contains the user facing docs.

## Technology Stack

- **Language**: Go
- **Framework:** controller-runtime
- **CRDs**: IntegrationTestScenario, ComponentGroup, NudgeConfig
- **Pipeline engine**: Tekton PipelineRuns
- **Testing**: Ginkgo/Gomega + envtest (local K8s API server)
- **Build**: `make test` (unit), `make manifests generate` (codegen)

## Repository Structure

```
api/konflux/v1beta2/   # Canonical CRD types
api/v1beta2/           # Aliases of the konflux-ci.dev types
internal/controller/   # Reconcilers: buildpipeline/, component/, componentgroup/, integrationpipeline/, scenario/, snapshot/, statusreport/
internal/webhooks      # Webhooks
loader/                # ObjectLoader interface — abstracts K8s resource fetching
tekton/                # PipelineRun builders, status helpers, watch predicates
gitops/                # Snapshot and Release CR generation and management functions
pkg/                   # integrationteststatus/ and dag/ contain exported structs, metrics/ contains Prometheus gauges and histograms, conversion/ contains functions to convert between appstudio.redhat.com and konflux-ci.dev versions of the same resource, keys/ contains label/annotation key constants and prefix definitions
helpers/               # Additional utility functions
config/                # Kustomize manifests (CRDs, RBAC, webhooks, samples)
e2e-tests/             # Ginkgo e2e test definitions for the integration service suite
integration-tests/     # Tekton pipeline and task definitions for running integration and e2e tests
docs/                  # Controller documentation and mermaid flow diagrams
main.go                # Entry point — registers controllers and webhooks
```

### File placement rules

- **`internal/controller/<resource>/`** contains only reconciler and adapter files (`<resource>_controller.go`, `<resource>_adapter.go`), controller-specific predicates, and their tests. Do not place standalone utility functions here.
- **`helpers/`** is the home for cross-cutting utility functions that are not tied to a specific controller's reconciliation logic.
- **`tekton/`**, **`gitops/`**, **`pkg/`** contain domain-specific utilities scoped to their respective subsystems.

## Architecture

### Adapter Pattern

Each controller delegates to an **adapter** (`<controller_name>_adapter.go`) that holds the K8s client, resource under reconciliation, an `ObjectLoader`, and a `IntegrationLogger`. All domain logic lives in adapter methods, not in the controller.

### Dual-Model Architecture

The service supports two parallel resource flows: **ComponentGroup** (new model) and **Application** (legacy, planned for deprecation). Controllers and adapters implement both flows side-by-side (e.g., `EnsureSnapshotExists` vs `EnsureSnapshotExistsApplication` in `buildpipeline_adapter.go`, `NewAdapter` vs `NewAdapterWithApplication` in `snapshot_adapter.go`). Any cross-cutting feature — tracing, metrics, annotations, error handling — **must cover both flows** until the Application model is fully removed. Key dual-path controllers include `buildpipeline`, `snapshot`, and `statusreport`. Look for `TODO: remove when we deprecate old application model` comments to identify Application-model code paths.

### Resource Loading

`loader.ObjectLoader` centralizes all K8s Gets with error classification (retriable vs permanent) and KubeArchive fallback for deleted resources. A mock implementation exists for tests.

The `ObjectLoader` interface is exported but internal to this service — no downstream repositories implement it. The interface includes an unexported sealing method (`objectLoader()`) that prevents external implementation. Adding new methods to `ObjectLoader` when new resource types need loading is expected and is not a breaking change. The corresponding mock in `loader/loader_mock.go` must be updated in the same PR.

### Additional Key Patterns

- **PipelineRunBuilder** (`tekton/`): fluent API — `.WithExtraParams()`, `.WithSnapshot()`, `.WithIntegrationTimeouts()`, `.WithUpdatedPipelineGitResolver()`
- **Metrics**: registered during reconciliation — `RegisterCompletedSnapshot()`, `RegisterInvalidSnapshot()`, `RegisterPipelineRunStarted()`, `RegisterIntegrationResponse()`, with start/completion times

## Label & Annotation Prefix Contracts

`pkg/keys/keys.go` is the source of truth for migrated label and annotation
key prefixes. PRs that modify or introduce key definitions must trace
all consumers of the affected prefixes and identify follow-up work for
cross-service migration.

### Migrated Prefix Pairs (Old → New)

| Old prefix | New prefix | Consumers |
|---|---|---|
| `pipelines.appstudio.openshift.io` | `pipelines.konflux-ci.dev` | integration-service PipelineRun type predicates |
| `test.appstudio.openshift.io` | `integration.konflux-ci.dev` | integration-service test orchestration, finalizers |
| `build.appstudio`¹ | `build.konflux-ci.dev` | build-service, integration-service build metadata copying |

¹ `build.appstudio` is a substring prefix matching both `build.appstudio.openshift.io` and `build.appstudio.redhat.com`.

### Legacy-Only Prefixes (No New-Key Counterpart)

| Prefix | Contract | Notes |
|---|---|---|
| `custom.appstudio.openshift.io` | **User-facing** | User-supplied metadata on build PipelineRuns; [advertised feature](https://konflux-ci.dev/docs/testing/integration/creating/#data-injected-into-the-pipelinerun-of-the-integration-test) |
| `release.appstudio.openshift.io` | **Cross-service** | `AutoReleaseLabel` in `gitops/snapshot.go`; consumed by release-service via ReleasePlans |
| `pac.test.appstudio.openshift.io` | **Internal** | Pipelines-as-Code metadata copied onto Snapshots |
| `appstudio.openshift.io` | **Internal** | Generic resource prefix (application, component, snapshot labels). Partially migrated: `appstudio.openshift.io/component` → `build.konflux-ci.dev/component` via `BuildComponent()` pair. Application and snapshot labels remain legacy-only. |

### Migration Review Guidance

- A prefix with **user-facing** or **cross-service** consumers must not
  be declared legacy-only without a migration plan and follow-up stories.
- Trace downstream consumers before approving changes to any prefix
  defined in `pkg/keys/`.

## Development Guidelines

- See `CONTRIBUTING.md` for overall guidelines for making contributions to this repository.
- **Git**: conventional commits with Jira ticket as scope — `type(issue-id): description` — use the Jira ticket as scope when one exists (e.g. `feat(STONEINTG-1519): create PR group snapshots`), or the GitHub issue number when no Jira ticket is associated (e.g. `fix(#1790): skip no-newline markers in diff parser`)
- Follow [Kubernetes coding conventions](https://github.com/kubernetes/community/blob/master/contributors/guide/coding-conventions.md)
- Log via `IntegrationLogger` from `helpers/logs` added as the adapter's `logger`, wrap errors with `fmt.Errorf("context: %w", err)`
- **API changes**: edit types in `api/v1beta2/` and `api/konflux/v1beta2/`, then `make generate manifests`
- **Controller changes**: implement in `internal/controller/<resource>/<resource>_adapter.go`
- **Webhooks**: add to `internal/webhooks/<resource>/`
- **Tests**: unit tests alongside code using Ginkgo + envtest; E2E tests are located in `e2e-tests/tests`. When running unit tests, prefer `make test` so envtest assets are configured automatically. If running `go test` directly for packages that use envtest/webhooks, first export `KUBEBUILDER_ASSETS` with the setup-envtest path, for example: `export KUBEBUILDER_ASSETS="$(./bin/setup-envtest use 1.29 -p path)"`.
- **Package and tooling changes**: When adding, removing or moving Go package directories, check for explicit package paths in Makefile targets, CI workflows, linting, code coverage and scripts. Use recursive patterns like  `./...` wherever possible.

