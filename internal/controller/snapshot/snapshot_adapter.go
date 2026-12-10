/*
Copyright 2022 Red Hat Inc.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package snapshot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/konflux-ci/integration-service/pkg/dag"
	"go.opentelemetry.io/otel/attribute"
	clienterrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	utilnet "k8s.io/apimachinery/pkg/util/net"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"

	konfluxapiv1alpha1 "github.com/konflux-ci/application-api/api/konflux/v1alpha1"
	applicationapiv1alpha1 "github.com/konflux-ci/application-api/api/v1alpha1"
	konfluxv1beta2 "github.com/konflux-ci/integration-service/api/konflux/v1beta2"
	"github.com/konflux-ci/integration-service/api/v1beta2"
	"github.com/konflux-ci/integration-service/gitops"
	h "github.com/konflux-ci/integration-service/helpers"
	"github.com/konflux-ci/integration-service/pkg/conversion"
	intgteststat "github.com/konflux-ci/integration-service/pkg/integrationteststatus"
	"github.com/konflux-ci/integration-service/pkg/keys"
	"github.com/konflux-ci/integration-service/pkg/metrics"
	"github.com/konflux-ci/integration-service/pkg/tracing"
	"github.com/konflux-ci/integration-service/release"
	"github.com/konflux-ci/integration-service/snapshot"
	"github.com/konflux-ci/integration-service/status"
	"github.com/konflux-ci/integration-service/tekton"

	"github.com/konflux-ci/integration-service/loader"
	tektonconsts "github.com/konflux-ci/integration-service/tekton/consts"
	"github.com/konflux-ci/operator-toolkit/controller"
	"github.com/konflux-ci/operator-toolkit/metadata"
	releasev1alpha1 "github.com/konflux-ci/release-service/api/v1alpha1"
	tektonv1 "github.com/tektoncd/pipeline/pkg/apis/pipeline/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const SnapshotRetryTimeout = time.Duration(3 * time.Hour)

// configuration options for scenario
type ScenarioOptions struct {
	IsReRun bool
}

// Adapter holds the objects needed to reconcile a Release.
type Adapter struct {
	snapshot       *applicationapiv1alpha1.Snapshot
	application    *applicationapiv1alpha1.Application
	componentGroup *konfluxv1beta2.ComponentGroup
	logger         h.IntegrationLogger
	loader         loader.ObjectLoader
	client         client.Client
	context        context.Context
	status         status.StatusInterface
	// pushSecretLinkChecked is set once linkComponentPushSecret has linked the push secret, found
	// nothing to link, or failed for good in this reconcile pass. A retryable failure leaves it unset.
	pushSecretLinkChecked bool
	// serviceAccountFallbackReason is what linkComponentPushSecret found in this reconcile pass:
	// empty when its-pipeline-<component> lists the component's push secret.
	serviceAccountFallbackReason string
}

// NewAdapter creates and returns an Adapter instance.
func NewAdapterWithApplication(context context.Context, snapshot *applicationapiv1alpha1.Snapshot, application *applicationapiv1alpha1.Application, logger h.IntegrationLogger, loader loader.ObjectLoader, client client.Client,
) *Adapter {
	return &Adapter{
		snapshot:       snapshot,
		application:    application,
		componentGroup: nil,
		logger:         logger,
		loader:         loader,
		client:         client,
		context:        context,
		status:         status.NewStatus(logger.Logger, client),
	}
}

func NewAdapter(context context.Context, snapshot *applicationapiv1alpha1.Snapshot, componentGroup *konfluxv1beta2.ComponentGroup, logger h.IntegrationLogger, loader loader.ObjectLoader, client client.Client,
) *Adapter {
	return &Adapter{
		snapshot:       snapshot,
		application:    nil,
		componentGroup: componentGroup,
		logger:         logger,
		loader:         loader,
		client:         client,
		context:        context,
		status:         status.NewStatus(logger.Logger, client),
	}
}

// EnsureParentSnapshotsExist is responsible for creating snapshots for ComponentGroups that contain the ComponentGroup for this snapshot
func (a *Adapter) EnsureParentSnapshotsExist() (controller.OperationResult, error) {
	// TODO: remove when we deprecate old application model
	if a.componentGroup == nil { // do not run if we're using application model for this snapshot
		return controller.ContinueProcessing()
	}
	if gitops.ParentSnapshotsCreated(a.snapshot) {
		return controller.ContinueProcessing()
	}

	before := a.snapshot.DeepCopy()
	defer func() {
		err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
			patchErr := gitops.PatchSnapshotStatus(a.context, a.client, before, a.snapshot)
			if clienterrors.IsConflict(patchErr) {
				latestSnapshot, fetchErr := a.getLatestSnapshot()
				if fetchErr != nil {
					return fetchErr
				}
				before = latestSnapshot.DeepCopy()
				// This is the only function in which we should be modifying the ParentSnapshots status fields, so we
				// don't need to check if we're overwriting anything from another source
				latestSnapshot.Status.ParentSnapshots = a.snapshot.Status.ParentSnapshots
				for _, cond := range a.snapshot.Status.Conditions {
					if cond.Type == gitops.ParentSnapshotsCreatedCondition {
						gitops.SetParentSnapshotsCreatedCondition(latestSnapshot, cond.Status, cond.Reason, cond.Message)
						break
					}
				}
				a.snapshot = latestSnapshot
			}
			return patchErr
		})
		if err != nil {
			// NOTE: if we return controller.ContinueProcessing() and the patch fails, the parent snapshots may be created twice.
			// may be created twice. However, if we return controller.RequeueWithError(err), the parent snapshots will
			// be created twice. Therefore, its not worth requeueing if the patch fails. The RetryOnConflict statement
			// should handle most race conditions and instability so this failure should be rare
			a.logger.Error(err, "warning: could not patch snapshot after creating parent snapshots. As a result, parent snapshots may be created again")
		}
	}()

	parentCGs, err := a.loader.GetComponentGroupsContainingComponentGroup(a.context, a.client, a.componentGroup)
	if err != nil {
		return controller.RequeueWithError(err)
	}

	// NOTE: group snapshots WILL NOT WORK if components are part of the same componentGroup but one component is nested and one is not
	for _, parentComponentGroup := range parentCGs {
		if snapshot, ok := a.snapshot.Status.ParentSnapshots[parentComponentGroup.Name]; ok {
			if snapshot.Created {
				a.logger.Info("Parent snapshot already exists", "parentComponentGroup.Name", parentComponentGroup.Name, "snapshot.Name", snapshot.Name)
				continue
			}
		}
		parentSnapshot, err := snapshot.PrepareParentSnapshot(a.context, a.client, a.loader, a.logger, &parentComponentGroup, a.snapshot)
		if err != nil {
			errMsg := fmt.Sprintf("Could not prepare new snapshot: %s", err.Error())
			gitops.AddParentSnapshotDataToSnapshotStatus(a.snapshot, false, parentComponentGroup.Name, "", errMsg)
			return controller.RequeueWithError(err)
		}

		err = retry.OnError(retry.DefaultRetry, func(_ error) bool { return true }, func() error {
			return snapshot.CreateSnapshotWithCollisionHandling(a.context, a.client, nil, parentSnapshot, parentComponentGroup, a.logger)
		})
		if err != nil {
			errMsg := fmt.Sprintf("Could not create snapshot in cluster: %s", err.Error())
			gitops.AddParentSnapshotDataToSnapshotStatus(a.snapshot, false, parentComponentGroup.Name, "", errMsg)
			return controller.RequeueWithError(err)
		}

		gitops.AddParentSnapshotDataToSnapshotStatus(a.snapshot, true, parentComponentGroup.Name, parentSnapshot.Name, "successfully created snapshot")
	}
	a.logger.Info("Created parent snapshots for snapshot", "snapshot.Name", a.snapshot.Name, "snapshot.Status.ParentSnapshots", a.snapshot.Status.ParentSnapshots)

	// This function sets the condition but does not patch the resource
	// It gets updated along side the other status patches in the defer instead
	gitops.SetParentSnapshotsCreatedCondition(a.snapshot, metav1.ConditionTrue, "SnapshotCreated", "All parent snapshots have successfully been created")

	return controller.ContinueProcessing()
}

// EnsureRerunPipelineRunsExist is responsible for recreating integration test pipelineruns triggered by users
func (a *Adapter) EnsureRerunPipelineRunsExist() (controller.OperationResult, error) {
	runLabelValue, ok := gitops.GetIntegrationTestRunLabelValue(a.snapshot)
	if !ok {
		return controller.ContinueProcessing()
	}

	integrationTestScenarios, opResult, err := a.getScenariosToRerun(runLabelValue)
	if integrationTestScenarios == nil {
		return opResult, err
	}

	testStatuses, err := gitops.NewSnapshotIntegrationTestStatusesFromSnapshot(a.snapshot)
	if err != nil {
		return controller.RequeueWithError(err)
	}

	skipScenarioRerunCount, opResult, err := a.handleScenarioReruns(integrationTestScenarios, testStatuses)
	if opResult.CancelRequest || err != nil {
		return opResult, err
	}

	if err = a.cleanupRerunLabelAndUpdateStatus(skipScenarioRerunCount, len(*integrationTestScenarios), runLabelValue, testStatuses); err != nil {
		return controller.RequeueWithError(err)
	}

	return controller.ContinueProcessing()
}

// getScenariosToRerun fetches and filters the IntegrationTestScenarios based on runLabelValue.
func (a *Adapter) getScenariosToRerun(runLabelValue string) (*[]v1beta2.IntegrationTestScenario, controller.OperationResult, error) {
	// TODO: remove application-specific branch after deprecation
	// or remove whole if statement and change `namespace` back to `a.componentGroup.Namespace
	namespace := ""
	if a.application != nil {
		namespace = a.application.Namespace
	} else {
		namespace = a.componentGroup.Namespace
	}

	if runLabelValue == "all" {
		var scenarios *[]v1beta2.IntegrationTestScenario
		var err error
		if a.application != nil {
			scenarios, err = a.loader.GetAllIntegrationTestScenariosForSnapshotApplication(a.context, a.client, a.application, a.snapshot)
		} else {
			scenarios, err = a.loader.GetAllIntegrationTestScenariosForSnapshot(a.context, a.client, a.componentGroup, a.snapshot)
		}
		if err != nil {
			a.logger.Error(err, "Failed to get IntegrationTestScenarios", "Namespace", namespace)
			opResult, err := controller.RequeueWithError(err)
			return nil, opResult, err
		}
		if scenarios == nil {
			a.logger.Info("None of the Scenarios' context are applicable to the Snapshot, nothing to re-run")
		}

		return scenarios, controller.OperationResult{}, nil
	}

	scenario, err := a.loader.GetScenario(a.context, a.client, runLabelValue, namespace)
	if err != nil {
		if clienterrors.IsNotFound(err) {
			a.logger.Error(err, "IntegrationTestScenario not found", "Scenario", runLabelValue)
			if err = gitops.RemoveIntegrationTestRerunLabel(a.context, a.client, a.snapshot); err != nil {
				opResult, err := controller.RequeueWithError(err)
				return nil, opResult, err
			}
			opResult, _ := controller.ContinueProcessing()
			return nil, opResult, nil
		}
		opResult, err := controller.RequeueWithError(fmt.Errorf("failed to fetch scenario %s: %w", runLabelValue, err))
		return nil, opResult, err
	}
	return &[]v1beta2.IntegrationTestScenario{*scenario}, controller.OperationResult{}, nil
}

// handleScenarioReruns iterates through scenarios, rerunning tests as needed and updating test statuses.
func (a *Adapter) handleScenarioReruns(scenarios *[]v1beta2.IntegrationTestScenario, testStatuses *intgteststat.SnapshotIntegrationTestStatuses) (int, controller.OperationResult, error) {
	skipScenarioRerunCount := 0
	for _, scenario := range *scenarios {
		scenario := scenario
		status, found := testStatuses.GetScenarioStatus(scenario.Name)
		if found && (status.Status == intgteststat.IntegrationTestStatusInProgress || status.Status == intgteststat.IntegrationTestStatusPending) {
			a.logger.Info("Skipping re-run for IntegrationTestScenario since it's in 'InProgress' or 'Pending' state", "Scenario", scenario.Name)
			skipScenarioRerunCount++
			continue
		}

		isOptionalScenario := h.IsIntegrationTestScenarioOptional(&scenario)
		// Reset is in memory only until a successful create is written below.
		// A transient failure returns before that write, so the stored status is unchanged.
		testStatuses.ResetStatus(scenario.Name, isOptionalScenario)
		opResult, err := a.rerunIntegrationPipelinerunForScenario(&scenario, testStatuses)
		if err != nil {
			// A retryable failure must keep the re-run label. Statuses for scenarios
			// that already succeeded earlier in this loop were written before this attempt.
			a.logger.Error(err, "Failed to create rerun pipelinerun for IntegrationTestScenario", "Scenario", scenario.Name)
			return -1, opResult, err
		}
		if opResult.CancelRequest {
			// Permanent failures are already stored as TestInvalid. Continue so a
			// later scenario in an "all" re-run is not skipped, then let the caller
			// remove the re-run label.
			continue
		}
		// Write the current state of test status before moving onto the next scenario.
		// This is done because it's possible that the handling of the next scenario may run into errors
		// and may exit without writing the status.
		if err := gitops.WriteIntegrationTestStatusesIntoSnapshot(a.context, a.snapshot, testStatuses, a.client); err != nil {
			a.logger.Error(err, "Failed to write Test Status into Snapshot", "Scenario", scenario.Name)
			opResult, requeueErr := controller.RequeueWithError(err)
			return -1, opResult, requeueErr
		}
	}
	return skipScenarioRerunCount, controller.OperationResult{}, nil
}

// rerunIntegrationPipelinerunForScenario creates a pipelinerun for the given scenario and updates its status.
func (a *Adapter) rerunIntegrationPipelinerunForScenario(scenario *v1beta2.IntegrationTestScenario, testStatuses *intgteststat.SnapshotIntegrationTestStatuses) (controller.OperationResult, error) {
	pipelineRun, err := a.createIntegrationPipelineRun(scenario)
	if err != nil {
		return a.handlePipelineCreationError(err, scenario, testStatuses)
	}
	if !gitops.IsSnapshotCreatedByPACPushEvent(a.snapshot) {
		err = a.checkAndCancelOldSnapshotsPipelineRun()
		if err != nil {
			a.logger.Error(err, "Failed to check and cancel old snapshot's pipelineruns",
				"snapshot.Name:", a.snapshot.Name)
		}
	}

	testStatuses.UpdateTestStatusIfChanged(scenario.Name, intgteststat.IntegrationTestStatusInProgress, fmt.Sprintf("PipelineRun '%s' created", pipelineRun.Name))
	if err := testStatuses.UpdateTestPipelineRunName(scenario.Name, pipelineRun.Name); err != nil {
		// it doesn't make sense to restart reconciliation here, it will be eventually updated by integrationpipeline adapter
		a.logger.Error(err, "Failed to update pipeline run name in test status")
	}
	return controller.OperationResult{}, nil
}

// cleanupRerunLabelAndUpdateStatus removes rerun labels and updates snapshot status.
func (a *Adapter) cleanupRerunLabelAndUpdateStatus(skipCount, totalScenarios int, runLabelValue string, testStatuses *intgteststat.SnapshotIntegrationTestStatuses) error {
	if err := gitops.RemoveIntegrationTestRerunLabel(a.context, a.client, a.snapshot); err != nil {
		return err
	}

	if skipCount == totalScenarios {
		a.logger.Info(fmt.Sprintf("%[1]d out of %[1]d requested IntegrationTestScenario(s) are either in 'InProgress' or 'Pending' state, skipping their re-runs", totalScenarios), "Label", runLabelValue)
		return nil
	}

	// The write below this line will be a no-op in most case,
	// but it's there just in case any status wasn't persisted in the handleScenarioReruns function
	if err := gitops.WriteIntegrationTestStatusesIntoSnapshot(a.context, a.snapshot, testStatuses, a.client); err != nil {
		return err
	}

	if err := gitops.ResetSnapshotStatusConditions(a.context, a.client, a.snapshot, "Integration test re-run initiated for Snapshot"); err != nil {
		a.logger.Error(err, "Failed to reset snapshot status conditions")
		return err
	}

	return nil
}

// loadAndFilterIntegrationTestScenarios loads all test scenarios and filters them based on context.
// A successful load with no scenarios returns (nil, nil). List failures are returned so the caller can requeue.
func (a *Adapter) loadAndFilterIntegrationTestScenarios() (*[]v1beta2.IntegrationTestScenario, error) {
	var allIntegrationTestScenarios *[]v1beta2.IntegrationTestScenario
	var err error
	// TODO: remove branch when we deprecate old application model
	if a.application != nil {
		allIntegrationTestScenarios, err = a.loader.GetAllIntegrationTestScenariosForApplication(a.context, a.client, a.application)
		if err != nil {
			a.logger.Error(err, "Failed to get integration test scenarios for the following application",
				"Application.Namespace", a.application.Namespace, "Application.Name", a.application.Name)
			return nil, fmt.Errorf("failed to get integration test scenarios for application %s/%s: %w",
				a.application.Namespace, a.application.Name, err)
		}
	} else {
		allIntegrationTestScenarios, err = a.loader.GetAllIntegrationTestScenariosForComponentGroup(a.context, a.client, a.componentGroup)
		if err != nil {
			a.logger.Error(err, "Failed to get integration test scenarios for the following component group",
				"ComponentGroup.Namespace", a.componentGroup.Namespace, "ComponentGroup.Name", a.componentGroup.Name)
			return nil, fmt.Errorf("failed to get integration test scenarios for component group %s/%s: %w",
				a.componentGroup.Namespace, a.componentGroup.Name, err)
		}
	}

	if allIntegrationTestScenarios == nil {
		return nil, nil
	}

	integrationTestScenarios := gitops.FilterIntegrationTestScenariosWithContext(allIntegrationTestScenarios, a.snapshot)
	// TODO: remove branch when we deprecate old application model
	if a.application != nil {
		a.logger.Info(
			fmt.Sprintf("Found %d IntegrationTestScenarios for application", len(*integrationTestScenarios)),
			"Application.Name", a.application.Name,
			"IntegrationTestScenarios", len(*integrationTestScenarios))
	} else {
		a.logger.Info(
			fmt.Sprintf("Found %d IntegrationTestScenarios for componentGroup", len(*integrationTestScenarios)),
			"ComponentGroup.Name", a.componentGroup.Name,
			"IntegrationTestScenarios", len(*integrationTestScenarios))
	}

	return integrationTestScenarios, nil
}

// processSingleScenario handles pipeline creation for a single test scenario
func (a *Adapter) processSingleScenario(
	integrationTestScenario *v1beta2.IntegrationTestScenario,
	testStatuses *intgteststat.SnapshotIntegrationTestStatuses,
) error {
	// Check if an existing integration pipelineRun is registered in the Snapshot's status
	// We rely on this because the actual pipelineRun CR may have been pruned by this point
	integrationTestScenarioStatus, ok := testStatuses.GetScenarioStatus(integrationTestScenario.Name)
	if ok && integrationTestScenarioStatus.TestPipelineRunName != "" {
		a.logger.Info("Found existing integrationPipelineRun",
			"integrationTestScenario.Name", integrationTestScenario.Name,
			"pipelineRun.Name", integrationTestScenarioStatus.TestPipelineRunName)
		return nil
	}

	// Crash-recovery: a PipelineRun may already exist in the cluster if the controller
	// restarted after Create but before the Snapshot status annotation was persisted.
	existingPipelineRuns, err := a.loader.GetAllPipelineRunsForSnapshotAndScenario(
		a.context, a.client, a.snapshot, integrationTestScenario,
	)
	if err != nil {
		return fmt.Errorf("failed to list existing PipelineRuns for snapshot %s and scenario %s: %w",
			a.snapshot.Name, integrationTestScenario.Name, err)
	}
	if len(*existingPipelineRuns) > 0 {
		// Prefer the newest PipelineRun so re-runs are adopted over stale earlier runs.
		slices.SortFunc(*existingPipelineRuns, func(p, q tektonv1.PipelineRun) int {
			return q.CreationTimestamp.Compare(p.CreationTimestamp.Time)
		})
		existingPipelineRun := (*existingPipelineRuns)[0]
		a.logger.Info("Found existing integrationPipelineRun in cluster missing from Snapshot status annotation; skipping creation",
			"integrationTestScenario.Name", integrationTestScenario.Name,
			"pipelineRun.Name", existingPipelineRun.Name,
			"count", len(*existingPipelineRuns))

		// Don't force InProgress if the orphaned PipelineRun already finished while we were down.
		var scenarioStatus intgteststat.IntegrationTestStatus
		var details string
		if !h.HasPipelineRunFinished(&existingPipelineRun) {
			scenarioStatus = intgteststat.IntegrationTestStatusInProgress
			details = fmt.Sprintf("IntegrationTestScenario pipeline '%s' already exists", existingPipelineRun.Name)
		} else if h.HasPipelineRunSucceeded(&existingPipelineRun) {
			scenarioStatus = intgteststat.IntegrationTestStatusTestPassed
			details = fmt.Sprintf("IntegrationTestScenario pipeline '%s' already completed successfully", existingPipelineRun.Name)
		} else {
			scenarioStatus = intgteststat.IntegrationTestStatusTestFail
			details = fmt.Sprintf("IntegrationTestScenario pipeline '%s' already completed with failure", existingPipelineRun.Name)
		}
		testStatuses.UpdateTestStatusIfChanged(integrationTestScenario.Name, scenarioStatus, details)
		if err = testStatuses.UpdateTestPipelineRunName(integrationTestScenario.Name, existingPipelineRun.Name); err != nil {
			// it doesn't make sense to restart reconciliation here, it will be eventually updated by integrationpipeline adapter
			a.logger.Error(err, "Failed to update pipelinerun name in test status")
		}
		if !h.HasPipelineRunFinished(&existingPipelineRun) && gitops.IsSnapshotNotStarted(a.snapshot) {
			if err = gitops.MarkSnapshotIntegrationStatusAsInProgress(a.context, a.client, a.snapshot, "Snapshot starts being tested by the integrationPipelineRun"); err != nil {
				a.logger.Error(err, "Failed to update integration status condition to in progress for snapshot")
			}
		}
		return nil
	}

	// Create new pipeline run
	pipelineRun, err := a.createIntegrationPipelineRun(integrationTestScenario)
	if err != nil {
		a.logger.Error(err, "Failed to create pipelineRun for snapshot and scenario",
			"integrationScenario.Name", integrationTestScenario.Name)

		if isRetryablePipelineRunCreationError(err) {
			return err
		}
		testStatuses.UpdateTestStatusIfChanged(
			integrationTestScenario.Name, intgteststat.IntegrationTestStatusTestInvalid,
			fmt.Sprintf("Creation of pipelineRun failed during creation due to: %s.", err))
		return nil
	}

	// Update status for successful creation
	gitops.PrepareToRegisterIntegrationPipelineRunStarted(a.snapshot) // don't count re-runs
	testStatuses.UpdateTestStatusIfChanged(
		integrationTestScenario.Name, intgteststat.IntegrationTestStatusInProgress,
		fmt.Sprintf("IntegrationTestScenario pipeline '%s' has been created", pipelineRun.Name))

	if err = testStatuses.UpdateTestPipelineRunName(integrationTestScenario.Name, pipelineRun.Name); err != nil {
		// it doesn't make sense to restart reconciliation here, it will be eventually updated by integrationpipeline adapter
		a.logger.Error(err, "Failed to update pipelinerun name in test status")
	}

	return nil
}

// processAllScenarios iterates through all scenarios and creates pipelines.
func (a *Adapter) processAllScenarios(
	integrationTestScenarios *[]v1beta2.IntegrationTestScenario,
	testStatuses *intgteststat.SnapshotIntegrationTestStatuses,
) error {
	var errsForPLRCreation error

	for _, integrationTestScenario := range *integrationTestScenarios {
		integrationTestScenario := integrationTestScenario //G601
		err := a.processSingleScenario(&integrationTestScenario, testStatuses)
		if err != nil {
			errsForPLRCreation = errors.Join(errsForPLRCreation, err)
		}
	}

	return errsForPLRCreation
}

// cancelOldPipelinesIfNeeded cancels old pipelines for non-push events
func (a *Adapter) cancelOldPipelinesIfNeeded() {
	if !gitops.IsSnapshotCreatedByPACPushEvent(a.snapshot) {
		err := a.checkAndCancelOldSnapshotsPipelineRun()
		if err != nil {
			a.logger.Error(err, "Failed to check and cancel old snapshot's pipelineruns",
				"snapshot.Name:", a.snapshot.Name)
		}
	}
}

// markSnapshotPassedIfNoRequiredScenarios checks if required scenarios exist and marks snapshot accordingly.
// Returns an error if fetching scenarios or updating the snapshot fails.
func (a *Adapter) markSnapshotPassedIfNoRequiredScenarios() (controller.OperationResult, error) {
	// TODO: remove branch when we deprecate old application model
	var requiredIntegrationTestScenarios *[]v1beta2.IntegrationTestScenario
	var err error
	if a.application != nil {
		requiredIntegrationTestScenarios, err = a.loader.GetRequiredIntegrationTestScenariosForSnapshotApplication(
			a.context, a.client, a.application, a.snapshot)
	} else {
		requiredIntegrationTestScenarios, err = a.loader.GetRequiredIntegrationTestScenariosForSnapshot(
			a.context, a.client, a.componentGroup, a.snapshot)
	}
	if err != nil {
		a.logger.Error(err, "Failed to get all required IntegrationTestScenarios")
		before := a.snapshot.DeepCopy()
		gitops.SetSnapshotIntegrationStatusAsError(a.snapshot,
			"Failed to get all required IntegrationTestScenarios: "+err.Error())
		a.logger.LogAuditEvent("Snapshot integration status marked as Invalid. Failed to get all required IntegrationTestScenarios",
			a.snapshot, h.LogActionUpdate)
		return controller.RequeueOnErrorOrStop(gitops.PatchSnapshotStatus(a.context, a.client, before, a.snapshot))
	}

	if len(*requiredIntegrationTestScenarios) == 0 && !gitops.IsSnapshotMarkedAsPassed(a.snapshot) {
		err := gitops.MarkSnapshotAsPassed(a.context, a.client, a.snapshot,
			"No required IntegrationTestScenarios found, skipped testing")
		if err != nil {
			a.logger.Error(err, "Failed to update Snapshot status")
			return controller.RequeueWithError(err)
		}
		a.logger.LogAuditEvent("Snapshot marked as successful. No required IntegrationTestScenarios found, skipped testing",
			a.snapshot, h.LogActionUpdate,
			"snapshot.Status", a.snapshot.Status)
	}

	return controller.ContinueProcessing()
}

// areRunAfterRequirementsSatisfiedForScenario returns true if the run requirements are satisfied for a scenario
// It checks the scenario's runAfter list to see if the scenarios are finished and checks if it should fail fast if they failed.
func (a *Adapter) areRunAfterRequirementsSatisfiedForScenario(
	scenarioName string,
	testStatuses *intgteststat.SnapshotIntegrationTestStatuses,
) bool {
	detail, ok := testStatuses.GetScenarioStatus(scenarioName)
	if !ok || len(detail.RunAfter) == 0 {
		return ok // empty runAfter => root / no DAG edge
	}
	numSatisfied := 0
	for _, parentName := range detail.RunAfter {
		parentDetail, ok := testStatuses.GetScenarioStatus(parentName)
		if !ok {
			a.logger.Info(fmt.Sprintf("Failed to get scenario status for parent %s in the runAfter list of the %s scenario", parentName, scenarioName))
			return false
		}
		if !parentDetail.Status.IsFinal() {
			return false
		}
		if parentDetail.Status.IsPassed() {
			numSatisfied++
		} else {
			if a.componentGroup == nil || a.componentGroup.Spec.TestGraph == nil {
				return false
			}
			if !dag.ShouldFailFastForScenariosParent(
				a.componentGroup.Spec.TestGraph, scenarioName, parentName,
			) {
				numSatisfied++
			}
		}
	}
	return numSatisfied >= len(detail.RunAfter)
}

// isScenarioPendingWithoutPLR returns true if the scenario is in a pending state and does not have
// an associated test pipelineRun name defined
func (a *Adapter) isScenarioPendingWithoutPLR(
	scenarioName string,
	testStatuses *intgteststat.SnapshotIntegrationTestStatuses,
) bool {
	detail, ok := testStatuses.GetScenarioStatus(scenarioName)
	if !ok {
		return true
	}
	return detail.Status == intgteststat.IntegrationTestStatusPending &&
		detail.TestPipelineRunName == ""
}

// findScenariosReadyToRunWithoutPLR returns all applicable scenarios that should
// have a PipelineRun created now but do not yet.
func (a *Adapter) findScenariosReadyToRunWithoutPLR(
	integrationTestScenarios *[]v1beta2.IntegrationTestScenario,
	testStatuses *intgteststat.SnapshotIntegrationTestStatuses,
) []v1beta2.IntegrationTestScenario {
	if integrationTestScenarios == nil {
		return nil
	}
	var ready []v1beta2.IntegrationTestScenario
	for _, scenario := range *integrationTestScenarios {
		if a.isScenarioPendingWithoutPLR(scenario.Name, testStatuses) &&
			a.areRunAfterRequirementsSatisfiedForScenario(scenario.Name, testStatuses) {
			ready = append(ready, scenario)
		}
	}
	return ready
}

// cascadeFailFastFromFailedScenarios goes through the scenarios which have runAfter and checks if their parent scenarios
// have failed testing and marks them as also failed if the failFast option in their testGraph is set to `true`.
// It will then cascade that failure to their dependents to make sure that the
// failure is propagated through all levels of the test graph.
func (a *Adapter) cascadeFailFastFromFailedScenarios(
	testStatuses *intgteststat.SnapshotIntegrationTestStatuses,
) {
	if a.componentGroup == nil || a.componentGroup.Spec.TestGraph == nil {
		return
	}
	for _, detail := range testStatuses.GetStatuses() {
		if detail.Status.IsFinal() && !detail.Status.IsPassed() {
			dag.CascadeFailFastDependents(
				a.componentGroup.Spec.TestGraph, testStatuses, detail.ScenarioName,
			)
		}
	}
}

// initializeOrLoadTestStatuses checks if the test statuses have been set and initializes them in case they are missing
// for the given list of integrationTestScenarios
func (a *Adapter) initializeOrLoadTestStatuses(
	integrationTestScenarios *[]v1beta2.IntegrationTestScenario,
) (*intgteststat.SnapshotIntegrationTestStatuses, func(), error) {
	testStatuses, err := gitops.NewSnapshotIntegrationTestStatusesFromSnapshot(a.snapshot)
	if err != nil {
		return nil, nil, err
	}
	runAfterMap := map[string][]string{}
	if a.componentGroup != nil && a.componentGroup.Spec.TestGraph != nil {
		runAfterMap = dag.GetRunAfterMapForTestGraphNodes(
			a.componentGroup.Spec.TestGraph, integrationTestScenarios,
		)
	}
	testStatuses.InitStatuses(integrationTestScenarios, runAfterMap)
	deferFunc := func() {
		if err := gitops.WriteIntegrationTestStatusesIntoSnapshot(
			a.context, a.snapshot, testStatuses, a.client,
		); err != nil {
			a.logger.Error(err, "Defer: Updating statuses of tests in snapshot failed")
		}
	}
	return testStatuses, deferFunc, nil
}

// createEligibleIntegrationPipelineRuns creates PipelineRuns for every scenario that is
// eligible to run now but has not yet been started. Handles both roots and dependents.
func (a *Adapter) createEligibleIntegrationPipelineRuns(
	integrationTestScenarios *[]v1beta2.IntegrationTestScenario,
) error {
	if integrationTestScenarios == nil || len(*integrationTestScenarios) == 0 {
		return nil
	}
	testStatuses, deferFunc, err := a.initializeOrLoadTestStatuses(integrationTestScenarios)
	if err != nil {
		return err
	}
	defer deferFunc()
	a.cascadeFailFastFromFailedScenarios(testStatuses)

	superseded, err := a.isSnapshotSupersededInPRGroup()
	if err != nil {
		return err
	}

	var errsForPLRCreation error

	if !superseded {
		readyScenarios := a.findScenariosReadyToRunWithoutPLR(integrationTestScenarios, testStatuses)
		if len(readyScenarios) > 0 {
			errsForPLRCreation = a.processAllScenarios(&readyScenarios, testStatuses)
		}
	}

	a.cancelOldPipelinesIfNeeded()

	if testStatuses.IsDirty() {
		if err := gitops.WriteIntegrationTestStatusesIntoSnapshot(
			a.context, a.snapshot, testStatuses, a.client,
		); err != nil {
			errsForPLRCreation = errors.Join(errsForPLRCreation, err)
		}
	}
	return errsForPLRCreation
}

func (a *Adapter) EnsureIntegrationPipelineRunsExist() (controller.OperationResult, error) {
	if gitops.HaveAppStudioTestsFinished(a.snapshot) {
		a.logger.Info("The Snapshot has finished testing.")
		return controller.ContinueProcessing()
	}
	integrationTestScenarios, err := a.loadAndFilterIntegrationTestScenarios()
	if err != nil {
		return controller.RequeueWithError(err)
	}
	var errsForPLRCreation error
	if integrationTestScenarios != nil && len(*integrationTestScenarios) > 0 {
		errsForPLRCreation = a.createEligibleIntegrationPipelineRuns(integrationTestScenarios)
	}
	result, err := a.markSnapshotPassedIfNoRequiredScenarios()
	if err != nil || result.CancelRequest {
		return result, err
	}
	// Return any pipeline creation errors after required scenario validation
	if errsForPLRCreation != nil {
		return controller.RequeueWithError(errsForPLRCreation)
	}
	return controller.ContinueProcessing()
}

// EnsureGlobalCandidateImageUpdated is an operation that ensure the ContainerImage in the Global Candidate List
// being updated when the Snapshot is created
func (a *Adapter) EnsureGlobalCandidateImageUpdated() (controller.OperationResult, error) {
	if !a.shouldUpdateGlobalCandidateList() {
		return controller.ContinueProcessing()
	}

	// TODO: remove this function call when we deprecate old application model
	// also remove function `updateGCLForOverrideSnapshot` entirely
	var err error
	if a.application != nil {
		err = a.updateGCLForOverrideSnapshot()
	} else {
		err = snapshot.UpdateGCLForOverrideSnapshot(a.context, a.client, a.loader, a.componentGroup, a.snapshot, a.logger)
	}
	if err != nil {
		return controller.RequeueWithError(err)
	}

	addedToGlobalCandidateListStatus := gitops.AddedToGlobalCandidateListStatus{
		Result:          true,
		Reason:          "The Snapshot's component(s) was/were added to the global candidate list",
		LastUpdatedTime: time.Now().Format(time.RFC3339),
	}

	annotationJson, err := json.Marshal(addedToGlobalCandidateListStatus)
	if err != nil {
		return controller.RequeueWithError(err)
	}

	// Mark the Snapshot as already added to global candidate list to prevent it from getting added again when the Snapshot
	// gets reconciled at a later time
	err = gitops.MarkSnapshotAsAddedToGlobalCandidateList(a.context, a.client, a.snapshot, string(annotationJson))
	if err != nil {
		a.logger.Error(err, "Failed to update the Snapshot's status to AddedToGlobalCandidateList")
		return controller.RequeueWithError(err)
	}

	return controller.ContinueProcessing()
}

// shouldUpdateGlobalCandidateList checks if the snapshot should update the global candidate list
func (a *Adapter) shouldUpdateGlobalCandidateList() bool {
	if !gitops.IsOverrideSnapshot(a.snapshot) {
		a.logger.Info("The Snapshot was not override type, will not update the global candidate list.")
		return false
	}

	// check both of the new GCL update check and old GCL update check
	if gitops.IsSnapshotMarkedAsAddedToGlobalCandidateList(a.snapshot) || gitops.IsSnapshotMarkedAsAddedToGlobalCandidateList_Legacy(a.snapshot) {
		a.logger.Info("The Snapshot's component was previously added to the global candidate list, skipping adding it.")
		return false
	}

	return true
}

// updateGCLForOverrideSnapshot handles updating global candidate list for override snapshots
// TODO: remove function once we deprecate old application model
func (a *Adapter) updateGCLForOverrideSnapshot() error {
	for _, snapshotComponent := range a.snapshot.Spec.Components {
		snapshotComponent := snapshotComponent //G601

		componentToUpdate, err := a.loader.GetComponent(a.context, a.client, snapshotComponent.Name, a.snapshot.Namespace)
		if err != nil {
			a.logger.Error(err, "Failed to get component from application, won't update global candidate list for this component", "application.Name", a.application.Name, "component.Name", snapshotComponent.Name)
			_, loaderError := h.HandleLoaderError(a.logger, err, snapshotComponent.Name, a.application.Name)
			if loaderError != nil {
				return loaderError
			}
			continue
		}

		// Validate image digest before updating
		if err := gitops.ValidateImageDigest(snapshotComponent.ContainerImage); err != nil {
			a.logger.Error(err, "containerImage cannot be updated to component Global Candidate List due to invalid digest in containerImage", "component.Name", snapshotComponent.Name, "snapshotComponent.ContainerImage", snapshotComponent.ContainerImage)
			continue
		}

		if err := gitops.UpdateComponentImageAndSource(a.context, a.client, a.snapshot, componentToUpdate, snapshotComponent.Source, snapshotComponent.ContainerImage); err != nil {
			return err
		}
	}

	return nil
}

// EnsureAllReleasesExist is an operation that will ensure that all pipeline Releases associated
// to the Snapshot and the Application's ReleasePlans exist.
// Otherwise, it will create new Releases for each ReleasePlan.
func (a *Adapter) EnsureAllReleasesExist() (controller.OperationResult, error) {
	if !a.shouldProcessReleases() {
		return controller.ContinueProcessing()
	}

	shouldRelease := a.getShouldRelease()

	releasePlans, err := a.getAutoReleasePlans(shouldRelease)
	if err != nil {
		return a.handleReleaseError(err, "Failed to get all ReleasePlans")
	}

	autoReleaseMessage := ""
	if len(*releasePlans) > 0 {
		if !gitops.IgnoreSupersession(a.snapshot.ObjectMeta) && a.isSnapshotOlderThanLastBuild(a.snapshot) {
			autoReleaseMessage = gitops.SnapshotSupersededMessage
		} else {
			if err := a.createMissingReleasesForReleasePlans(releasePlans, a.snapshot); err != nil {
				return a.handleReleaseError(err, "Failed to create new release")
			}
			autoReleaseMessage = "The Snapshot was auto-released"
		}
	} else {
		if !shouldRelease {
			autoReleaseMessage = "Skipping auto-release because the build pipeline's SHOULD_RELEASE result is 'false'"
		} else {
			autoReleaseMessage = "Skipping auto-release of the Snapshot because no ReleasePlans have the 'auto-release' label set to 'true'"
		}
	}

	err = gitops.MarkSnapshotAsAutoReleased(a.context, a.client, a.snapshot, autoReleaseMessage)
	if err != nil {
		a.logger.Error(err, "Failed to update the Snapshot's status to auto-released")
		return controller.RequeueWithError(err)
	}

	if autoReleaseMessage == gitops.SnapshotSupersededMessage {
		a.emitSupersededWaitDuration()
	}

	return controller.ContinueProcessing()
}

func (a *Adapter) emitSupersededWaitDuration() {
	if a.snapshot == nil {
		return
	}
	spanContext := ""
	if a.snapshot.Annotations != nil {
		spanContext = a.snapshot.Annotations[tracing.SpanContextAnnotation]
	}
	start := a.snapshot.CreationTimestamp.Time
	end := time.Now()
	for _, cond := range a.snapshot.Status.Conditions {
		if cond.Type == gitops.SnapshotAutoReleasedCondition {
			end = cond.LastTransitionTime.Time
			break
		}
	}
	extraAttrs := []attribute.KeyValue{
		tracing.NamespaceKey.String(a.snapshot.Namespace),
		tracing.SnapshotKey.String(a.snapshot.Name),
	}
	if app := a.snapshot.Spec.Application; app != "" {
		extraAttrs = append(extraAttrs, tracing.DeliveryApplicationKey.String(app))
	}
	if !tracing.EmitSupersededWaitDuration(spanContext, gitops.SnapshotSupersededMessage, start, end, extraAttrs...) {
		a.logger.Info("Skipped supersede waitDuration emission", "snapshot.Name", a.snapshot.Name)
	}
}

// shouldProcessReleases checks if snapshot is ready for release
func (a *Adapter) shouldProcessReleases() bool {
	canSnapshotBePromoted, reasons := gitops.CanSnapshotBePromoted(a.snapshot)
	if !canSnapshotBePromoted {
		a.logger.Info("The Snapshot won't be released.", "reasons", strings.Join(reasons, ","))
		return false
	}

	if gitops.IsSnapshotMarkedAsAutoReleased(a.snapshot) {
		a.logger.Info("The Snapshot was previously auto-released, skipping auto-release.")
		return false
	}

	return true
}

// getShouldRelease checks the Snapshot's annotation for the SHOULD_RELEASE
// value that was persisted by the build pipeline adapter at Snapshot creation time.
// Returns false only when the annotation is explicitly "false"; absence means release normally.
func (a *Adapter) getShouldRelease() bool {
	val, ok := gitops.AnnotationValue(a.snapshot, gitops.BuildPipelineRunShouldReleaseAnnotation)
	if ok && val == "false" {
		a.logger.Info("Snapshot SHOULD_RELEASE annotation is false, releases will be gated")
		return false
	}
	return true
}

// getAutoReleasePlans fetch release plans
func (a *Adapter) getAutoReleasePlans(shouldRelease bool) (*[]releasev1alpha1.ReleasePlan, error) {
	// TODO: remove application-specific branch
	var releasePlans *[]releasev1alpha1.ReleasePlan
	var err error
	if a.application != nil {
		releasePlans, err = a.loader.GetAutoReleasePlansForApplication(a.context, a.client, a.application, a.snapshot, shouldRelease)
	} else {
		releasePlans, err = a.loader.GetAutoReleasePlansForComponentGroup(a.context, a.client, a.componentGroup, a.snapshot, shouldRelease)
	}
	if err != nil {
		a.logger.Error(err, "Failed to get all ReleasePlans")
		return nil, err
	}
	return releasePlans, nil
}

// getLatestSnapshot re-reads the canonical Snapshot from the apiGroup it originated from, preserving
// the TypeMeta origin tag (for konflux-ci.dev Snapshots) so subsequent status patches continue to
// route to the correct kind.
// TODO: remove when we remove support for the old apiGroup
func (a *Adapter) getLatestSnapshot() (*applicationapiv1alpha1.Snapshot, error) {
	key := client.ObjectKeyFromObject(a.snapshot)
	if conversion.IsKonfluxSnapshot(a.snapshot) {
		konfluxSnapshot := &konfluxapiv1alpha1.Snapshot{}
		if err := a.client.Get(a.context, key, konfluxSnapshot); err != nil {
			return nil, err
		}
		converted := conversion.ConvertSnapshotNewToOld(*konfluxSnapshot)
		return &converted, nil
	}
	latestSnapshot := &applicationapiv1alpha1.Snapshot{}
	if err := a.client.Get(a.context, key, latestSnapshot); err != nil {
		return nil, err
	}
	return latestSnapshot, nil
}

// handleReleaseError updates snapshot status and determine controller op for failure
func (a *Adapter) handleReleaseError(err error, message string) (controller.OperationResult, error) {
	a.logger.Error(err, message)

	before := a.snapshot.DeepCopy()
	gitops.SetSnapshotIntegrationStatusAsError(a.snapshot, message+": "+err.Error())

	if patchErr := gitops.PatchSnapshotStatus(a.context, a.client, before, a.snapshot); patchErr != nil {
		a.logger.Error(patchErr, "Failed to mark snapshot integration status as invalid", "snapshot.Name", a.snapshot.Name)
		return a.RequeueIfYoungerThanThreshold(errors.Join(err, patchErr))
	}

	a.logger.LogAuditEvent("Snapshot integration status marked as Invalid. "+message, a.snapshot, h.LogActionUpdate)
	return a.RequeueIfYoungerThanThreshold(err)
}

// EnsureOverrideSnapshotValid is an operation that ensure the manually created override snapshot have valid
// digest and git source in snapshotComponents, mark it as invalid otherwise
// TODO: migrate to snapshot package for ComponentGroup version
func (a *Adapter) EnsureOverrideSnapshotValid() (controller.OperationResult, error) {
	if !gitops.IsOverrideSnapshot(a.snapshot) {
		a.logger.Info("The snapshot was not override snapshot, skipping")
		return controller.ContinueProcessing()
	}

	if gitops.IsSnapshotMarkedAsInvalid(a.snapshot) {
		a.logger.Info("The override snapshot has been marked as invalid, skipping")
		return controller.ContinueProcessing()
	}

	// validate all snapshotComponents' containerImages/source in snapshot, make all errors joined
	var errsForSnapshot error
	if a.application != nil {
		errsForSnapshot = a.validateOverrideSnapshotComponents()
	} else {
		errsForSnapshot = snapshot.ValidateOverrideSnapshotComponents(a.context, a.snapshot, a.componentGroup)
	}

	if errsForSnapshot != nil {
		a.logger.Error(errsForSnapshot, "mark the override snapshot as invalid due to invalid snapshotComponent")
		err := gitops.MarkSnapshotAsInvalid(a.context, a.client, a.snapshot, errsForSnapshot.Error())
		if err != nil {
			a.logger.Error(err, "Failed to update snapshot to Invalid",
				"snapshot.Namespace", a.snapshot.Namespace, "snapshot.Name", a.snapshot.Name)
			return controller.RequeueWithError(err)
		}
		a.logger.Info("Snapshot has been marked as invalid due to invalid snapshotComponent",
			"snapshot.Namespace", a.snapshot.Namespace, "snapshot.Name", a.snapshot.Name)
	}
	return controller.ContinueProcessing()
}

func (a *Adapter) validateOverrideSnapshotComponents() error {
	var errsForSnapshot error
	for _, snapshotComponent := range a.snapshot.Spec.Components {
		snapshotComponent := snapshotComponent //G601
		_, err := a.loader.GetComponent(a.context, a.client, snapshotComponent.Name, a.snapshot.Namespace)
		if err != nil {
			a.logger.Error(err, "Failed to get component from application", "application.Name", a.application.Name, "component.Name", snapshotComponent.Name)
			_, loaderError := h.HandleLoaderError(a.logger, err, snapshotComponent.Name, a.application.Name)
			if loaderError != nil {
				return loaderError
			} else {
				errsForSnapshot = errors.Join(errsForSnapshot, fmt.Errorf("snapshotComponent %s defined in snapshot %s doesn't exist under application %s/%s", snapshotComponent.Name, a.snapshot.Name, a.application.Namespace, a.application.Name))
			}
		}

		err = gitops.ValidateImageDigest(snapshotComponent.ContainerImage)
		if err != nil {
			a.logger.Error(err, "containerImage in snapshotComponent has invalid digest", "snapshotComponent.Name", snapshotComponent.Name, "snapshotComponent.ContainerImage", snapshotComponent.ContainerImage)
			errsForSnapshot = errors.Join(errsForSnapshot, err)
		}

		if !gitops.HaveGitSource(snapshotComponent) {
			a.logger.Error(err, "snapshotComponent has no git url/revision fields defined", "snapshotComponent.Name", snapshotComponent.Name, "snapshotComponent.ContainerImage", snapshotComponent.ContainerImage)
			errsForSnapshot = errors.Join(errsForSnapshot, err)
		}
	}

	return errsForSnapshot
}

// EnsureGroupSnapshotExist is an operation that ensure the group snapshot is created for component snapshots
// once a new component snapshot is created for a pull request and there are multiple existing PRs belonging to the same PR group
func (a *Adapter) EnsureGroupSnapshotExist() (controller.OperationResult, error) {
	if gitops.IsSnapshotCreatedByPACPushEvent(a.snapshot) {
		a.logger.Info("The snapshot is not created by PAC pull request, no need to create group snapshot")
		return controller.ContinueProcessing()
	}

	if !gitops.HasOwnedLabelValue(a.snapshot, gitops.SnapshotTypeLabel, gitops.SnapshotComponentType) {
		a.logger.Info("The snapshot is not a component snapshot, no need to create group snapshot for it")
		return controller.ContinueProcessing()
	}

	if gitops.HasPRGroupProcessed(a.snapshot) {
		a.logger.Info("The PR group info has been processed for this component snapshot, no need to process it again")
		return controller.ContinueProcessing()
	}
	if gitops.IsSnapshotMarkedAsCanceled(a.snapshot) {
		a.logger.Info("The snapshot has been marked as canceled, no need to create group snapshot")
		return controller.ContinueProcessing()
	}

	prGroupHash, prGroup := gitops.GetPRGroup(a.snapshot)
	if prGroupHash == "" || prGroup == "" {
		a.logger.Error(fmt.Errorf("NotFound"), fmt.Sprintf("Failed to get PR group label/annotation from snapshot %s/%s", a.snapshot.Namespace, a.snapshot.Name))
		err := gitops.AnnotateSnapshot(a.context, a.snapshot, gitops.PRGroupCreationAnnotation, fmt.Sprintf("Failed to get PR group label/annotation from snapshot %s/%s", a.snapshot.Namespace, a.snapshot.Name), a.client)
		if err != nil {
			return controller.RequeueWithError(err)
		}
		return controller.ContinueProcessing()
	}

	// check if all build plr have been processed for the given pr group
	haveAllPipelineRunProcessedForPrGroup, err := a.haveAllPipelineRunProcessedForPrGroup(prGroup, prGroupHash)
	if err != nil {
		return controller.RequeueWithError(err)
	}
	// don't need to create group snapshot if there is any unready pipelinerun for pr group
	if !haveAllPipelineRunProcessedForPrGroup {
		return controller.ContinueProcessing()
	}

	var groupSnapshot *applicationapiv1alpha1.Snapshot
	var componentSnapshotInfos []gitops.ComponentSnapshotInfo
	// TODO: Remove application branch once the application model is deprecated
	if a.application != nil {
		groupSnapshot, componentSnapshotInfos, err = a.prepareGroupSnapshotApplication(prGroup, prGroupHash)
	} else {
		groupSnapshot, componentSnapshotInfos, err = a.prepareGroupSnapshot(prGroup, prGroupHash)
	}
	if err != nil {
		a.logger.Error(err, "failed to prepare group snapshot")
		if h.IsUnrecoverableMetadataError(err) || clienterrors.IsNotFound(err) {
			err = gitops.AnnotateSnapshot(a.context, a.snapshot, gitops.PRGroupCreationAnnotation, fmt.Sprintf("failed to prepare group snapshot for pr group %s due to error %s, skipping group snapshot creation", prGroup, err.Error()), a.client)
			if err != nil {
				return controller.RequeueWithError(err)
			}
			return controller.ContinueProcessing()
		}
		return controller.RequeueWithError(err)

	}

	if groupSnapshot == nil {
		a.logger.Info(fmt.Sprintf("The number %d of component snapshots belonging to this pr group hash %s is less than 2, skipping group snapshot creation", len(componentSnapshotInfos), prGroupHash))
		err = gitops.AnnotateSnapshot(a.context, a.snapshot, gitops.PRGroupCreationAnnotation, fmt.Sprintf("The number %d of component snapshots belonging to this pr group hash %s is less than 2, skipping group snapshot creation", len(componentSnapshotInfos), prGroupHash), a.client)
		if err != nil {
			return controller.RequeueWithError(err)
		}
		return controller.ContinueProcessing()
	}

	err = a.client.Create(a.context, groupSnapshot)
	if err != nil {
		a.logger.Error(err, "Failed to create group snapshot")
		if clienterrors.IsForbidden(err) {
			// notify all component snapshots that group snapshot is not created for them due to
			err = gitops.NotifyComponentSnapshotsInGroupSnapshot(a.context, a.client, componentSnapshotInfos, fmt.Sprintf(gitops.FailedToCreateGroupSnapshotMsg+" %s due to error %s", prGroup, err.Error()))
			if err != nil {
				a.logger.Error(err, fmt.Sprintf("Failed to annotate the component snapshots of pr group %s", prGroup))
				return controller.RequeueWithError(err)
			}
			return controller.StopProcessing()
		}
		return controller.RequeueWithError(err)
	}

	// notify all component snapshots that group snapshot is created for them
	err = gitops.NotifyComponentSnapshotsInGroupSnapshot(a.context, a.client, componentSnapshotInfos, fmt.Sprintf("Group snapshot %s/%s is created for pr group %s", groupSnapshot.Namespace, groupSnapshot.Name, prGroup))
	if err != nil {
		a.logger.Error(err, fmt.Sprintf("Failed to annotate the component snapshots for group snapshot %s/%s", a.snapshot.Namespace, a.snapshot.Name))
		return controller.RequeueWithError(err)
	}
	return controller.ContinueProcessing()
}

// createMissingReleasesForReleasePlans checks if there's existing Releases for a given list of ReleasePlans and creates
// new ones if they are missing. In case the Releases can't be created, an error will be returned.
func (a *Adapter) createMissingReleasesForReleasePlans(releasePlans *[]releasev1alpha1.ReleasePlan, snapshot *applicationapiv1alpha1.Snapshot) error {
	releases, err := a.loader.GetReleasesWithSnapshot(a.context, a.client, a.snapshot)
	if err != nil {
		return err
	}

	firstRelease := true
	for _, releasePlan := range *releasePlans {
		releasePlan := releasePlan // G601
		existingRelease := release.FindMatchingReleaseWithReleasePlan(releases, releasePlan)
		if existingRelease != nil {
			a.logger.Info("Found existing Release",
				"snapshot.Name", snapshot.Name,
				"releasePlan.Name", releasePlan.Name,
				"release.Name", existingRelease.Name)
		} else {
			err = a.createAutomatedRelease(&releasePlan, snapshot)
			if err != nil {
				return err
			}
		}
		// Register the first release time for metrics calculation
		if firstRelease {
			startTime, ok := gitops.GetAppStudioTestsFinishedTime(a.snapshot)
			if ok {
				metrics.RegisterReleaseLatency(startTime)
				firstRelease = false
			}
		}
	}
	return nil
}

// createAutomatedRelease  creates a new release for a given releasePlan and snapshot and marks it as automated.
// In case the Releases can't be created or their status can't be updated, an error will be returned.
func (a *Adapter) createAutomatedRelease(releasePlan *releasev1alpha1.ReleasePlan, snapshot *applicationapiv1alpha1.Snapshot) error {
	newRelease := release.NewReleaseForReleasePlan(a.context, releasePlan, snapshot)
	err := retry.OnError(retry.DefaultRetry, func(_ error) bool { return true }, func() error {
		err := a.client.Create(a.context, newRelease)
		if err != nil {
			return err
		}
		a.logger.LogAuditEvent("Created a new Release", newRelease, h.LogActionAdd,
			"releasePlan.Name", releasePlan.Name)
		return nil
	})
	if err != nil {
		return err
	}

	patch := client.MergeFrom(newRelease.DeepCopy())
	newRelease.SetAutomated()
	err = retry.OnError(retry.DefaultRetry, func(_ error) bool { return true }, func() error {
		err = a.client.Status().Patch(a.context, newRelease, patch)
		if err != nil {
			return err
		}
		a.logger.Info("Marked Release status automated", "release.Name", newRelease.Name)
		return nil
	})
	if err != nil {
		return err
	}
	return nil
}

// shouldUpdateIntegrationGitResolver checks if the integration test resolver should be updated based on the source repo
func shouldUpdateIntegrationGitResolver(integrationTestScenario *v1beta2.IntegrationTestScenario, snapshot *applicationapiv1alpha1.Snapshot) bool {
	// only "pull-requests" are applicable
	if gitops.IsSnapshotCreatedByPACPushEvent(snapshot) {
		return false
	}

	// only integrationTestScenarios with the pipelineRun resourceKind can update their task references
	if integrationTestScenario.Spec.ResolverRef.ResourceKind != tektonconsts.ResourceKindPipelineRun {
		return false
	}
	return true
}

// createIntegrationPipelineRun creates and returns a new integration PipelineRun. The Pipeline information and the parameters to it
// will be extracted from the given integrationScenario. The integration's Snapshot will also be passed to the integration PipelineRun.
func (a *Adapter) createIntegrationPipelineRun(integrationTestScenario *v1beta2.IntegrationTestScenario) (*tektonv1.PipelineRun, error) {
	a.logger.Info("Creating new pipelinerun for integrationTestscenario",
		"integrationTestScenario.Name", integrationTestScenario.Name)

	pipelineRunBuilder, err := tekton.NewIntegrationPipelineRun(a.client, a.context, a.loader, a.logger, integrationTestScenario.Name, a.snapshot.Namespace, integrationTestScenario, a.snapshot)
	if err != nil {
		return nil, err
	}

	definedServiceAccountName := pipelineRunBuilder.Spec.TaskRunTemplate.ServiceAccountName
	serviceAccountName, fallbackReason, err := a.selectPipelineServiceAccount(integrationTestScenario, definedServiceAccountName)
	if err != nil {
		return nil, err
	}

	pipelineRunBuilder = pipelineRunBuilder.WithSnapshot(a.snapshot, integrationTestScenario).
		WithIntegrationLabels(integrationTestScenario).
		WithIntegrationAnnotations(integrationTestScenario).
		WithApplication(a.application). // TODO: remove once application-specific code is deprecated
		WithComponentGroup(a.componentGroup).
		WithDefaultServiceAccount(serviceAccountName).
		WithServiceAccountFallback(fallbackReason).
		WithExtraParams(integrationTestScenario.Spec.Params).
		WithFinalizer(h.IntegrationPipelineRunFinalizer).
		WithIntegrationTimeouts(integrationTestScenario, a.logger.Logger)
	if a.shouldAddComponentImageParams(integrationTestScenario, definedServiceAccountName) {
		pipelineRunBuilder = pipelineRunBuilder.WithComponentImage(a.snapshot, a.logger.Logger)
	}

	if shouldUpdateIntegrationGitResolver(integrationTestScenario, a.snapshot) {
		a.logger.Info("use the integration test task/taskrun from the code in the pr of snapshot", "integrationTestScneario.Name", integrationTestScenario.Name)
		pipelineRunBuilder.WithUpdatedTasksGitResolver(a.snapshot)
		pipelineRunBuilder.WithUpdatedPipelineGitResolver(a.snapshot)
	}

	if err = a.addImagePullSecrets(pipelineRunBuilder, serviceAccountName); err != nil {
		return nil, err
	}

	pipelineRun := pipelineRunBuilder.AsPipelineRun()

	err = ctrl.SetControllerReference(a.snapshot, pipelineRun, a.client.Scheme())
	if err != nil {
		return nil, fmt.Errorf("failed to set snapshot %s as ControllerReference of pipelineRun: %w", a.snapshot.Name, err)
	}
	err = a.client.Create(a.context, pipelineRun)
	if err != nil {
		return nil, fmt.Errorf("failed to call client.Create to create pipelineRun for snapshot %s: %w", a.snapshot.Name, err)
	}

	go metrics.RegisterNewIntegrationPipelineRun()

	a.logger.LogAuditEvent("IntegrationTestscenario pipeline has been created", pipelineRun, h.LogActionAdd,
		"integrationTestScenario.Name", integrationTestScenario.Name)
	if gitops.IsSnapshotNotStarted(a.snapshot) {
		err := gitops.MarkSnapshotIntegrationStatusAsInProgress(a.context, a.client, a.snapshot, "Snapshot starts being tested by the integrationPipelineRun")
		if err != nil {
			a.logger.Error(err, "Failed to update integration status condition to in progress for snapshot")
		} else {
			a.logger.LogAuditEvent("Snapshot integration status marked as In Progress. Snapshot starts being tested by the integrationPipelineRun",
				a.snapshot, h.LogActionUpdate)
		}
	}
	return pipelineRun, nil
}

// selectPipelineServiceAccount returns the ServiceAccount that an integration PipelineRun for the
// adapter's Snapshot runs as when its definition names none (STONEINTG-1800), and the reason when that
// is a fallback. On a component Snapshot it is its-pipeline-<component>, with the component taken from
// the Snapshot's component label, when the scenario sets component-service-account to "true". It falls
// back to the shared runner when that account does not exist or lists no push secret of the component:
// a run on the account could then pull no private image and could not attest. A scenario that does not
// opt in keeps the shared runner, and nothing is linked. Every other Snapshot keeps the shared runner.
// definedServiceAccountName is the ServiceAccount the PipelineRun definition of the scenario names; it
// always wins, and the push secret is linked for it only when it is its-pipeline-<component>, which
// opts that run in on its own.
func (a *Adapter) selectPipelineServiceAccount(scenario *v1beta2.IntegrationTestScenario, definedServiceAccountName string) (string, string, error) {
	componentName, _ := keys.GetLabel(a.snapshot, keys.BuildComponent())
	if !gitops.IsComponentSnapshot(a.snapshot) || componentName == "" {
		return tektonconsts.DefaultIntegrationPipelineServiceAccount, "", nil
	}
	componentAccountName := h.ComponentIntegrationPipelineServiceAccountName(componentName)
	// A name in the PipelineRun definition wins. Linking happens only for its-pipeline-<component>.
	if definedServiceAccountName != "" && definedServiceAccountName != componentAccountName {
		return tektonconsts.DefaultIntegrationPipelineServiceAccount, "", nil
	}
	if definedServiceAccountName != componentAccountName && !h.ScenarioUsesComponentServiceAccount(scenario) {
		return tektonconsts.DefaultIntegrationPipelineServiceAccount, "", nil
	}

	fallbackReason, err := a.linkComponentPushSecret(componentName)
	if err != nil {
		return "", "", err
	}
	if fallbackReason != "" && definedServiceAccountName == "" {
		return tektonconsts.DefaultIntegrationPipelineServiceAccount, fallbackReason, nil
	}

	return componentAccountName, "", nil
}

// shouldAddComponentImageParams reports whether the PipelineRun should carry image-url and image-digest.
// Those params belong with the component service account: the scenario opted in, or its PipelineRun
// definition names its-pipeline-<component>. WithComponentImage still adds nothing for a Snapshot
// that is not a component Snapshot or that holds no image digest.
func (a *Adapter) shouldAddComponentImageParams(scenario *v1beta2.IntegrationTestScenario, definedServiceAccountName string) bool {
	if h.ScenarioUsesComponentServiceAccount(scenario) {
		return true
	}
	componentName, found := keys.GetLabel(a.snapshot, keys.BuildComponent())
	return found && definedServiceAccountName == h.ComponentIntegrationPipelineServiceAccountName(componentName)
}

// linkComponentPushSecret links the push secret of the component to its-pipeline-<component>
// (STONEINTG-1804) and returns the reason why a PipelineRun cannot use that account, empty when it can.
// The outcome is kept for the reconcile pass, so a Snapshot with several scenarios lists the
// ImageRepositories once and every PipelineRun gets the same answer. It returns an error only for a
// failure that isRetryablePipelineRunCreationError recognizes, so that both callers requeue; that
// failure is tried again with the next PipelineRun of the pass. Together with a push secret it links
// the secrets of the shared runner account (see sharedRunnerSecretNames).
func (a *Adapter) linkComponentPushSecret(componentName string) (string, error) {
	if a.pushSecretLinkChecked {
		return a.serviceAccountFallbackReason, nil
	}

	linked := false
	imageRepositories, err := a.loader.GetImageRepositoriesForComponent(a.context, a.client, componentName, a.snapshot.Namespace)
	switch {
	case meta.IsNoMatchError(err):
		// The cluster does not serve the ImageRepository kind, so there is nothing to link.
		err = nil
	case err != nil:
		err = fmt.Errorf("failed to list the ImageRepositories of component %s/%s: %w", a.snapshot.Namespace, componentName, err)
	default:
		var sharedSecretNames []string
		if sharedSecretNames, err = a.sharedRunnerSecretNames(); err == nil {
			linked, err = h.LinkComponentPushSecrets(a.context, a.client, a.logger, a.snapshot.Namespace, componentName, *imageRepositories, sharedSecretNames...)
		}
	}
	if isRetryablePipelineRunCreationError(err) {
		return "", fmt.Errorf("failed to link the push secret of component %s: %w", componentName, err)
	}
	switch {
	case clienterrors.IsNotFound(err):
		a.logger.Info("The integration pipeline ServiceAccount of the component does not exist",
			"component.Name", componentName)
		a.serviceAccountFallbackReason = tektonconsts.ServiceAccountFallbackAccountMissing
	case err != nil:
		a.logger.Error(err, "Failed to link the component's push secret to the integration pipeline ServiceAccount",
			"component.Name", componentName)
		a.serviceAccountFallbackReason = tektonconsts.ServiceAccountFallbackNoPushSecret
	case !linked:
		a.logger.Info("Found no push secret to link to the integration pipeline ServiceAccount",
			"component.Name", componentName)
		a.serviceAccountFallbackReason = tektonconsts.ServiceAccountFallbackNoPushSecret
	}
	a.pushSecretLinkChecked = true

	return a.serviceAccountFallbackReason, nil
}

// sharedRunnerSecretNames returns the names in the secrets list of konflux-integration-runner in the
// Snapshot's namespace that its-pipeline-<component> lists too (see h.SharedRunnerSecretNames), so
// that a test running as the component's account has the registry logins users linked to the shared
// account. A namespace without the shared account has nothing to copy. It returns an error only for a
// failure that isRetryablePipelineRunCreationError recognizes; any other failure is logged and nothing
// is copied, so that it is not taken for a reason to fall back to the shared account.
func (a *Adapter) sharedRunnerSecretNames() ([]string, error) {
	runner, err := a.loader.GetServiceAccount(a.context, a.client, tektonconsts.DefaultIntegrationPipelineServiceAccount, a.snapshot.Namespace)
	switch {
	case clienterrors.IsNotFound(err):
		return nil, nil
	case isRetryablePipelineRunCreationError(err):
		return nil, fmt.Errorf("failed to read ServiceAccount %s/%s: %w", a.snapshot.Namespace, tektonconsts.DefaultIntegrationPipelineServiceAccount, err)
	case err != nil:
		a.logger.Error(err, "Failed to read the shared integration pipeline ServiceAccount, none of its secrets are copied",
			"serviceAccount", tektonconsts.DefaultIntegrationPipelineServiceAccount)
		return nil, nil
	}

	return h.SharedRunnerSecretNames(runner), nil
}

// addImagePullSecrets names, in the pod template of a PipelineRun that runs as its-pipeline-<component>,
// the imagePullSecrets of the shared runner account and then those of its-pipeline-<component>, so
// that the node pulls step images with the logins it has today (STONEINTG-1800). A taskRunSpecs entry
// that names another account gets the imagePullSecrets of that account. Nothing is written to an
// account. It does nothing when componentAccountName is the shared runner, when the PipelineRun does
// not run as componentAccountName, when its definition has its own list, or when the shared runner
// lists none. It returns an error only for a failure that isRetryablePipelineRunCreationError
// recognizes; after any other failure to read an account it logs and sets nothing.
func (a *Adapter) addImagePullSecrets(pipelineRun *tekton.IntegrationPipelineRun, componentAccountName string) error {
	template := pipelineRun.Spec.TaskRunTemplate
	if componentAccountName == tektonconsts.DefaultIntegrationPipelineServiceAccount || template.ServiceAccountName != componentAccountName ||
		(template.PodTemplate != nil && len(template.PodTemplate.ImagePullSecrets) > 0) {
		return nil
	}

	accountNames := []string{componentAccountName, tektonconsts.DefaultIntegrationPipelineServiceAccount}
	for _, taskRunSpec := range pipelineRun.Spec.TaskRunSpecs {
		if name := taskRunSpec.ServiceAccountName; name != "" && !slices.Contains(accountNames, name) {
			accountNames = append(accountNames, name)
		}
	}
	secretNames := map[string][]string{}
	for _, accountName := range accountNames {
		account, err := a.loader.GetServiceAccount(a.context, a.client, accountName, a.snapshot.Namespace)
		switch {
		case clienterrors.IsNotFound(err):
			continue
		case isRetryablePipelineRunCreationError(err):
			return fmt.Errorf("failed to read ServiceAccount %s/%s: %w", a.snapshot.Namespace, accountName, err)
		case err != nil:
			a.logger.Error(err, "Failed to read a ServiceAccount, the PipelineRun gets no imagePullSecrets",
				"serviceAccount", accountName)
			return nil
		}
		for _, ref := range account.ImagePullSecrets {
			if ref.Name != "" && !slices.Contains(secretNames[accountName], ref.Name) {
				secretNames[accountName] = append(secretNames[accountName], ref.Name)
			}
		}
	}

	runnerSecretNames := secretNames[tektonconsts.DefaultIntegrationPipelineServiceAccount]
	if len(runnerSecretNames) == 0 {
		return nil
	}
	for _, name := range secretNames[componentAccountName] {
		if !slices.Contains(runnerSecretNames, name) {
			runnerSecretNames = append(runnerSecretNames, name)
		}
	}
	pipelineRun.WithImagePullSecrets(componentAccountName, runnerSecretNames)
	for _, accountName := range accountNames[1:] {
		pipelineRun.WithImagePullSecrets(accountName, secretNames[accountName])
	}

	return nil
}

// RequeueIfYoungerThanThreshold checks if the adapter's snapshot is younger than the threshold defined
// in the function.  If it is, the function returns an operation result instructing the reconciler
// to requeue the object and the error message passed to the function.  If not, the function returns
// an operation result instructing the reconciler NOT to requeue the object.
func (a *Adapter) RequeueIfYoungerThanThreshold(retErr error) (controller.OperationResult, error) {
	if h.IsObjectYoungerThanThreshold(a.snapshot, SnapshotRetryTimeout) {
		return controller.RequeueWithError(retErr)
	}
	return controller.ContinueProcessing()
}

// isRetryablePipelineRunCreationError reports whether a PipelineRun creation failure
// is a known transient API or transport error. Every other failure is terminal,
// including invalid resources, admission denials, and resolver errors.
// AlreadyExists is retryable because these PipelineRuns are created with generateName,
// so the next attempt receives a new name. Conflict stays terminal: that status is an
// update resourceVersion mismatch and is not the create-name collision.
func isRetryablePipelineRunCreationError(err error) bool {
	if err == nil {
		return false
	}
	return clienterrors.IsTimeout(err) ||
		clienterrors.IsServerTimeout(err) ||
		clienterrors.IsAlreadyExists(err) ||
		clienterrors.IsTooManyRequests(err) ||
		clienterrors.IsServiceUnavailable(err) ||
		clienterrors.IsInternalError(err) ||
		clienterrors.IsUnexpectedServerError(err) ||
		errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		utilnet.IsTimeout(err) ||
		utilnet.IsProbableEOF(err) ||
		utilnet.IsConnectionReset(err) ||
		utilnet.IsConnectionRefused(err) ||
		utilnet.IsHTTP2ConnectionLost(err)
}

// handlePipelineCreationError records a failed PipelineRun creation.
// A retryable API or transport error is returned for requeue and leaves the scenario status unchanged.
// Any other error is stored as TestInvalid. StopProcessing tells the caller to finish this scenario
// and continue the remaining re-runs. A failure to persist that status is returned for requeue.
func (a *Adapter) handlePipelineCreationError(err error, integrationTestScenario *v1beta2.IntegrationTestScenario, testStatuses *intgteststat.SnapshotIntegrationTestStatuses) (controller.OperationResult, error) {
	a.logger.Error(err, "Failed to create pipelineRun for snapshot and scenario",
		"integrationScenario.Name", integrationTestScenario.Name)
	if isRetryablePipelineRunCreationError(err) {
		return controller.RequeueWithError(err)
	}
	testStatuses.UpdateTestStatusIfChanged(
		integrationTestScenario.Name, intgteststat.IntegrationTestStatusTestInvalid,
		fmt.Sprintf("Creation of pipelineRun failed during creation due to: %s.", err))
	itsErr := gitops.WriteIntegrationTestStatusesIntoSnapshot(a.context, a.snapshot, testStatuses, a.client)
	if itsErr != nil {
		a.logger.Error(itsErr, "Failed to write Test Status into Snapshot")
		return controller.RequeueWithError(itsErr)
	}
	return controller.StopProcessing()
}

// prepareGroupSnapshot prepares a Group Snapshot based on the existing component Snapshots which belong to the same PR group
// It contains all of the updated components from each of the component Snapshots, while the rest of the components are taken from the Global Candidate List
func (a *Adapter) prepareGroupSnapshot(prGroup, prGroupHash string) (*applicationapiv1alpha1.Snapshot, []gitops.ComponentSnapshotInfo, error) {
	snapshotComponents := make([]applicationapiv1alpha1.SnapshotComponent, 0)
	componentSnapshotInfos := make([]gitops.ComponentSnapshotInfo, 0)
	ownerName := a.componentGroup.Name
	ownerLabel := gitops.ComponentGroupNameLabel
	namespace := a.componentGroup.Namespace
	snapshotComponentsFromGCL, invalidComponents := snapshot.GetSnapshotComponentsFromGCL(a.componentGroup, a.logger)
	isGroupSnapshotCreationEnforced := metadata.HasAnnotationWithValue(a.componentGroup, h.AlwaysCreateGroupSnapshotAnnotationName, "true")

	componentsToCheck, err := a.loader.GetComponentsFromSnapshotForPRGroup(a.context, a.client, namespace, prGroupHash, ownerName, ownerLabel)
	if err != nil {
		return nil, nil, err
	}
	if len(componentsToCheck) < 2 && !isGroupSnapshotCreationEnforced {
		a.logger.Info(fmt.Sprintf("The number %d of components affected by this PR group %s is less than 2, skipping group snapshot creation", len(componentsToCheck), prGroup))
		return nil, nil, nil
	}

	for _, groupComponent := range a.componentGroup.Spec.Components {
		groupComponent := groupComponent // G601

		componentInCheck := false
		for _, tup := range componentsToCheck {
			if tup.ComponentName == groupComponent.Name {
				componentInCheck = true
				break
			}
		}

		if componentInCheck {
			snapshots, err := a.loader.GetMatchingComponentSnapshotsForComponentAndPRGroupHash(a.context, a.client, namespace, groupComponent.Name, groupComponent.ComponentVersion.Name, prGroupHash, ownerName, ownerLabel)
			if err != nil {
				a.logger.Error(err, "Failed to fetch Snapshots for component", "component.Name", groupComponent.Name)
				return nil, nil, err
			}
			foundSnapshotWithOpenedPR, statusCode, err := a.status.FindSnapshotWithOpenedPR(a.context, snapshots, a.snapshot)
			if err != nil {
				a.logger.Error(err, "failed to find snapshot with open PR or MR", "statusCode", statusCode)
				return nil, nil, err
			}
			if foundSnapshotWithOpenedPR != nil {
				a.logger.Info("PR/MR in snapshot is opened, will find snapshotComponent and add to groupSnapshot")
				snapshotComponent := gitops.FindMatchingSnapshotComponent(foundSnapshotWithOpenedPR, groupComponent.Name, groupComponent.ComponentVersion.Name)
				buildPipelineRun, _ := gitops.LabelValue(foundSnapshotWithOpenedPR, gitops.BuildPipelineRunNameLabel)
				repoURL, _ := gitops.AnnotationValue(foundSnapshotWithOpenedPR, gitops.PipelineAsCodeRepoUrlAnnotation)
				pullRequest, _ := gitops.AnnotationValue(foundSnapshotWithOpenedPR, gitops.PipelineAsCodePullRequestAnnotation)
				componentSnapshotInfos = append(componentSnapshotInfos, gitops.ComponentSnapshotInfo{
					Component:         groupComponent.Name,
					BuildPipelineRun:  buildPipelineRun,
					Snapshot:          foundSnapshotWithOpenedPR.Name,
					Namespace:         a.snapshot.Namespace,
					RepoUrl:           repoURL,
					PullRequestNumber: pullRequest,
					Version:           groupComponent.ComponentVersion.Name,
				})
				snapshotComponents = append(snapshotComponents, snapshotComponent)
				continue
			}
		}

		a.logger.Info("can't find snapshot with open pull/merge request for component, try to find snapshotComponent from Global Candidate List", "component", groupComponent.Name)
		// if there is no component snapshot found for open PR/MR, we get snapshotComponent from gcl
		snapshotComponent, err := snapshot.FetchSnapshotComponentFromGCL(groupComponent.Name, groupComponent.ComponentVersion.Name, snapshotComponentsFromGCL, invalidComponents)
		if err != nil {
			a.logger.Error(err, "component cannot be added to snapshot", "component.Name", groupComponent.Name)
			continue
		}
		if snapshotComponent != nil {
			a.logger.Info("component with containerImage from Global Candidate List will be added to group snapshot", "component.Name", snapshotComponent.Name)
			snapshotComponents = append(snapshotComponents, *snapshotComponent)
		} else {
			a.logger.Info("component cannot be added to snapshot, no GCL entries found for it", "component.Name", groupComponent.Name)
		}
	}

	// if the valid component snapshot from open MR/PR is less than 2, won't create group snapshot
	requiredComponentSnapshotInfos := 2
	if isGroupSnapshotCreationEnforced {
		requiredComponentSnapshotInfos = 1
	}
	if len(componentSnapshotInfos) < requiredComponentSnapshotInfos {
		return nil, componentSnapshotInfos, nil
	}

	groupSnapshot := snapshot.NewSnapshot(a.componentGroup, &snapshotComponents)
	err = ctrl.SetControllerReference(a.componentGroup, groupSnapshot, a.client.Scheme())
	if err != nil {
		a.logger.Error(err, "failed to set owner reference to group snapshot")
		return nil, nil, err
	}

	groupSnapshot, err = gitops.SetAnnotationAndLabelForGroupSnapshot(groupSnapshot, a.snapshot, componentSnapshotInfos)
	if err != nil {
		a.logger.Error(err, "failed to annotate group snapshot")
		return nil, nil, err
	}

	return groupSnapshot, componentSnapshotInfos, nil
}

// prepareGroupSnapshotApplication prepares a Group Snapshot based on the existing component Snapshots which belong to the same PR group
// It contains all of the updated components from each of the component Snapshots, while the rest of the components are taken from the Global Candidate List
func (a *Adapter) prepareGroupSnapshotApplication(prGroup, prGroupHash string) (*applicationapiv1alpha1.Snapshot, []gitops.ComponentSnapshotInfo, error) {
	snapshotComponents := make([]applicationapiv1alpha1.SnapshotComponent, 0)
	componentSnapshotInfos := make([]gitops.ComponentSnapshotInfo, 0)
	ownerName := a.application.Name
	ownerLabel := gitops.ApplicationNameLabel
	namespace := a.application.Namespace
	components, err := a.loader.GetAllApplicationComponents(a.context, a.client, a.application)
	if err != nil {
		return nil, nil, err
	}

	isGroupSnapshotCreationEnforced := metadata.HasAnnotationWithValue(a.application, h.AlwaysCreateGroupSnapshotAnnotationName, "true")

	componentsToCheck, err := a.loader.GetComponentsFromSnapshotForPRGroup(a.context, a.client, namespace, prGroupHash, ownerName, ownerLabel)
	if err != nil {
		return nil, nil, err
	}
	if len(componentsToCheck) < 2 && !isGroupSnapshotCreationEnforced {
		a.logger.Info(fmt.Sprintf("The number %d of components affected by this PR group %s is less than 2, skipping group snapshot creation", len(componentsToCheck), prGroup))
		return nil, nil, nil
	}
	for _, applicationComponent := range *components {
		applicationComponent := applicationComponent // G601

		//nolint:govet  // Allow parameter inference
		contains := false
		for _, tup := range componentsToCheck {
			if tup.ComponentName == applicationComponent.Name {
				contains = true
			}
		}
		if contains {
			snapshots, err := a.loader.GetMatchingComponentSnapshotsForComponentAndPRGroupHash(a.context, a.client, namespace, applicationComponent.Name, a.snapshot.Labels[gitops.SnapshotComponentVersionLabel], prGroupHash, ownerName, ownerLabel)
			if err != nil {
				a.logger.Error(err, "Failed to fetch Snapshots for component", "component.Name", applicationComponent.Name)
				return nil, nil, err
			}
			foundSnapshotWithOpenedPR, statusCode, err := a.status.FindSnapshotWithOpenedPR(a.context, snapshots, a.snapshot)
			if err != nil {
				a.logger.Error(err, "failed to find snapshot with open PR or MR", "statusCode", statusCode)
				return nil, nil, err
			}
			if foundSnapshotWithOpenedPR != nil {
				a.logger.Info("PR/MR in snapshot is opened, will find snapshotComponent and add to groupSnapshot")
				snapshotComponent := gitops.FindMatchingSnapshotComponent(foundSnapshotWithOpenedPR, applicationComponent.Name, "")
				buildPipelineRun, _ := gitops.LabelValue(foundSnapshotWithOpenedPR, gitops.BuildPipelineRunNameLabel)
				repoURL, _ := gitops.AnnotationValue(foundSnapshotWithOpenedPR, gitops.PipelineAsCodeRepoUrlAnnotation)
				pullRequest, _ := gitops.AnnotationValue(foundSnapshotWithOpenedPR, gitops.PipelineAsCodePullRequestAnnotation)
				componentSnapshotInfos = append(componentSnapshotInfos, gitops.ComponentSnapshotInfo{
					Component:         applicationComponent.Name,
					BuildPipelineRun:  buildPipelineRun,
					Snapshot:          foundSnapshotWithOpenedPR.Name,
					Namespace:         a.snapshot.Namespace,
					RepoUrl:           repoURL,
					PullRequestNumber: pullRequest,
				})
				snapshotComponents = append(snapshotComponents, snapshotComponent)
				continue
			}
		}

		a.logger.Info("can't find snapshot with open pull/merge request for component, try to find snapshotComponent from Global Candidate List", "component", applicationComponent.Name)
		// if there is no component snapshot found for open PR/MR, we get snapshotComponent from gcl
		snapshotComponent, err := a.fetchSnapshotComponentFromApplicationGCL(&applicationComponent)
		if err != nil {
			a.logger.Error(err, "component cannot be added to snapshot", "component.Name", applicationComponent.Name)
			continue
		}
		a.logger.Info("component with containerImage from Global Candidate List will be added to group snapshot", "component.Name", snapshotComponent.Name)
		snapshotComponents = append(snapshotComponents, *snapshotComponent)
	}

	// if the valid component snapshot from open MR/PR is less than 2, won't create group snapshot
	requiredComponentSnapshotInfos := 2
	if isGroupSnapshotCreationEnforced {
		requiredComponentSnapshotInfos = 1
	}
	if len(componentSnapshotInfos) < requiredComponentSnapshotInfos {
		return nil, componentSnapshotInfos, nil
	}

	var groupSnapshot *applicationapiv1alpha1.Snapshot

	groupSnapshot = gitops.NewSnapshot(a.application, &snapshotComponents)
	err = ctrl.SetControllerReference(a.application, groupSnapshot, a.client.Scheme())
	if err != nil {
		a.logger.Error(err, "failed to set owner reference to group snapshot")
		return nil, nil, err
	}

	groupSnapshot, err = gitops.SetAnnotationAndLabelForGroupSnapshot(groupSnapshot, a.snapshot, componentSnapshotInfos)
	if err != nil {
		a.logger.Error(err, "failed to annotate group snapshot")
		return nil, nil, err
	}

	// Propagate span context from triggering snapshot
	if tp := a.snapshot.Annotations[tracing.SpanContextAnnotation]; tp != "" {
		groupSnapshot.Annotations[tracing.SpanContextAnnotation] = tp
	}

	return groupSnapshot, componentSnapshotInfos, nil
}

// fetchSnapshotComponentFromApplicationGCL fetches a Snapshot component from the Application's GCL
// TODO: Remove once the application model is fully deprecated [APPLICATION]
func (a *Adapter) fetchSnapshotComponentFromApplicationGCL(component *applicationapiv1alpha1.Component) (*applicationapiv1alpha1.SnapshotComponent, error) {
	var snapshotComponent applicationapiv1alpha1.SnapshotComponent
	componentSource, err := gitops.GetComponentSourceFromComponent(component)
	if err != nil {
		return nil, fmt.Errorf("component cannot be added to snapshot for application due to missing git source")
	}
	containerImage := component.Status.LastPromotedImage

	if containerImage == "" {
		return nil, fmt.Errorf("component cannot be added to snapshot for application due to missing containerImage")
	}

	// if the containerImage doesn't have a valid digest, the component
	// will not be added to snapshot
	err = gitops.ValidateImageDigest(containerImage)
	if err != nil {
		return nil, fmt.Errorf("component cannot be added to snapshot for application due to invalid digest in containerImage")
	}
	snapshotComponent = applicationapiv1alpha1.SnapshotComponent{
		Name:           component.Name,
		ContainerImage: containerImage,
		Source:         *componentSource,
	}
	return &snapshotComponent, nil
}

// haveAllPipelineRunProcessedForPrGroup checks if all build plr has been processed for the given pr group
func (a *Adapter) haveAllPipelineRunProcessedForPrGroup(prGroup, prGroupHash string) (bool, error) {
	var pipelineRuns *[]tektonv1.PipelineRun
	var err error
	if a.application != nil {
		pipelineRuns, err = a.loader.GetPipelineRunsWithPRGroupHashForApplication(a.context, a.client, a.snapshot.Namespace, prGroupHash, a.application.Name)
		if err != nil {
			a.logger.Error(err, fmt.Sprintf("Failed to get build pipelineRuns for given pr group hash %s", prGroupHash))
			return false, err
		}

	} else {
		pipelineRuns, err = a.loader.GetPipelineRunsWithPRGroupHash(a.context, a.client, a.snapshot.Namespace, prGroupHash)
		if err != nil {
			a.logger.Error(err, fmt.Sprintf("Failed to get build pipelineRuns for given pr group hash %s", prGroupHash))
			return false, err
		}
		pipelineRuns = a.filterPipelineRunsForComponentGroup(pipelineRuns, a.componentGroup)
	}

	for _, pipelineRun := range *pipelineRuns {
		pipelineRun := pipelineRun //G601
		// check if the build PLR is the latest existing one
		if !tekton.IsLatestBuildPipelineRunInComponent(&pipelineRun, pipelineRuns) {
			a.logger.Info(fmt.Sprintf("The build pipelineRun %s/%s with pr group %s is not the latest for its component, skipped", pipelineRun.Namespace, pipelineRun.Name, prGroup))
			continue
		}

		// check if build PLR finishes
		if !h.HasPipelineRunFinished(&pipelineRun) {
			a.logger.Info(fmt.Sprintf("The build pipelineRun %s/%s with pr group %s is still running, won't create group snapshot", pipelineRun.Namespace, pipelineRun.Name, prGroup))
			// snapshot Gabage Collector will also check this annotation to decide whether to delete the snapshot or not when it is waiting for group snapshot creation
			err := gitops.AnnotateSnapshot(a.context, a.snapshot, gitops.PRGroupCreationAnnotation, fmt.Sprintf("The build pipelineRun %s/%s with pr group %s is still running, won't create group snapshot", pipelineRun.Namespace, pipelineRun.Name, prGroup), a.client)
			if err != nil {
				return false, err
			}
			return false, nil
		}

		// check if build PLR succeeds
		if !h.HasPipelineRunSucceeded(&pipelineRun) {
			a.logger.Info(fmt.Sprintf("The build pipelineRun %s/%s with pr group %s failed, won't create group snapshot", pipelineRun.Namespace, pipelineRun.Name, prGroup))
			err := gitops.AnnotateSnapshot(a.context, a.snapshot, gitops.PRGroupCreationAnnotation, fmt.Sprintf("The build pipelineRun %s/%s with pr group %s failed, won't create group snapshot", pipelineRun.Namespace, pipelineRun.Name, prGroup), a.client)
			if err != nil {
				return false, err
			}
			return false, nil
		}

		// check if build PLR has component snapshot created except the build that snapshot is created from because the build plr has not been labeled with snapshot name
		if !gitops.HasOwnedAnnotation(&pipelineRun, tektonconsts.SnapshotNameLabel) && !gitops.HasOwnedLabelValue(a.snapshot, gitops.BuildPipelineRunNameLabel, pipelineRun.Name) {
			a.logger.Info(fmt.Sprintf("The build pipelineRun %s/%s with pr group %s has succeeded but component snapshot has not been created now", pipelineRun.Namespace, pipelineRun.Name, prGroup))
			return false, nil
		}
	}
	return true, nil
}

// filterPipelineRunsForComponentGroup filters pipelineRuns to only ones that have components that belong to the componentGroup
func (a *Adapter) filterPipelineRunsForComponentGroup(allPipelineRuns *[]tektonv1.PipelineRun, componentGroup *konfluxv1beta2.ComponentGroup) *[]tektonv1.PipelineRun {
	var filteredPipelineRuns []tektonv1.PipelineRun
	componentNames := h.GetComponentNamesFromComponentGroup(componentGroup)
	for _, pipelineRun := range *allPipelineRuns {
		if builtComponentName, found := keys.GetLabel(&pipelineRun, keys.BuildComponent()); found {
			ok, version := h.GetComponentVersionFromComponentGroup(componentGroup, builtComponentName)
			if ok {
				if pipelineRun.Labels[tektonconsts.PipelineRunComponentVersionLabel] == version {
					if slices.Contains(componentNames, builtComponentName) {
						filteredPipelineRuns = append(filteredPipelineRuns, pipelineRun)
						continue
					}
				}
			}
			if slices.Contains(componentNames, builtComponentName) {
				filteredPipelineRuns = append(filteredPipelineRuns, pipelineRun)
				continue
			}
		}
	}
	return &filteredPipelineRuns
}

// getSortedPRSnapshotsForSupersession returns PR component or group snapshots for the
// current adapter snapshot, sorted newest-first. Returns nil when not applicable
// (push event, non-PR snapshot, etc.).
func (a *Adapter) getSortedPRSnapshotsForSupersession() ([]applicationapiv1alpha1.Snapshot, error) {
	if gitops.IsSnapshotCreatedByPACPushEvent(a.snapshot) {
		return nil, nil
	}
	var err error
	snapshots := &[]applicationapiv1alpha1.Snapshot{}
	if gitops.IsComponentSnapshot(a.snapshot) {
		pullRequestNumber, _ := gitops.LabelValue(a.snapshot, gitops.PipelineAsCodePullRequestAnnotation)
		componentName, _ := gitops.LabelValue(a.snapshot, gitops.SnapshotComponentLabel)
		if a.application != nil {
			snapshots, err = a.loader.GetAllSnapshotsForPR(a.context, a.client, a.application.ObjectMeta, componentName, pullRequestNumber)
			if err != nil {
				a.logger.Error(err, "Failed to fetch Snapshots for the application",
					"application.Name:", a.application.Name)
				return nil, err
			}
		} else {
			snapshots, err = a.loader.GetAllSnapshotsForPR(a.context, a.client, a.componentGroup.ObjectMeta, componentName, pullRequestNumber)
			if err != nil {
				a.logger.Error(err, "Failed to fetch Snapshots for the componentGroup",
					"componentGroup.Name:", a.componentGroup.Name)
				return nil, err
			}
		}
	}
	if gitops.IsGroupSnapshot(a.snapshot) {
		prGroupHash, prGroup := gitops.GetPRGroup(a.snapshot)
		if prGroupHash == "" || prGroup == "" {
			a.logger.Error(fmt.Errorf("pr group info can't be found in group snapshot"), "snapshot.Namespace", a.snapshot.Namespace, "snapshot.Name", a.snapshot.Name)
			return nil, fmt.Errorf("pr group info can't be found in group snapshot %s/%s", a.snapshot.Namespace, a.snapshot.Name)
		}
		// TODO: remove if statement when we deprecated old application model
		if a.application != nil {
			snapshots, err = a.loader.GetMatchingGroupSnapshotsForPRGroupHash(a.context, a.client, a.application.Namespace, prGroupHash, a.application.Name, gitops.ApplicationNameLabel)
		} else {
			snapshots, err = a.loader.GetMatchingGroupSnapshotsForPRGroupHash(a.context, a.client, a.componentGroup.Namespace, prGroupHash, a.componentGroup.Name, gitops.ComponentGroupNameLabel)
		}
		if err != nil {
			a.logger.Error(fmt.Errorf("failed to get group snapshot for pr group from group snapshot"), "snapshot.Namespace", a.snapshot.Namespace, "snapshot.Name", a.snapshot.Name)
			return nil, err
		}

	}
	return gitops.SortSnapshots(*snapshots), nil
}

// checkAndCancelOldSnapshotsPipelineRun sorts all snapshots for component group and cancels all running integrationTest pipelineruns within component group
// removes finalizer before the pipelinerun is set as CancelledRunFinally to be gracefully cancelled
func (a *Adapter) checkAndCancelOldSnapshotsPipelineRun() error {
	var err error
	sortedSnapshots, err := a.getSortedPRSnapshotsForSupersession()
	if err != nil {
		return err
	}
	// no snapshots found that fulfill the condition
	if len(sortedSnapshots) < 2 {
		return nil
	}
	for i := 1; i < len(sortedSnapshots); i++ {
		if gitops.IsSnapshotMarkedAsCanceled(&sortedSnapshots[i]) {
			a.logger.Info("Snapshot has been marked as cancelled previously, skipping marking it", "snapshot.Name", &sortedSnapshots[i].Name)
			continue
		}
		a.logger.Info("integration test pipelineruns have been cancelled for older snapshot")
		err = gitops.MarkSnapshotAsCanceled(a.context, a.client, &sortedSnapshots[i], "Snapshot canceled/superseded")
		if err != nil {
			a.logger.Error(err, "Failed to mark snapshot as canceled", "snapshot.Name", &sortedSnapshots[i].Name)
			return err
		}
		err = a.cancelAllPipelineRunsForSnapshot(&sortedSnapshots[i])
		if err != nil {
			a.logger.Error(err, "failed to cancel all integration pipelinerun for older snapshot", "snapshot.Name", &sortedSnapshots[i].Name)
			return err
		}
		a.logger.Info(fmt.Sprintf("older snapshot %s and its integration pipelinerun have been marked as cancelled", sortedSnapshots[i].Name))
	}
	return err
}

// cancelAllPipelineRunsForSnapshot gets all integration test pipelieruns for a given snapshot
func (a *Adapter) cancelAllPipelineRunsForSnapshot(snapshot *applicationapiv1alpha1.Snapshot) error {
	// get all integration pipelineruns for a snapshot
	integrationTestPipelineRuns, err := a.loader.GetAllIntegrationPipelineRunsForSnapshot(a.context, a.client, snapshot)
	if err != nil {
		a.logger.Error(err, "Failed to get all integration pipelineruns for snapshot", "snapshot.Name", snapshot.Name)
		return err
	}
	if len(integrationTestPipelineRuns) < 1 {
		a.logger.Info("No integrationTest pipelineruns were found for snapshot", "snapshot.Name", snapshot.Name)
		return nil
	}
	return gitops.CancelPipelineRuns(a.client, a.context, a.logger, integrationTestPipelineRuns)
}

// isSnapshotSupersededInPRGroup reports whether a.snapshot is not the newest
// snapshot in its PR component/group set.
func (a *Adapter) isSnapshotSupersededInPRGroup() (bool, error) {
	sortedSnapshots, err := a.getSortedPRSnapshotsForSupersession()
	if err != nil || len(sortedSnapshots) == 0 {
		return false, err
	}
	newest := &sortedSnapshots[0]
	return newest.Name != a.snapshot.Name || newest.Namespace != a.snapshot.Namespace, nil
}

// isSnapshotOlderThanLastBuild queries sibling push snapshots instead of comparing against
// the component's BuildPipelineLastBuiltTime annotation because that annotation stores seconds
// while BuildPipelineRunStartTime stores milliseconds, causing false supersession for single-component releases.
func (a *Adapter) isSnapshotOlderThanLastBuild(snapshot *applicationapiv1alpha1.Snapshot) bool {
	componentName, _ := gitops.LabelValue(snapshot, gitops.SnapshotComponentLabel)
	if componentName == "" {
		return false
	}
	snapshotBuildStartTime, _ := gitops.AnnotationValue(snapshot, gitops.BuildPipelineRunStartTime)
	if snapshotBuildStartTime == "" {
		return false
	}
	snapshotBuildStartTimeInt, err := strconv.ParseInt(snapshotBuildStartTime, 10, 64)
	if err != nil {
		a.logger.Error(err, "Failed to parse BuildPipelineRunStartTime",
			"snapshot.Name", snapshot.Name, "value", snapshotBuildStartTime)
		return false
	}
	// Normalize BuildPipelineRunStartTime to milliseconds if it's in seconds
	// Millisecond timestamps are > 1000000000000 (year 2001 in milliseconds)
	// Second timestamps are < 10000000000 (year 2286 in seconds)
	if snapshotBuildStartTimeInt <= 10000000000 {
		snapshotBuildStartTimeInt = snapshotBuildStartTimeInt * 1000
	}

	pushSnapshots, err := a.loader.GetPushComponentSnapshotsForComponent(a.context, a.client, snapshot)
	if err != nil {
		a.logger.Error(err, "Failed to get push component snapshots for component",
			"snapshot.Name", snapshot.Name, "componentName", componentName)
		return false
	}

	for _, ps := range *pushSnapshots {
		if ps.Name == snapshot.Name && ps.Namespace == snapshot.Namespace {
			continue
		}
		otherBuildStartTime, _ := gitops.AnnotationValue(&ps, gitops.BuildPipelineRunStartTime)
		if otherBuildStartTime == "" {
			continue
		}
		otherBuildStartTimeInt, parseErr := strconv.ParseInt(otherBuildStartTime, 10, 64)
		if parseErr != nil {
			continue
		}
		if otherBuildStartTimeInt <= 10000000000 {
			otherBuildStartTimeInt = otherBuildStartTimeInt * 1000
		}
		if otherBuildStartTimeInt > snapshotBuildStartTimeInt {
			return true
		}
	}
	return false
}
