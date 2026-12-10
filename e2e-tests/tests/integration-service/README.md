# Integration Service

The Integration Service manages the lifecycle, deployment, and integration testing of applications and components. It handles snapshots, environments, pipelines, and deployments, ensuring applications run efficiently and are deployed correctly.

---

## Test Suites

### 1. Basic E2E Tests within `integration.go`
These tests cover the end-to-end integration service workflow, verifying the successful execution of key processes such as component creation, pipeline runs, snapshot generation, and release management under ideal conditions.

**Repositories:**
- `https://github.com/redhat-appstudio-qe/konflux-test-integration`
- `https://github.com/konflux-ci/integration-examples`

### 2. E2E Tests within `status-reporting-to-pullrequest.go`
This suite tests the status reporting of integration tests to GitHub Pull Requests (PRs). It ensures that integration test outcomes are reflected accurately in the PR's CheckRuns, including both successful and failed tests.

**Repositories:**
- `https://github.com/redhat-appstudio-qe/konflux-test-integration-status-report`
- `https://github.com/konflux-ci/integration-examples`

### 3. E2E Tests within `gitlab-integration-reporting.go`
This suite verifies the reporting of integration test statuses to GitLab Merge Requests (MRs). It ensures the proper status updates for both successful and failed tests are reflected in the MR's CommitStatus.

**Repositories:**
- `https://gitlab.com/redhat-appstudio-qe/hacbs-test-project-integration`
- `https://github.com/konflux-ci/integration-examples`

### 4. E2E Tests within `forgejo-integration-reporting.go`
This suite verifies the reporting of integration test statuses to Forgejo merge requests on Codeberg (same overall flow as the GitLab MR status-reporting suite). Each run migrates a fresh repository from the shared template so webhooks and secrets do not collide across parallel jobs. It checks commit status and MR comments, and simulates push events by applying a prebuilt push PipelineRun.

**Repositories:**
- `https://codeberg.org/konflux-qe/konflux-test-integration` (template; per-run clone)
- `https://github.com/konflux-ci/integration-examples`

### 5. E2E Tests within `group-snapshots-tests.go`
This suite tests the creation of group snapshots for both monorepo and multiple repositories scenarios. It verifies the integration service's ability to handle multiple components across different repository structures, including proper group snapshot creation, component coordination, and snapshot lifecycle management.

**Repositories:**
- `https://github.com/redhat-appstudio-qe/group-snapshot-multi-component`
- `https://github.com/redhat-appstudio-qe/konflux-test-integration-clone`
- `https://github.com/konflux-ci/integration-examples`

### 6. E2E Tests within `pipelinerun-resolution.go`
This suite tests the integration service's pipeline resolution functionality, focusing on ResolutionRequest lifecycle management and ensuring proper cleanup of resolution resources after pipeline execution.

**Repositories:**
- `https://github.com/redhat-appstudio-qe/konflux-test-integration-resolution`
- `https://github.com/konflux-ci/integration-examples`

---

## Happy Path Tests

Happy path testing describes tests that focus on the most common scenarios while assuming there are no exceptions or errors.

### 1. Happy Path Tests within `integration.go`
Checkpoints:
- Testing for successful creation of applications and components (via `CreateComponentWithoutPACMergeRequest`, so no PaC merge request or branches are created).
- Applying a pre-built Build PipelineRun from a pre-built OCI artifact instead of triggering an on-cluster build.
- Asserting the signing of the pre-built Build PipelineRun.
- Validating the successful creation of a Snapshot, and removal of the finalizer from the Build PipelineRun.
- Verifying that all Integration PipelineRuns finished successfully.
- Verifying that the Integration PipelineRun of a scenario that sets the `component-service-account` annotation to `true` runs as `its-pipeline-<component>` without the `service-account-fallback` annotation.
- Verifying that a scenario without that annotation runs the same component Snapshot as `konflux-integration-runner` without the `image-url` and `image-digest` params.
- Verifying that the Integration PipelineRun of such a scenario for a component Snapshot whose component has no ImageRepository runs as `konflux-integration-runner` with the `service-account-fallback` annotation set to `no-push-secret`.
- Verifying the Integration PipelineRun runs as the per-component `its-pipeline-<component>` ServiceAccount with the component image params, that the ServiceAccount has the image push secret, and that the ServiceAccount and its RoleBinding are owned by the Component and the RoleBinding references the expected integration pipeline ClusterRole.
- Checking that the status of integration tests was reported to the Snapshot.
- Checking that a snapshot gets successfully marked as 'passed' or 'failed' after all Integration PipelineRuns finished.
- Handling of Skipped Integration Tests.
- Creating a new IntegrationTestScenario that is expected to pass.
- Updating the Snapshot with a re-run label for the new scenario.
- Validating that a new Integration PLR is created and finished.
- Asserting that the Snapshot doesn't contain the re-run label, and contains the name of the re-triggered PipelineRun.
- Applying a pre-built push Build PipelineRun and validating that a new Snapshot is created for the push event.
- Validating the Global Candidate is updated after the push event.
- Validating the successful creation of a Release.
- Verifying that deleting the Component removes its `its-pipeline-<component>` ServiceAccount and RoleBinding.
- Checking for the creation of a Release Plan.
- Re-running Integration Tests.
- Finalizer Removal from Integration PipelineRuns.

### 2. Happy Path Tests within `status-reporting-to-pullrequest.go`
Checkpoints:
- Creating two IntegrationTestScenarios: one that should pass.
- Creating an ephemeral GitHub Pull Request (PR) for the run.
- Applying a pre-built pull request Build PipelineRun (from a pre-built OCI artifact) and validating it completes successfully.
- Asserting the correct status reporting for the Build PipelineRun in the PR's CheckRun.
- Verifying that the successful Integration PipelineRun is reported correctly in the CheckRun.

Push Event Tests:
- Applying a pre-built push Build PipelineRun for the push event.
- Verifying the push Snapshot is created and the push PipelineRuns complete.
- Checking integration test results are reported to the commit's status checks:
  * Success status for passing test scenario
  * Failure status for failing test scenario
- Ensuring proper cleanup of test artifacts.

### 3. Happy Path Tests within `gitlab-integration-reporting.go`
Checkpoints:
- Creating two IntegrationTestScenarios: one expected to pass.
- Creating an ephemeral GitLab Merge Request (MR) for the run.
- Applying a pre-built merge request Build PipelineRun (from a pre-built OCI artifact) and ensuring it completes successfully.
- Verifying that the Build PipelineRun is reflected correctly in the MR's CommitStatus.
- Ensuring the successful Integration PipelineRun is reported as "Pass" in the MR's CommitStatus.
- Ensuring that the MR notes show the successful status of the integration test.
- Validating that at least one MR note contains the final integration test result (pass/fail or scenario name).
- Merging the MR, applying a pre-built push PipelineRun, and repeating the post-merge integration reporting checks.

### 4. Happy Path Tests within `forgejo-integration-reporting.go`
Checkpoints:
- Migrating a disposable Codeberg repository from the shared template (avoids webhook secret races).
- Creating an IntegrationTestScenario expected to pass.
- Creating an ephemeral Forgejo merge request and applying a pre-built pull request Build PipelineRun (from a pre-built OCI artifact) that completes successfully.
- Verifying integration status on the MR (commit status and MR comments).
- Merging the MR, applying a pre-built push PipelineRun, and validating post-merge integration reporting.

### 5. Happy Path Tests within `group-snapshots-tests.go`
Checkpoints:
- Creating multiple components (A, B, C) with different repository structures (monorepo and multi-repo), without PaC merge requests.
- Opening real PRs in the monorepo and clone repositories and applying pre-built Build PipelineRuns (from pre-built OCI artifacts) for each component.
- Validating that build pipeline statuses are correctly reported in GitHub CheckRuns.
- Verifying successful creation of component snapshots for each prebuilt PipelineRun.
- Ensuring Integration PipelineRuns start and complete successfully for each component.
- Testing group snapshot creation when changes are made to multiple components.
- Verifying that group snapshots contain proper annotations with component information.
- Ensuring that group snapshots reference the correct build PipelineRuns for each component.
- Verifying that the Integration PipelineRun of a group snapshot runs as `konflux-integration-runner` without the `image-url` and `image-digest` params.
- **Verifying that older snapshots and their associated integration PipelineRuns are cancelled when new group snapshots are created.**

### 6. Happy Path Tests within `pipelinerun-resolution.go`
Checkpoints:
- Testing for successful creation of applications and components with pipeline resolution.
- Checking if the BuildPipelineRun is successfully triggered and completed with proper resolution.
- Verifying that Integration PipelineRuns are resolved and executed successfully.
- Validating that existing labels and annotations from PipelinesAsCode are preserved during resolution.
- Ensuring that ResolutionRequest objects are properly cleaned up after pipeline resolution is complete.
- Verifying that no orphaned ResolutionRequest objects remain in the namespace after test completion.
- Testing integration service's ability to handle resolution failures gracefully.

---

## Negative Tests

Negative testing focuses on how the system behaves under invalid, unexpected, or failing conditions to ensure robustness and error handling.

### 1. Negative Test Cases within `integration.go`
Checkpoints:
- Creating an IntegrationTestScenario that is expected to fail.
- Asserting that a snapshot is marked as failed.
- Handling failure scenarios where re-run integration test scenarios are created and ensuring failures are reported correctly.
- Asserting that a snapshot is still marked as failed.
- Validating that no Release CRs are created in certain scenarios.
- Checking that the global candidate does not get updated unexpectedly.
- Ensuring proper status reporting for failed Integration PipelineRuns and snapshots in PRs (or GitLab MR's CommitStatus).

### 2. Negative Test Cases within `status-reporting-to-pullrequest.go`
Checkpoints:
- Creating two IntegrationTestScenarios: one that should fail.
- Verifying that failed Integration PipelineRuns are reported correctly in the PR's CheckRun.
- Checking that snapshots are marked as 'failed' if any test fails.
- For push events:
  * Verifying failed tests are properly reported in commit status checks
  * Ensuring snapshots are marked as failed for failing tests
  * Validating error handling for invalid commits or failed builds

### 3. Negative Test Cases within `gitlab-integration-reporting.go`
Checkpoints:
- Creating two IntegrationTestScenarios: one expected to fail.
- Verifying that the failing Integration PipelineRun is reflected as "Fail" in the MR's CommitStatus.
- Ensuring that MR notes show the failure status of the integration test.
- Asserting that no releases are triggered if any integration test fails.
- Applying a prebuilt push PipelineRun to simulate the post-merge push event and repeating the reporting checks above.

### 4. Negative Test Cases within `pipelinerun-resolution.go`
Checkpoints:
- Verifying that ResolutionRequest objects are not cleaned up properly after pipeline resolution.
- Ensuring that orphaned ResolutionRequest objects are detected and cleaned up.
- Testing integration service's ability to handle resolution failures gracefully.

---

## Running E2E Tests

- [Prepare the cluster.](https://github.com/redhat-appstudio/e2e-tests#install-appstudio-in-e2e-mode)

- To run service-level E2E test suite: `integration.go`

```
 ./bin/e2e-appstudio --ginkgo.focus="integration-service-suite" –ginkgo.vv
```

- To run pipeline resolution E2E test suite: `pipelinerun-resolution.go`

```bash
./bin/e2e-appstudio --ginkgo.focus="pipelinerun-resolution" --ginkgo.vv
```

- To run all integration service tests including pipeline resolution:

```bash
./bin/e2e-appstudio --ginkgo.focus="integration-service" --ginkgo.vv
```
