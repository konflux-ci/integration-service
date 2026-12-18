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

package gitops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	konfluxapiv1alpha1 "github.com/konflux-ci/application-api/api/konflux/v1alpha1"
	applicationapiv1alpha1 "github.com/konflux-ci/application-api/api/v1alpha1"
	konfluxv1beta2 "github.com/konflux-ci/integration-service/api/konflux/v1beta2"
	"github.com/konflux-ci/integration-service/api/v1beta2"
	"github.com/konflux-ci/integration-service/helpers"
	"github.com/konflux-ci/integration-service/pkg/conversion"
	"github.com/konflux-ci/integration-service/pkg/keys"
	"github.com/konflux-ci/integration-service/pkg/metrics"
	tektonconsts "github.com/konflux-ci/integration-service/tekton/consts"
	"github.com/konflux-ci/operator-toolkit/metadata"
	pacv1alpha1 "github.com/openshift-pipelines/pipelines-as-code/pkg/apis/pipelinesascode/v1alpha1"
	"github.com/santhosh-tekuri/jsonschema/v5"
	tektonv1 "github.com/tektoncd/pipeline/pkg/apis/pipeline/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

const (
	// PipelinesAsCodePrefix contains the prefix applied to labels and annotations copied from Pipelines as Code resources.
	// Migration note: retained during ComponentGroup migration; remove after migration is complete.
	PipelinesAsCodePrefix = keys.PrefixPAC

	// TestLabelPrefix contains the prefix applied to labels and annotations related to testing.
	// Migration note: retained during ComponentGroup migration; remove after migration is complete.
	TestLabelPrefix = keys.PrefixTestOld

	// ReleaseLabelPrefix contains the prefix applied to to labels and annotations related to release process.
	// Migration note: retained during ComponentGroup migration; remove after migration is complete.
	ReleaseLabelPrefix = keys.PrefixRelease

	// AutoReleaseLabel contains the label that allows users to overwrite the release behaviour of Snapshots
	AutoReleaseLabel = ReleaseLabelPrefix + "/auto-release"

	// CustomLabelPrefix contains the prefix applied to custom user-defined labels and annotations.
	// Migration note: retained during ComponentGroup migration; remove after migration is complete.
	CustomLabelPrefix = keys.PrefixCustom

	// SnapshotTypeLabel contains the type of the Snapshot.
	SnapshotTypeLabel = "test.appstudio.openshift.io/type"

	// SnapshotIntegrationTestRun contains name of test we want to trigger run
	SnapshotIntegrationTestRun = "test.appstudio.openshift.io/run"

	// AppstudioLabelPrefix contains application, component, build-pipelinerun etc.
	// Migration note: retained during ComponentGroup migration; remove after migration is complete.
	AppstudioLabelPrefix = keys.PrefixAppstudio

	// SnapshotLabel contains the name of the Snapshot within appstudio
	SnapshotLabel = "appstudio.openshift.io/snapshot"

	// SnapshotTestScenarioLabel contains the name of the Snapshot test scenario.
	SnapshotTestScenarioLabel = "test.appstudio.openshift.io/scenario"

	// SnapshotTestsStatusAnnotation contains json data with test results of the particular snapshot
	SnapshotTestsStatusAnnotation = "test.appstudio.openshift.io/status"

	// (Deprecated) SnapshotPRLastUpdate contains timestamp of last time PR was updated
	SnapshotPRLastUpdate = "test.appstudio.openshift.io/pr-last-update"

	// SnapshotGitSourceRepoURLAnnotation contains URL of the git source repository (usually needed for forks)
	SnapshotGitSourceRepoURLAnnotation = "test.appstudio.openshift.io/source-repo-url"

	// PipelineAsCodeGitSourceURLAnnotation contains the source repository url information
	PipelineAsCodeGitSourceURLAnnotation = PipelinesAsCodePrefix + "/source-repo-url"

	// PipelineAsCodeSourceBranchAnnotation contains the source repository branch information
	PipelineAsCodeSourceBranchAnnotation = PipelinesAsCodePrefix + "/source-branch"

	// SnapshotStatusReportAnnotation contains metadata of tests related to status reporting to git provider
	SnapshotStatusReportAnnotation = "test.appstudio.openshift.io/git-reporter-status"

	// PRGroupAnnotation contains the pr group name
	PRGroupAnnotation = "test.appstudio.openshift.io/pr-group"

	// PRGroupHashLabel contains the pr group name in sha format
	PRGroupHashLabel = "test.appstudio.openshift.io/pr-group-sha"

	// PRGroupCreationAnnotation contains the info of groupsnapshot creation
	PRGroupCreationAnnotation = "test.appstudio.openshift.io/create-groupsnapshot-status"

	// GitReportingFailureAnnotation contains information about git reporting failures
	GitReportingFailureAnnotation = "test.appstudio.openshift.io/git-reporting-failure"

	// BuildPipelineRunResultAnnotationPrefix is the prefix for annotations derived from build PipelineRun results
	BuildPipelineRunResultAnnotationPrefix = TestLabelPrefix + "/result-"

	// BuildPipelineRunShouldReleaseAnnotation contains the SHOULD_RELEASE result from the build PipelineRun
	BuildPipelineRunShouldReleaseAnnotation = BuildPipelineRunResultAnnotationPrefix + "should-release"

	// BuildPipelineRunStartTime contains the start time of build pipelineRun
	BuildPipelineRunStartTime = "test.appstudio.openshift.io/pipelinerunstarttime"

	// BuildPipelineLastBuiltTime contains the time of the last built pipelineRun
	BuildPipelineLastBuiltTime = "test.appstudio.openshift.io/lastbuilttime"

	// IntegrationWorkflowAnnotation contains the workflow type that triggered the snapshot (push or pull-request)
	IntegrationWorkflowAnnotation = "test.appstudio.openshift.io/integration-workflow"

	// BuildPipelineRunPrefix contains the build pipeline run related labels and annotations
	// Migration note: retained during ComponentGroup migration; remove after migration is complete.
	BuildPipelineRunPrefix = keys.PrefixBuildOld

	// BuildPipelineRunFinishTimeLabel contains the build PipelineRun finish time of the Snapshot.
	BuildPipelineRunFinishTimeLabel = "test.appstudio.openshift.io/pipelinerunfinishtime"

	// GroupSnapshotInfoAnnotation contains the component snapshot info included in group snapshot
	GroupSnapshotInfoAnnotation = "test.appstudio.openshift.io/group-test-info"

	// PRStatusAnnotation contains the status of the PR
	PRStatusAnnotation = "test.appstudio.openshift.io/pr-status"

	// BuildPipelineRunNameLabel contains the build PipelineRun name
	BuildPipelineRunNameLabel = AppstudioLabelPrefix + "/build-pipelinerun"

	// ApplicationNameLabel contains the name of the application
	ApplicationNameLabel = AppstudioLabelPrefix + "/application"

	// ComponentGroupNameLabel contains the name of the ComponentGroup
	ComponentGroupNameLabel = AppstudioLabelPrefix + "/component-group"

	// SnapshotComponentType is the type of Snapshot which was created for a single component build.
	SnapshotComponentType = "component"

	// SnapshotOverrideType is the type of Snapshot which was created for override Global Candidate List.
	SnapshotOverrideType = "override"

	// SnapshotGroupType is the type of Snapshot which was created for pull request groups.
	SnapshotGroupType = "group"

	// PipelineAsCodeEventTypeLabel is the type of event which triggered the pipelinerun in build service
	PipelineAsCodeEventTypeLabel = PipelinesAsCodePrefix + "/event-type"

	// PipelineAsCodeGitProviderLabel is the git provider which triggered the pipelinerun in build service.
	PipelineAsCodeGitProviderLabel = PipelinesAsCodePrefix + "/git-provider"

	// PipelineAsCodeGitProviderAnnotation is the git provider which triggered the pipelinerun in build service.
	PipelineAsCodeGitProviderAnnotation = PipelinesAsCodePrefix + "/git-provider"

	// PipelineAsCodeSHALabel is the commit which triggered the pipelinerun in build service.
	PipelineAsCodeSHALabel = PipelinesAsCodePrefix + "/sha"

	// PipelineAsCodeURLOrgLabel is the organization for the git repo which triggered the pipelinerun in build service.
	PipelineAsCodeURLOrgLabel = PipelinesAsCodePrefix + "/url-org"

	// PipelineAsCodeURLRepositoryLabel is the git repository which triggered the pipelinerun in build service.
	PipelineAsCodeURLRepositoryLabel = PipelinesAsCodePrefix + "/url-repository"

	// PipelineAsCodeRepoURLAnnotation is the URL to the git repository which triggered the pipelinerun in build service.
	PipelineAsCodeRepoURLAnnotation = PipelinesAsCodePrefix + "/repo-url"

	// PipelineAsCodeTargetBranchAnnotation is the SHA of the git revision which triggered the pipelinerun in build service.
	PipelineAsCodeTargetBranchAnnotation = PipelinesAsCodePrefix + "/branch"

	// PipelineAsCodeInstallationIDAnnotation is the GitHub App installation ID for the git repo which triggered the pipelinerun in build service.
	PipelineAsCodeInstallationIDAnnotation = PipelinesAsCodePrefix + "/installation-id"

	// PipelineAsCodePullRequestAnnotation is the git repository's pull request identifier
	PipelineAsCodePullRequestAnnotation = PipelinesAsCodePrefix + "/pull-request"

	// PipelineAsCodePullRequestLabel is the git repository's pull request identifier which has been provided in the label for discoverability
	PipelineAsCodePullRequestLabel = PipelinesAsCodePrefix + "/pull-request"

	// PipelineAsCodeSourceProjectIDAnnotation is the source project ID for gitlab
	PipelineAsCodeSourceProjectIDAnnotation = PipelinesAsCodePrefix + "/source-project-id"

	// PipelineAsCodeTargetProjectIDAnnotation is the target project ID for gitlab
	PipelineAsCodeTargetProjectIDAnnotation = PipelinesAsCodePrefix + "/target-project-id"

	// PipelineAsCodeRepoUrlAnnotation is the target project Repo Url
	PipelineAsCodeRepoUrlAnnotation = PipelinesAsCodePrefix + "/repo-url"

	// PipelineAsCodeSHAAnnotation is the commit which triggered the pipelinerun in build service.
	PipelineAsCodeSHAAnnotation = PipelinesAsCodePrefix + "/sha"

	// PipelineAsCodePushType is the type of push event which triggered the pipelinerun in build service
	PipelineAsCodePushType = "push"

	// PipelineAsCodeGLPushType is the type of gitlab push event which triggered the pipelinerun in build service
	PipelineAsCodeGLPushType = "Push"

	// PipelineAsCodePullRequestType is the type of pull_request event which triggered the pipelinerun in build service
	PipelineAsCodePullRequestType = "pull_request"

	// PipelineAsCodeMergeRequestType is the type of merge request event which triggered the pipelinerun in build service
	PipelineAsCodeMergeRequestType = "Merge Request"

	// PipelineAsCodeGLMergeRequestType is the type of gitlab merge request event marked in label which triggered the pipelinerun in build service
	PipelineAsCodeMergeUnderscoreRequestType = "Merge_Request"

	// PipelineAsCodeRetestType is the type of retest event which triggered the pipelinerun in build service by commenting /retest
	PipelineAsCodeRetestType = "retest-all-comment"

	// IntegrationWorkflowPushValue is the value for push workflow snapshots
	IntegrationWorkflowPushValue = "push"

	// IntegrationWorkflowPullRequestValue is the value for pull request workflow snapshots
	IntegrationWorkflowPullRequestValue = "pull-request"

	// PipelineAsCodeGitHubProviderType is the git provider type for a GitHub event which triggered the pipelinerun in build service.
	PipelineAsCodeGitHubProviderType = "github"

	// PipelineAsCodeGitLabProviderType is the git provider type for a GitLab event which triggered the pipelinerun in build service.
	PipelineAsCodeGitLabProviderType = "gitlab"

	// PipelineAsCodeForgejoProviderType is the git provider type for a Forgejo event which triggered the pipelinerun in build service.
	PipelineAsCodeForgejoProviderType = "forgejo"

	// PipelineAsCodeGiteaProviderType is the git provider type for Gitea. PaC uses this when targeting Forgejo until PaC adds full Forgejo support.
	// TODO: Remove this once PaC adds full Forgejo support expected March 2026
	PipelineAsCodeGiteaProviderType = "gitea"

	// PipelineAsCodeGitHubMergeQueueBranchPrefix is the prefix added to temporary branches which are created for merge queues
	PipelineAsCodeGitHubMergeQueueBranchPrefix = "gh-readonly-queue/"

	// GitRefBranchPrefix is the git prefix denoting a reference is a branch
	GitRefBranchPrefix = "refs/heads/"

	// AppStudioTestSucceededCondition is the condition for marking if the AppStudio Tests succeeded for the Snapshot.
	AppStudioTestSucceededCondition = "AppStudioTestSucceeded"

	// LegacyTestSucceededCondition is the condition for marking if the AppStudio Tests succeeded for the Snapshot.
	LegacyTestSucceededCondition = "HACBSStudioTestSucceeded"

	// AppStudioIntegrationStatusCondition is the condition for marking the AppStudio integration status of the Snapshot.
	AppStudioIntegrationStatusCondition = "AppStudioIntegrationStatus"

	// LegacyIntegrationStatusCondition is the condition for marking the AppStudio integration status of the Snapshot.
	LegacyIntegrationStatusCondition = "HACBSIntegrationStatus"

	// SnapshotAutoReleasedCondition is the condition for marking if Snapshot was auto-released released with AppStudio.
	SnapshotAutoReleasedCondition = "AutoReleased"

	// ParentSnapshotsCreatedCondition is the condition marking whether snapshots for all parent ComponentGroups for the
	// ComponentGroup that the snapshot belongs to have been created
	ParentSnapshotsCreatedCondition = "ParentSnapshotsCreated"

	// SnapshotSupersededMessage is the AutoReleased condition message when
	// an older Snapshot is skipped by a newer Snapshot for the same Application.
	SnapshotSupersededMessage = "Released in newer Snapshot"

	// SnapshotAddedToGlobalCandidateListCondition is the condition for marking if Snapshot's component was added to
	// the global candidate list.
	SnapshotAddedToGlobalCandidateListCondition = "AddedToGlobalCandidateList"

	// AppStudioTestSucceededConditionSatisfied is the reason that's set when the AppStudio tests succeed.
	AppStudioTestSucceededConditionSatisfied = "Passed"

	// AppStudioTestSucceededConditionFailed is the reason that's set when the AppStudio tests fail.
	AppStudioTestSucceededConditionFailed = "Failed"

	// AppStudioIntegrationStatusCanceled is the reason that's set when the AppStudio tests cancel because of being superseded by newer Snapshot.
	AppStudioIntegrationStatusCanceled = "Canceled"

	// AppStudioIntegrationStatusInvalid is the reason that's set when the AppStudio integration gets into an invalid state.
	AppStudioIntegrationStatusInvalid = "Invalid"

	// AppStudioIntegrationStatusErrorOccured is the reason that's set when the AppStudio integration gets into an error state.
	AppStudioIntegrationStatusErrorOccured = "ErrorOccured"

	// AppStudioIntegrationStatusInProgress is the reason that's set when the AppStudio tests gets into an in progress state.
	AppStudioIntegrationStatusInProgress = "InProgress"

	// AppStudioIntegrationStatusFinished is the reason that's set when the AppStudio tests finish.
	AppStudioIntegrationStatusFinished = "Finished"

	// AppStudioIntegrationStatusCancelled is the reason that's set when the AppStudio tests pipelinerun gets cancelled.
	AppStudioIntegrationStatusCancelled = "CancelledRunFinally"

	// PRGroupCancelledAnnotation helps track PipelineRuns that were stopped before completion.
	PRGroupCancelledAnnotation = PipelinesAsCodePrefix + "/cancelled"

	// IntegrationTestStatusPendingGithub is the status reported to github when integration test is in a queue
	IntegrationTestStatusPendingGithub = "pending"

	// IntegrationTestStatusSuccessGithub is the status reported to github when integration test succeed
	IntegrationTestStatusSuccessGithub = "success"

	// IntegrationTestStatusFailureGithub is the status reported to github when integration test fail
	IntegrationTestStatusFailureGithub = "failure"

	// IntegrationTestStatusErrorGithub is the status reported to github when integration test experience error
	IntegrationTestStatusErrorGithub = "error"

	// IntegrationTestStatusInProgressGithub is the status reported to github when integration test is in progress
	IntegrationTestStatusInProgressGithub = "in_progress"

	// IntegrationTestStatusCancelledGithub is the status reported to github when integration test is cancelled
	IntegrationTestStatusCancelledGithub = "cancelled"

	// IntegrationTestStatusNeutralGithub is the status reported to github when integration test is neutral
	IntegrationTestStatusNeutralGithub = "neutral"

	// ComponentNameForGroupSnapshot is the component name used for group snapshots
	ComponentNameForGroupSnapshot = "pr group"

	// FailedToCreateGroupSnapshotMsg is the message when group snapshot creation fails
	FailedToCreateGroupSnapshotMsg = "Failed to create group snapshot for pr group"

	// GroupSnapshotCreationFailureReported is the message when group snapshot creation failure is reported to git provider
	GroupSnapshotCreationFailureReported = "group snapshot creation failure is reported to git provider"

	// Annotation that tells the integration service to skip checks for whether a build or snapshot is superseded
	IgnoreSupersessionAnnotation = TestLabelPrefix + "/ignore-supersession"

	// PRStatusMerged indicates that the PR has been merged
	PRStatusMerged = "merged"

	// Success is the success status value
	Success = "Success"

	// AddedToGlobalCandidateListAnnotation is the annotation for marking if Snapshot/build PLR's component was added to the global candidate list.
	AddedToGlobalCandidateListAnnotation = "test.appstudio.openshift.io/added-to-global-candidate-list"

	// GitCommentPolicyAnnotation is the annotation to control git comment policy for the component
	GitCommentPolicyAnnotation = "test.appstudio.openshift.io/comment_strategy"
	// GitCommentPolicyAllDisabled is the value to disable all test comments for the component got pac repository
	GitCommentPolicyAllDisabled = "disable_all"

	// ChildSnapshotAnnotation is used in nested snapshots. Denotes the name of the child snapshot whose creation triggered the creation of the snapshot
	// on which the annotation is set
	ChildSnapshotAnnotation = TestLabelPrefix + "/child-snapshot"
)

// SnapshotComponentLabel contains the name of the updated Snapshot component - it should match the pipeline label.
var SnapshotComponentLabel = tektonconsts.ComponentNameLabel

// SnapshotComponentVersionLabel is the Version of build snapshot component's version.
var SnapshotComponentVersionLabel = tektonconsts.PipelineRunComponentVersionLabel

const (
	// maxPrefixLength is the maximum length of the prefix for the snapshot name
	// When a suffix is used for collision handling, reduce by 3 to accommodate the 2-char suffix and extra dash
	// Format: {prefix}-{YYYYMMDD}-{HHMMSS}-{mmm}[-{suffix}]
	// Without suffix: 43 + 1 + 8 + 1 + 6 + 1 + 3 = 63 chars
	// With suffix: 40 + 1 + 8 + 1 + 6 + 1 + 3 + 1 + 2 = 63 chars
	maxPrefixLength           = 43
	maxPrefixLengthWithSuffix = 40 // 43 - 3 (2 for suffix + 1 for extra dash)
)

// ComponentSnapshotInfo contains data about the component snapshots' info in group snapshot
type ComponentSnapshotInfo struct {
	// Namespace
	Namespace string `json:"namespace"`
	// Component name
	Component string `json:"component"`
	// The build PLR name building the container image triggered by pull request
	BuildPipelineRun string `json:"buildPipelineRun"`
	// The built component snapshot from build PLR
	Snapshot string `json:"snapshot"`
	// The repo url for each component
	RepoUrl string `json:"repoUrl"`
	// Pull/Merge request number for updated component
	PullRequestNumber string `json:"pullRequestNumber"`
	// Version of the component
	Version string `json:"version"`
}

// AddedToGlobalCandidateListStatus contains the information which will be added to build PLR or override snapshot about updating GCL
type AddedToGlobalCandidateListStatus struct {
	// Result for AddedToGlobalCandidateList
	Result bool `json:"result"`
	// Reason for AddedToGlobalCandidateList result
	Reason string `json:"reason"`
	// LastUpdatedTime for AddedToGlobalCandidateList
	LastUpdatedTime string `json:"lastupdatedtime"`
}

const componentSnapshotInfosSchema = `{
	"$schema": "http://json-schema.org/draft/2020-12/schema#",
	"type":  "array",
	"items": {
	  "type": "object",
      "properties": {
        "namespace": {
          "type": "string"
        },
        "component": {
          "type": "string"
        },
        "buildPipelineRun": {
          "type": "string"
        },
        "snapshot": {
          "type": "string"
        },
        "repoUrl": {
          "type": "string"
        },
        "pullRequestNumber": {
          "type": "string"
        },
        "version": {
          "type": "string"
        }
      },
	  "required": ["namespace", "component", "buildPipelineRun", "snapshot"]
	}
  }`

// IsSnapshotMarkedAsPassed returns true if snapshot is marked as passed
func IsSnapshotMarkedAsPassed(snapshot *applicationapiv1alpha1.Snapshot) bool {
	return IsSnapshotStatusConditionSet(snapshot, AppStudioTestSucceededCondition, metav1.ConditionTrue, "")
}

// PatchSnapshotStatus routes a status subresource patch to the correct apiGroup based on the
// canonical Snapshot's origin (recorded in its TypeMeta during read-conversion). When the Snapshot
// originated from konflux-ci.dev both the before (base) and after (desired) states are converted to
// the konflux-ci.dev type before patching; otherwise the appstudio.redhat.com object is patched as
// before. after is updated in place with the server's resourceVersion so callers observe the write.
// TODO: remove when we remove support for the old apiGroup
func PatchSnapshotStatus(ctx context.Context, adapterClient client.Client, before, after *applicationapiv1alpha1.Snapshot) error {
	if conversion.IsKonfluxSnapshot(after) {
		konfluxBefore := conversion.ConvertSnapshotOldToNew(*before)
		konfluxAfter := conversion.ConvertSnapshotOldToNew(*after)
		patch := client.MergeFrom(&konfluxBefore)
		if err := adapterClient.Status().Patch(ctx, &konfluxAfter, patch); err != nil {
			return err
		}
		after.ResourceVersion = konfluxAfter.ResourceVersion
		return nil
	}
	patch := client.MergeFrom(before)
	return adapterClient.Status().Patch(ctx, after, patch)
}

// PatchSnapshot routes a metadata (label/annotation/ownerReference) patch to the correct apiGroup
// based on the canonical Snapshot's origin. See PatchSnapshotStatus for the routing details.
// TODO: remove when we remove support for the old apiGroup
func PatchSnapshot(ctx context.Context, adapterClient client.Client, before, after *applicationapiv1alpha1.Snapshot) error {
	if conversion.IsKonfluxSnapshot(after) {
		konfluxBefore := conversion.ConvertSnapshotOldToNew(*before)
		konfluxAfter := conversion.ConvertSnapshotOldToNew(*after)
		patch := client.MergeFrom(&konfluxBefore)
		if err := adapterClient.Patch(ctx, &konfluxAfter, patch); err != nil {
			return err
		}
		after.ResourceVersion = konfluxAfter.ResourceVersion
		return nil
	}
	patch := client.MergeFrom(before)
	return adapterClient.Patch(ctx, after, patch)
}

// MarkSnapshotAsPassed updates the AppStudio Test succeeded condition for the Snapshot to passed.
// If the patch command fails, an error will be returned.
func MarkSnapshotAsPassed(ctx context.Context, adapterClient client.Client, snapshot *applicationapiv1alpha1.Snapshot, message string) error {
	before := snapshot.DeepCopy()
	condition := metav1.Condition{
		Type:    AppStudioTestSucceededCondition,
		Status:  metav1.ConditionTrue,
		Reason:  AppStudioTestSucceededConditionSatisfied,
		Message: message,
	}
	meta.SetStatusCondition(&snapshot.Status.Conditions, condition)

	err := PatchSnapshotStatus(ctx, adapterClient, before, snapshot)
	if err != nil {
		return err
	}

	snapshotCompletionTime := &metav1.Time{Time: time.Now()}
	go metrics.RegisterCompletedSnapshot(condition.Type, condition.Reason, snapshot.GetCreationTimestamp(), snapshotCompletionTime)
	return nil
}

// IsSnapshotMarkedAsFailed returns true if snapshot is marked as failed
func IsSnapshotMarkedAsFailed(snapshot *applicationapiv1alpha1.Snapshot) bool {
	return IsSnapshotStatusConditionSet(snapshot, AppStudioTestSucceededCondition, metav1.ConditionFalse, "")
}

// MarkSnapshotAsFailed updates the AppStudio Test succeeded condition for the Snapshot to failed.
// If the patch command fails, an error will be returned.
func MarkSnapshotAsFailed(ctx context.Context, adapterClient client.Client, snapshot *applicationapiv1alpha1.Snapshot, message string) error {
	before := snapshot.DeepCopy()
	condition := metav1.Condition{
		Type:    AppStudioTestSucceededCondition,
		Status:  metav1.ConditionFalse,
		Reason:  AppStudioTestSucceededConditionFailed,
		Message: message,
	}
	meta.SetStatusCondition(&snapshot.Status.Conditions, condition)

	err := PatchSnapshotStatus(ctx, adapterClient, before, snapshot)
	if err != nil {
		return err
	}

	snapshotCompletionTime := &metav1.Time{Time: time.Now()}
	go metrics.RegisterCompletedSnapshot(condition.Type, condition.Reason, snapshot.GetCreationTimestamp(), snapshotCompletionTime)
	return nil
}

// MarkSnapshotAsCanceled updates the AppStudio Test canceled condition for the Snapshot to 'Canceled'.
// If the patch command fails, an error will be returned.
func MarkSnapshotAsCanceled(ctx context.Context, adapterClient client.Client, snapshot *applicationapiv1alpha1.Snapshot, message string) error {
	before := snapshot.DeepCopy()
	condition := metav1.Condition{
		Type:    AppStudioIntegrationStatusCondition,
		Status:  metav1.ConditionTrue,
		Reason:  AppStudioIntegrationStatusCanceled,
		Message: message,
	}
	meta.SetStatusCondition(&snapshot.Status.Conditions, condition)

	err := PatchSnapshotStatus(ctx, adapterClient, before, snapshot)
	if err != nil {
		return err
	}

	snapshotCompletionTime := &metav1.Time{Time: time.Now()}
	go metrics.RegisterCompletedSnapshot(condition.Type, condition.Reason, snapshot.GetCreationTimestamp(), snapshotCompletionTime)
	return nil
}

// IsSnapshotMarkedAsCanceled returns true if snapshot is marked as AppStudioIntegrationStatusCanceled
func IsSnapshotMarkedAsCanceled(snapshot *applicationapiv1alpha1.Snapshot) bool {
	return IsSnapshotStatusConditionSet(snapshot, AppStudioIntegrationStatusCondition, metav1.ConditionTrue, AppStudioIntegrationStatusCanceled)
}

// MarkSnapshotAsInvalid updates the AppStudio integration status condition for the Snapshot to invalid.
// If the patch command fails, an error will be returned.
func MarkSnapshotAsInvalid(ctx context.Context, adapterClient client.Client, snapshot *applicationapiv1alpha1.Snapshot, message string) error {
	before := snapshot.DeepCopy()
	SetSnapshotIntegrationStatusAsInvalid(snapshot, message)
	err := PatchSnapshotStatus(ctx, adapterClient, before, snapshot)
	if err != nil {
		return err
	}

	return nil
}

// IsSnapshotMarkedAsInvalid returns true if snapshot is marked as failed
func IsSnapshotMarkedAsInvalid(snapshot *applicationapiv1alpha1.Snapshot) bool {
	return IsSnapshotStatusConditionSet(snapshot, AppStudioIntegrationStatusCondition, metav1.ConditionFalse, AppStudioIntegrationStatusInvalid)
}

// SetSnapshotIntegrationStatusAsInvalid sets the AppStudio integration status condition for the Snapshot to invalid.
func SetSnapshotIntegrationStatusAsInvalid(snapshot *applicationapiv1alpha1.Snapshot, message string) {
	condition := metav1.Condition{
		Type:    AppStudioIntegrationStatusCondition,
		Status:  metav1.ConditionFalse,
		Reason:  AppStudioIntegrationStatusInvalid,
		Message: message,
	}
	meta.SetStatusCondition(&snapshot.Status.Conditions, condition)
	go metrics.RegisterInvalidSnapshot(AppStudioIntegrationStatusCondition, AppStudioIntegrationStatusInvalid)
}

// SetSnapshotIntegrationStatusAsError sets the AppStudio integration status condition for the Snapshot to error.
func SetSnapshotIntegrationStatusAsError(snapshot *applicationapiv1alpha1.Snapshot, message string) {
	condition := metav1.Condition{
		Type:    AppStudioIntegrationStatusCondition,
		Status:  metav1.ConditionFalse,
		Reason:  AppStudioIntegrationStatusErrorOccured,
		Message: message,
	}
	meta.SetStatusCondition(&snapshot.Status.Conditions, condition)
}

// MarkSnapshotIntegrationStatusAsInProgress sets the AppStudio integration status condition for the Snapshot to In Progress.
func MarkSnapshotIntegrationStatusAsInProgress(ctx context.Context, adapterClient client.Client, snapshot *applicationapiv1alpha1.Snapshot, message string) error {
	log := log.FromContext(ctx)
	before := snapshot.DeepCopy()
	meta.SetStatusCondition(&snapshot.Status.Conditions, metav1.Condition{
		Type:    AppStudioIntegrationStatusCondition,
		Status:  metav1.ConditionUnknown,
		Reason:  AppStudioIntegrationStatusInProgress,
		Message: message,
	})
	err := PatchSnapshotStatus(ctx, adapterClient, before, snapshot)
	if err != nil {
		return err
	}

	snapshotInProgressTime := &metav1.Time{Time: time.Now()}
	if finishTime, found := LabelValue(snapshot, BuildPipelineRunFinishTimeLabel); found {
		buildPipelineRunFinishTimeStr := finishTime
		buildPipelineRunFinishTimeInt, _ := strconv.ParseInt(buildPipelineRunFinishTimeStr, 10, 64)
		buildPipelineRunFinishTime := time.Unix(buildPipelineRunFinishTimeInt, 0)
		buildPipelineRunFinishTimeMeta := &metav1.Time{Time: buildPipelineRunFinishTime}

		duration := snapshotInProgressTime.Sub(buildPipelineRunFinishTimeMeta.Time)
		pipelineRunName, _ := LabelValue(snapshot, BuildPipelineRunNameLabel)
		log.Info("Integration Service Response time (integration_svc_response_seconds)",
			"snapshot.name", snapshot.Name,
			"pipelinerun.name", pipelineRunName,
			"duration", duration,
		)
		go metrics.RegisterIntegrationResponse(duration)
	}
	return nil
}

// PrepareToRegisterIntegrationPipelineRunStarted is to do preparation before calling RegisterPipelineRunStarted
// Don't use this function for PLR re-runs
func PrepareToRegisterIntegrationPipelineRunStarted(snapshot *applicationapiv1alpha1.Snapshot) {
	pipelineRunStartTime := &metav1.Time{Time: time.Now()}
	go metrics.RegisterPipelineRunStarted(snapshot.GetCreationTimestamp(), pipelineRunStartTime)
}

// MarkSnapshotIntegrationStatusAsFinished sets the AppStudio integration status condition for the Snapshot to Finished.
func MarkSnapshotIntegrationStatusAsFinished(ctx context.Context, adapterClient client.Client, snapshot *applicationapiv1alpha1.Snapshot, message string) error {
	before := snapshot.DeepCopy()
	condition := metav1.Condition{
		Type:    AppStudioIntegrationStatusCondition,
		Status:  metav1.ConditionTrue,
		Reason:  AppStudioIntegrationStatusFinished,
		Message: message,
	}
	meta.SetStatusCondition(&snapshot.Status.Conditions, condition)

	err := PatchSnapshotStatus(ctx, adapterClient, before, snapshot)
	if err != nil {
		return err
	}

	return nil
}

// IsSnapshotNotStarted checks if the AppStudio Integration Status condition is not in progress status.
func IsSnapshotNotStarted(snapshot *applicationapiv1alpha1.Snapshot) bool {
	condition := meta.FindStatusCondition(snapshot.Status.Conditions, AppStudioIntegrationStatusCondition)
	if condition == nil {
		condition = meta.FindStatusCondition(snapshot.Status.Conditions, LegacyIntegrationStatusCondition)
	}
	if condition == nil || condition.Reason != AppStudioIntegrationStatusInProgress {
		return true
	}
	return false
}

// IsSnapshotError if the AppStudio Integration Status condition is in ErrorOcurred status.
func IsSnapshotError(snapshot *applicationapiv1alpha1.Snapshot) bool {
	condition := meta.FindStatusCondition(snapshot.Status.Conditions, AppStudioIntegrationStatusCondition)
	if condition == nil {
		condition = meta.FindStatusCondition(snapshot.Status.Conditions, LegacyIntegrationStatusCondition)
	}
	if condition.Reason == AppStudioIntegrationStatusErrorOccured {
		return true
	}
	return false
}

// IsSnapshotValid checks if the AppStudio Integration Status condition is not invalid.
func IsSnapshotValid(snapshot *applicationapiv1alpha1.Snapshot) bool {
	condition := meta.FindStatusCondition(snapshot.Status.Conditions, AppStudioIntegrationStatusCondition)
	if condition == nil {
		condition = meta.FindStatusCondition(snapshot.Status.Conditions, LegacyIntegrationStatusCondition)
	}
	if condition == nil || condition.Reason != AppStudioIntegrationStatusInvalid {
		return true
	}
	return false
}

// IsSnapshotIntegrationStatusMarkedAsFinished returns true if snapshot is marked as finished or canceled
func IsSnapshotIntegrationStatusMarkedAsFinished(snapshot *applicationapiv1alpha1.Snapshot) bool {
	return IsSnapshotStatusConditionSet(snapshot, AppStudioIntegrationStatusCondition, metav1.ConditionTrue, AppStudioIntegrationStatusFinished) || IsSnapshotStatusConditionSet(snapshot, AppStudioIntegrationStatusCondition, metav1.ConditionTrue, AppStudioIntegrationStatusCanceled)
}

// IsSnapshotStatusConditionSet checks if the condition with the conditionType in the status of Snapshot has been marked as the conditionStatus and reason.
func IsSnapshotStatusConditionSet(snapshot *applicationapiv1alpha1.Snapshot, conditionType string, conditionStatus metav1.ConditionStatus, reason string) bool {
	condition := meta.FindStatusCondition(snapshot.Status.Conditions, conditionType)
	if condition == nil && conditionType == AppStudioTestSucceededCondition {
		condition = meta.FindStatusCondition(snapshot.Status.Conditions, LegacyTestSucceededCondition)
	}
	if condition == nil && conditionType == AppStudioIntegrationStatusCondition {
		condition = meta.FindStatusCondition(snapshot.Status.Conditions, LegacyIntegrationStatusCondition)
	}
	if condition == nil || condition.Status != conditionStatus {
		return false
	}
	if reason != "" && reason != condition.Reason {
		return false
	}
	return true
}

// IsSnapshotMarkedAsAutoReleased returns true if snapshot is marked as deployed to root environments
func IsSnapshotMarkedAsAutoReleased(snapshot *applicationapiv1alpha1.Snapshot) bool {
	return IsSnapshotStatusConditionSet(snapshot, SnapshotAutoReleasedCondition, metav1.ConditionTrue, "")
}

// MarkSnapshotAsAutoReleased updates the SnapshotAutoReleasedCondition for the Snapshot to 'AutoReleased'.
// If the patch command fails, an error will be returned.
func MarkSnapshotAsAutoReleased(ctx context.Context, adapterClient client.Client, snapshot *applicationapiv1alpha1.Snapshot, message string) error {
	before := snapshot.DeepCopy()
	condition := metav1.Condition{
		Type:    SnapshotAutoReleasedCondition,
		Status:  metav1.ConditionTrue,
		Reason:  "AutoReleased",
		Message: message,
	}
	meta.SetStatusCondition(&snapshot.Status.Conditions, condition)

	err := PatchSnapshotStatus(ctx, adapterClient, before, snapshot)
	if err != nil {
		return err
	}

	return nil
}

func ParentSnapshotsCreated(snapshot *applicationapiv1alpha1.Snapshot) bool {
	return IsSnapshotStatusConditionSet(snapshot, ParentSnapshotsCreatedCondition, metav1.ConditionTrue, "")
}

func SetParentSnapshotsCreatedCondition(snapshot *applicationapiv1alpha1.Snapshot, status metav1.ConditionStatus, reason, message string) {
	condition := metav1.Condition{
		Type:    ParentSnapshotsCreatedCondition,
		Status:  status,
		Reason:  reason,
		Message: message,
	}
	meta.SetStatusCondition(&snapshot.Status.Conditions, condition)
}

func AddParentSnapshotDataToSnapshotStatus(snapshot *applicationapiv1alpha1.Snapshot, created bool, parentCG, parentSnapshot, message string) {
	if snapshot.Status.ParentSnapshots == nil {
		snapshot.Status.ParentSnapshots = make(map[string]applicationapiv1alpha1.ParentSnapshotData)
	}
	snapshot.Status.ParentSnapshots[parentCG] = applicationapiv1alpha1.ParentSnapshotData{
		Created: created,
		Name:    parentSnapshot,
		Message: message,
	}
}

// IsSnapshotMarkedAsAddedToGlobalCandidateList returns true if snapshot's AddedToGlobalCandidateListAnnotation result is marked as true to global candidate list
func IsSnapshotMarkedAsAddedToGlobalCandidateList(snapshot *applicationapiv1alpha1.Snapshot) bool {
	annotationValue, ok := AnnotationValue(snapshot, AddedToGlobalCandidateListAnnotation)
	if !ok || annotationValue == "" {
		return false
	}

	var addedToGlobalCandidateListStatus AddedToGlobalCandidateListStatus
	if err := json.Unmarshal([]byte(annotationValue), &addedToGlobalCandidateListStatus); err != nil {
		return false
	}
	return addedToGlobalCandidateListStatus.Result
}

// IsSnapshotMarkedAsAddedToGlobalCandidateList_Legacy is old way to track GCL update status by checking statusCondition and returns true if snapshot's component is marked as added to global candidate list
func IsSnapshotMarkedAsAddedToGlobalCandidateList_Legacy(snapshot *applicationapiv1alpha1.Snapshot) bool {
	return IsSnapshotStatusConditionSet(snapshot, SnapshotAddedToGlobalCandidateListCondition, metav1.ConditionTrue, "")
}

// MarkSnapshotAsAddedToGlobalCandidateList updates the AddedToGlobalCandidateListAnnotation for the Snapshot.
// If the patch command fails, an error will be returned.
func MarkSnapshotAsAddedToGlobalCandidateList(ctx context.Context, adapterClient client.Client, snapshot *applicationapiv1alpha1.Snapshot, message string) error {
	return AnnotateSnapshot(ctx, snapshot, AddedToGlobalCandidateListAnnotation, message, adapterClient)
}

// ValidateImageDigest checks if image url contains valid digest, return error if check fails
func ValidateImageDigest(imageUrl string) error {
	_, err := name.NewDigest(imageUrl)
	return err
}

// HaveGitSource checks if snapshotComponent contains non-empty source.git field
// and have both url and revision fields defined
func HaveGitSource(snapshotComponent applicationapiv1alpha1.SnapshotComponent) bool {
	return reflect.ValueOf(snapshotComponent.Source).IsValid() && snapshotComponent.Source.GitSource != nil &&
		snapshotComponent.Source.GitSource.Revision != "" && snapshotComponent.Source.GitSource.URL != ""
}

// HaveGitSourceInComponent checks if component contains non-empty source.git field
// and have both url and revision fields defined
func HaveGitSourceInComponent(component applicationapiv1alpha1.Component) bool {
	return reflect.ValueOf(component.Spec.Source).IsValid() && component.Spec.Source.GitSource != nil &&
		component.Spec.Source.GitSource.Revision != "" && component.Spec.Source.GitSource.URL != ""
}

// HaveAppStudioTestsFinished checks if the AppStudio tests have finished by checking if the AppStudio Test Succeeded condition is set.
func HaveAppStudioTestsFinished(snapshot *applicationapiv1alpha1.Snapshot) bool {
	statusCondition := meta.FindStatusCondition(snapshot.Status.Conditions, AppStudioTestSucceededCondition)
	if statusCondition == nil {
		statusCondition = meta.FindStatusCondition(snapshot.Status.Conditions, LegacyTestSucceededCondition)
		return statusCondition != nil && statusCondition.Status != metav1.ConditionUnknown
	}
	return statusCondition != nil && statusCondition.Status != metav1.ConditionUnknown
}

// HaveAppStudioTestsSucceeded checks if the AppStudio tests have finished by checking if the AppStudio Test Succeeded condition is set.
func HaveAppStudioTestsSucceeded(snapshot *applicationapiv1alpha1.Snapshot) bool {
	if meta.FindStatusCondition(snapshot.Status.Conditions, AppStudioTestSucceededCondition) == nil {
		return meta.IsStatusConditionTrue(snapshot.Status.Conditions, LegacyTestSucceededCondition)
	}

	return meta.IsStatusConditionTrue(snapshot.Status.Conditions, AppStudioTestSucceededCondition)
}

// GetTestSucceededCondition checks status of tests on the snapshot
func GetTestSucceededCondition(snapshot *applicationapiv1alpha1.Snapshot) (condition *metav1.Condition, ok bool) {
	condition = meta.FindStatusCondition(snapshot.Status.Conditions, AppStudioTestSucceededCondition)
	if condition == nil {
		condition = meta.FindStatusCondition(snapshot.Status.Conditions, LegacyTestSucceededCondition)
	}

	ok = (condition != nil && condition.Status != metav1.ConditionUnknown)
	return
}

// GetAppStudioTestsFinishedTime finds the timestamp of tests succeeded condition
func GetAppStudioTestsFinishedTime(snapshot *applicationapiv1alpha1.Snapshot) (metav1.Time, bool) {
	condition, ok := GetTestSucceededCondition(snapshot)
	if ok {
		return condition.LastTransitionTime, true
	}
	return metav1.Time{}, false
}

// CanSnapshotBePromoted checks if the Snapshot in question can be promoted for deployment and release.
func CanSnapshotBePromoted(snapshot *applicationapiv1alpha1.Snapshot) (bool, []string) {
	canBePromoted := true
	reasons := make([]string, 0)
	if !HaveAppStudioTestsFinished(snapshot) {
		canBePromoted = false
		reasons = append(reasons, "the Snapshot has not yet finished testing")
	} else {
		if !HaveAppStudioTestsSucceeded(snapshot) {
			canBePromoted = false
			reasons = append(reasons, "the Snapshot hasn't passed all required integration tests")
		}
		if !IsSnapshotValid(snapshot) {
			canBePromoted = false
			reasons = append(reasons, "the Snapshot is invalid")
		}
		if !IsSnapshotCreatedByPACPushEvent(snapshot) {
			canBePromoted = false
			reasons = append(reasons, "the Snapshot was created for a PaC pull request event")
		}
		if IsSnapshotAutoReleaseDisabled(snapshot) {
			canBePromoted = false
			reasons = append(reasons, fmt.Sprintf("the Snapshot '%s' label is 'false'", AutoReleaseLabel))
		}
		if IsGroupSnapshot(snapshot) {
			canBePromoted = false
			reasons = append(reasons, "the Snapshot is group snapshot")
		}
	}
	return canBePromoted, reasons
}

// NewSnapshot creates a new snapshot based on the supplied application and components
// TODO: Remove this function once application model is fully deprecated [APPLICATION] - a matching function which supports ComponentGroups is located in the snapshot package
func NewSnapshot(application *applicationapiv1alpha1.Application, snapshotComponents *[]applicationapiv1alpha1.SnapshotComponent) *applicationapiv1alpha1.Snapshot {
	// Use fallback timestamp (current time) - will be overridden in prepareSnapshotForPipelineRun
	// if BuildPipelineRunStartTime is available
	fallbackTimestamp := time.Now().UnixMilli()

	snapshot := &applicationapiv1alpha1.Snapshot{
		ObjectMeta: metav1.ObjectMeta{
			Name:      GenerateSnapshotNameWithTimestamp(application.Name, fallbackTimestamp),
			Namespace: application.Namespace,
		},
		Spec: applicationapiv1alpha1.SnapshotSpec{
			Application: application.Name,
			Components:  *snapshotComponents,
		},
	}
	return snapshot
}

// CompareSnapshots compares two Snapshots and returns boolean true if their images match exactly.
func CompareSnapshots(expectedSnapshot *applicationapiv1alpha1.Snapshot, foundSnapshot *applicationapiv1alpha1.Snapshot) bool {
	// Check if the snapshots are created by the same event type
	if !IsSnapshotCreatedBySamePACEvent(expectedSnapshot, foundSnapshot) {
		return false
	}
	// If the number of components doesn't match, we immediately know that the snapshots are not equal.
	if len(expectedSnapshot.Spec.Components) != len(foundSnapshot.Spec.Components) {
		return false
	}

	// Check if all Component information matches, including the containerImage status field
	for _, expectedSnapshotComponent := range expectedSnapshot.Spec.Components {
		foundImage := false
		for _, foundSnapshotComponent := range foundSnapshot.Spec.Components {
			if reflect.DeepEqual(expectedSnapshotComponent, foundSnapshotComponent) {
				foundImage = true
				break
			}
		}
		if !foundImage {
			return false
		}
	}

	return true
}

func IsSnapshotCreatedByPACMergeQueueEvent(snapshot *applicationapiv1alpha1.Snapshot) bool {
	if branch, found := AnnotationValue(snapshot, PipelineAsCodeSourceBranchAnnotation); found {
		if strings.HasPrefix(strings.TrimPrefix(branch, GitRefBranchPrefix), PipelineAsCodeGitHubMergeQueueBranchPrefix) {
			return true
		}
	}
	return false
}

// IsSnapshotCreatedByPACPushEvent checks whether a Snapshot should follow
// the push integration workflow (vs pull_request).
func IsSnapshotCreatedByPACPushEvent(snapshot *applicationapiv1alpha1.Snapshot) bool {
	if IsSnapshotCreatedByPACMergeQueueEvent(snapshot) || IsGroupSnapshot(snapshot) {
		return false
	}
	eventType, _ := LabelValue(snapshot, PipelineAsCodeEventTypeLabel)
	targetBranch, _ := AnnotationValue(snapshot, PipelineAsCodeTargetBranchAnnotation)
	sourceBranch, _ := AnnotationValue(snapshot, PipelineAsCodeSourceBranchAnnotation)
	return HasOwnedLabelValue(snapshot, PipelineAsCodeEventTypeLabel, PipelineAsCodePushType) ||
		HasOwnedLabelValue(snapshot, PipelineAsCodeEventTypeLabel, PipelineAsCodeGLPushType) ||
		!HasOwnedLabel(snapshot, PipelineAsCodeEventTypeLabel) ||
		!HasOwnedLabel(snapshot, PipelineAsCodePullRequestAnnotation) ||
		helpers.IsPACPushStyleGitOpsComment(eventType, targetBranch, sourceBranch)
}

// IsSnapshotAutoReleaseDisabled checks if a snapshot has a AutoReleaseLabel label and if its value is "false"
func IsSnapshotAutoReleaseDisabled(snapshot *applicationapiv1alpha1.Snapshot) bool {
	return HasOwnedLabelValue(snapshot, AutoReleaseLabel, "false")
}

// IsSnapshotCreatedBySamePACEvent checks if the two snapshot are created by the same PAC event
// or they don't have event type
func IsSnapshotCreatedBySamePACEvent(snapshot1, snapshot2 *applicationapiv1alpha1.Snapshot) bool {
	value1, ok1 := LabelValue(snapshot1, PipelineAsCodeEventTypeLabel)
	value2, ok2 := LabelValue(snapshot2, PipelineAsCodeEventTypeLabel)
	// if label exists and two snapshots have the same value
	if ok1 && ok2 && value1 == value2 {
		return true
	}
	// if label doesn't exist in two snapshot
	if !ok1 && !ok2 {
		return true
	}
	return false
}

// asCanonicalSnapshot normalizes a client.Object into the canonical appstudio.redhat.com Snapshot
// type used internally. It accepts both appstudio.redhat.com and konflux-ci.dev Snapshot objects,
// converting the latter. If the object is neither, it returns (nil, false).
// TODO: remove the konflux-ci.dev branch when we remove support for the old apiGroup
func asCanonicalSnapshot(object client.Object) (*applicationapiv1alpha1.Snapshot, bool) {
	switch snapshot := object.(type) {
	case *applicationapiv1alpha1.Snapshot:
		return snapshot, true
	case *konfluxapiv1alpha1.Snapshot:
		converted := conversion.ConvertSnapshotNewToOld(*snapshot)
		return &converted, true
	default:
		return nil, false
	}
}

// HasSnapshotTestingChangedToFinished returns a boolean indicating whether the Snapshot testing status has
// changed to finished. If the objects passed to this function are not Snapshots, the function will return false.
func HasSnapshotTestingChangedToFinished(objectOld, objectNew client.Object) bool {
	if oldSnapshot, ok := asCanonicalSnapshot(objectOld); ok {
		if newSnapshot, ok := asCanonicalSnapshot(objectNew); ok {
			return !HaveAppStudioTestsFinished(oldSnapshot) && HaveAppStudioTestsFinished(newSnapshot)
		}
	}
	return false
}

// HasSnapshotTestAnnotationChanged returns a boolean indicating whether the Snapshot annotation has
// changed. If the objects passed to this function are not Snapshots, the function will return false.
func HasSnapshotTestAnnotationChanged(objectOld, objectNew client.Object) bool {
	if oldSnapshot, ok := asCanonicalSnapshot(objectOld); ok {
		if newSnapshot, ok := asCanonicalSnapshot(objectNew); ok {
			// update for integration test status change
			if !HasOwnedAnnotation(oldSnapshot, SnapshotTestsStatusAnnotation) && HasOwnedAnnotation(newSnapshot, SnapshotTestsStatusAnnotation) {
				return true
			}
			if old_value, ok := AnnotationValue(oldSnapshot, SnapshotTestsStatusAnnotation); ok {
				if new_value, ok := AnnotationValue(newSnapshot, SnapshotTestsStatusAnnotation); ok {
					if old_value != new_value {
						return true
					}
				}
			}
			// update for component snapshot's group snapshot creation status
			if !HasOwnedAnnotation(oldSnapshot, PRGroupCreationAnnotation) && HasOwnedAnnotation(newSnapshot, PRGroupCreationAnnotation) {
				return true
			}
			if old_value, ok := AnnotationValue(oldSnapshot, PRGroupCreationAnnotation); ok {
				if new_value, ok := AnnotationValue(newSnapshot, PRGroupCreationAnnotation); ok {
					if old_value != new_value {
						return true
					}
				}
			}

		}
	}
	return false
}

// HasSnapshotRerunLabelChanged returns a boolean indicating whether the Snapshot label for re-running
// integration test has changed. If the objects passed to this function are not Snapshots, the function will return false.
func HasSnapshotRerunLabelChanged(objectOld, objectNew client.Object) bool {
	if oldSnapshot, ok := asCanonicalSnapshot(objectOld); ok {
		if newSnapshot, ok := asCanonicalSnapshot(objectNew); ok {
			if !HasOwnedLabel(oldSnapshot, SnapshotIntegrationTestRun) && HasOwnedLabel(newSnapshot, SnapshotIntegrationTestRun) {
				return true
			}
			if old_value, ok := LabelValue(oldSnapshot, SnapshotIntegrationTestRun); ok {
				if new_value, ok := LabelValue(newSnapshot, SnapshotIntegrationTestRun); ok {
					if old_value != new_value {
						return true
					}
				}
			}
		}
	}
	return false
}

// ExtractPullRequestNumberFromMergeQueueSnapshot attempts to extract the pull request number for the Snapshot
// If the pull request annotation is present, it returns it, otherwise it extracts it from the source branch name
func ExtractPullRequestNumberFromMergeQueueSnapshot(snapshot *applicationapiv1alpha1.Snapshot) string {
	// Attempt to find the PaC pull request label or annotation first
	if pullRequest, found := LabelValue(snapshot, PipelineAsCodePullRequestAnnotation); found && pullRequest != "" {
		return pullRequest
	}
	if pullRequest, found := AnnotationValue(snapshot, PipelineAsCodePullRequestAnnotation); found && pullRequest != "" {
		return pullRequest
	}

	// If the PR number is not found above, attempt to extract it from the source branch name of the merge queue
	// The branch should be in the format of 'gh-readonly-queue/{original_branch_name}/pr-{pull_request_number}-{sha}'
	if branch, found := AnnotationValue(snapshot, PipelineAsCodeSourceBranchAnnotation); found {
		// remove the refs/heads prefix to get the actual branch name
		branchWithoutPrefix := strings.Split(strings.TrimPrefix(branch, GitRefBranchPrefix), "/")
		if len(branchWithoutPrefix) > 1 {
			branchSections := strings.Split(branchWithoutPrefix[len(branchWithoutPrefix)-1], "-")
			if len(branchSections) > 1 && branchSections[0] == "pr" && branchSections[1] != "" {
				return branchSections[1]
			}
		}
	}

	return ""
}

// PrepareSnapshot prepares the Snapshot for a given application, components and the updated component (if any).
// In case the Snapshot can't be created, an error will be returned.
func PrepareSnapshot(ctx context.Context, adapterClient client.Client, application *applicationapiv1alpha1.Application, applicationComponents *[]applicationapiv1alpha1.Component, component *applicationapiv1alpha1.Component, newContainerImage string, newComponentSource *applicationapiv1alpha1.ComponentSource) (*applicationapiv1alpha1.Snapshot, error) {
	log := log.FromContext(ctx)
	var snapshotComponents []applicationapiv1alpha1.SnapshotComponent
	var invalidComponents []string
	for _, applicationComponent := range *applicationComponents {
		applicationComponent := applicationComponent // G601
		containerImage := applicationComponent.Status.LastPromotedImage

		var componentSource *applicationapiv1alpha1.ComponentSource
		var err error
		if applicationComponent.Name == component.Name {
			// if the containerImage doesn't have a valid digest, we cannot construct a Snapshot
			// for the given component
			err = ValidateImageDigest(newContainerImage)
			if err != nil {
				log.Error(err, "component cannot be added to snapshot for application due to invalid digest in containerImage",
					"component.Name", applicationComponent.Name,
					"newContainerImage", newContainerImage)
				return nil, errors.Join(helpers.NewInvalidImageDigestError(component.Name, newContainerImage), err)
			}
			containerImage = newContainerImage
			componentSource = newComponentSource
		} else {
			// Get ComponentSource for the component which is not built in this pipeline
			componentSource, err = GetComponentSourceFromComponent(&applicationComponent)
			if err != nil {
				log.Error(err, "component cannot be added to snapshot for application due to missing git source", "component.Name", applicationComponent.Name)
				invalidComponents = append(invalidComponents, applicationComponent.Name)
				continue
			}
		}

		// If containerImage is empty, we have run into a race condition in
		// which multiple components are being built in close succession.
		// We omit this not-yet-built component from the snapshot rather than
		// including a component that is incomplete.
		if containerImage == "" {
			log.Info("component cannot be added to snapshot for application due to missing containerImage", "component.Name", applicationComponent.Name)
			invalidComponents = append(invalidComponents, applicationComponent.Name)
			continue
		} else {
			// if the containerImage doesn't have a valid digest, the component
			// will not be added to snapshot
			err = ValidateImageDigest(containerImage)
			if err != nil {
				log.Error(err, "component cannot be added to snapshot for application due to invalid digest in containerImage", "component.Name", applicationComponent.Name)
				invalidComponents = append(invalidComponents, applicationComponent.Name)
				continue
			}
			snapshotComponents = append(snapshotComponents, applicationapiv1alpha1.SnapshotComponent{
				Name:           applicationComponent.Name,
				ContainerImage: containerImage,
				Source:         *componentSource,
			})
		}
	}

	if len(snapshotComponents) == 0 {
		return nil, helpers.NewMissingValidComponentError(strings.Join(invalidComponents, ", "))
	}
	snapshot := NewSnapshot(application, &snapshotComponents)

	// expose the source repo URL and SHA in the snapshot as annotation do we don't have to do lookup in integration tests
	if newComponentSource.GitSource != nil {
		if err := metadata.SetAnnotation(snapshot, SnapshotGitSourceRepoURLAnnotation, newComponentSource.GitSource.URL); err != nil {
			return nil, fmt.Errorf("failed to set annotation %s: %w", SnapshotGitSourceRepoURLAnnotation, err)
		}
	}

	if len(invalidComponents) > 0 {
		if err := metadata.SetAnnotation(snapshot, helpers.CreateSnapshotAnnotationName, fmt.Sprintf("Component(s) '%s' is(are) not included in snapshot due to missing valid containerImage or git source", strings.Join(invalidComponents, ", "))); err != nil {
			return nil, fmt.Errorf("failed to set annotation %s: %w", SnapshotGitSourceRepoURLAnnotation, err)
		}
	}

	err := ctrl.SetControllerReference(application, snapshot, adapterClient.Scheme())
	if err != nil {
		return nil, err
	}

	return snapshot, nil
}

// FindMatchingSnapshot tries to find the expected Snapshot with the same set of images.
func FindMatchingSnapshot(application *applicationapiv1alpha1.Application, allSnapshots *[]applicationapiv1alpha1.Snapshot, expectedSnapshot *applicationapiv1alpha1.Snapshot) *applicationapiv1alpha1.Snapshot {
	for _, foundSnapshot := range *allSnapshots {
		foundSnapshot := foundSnapshot
		if CompareSnapshots(expectedSnapshot, &foundSnapshot) {
			return &foundSnapshot
		}
	}
	return nil
}

// GetComponentSourceFromComponent gets the component source from the given Component as Revision
// and set Component.Status.LastBuiltCommit as Component.Source.GitSource.Revision if it is defined.
func GetComponentSourceFromComponent(component *applicationapiv1alpha1.Component) (*applicationapiv1alpha1.ComponentSource, error) {
	if !HaveGitSourceInComponent(*component) {
		return nil, fmt.Errorf("git source is not defined in component %s/%s", component.Namespace, component.Name)
	}
	componentSource := component.Spec.Source.DeepCopy()
	if component.Status.LastBuiltCommit != "" {
		componentSource.GitSource.Revision = component.Status.LastBuiltCommit
	}
	return componentSource, nil
}

// EnrichBuiltComponentSourceGitContext sets GitSource.Context on the built component source when it is
// still empty. When componentVersion is set, matching spec.source.versions[].context takes precedence
// over spec.source.git.context; otherwise top-level git context is used. This aligns the built row with
// GetComponentSourceFromComponent for sibling components.
// TODO: Remove when we drop support for the old application model
// NOTE: this was originally added to the ComponentGroup Snapshot creation, but removed in order to simplify the code. The GitSource context is never used by Snapshots
// and removing the code makes supporting the new apiGroup more straightforward
func EnrichBuiltComponentSourceGitContext(componentSource *applicationapiv1alpha1.ComponentSource, component *applicationapiv1alpha1.Component, componentVersion string) {
	if componentSource == nil || componentSource.GitSource == nil || component == nil {
		return
	}
	if componentSource.GitSource.Context != "" {
		return
	}
	if componentVersion != "" {
		for i := range component.Spec.Source.Versions {
			v := &component.Spec.Source.Versions[i]
			if v.Name == componentVersion && v.Context != "" {
				componentSource.GitSource.Context = v.Context
				return
			}
		}
	}
	if component.Spec.Source.GitSource != nil && component.Spec.Source.GitSource.Context != "" {
		componentSource.GitSource.Context = component.Spec.Source.GitSource.Context
		return
	}
}

// GetIntegrationTestRunLabelValue returns value of the label responsible for re-running tests
func GetIntegrationTestRunLabelValue(obj metav1.Object) (string, bool) {
	return LabelValue(obj, SnapshotIntegrationTestRun)
}

// RemoveIntegrationTestRerunLabel removes re-run label from snapshot
func RemoveIntegrationTestRerunLabel(ctx context.Context, adapterClient client.Client, snapshot *applicationapiv1alpha1.Snapshot) error {
	before := snapshot.DeepCopy()
	err := DeleteOwnedLabel(snapshot, SnapshotIntegrationTestRun)
	if err != nil {
		return fmt.Errorf("failed to delete label %s: %w", SnapshotIntegrationTestRun, err)
	}
	err = PatchSnapshot(ctx, adapterClient, before, snapshot)
	if err != nil {
		return fmt.Errorf("failed to patch snapshot: %w", err)
	}

	return nil
}

// AddIntegrationTestRerunLabel adding re-run label to snapshot
func AddIntegrationTestRerunLabel(ctx context.Context, adapterClient client.Client, snapshot *applicationapiv1alpha1.Snapshot, integrationTestScenarioName string) error {
	before := snapshot.DeepCopy()
	err := SetOwnedLabel(snapshot, SnapshotIntegrationTestRun, integrationTestScenarioName)
	if err != nil {
		return fmt.Errorf("failed to add label %s: %w", SnapshotIntegrationTestRun, err)
	}
	err = PatchSnapshot(ctx, adapterClient, before, snapshot)
	if err != nil {
		return fmt.Errorf("failed to patch snapshot: %w", err)
	}

	return nil
}

// Deprecated
func GetLatestUpdateTime(snapshot *applicationapiv1alpha1.Snapshot) (time.Time, error) {
	latestUpdateTime, _ := AnnotationValue(snapshot, SnapshotPRLastUpdate)
	if latestUpdateTime == "" {
		return time.Time{}, nil
	}
	t := time.Time{}
	err := t.UnmarshalText([]byte(latestUpdateTime))
	if err != nil {
		return t, fmt.Errorf("failed to unmarshal time annotation: %w", err)
	}
	return t, nil
}

func ResetSnapshotStatusConditions(ctx context.Context, adapterClient client.Client, snapshot *applicationapiv1alpha1.Snapshot, message string) error {
	if HaveAppStudioTestsFinished(snapshot) {
		before := snapshot.DeepCopy()
		meta.SetStatusCondition(&snapshot.Status.Conditions, metav1.Condition{
			Type:    AppStudioIntegrationStatusCondition,
			Status:  metav1.ConditionUnknown,
			Reason:  AppStudioIntegrationStatusInProgress,
			Message: message,
		})
		meta.SetStatusCondition(&snapshot.Status.Conditions, metav1.Condition{
			Type:    AppStudioTestSucceededCondition,
			Status:  metav1.ConditionUnknown,
			Reason:  AppStudioIntegrationStatusInProgress,
			Message: message,
		})

		err := PatchSnapshotStatus(ctx, adapterClient, before, snapshot)
		return err
	}

	return nil
}

// CopySnapshotLabelsAndAnnotations coppies labels and annotations from build pipelineRun or tested snapshot
// into regular snapshot
// ObjectMeta: metav1.ObjectMeta{
// TODO: replace 'object' with 'componentGroup' after application is deprecated. Also delete Application bool
func CopySnapshotLabelsAndAnnotations(object *metav1.ObjectMeta, snapshot *applicationapiv1alpha1.Snapshot, componentName string, source *metav1.ObjectMeta, prefixes []string, objectIsApplication bool) {
	style := keys.StyleOf(source)

	if snapshot.Labels == nil {
		snapshot.Labels = map[string]string{}
	}

	if snapshot.Annotations == nil {
		snapshot.Annotations = map[string]string{}
	}
	maps.Copy(snapshot.Labels, keys.PropagatedAppStudioLabels(source))

	_ = SetOwnedLabelWithStyle(snapshot, SnapshotComponentLabel, componentName, style)
	if objectIsApplication {
		snapshot.Labels[ApplicationNameLabel] = object.Name
	} else {
		// the object is a ComponentGroup
		_ = SetOwnedLabelWithStyle(snapshot, ComponentGroupNameLabel, object.Name, style)
	}
	_ = SetOwnedLabelWithStyle(snapshot, SnapshotTypeLabel, SnapshotComponentType, style)

	// Copy PAC annotations/labels from source(tested snapshot or pipelinerun) to snapshot.
	pacPrefix := keys.PrefixForStyle(keys.PrefixPAC, style)
	_ = metadata.CopyLabelsWithPrefixReplacement(source, &snapshot.ObjectMeta, "pipelinesascode.tekton.dev", pacPrefix)
	_ = metadata.CopyAnnotationsWithPrefixReplacement(source, &snapshot.ObjectMeta, "pipelinesascode.tekton.dev", pacPrefix)

	for _, prefix := range prefixes {
		// Copy labels and annotations prefixed with defined prefix
		if prefix != AppstudioLabelPrefix {
			_ = metadata.CopyLabelsByPrefix(source, &snapshot.ObjectMeta, keys.PrefixForStyle(prefix, style))
		}
		_ = metadata.CopyAnnotationsByPrefix(source, &snapshot.ObjectMeta, keys.PrefixForStyle(prefix, style))
	}
}

// BuildResultAnnotationKey normalizes a PipelineRun result name into a Snapshot annotation key.
// e.g. "SHOULD_RELEASE" → "test.appstudio.openshift.io/result-should-release"
func BuildResultAnnotationKey(resultName string) string {
	normalized := strings.ToLower(strings.ReplaceAll(resultName, "_", "-"))
	return BuildPipelineRunResultAnnotationPrefix + normalized
}

// CopyBuildPipelineRunResultsToSnapshot copies all string-typed results from a build PipelineRun
// into Snapshot annotations so downstream consumers can access them without loading the PLR.
func CopyBuildPipelineRunResultsToSnapshot(pipelineRun *tektonv1.PipelineRun, snapshot *applicationapiv1alpha1.Snapshot) {
	if snapshot.Annotations == nil {
		snapshot.Annotations = map[string]string{}
	}
	for _, result := range pipelineRun.Status.Results {
		if result.Value.StringVal != "" {
			_ = SetOwnedAnnotation(snapshot, BuildResultAnnotationKey(result.Name), result.Value.StringVal)
		}
	}
}

// CopyTempGroupSnapshotLabelsAndAnnotations coppies labels and annotations from build pipelineRun or tested snapshot
// into regular snapshot
func CopyTempGroupSnapshotLabelsAndAnnotations(object *metav1.ObjectMeta, snapshot *applicationapiv1alpha1.Snapshot, componentName string, source *metav1.ObjectMeta, prefixes []string, objectIsApplication bool) {
	style := keys.StyleOf(source)

	if snapshot.Labels == nil {
		snapshot.Labels = map[string]string{}
	}

	if snapshot.Annotations == nil {
		snapshot.Annotations = map[string]string{}
	}
	_ = SetOwnedLabelWithStyle(snapshot, SnapshotTypeLabel, SnapshotGroupType, style)
	maps.Copy(snapshot.Labels, keys.PropagatedAppStudioLabels(source))

	if objectIsApplication {
		snapshot.Labels[ApplicationNameLabel] = object.Name
	} else {
		// the object is a ComponentGroup
		_ = SetOwnedLabelWithStyle(snapshot, ComponentGroupNameLabel, object.Name, style)
	}

	// Copy PAC annotations/labels from source(tested snapshot or pipelinerun) to snapshot.
	pacPrefix := keys.PrefixForStyle(keys.PrefixPAC, style)
	_ = metadata.CopyLabelsWithPrefixReplacement(source, &snapshot.ObjectMeta, "pipelinesascode.tekton.dev", pacPrefix)
	_ = metadata.CopyAnnotationsWithPrefixReplacement(source, &snapshot.ObjectMeta, "pipelinesascode.tekton.dev", pacPrefix)

	for _, prefix := range prefixes {
		// Copy labels and annotations prefixed with defined prefix
		if prefix != AppstudioLabelPrefix {
			_ = metadata.CopyLabelsByPrefix(source, &snapshot.ObjectMeta, keys.PrefixForStyle(prefix, style))
		}
		_ = metadata.CopyAnnotationsByPrefix(source, &snapshot.ObjectMeta, keys.PrefixForStyle(prefix, style))
	}
}

// IsOverrideSnapshot returns true if snapshot label 'test.appstudio.openshift.io/type' is 'override'
func IsOverrideSnapshot(snapshot *applicationapiv1alpha1.Snapshot) bool {
	return HasOwnedLabelValue(snapshot, SnapshotTypeLabel, SnapshotOverrideType)
}

func IsComponentSnapshot(snapshot *applicationapiv1alpha1.Snapshot) bool {
	return HasOwnedLabelValue(snapshot, SnapshotTypeLabel, SnapshotComponentType)
}

// IsGroupSnapshot returns true if snapshot label 'test.appstudio.openshift.io/type' is 'group'
func IsGroupSnapshot(snapshot *applicationapiv1alpha1.Snapshot) bool {
	return HasOwnedLabelValue(snapshot, SnapshotTypeLabel, SnapshotGroupType)
}

func IsComponentSnapshotCreatedByPACPushEvent(snapshot *applicationapiv1alpha1.Snapshot) bool {
	return IsComponentSnapshot(snapshot) && IsSnapshotCreatedByPACPushEvent(snapshot)
}

// TODO: delete when we remove old application-specific code
func SetOwnerReferenceApplication(ctx context.Context, adapterClient client.Client, snapshot *applicationapiv1alpha1.Snapshot, owner *applicationapiv1alpha1.Application) (*applicationapiv1alpha1.Snapshot, error) {
	before := snapshot.DeepCopy()
	err := ctrl.SetControllerReference(owner, snapshot, adapterClient.Scheme())
	if err != nil {
		return snapshot, err
	}
	err = PatchSnapshot(ctx, adapterClient, before, snapshot)
	if err != nil {
		return snapshot, err
	}
	return snapshot, nil
}

// SetOwnerReference sets the ComponentGroup as an owner of the snapshot
func SetOwnerReference(ctx context.Context, adapterClient client.Client, snapshot *applicationapiv1alpha1.Snapshot, owner *konfluxv1beta2.ComponentGroup) (*applicationapiv1alpha1.Snapshot, error) {
	before := snapshot.DeepCopy()
	err := ctrl.SetControllerReference(owner, snapshot, adapterClient.Scheme())
	if err != nil {
		return snapshot, err
	}
	err = PatchSnapshot(ctx, adapterClient, before, snapshot)
	if err != nil {
		return snapshot, err
	}
	return snapshot, nil
}

// IsContextValidForSnapshot checks the context and compares it against the Snapshot to determine if it applies
func IsContextValidForSnapshot(scenarioContextName string, snapshot *applicationapiv1alpha1.Snapshot) bool {
	// `application` context is supported for backwards-compatibility and considered the same as `all`
	if scenarioContextName == "application" || scenarioContextName == "all" {
		return true
	} else if scenarioContextName == "component" && IsComponentSnapshot(snapshot) {
		return true
	} else if strings.HasPrefix(scenarioContextName, "component_") {
		componentName := strings.TrimPrefix(scenarioContextName, "component_")
		if HasOwnedLabelValue(snapshot, SnapshotComponentLabel, componentName) {
			return true
		}
	} else if scenarioContextName == "group" && IsGroupSnapshot(snapshot) {
		return true
	} else if scenarioContextName == "override" && IsOverrideSnapshot(snapshot) {
		return true
	} else if scenarioContextName == "push" && IsSnapshotCreatedByPACPushEvent(snapshot) {
		return true
	} else if scenarioContextName == "pull_request" && !IsSnapshotCreatedByPACPushEvent(snapshot) {
		return true
	}
	return false
}

// IsScenarioApplicableToSnapshotsContext checks the contexts list for a given IntegrationTestScenario and
// compares it against the Snapshot to determine if the scenario applies to it
func IsScenarioApplicableToSnapshotsContext(scenario *v1beta2.IntegrationTestScenario, snapshot *applicationapiv1alpha1.Snapshot) bool {
	// If the contexts list is empty, we assume that the scenario applies to all contexts by default
	if len(scenario.Spec.Contexts) == 0 {
		return true
	}
	for _, scenarioContext := range scenario.Spec.Contexts {
		scenarioContext := scenarioContext // G601
		if IsContextValidForSnapshot(scenarioContext.Name, snapshot) {
			return true
		}
	}
	return false
}

// FilterIntegrationTestScenariosWithContext returns a filtered list of IntegrationTestScenario from the given list
// of IntegrationTestScenarios compared against the given Snapshot based on individual IntegrationTestScenario contexts
func FilterIntegrationTestScenariosWithContext(scenarios *[]v1beta2.IntegrationTestScenario, snapshot *applicationapiv1alpha1.Snapshot) *[]v1beta2.IntegrationTestScenario {
	var filteredScenarioList []v1beta2.IntegrationTestScenario
	for _, scenario := range *scenarios {
		scenario := scenario // G601
		if IsScenarioApplicableToSnapshotsContext(&scenario, snapshot) {
			filteredScenarioList = append(filteredScenarioList, scenario)
		}
	}
	return &filteredScenarioList
}

// HasPRGroupProcessed checks if the group creation has been handled for this snapshot by snapshot adapter when
// to avoid duplicate check when reconciling this snapshot, if yes, won't handle the snapshot again
// the annotation updated from other component pipelinerun should not be counted in
func HasPRGroupProcessed(snapshot *applicationapiv1alpha1.Snapshot) bool {
	value, found := AnnotationValue(snapshot, PRGroupCreationAnnotation)
	return found && !strings.Contains(value, "waiting for it to create a new group Snapshot for PR group")
}

// GetPRGroup gets the value of label test.appstudio.openshift.io/pr-group-sha and annotation from component snapshot or pipelinerun
func GetPRGroup(object client.Object) (string, string) {
	hash, hasHash := LabelValue(object, PRGroupHashLabel)
	group, hasGroup := AnnotationValue(object, PRGroupAnnotation)
	if hasHash && hasGroup {
		return hash, group
	}
	return "", ""
}

// FindMatchingSnapshotComponent find the snapshot component from the given snapshot according to the name of the given component name and component version
func FindMatchingSnapshotComponent(snapshot *applicationapiv1alpha1.Snapshot, componentName string, componentVersion string) applicationapiv1alpha1.SnapshotComponent {
	for _, snapshotComponent := range snapshot.Spec.Components {
		if snapshotComponent.Name == componentName {
			if componentVersion == "" {
				return snapshotComponent
			} else if snapshotComponent.Version == componentVersion {
				return snapshotComponent
			}
		}
	}
	return applicationapiv1alpha1.SnapshotComponent{}
}

// SortSnapshots sorts the snapshots according to the snapshot annotation BuildPipelineRunStartTime
func SortSnapshots(snapshots []applicationapiv1alpha1.Snapshot) []applicationapiv1alpha1.Snapshot {
	sort.Slice(snapshots, func(i, j int) bool {
		var time_i, time_j int64
		startI, foundI := AnnotationValue(&snapshots[i], BuildPipelineRunStartTime)
		startJ, foundJ := AnnotationValue(&snapshots[j], BuildPipelineRunStartTime)
		if foundI && foundJ {
			// Use ParseInt to handle millisecond timestamps (larger values)
			time_i, _ = strconv.ParseInt(startI, 10, 64)
			time_j, _ = strconv.ParseInt(startJ, 10, 64)
		} else {
			time_i = snapshots[i].CreationTimestamp.Unix()
			time_j = snapshots[j].CreationTimestamp.Unix()
		}
		return time_i > time_j
	})
	return snapshots
}

// AnnotateSnapshot sets annotation for a snapshot in defined context, return error if meeting it
func AnnotateSnapshot(ctx context.Context, snapshot *applicationapiv1alpha1.Snapshot, key, value string, cl client.Client) error {
	before := snapshot.DeepCopy()

	if err := SetOwnedAnnotation(snapshot, key, value); err != nil {
		return fmt.Errorf("failed to set annotation %s on Snapshot %s: %w", key, snapshot.Name, err)
	}

	err := PatchSnapshot(ctx, cl, before, snapshot)
	if err != nil {
		return err
	}
	return nil
}

// AnnotateComponent sets annotation for a component in defined context, return error if meeting it
func AnnotateComponent(ctx context.Context, component *applicationapiv1alpha1.Component, key, value string, cl client.Client) error {
	patch := client.MergeFrom(component.DeepCopy())

	if err := SetOwnedAnnotation(component, key, value); err != nil {
		return fmt.Errorf("failed to set annotation %s on Component %s: %w", key, component.Name, err)
	}

	err := cl.Patch(ctx, component, patch)
	if err != nil {
		return err
	}
	return nil
}

// GetSnapshotWithFallback reads a Snapshot by name/namespace, trying the konflux-ci.dev apiGroup
// first and falling back to appstudio.redhat.com when the konflux one is not found or forbidden.
// konflux-ci.dev Snapshots are converted to the canonical type and tagged (via TypeMeta) so that
// any subsequent write (PatchSnapshot/PatchSnapshotStatus) routes back to the correct apiGroup.
// Use this instead of a plain client.Get wherever a Snapshot may be patched afterwards, otherwise
// the origin tag is lost and the write is misrouted to appstudio.redhat.com.
// TODO: remove when we remove support for the old apiGroup
func GetSnapshotWithFallback(ctx context.Context, cl client.Client, name, namespace string) (*applicationapiv1alpha1.Snapshot, error) {
	logger := log.FromContext(ctx)
	key := types.NamespacedName{Namespace: namespace, Name: name}

	konfluxSnapshot := &konfluxapiv1alpha1.Snapshot{}
	konfluxErr := cl.Get(ctx, key, konfluxSnapshot)
	if konfluxErr != nil && !k8serrors.IsNotFound(konfluxErr) && !k8serrors.IsForbidden(konfluxErr) {
		return nil, konfluxErr
	}
	if k8serrors.IsForbidden(konfluxErr) {
		logger.Info("RBAC does not permit GET on konflux-ci.dev Snapshot; falling back to appstudio.redhat.com", "namespace", namespace, "snapshot", name)
	}
	if konfluxErr == nil {
		converted := conversion.ConvertSnapshotNewToOld(*konfluxSnapshot)
		return &converted, nil
	}

	appstudioSnapshot := &applicationapiv1alpha1.Snapshot{}
	if err := cl.Get(ctx, key, appstudioSnapshot); err != nil {
		return nil, err
	}
	return appstudioSnapshot, nil
}

// NotifyComponentSnapshotsInGroupSnapshot annotate the msg to the given component snapshots in componentSnapshotInfos
func NotifyComponentSnapshotsInGroupSnapshot(ctx context.Context, cl client.Client, componentSnapshotInfos []ComponentSnapshotInfo, msg string) error {
	log := log.FromContext(ctx)
	for _, componentSnapshotInfo := range componentSnapshotInfos {
		// Use the apiGroup fallback so the returned Snapshot keeps its origin tag and the
		// subsequent AnnotateSnapshot patch routes back to the correct apiGroup.
		snapshot, err := GetSnapshotWithFallback(ctx, cl, componentSnapshotInfo.Snapshot, componentSnapshotInfo.Namespace)
		if err != nil {
			log.Error(err, fmt.Sprintf("error while getting snapshot %s from namespace: %s", componentSnapshotInfo.Snapshot, componentSnapshotInfo.Namespace))
			return err
		}

		err = AnnotateSnapshot(ctx, snapshot, PRGroupCreationAnnotation, msg, cl)
		if err != nil {
			log.Error(err, fmt.Sprintf("Failed to annotate group snapshot creation status to component snapshot %s/%s", componentSnapshotInfo.Namespace, componentSnapshotInfo.Snapshot))
			return err
		}
	}
	return nil
}

func SetAnnotationAndLabelForGroupSnapshot(groupSnapshot *applicationapiv1alpha1.Snapshot, componentSnapshot *applicationapiv1alpha1.Snapshot, componentSnapshotInfos []ComponentSnapshotInfo) (*applicationapiv1alpha1.Snapshot, error) {
	style := keys.StyleOf(componentSnapshot)
	prGroup, _ := AnnotationValue(componentSnapshot, PRGroupAnnotation)
	err := SetOwnedAnnotationWithStyle(groupSnapshot, PRGroupAnnotation, prGroup, style)
	if err != nil {
		return nil, fmt.Errorf("setting annotation %s on group Snapshot %s: %w", PRGroupAnnotation, groupSnapshot.Name, err)
	}
	annotationJson, err := json.Marshal(componentSnapshotInfos)
	if err != nil {
		return nil, err
	}
	if err := SetOwnedAnnotationWithStyle(groupSnapshot, GroupSnapshotInfoAnnotation, string(annotationJson), style); err != nil {
		return nil, fmt.Errorf("setting annotation %s on group Snapshot %s: %w", GroupSnapshotInfoAnnotation, groupSnapshot.Name, err)
	}

	eventType, _ := LabelValue(componentSnapshot, PipelineAsCodeEventTypeLabel)
	if err := SetOwnedLabelWithStyle(groupSnapshot, PipelineAsCodeEventTypeLabel, eventType, style); err != nil {
		return nil, fmt.Errorf("setting label %s on group Snapshot %s: %w", PipelineAsCodeEventTypeLabel, groupSnapshot.Name, err)
	}
	if err := SetOwnedLabelWithStyle(groupSnapshot, SnapshotTypeLabel, SnapshotGroupType, style); err != nil {
		return nil, fmt.Errorf("setting label %s on group Snapshot %s: %w", SnapshotTypeLabel, groupSnapshot.Name, err)
	}
	prGroupHash, _ := LabelValue(componentSnapshot, PRGroupHashLabel)
	if err := SetOwnedLabelWithStyle(groupSnapshot, PRGroupHashLabel, prGroupHash, style); err != nil {
		return nil, fmt.Errorf("setting label %s on group Snapshot %s: %w", PRGroupHashLabel, groupSnapshot.Name, err)
	}
	maps.Copy(groupSnapshot.Labels, keys.PropagatedAppStudioLabels(componentSnapshot))
	if componentSnapshot.Spec.Application != "" {
		groupSnapshot.Labels[ApplicationNameLabel] = componentSnapshot.Spec.Application
	} else {
		if err := SetOwnedLabelWithStyle(groupSnapshot, ComponentGroupNameLabel, componentSnapshot.Spec.ComponentGroup, style); err != nil {
			return nil, fmt.Errorf("setting label %s on group Snapshot %s: %w", ComponentGroupNameLabel, groupSnapshot.Name, err)
		}
	}

	return groupSnapshot, nil
}

// UnmarshalJSON load data from JSON
func UnmarshalJSON(b []byte) ([]*ComponentSnapshotInfo, error) {
	var componentSnapshotInfos []*ComponentSnapshotInfo

	sch, err := jsonschema.CompileString("schema.json", componentSnapshotInfosSchema)
	if err != nil {
		return nil, fmt.Errorf("error while compiling json data for schema validation: %w", err)
	}
	var v interface{}
	if err := json.Unmarshal(b, &v); err != nil {
		return nil, fmt.Errorf("failed to unmarshal json data raw: %w", err)
	}
	if err = sch.Validate(v); err != nil {
		return nil, fmt.Errorf("error validating snapshot info: %w", err)
	}
	err = json.Unmarshal(b, &componentSnapshotInfos)
	if err != nil {
		return nil, fmt.Errorf("failed to unmarshal json data: %w", err)
	}

	return componentSnapshotInfos, nil
}

func GetSourceRepoOwnerFromSnapshot(snapshot *applicationapiv1alpha1.Snapshot) string {
	sourceRepoUrlAnnotation, found := AnnotationValue(snapshot, PipelineAsCodeGitSourceURLAnnotation)
	if found {
		arr := strings.Split(sourceRepoUrlAnnotation, "/")
		return arr[len(arr)-2]
	}
	return ""
}

// GetShaFromSnapshot returns the value of "pac.test.appstudio.openshift.io/sha"
// annotation of length 7 for short SHA from the Snapshot, if it exists.
// If the SHA is shorter than 7 characters, it returns it as is.
// If the SHA is empty, it logs an info message and returns an empty string.
func GetShaFromSnapshot(ctx context.Context, snapshot *applicationapiv1alpha1.Snapshot) string {
	log := log.FromContext(ctx)

	sha, found := AnnotationValue(snapshot, PipelineAsCodeSHAAnnotation)
	if found {
		if len(sha) == 0 {
			log.Info(fmt.Sprintf("annotation '%s' in Snapshot '%s' is present but empty", PipelineAsCodeSHAAnnotation, snapshot.Name))
			return ""
		}
		if len(sha) >= 7 {
			return sha[:7]
		}
		return sha // Return as is if shorter than 7 characters
	}

	log.Info(fmt.Sprintf("annotation '%s' not found in Snapshot '%s', won't add SHA value to the Release name", PipelineAsCodeSHAAnnotation, snapshot.Name))

	return ""
}

// PrepareTempGroupSnapshot will prepare a temp group snapshot used to check the integration test scenario that should be applied to the group snapshot under that application
// TODO: Remove this function once application model is fully deprecated [APPLICATION] - a matching function which supports ComponentGroups is located in the snapshot package
func PrepareTempGroupSnapshot(application *applicationapiv1alpha1.Application, snapshot *applicationapiv1alpha1.Snapshot) *applicationapiv1alpha1.Snapshot {
	tempGroupSnapshot := NewSnapshot(application, &[]applicationapiv1alpha1.SnapshotComponent{})
	tempGroupSnapshot, _ = SetAnnotationAndLabelForGroupSnapshot(tempGroupSnapshot, snapshot, []ComponentSnapshotInfo{})
	return tempGroupSnapshot
}

func CancelPipelineRuns(c client.Client, ctx context.Context, logger helpers.IntegrationLogger, integrationTestPipelineRuns []tektonv1.PipelineRun) error {
	// get all integration pipelineruns for a snapshot
	var err error
	for _, plr := range integrationTestPipelineRuns {
		plr := plr
		if !helpers.HasPipelineRunFinished(&plr) {
			// set "CancelledRunFinally" to PLR status, should gracefully cancel pipelinerun, this is so raw I hate this
			patch := client.MergeFrom(plr.DeepCopy())
			plr.Spec.Status = tektonv1.PipelineRunSpecStatusCancelledRunFinally
			if err := SetOwnedAnnotation(&plr, PRGroupCancelledAnnotation, "true"); err != nil {
				return fmt.Errorf("failed to mark PipelineRun %s/%s as cancelled with annotation %s: %w", plr.Namespace, plr.Name, PRGroupCancelledAnnotation, err)
			}

			err = c.Patch(ctx, &plr, patch)
			if err != nil {
				return err
			}
			logger.LogAuditEvent("IntegrationTestscenario pipelineRun has been cancelled.", &plr, helpers.LogActionUpdate)
		}
		// remove finalizer so it can be pruned gracefully
		err = helpers.RemoveFinalizerFromPipelineRun(ctx, c, logger, &plr, helpers.IntegrationPipelineRunFinalizer)
		if err != nil {
			return err
		}
		logger.LogAuditEvent("finalizer has been removed from IntegrationTestscenario pipelineRun", &plr, helpers.LogActionUpdate)
	}
	return nil
}

// UpdateComponentImageAndSource updates both .Status.LastPromotedImage and .Status.LastBuiltCommit for a component resulting in updating the GCL, as well as annotation test.appstudio.openshift.io/lastbuilttime according to build plr's start time or current time for override snapshot
func UpdateComponentImageAndSource(ctx context.Context, adapterClient client.Client, object client.Object, component *applicationapiv1alpha1.Component, componentSource applicationapiv1alpha1.ComponentSource, containerImage string) error {
	log := log.FromContext(ctx)
	patch := client.MergeFrom(component.DeepCopy())

	// update .Status.LastPromotedImage for the component
	component.Status.LastPromotedImage = containerImage

	// update .Status.LastBuiltCommit for the component
	if reflect.ValueOf(componentSource).IsValid() && componentSource.GitSource != nil && componentSource.GitSource.Revision != "" {
		component.Status.LastBuiltCommit = componentSource.GitSource.Revision
	}

	err := adapterClient.Status().Patch(ctx, component, patch)
	if err != nil {
		log.Error(err, "Failed to update .Status.LastBuiltCommit and .Status.LastPromotedImage of Global Candidate for the Component",
			"component.Name", component.Name)
		return err
	}

	log.Info("Updated .Status.LastBuiltCommit and .Status.LastPromotedImage of Global Candidate for the Component",
		"Component.Namespace", component.Namespace, "LastPromotedImage", component.Status.LastPromotedImage, "Component.Name", component.Name,
		"lastBuildCommit", component.Status.LastBuiltCommit)

	// update the component's last build time annotation
	var buildTimeStr string
	if pr, ok := object.(*tektonv1.PipelineRun); ok {
		if pr.Status.StartTime != nil {
			buildTimeStr = strconv.FormatInt(pr.Status.StartTime.Unix(), 10)
		}
	}
	// set the last build time annotation according to the time.Now() when the GCL is updated by override snapshot not build pipelinerun
	if snapshot, ok := object.(*applicationapiv1alpha1.Snapshot); ok {
		if !IsOverrideSnapshot(snapshot) {
			return fmt.Errorf("snapshot %s/%s is not an override snapshot, GCL can be updated from build pipelinerun for push event or override snapshot only", snapshot.Namespace, snapshot.Name)
		}
		buildTimeStr = strconv.FormatInt(time.Now().Unix(), 10)
	}
	return AnnotateComponent(ctx, component, BuildPipelineLastBuiltTime, buildTimeStr, adapterClient)
}

// GenerateSnapshotNameWithTimestamp generates a snapshot name using the application prefix
// and a timestamp with millisecond precision. The format is: {prefix}-{YYYYMMDD-HHMMSS-mmm}[-{suffix}]
// where prefix is truncated to maxPrefixLength (43 chars) or maxPrefixLengthWithSuffix (41 chars) if suffix is provided
// to accommodate the 19-character timestamp within Kubernetes' 63-character limit.
// suffix is optional and used for collision handling (2 characters).
func GenerateSnapshotNameWithTimestamp(prefix string, unixMilli int64, suffix ...string) string {
	// Determine prefix length based on whether suffix is provided
	prefixLimit := maxPrefixLength
	if len(suffix) > 0 && suffix[0] != "" {
		prefixLimit = maxPrefixLengthWithSuffix
	}

	if len(prefix) > prefixLimit {
		prefix = prefix[:prefixLimit]
	}

	// Convert Unix milliseconds to time.Time (in UTC for consistent formatting)
	timestamp := time.UnixMilli(unixMilli).UTC()

	// Format date and time: YYYYMMDD-HHMMSS
	dateTimeStr := timestamp.Format("20060102-150405")

	// Extract milliseconds from the original UnixMilli value (last 3 digits)
	milliseconds := unixMilli % 1000
	millisecondsStr := fmt.Sprintf("%03d", milliseconds)

	// Combine: prefix-YYYYMMDD-HHMMSS-mmm
	name := fmt.Sprintf("%s-%s-%s", prefix, dateTimeStr, millisecondsStr)

	// Append suffix if provided (for collision handling)
	if len(suffix) > 0 && suffix[0] != "" {
		name = fmt.Sprintf("%s-%s", name, suffix[0])
	}

	return name
}

// IsAllCommentDisabledForPacRepositoryInComponent checks if all git comments are disabled in pac repository for the given component
func IsAllCommentDisabledForPacRepositoryInComponent(ctx context.Context, adapterClient client.Client, component *applicationapiv1alpha1.Component) (bool, error) {
	log := log.FromContext(ctx)

	if !HaveGitSourceInComponent(*component) {
		log.Info(fmt.Sprintf("git source is not defined in component %s/%s", component.Namespace, component.Name))
		return false, nil
	}
	url := component.Spec.Source.GitSource.URL

	repos := pacv1alpha1.RepositoryList{}
	if err := adapterClient.List(ctx, &repos, &client.ListOptions{Namespace: component.Namespace}); err != nil {
		log.Error(err, fmt.Sprintf("failed to get repo from namespace %s", component.Namespace))
		return false, err
	}
	for _, repo := range repos.Items {
		if helpers.UrlToGitUrl(url) == helpers.UrlToGitUrl(repo.Spec.URL) && repo.Spec.Settings != nil && repo.Spec.Settings.Gitlab != nil {
			if repo.Spec.Settings.Gitlab.CommentStrategy == GitCommentPolicyAllDisabled {
				return true, nil
			}
		}
	}
	return false, nil
}

// IsIntegrationTestCommentDisabledForComponent checks if all git comments are disabled for the integration test status of given component
func IsIntegrationTestCommentDisabledForComponent(component *applicationapiv1alpha1.Component) bool {
	return HasOwnedAnnotationValue(component, GitCommentPolicyAnnotation, GitCommentPolicyAllDisabled)
}

// isComponentRepositorySettingsCommentDisabled reports true when spec.repository-settings.comment-strategy
// is disable_all (revised component model; see konflux-ci/architecture ADR 0056).
func isComponentRepositorySettingsCommentDisabled(component *applicationapiv1alpha1.Component) bool {
	if component == nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(component.Spec.RepositorySettings.CommentStrategy), GitCommentPolicyAllDisabled)
}

func IsCommentDisabled(ctx context.Context, adapterClient client.Client, component *applicationapiv1alpha1.Component) (bool, error) {
	if component == nil {
		return false, nil
	}
	if isComponentRepositorySettingsCommentDisabled(component) {
		return true, nil
	}
	// check if all comments are disabled for the component's PAC Repository CR
	allDisabled, err := IsAllCommentDisabledForPacRepositoryInComponent(ctx, adapterClient, component)
	if err != nil {
		return false, err
	}
	if allDisabled {
		return true, nil
	}

	// check if integration test comments are disabled for the component
	if IsIntegrationTestCommentDisabledForComponent(component) {
		return true, nil
	}

	return false, nil
}

// HasSameGitSourceAndPRWithProcessedSnapshot checks if the given snapshot has the same git source and pull request number as the latest snapshot, which means the same PR, to avoid processing the same PR with multiple snapshots or pipelineruns
func HasSameGitSourceAndPRWithProcessedSnapshot(latestSnapshot, snapshot *applicationapiv1alpha1.Snapshot) bool {
	if latestSnapshot.GetName() == snapshot.GetName() {
		return true
	}

	latestRepo, latestRepoFound := AnnotationValue(latestSnapshot, PipelineAsCodeRepoURLAnnotation)
	repo, repoFound := AnnotationValue(snapshot, PipelineAsCodeRepoURLAnnotation)
	latestPR, latestPRFound := LabelValue(latestSnapshot, PipelineAsCodePullRequestAnnotation)
	pr, prFound := LabelValue(snapshot, PipelineAsCodePullRequestAnnotation)
	if !latestRepoFound || !repoFound || !latestPRFound || !prFound {
		return false
	}
	if helpers.UrlToGitUrl(latestRepo) == helpers.UrlToGitUrl(repo) && latestPR == pr {
		return true
	}

	return false
}

func IgnoreSupersession(object metav1.ObjectMeta) bool {
	if val, ok := AnnotationValue(&object, IgnoreSupersessionAnnotation); ok {
		annotation, err := strconv.ParseBool(val)
		if err != nil {
			return false
		}
		return annotation
	}
	return false
}
