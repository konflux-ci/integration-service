/*
Copyright 2023 Red Hat Inc.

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

package buildpipeline

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"reflect"
	"strconv"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/strings/slices"

	applicationapiv1alpha1 "github.com/konflux-ci/application-api/api/v1alpha1"
	"github.com/konflux-ci/integration-service/api/konflux/v1beta2"
	integrationv1beta2 "github.com/konflux-ci/integration-service/api/v1beta2"
	"github.com/konflux-ci/integration-service/gitops"
	h "github.com/konflux-ci/integration-service/helpers"
	"github.com/konflux-ci/integration-service/loader"
	intgteststat "github.com/konflux-ci/integration-service/pkg/integrationteststatus"
	"github.com/konflux-ci/integration-service/pkg/keys"
	"github.com/konflux-ci/integration-service/pkg/tracing"
	"github.com/konflux-ci/integration-service/snapshot"
	"github.com/konflux-ci/integration-service/status"
	"github.com/konflux-ci/integration-service/tekton"
	tektonconsts "github.com/konflux-ci/integration-service/tekton/consts"
	"github.com/konflux-ci/integration-service/tekton/nudging"
	"github.com/konflux-ci/operator-toolkit/controller"
	"github.com/konflux-ci/operator-toolkit/metadata"
	tektonv1 "github.com/tektoncd/pipeline/pkg/apis/pipeline/v1"
	corev1 "k8s.io/api/core/v1"
	clienterrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// nudgeCredentialsRetryWindow is how long after a build PipelineRun finishes the adapter keeps
	// retrying temporary GitHub App credential failures before giving up on the nudge.
	nudgeCredentialsRetryWindow = time.Hour

	// nudgeCredentialsUnavailableEventReason is the reason of the Warning event recorded on a
	// target component whose nudge was not delivered because GitHub App credentials were unavailable.
	nudgeCredentialsUnavailableEventReason = "NudgeCredentialsUnavailable"

	// nudgeCreateFailedEventReason is the reason of the Warning event recorded on a build
	// PipelineRun each time its nudge PipelineRun is cancelled because its Secret or ConfigMaps
	// could not be created.
	nudgeCreateFailedEventReason = "NudgeCreateFailed"

	// nudgeCreateRetryDelay is the base delay before the nudge is set up again after a failed
	// attempt; the n-th retry waits n times as long, which gives a quota problem time to clear.
	nudgeCreateRetryDelay = time.Minute

	// Waiting builds retain their finalizer until older removed-policy work drains.
	nudgeDrainRetryDelay = 5 * time.Second
)

// getNudgeTargetsGithubAppFn resolves GitHub App nudge targets. Replaced in tests.
var getNudgeTargetsGithubAppFn = nudging.GetNudgeTargetsGithubApp

// Adapter holds the objects needed to reconcile a build PipelineRun.
type Adapter struct {
	pipelineRun     *tektonv1.PipelineRun
	component       *applicationapiv1alpha1.Component // TODO: remove when we deprecate old model
	componentName   string
	application     *applicationapiv1alpha1.Application
	componentGroups *[]v1beta2.ComponentGroup
	loader          loader.ObjectLoader
	logger          h.IntegrationLogger
	client          client.Client
	apiReader       client.Reader
	context         context.Context
	status          status.StatusInterface
}

// NewAdapterWithApplication creates and returns an Adapter instance when the component belongs to an Application
func NewAdapterWithApplication(context context.Context, pipelineRun *tektonv1.PipelineRun, component *applicationapiv1alpha1.Component, application *applicationapiv1alpha1.Application,
	logger h.IntegrationLogger, loader loader.ObjectLoader, client client.Client,
) *Adapter {
	return &Adapter{
		pipelineRun:     pipelineRun,
		component:       component,
		componentName:   component.Name,
		application:     application,
		componentGroups: nil,
		logger:          logger,
		loader:          loader,
		client:          client,
		context:         context,
		status:          status.NewStatus(logger.Logger, client),
	}
}

// NewAdapter creates and returns an Adapter instance
func NewAdapter(context context.Context, pipelineRun *tektonv1.PipelineRun, componentName string, componentGroups *[]v1beta2.ComponentGroup,
	logger h.IntegrationLogger, loader loader.ObjectLoader, client client.Client,
) *Adapter {
	return &Adapter{
		pipelineRun:     pipelineRun,
		component:       nil,
		componentName:   componentName,
		application:     nil,
		componentGroups: componentGroups,
		logger:          logger,
		loader:          loader,
		client:          client,
		context:         context,
		status:          status.NewStatus(logger.Logger, client),
	}
}

// EnsureGlobalCandidateImageUpdated is an operation that ensure the ContainerImage in the Global Candidate List
// being updated when the build pipelinerun from push event succeeds and is signed.
func (a *Adapter) EnsureGlobalCandidateImageUpdated() (controller.OperationResult, error) {
	if !a.shouldUpdateGlobalCandidateList() {
		return controller.ContinueProcessing()
	}

	var addedToGlobalCandidateListStatus gitops.AddedToGlobalCandidateListStatus

	// TODO: remove branch when we remove old application-specific code
	var err error
	if a.application != nil {
		err = a.updateGCLForBuildPLR()
	} else { // ComponentGroup behavior
		err = snapshot.UpdateGCLForBuildPLR(a.context, a.client, a.loader, a.componentGroups, a.pipelineRun, a.componentName)
	}
	if err != nil {
		// TODO: remove HandleLoaderError when we remove application-specific code
		// We no longer need to use the loader to update the GCL
		_, loaderError := h.HandleLoaderError(a.logger, err, fmt.Sprintf("Component or '%s' label", tektonconsts.ComponentNameLabel), "Snapshot")
		if loaderError != nil {
			return controller.RequeueWithError(err)
		}
		addedToGlobalCandidateListStatus = gitops.AddedToGlobalCandidateListStatus{
			Result:          false,
			Reason:          fmt.Sprintf("Failed to set Global Candidate List for component %s due to error %s", a.componentName, err.Error()),
			LastUpdatedTime: time.Now().Format(time.RFC3339),
		}
	} else {
		a.logger.Info("Global Candidate List has been updated for component", "component.Namespace", a.pipelineRun.Namespace, "component.Name", a.componentName)
		addedToGlobalCandidateListStatus = gitops.AddedToGlobalCandidateListStatus{
			Result:          true,
			Reason:          gitops.Success,
			LastUpdatedTime: time.Now().Format(time.RFC3339),
		}
	}

	annotationJson, err := json.Marshal(addedToGlobalCandidateListStatus)
	if err != nil {
		return controller.RequeueWithError(err)
	}
	// Mark the build PLR as already added to global candidate list to prevent it from getting added again when the Snapshot
	// gets reconciled at a later time
	err = tekton.MarkBuildPLRAsAddedToGlobalCandidateList(a.context, a.client, a.pipelineRun, string(annotationJson))
	if err != nil {
		a.logger.Error(err, "Failed to update the build pipelinerun's annotation to AddedToGlobalCandidateList")
		return controller.RequeueWithError(err)
	}

	return controller.ContinueProcessing()
}

// EnsureNudgePipelineRunsExist records batched nudge builds or creates immediate Renovate
// nudge PipelineRuns for downstream components defined in NudgeConfig when a push build finishes.
func (a *Adapter) EnsureNudgePipelineRunsExist() (controller.OperationResult, error) {
	if !tekton.IsPLRCreatedByPACPushEvent(a.pipelineRun) {
		return controller.ContinueProcessing()
	}

	// Idempotency guard: nudge already processed. Remove the nudge finalizer if it somehow
	// survived (e.g. IS crashed between nudge PLR creation and annotation write).
	if gitops.HasOwnedAnnotation(a.pipelineRun, tektonconsts.NudgeProcessedAnnotation) {
		if err := h.RemoveFinalizerFromPipelineRun(a.context, a.client, a.logger, a.pipelineRun, h.NudgePipelineRunFinalizer); err != nil && !clienterrors.IsNotFound(err) {
			return controller.RequeueWithError(err)
		}
		return controller.ContinueProcessing()
	}

	// If the PLR is being deleted, nudging can no longer be completed. Remove any stale nudge
	// finalizer (left by a crash between finalizer add and annotation write) so the PLR is
	// not stuck in Terminating.
	if a.pipelineRun.GetDeletionTimestamp() != nil {
		if err := h.RemoveFinalizerFromPipelineRun(a.context, a.client, a.logger, a.pipelineRun, h.NudgePipelineRunFinalizer); err != nil && !clienterrors.IsNotFound(err) {
			return controller.RequeueWithError(err)
		}
		return controller.ContinueProcessing()
	}

	succeeded := h.HasPipelineRunSucceeded(a.pipelineRun)
	if !h.HasPipelineRunFinished(a.pipelineRun) {
		return controller.ContinueProcessing()
	}
	if !succeeded {
		return a.RecordFailedBatchedNudgeBuilds()
	}

	nudgeConfig, err := a.readNudgeConfigForNudging()
	if err != nil {
		if clienterrors.IsNotFound(err) {
			return controller.ContinueProcessing()
		}
		a.logger.Error(err, "Failed to get NudgeConfig")
		return controller.RequeueWithError(err)
	}

	// Check the NudgeConfig for stale references and update if possible - best effort.
	// Done before nudge PipelineRun creation so early returns still refresh status.
	if staleErr := a.updateNudgeConfigStatus(nudgeConfig, a.pipelineRun.Namespace); staleErr != nil {
		a.logger.Error(staleErr, "Failed to update nudge config status, skipping")
	}

	componentName := a.componentName
	immediateTargetNames, batchedTargetNames := nudgeTargetNamesForPipelineRun(nudgeConfig, componentName, a.pipelineRun)

	if len(immediateTargetNames) == 0 && len(batchedTargetNames) == 0 {
		_ = tekton.AnnotateBuildPipelineRun(a.context, a.pipelineRun, tektonconsts.NudgeProcessedAnnotation, tektonconsts.NudgeSkipNoMatchingEdges, a.client)
		return controller.ContinueProcessing()
	}

	component := a.component
	if component == nil {
		component, err = a.loader.GetComponent(a.context, a.client, a.componentName, a.pipelineRun.Namespace)
		if err != nil {
			if clienterrors.IsNotFound(err) {
				a.logger.Info("Component not found, skipping nudge processing", "component.Name", a.componentName)
				return controller.ContinueProcessing()
			}
			a.logger.Error(err, "Failed to load component for nudging")
			return controller.RequeueWithError(err)
		}
	}

	allTargetNames := append(immediateTargetNames, batchedTargetNames...)
	var immediateComponents, batchedComponents []applicationapiv1alpha1.Component
	for _, name := range allTargetNames {
		comp, err := a.loader.GetComponent(a.context, a.client, name, a.pipelineRun.Namespace)
		if err != nil {
			if clienterrors.IsNotFound(err) {
				a.logger.Info("Nudge target component not found, skipping", "component.Name", name)
				continue
			}
			a.logger.Error(err, "Failed to load nudge target component", "component.Name", name)
			return controller.RequeueWithError(err)
		}
		if nudgeConfig.Spec.IsTargetBatched(name) {
			batchedComponents = append(batchedComponents, *comp)
		} else {
			immediateComponents = append(immediateComponents, *comp)
		}
	}

	if len(immediateComponents) == 0 && len(batchedComponents) == 0 {
		a.logger.Info("No valid nudge target components found")
		_ = tekton.AnnotateBuildPipelineRun(a.context, a.pipelineRun, tektonconsts.NudgeProcessedAnnotation, tektonconsts.NudgeSkipNoValidTargets, a.client)
		return controller.ContinueProcessing()
	}

	buildResult, err := nudging.ExtractBuildResultForNudging(a.pipelineRun, component)
	if err != nil {
		a.logger.Error(err, "Failed to extract build result for nudging, skipping")
		_ = tekton.AnnotateBuildPipelineRun(a.context, a.pipelineRun, tektonconsts.NudgeProcessedAnnotation, tektonconsts.NudgeSkipBuildResultError, a.client)
		return controller.ContinueProcessing()
	}

	// Release repositories come from ReleasePlanAdmissions that originate from this namespace but
	// live in the release-service namespace. A failure here must not be swallowed: once the build
	// PipelineRun is annotated, the nudge is never retried, so a released pullspec would be skipped.
	distributionRepositories, err := nudging.GetDistributionRepositories(a.context, a.client, a.loader, a.pipelineRun.Namespace, component.Name)
	if err != nil {
		a.logger.Error(err, "Failed to resolve release distribution repositories for nudging")
		return controller.RequeueWithError(err)
	}
	buildResult.DistributionRepositories = distributionRepositories
	a.logger.Info("Resolved release distribution repositories for nudging", "component.Name", component.Name, "repositories", distributionRepositories)

	// Add the nudge finalizer BEFORE any batched status capture or immediate nudge PLR
	// creation so the Tekton pruner cannot delete the build PLR while nudging is in
	// progress. It is removed only once the nudge-processed annotation has been durably
	// written below (covering batched capture, immediate PLR creation, or both), so a
	// crash between any two steps leaves the PLR protected for the next reconcile attempt.
	if err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var err error
		a.pipelineRun, err = a.loader.GetPipelineRun(a.context, a.client, a.pipelineRun.Name, a.pipelineRun.Namespace)
		if err != nil {
			return err
		}
		if a.pipelineRun.GetDeletionTimestamp() != nil {
			return nil
		}
		return h.AddFinalizerToPipelineRun(a.context, a.client, a.logger, a.pipelineRun, h.NudgePipelineRunFinalizer)
	}); err != nil {
		if clienterrors.IsNotFound(err) {
			return controller.ContinueProcessing()
		}
		return controller.RequeueWithError(err)
	}
	if a.pipelineRun.GetDeletionTimestamp() != nil {
		return controller.ContinueProcessing()
	}

	// Re-read the current configuration after protecting the build. A policy
	// change during reconciliation must be reclassified on the next pass.
	latestNudgeConfig, err := a.readNudgeConfigForNudging()
	if err != nil {
		return controller.RequeueWithError(fmt.Errorf("refreshing NudgeConfig before nudging: %w", err))
	}
	if latestNudgeConfig.UID != nudgeConfig.UID || latestNudgeConfig.Generation != nudgeConfig.Generation {
		return controller.RequeueAfter(nudgeDrainRetryDelay, nil)
	}
	for _, target := range immediateComponents {
		if nudging.HasPolicyRemovalDrain(latestNudgeConfig, target.Name) {
			a.logger.Info("Waiting for removed-policy batch to drain before immediate nudge", "target", target.Name)
			return controller.RequeueAfter(nudgeDrainRetryDelay, nil)
		}
	}

	var processedNames []string
	for _, comp := range batchedComponents {
		if err := nudging.RecordBuildForBatchedNudge(a.context, a.client, nudgeConfig, comp.Name, a.pipelineRun, buildResult); err != nil {
			a.logger.Error(err, "Failed to record build for batched nudge target", "component.Name", comp.Name)
			// Keep the nudge finalizer so the build PLR stays alive for the retry.
			return controller.RequeueWithError(err)
		}
		processedNames = append(processedNames, comp.Name)
	}

	if len(immediateComponents) == 0 {
		processedValue := strings.Join(processedNames, ",")
		err := a.finalizeNudgeProcessedBuildPipelineRun(processedValue)
		if err != nil {
			if clienterrors.IsNotFound(err) {
				return controller.ContinueProcessing()
			}
			a.logger.Error(err, "Failed to update build PLR after batched nudge recording")
			// Keep the nudge finalizer — the PLR must not be GC'd before the annotation lands.
			return controller.RequeueWithError(err)
		}
		a.logger.LogAuditEvent("Recorded builds for batched nudge targets", a.pipelineRun, h.LogActionAdd,
			"targets", processedValue)
		return a.requeueForActiveNudgeBatches(nudgeConfig)
	}

	simpleBranchName := component.Annotations != nil && component.Annotations[tektonconsts.NudgeSimpleBranchAnnotation] == "true"

	saName := a.pipelineRun.Spec.TaskRunTemplate.ServiceAccountName
	if saName == "" {
		saName = tektonconsts.DefaultPipelineServiceAccount
	}
	imageRepoHost, imageRepoUser, imageRepoPwd, err := nudging.GetImageRegistryCredentials(a.context, a.client, a.loader, component, saName)
	if err != nil {
		a.logger.Error(err, "Failed to get image registry credentials for nudging, skipping")
		_ = tekton.AnnotateBuildPipelineRun(a.context, a.pipelineRun, tektonconsts.NudgeProcessedAnnotation, tektonconsts.NudgeSkipCredentialsError, a.client)
		// No further work will happen for this build PLR; release the finalizer added above.
		if err := h.RemoveFinalizerFromPipelineRun(a.context, a.client, a.logger, a.pipelineRun, h.NudgePipelineRunFinalizer); err != nil && !clienterrors.IsNotFound(err) {
			return controller.RequeueWithError(err)
		}
		return controller.ContinueProcessing()
	}

	var targets []nudging.NudgeTarget

	githubTargets, githubErr := getNudgeTargetsGithubAppFn(a.context, a.client, a.loader, immediateComponents, imageRepoHost, imageRepoUser, imageRepoPwd)
	var githubCredsErr *nudging.GitHubAppCredentialsError
	if githubErr != nil {
		if !errors.As(githubErr, &githubCredsErr) {
			githubCredsErr = &nudging.GitHubAppCredentialsError{Err: githubErr}
		}
		if !a.nudgeCredentialsRetryWindowExpired(time.Now()) {
			a.logger.Error(githubErr, "Temporary failure resolving GitHub App credentials for nudging, will retry",
				"components", githubCredsErr.ComponentNames)
			// Keep the nudge finalizer so the build PLR stays alive for the retry, and create no
			// nudge PipelineRun yet so the retry does not nudge any component twice.
			return controller.RequeueWithError(githubErr)
		}
		// Past the retry window: continue like before this failure handling existed (the affected
		// components fall through to basic auth), and tell users about undelivered nudges below.
		a.logger.Error(githubErr, "Giving up on GitHub App credentials for nudging after the retry window",
			"retryWindow", nudgeCredentialsRetryWindow.String(),
			"components", githubCredsErr.ComponentNames)
	}
	targets = append(targets, githubTargets...)

	// Exclude components already resolved via GitHub App from the basic-auth path to avoid
	// running two Renovate jobs for the same component.
	githubAppResolved := make(map[string]bool, len(githubTargets))
	for _, t := range githubTargets {
		githubAppResolved[t.ComponentName] = true
	}
	remainingComponents := make([]applicationapiv1alpha1.Component, 0, len(immediateComponents))
	for _, comp := range immediateComponents {
		if !githubAppResolved[comp.Name] {
			remainingComponents = append(remainingComponents, comp)
		}
	}

	basicAuthTargets := nudging.GetNudgeTargetsBasicAuth(a.context, a.client, a.loader, remainingComponents, imageRepoHost, imageRepoUser, imageRepoPwd)
	targets = append(targets, basicAuthTargets...)

	undeliveredComponents := undeliveredNudgeComponents(immediateComponents, githubCredsErr, targets)

	if len(targets) == 0 {
		processedValue := tektonconsts.NudgeSkipNoCredentials
		if githubCredsErr != nil {
			processedValue = tektonconsts.NudgeSkipCredentialsUnavailable
		}
		a.logger.Info("No nudge targets with resolved credentials found", "reason", processedValue)
		_ = tekton.AnnotateBuildPipelineRun(a.context, a.pipelineRun, tektonconsts.NudgeProcessedAnnotation, processedValue, a.client)
		a.emitNudgeCredentialsUnavailableEvents(undeliveredComponents)
		// No further work will happen for this build PLR; release the finalizer added above.
		if err := h.RemoveFinalizerFromPipelineRun(a.context, a.client, a.logger, a.pipelineRun, h.NudgePipelineRunFinalizer); err != nil && !clienterrors.IsNotFound(err) {
			return controller.RequeueWithError(err)
		}
		return controller.ContinueProcessing()
	}

	// The nudge finalizer was already added above (before the batched-capture loop), and
	// stays in place through immediate nudge PLR creation below.
	err = nudging.CreateNudgePipelineRun(a.context, a.client, a.pipelineRun, targets, buildResult, simpleBranchName)
	if err != nil {
		a.logger.Error(err, "Failed to create nudge PipelineRun")
		if errors.Is(err, nudging.ErrNudgeAttemptCancelled) {
			return a.handleNudgeCreateFailure(err)
		}
		// Keep the nudge finalizer so the PLR stays alive for the retry.
		return controller.RequeueWithError(err)
	}

	for _, t := range targets {
		processedNames = append(processedNames, t.ComponentName)
	}
	processedValue := strings.Join(processedNames, ",")
	if err = a.finalizeNudgeProcessedBuildPipelineRun(processedValue); err != nil {
		if clienterrors.IsNotFound(err) {
			return controller.ContinueProcessing()
		}
		a.logger.Error(err, "Failed to finalize build PLR after nudging")
		return controller.RequeueWithError(err)
	}

	a.logger.LogAuditEvent("Created nudge PipelineRun for downstream components", a.pipelineRun, h.LogActionAdd,
		"targets", processedValue)
	a.emitNudgeCredentialsUnavailableEvents(undeliveredComponents)

	return a.requeueForActiveNudgeBatches(nudgeConfig)
}

// readNudgeConfigForNudging uses an authoritative read for routing and drain
// ordering; informer lag must not hide captured work from immediate delivery.
func (a *Adapter) readNudgeConfigForNudging() (*v1beta2.NudgeConfig, error) {
	if a.apiReader == nil {
		return a.loader.GetNudgeConfigForNamespace(a.context, a.client, a.pipelineRun.Namespace)
	}
	config, err := a.loader.GetNudgeConfigForNamespace(a.context, a.apiReader, a.pipelineRun.Namespace)
	if err != nil {
		return nil, fmt.Errorf("reading current NudgeConfig: %w", err)
	}
	return config, nil
}

// nudgeCredentialsRetryWindowExpired reports whether the build PipelineRun finished more than
// nudgeCredentialsRetryWindow ago. Measuring from the completion time means no retry counter has
// to be stored on the PipelineRun. When no completion time is known, the creation time is used.
func (a *Adapter) nudgeCredentialsRetryWindowExpired(now time.Time) bool {
	finishedAt, ok := h.PipelineRunCompletedAt(a.pipelineRun)
	if !ok {
		finishedAt = a.pipelineRun.CreationTimestamp.Time
	}
	return now.Sub(finishedAt) > nudgeCredentialsRetryWindow
}

// undeliveredNudgeComponents returns the components reported in credsErr that did not get a
// nudge target from any authentication method.
func undeliveredNudgeComponents(components []applicationapiv1alpha1.Component, credsErr *nudging.GitHubAppCredentialsError, targets []nudging.NudgeTarget) []applicationapiv1alpha1.Component {
	if credsErr == nil || len(credsErr.ComponentNames) == 0 {
		return nil
	}
	failed := make(map[string]bool, len(credsErr.ComponentNames))
	for _, name := range credsErr.ComponentNames {
		failed[name] = true
	}
	for _, t := range targets {
		delete(failed, t.ComponentName)
	}
	var undelivered []applicationapiv1alpha1.Component
	for _, comp := range components {
		if failed[comp.Name] {
			undelivered = append(undelivered, comp)
		}
	}
	return undelivered
}

// emitNudgeCredentialsUnavailableEvents records a Warning event on every component whose nudge
// could not be delivered because GitHub App credentials stayed unavailable for the whole retry
// window. Event creation is best effort and never blocks nudge processing.
//
// The event message deliberately carries no error detail: the underlying GitHub error chain can
// expose operational information (rate-limit state, API messages) to namespace users, and is
// already recorded in the controller logs.
func (a *Adapter) emitNudgeCredentialsUnavailableEvents(components []applicationapiv1alpha1.Component) {
	for i := range components {
		comp := &components[i]
		message := fmt.Sprintf("Nudge from build PipelineRun %s (component %s) was not delivered: "+
			"GitHub App credentials could not be resolved within %s after the build finished",
			a.pipelineRun.Name, a.componentName, nudgeCredentialsRetryWindow)
		if err := h.CreateWarningEvent(a.context, a.client, comp, nudgeCredentialsUnavailableEventReason, message); err != nil {
			a.logger.Error(err, "Failed to create nudge credentials Warning event", "component.Name", comp.Name)
		}
	}
}

// handleNudgeCreateFailure runs after a nudge PipelineRun was cancelled because its Secret or
// ConfigMaps could not be created. It counts the failed attempt on the build PipelineRun, which
// also moves the next attempt to a new nudge PipelineRun name, and warns on the build PipelineRun.
// The nudge is retried, with a growing delay, until tektonconsts.NudgeMaxCreateAttempts attempts have failed; it
// is then given up (the nudge finalizer is released) so the build PipelineRun is not held forever.
func (a *Adapter) handleNudgeCreateFailure(createErr error) (controller.OperationResult, error) {
	failures := 1
	if v, ok := gitops.AnnotationValue(a.pipelineRun, tektonconsts.NudgeCreateFailuresAnnotation); ok {
		if n, convErr := strconv.Atoi(v); convErr == nil && n > 0 {
			failures = n + 1
		}
	}
	if err := tekton.AnnotateBuildPipelineRun(a.context, a.pipelineRun, tektonconsts.NudgeCreateFailuresAnnotation,
		strconv.Itoa(failures), a.client); err != nil {
		return controller.RequeueWithError(err)
	}

	giveUp := failures >= tektonconsts.NudgeMaxCreateAttempts
	message := fmt.Sprintf("Nudge PipelineRun for build PipelineRun %s was cancelled: %v (attempt %d of %d)",
		a.pipelineRun.Name, createErr, failures, tektonconsts.NudgeMaxCreateAttempts)
	if giveUp {
		message += "; giving up on this nudge"
	}
	if err := h.CreateWarningEvent(a.context, a.client, a.pipelineRun, nudgeCreateFailedEventReason, message); err != nil {
		a.logger.Error(err, "Failed to create nudge create-failed Warning event")
	}

	if !giveUp {
		return controller.RequeueAfter(time.Duration(failures)*nudgeCreateRetryDelay, nil)
	}
	if err := a.finalizeNudgeProcessedBuildPipelineRun(tektonconsts.NudgeSkipCreateFailed); err != nil && !clienterrors.IsNotFound(err) {
		return controller.RequeueWithError(err)
	}
	return controller.ContinueProcessing()
}

func (a *Adapter) finalizeNudgeProcessedBuildPipelineRun(processedValue string) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		plr, err := a.loader.GetPipelineRun(a.context, a.client, a.pipelineRun.Name, a.pipelineRun.Namespace)
		if err != nil {
			return err
		}
		a.pipelineRun = plr
		if a.pipelineRun.GetDeletionTimestamp() != nil {
			return nil
		}
		if err = tekton.AnnotateBuildPipelineRun(a.context, a.pipelineRun, tektonconsts.NudgeProcessedAnnotation, processedValue, a.client); err != nil {
			return err
		}
		if err = h.RemoveFinalizerFromPipelineRun(a.context, a.client, a.logger, a.pipelineRun, h.NudgePipelineRunFinalizer); err != nil && !clienterrors.IsNotFound(err) {
			return err
		}
		return nil
	})
}

// requeueForActiveNudgeBatches re-reads the NudgeConfig and requeues after the shortest
// pending debounce/fire wait among its active batches (time until the earliest fireAt),
// so the controller wakes up to fire a batch even if no further build arrives for that
// target. Falls back to continuing without an explicit requeue when there is nothing
// pending or the refresh fails (a future build or periodic resync will still catch it up).
func (a *Adapter) requeueForActiveNudgeBatches(nudgeConfig *v1beta2.NudgeConfig) (controller.OperationResult, error) {
	latest := &v1beta2.NudgeConfig{}
	if err := a.client.Get(a.context, client.ObjectKeyFromObject(nudgeConfig), latest); err != nil {
		a.logger.Error(err, "Failed to refresh NudgeConfig for batch requeue, continuing without explicit requeue")
		return controller.ContinueProcessing()
	}
	wake := nudging.NextBatchWakeDuration(latest.Status.ActiveBatches)
	if wake <= 0 {
		return controller.ContinueProcessing()
	}
	return controller.RequeueAfter(wake, nil)
}

func (a *Adapter) RecordFailedBatchedNudgeBuilds() (controller.OperationResult, error) {
	// Idempotency guard: failure already recorded. Remove the nudge finalizer if it somehow
	// survived (e.g. IS crashed between the NudgeConfig status write and the annotation write).
	if gitops.HasOwnedAnnotation(a.pipelineRun, tektonconsts.NudgeProcessedAnnotation) {
		if err := h.RemoveFinalizerFromPipelineRun(a.context, a.client, a.logger, a.pipelineRun, h.NudgePipelineRunFinalizer); err != nil && !clienterrors.IsNotFound(err) {
			return controller.RequeueWithError(err)
		}
		return controller.ContinueProcessing()
	}

	// If the PLR is being deleted, nudging can no longer be completed. Remove any stale nudge
	// finalizer (left by a crash between finalizer add and annotation write) so the PLR is
	// not stuck in Terminating.
	if a.pipelineRun.GetDeletionTimestamp() != nil {
		if err := h.RemoveFinalizerFromPipelineRun(a.context, a.client, a.logger, a.pipelineRun, h.NudgePipelineRunFinalizer); err != nil && !clienterrors.IsNotFound(err) {
			return controller.RequeueWithError(err)
		}
		return controller.ContinueProcessing()
	}

	nudgeConfig, err := a.readNudgeConfigForNudging()
	if err != nil {
		if clienterrors.IsNotFound(err) {
			return controller.ContinueProcessing()
		}
		a.logger.Error(err, "Failed to get NudgeConfig for batched failure recording")
		return controller.RequeueWithError(err)
	}

	componentName := a.componentName
	_, batchedTargets := nudgeTargetNamesForPipelineRun(nudgeConfig, componentName, a.pipelineRun)
	if len(batchedTargets) == 0 {
		return controller.ContinueProcessing()
	}

	// Add the nudge finalizer BEFORE capturing the failure so the Tekton pruner cannot
	// delete the build PLR before the NudgeConfig status write (and the processed
	// annotation that marks the failure as recorded) complete.
	if err := h.AddFinalizerToPipelineRun(a.context, a.client, a.logger, a.pipelineRun, h.NudgePipelineRunFinalizer); err != nil {
		return controller.RequeueWithError(err)
	}

	reason := pipelineRunFailureReason(a.pipelineRun)
	for _, targetName := range batchedTargets {
		if err := nudging.RecordFailedBuildForBatchedNudge(a.context, a.client, nudgeConfig, targetName, componentName, a.pipelineRun, reason); err != nil {
			a.logger.Error(err, "Failed to record batched nudge build failure", "target", targetName)
			// Keep the nudge finalizer so the build PLR stays alive for the retry.
			return controller.RequeueWithError(err)
		}
	}

	processedValue := strings.Join(batchedTargets, ",")
	if err := tekton.AnnotateBuildPipelineRun(a.context, a.pipelineRun, tektonconsts.NudgeProcessedAnnotation, processedValue, a.client); err != nil {
		a.logger.Error(err, "Failed to annotate build PLR as nudge-processed")
		// Keep the nudge finalizer — the PLR must not be GC'd before the annotation lands.
		return controller.RequeueWithError(err)
	}
	if err := h.RemoveFinalizerFromPipelineRun(a.context, a.client, a.logger, a.pipelineRun, h.NudgePipelineRunFinalizer); err != nil && !clienterrors.IsNotFound(err) {
		return controller.RequeueWithError(err)
	}

	a.logger.LogAuditEvent("Recorded failed builds for batched nudge targets", a.pipelineRun, h.LogActionAdd,
		"targets", processedValue)

	return a.requeueForActiveNudgeBatches(nudgeConfig)
}

func nudgeTargetNamesForPipelineRun(nudgeConfig *v1beta2.NudgeConfig, componentName string, plr *tektonv1.PipelineRun) (immediateTargetNames, batchedTargetNames []string) {
	for _, nudge := range nudgeConfig.Spec.Nudges {
		targetName := nudge.To.Component
		if !componentVersionMatchesPipelineRun(nudge.From, componentName, plr) || (nudge.Mode != "" && nudge.Mode != v1beta2.NudgeModeImmediate) {
			continue
		}
		if nudgeConfig.Spec.IsTargetBatched(targetName) {
			if !slices.Contains(batchedTargetNames, targetName) {
				batchedTargetNames = append(batchedTargetNames, targetName)
			}
		} else if !slices.Contains(immediateTargetNames, targetName) {
			immediateTargetNames = append(immediateTargetNames, targetName)
		}
	}
	return immediateTargetNames, batchedTargetNames
}

func componentVersionMatchesPipelineRun(componentVersion v1beta2.ComponentVersion, componentName string, plr *tektonv1.PipelineRun) bool {
	if componentVersion.Component != componentName {
		return false
	}
	if componentVersion.Version == "" {
		return true
	}
	pipelineRunVersion, err := tekton.GetComponentVersionFromPipelineRun(plr)
	// TODO: delete when we  get rid of old application model
	// if the build belongs to the application model we shouldl ignore the version matching and only match on component name
	if err == nil && pipelineRunVersion == "" {
		return true
	}
	return err == nil && pipelineRunVersion == componentVersion.Version
}

func pipelineRunFailureReason(plr *tektonv1.PipelineRun) string {
	for _, cond := range plr.Status.Conditions {
		if cond.Status == corev1.ConditionFalse && cond.Message != "" {
			return cond.Message
		}
	}
	return "build pipeline failed"
}

// EnsureSnapshotExists is an operation that will ensure that a pipeline Snapshot associated
// to the build PipelineRun being processed exists. Otherwise, it will create a new pipeline Snapshot.
func (a *Adapter) EnsureSnapshotExists() (result controller.OperationResult, err error) {
	// If we are not using ComponentGroups, skip this method
	// TODO: remove check after migration
	if a.application != nil {
		return controller.ContinueProcessing()
	}
	// a marker if we should remove finalizer from build PLR
	var canRemoveFinalizer bool

	defer func() {
		a.emitBuildTimingSpans()
		// Don't write a failure annotation for transient Chains-not-signed errors
		annotationErr := err
		if h.IsChainsNotSignedError(err) {
			annotationErr = nil
		}
		updateErr := a.updateBuildPipelineRunWithFinalInfo(canRemoveFinalizer, annotationErr)
		if updateErr != nil {
			if clienterrors.IsNotFound(updateErr) {
				result, err = controller.ContinueProcessing()
			} else {
				a.logger.Error(updateErr, "Failed to update build pipelineRun")
				result, err = controller.RequeueWithError(updateErr)
			}
		}
	}()

	if !h.HasPipelineRunSucceeded(a.pipelineRun) {
		a.handleUnsuccessfulPipelineRun(&canRemoveFinalizer)
		return controller.ContinueProcessing()
	}

	if _, found := a.pipelineRun.Annotations[tektonconsts.PipelineRunChainsSignedAnnotation]; !found {
		completionTime := a.pipelineRun.Status.CompletionTime
		var referenceTime time.Time
		if completionTime != nil {
			referenceTime = completionTime.Time
		} else {
			referenceTime = a.pipelineRun.CreationTimestamp.Time
		}
		if time.Since(referenceTime) > h.ChainsSignedCheckTimeout {
			err := fmt.Errorf("not processing the pipelineRun because it's not yet signed with Chains after %s", h.ChainsSignedCheckTimeout)
			a.logger.Error(err, "Exceeded timeout waiting for Chains signing")
			return controller.RequeueOnErrorOrContinue(err)
		}
		a.logger.Info("PipelineRun not yet signed by Chains, will requeue",
			"elapsedSinceCompletion", time.Since(referenceTime).String(),
			"timeout", h.ChainsSignedCheckTimeout.String())
		return controller.RequeueOnErrorOrContinue(&h.ChainsNotSignedError{
			Message: "PipelineRun not yet signed by Chains, requeueing",
		})
	}

	if _, found := a.pipelineRun.Annotations[tektonconsts.SnapshotNamesLabel]; found {
		a.logger.Info("The build pipelineRun is already associated with existing Snapshot via annotation",
			"snapshot.Name", a.pipelineRun.Annotations[tektonconsts.SnapshotNamesLabel])
		canRemoveFinalizer = true
		return controller.ContinueProcessing()
	}

	componentGroupNames := h.GetComponentGroupNames(a.componentGroups)
	existingSnapshots, err := a.loader.GetAllSnapshotsForBuildPipelineRun(a.context, a.client, a.pipelineRun, componentGroupNames)
	if err != nil {
		a.logger.Error(err, "Failed to fetch Snapshots for the build pipelineRun")
		return controller.RequeueWithError(err)
	}

	if allComponentGroupsHaveSnapshots(existingSnapshots) {
		return a.checkForOneSnapshotPerComponentGroup(&canRemoveFinalizer, existingSnapshots)
	}

	for _, componentGroup := range *a.componentGroups {
		expectedSnapshot, err := snapshot.PrepareSnapshotForPipelineRun(a.context, a.client, a.pipelineRun, a.componentName, &componentGroup, a.loader)
		if err != nil {
			return a.updatePipelineRunWithCustomizedError(&canRemoveFinalizer, err, a.context, a.pipelineRun, a.client, a.logger)
		}

		// Try to create snapshot, retry with suffix on collision
		err = snapshot.CreateSnapshotWithCollisionHandling(a.context, a.client, a.pipelineRun, expectedSnapshot, componentGroup, a.logger)
		if err != nil {
			result, err = a.handleSnapshotCreationFailure(&canRemoveFinalizer, err)
			return result, err
		}

		a.logger.LogAuditEvent("Created new Snapshot", expectedSnapshot, h.LogActionAdd,
			"snapshot.Name", expectedSnapshot.Name,
			"snapshot.Spec.Components", expectedSnapshot.Spec.Components)

		err = a.annotateBuildPipelineRunWithSnapshot(expectedSnapshot)
		if err != nil {
			a.logger.Error(err, "Failed to update the build pipelineRun with new annotations",
				"pipelineRun.Name", a.pipelineRun.Name)
			return controller.RequeueWithError(err)
		}
	}

	canRemoveFinalizer = true
	return controller.ContinueProcessing()
}

// EnsureSnapshotExistsApplication is an operation that will ensure that a pipeline Snapshot associated
// to the build PipelineRun being processed exists. Otherwise, it will create a new pipeline Snapshot.
// NOTE: This method is for the old (component/application) model. PLRS associated with the new model
// will run EnsureSnapshotExists() instead.
// TODO: remove after migration
func (a *Adapter) EnsureSnapshotExistsApplication() (result controller.OperationResult, err error) {
	// If we are using ComponentGroups, skip this method
	if a.application == nil {
		return controller.ContinueProcessing()
	}
	// a marker if we should remove finalizer from build PLR
	var canRemoveFinalizer bool

	defer func() {
		a.emitBuildTimingSpans()
		// Don't write a failure annotation for transient Chains-not-signed errors
		annotationErr := err
		if h.IsChainsNotSignedError(err) {
			annotationErr = nil
		}
		updateErr := a.updateBuildPipelineRunWithFinalInfo(canRemoveFinalizer, annotationErr)
		if updateErr != nil {
			if clienterrors.IsNotFound(updateErr) {
				result, err = controller.ContinueProcessing()
			} else {
				a.logger.Error(updateErr, "Failed to update build pipelineRun")
				result, err = controller.RequeueWithError(updateErr)
			}
		}
	}()

	if !h.HasPipelineRunSucceeded(a.pipelineRun) {
		a.handleUnsuccessfulPipelineRun(&canRemoveFinalizer)
		return controller.ContinueProcessing()
	}

	if _, found := a.pipelineRun.Annotations[tektonconsts.PipelineRunChainsSignedAnnotation]; !found {
		completionTime := a.pipelineRun.Status.CompletionTime
		var referenceTime time.Time
		if completionTime != nil {
			referenceTime = completionTime.Time
		} else {
			referenceTime = a.pipelineRun.CreationTimestamp.Time
		}
		if time.Since(referenceTime) > h.ChainsSignedCheckTimeout {
			err := fmt.Errorf("not processing the pipelineRun because it's not yet signed with Chains after %s", h.ChainsSignedCheckTimeout)
			a.logger.Error(err, "Exceeded timeout waiting for Chains signing")
			return controller.RequeueOnErrorOrContinue(err)
		}
		a.logger.Info("PipelineRun not yet signed by Chains, will requeue",
			"elapsedSinceCompletion", time.Since(referenceTime).String(),
			"timeout", h.ChainsSignedCheckTimeout.String())
		return controller.RequeueOnErrorOrContinue(&h.ChainsNotSignedError{
			Message: "PipelineRun not yet signed by Chains, requeueing",
		})
	}

	if snapshotName, found := gitops.AnnotationValue(a.pipelineRun, tektonconsts.SnapshotNameLabel); found {
		a.logger.Info("The build pipelineRun is already associated with existing Snapshot via annotation",
			"snapshot.Name", snapshotName)
		canRemoveFinalizer = true
		return controller.ContinueProcessing()
	}

	existingSnapshots, err := a.loader.GetAllSnapshotsForBuildPipelineRunApplication(a.context, a.client, a.pipelineRun)
	if err != nil {
		a.logger.Error(err, "Failed to fetch Snapshots for the build pipelineRun")
		return controller.RequeueWithError(err)
	}
	if len(*existingSnapshots) > 0 {
		result, err = a.ensureBuildPLRSWithSnapshotAnnotation(&canRemoveFinalizer, existingSnapshots, a.application.Name)
		return result, err
	}

	expectedSnapshot, err := a.prepareSnapshotForPipelineRun(a.pipelineRun, a.component, a.application)
	if err != nil {
		return a.updatePipelineRunWithCustomizedError(&canRemoveFinalizer, err, a.context, a.pipelineRun, a.client, a.logger)
	}

	// Try to create snapshot, retry with suffix on collision
	err = a.createSnapshotWithCollisionHandling(expectedSnapshot)
	if err != nil {
		result, err = a.handleSnapshotCreationFailure(&canRemoveFinalizer, err)
		return result, err
	}

	a.logger.LogAuditEvent("Created new Snapshot", expectedSnapshot, h.LogActionAdd,
		"snapshot.Name", expectedSnapshot.Name,
		"snapshot.Spec.Components", expectedSnapshot.Spec.Components)

	err = a.annotateBuildPipelineRunWithSnapshot(expectedSnapshot)
	if err != nil {
		a.logger.Error(err, "Failed to update the build pipelineRun with new annotations",
			"pipelineRun.Name", a.pipelineRun.Name)
		return controller.RequeueWithError(err)
	}

	canRemoveFinalizer = true
	return controller.ContinueProcessing()
}

func (a *Adapter) EnsurePipelineIsFinalized() (controller.OperationResult, error) {
	if h.HasPipelineRunFinished(a.pipelineRun) || h.HasFinalizer(a.pipelineRun, h.IntegrationPipelineRunFinalizer) {
		return controller.ContinueProcessing()
	}
	// if pipelinerun has been deleted, do not add finalizer
	if a.pipelineRun.GetDeletionTimestamp() != nil {
		return controller.ContinueProcessing()
	}

	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var err error
		// Refetch the PipelineRun to get the latest version before patching
		a.pipelineRun, err = a.loader.GetPipelineRun(a.context, a.client, a.pipelineRun.Name, a.pipelineRun.Namespace)
		if err != nil {
			return err
		}

		// if pipelinerun has been deleted, do not add finalizer
		if a.pipelineRun.GetDeletionTimestamp() != nil {
			return nil
		}

		// Check again if finalizer was already added (might have been added by another reconcile)
		if h.HasFinalizer(a.pipelineRun, h.IntegrationPipelineRunFinalizer) {
			return nil
		}

		err = h.AddFinalizerToPipelineRun(a.context, a.client, a.logger, a.pipelineRun, h.IntegrationPipelineRunFinalizer)
		return err
	})
	if err != nil {
		// if IsNotFound error, do not log error or requeue
		if clienterrors.IsNotFound(err) {
			a.logger.Info(fmt.Sprintf("Could not add finalizer %s to build pipeline %s.  Build pipeline could not be found.", h.IntegrationPipelineRunFinalizer, a.pipelineRun.Name))
			return controller.ContinueProcessing()
		}

		a.logger.Error(err, fmt.Sprintf("Could not add finalizer %s to build pipeline %s", h.IntegrationPipelineRunFinalizer, a.pipelineRun.Name))
		return controller.RequeueWithError(err)
	}

	return controller.ContinueProcessing()
}

// EnsurePRGroupAnnotated is an operation that will ensure that the pr group info
// is added to build pipelineRun metadata label and annotation once it is created,
// then these label and annotation will be copied to component snapshot when it is created
func (a *Adapter) EnsurePRGroupAnnotated() (controller.OperationResult, error) {
	if tekton.IsPLRCreatedByPACPushEvent(a.pipelineRun) {
		a.logger.Info("build pipelineRun is not created by pull/merge request, no need to annotate")
		return controller.ContinueProcessing()
	}

	if gitops.HasOwnedLabel(a.pipelineRun, gitops.PRGroupHashLabel) && gitops.HasOwnedAnnotation(a.pipelineRun, gitops.PRGroupAnnotation) {
		// If the pipeline failed, attempt to notify all component Snapshots in the group about the failure

		if !h.HasPipelineRunSucceeded(a.pipelineRun) && h.HasPipelineRunFinished(a.pipelineRun) {
			prGroupName, _ := gitops.AnnotationValue(a.pipelineRun, gitops.PRGroupAnnotation)
			buildPLRFailureMsg := fmt.Sprintf("build PLR %s failed for component %s so it can't be added to the group Snapshot for PR group %s", a.pipelineRun.Name, a.componentName, prGroupName)
			err := a.notifySnapshotsInGroupAboutBuild(a.pipelineRun, buildPLRFailureMsg)
			if err != nil {
				return controller.RequeueWithError(err)
			}
		}
		a.logger.Info("build pipelineRun has had pr group info in metadata, no need to update")
		return controller.ContinueProcessing()
	}

	var err error
	// We have to reassign pipelineRun here because of the retryOnConflict within addPRGroupToBuildPLRMetadata sets the
	// previous version of the pipelineRun so we don't get the updated pr group metadata
	a.pipelineRun, err = a.addPRGroupToBuildPLRMetadata(a.pipelineRun)
	if err != nil {
		if clienterrors.IsNotFound(err) {
			a.logger.Error(err, "failed to add pr group info to build pipelineRun metadata due to notfound pipelineRun")
			return controller.StopProcessing()
		} else {
			a.logger.Error(err, "failed to add pr group info to build pipelineRun metadata")
			return controller.RequeueWithError(err)
		}
	}

	prGroupLogged, _ := gitops.AnnotationValue(a.pipelineRun, gitops.PRGroupAnnotation)
	a.logger.LogAuditEvent("pr group info is updated to build pipelineRun metadata", a.pipelineRun, h.LogActionUpdate,
		"pipelineRun.Name", a.pipelineRun.Name, "PR group", prGroupLogged)

	// Notify the group Snapshot and other build PLRs in the group about the incoming new build
	if !h.HasPipelineRunFinished(a.pipelineRun) && gitops.HasOwnedAnnotation(a.pipelineRun, gitops.PRGroupAnnotation) {
		prGroupName, _ := gitops.AnnotationValue(a.pipelineRun, gitops.PRGroupAnnotation)
		buildPLRIncomingMsg := fmt.Sprintf("a new build PLR %s is running for component %s, waiting for it to create a new group Snapshot for PR group %s", a.pipelineRun.Name, a.componentName, prGroupName)
		err := a.notifySnapshotsInGroupAboutBuild(a.pipelineRun, buildPLRIncomingMsg)
		if err != nil {
			return controller.RequeueWithError(err)
		}
	}

	return controller.ContinueProcessing()
}

// EnsureIntegrationTestReportedToGitProvider is an operation that will ensure that the integration test status is initialized as pending
// state when build PLR is triggered/retriggered or cancelled/failed when failing to create snapshot
// to prevent PR/MR from being automerged unexpectedly and also show the snapshot creation failure on PR/MR
func (a *Adapter) EnsureIntegrationTestReportedToGitProvider() (controller.OperationResult, error) {
	if tekton.IsPLRCreatedByPACPushEvent(a.pipelineRun) {
		a.logger.Info("build pipelineRun is not created by pull/merge request, no need to set integration test status in git provider")
		return controller.ContinueProcessing()
	}

	if !gitops.HasOwnedLabel(a.pipelineRun, gitops.PRGroupHashLabel) || !gitops.HasOwnedAnnotation(a.pipelineRun, gitops.PRGroupAnnotation) {
		a.logger.Info("pr group info has not been added to build pipelineRun metadata, skipping reporting tests for the build pipelineRun")
		return controller.ContinueProcessing()
	}

	isLatestBuildPlr, err := a.IsLatestBuildPipelineRunInComponentWithPRGroupHash(a.pipelineRun)
	if err != nil {
		a.logger.Error(err, "failed to check if build pipelineRun is the latest one")
	}
	if !isLatestBuildPlr {
		a.logger.Info("build plr %s/%s is not the latest one, skipp reporting integration test status to git provider", a.pipelineRun.Namespace, a.pipelineRun.Name)
		return controller.ContinueProcessing()
	}

	if metadata.HasAnnotation(a.pipelineRun, tektonconsts.SnapshotNamesLabel) {
		SnapshotCreated := "SnapshotCreated"
		a.logger.Info("snapshot has been created for build pipelineRun, no need to report integration status from build pipelinerun status")
		if !gitops.HasOwnedAnnotationValue(a.pipelineRun, h.SnapshotCreationReportAnnotation, SnapshotCreated) {
			if err := tekton.AnnotateBuildPipelineRun(a.context, a.pipelineRun, h.SnapshotCreationReportAnnotation, SnapshotCreated, a.client); err != nil {
				a.logger.Error(err, "failed to annotate build pipelineRun")
				return controller.RequeueWithError(err)
			}
		}
		return controller.ContinueProcessing()
	}

	integrationTestStatus := getIntegrationTestStatusFromBuildPLR(a.pipelineRun)

	if integrationTestStatus == intgteststat.IntegrationTestStatus(0) {
		a.logger.Info("integration test has been set correctly or is being processed, no need to set integration test status from build pipelinerun")
		return controller.ContinueProcessing()
	}

	var numComponentSnapshotScenarios, numGroupSnapshotScenarios int
	// TODO: remove application section after migration
	if a.application != nil {
		numComponentSnapshotScenarios, numGroupSnapshotScenarios, err = a.reportIntegrationStatusAndHandleGroupsForApplication(&integrationTestStatus)
		if err != nil {
			a.logger.Error(err, "failed to report status and handle groups")
			return controller.RequeueWithError(err)
		}
	} else {
		numComponentSnapshotScenarios, numGroupSnapshotScenarios, err = a.reportIntegrationStatusAndHandleGroups(&integrationTestStatus)
		if err != nil {
			a.logger.Error(err, "failed to report status and handle groups")
			return controller.RequeueWithError(err)
		}
	}

	if numComponentSnapshotScenarios > 0 || numGroupSnapshotScenarios > 0 {
		if err = tekton.AnnotateBuildPipelineRun(a.context, a.pipelineRun, h.SnapshotCreationReportAnnotation, integrationTestStatus.String(), a.client); err != nil {
			a.logger.Error(err, fmt.Sprintf("failed to write build plr annotation %s", h.SnapshotCreationReportAnnotation))
			return controller.RequeueWithError(fmt.Errorf("failed to write snapshot report status metadata for annotation %s: %w", h.SnapshotCreationReportAnnotation, err))
		}
	}
	return controller.ContinueProcessing()

}

func (a *Adapter) reportIntegrationStatusAndHandleGroupsForApplication(integrationTestStatus *intgteststat.IntegrationTestStatus) (int, int, error) {
	numComponentSnapshotScenarios := 0
	numGroupSnapshotScenarios := 0
	var tempComponentSnapshot *applicationapiv1alpha1.Snapshot

	allIntegrationTestScenarios, err := a.loader.GetAllIntegrationTestScenariosForApplication(a.context, a.client, a.application)
	if err != nil {
		a.logger.Error(err, "Failed to get integration test scenarios for the following application",
			"Application.Namespace", a.application.Namespace, "Application.Name", a.application.Name)
		return 0, 0, err
	}

	if allIntegrationTestScenarios == nil {
		return 0, 0, nil
	}
	a.logger.Info(fmt.Sprintf("try to set integration test status according to the build PLR status %s", integrationTestStatus.String()))
	tempComponentSnapshot = a.prepareTempComponentSnapshot(a.pipelineRun, &a.application.ObjectMeta, true)
	numComponentSnapshotScenarios, err = a.reportStatusForExpectedSnapshot(a.pipelineRun, tempComponentSnapshot, allIntegrationTestScenarios, *integrationTestStatus, a.componentName)
	if err != nil {
		return 0, 0, fmt.Errorf("failed to report status for expected group Snapshot: %w", err)
	}

	isGroupSnapshotExpected := false
	if metadata.HasAnnotationWithValue(a.application, h.AlwaysCreateGroupSnapshotAnnotationName, "true") {
		a.logger.Info("group snapshot creation enforced by annotation on application")
		isGroupSnapshotExpected = true
	} else {
		a.logger.Info("try to check if group snapshot is expected for build PLR")
		isGroupSnapshotExpected, err = a.isGroupSnapshotExpectedForBuildPLR(a.pipelineRun, tempComponentSnapshot, a.application.Name, gitops.ApplicationNameLabel)
		if err != nil {
			a.logger.Error(err, "failed to check if group snapshot is expected")
			return 0, 0, fmt.Errorf("failed to check if group snapshot is expected: %w", err)
		}
	}

	if isGroupSnapshotExpected {
		a.logger.Info("group snapshot is expected to be created for build pipelinerun, group integration test should be set for found context scenario", "pipelineRun.Name", a.pipelineRun.Name)
		tempGroupSnapshot := a.prepareTempGroupSnapshot(a.pipelineRun, &a.application.ObjectMeta, true)
		numGroupSnapshotScenarios, err = a.reportStatusForExpectedSnapshot(a.pipelineRun, tempGroupSnapshot, allIntegrationTestScenarios, *integrationTestStatus, gitops.ComponentNameForGroupSnapshot)
		if err != nil {
			return 0, 0, fmt.Errorf("failed to report status for expected group Snapshot: %w", err)
		}
	}
	return numComponentSnapshotScenarios, numGroupSnapshotScenarios, nil
}

func (a *Adapter) reportIntegrationStatusAndHandleGroups(integrationTestStatus *intgteststat.IntegrationTestStatus) (int, int, error) {
	numComponentSnapshotScenarios := 0
	numGroupSnapshotScenarios := 0

	for _, componentGroup := range *a.componentGroups {
		integrationTestScenariosForGroup, err := a.loader.GetAllIntegrationTestScenariosForComponentGroup(a.context, a.client, &componentGroup)
		if err != nil {
			return 0, 0, fmt.Errorf("failed to get integration test scenarios for the componentGroup %s: %w", componentGroup.Name, err)
		}
		if integrationTestScenariosForGroup == nil || len(*integrationTestScenariosForGroup) == 0 {
			continue
		}
		a.logger.Info(fmt.Sprintf("try to set integration test status according to the build PLR status %s", integrationTestStatus.String()))
		tempComponentSnapshot := a.prepareTempComponentSnapshot(a.pipelineRun, &componentGroup.ObjectMeta, false)
		num, err := a.reportStatusForExpectedSnapshot(a.pipelineRun, tempComponentSnapshot, integrationTestScenariosForGroup, *integrationTestStatus, a.componentName)
		if err != nil {
			return 0, 0, fmt.Errorf("failed to report status for expected group Snapshot: %w", err)
		}
		numComponentSnapshotScenarios += num

		isGroupSnapshotExpected := false
		if metadata.HasAnnotationWithValue(&componentGroup, h.AlwaysCreateGroupSnapshotAnnotationName, "true") {
			a.logger.Info("group snapshot creation enforced by annotation on componentGroup")
			isGroupSnapshotExpected = true
		} else {
			a.logger.Info("try to check if group snapshot is expected for build PLR")
			isGroupSnapshotExpected, err = a.isGroupSnapshotExpectedForBuildPLR(a.pipelineRun, tempComponentSnapshot, componentGroup.Name, gitops.ComponentGroupNameLabel)
			if err != nil {
				return 0, 0, fmt.Errorf("failed to check if group snapshot is expected: %w", err)
			}
		}

		if isGroupSnapshotExpected {
			a.logger.Info("group snapshot is expected to be created for build pipelinerun, group integration test should be set for found context scenario", "pipelineRun.Name", a.pipelineRun.Name)
			tempGroupSnapshot := a.prepareTempGroupSnapshot(a.pipelineRun, &componentGroup.ObjectMeta, false)
			groupName := fmt.Sprintf("%s %s", gitops.ComponentNameForGroupSnapshot, componentGroup.Name)
			numGroup, err := a.reportStatusForExpectedSnapshot(a.pipelineRun, tempGroupSnapshot, integrationTestScenariosForGroup, *integrationTestStatus, groupName)
			if err != nil {
				a.logger.Error(err, "failed to report status for expected group Snapshot")
				return 0, 0, fmt.Errorf("failed to report status for expected group Snapshot: %w", err)
			}
			numGroupSnapshotScenarios += numGroup
		}
	}
	return numComponentSnapshotScenarios, numGroupSnapshotScenarios, nil
}

// EnsureComponentSnapshotAnnotatedForMergedPR annotates all component snapshots when push build PLR is triggered for the same PR since the PR/MR are merged
func (a *Adapter) EnsurePRSnapshotAnnotatedForMergedPR() (controller.OperationResult, error) {
	if !tekton.IsPLRCreatedByPACPushEvent(a.pipelineRun) {
		a.logger.Info("build pipelineRun is not created by pull/merge request, no need to annotate PR component snapshot")
		return controller.ContinueProcessing()
	}
	pullRequest, hasPullRequest := gitops.LabelValue(a.pipelineRun, tektonconsts.PipelineAsCodePullRequestLabel)
	if !hasPullRequest {
		a.logger.Info("build pipelineRun has no pull request label, no need to annotate PR component snapshots")
		return controller.ContinueProcessing()
	}

	if gitops.HasOwnedAnnotationValue(a.pipelineRun, gitops.PRStatusAnnotation, gitops.PRStatusMerged) {
		a.logger.Info("build pipelineRun PR status is annotated as merged, we consider component snapshots have been annotated as well")
		return controller.ContinueProcessing()
	}

	var prComponentSnapshots *[]applicationapiv1alpha1.Snapshot
	var err error
	// TODO: remove application-specific code
	if a.application != nil {
		prComponentSnapshots, err = a.loader.GetPRComponentSnapshotsForComponentApplication(a.context, a.client, a.pipelineRun.Namespace, a.application.Name, a.componentName, pullRequest)
	} else {
		componentGroupNames := h.GetComponentGroupNames(a.componentGroups)
		prComponentSnapshots, err = a.loader.GetPRComponentSnapshotsForComponent(a.context, a.client, componentGroupNames, a.pipelineRun.Namespace, a.componentName, pullRequest)
	}
	if err != nil {
		a.logger.Error(err, "failed to get all pull request component snapshots for PR", "pr.Number", pullRequest)
		return controller.RequeueWithError(err)
	}
	for _, snapshot := range *prComponentSnapshots {
		if err = gitops.AnnotateSnapshot(a.context, &snapshot, gitops.PRStatusAnnotation, gitops.PRStatusMerged, a.client); err != nil {
			a.logger.Error(err, "failed to annotate snapshot with PR status annotation", "snapshot.Name", snapshot.Name)
			return controller.RequeueWithError(fmt.Errorf("failed to annotate snapshot %s with annotation %s: %w", snapshot.Name, gitops.PRStatusAnnotation, err))
		}
	}
	// annotate build PLR to avoid re-checking build plr and re-annotating component snapshot again
	if err = tekton.AnnotateBuildPipelineRun(a.context, a.pipelineRun, gitops.PRStatusAnnotation, gitops.PRStatusMerged, a.client); err != nil {
		a.logger.Error(err, "failed to annotate build pipelineRun with PR status annotation")
		return controller.RequeueWithError(fmt.Errorf("failed to annotate build pipelineRun %s with annotation %s: %w", a.pipelineRun.Name, gitops.PRStatusAnnotation, err))
	}
	a.logger.Info("all component snapshots for the PR have been annotated with merged status")
	return controller.ContinueProcessing()

}

// reportStatusForGroupSnapshot reports the initial integration test statuses for the expected Snapshot
func (a *Adapter) reportStatusForExpectedSnapshot(pipelineRun *tektonv1.PipelineRun, snapshot *applicationapiv1alpha1.Snapshot, integrationTestScenarios *[]integrationv1beta2.IntegrationTestScenario,
	integrationTestStatus intgteststat.IntegrationTestStatus, componentNameOrPrGroup string) (int, error) {
	integrationTestScenariosForSnapshot := gitops.FilterIntegrationTestScenariosWithContext(integrationTestScenarios, snapshot)
	numIntegrationTestScenarios := len(*integrationTestScenariosForSnapshot)
	if numIntegrationTestScenarios > 0 {
		isErrorRecoverable, err := a.ReportIntegrationTestStatusAccordingToBuildPLR(pipelineRun, snapshot, integrationTestScenariosForSnapshot, integrationTestStatus, componentNameOrPrGroup)
		if err != nil {
			a.logger.Error(err, "failed to initialize integration test status or report snapshot creation status to git provider from build pipelineRun",
				"pipelineRun.Namespace", a.pipelineRun.Namespace, "pipelineRun.Name", a.pipelineRun.Name, "isErrorRecoverable", isErrorRecoverable)
			if isErrorRecoverable {
				return numIntegrationTestScenarios, err
			} else {
				a.logger.Error(err, "meeting unrecoverable error, stop reporting build pipelinerun status to git provider integration test scenario")
			}
		}
	}
	return numIntegrationTestScenarios, nil
}

// EnsureSupercededSnapshotsCanceled checks for currently running snapshots from the same PR as
// the build PipelineRun and marks them as canceled.  This will trigger the Snapshot controller
// to cancel any running pipelines for the canceled snapshot
func (a *Adapter) EnsureSupercededSnapshotsCanceled() (result controller.OperationResult, err error) {
	if h.HasPipelineRunFinished(a.pipelineRun) {
		a.logger.Info(fmt.Sprintf("PipelineRun %s has finished running", a.pipelineRun.Name))
		return controller.ContinueProcessing()
	}
	if tekton.IsPLRCreatedByPACPushEvent(a.pipelineRun) {
		a.logger.Info(fmt.Sprintf("PipelineRun %s is not associated with a pull request", a.pipelineRun.Name))
		return controller.ContinueProcessing()
	}

	// Get Snapshots with matching PR annotation that are not finished
	pr := a.pipelineRun.Labels[tektonconsts.PipelineAsCodePullRequestLabel]
	// TODO: remove branch after migration to new model
	var snapshots *[]applicationapiv1alpha1.Snapshot
	if a.application != nil {
		snapshots, err = a.loader.GetAllPullSnapshotsForPR(a.context, a.client, a.application.ObjectMeta, a.componentName, pr)
	} else {
		// We only have to pass one ComponentGroup here.  The componentGroup is only used to get
		// the namespace to search. Since all ComponentGroups have to belong to the same NS, we
		// don't need to search with each ComponentGroup
		snapshots, err = a.loader.GetAllPullSnapshotsForPR(a.context, a.client, (*a.componentGroups)[0].ObjectMeta, a.componentName, pr)
	}
	if err != nil {
		return controller.RequeueWithError(fmt.Errorf("failed to get running snapshots for PR %s: %w", pr, err))
	}

	// Mark snapshots as canceled
	for _, snapshot := range *snapshots {
		err := retry.OnError(retry.DefaultRetry, func(e error) bool { return true }, func() error {
			var e error
			if !gitops.HaveAppStudioTestsFinished(&snapshot) && !gitops.IgnoreSupersession(snapshot.ObjectMeta) {
				a.logger.Info(fmt.Sprintf("Snapshot %s has been superseded by build PLR %s. Canceling snapshot and its pipelineRuns", snapshot.Name, a.pipelineRun.Name))
				e = a.cancelAllPipelineRunsForSnapshot(&snapshot)
				if e != nil {
					return e
				}
			}
			e = gitops.MarkSnapshotAsCanceled(a.context, a.client, &snapshot, "Canceled - Superseded by new build")
			return e
		})
		if err != nil {
			a.logger.Error(err, fmt.Sprintf("Could not cancel test pipelines for snapshot %s", snapshot.Name))
		}
	}
	return controller.ContinueProcessing()
}

// notifySnapshotsInGroupAboutBuild tries to find the latest group Snapshot and notify it about the failed build.
// If the group Snapshot can't be found, find the component Snapshots that would belong to the same group and notify them instead.
func (a *Adapter) notifySnapshotsInGroupAboutBuild(pipelineRun *tektonv1.PipelineRun, message string) error {
	prGroupHash, _ := gitops.LabelValue(pipelineRun, gitops.PRGroupHashLabel)

	var allComponentSnapshotsInGroup *[]applicationapiv1alpha1.Snapshot
	var buildPipelineRuns *[]tektonv1.PipelineRun
	if a.application != nil {
		var err error
		buildPipelineRuns, err = a.loader.GetPipelineRunsWithPRGroupHashForApplication(a.context, a.client, a.pipelineRun.Namespace, prGroupHash, a.application.Name)
		if err != nil {
			return fmt.Errorf("failed to get build pipelineRuns for given pr group hash %s: %w", prGroupHash, err)
		}

		// Don't do anything if the build pipelineRun isn't the latest for its component
		if !tekton.IsLatestBuildPipelineRunInComponent(pipelineRun, buildPipelineRuns) {
			a.logger.Info("not the latest pipelineRun, skipping notifying the group about the failure")
			return nil
		}

		applicationComponents, err := a.loader.GetAllApplicationComponents(a.context, a.client, a.application)
		if err != nil {
			return fmt.Errorf("failed to get all application components for application %s: %w", a.application.Name, err)
		}

		// Annotate all latest component Snapshots that are part of the PR group
		for _, applicationComponent := range *applicationComponents {
			applicationComponent := applicationComponent // G601
			allComponentSnapshotsInGroup, err = a.loader.GetMatchingComponentSnapshotsForComponentAndPRGroupHash(a.context, a.client,
				a.pipelineRun.Namespace, applicationComponent.Name, "", prGroupHash, a.application.Name, gitops.ApplicationNameLabel)
			if err != nil {
				return fmt.Errorf("failed to fetch Snapshots for component %s: %w", applicationComponent.Name, err)
			}
			if allComponentSnapshotsInGroup != nil && len(*allComponentSnapshotsInGroup) > 0 {
				latestSnapshot := gitops.SortSnapshots(*allComponentSnapshotsInGroup)[0]
				err = gitops.AnnotateSnapshot(a.context, &latestSnapshot, gitops.PRGroupCreationAnnotation,
					message, a.client)
				if err != nil {
					return fmt.Errorf("failed to annotate latest snapshot %s of component %s: %w", latestSnapshot.Name, applicationComponent.Name, err)
				}
			}
		}
	} else {
		allBuildPipelineRunsWithPRGroupHash, err := a.loader.GetPipelineRunsWithPRGroupHash(a.context, a.client, a.pipelineRun.Namespace, prGroupHash)
		if err != nil {
			return fmt.Errorf("failed to get build pipelineRuns for given pr group hash %s: %w", prGroupHash, err)
		}
		buildPipelineRuns = a.filterPipelineRunsForComponentGroups(allBuildPipelineRunsWithPRGroupHash, a.componentGroups)
		// Don't do anything if the build pipelineRun isn't the latest for its component
		if !tekton.IsLatestBuildPipelineRunInComponent(pipelineRun, buildPipelineRuns) {
			a.logger.Info("not the latest pipelineRun, skipping notifying the group about the failure")
			return nil
		}
		for _, componentGroup := range *a.componentGroups {
			componentGroup := componentGroup
			for _, groupComponent := range componentGroup.Spec.Components {
				groupComponent := groupComponent
				allComponentSnapshotsInGroup, err = a.loader.GetMatchingComponentSnapshotsForComponentAndPRGroupHash(a.context, a.client,
					a.pipelineRun.Namespace, groupComponent.Name, groupComponent.ComponentVersion.Name, prGroupHash, componentGroup.Name, gitops.ComponentGroupNameLabel)
				if err != nil {
					return fmt.Errorf("failed to fetch Snapshots for component %s and pr group hash %s: %w", groupComponent.Name, prGroupHash, err)
				}
				if allComponentSnapshotsInGroup != nil && len(*allComponentSnapshotsInGroup) > 0 {
					latestSnapshot := gitops.SortSnapshots(*allComponentSnapshotsInGroup)[0]
					err = gitops.AnnotateSnapshot(a.context, &latestSnapshot, gitops.PRGroupCreationAnnotation,
						message, a.client)
					if err != nil {
						return fmt.Errorf("failed to annotate latest snapshot %s of component %s with PR group creation annotation: %w",
							latestSnapshot.Name, groupComponent.Name, err)
					}
				}
			}
		}
	}

	// In case there are in-flight build pipelineRuns, we want to also annotate them to make sure that the failure is propagated
	// to future Snapshots in the group
	for _, buildPipelineRun := range *buildPipelineRuns {
		buildPipelineRun := buildPipelineRun
		// check if build PLR finished
		runComponent, _ := keys.GetLabel(&buildPipelineRun, keys.BuildComponent())
		if !h.HasPipelineRunFinished(&buildPipelineRun) && runComponent != a.componentName {
			err := tekton.AnnotateBuildPipelineRun(a.context, &buildPipelineRun, gitops.PRGroupCreationAnnotation, message, a.client)
			if err != nil {
				return fmt.Errorf("failed to annotate build pipelineRun %s with PR group creation annotation: %w", buildPipelineRun.Name, err)
			}
		}
	}
	prGroupLogged, _ := gitops.AnnotationValue(pipelineRun, gitops.PRGroupAnnotation)
	a.logger.Info("notified all component snapshots and build pipelines in the pr group about the build pipeline status",
		"prGroup", prGroupLogged, "prGroupHash", prGroupHash)

	return nil
}

func (a *Adapter) filterPipelineRunsForComponentGroups(allBuildPipelineRuns *[]tektonv1.PipelineRun, componentGroups *[]v1beta2.ComponentGroup) *[]tektonv1.PipelineRun {
	var filteredBuildPipelineRuns []tektonv1.PipelineRun
	for _, buildPipelineRun := range *allBuildPipelineRuns {
		if builtComponentName, found := keys.GetLabel(&buildPipelineRun, keys.BuildComponent()); found {
			for _, componentGroup := range *componentGroups {
				ok, version := h.GetComponentVersionFromComponentGroup(&componentGroup, builtComponentName)
				if ok {
					if buildPipelineRun.Labels[tektonconsts.PipelineRunComponentVersionLabel] == version {
						componentNames := h.GetComponentNamesFromComponentGroup(&componentGroup)
						if slices.Contains(componentNames, builtComponentName) {
							filteredBuildPipelineRuns = append(filteredBuildPipelineRuns, buildPipelineRun)
							break
						}
					}
				}
				componentNames := h.GetComponentNamesFromComponentGroup(&componentGroup)
				if slices.Contains(componentNames, builtComponentName) {
					filteredBuildPipelineRuns = append(filteredBuildPipelineRuns, buildPipelineRun)
					break
				}
			}
		}
	}
	return &filteredBuildPipelineRuns
}

// prepareSnapshotForPipelineRun prepares the Snapshot for a given PipelineRun,
// component and application. In case the Snapshot can't be created, an error will be returned.
func (a *Adapter) prepareSnapshotForPipelineRun(pipelineRun *tektonv1.PipelineRun, component *applicationapiv1alpha1.Component, application *applicationapiv1alpha1.Application) (*applicationapiv1alpha1.Snapshot, error) {
	newContainerImage, err := tekton.GetImagePullSpecFromPipelineRun(pipelineRun)
	if err != nil {
		return nil, err
	}
	componentSource, err := tekton.GetComponentSourceFromPipelineRun(pipelineRun)
	if err != nil {
		return nil, err
	}
	componentVersion := ""
	if v, verr := tekton.GetComponentVersionFromPipelineRun(pipelineRun); verr == nil {
		componentVersion = v
	}
	gitops.EnrichBuiltComponentSourceGitContext(componentSource, component, componentVersion)

	applicationComponents, err := a.loader.GetAllApplicationComponents(a.context, a.client, application)
	if err != nil {
		return nil, err
	}

	snapshot, err := gitops.PrepareSnapshot(a.context, a.client, application, applicationComponents, component, newContainerImage, componentSource)
	if err != nil {
		return nil, err
	}

	prefixes := []string{gitops.BuildPipelineRunPrefix, gitops.TestLabelPrefix, gitops.CustomLabelPrefix, gitops.ReleaseLabelPrefix}
	gitops.CopySnapshotLabelsAndAnnotations(&application.ObjectMeta, snapshot, a.componentName, &pipelineRun.ObjectMeta, prefixes, true)

	// Propagate span context from build PipelineRun to Snapshot for distributed tracing
	if tp, found := pipelineRun.Annotations[tracing.SpanContextAnnotation]; found && tp != "" {
		snapshot.Annotations[tracing.SpanContextAnnotation] = tp
	}

	snapshot.Labels[gitops.BuildPipelineRunNameLabel] = pipelineRun.Name
	if pipelineRun.Status.CompletionTime != nil {
		snapshot.Labels[gitops.BuildPipelineRunFinishTimeLabel] = strconv.FormatInt(pipelineRun.Status.CompletionTime.Unix(), 10)
	} else {
		snapshot.Labels[gitops.BuildPipelineRunFinishTimeLabel] = strconv.FormatInt(time.Now().Unix(), 10)
	}

	if gitops.IsSnapshotCreatedByPACMergeQueueEvent(snapshot) {
		pullRequestNumber := gitops.ExtractPullRequestNumberFromMergeQueueSnapshot(snapshot)
		if pullRequestNumber != "" {
			snapshot.Labels[gitops.PipelineAsCodePullRequestAnnotation] = pullRequestNumber
			snapshot.Annotations[gitops.PipelineAsCodePullRequestAnnotation] = pullRequestNumber
		}
	}

	// Set BuildPipelineRunStartTime annotation with millisecond precision and override snapshot name
	var timestampMillis int64
	// Get the time
	if pipelineRun.Status.StartTime != nil {
		timestampMillis = pipelineRun.Status.StartTime.UnixMilli()
	} else {
		timestampMillis = time.Now().UnixMilli()
	}
	// Naming once, at the end
	snapshot.Annotations[gitops.BuildPipelineRunStartTime] = strconv.FormatInt(timestampMillis, 10)
	snapshot.Name = gitops.GenerateSnapshotNameWithTimestamp(application.Name, timestampMillis)

	// Copy all build PipelineRun results as Snapshot annotations
	gitops.CopyBuildPipelineRunResultsToSnapshot(pipelineRun, snapshot)

	// Set the integration workflow annotation based on the PipelineRun type
	if tekton.IsPLRCreatedByPACPushEvent(pipelineRun) {
		snapshot.Annotations[gitops.IntegrationWorkflowAnnotation] = gitops.IntegrationWorkflowPushValue
	} else {
		snapshot.Annotations[gitops.IntegrationWorkflowAnnotation] = gitops.IntegrationWorkflowPullRequestValue
	}

	return snapshot, nil
}

func (a *Adapter) annotateBuildPipelineRunWithSnapshot(snapshot *applicationapiv1alpha1.Snapshot) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var err error
		a.pipelineRun, err = a.loader.GetPipelineRun(a.context, a.client, a.pipelineRun.Name, a.pipelineRun.Namespace)
		if err != nil {
			return err
		}

		// TODO: remove after we migrate away from application model
		// We are switching from `appstudio.openshift.io/snapshot` to `appstudio.openshift.io/snapshots` and need to support both for the old model so the UI has time to migrate
		if a.application != nil {
			err = tekton.AnnotateBuildPipelineRun(a.context, a.pipelineRun, tektonconsts.SnapshotNameLabel, snapshot.Name, a.client)
			if err == nil {
				a.logger.LogAuditEvent("Updated build pipelineRun snapshot annotation", a.pipelineRun, h.LogActionUpdate,
					"snapshot.Name", snapshot.Name)
			} else {
				return err
			}
		}

		err = tekton.AppendBuildPipelineRunAnnotation(a.context, a.pipelineRun, tektonconsts.SnapshotNamesLabel, snapshot.Name, a.client)
		if err == nil {
			a.logger.LogAuditEvent("Updated build pipelineRun snapshots annotation", a.pipelineRun, h.LogActionUpdate,
				"snapshot.Name", snapshot.Name)
		}
		return err
	})
}

// updateBuildPipelineRunWithFinalInfo adds the final pieces of information to the pipelineRun in order to ensure
// that anything that happened during the reconciliation is reflected in the CR
func (a *Adapter) updateBuildPipelineRunWithFinalInfo(canRemoveFinalizer bool, cerr error) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var err error
		a.pipelineRun, err = a.loader.GetPipelineRun(a.context, a.client, a.pipelineRun.Name, a.pipelineRun.Namespace)
		if err != nil {
			return err
		}

		if a.pipelineRun.GetDeletionTimestamp() == nil {
			err = tekton.AnnotateBuildPipelineRunWithCreateSnapshotAnnotation(a.context, a.pipelineRun, a.client, cerr)
			if err != nil {
				a.logger.Error(err, "Failed to annotate build pipelinerun with the snapshot creation status")
				return err
			}
			snapshotCreationStatus, _ := gitops.AnnotationValue(a.pipelineRun, h.CreateSnapshotAnnotationName)
			a.logger.LogAuditEvent("Updated build pipelineRun", a.pipelineRun, h.LogActionUpdate,
				h.CreateSnapshotAnnotationName, snapshotCreationStatus)
		} else {
			a.logger.Info("Cannot annotate build pipelinerun annotation with the snapshot creation status since it has been marked as deleted")
		}
		if canRemoveFinalizer {
			err = h.RemoveFinalizerFromPipelineRun(a.context, a.client, a.logger, a.pipelineRun, h.IntegrationPipelineRunFinalizer)
			if err != nil {
				a.logger.Error(err, "Failed to remove finalizer from build pipelinerun")
				return err
			}
		}
		return nil
	})
}

func allComponentGroupsHaveSnapshots(existingSnapshots *map[string][]applicationapiv1alpha1.Snapshot) bool {
	for componentGroup := range *existingSnapshots {
		if len((*existingSnapshots)[componentGroup]) == 0 {
			return false
		}
	}
	return true
}

// checkForOneSnapshotPerComponentGroup makes sure that only one snapshot is associated with the build pipelinerun per ComponentGroup
// and annotates the build pipelineRun accordingly
func (a *Adapter) checkForOneSnapshotPerComponentGroup(canRemoveFinalizer *bool, existingSnapshots *map[string][]applicationapiv1alpha1.Snapshot) (result controller.OperationResult, err error) {
	for componentGroup, snapshots := range *existingSnapshots {
		result, err := a.ensureBuildPLRSWithSnapshotAnnotation(canRemoveFinalizer, &snapshots, componentGroup)
		if err != nil {
			return result, err
		}
	}
	return controller.ContinueProcessing()
}

// checkForSnapshotsCount makes sure that only one snapshot is associated with build pipelinerun and annotate that PLR with snapshot
// informs about fact when PLR is associated with more existing snapshots
func (a *Adapter) ensureBuildPLRSWithSnapshotAnnotation(canRemoveFinalizer *bool, existingSnapshots *[]applicationapiv1alpha1.Snapshot, componentGroupName string) (result controller.OperationResult, err error) {
	if len(*existingSnapshots) == 1 {
		existingSnapshot := (*existingSnapshots)[0]
		a.logger.Info("There is an existing Snapshot associated with this build pipelineRun, but the pipelineRun is not yet annotated",
			"snapshot.Name", existingSnapshot.Name)
		err := a.annotateBuildPipelineRunWithSnapshot(&existingSnapshot)
		if err != nil {
			a.logger.Error(err, "Failed to update the build pipelineRun with snapshot name",
				"pipelineRun.Name", a.pipelineRun.Name)
			return controller.RequeueWithError(err)
		}
	} else {
		a.logger.Info("The build pipelineRun is already associated with more than one existing Snapshot for the application/componentGroup", componentGroupName)
	}
	*canRemoveFinalizer = true
	return controller.ContinueProcessing()
}

// failedOrDeletedPLR checks for pipelinerun state and proceeds according to it,
// failed or in running state > report this into a logger and set canRemoveFinalizer flag to true
func (a *Adapter) handleUnsuccessfulPipelineRun(canRemoveFinalizer *bool) {
	// The build pipelinerun has not finished
	if h.HasPipelineRunFinished(a.pipelineRun) || a.pipelineRun.GetDeletionTimestamp() != nil {
		// The pipeline run has failed
		// OR pipeline has been deleted but it's still in running state (tekton bug/feature?)
		a.logger.Info("Finished processing of unsuccessful build PLR",
			"statusCondition", a.pipelineRun.GetStatusCondition(),
			"deletionTimestamp", a.pipelineRun.GetDeletionTimestamp(),
		)
		*canRemoveFinalizer = true
	}
}

// generateRandomSuffix generates a random 2-character alphanumeric suffix for collision handling
func (a *Adapter) generateRandomSuffix() (string, error) {
	const charset = "0123456789abcdefghijklmnopqrstuvwxyz"
	const suffixLength = 2
	suffix := make([]byte, suffixLength)
	for i := range suffix {
		num, err := rand.Int(rand.Reader, big.NewInt(int64(len(charset))))
		if err != nil {
			return "", err
		}
		suffix[i] = charset[num.Int64()]
	}
	return string(suffix), nil
}

// createSnapshotWithCollisionHandling attempts to create a snapshot, retrying with a random suffix if collision occurs
func (a *Adapter) createSnapshotWithCollisionHandling(snapshot *applicationapiv1alpha1.Snapshot) error {
	originalName := snapshot.Name
	maxRetries := 5

	for attempt := 0; attempt < maxRetries; attempt++ {
		err := a.client.Create(a.context, snapshot)
		if err == nil {
			// Success
			if attempt > 0 {
				a.logger.Info("Successfully created snapshot after collision retry",
					"originalName", originalName,
					"finalName", snapshot.Name,
					"attempts", attempt+1)
			}
			return nil
		}

		// Check if it's an "already exists" error
		if !clienterrors.IsAlreadyExists(err) {
			// Not a collision error, return immediately
			return err
		}

		// Collision detected - generate new name with suffix
		if attempt < maxRetries-1 {
			suffix, suffixErr := a.generateRandomSuffix()
			if suffixErr != nil {
				a.logger.Error(suffixErr, "Failed to generate random suffix for snapshot name collision")
				return err // Return original collision error
			}

			// Extract timestamp from original name or use current time
			var timestampMillis int64
			if a.pipelineRun.Status.StartTime != nil {
				timestampMillis = a.pipelineRun.Status.StartTime.UnixMilli()
			} else {
				timestampMillis = time.Now().UnixMilli()
			}

			// Regenerate name with suffix
			snapshot.Name = gitops.GenerateSnapshotNameWithTimestamp(a.application.Name, timestampMillis, suffix)
			a.logger.Info("Snapshot name collision detected, retrying with suffix",
				"originalName", originalName,
				"newName", snapshot.Name,
				"attempt", attempt+1,
				"maxRetries", maxRetries)
		} else {
			// Max retries reached
			a.logger.Error(err, "Failed to create snapshot after max retries due to collisions",
				"originalName", originalName,
				"attempts", maxRetries)
			return err
		}
	}

	return fmt.Errorf("failed to create snapshot after %d attempts", maxRetries)
}

// failedToCreateSnapshot stops reconcilation immediately when snapshot cannot be created
func (a *Adapter) handleSnapshotCreationFailure(canRemoveFinalizer *bool, cerr error) (result controller.OperationResult, err error) {
	a.logger.Error(cerr, "Failed to create Snapshot")
	if clienterrors.IsForbidden(cerr) {
		// we cannot create a snapshot (possibly because the snapshot quota is hit) and we don't want to block resources, user has to retry
		// we still return the error to make build PLR annotated when meeting quota limitation issue
		*canRemoveFinalizer = true
		return controller.RequeueAfter(time.Hour, cerr)
	}
	return controller.RequeueWithError(cerr)
}

// plrWithCustomizedError checks for customized error returned by PipelineRun result,
// updates build PipelineRun annotation with this error and exits
func (a *Adapter) updatePipelineRunWithCustomizedError(canRemoveFinalizer *bool, cerr error, context context.Context, pipelineRun *tektonv1.PipelineRun, client client.Client, logger h.IntegrationLogger) (result controller.OperationResult, err error) {
	// If PipelineRun result returns cusomized error update PLR annotation and exit
	if h.IsMissingInfoInPipelineRunError(cerr) || h.IsInvalidImageDigestError(cerr) || h.IsMissingValidComponentError(cerr) {
		// update the build PLR annotation with the error cusomized Reason and Value
		if annotateErr := tekton.AnnotateBuildPipelineRunWithCreateSnapshotAnnotation(context, pipelineRun, client, cerr); annotateErr != nil {
			logger.Error(annotateErr, "Could not add create snapshot annotation to build pipelineRun", h.CreateSnapshotAnnotationName, pipelineRun)
		}
		logger.Error(cerr, "Build PipelineRun failed with error, should be fixed and re-run manually", "pipelineRun.Name", pipelineRun.Name)
		*canRemoveFinalizer = true
		return controller.StopProcessing()
	}
	return controller.RequeueOnErrorOrContinue(cerr)

}

// addPRGroupToBuildPLRMetadata will add pr-group info gotten from souce-branch to annotation
// and also the string in sha format to metadata label
func (a *Adapter) addPRGroupToBuildPLRMetadata(pipelineRun *tektonv1.PipelineRun) (*tektonv1.PipelineRun, error) {
	prGroup := tekton.GetPRGroupFromBuildPLR(pipelineRun)
	if prGroup != "" {
		prGroupHash := tekton.GenerateSHA(prGroup)
		err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
			var err error
			pipelineRun, err = a.loader.GetPipelineRun(a.context, a.client, pipelineRun.Name, pipelineRun.Namespace)
			if err != nil {
				return err
			}

			patch := client.MergeFrom(pipelineRun.DeepCopy())

			if err = gitops.SetOwnedAnnotation(pipelineRun, gitops.PRGroupAnnotation, prGroup); err != nil {
				return fmt.Errorf("failed to set PR group annotation %s on PipelineRun %s/%s: %w", gitops.PRGroupAnnotation, pipelineRun.Namespace, pipelineRun.Name, err)
			}
			if err = gitops.SetOwnedLabel(pipelineRun, gitops.PRGroupHashLabel, prGroupHash); err != nil {
				return fmt.Errorf("failed to set PR group hash label %s on PipelineRun %s/%s: %w", gitops.PRGroupHashLabel, pipelineRun.Namespace, pipelineRun.Name, err)
			}

			err = a.client.Patch(a.context, pipelineRun, patch)
			return err
		})
		return pipelineRun, err
	}
	a.logger.Info("can't find source branch info in build PLR, not need to update build pipelineRun metadata")
	return pipelineRun, nil
}

// prepareTempComponentSnapshot will create a temporary component snapshot object to copy the labels/annotations from build pipelinerun
// and be used to communicate with git provider
func (a *Adapter) prepareTempComponentSnapshot(pipelineRun *tektonv1.PipelineRun, object *metav1.ObjectMeta, isApplication bool) *applicationapiv1alpha1.Snapshot {
	tempComponentSnapshot := &applicationapiv1alpha1.Snapshot{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "tempComponentSnapshot",
			Namespace: pipelineRun.Namespace,
		},
	}
	prefixes := []string{gitops.BuildPipelineRunPrefix, gitops.TestLabelPrefix, gitops.CustomLabelPrefix, tektonconsts.ResourceLabelSuffix}
	gitops.CopySnapshotLabelsAndAnnotations(object, tempComponentSnapshot, a.componentName, &pipelineRun.ObjectMeta, prefixes, isApplication)
	return tempComponentSnapshot
}

// prepareTempGroupSnapshot will create a temporary group snapshot object to copy the labels/annotations from build pipelinerun
// and be used to communicate with git provider
func (a *Adapter) prepareTempGroupSnapshot(pipelineRun *tektonv1.PipelineRun, object *metav1.ObjectMeta, isApplication bool) *applicationapiv1alpha1.Snapshot {
	tempGroupSnapshot := &applicationapiv1alpha1.Snapshot{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "tempGroupSnapshot",
			Namespace: pipelineRun.Namespace,
		},
	}
	prefixes := []string{gitops.BuildPipelineRunPrefix}
	gitops.CopyTempGroupSnapshotLabelsAndAnnotations(object, tempGroupSnapshot, a.componentName, &pipelineRun.ObjectMeta, prefixes, isApplication)

	return tempGroupSnapshot
}

func (a *Adapter) ReportIntegrationTestStatusAccordingToBuildPLR(pipelineRun *tektonv1.PipelineRun, snapshot *applicationapiv1alpha1.Snapshot, integrationTestScenarios *[]integrationv1beta2.IntegrationTestScenario,
	integrationTestStatus intgteststat.IntegrationTestStatus, componentNameOrPrGroup string) (bool, error) {
	var isErrorRecoverable = true
	reporter := a.status.GetReporter(snapshot)

	if reporter == nil {
		errMessage := fmt.Sprintf("no suitable git reporter found for snapshot %s/%s - missing required git provider labels/annotations", snapshot.Namespace, snapshot.Name)
		a.logger.Error(nil, "Failed to get git reporter for snapshot - missing required labels/annotations: snapshot.Namespace ", snapshot.Namespace, "/ snapshot.Name ", snapshot.Name)

		annotationErr := gitops.AnnotateSnapshot(a.context, snapshot, gitops.GitReportingFailureAnnotation, errMessage, a.client)
		if annotationErr != nil {
			a.logger.Error(annotationErr, "Failed to annotate snapshot with git reporting failure")
		}
		return true, nil
	}
	a.logger.Info(fmt.Sprintf("Detected reporter: %s", reporter.GetReporterName()))

	if statusCode, err := reporter.Initialize(a.context, snapshot); err != nil {
		a.logger.Error(err, "Failed to initialize reporter", "reporter", reporter.GetReporterName(), "statusCode", statusCode)
		isErrorRecoverable := !h.IsUnrecoverableMetadataError(err) && !reporter.ReturnCodeIsUnrecoverable(statusCode)

		if h.IsUnrecoverableMetadataError(err) {
			errMessage := fmt.Sprintf("unrecoverable metadata error during git reporter initialization for snapshot %s/%s: %s", snapshot.Namespace, snapshot.Name, err.Error())
			annotationErr := gitops.AnnotateSnapshot(a.context, snapshot, gitops.GitReportingFailureAnnotation, errMessage, a.client)
			if annotationErr != nil {
				a.logger.Error(annotationErr, "Failed to annotate snapshot with git reporting failure")
			}
		}

		return isErrorRecoverable, fmt.Errorf("failed to initialize reporter: %w", err)
	}

	// if we're using the new model we need to load the Component
	// TODO: remove if statement when we deprecated Application model
	component := a.component
	if component == nil {
		var err error
		component, err = a.loader.GetComponent(a.context, a.client, a.componentName, a.pipelineRun.Namespace)
		if err != nil {
			if clienterrors.IsNotFound(err) {
				a.logger.Info("Component not found, skipping integration test status reporting", "component.Name", a.componentName)
				return false, nil
			}
			return true, fmt.Errorf("failed to load component for status reporting: %w", err)
		}
	}
	a.logger.Info("Reporter initialized", "reporter", reporter.GetReporterName())

	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var statusCode int
		intgTestStatusDetails, err := generateIntgTestStatusDetails(pipelineRun, integrationTestStatus)
		if err != nil {
			return err
		}
		statusCode, err = status.IterateIntegrationTestScenarioWithSameStatus(a.context, a.client, reporter, snapshot, integrationTestScenarios, intgTestStatusDetails, component, componentNameOrPrGroup)
		if err != nil {
			a.logger.Error(err, fmt.Sprintf("failed to report integration test status according to build pipelinerun %s/%s",
				pipelineRun.Namespace, pipelineRun.Name))
			if reporter.ReturnCodeIsUnrecoverable(statusCode) {
				// We return nil in case the status code is not recoverable by retrying, e.g. when status is 403 unauthorised
				isErrorRecoverable = false
				return nil
			} else {
				return fmt.Errorf("failed to report integration test status according to build pipelineRun %s/%s: %w",
					pipelineRun.Namespace, pipelineRun.Name, err)
			}
		}

		a.logger.Info("Successfully report integration test status for build pipelineRun",
			"pipelineRun.Namespace", pipelineRun.Namespace,
			"pipelineRun.Name", pipelineRun.Name,
			"build pipelineRun Status", integrationTestStatus.String())

		return err
	})

	if err != nil {
		return isErrorRecoverable, fmt.Errorf("issue occurred during generating or updating report status: %w", err)
	}

	a.logger.Info(fmt.Sprintf("Successfully updated the %s annotation", gitops.SnapshotStatusReportAnnotation), "pipelinerun.Name", pipelineRun.Name)

	return true, nil
}

// getIntegrationTestStatusFromBuildPLR get the build PLR status to decide the integration test status
// reported to PR/MR when build PLR is triggered/retriggered, build PLR fails or snapshot can't be created
func getIntegrationTestStatusFromBuildPLR(plr *tektonv1.PipelineRun) intgteststat.IntegrationTestStatus {
	var integrationTestStatus intgteststat.IntegrationTestStatus
	// when build pipeline is triggered/retriggered, we need to set integration test status to pending
	if !h.HasPipelineRunFinished(plr) && !gitops.HasOwnedAnnotationValue(plr, h.SnapshotCreationReportAnnotation, intgteststat.BuildPLRInProgress.String()) {
		integrationTestStatus = intgteststat.BuildPLRInProgress
		return integrationTestStatus
	}
	// when build pipeline fails, we need to set integreation test to canceled or failed
	if h.HasPipelineRunFinished(plr) && !h.HasPipelineRunSucceeded(plr) && !gitops.HasOwnedAnnotationValue(plr, h.SnapshotCreationReportAnnotation, intgteststat.BuildPLRFailed.String()) {
		integrationTestStatus = intgteststat.BuildPLRFailed
		return integrationTestStatus
	}
	// when build pipeline succeeds but snapshot is not created, we need to set integration test to canceled or failed
	if h.HasPipelineRunSucceeded(plr) && gitops.HasOwnedAnnotation(plr, h.CreateSnapshotAnnotationName) && !gitops.HasOwnedAnnotation(plr, tektonconsts.SnapshotNameLabel) && !gitops.HasOwnedAnnotationValue(plr, h.SnapshotCreationReportAnnotation, intgteststat.SnapshotCreationFailed.String()) {
		integrationTestStatus = intgteststat.SnapshotCreationFailed
		return integrationTestStatus
	}
	return integrationTestStatus
}

// generateIntgTestStatusDetails generates details for integrationTestStatusDetail according to build pipeline status
func generateIntgTestStatusDetails(buildPLR *tektonv1.PipelineRun, integrationTestStatus intgteststat.IntegrationTestStatus) (intgteststat.IntegrationTestStatusDetail, error) {
	details := ""
	integrationTestStatusDetail := intgteststat.IntegrationTestStatusDetail{}
	switch integrationTestStatus {
	case intgteststat.BuildPLRInProgress:
		details = fmt.Sprintf("build pipelinerun %s/%s is still in progress", buildPLR.Namespace, buildPLR.Name)
	case intgteststat.SnapshotCreationFailed:
		if failureReason, ok := gitops.AnnotationValue(buildPLR, h.CreateSnapshotAnnotationName); ok {
			details = fmt.Sprintf("build pipelinerun %s/%s succeeds but snapshot is not created due to error: %s", buildPLR.Namespace, buildPLR.Name, failureReason)
		} else {
			details = fmt.Sprintf("failed to create snapshot but can't find reason from build plr annotation %s", h.CreateSnapshotAnnotationName)
		}
	case intgteststat.BuildPLRFailed:
		details = fmt.Sprintf("build pipelinerun %s/%s failed, so that snapshot is not created. Please fix build pipelinerun failure and try again.", buildPLR.Namespace, buildPLR.Name)
	default:
		return integrationTestStatusDetail, fmt.Errorf("invalid integration Test Status: %s", integrationTestStatus.String())
	}

	integrationTestStatusDetail = intgteststat.IntegrationTestStatusDetail{
		Status:  integrationTestStatus,
		Details: details,
	}
	return integrationTestStatusDetail, nil
}

// getComponentFromLatestFlightBuildPLR get the components from the build pipelineruns which have not snapshot created for the given pr group
// according to the given pr group
func (a *Adapter) getComponentsFromLatestFlightBuildPLR(prGroup, prGroupHash string) ([]string, error) {
	var pipelineRuns *[]tektonv1.PipelineRun
	var err error
	if a.application != nil {
		pipelineRuns, err = a.loader.GetPipelineRunsWithPRGroupHashForApplication(a.context, a.client, a.pipelineRun.Namespace, prGroupHash, a.application.Name)
		if err != nil {
			a.logger.Error(err, fmt.Sprintf("Failed to get build pipelineRuns for given pr group hash %s and application %s", prGroupHash, a.application.Name))
			return nil, err
		}
	} else {
		pipelineRuns, err = a.loader.GetPipelineRunsWithPRGroupHash(a.context, a.client, a.pipelineRun.Namespace, prGroupHash)
		if err != nil {
			a.logger.Error(err, fmt.Sprintf("Failed to get build pipelineRuns for given pr group hash %s", prGroupHash))
			return nil, err
		}
	}

	var componentsFromPipelineRun []string
	for _, pipelineRun := range *pipelineRuns {
		pipelineRun := pipelineRun //G601
		// check if the build PLR is the latest existing one
		if !tekton.IsLatestBuildPipelineRunInComponent(&pipelineRun, pipelineRuns) {
			a.logger.Info(fmt.Sprintf("The build pipelineRun %s/%s with pr group %s is not the latest for its component, skipped", pipelineRun.Namespace, pipelineRun.Name, prGroup))
			continue
		}
		if gitops.HasOwnedAnnotation(&pipelineRun, tektonconsts.SnapshotNameLabel) {
			a.logger.Info(fmt.Sprintf("The build pipelineRun %s/%s with pr group %s has snapshot created, skipped", pipelineRun.Namespace, pipelineRun.Name, prGroup))
			continue
		}
		if componentName, found := keys.GetLabel(&pipelineRun, keys.BuildComponent()); found && !slices.Contains(componentsFromPipelineRun, componentName) {
			componentsFromPipelineRun = append(componentsFromPipelineRun, componentName)
		}
	}
	return componentsFromPipelineRun, nil
}

// isGroupSnapshotExpectedForBuildPLR return group context ITS if group snapshot is expected for the same pr group with the given build PLR
func (a *Adapter) isGroupSnapshotExpectedForBuildPLR(pipelineRun *tektonv1.PipelineRun, tempComponentSnapshot *applicationapiv1alpha1.Snapshot, ownerName, ownerLabel string) (bool, error) {
	prGroupHash, prGroup := gitops.GetPRGroup(pipelineRun)
	if prGroupHash == "" || prGroup == "" {
		a.logger.Error(fmt.Errorf("NotFound"), fmt.Sprintf("Failed to get PR group label/annotation from pipelineRun %s/%s", pipelineRun.Namespace, pipelineRun.Name))
		return false, fmt.Errorf("pr group label/annotation can not be found from build plr")
	}
	componentsWithOpenPRMR, err := a.getComponentsFromLatestFlightBuildPLR(prGroup, prGroupHash)
	if err != nil {
		a.logger.Error(err, fmt.Sprintf("failed to get component from build pipelineruns for pr group %s", prGroup))
		return false, err
	}
	if len(componentsWithOpenPRMR) > 1 {
		a.logger.Info(fmt.Sprintf("there is more than 1 component with open pr or mr found, so group snapshot is expected for %s: %s", ownerName, componentsWithOpenPRMR))
		return true, nil
	}

	componentsFromSnapshot, err := a.loader.GetComponentsFromSnapshotForPRGroup(a.context, a.client, pipelineRun.Namespace, prGroupHash, ownerName, ownerLabel)
	if err != nil {
		a.logger.Error(err, fmt.Sprintf("failed to get component from component snapshot for pr group %s", prGroup))
		return false, err
	}

	for _, tup := range componentsFromSnapshot {
		if slices.Contains(componentsWithOpenPRMR, tup.ComponentName) {
			a.logger.Info(fmt.Sprintf("There is in progress build pipelineRun for component %s/%s, won't check its component snapshot's pull/merge request", a.pipelineRun.Namespace, tup.ComponentName))
			continue
		}

		snapshots, err := a.loader.GetMatchingComponentSnapshotsForComponentAndPRGroupHash(a.context, a.client, pipelineRun.Namespace, tup.ComponentName, tup.ComponentVersion, prGroupHash, ownerName, ownerLabel)
		if err != nil {
			a.logger.Error(err, "Failed to fetch Snapshots for component", "component.Name", tup.ComponentName)
			return false, err
		}
		foundSnapshotWithOpenedPR, statusCode, err := a.status.FindSnapshotWithOpenedPR(a.context, snapshots, tempComponentSnapshot)
		if err != nil {
			a.logger.Error(err, "failed to find snapshot with open PR or MR", "statusCode", statusCode)
			return false, err
		}
		if foundSnapshotWithOpenedPR != nil {
			a.logger.Info("Opened PR/MR in snapshot is found")
			componentsWithOpenPRMR = append(componentsWithOpenPRMR, tup.ComponentName)
		}
	}

	if len(componentsWithOpenPRMR) < 2 {
		a.logger.Info(fmt.Sprintf("The number %d of components affected by this PR group %s is less than 2, skipping group snapshot status report for %s", len(componentsWithOpenPRMR), prGroup, ownerName))
		return false, nil
	}
	a.logger.Info(fmt.Sprintf("there is more than 1 component with open pr or mr found, so group snapshot is expected for %s: %s", ownerName, componentsWithOpenPRMR))
	return true, nil
}

func (a *Adapter) cancelAllPipelineRunsForSnapshot(snapshot *applicationapiv1alpha1.Snapshot) error {
	// get all integration pipelineruns for a snapshot
	integrationTestPipelineruns, err := a.loader.GetAllIntegrationPipelineRunsForSnapshot(a.context, a.client, snapshot)
	if err != nil {
		a.logger.Error(err, "Failed to get all integration pipelineruns for snapshot", "snapshot.Name", snapshot.Name)
		return err
	}
	if len(integrationTestPipelineruns) < 1 {
		a.logger.Info("No integrationTest pipelineruns were found for snapshot", "snapshot.Name", snapshot.Name)
		return nil
	}
	return gitops.CancelPipelineRuns(a.client, a.context, a.logger, integrationTestPipelineruns)
}

// shouldUpdateGlobalCandidateList checks if the build pipelinrun should update the global candidate list
func (a *Adapter) shouldUpdateGlobalCandidateList() bool {
	if !tekton.IsPLRCreatedByPACPushEvent(a.pipelineRun) {
		a.logger.Info("The build pipelineRun wasn't created for a single component push event, not updating the global candidate list.")
		return false
	}

	if !h.HasPipelineRunSucceeded(a.pipelineRun) {
		return false
	}

	if _, found := a.pipelineRun.Annotations[tektonconsts.PipelineRunChainsSignedAnnotation]; !found {
		a.logger.Info("Not processing the pipelineRun because it's not yet signed with Chains")
		return false
	}
	if tekton.IsBuildPLRMarkedAsAddedToGlobalCandidateList(a.pipelineRun) {
		a.logger.Info("The PipelineRun's component was previously added to the global candidate list, skipping adding it.")
		return false
	}

	// TODO: remove this whole if statement when we remove application-specific code
	// We check if the build PLR is older than the lat promoted build elsewhere for
	// ComponentGroups because it has to be done separately for every ComponentGroup
	if a.application != nil && isBuildPLROlderThanLastBuild(a.pipelineRun, a.component) {
		a.logger.Info("build pipelineRun start time is older than last built time in component annotation test.appstudio.openshift.io/lastbuilttime, won't update Global Candidate List")
		return false
	}
	return true
}

// updateGCLForBuildPLR updates global candidate list for component snapshots
func (a *Adapter) updateGCLForBuildPLR() error {
	containerImage, err := tekton.GetImagePullSpecFromPipelineRun(a.pipelineRun)
	if err != nil {
		return nil
	}

	componentSource, err := tekton.GetComponentSourceFromPipelineRun(a.pipelineRun)
	if err != nil {
		return nil
	}

	return gitops.UpdateComponentImageAndSource(a.context, a.client, a.pipelineRun, a.component, *componentSource, containerImage)
}

// isBuildPLROlderThanLastBuild will compare the build plr start time and lastBuiltTime in component annotation
func isBuildPLROlderThanLastBuild(pipelineRun *tektonv1.PipelineRun, component *applicationapiv1alpha1.Component) bool {
	componentlastBuiltTime, _ := gitops.AnnotationValue(component, gitops.BuildPipelineLastBuiltTime)
	if componentlastBuiltTime == "" {
		return false
	}
	if pipelineRun.Status.StartTime == nil {
		return false
	}
	buildStartTimeStr := pipelineRun.Status.StartTime.Unix()
	componentlastBuiltTimeInt, componentlastBuiltTimeIntErr := strconv.ParseInt(componentlastBuiltTime, 10, 64)
	if componentlastBuiltTimeIntErr != nil {
		return false
	}
	if buildStartTimeStr < componentlastBuiltTimeInt {
		return true
	}
	return false
}

func (a *Adapter) IsLatestBuildPipelineRunInComponentWithPRGroupHash(buildPlr *tektonv1.PipelineRun) (bool, error) {
	prGroupHash, _ := gitops.LabelValue(buildPlr, gitops.PRGroupHashLabel)
	prGroupName, _ := gitops.AnnotationValue(buildPlr, gitops.PRGroupAnnotation)
	pipelineRuns, err := a.loader.GetPipelineRunsWithPRGroupHash(a.context, a.client, buildPlr.Namespace, prGroupHash)
	if err != nil {
		a.logger.Error(err, fmt.Sprintf("Failed to get build pipelineRuns for given pr group hash %s", prGroupHash))
		return false, err
	}

	if tekton.IsLatestBuildPipelineRunInComponent(buildPlr, pipelineRuns) {
		return true, nil
	}

	a.logger.Info(fmt.Sprintf("The build pipelineRun %s/%s with pr group %s is not the latest for its component, skipped", buildPlr.Namespace, buildPlr.Name, prGroupName))
	return false, nil
}

// emitBuildTimingSpans emits timing spans for the build PipelineRun if not already emitted
func (a *Adapter) emitBuildTimingSpans() {
	spanContext := a.pipelineRun.Annotations[tracing.SpanContextAnnotation]
	patched, err := tracing.EmitAndMarkTimingSpans(a.context, a.pipelineRun, spanContext, "", a.client, func() (*tektonv1.PipelineRun, error) {
		return a.loader.GetPipelineRun(a.context, a.client, a.pipelineRun.Name, a.pipelineRun.Namespace)
	})
	if err != nil {
		a.logger.Error(err, "Failed to emit and mark build timing spans")
		return
	}
	if patched != nil {
		a.pipelineRun = patched
	}
}

// applyStaleReferencesStatusCondition updates StaleReferences on nudgeConfig in memory. Returns whether the condition changed.
func (a *Adapter) applyStaleReferencesStatusCondition(nudgeConfig *v1beta2.NudgeConfig, namespace string) (bool, error) {
	nudges := nudgeConfig.Spec.Nudges
	existingStatusCondition := meta.FindStatusCondition(nudgeConfig.Status.Conditions, h.StaleReferencesStatusCondition)
	if len(nudges) == 0 && existingStatusCondition != nil && existingStatusCondition.Status == metav1.ConditionFalse && nudgeConfig.Status.MissingReferences == nil {
		return false, nil
	}

	components, err := a.loader.GetAllComponentsInNamespace(a.context, a.client, namespace)
	if err != nil {
		return false, fmt.Errorf("failed to list Components in namespace %q: %w", namespace, err)
	}

	missing := h.FindMissingNudgeConfigReferences(*components, nudges)
	var newConditionStatus metav1.ConditionStatus
	var newConditionReason string
	var msg string
	var missingReferences *v1beta2.MissingReferences
	if missing.Found() {
		newConditionStatus = metav1.ConditionTrue
		newConditionReason = h.StaleReferencesDetectedReason
		msg = missing.Message(namespace)
		missingReferences = &v1beta2.MissingReferences{From: missing.From, To: missing.To}
	} else {
		newConditionStatus = metav1.ConditionFalse
		newConditionReason = h.NoStaleReferencesReason
		msg = "All Components referenced in the NudgeConfig are present, no stale references found."
	}

	staleReferencesChanged := existingStatusCondition == nil || (existingStatusCondition.Status != newConditionStatus || existingStatusCondition.Message != msg) ||
		!reflect.DeepEqual(nudgeConfig.Status.MissingReferences, missingReferences)
	nudgeConfig.Status.MissingReferences = missingReferences
	if staleReferencesChanged {
		meta.SetStatusCondition(&nudgeConfig.Status.Conditions, metav1.Condition{
			Type:    h.StaleReferencesStatusCondition,
			Status:  newConditionStatus,
			Reason:  newConditionReason,
			Message: msg,
		})
	}
	return staleReferencesChanged, nil
}

// updateNudgeConfigStatus refreshes NudgeConfig status conditions (stale references, batch defaults support).
func (a *Adapter) updateNudgeConfigStatus(nudgeConfig *v1beta2.NudgeConfig, namespace string) error {
	original := nudgeConfig.DeepCopy()

	statusChanged := h.ApplyBatchDefaultsSupportedStatusCondition(&nudgeConfig.Status.Conditions, nudgeConfig.Spec.BatchDefaults)
	staleReferencesChanged, staleErr := a.applyStaleReferencesStatusCondition(nudgeConfig, namespace)
	statusChanged = statusChanged || staleReferencesChanged

	if statusChanged {
		patch := client.MergeFrom(original)
		if err := a.client.Status().Patch(a.context, nudgeConfig, patch); err != nil {
			patchErr := fmt.Errorf("failed to patch nudge config status: %w", err)
			if staleErr != nil {
				return errors.Join(staleErr, patchErr)
			}
			return patchErr
		}
	}
	return staleErr
}
