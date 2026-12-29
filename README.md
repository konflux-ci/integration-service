test-demo
# Konflux Integration Service
The [Konflux](https://konflux-ci.dev/) Integration Service is a Kubernetes operator to control the integration and testing of Konflux-managed Component builds in Red Hat Konflux.

## Overview

The Integration Service monitors Konflux builds in the form of Tekton PipelineRun CRs which produce container images and automatically creates Snapshots, Tekton PipelineRuns, and Release CRs.
The service handles the complete lifecycle of integration testing including grouping of images into Snapshots, execution of integration test Tekton PipelineRuns, and optional auto-release of Snapshot resources via the [Konflux Release Service](https://github.com/konflux-ci/release-service).

### Key Features

- **Automated Snapshot Creation**: Automatically creates Snapshots in response to Component builds based on user's Application or ComponentGroup CR configuration
- **Integration Testing**: Executes integration testing Tekton pipelines based on the user's configuration provided in IntegrationTestScenario CRs
- **Status Reporting to Git Providers**: Reports testing outcomes to the supported git providers
- **Automated Releases**: Automatically releases individual Snapshots based on user's configuration

## Architecture

The Integration Service consists of seven main controllers:

### Build Pipeline Controller

Monitors build Tekton PipelineRun CRs and manages the following:
- Automatically creates Snapshots for the newly built Component images/artifacts
- Updates the Component's candidate image in case of on-push builds
- Reports the expected testing pipelines to the git provider, including possible PR groups for linked build PipelineRuns
- Cancels in-flight testing for Snapshots that were superseded by newer ones

### Snapshot Controller

Monitors Snapshot CRs and manages the following:
- Ensures that all Integration pipeline runs associated with the Snapshot and IntegrationTestScenarios are started
- Ensures that any requested re-runs of integration testing pipelines are triggered
- Runs the integration pipeline runs of a component Snapshot as the component's `its-pipeline-<component>` ServiceAccount when the IntegrationTestScenario sets `test.appstudio.openshift.io/component-service-account` (or `integration.konflux-ci.dev/component-service-account`) to `true`, or when the scenario's own PipelineRun definition names that account. Before it creates such a run it links the component repository's push secret, `components-namespace-pull` and the names on the `secrets` list of `konflux-integration-runner` into the account's `secrets` list. When the account does not exist or no push secret could be linked, the run uses `konflux-integration-runner` and carries the annotation `test.appstudio.openshift.io/service-account-fallback` with the reason, `account-missing` or `no-push-secret`. Every other run keeps `konflux-integration-runner` and links nothing. A run that uses the account names the `imagePullSecrets` of `konflux-integration-runner` and of the account in its pod template, so the node pulls step images with the logins it has today; nothing is written to the account's `imagePullSecrets`
- Adds the params `image-url` (the repository, without tag or digest) and `image-digest` of the Snapshot's component to those same integration pipeline runs. A param of the same name that the scenario sets is kept
- Creates automated Releases for Snapshots that pass all required integration tests if so configured
- Creates PR Group Snapshots if necessary
- Manages override Snapshots and uses them to reset the Global Candidate List(s) for Components

### Integration Pipeline Controller

Monitors integration Tekton PipelineRun CRs and manages the following:
- Checks the status and parses the standardized outputs of the integration PipelineRun
- Records the integration testing outcome and testing details in the associated Snapshot
- Ensures that the integration pipeline run log URL is annotated if available

### Status Report Controller

Monitors Snapshot CRs and manages the following:
- Reports the Snapshot's testing status for individual integration PipelineRuns to associated git provider
- Records the Snapshot's overall testing status based on the status of required integration test pipelines
- Reports the PR group testing status to the associated git provider

### ComponentGroup Controller

Ensures that the ComponentGroup/s Global Candidate List is aligned with its component list.

### Scenario Controller

Monitors IntegrationTestScenario CRs and manages the following:
- Ensures the `konflux-integration-runner` ServiceAccount exists in the namespace
- Ensures the `components-namespace-pull` image pull secret exists and is linked on the ServiceAccount's `imagePullSecrets` and `secrets`
- Ensures the RoleBinding for the ServiceAccount to the `konflux-integration-runner` ClusterRole exists

### Component Controllers

Two Component controllers exist, one per Component API group.

**konflux-ci.dev Component controller** (registered as `component`): watches `konflux-ci.dev` Component CRs and manages the following:
- Ensures the per-component `its-pipeline-<component>` ServiceAccount and a RoleBinding of the same name to the `konflux-integration-runner` ClusterRole (the role the shared runner account uses) exist when a Component is created, with or without an Application. Both are owned by the Component and removed with it. The account's `imagePullSecrets` list is left empty. The snapshot controller links the component repository's push secret, `components-namespace-pull` and the names on the `secrets` list of `konflux-integration-runner` into the account's `secrets` list just before it creates an integration PipelineRun that runs as that account.

**appstudio.redhat.com Component controller** (registered as `appstudio-component`): watches `appstudio.redhat.com` Component CRs and manages the following:
- Ensures the same per-component `its-pipeline-<component>` ServiceAccount and RoleBinding exist when a Component is created, with or without an Application.
- Regenerates the latest Snapshot in case of component deletion based on the Application contents. This part, along with the controller itself, is planned to be deprecated in favor of the ComponentGroup model.

## Dependencies

The Integration Service depends on the following Konflux components:

### Required Dependencies

- **[Pipeline Service](https://github.com/konflux-ci/architecture/blob/main/architecture/core/pipeline-service.md)** (Core Service)
  - Provides Tekton Pipelines for pipeline execution
  - Provides Pipelines as Code for webhook-driven builds
  - Provides Tekton Chains for signing and attestations
  - Provides Tekton Results for pipeline logging and archival

- **[Application API](https://github.com/konflux-ci/application-api)**
  - Provides Application, Component, and Snapshot custom resource definitions
  - Integration service creates Snapshot CRs based on Component and Application information
  - Note: Support for Application CRs is planned to be deprecated

- **[Release Service](https://github.com/konflux-ci/release-service)**
  - Provides ReleasePlan and Release CRs needed for automated Release creation

## Running, building and testing the operator

This operator provides a [Makefile](Makefile) to run all the usual development tasks. This file can be used by cloning
the repository and running `make` over any of the provided targets.

### Running the operator locally

When testing locally (eg. a CRC cluster), the command `make run install` can be used to deploy and run the operator.
If any change has been done in the code, `make manifests generate` should be executed before to generate the new
resources and build the operator.

### Build and push a new image

To build the operator and push a new image to the registry, the following commands can be used:

```shell
$ make img-build
$ make img-push
```

These commands will use the default image and tag. To modify them, new values for `TAG` and `IMG` environment variables
can be passed. For example, to override the tag:

```shell
$ TAG=my-tag make img-build
$ TAG=my-tag make img-push
```

Or, in the case the image should be pushed to a different repository:

```shell
$ IMG=quay.io/user/integration-service:my-tag make img-build
$ IMG=quay.io/user/integration-service:my-tag make img-push
```

### Adding/updating a dependency

This repo uses vendoring, please add dependencies in the following way:

```shell
go get example.com/dep@v1.2.3
go mod tidy
go mod vendor
git add vendor/
```

If you don't vendor dependencies, `go vet` will fail build.

### Running tests

To test the code, simply run `make test`. This command will fetch
all the required dependencies and test the code. The test coverage
will be reported at the end, once all the tests have been executed.

#### Unit tests

Unit tests are located alongside the code they test.

#### E2E tests

E2E tests verify the full Integration Service flow against a real
cluster. Run with `make e2e-run`.

Test suites in `e2e-tests/tests/integration-service/`:

- **`integration.go`** (`Label: integration-service`) — single-component happy path:
  build PLR → Snapshot creation → integration test PLR → pass → Release CR.
  Also covers integration test failure (no release), and snapshot re-run via label.

- **`group-snapshots-tests.go`** (`Label: integration-service, group-snapshot-creation`) —
  multi-component group snapshot creation across a monorepo and a separate repo.
  Covers GitHub CheckRun status reporting, PaC init PR flow for 3 components,
  snapshot cancellation when superseded by a newer build, ResolutionRequest GC
  after pipeline completion, ITS referencing a Tekton Task (not a Pipeline) via
  git resolver, and immediate-mode nudge happy path: component C's push build
  triggers a nudge PipelineRun for component A (via NudgeConfig C→A immediate
  edge); the suite verifies the nudge PLR is created and completes successfully,
  the source PLR is annotated with `NudgeProcessedAnnotation`, the nudge finalizer
  is removed from the source PLR, and the nudge PLR carries the correct
  `NudgeTypeLabel`, `NudgedComponentsAnnotation` (target), and
  `NudgingComponentAnnotation` (source). Nudge steps are tagged `Label: nudge`
  within the suite but cannot run in isolation — they depend on the preceding
  group-snapshot setup.

- **`status-reporting-to-pullrequest.go`** (`Label: integration-service, github-status-reporting`) —
  GitHub PR CheckRun reporting for integration test results.
  Covers pass/fail status written back to GitHub PRs, missing `git-provider`
  annotation handling (graceful skip, no crash), and build PLR failure reflected
  in snapshot status.

- **`gitlab-integration-reporting.go`** (`Label: integration-service, gitlab-status-reporting`) —
  GitLab MR commit status reporting for integration test results.
  Covers custom-branch component creation via PaC on GitLab, integration results
  reported to the MR, and re-trigger after MR merge (push-event snapshot).

- **`forgejo-integration-reporting.go`** (`Label: integration-service, forgejo-status-reporting`) —
  Forgejo MR status reporting for integration test results.
  Mirrors the GitLab suite for Forgejo-hosted repositories.

## Workload label propagation

Integration-service forwards labels under `appstudio.openshift.io/` from build
PipelineRuns to component and group Snapshots, and from Snapshots to integration-test
PipelineRuns. Both Application and ComponentGroup flows are supported. Controller-owned
identity labels (`application`, `component`, `component-group`, `snapshot`,
`service`, and `build-pipelinerun`) are excluded from generic propagation and
continue to be assigned explicitly. This mechanism does not propagate annotations.
Labels are supplied by tenants; consumers must independently enforce authorization
and namespace boundaries when using them for scheduling or other decisions.
