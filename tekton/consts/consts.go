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

package consts

import (
	"fmt"

	"github.com/konflux-ci/integration-service/pkg/keys"
)

const (
	// PipelinesLabelPrefix is the prefix of the pipelines label
	// Migration note: retained during ComponentGroup migration; remove after migration is complete.
	PipelinesLabelPrefix = keys.PrefixPipelinesOld

	// TestLabelPrefix contains the prefix applied to labels and annotations related to testing.
	// Migration note: retained during ComponentGroup migration; remove after migration is complete.
	TestLabelPrefix = keys.PrefixTestOld

	// PipelinesAsCodePrefix contains the prefix applied to labels and annotations copied from Pipelines as Code resources.
	// Migration note: retained during ComponentGroup migration; remove after migration is complete.
	PipelinesAsCodePrefix = keys.PrefixPAC

	// BuildPipelineRunPrefix contains the build pipeline run related labels and annotations
	// Migration note: retained during ComponentGroup migration; remove after migration is complete.
	BuildPipelineRunPrefix = keys.PrefixBuildOld

	// CustomLabelPrefix contains the prefix applied to custom user-defined labels and annotations.
	// Migration note: retained during ComponentGroup migration; remove after migration is complete.
	CustomLabelPrefix = keys.PrefixCustom

	// ResourceLabelSuffix is the resource label suffix for snapshot, application and component
	// Migration note: retained during ComponentGroup migration; remove after migration is complete.
	ResourceLabelSuffix = keys.PrefixAppstudio

	// PipelineTypeTest is the type for PipelineRuns created to run an integration Pipeline
	PipelineTypeTest = "test"

	// TektonResolverGit is the name of tekton resolver for git
	TektonResolverGit = "git"

	// TektonResolverBundle is the name of Tekton resolver for bundles
	TektonResolverBundle = "bundle"

	// TektonResolverGitParamURL is the name  of tekton git resolver param url
	TektonResolverGitParamURL = "url"

	// TektonResolverGitParamServerUrl is the name of tekton git resolver param serverURL
	TektonResolverGitParamServerUrl = "serverURL"

	// TektonResolverGitParamOrg is the name of tekton git resolver param org
	TektonResolverGitParamOrg = "org"

	// TektonResolverGitParamRepo is the name of tekton git resolver param repo
	TektonResolverGitParamRepo = "repo"

	// TektonResolverGitParamRevision is the name  of tekton git resolver param revision
	TektonResolverGitParamRevision = "revision"

	// ResourceKindPipeline is the value of ResourceKind field for remote pipelines
	ResourceKindPipeline = "pipeline"

	// ResourceKindPipelineRun is the value of ResourceKind field for remote pipelineruns
	ResourceKindPipelineRun = "pipelinerun"

	// DefaultIntegrationPipelineServiceAccount denotes the service account which is used by default in integration pipelines
	DefaultIntegrationPipelineServiceAccount = "konflux-integration-runner"

	// DefaultIntegrationPipelineImagePullSecretName is the namespace-scoped image pull secret linked to the integration pipeline service account
	DefaultIntegrationPipelineImagePullSecretName = "components-namespace-pull"

	// DefaultIntegrationPipelineRoleBindingName is the RoleBinding that grants the integration pipeline service account its permissions
	DefaultIntegrationPipelineRoleBindingName = "konflux-integration-runner"

	// DefaultIntegrationPipelineClusterRoleName is the ClusterRole referenced by the integration pipeline RoleBinding
	DefaultIntegrationPipelineClusterRoleName = "konflux-integration-runner"

	// ComponentIntegrationPipelineServiceAccountPrefix is the prefix of the per-component ServiceAccount
	// that integration PipelineRuns on a component Snapshot run as; the full name is the prefix followed
	// by the Component's metadata name (STONEINTG-1799). The RoleBinding for that account has the same name
	// and binds DefaultIntegrationPipelineClusterRoleName, the role the shared runner account uses.
	ComponentIntegrationPipelineServiceAccountPrefix = "its-pipeline-"

	// ImageRepositoryComponentLabel is the label on an appstudio.redhat.com ImageRepository that names
	// the Component it belongs to. It mirrors ComponentNameLabelNameOldModel in image-controller and has
	// to stay equal to it.
	ImageRepositoryComponentLabel = "appstudio.redhat.com/component"

	// ComponentServiceAccountAnnotation opts an IntegrationTestScenario into running the integration
	// PipelineRuns of a component Snapshot as its-pipeline-<component> (STONEINTG-1800). Only the value
	// "true" enables it. The new-style key integration.konflux-ci.dev/component-service-account is read
	// too. Absent, or any other value, the run keeps DefaultIntegrationPipelineServiceAccount.
	ComponentServiceAccountAnnotation = "test.appstudio.openshift.io/component-service-account"

	// ServiceAccountFallbackAnnotation is set on an integration PipelineRun for a component Snapshot that
	// runs as DefaultIntegrationPipelineServiceAccount because its-pipeline-<component> could not be used
	// (STONEINTG-1800). Its value is the reason. Such a run can test but cannot attest its result. It is
	// written in the key style of the PipelineRun, like every test annotation.
	ServiceAccountFallbackAnnotation = "test.appstudio.openshift.io/service-account-fallback"

	// ServiceAccountFallbackAccountMissing is the ServiceAccountFallbackAnnotation value for a component
	// whose its-pipeline-<component> ServiceAccount does not exist.
	ServiceAccountFallbackAccountMissing = "account-missing"

	// ServiceAccountFallbackNoPushSecret is the ServiceAccountFallbackAnnotation value for a component
	// whose push secret could not be linked to its-pipeline-<component>.
	ServiceAccountFallbackNoPushSecret = "no-push-secret"

	// ComponentImageUrlParamName is the param that carries the image repository of the component a
	// component Snapshot was created for. A param of this name that the PipelineRun already has is kept.
	ComponentImageUrlParamName = "image-url"

	// ComponentImageDigestParamName is the param that carries the image digest of the component a
	// component Snapshot was created for. A param of this name that the PipelineRun already has is kept.
	ComponentImageDigestParamName = "image-digest"

	/*
	 * Build PipelineConstants
	 */
	// master branch in github/gitlab
	MasterBranch = "master"

	// main branch in github/gitlab
	MainBranch = "main"

	// GitRefBranchPrefix is the git prefix denoting a reference is a branch
	GitRefBranchPrefix = "refs/heads/"

	// PipelineAsCodeSourceBranchAnnotation is the branch name of the the pull request is created from
	PipelineAsCodeSourceBranchAnnotation = "pipelinesascode.tekton.dev/source-branch"

	// PipelineAsCodeSourceRepoOrg is the repo org build PLR is triggered by
	PipelineAsCodeSourceRepoOrg = "pipelinesascode.tekton.dev/url-org"

	// PipelineAsCodePullRequestLabel is the type of event which triggered the pipelinerun in build service
	PipelineAsCodePullRequestLabel = "pipelinesascode.tekton.dev/pull-request"

	// PipelineAsCodeEventTypeLabel is the type of event which triggered the pipelinerun in build service
	PipelineAsCodeEventTypeLabel = "pipelinesascode.tekton.dev/event-type"

	// PipelineAsCodePushType is the type of push event which triggered the pipelinerun in build service
	PipelineAsCodePushType = "push"

	// PipelineAsCodeGLPushType is the type of gitlab push event which triggered the pipelinerun in build service
	PipelineAsCodeGLPushType = "Push"

	// PipelineAsCodeGitHubMergeQueueBranchPrefix is the prefix added to temporary branches which are created for merge queues
	PipelineAsCodeGitHubMergeQueueBranchPrefix = "gh-readonly-queue/"

	// PipelineAsCodeTargetBranchAnnotation is the target/base branch for the event
	// (pipelinesascode.tekton.dev/branch). For push/commit-comment events this equals
	// source-branch; for pull_request events it differs.
	PipelineAsCodeTargetBranchAnnotation = "pipelinesascode.tekton.dev/branch"

	/*
	 * Utils constants
	 */
	// PipelineRunTypeLabel contains the type of the PipelineRunTypeLabel.
	// Use keys.PipelineType() for new code.
	// Migration note: retained during ComponentGroup migration; remove after migration is complete.
	PipelineRunTypeLabel = keys.PrefixPipelinesOld + "/type"

	// PipelineRunBuildType is the type denoting a build PipelineRun.
	PipelineRunBuildType = "build"

	// PipelineRunTestType is the type denoting a test PipelineRun.
	PipelineRunTestType = "test"

	// PipelineRunComponentLabel is the label denoting the application.
	// Use keys.BuildComponent() for new code.
	// Migration note: retained during ComponentGroup migration; remove after migration is complete.
	PipelineRunComponentLabel = keys.PrefixAppstudio + "/component"

	// PipelineRunComponentVersionLabel is the label denoting the componentVersion for the build
	PipelineRunComponentVersionLabel = "build.konflux-ci.dev/version"

	// Migration note: retained during ComponentGroup migration; remove after migration is complete.
	PipelineRunComponentVersionContextAnnotation = "appstudio.openshift.io/context"

	// PipelineRunApplicationLabel is the label denoting the application.
	// Migration note: retained during ComponentGroup migration; remove after migration is complete.
	PipelineRunApplicationLabel = keys.PrefixAppstudio + "/application"

	// PipelineRunChainsSignedAnnotation is the label added by Tekton Chains to signed PipelineRuns
	PipelineRunChainsSignedAnnotation = "chains.tekton.dev/signed"

	// PipelineRunImageUrlParamName name of image url output param
	PipelineRunImageUrlParamName = "IMAGE_URL"

	// PipelineRunImageDigestParamName name of image digest in PipelineRun result param
	PipelineRunImageDigestParamName = "IMAGE_DIGEST"

	// PipelineRunChainsGitUrlParamName name of param chains repo url
	PipelineRunChainsGitUrlParamName = "CHAINS-GIT_URL"

	// PipelineRunChainsGitCommitParamName name of param repo chains commit
	PipelineRunChainsGitCommitParamName = "CHAINS-GIT_COMMIT"

	// PipelineRunShouldReleaseResultName is the name of the SHOULD_RELEASE result in build PipelineRuns
	PipelineRunShouldReleaseResultName = "SHOULD_RELEASE"

	/*
	 * Nudge PipelineRun constants
	 */

	// NudgeProcessedAnnotation marks a build PLR as having already been processed for nudging.
	// Renamed from build.appstudio.openshift.io/component-nudge-processed to avoid interference
	// with build-service, which sets the old key unconditionally. PLRs annotated with the old key
	// by IS before this change are not recognized by the idempotency guard, but any duplicate
	// nudge PLR creation is safe because Renovate is idempotent.
	NudgeProcessedAnnotation = "test.appstudio.openshift.io/component-nudge-processed"

	// The following NudgeSkip* constants are the sentinel values written to NudgeProcessedAnnotation
	// when the buildpipeline controller decides NOT to create a nudge PipelineRun. On success the
	// controller instead writes the comma-separated list of nudged component names.

	// NudgeSkipNoMatchingEdges indicates no matching nudge edges were found for the component.
	NudgeSkipNoMatchingEdges = "no-matching-edges"
	// NudgeSkipNoValidTargets indicates no valid nudge targets were found.
	NudgeSkipNoValidTargets = "no-valid-targets"
	// NudgeSkipBuildResultError indicates the build result could not be read.
	NudgeSkipBuildResultError = "build-result-error"
	// NudgeSkipCredentialsError indicates an error occurred while resolving credentials.
	NudgeSkipCredentialsError = "credentials-error"
	// NudgeSkipNoCredentials indicates no credentials were found.
	NudgeSkipNoCredentials = "no-credentials"
	// NudgeSkipCredentialsUnavailable indicates credentials were found but unavailable.
	NudgeSkipCredentialsUnavailable = "credentials-unavailable"
	// NudgeSkipCreateFailed indicates the nudge PipelineRun could not be set up (its Secret or
	// ConfigMaps were not created) in NudgeMaxCreateAttempts attempts.
	NudgeSkipCreateFailed = "create-failed"

	// NudgeCreateFailuresAnnotation on a build PLR counts the attempts whose nudge PipelineRun was
	// cancelled because its support objects could not be created. The next attempt uses another
	// nudge PipelineRun name, derived from this count.
	NudgeCreateFailuresAnnotation = "test.appstudio.openshift.io/nudge-create-failures"

	// NudgeMaxCreateAttempts is how many times the nudge PipelineRun is set up for one build PLR
	// before the nudge is given up.
	NudgeMaxCreateAttempts = 3

	// NudgeSimpleBranchAnnotation on a Component controls simplified branch naming for nudge PRs
	NudgeSimpleBranchAnnotation = "build.appstudio.openshift.io/build-nudge-simple-branch"

	// NudgeFilesAnnotation on a build PLR restricts which files Renovate updates
	NudgeFilesAnnotation = "build.appstudio.openshift.io/build-nudge-files"

	// NudgeTypeLabel labels a PipelineRun as a nudge pipeline
	NudgeTypeLabel = "build.konflux-ci.dev/type"

	// NudgePipelineRunTypeValue is the value for the nudge type label
	NudgePipelineRunTypeValue = "nudge"

	// NudgedComponentsAnnotation lists target components being nudged
	NudgedComponentsAnnotation = "build.appstudio.redhat.com/nudged-components"

	// NudgingCommitAnnotation records the source commit hash
	NudgingCommitAnnotation = "build.appstudio.redhat.com/nudging-commit"

	// NudgingComponentAnnotation records the source component name
	NudgingComponentAnnotation = "build.appstudio.redhat.com/nudging-component"

	// NudgingImageAnnotation records the built image reference
	NudgingImageAnnotation = "build.appstudio.redhat.com/nudging-image"

	// NudgingPipelineAnnotation records the source build PLR name
	NudgingPipelineAnnotation = "build.appstudio.redhat.com/nudging-pipeline"

	// NudgingComponentsAnnotation lists source component names on batched nudge PipelineRuns (JSON array).
	NudgingComponentsAnnotation = "build.konflux-ci.dev/nudging-components"

	// NudgingDigestsAnnotation maps source component names to image digests on batched nudge PLRs (JSON object).
	NudgingDigestsAnnotation = "build.konflux-ci.dev/nudging-digests"

	// NudgeBatchIDAnnotation links a batched nudge PipelineRun to the NudgeConfig active batch entry.
	NudgeBatchIDAnnotation = "build.konflux-ci.dev/batch-id"

	// NudgeBatchBranchPrefix is the Renovate branch prefix for batched nudges (target name is appended).
	NudgeBatchBranchPrefix = "konflux/nudge-batch/"

	// GitRepoAtShaAnnotation on a build PLR links to the source repo at the built commit
	GitRepoAtShaAnnotation = "build.appstudio.openshift.io/repo-url-at-sha"

	/*
	 * Renovate defaults
	 */

	// RenovateImageEnvName is the env var to override the Renovate image
	RenovateImageEnvName = "RENOVATE_IMAGE"

	// DefaultRenovateImageUrl is the default Renovate container image
	DefaultRenovateImageUrl = "quay.io/konflux-ci/mintmaker-renovate-image:29a2f31"

	// DefaultRenovateUser is the default git username for Renovate
	DefaultRenovateUser = "red-hat-konflux"

	// DefaultRenovateLabel is the label applied to Renovate PRs
	DefaultRenovateLabel = "konflux-nudge"

	// BranchPrefix is the branch prefix for nudge PRs
	BranchPrefix = "konflux/component-updates/"

	// DefaultNudgeFiles is the default file match pattern for Renovate
	DefaultNudgeFiles = ".*Dockerfile.*, .*.yaml, .*Containerfile.*"

	// NamespaceWideRenovateConfigMapName is the name of the namespace-wide custom Renovate config
	NamespaceWideRenovateConfigMapName = "namespace-wide-nudging-renovate-config"

	// CustomRenovateConfigMapAnnotation on a Component points to a per-component custom Renovate ConfigMap
	CustomRenovateConfigMapAnnotation = "build.appstudio.openshift.io/nudge_renovate_config_map"

	// CaConfigMapLabel identifies ConfigMaps containing trusted CA bundles
	CaConfigMapLabel = "config.openshift.io/inject-trusted-cabundle"

	// TenantCaConfigMapName is the ConfigMap with the trusted CA bundle that every tenant namespace
	// gets (injected by Kyverno, or by trust-manager on IBM/ROKS). Nudge PipelineRuns mount it directly.
	TenantCaConfigMapName = "trusted-ca"

	// CaConfigMapKey is the key in CA ConfigMaps
	CaConfigMapKey = "ca-bundle.crt"

	// CaFilePath is the filename for the CA bundle mount
	CaFilePath = "tls-ca-bundle.pem"

	// CaMountPath is where the CA bundle is mounted in the Renovate container
	CaMountPath = "/etc/pki/ca-trust/extracted/pem"

	// CaVolumeMountName is the volume name for the CA bundle
	CaVolumeMountName = "trusted-ca"

	// NudgeSecretVolumeName is the volume name under which the nudge Secret (tokens and registry
	// credentials) is mounted in the Renovate container. It is a fixed name so it stays a valid
	// DNS label whatever the PipelineRun name length.
	NudgeSecretVolumeName = "nudge-secrets"

	// NudgeSecretMountPath is where the nudge Secret is mounted in the Renovate container. Each key
	// becomes a file that the Renovate command exports as the TOKEN_<key> environment variable.
	NudgeSecretMountPath = "/secrets"

	/*
	 * Build-service PaC secret constants (for GitHub App auth)
	 */

	// PipelinesAsCodeGitHubAppSecretName is the global PaC secret for GitHub App auth
	PipelinesAsCodeGitHubAppSecretName = "pipelines-as-code-secret"

	// PipelinesAsCodeGithubAppIdKey is the key for the GitHub App ID in the PaC secret
	PipelinesAsCodeGithubAppIdKey = "github-application-id"

	// PipelinesAsCodeGithubPrivateKey is the key for the GitHub App private key in the PaC secret
	PipelinesAsCodeGithubPrivateKey = "github-private-key"

	// DefaultPipelineServiceAccount is the default ServiceAccount used by build PipelineRuns
	DefaultPipelineServiceAccount = "appstudio-pipeline"
)

var (
	// PipelinesTypeLabel is the label used to describe the type of pipeline
	PipelinesTypeLabel = fmt.Sprintf("%s/%s", PipelinesLabelPrefix, "type")

	// TestNameLabel is the label used to specify the name of the Test associated with the PipelineRun
	TestNameLabel = fmt.Sprintf("%s/%s", TestLabelPrefix, "name")

	// ScenarioNameLabel is the label used to specify the name of the IntegrationTestScenario associated with the PipelineRun
	ScenarioNameLabel = fmt.Sprintf("%s/%s", TestLabelPrefix, "scenario")

	// SnapshotNameLabel is the label of specific the name of the snapshot associated with PipelineRun
	SnapshotNameLabel = fmt.Sprintf("%s/%s", ResourceLabelSuffix, "snapshot")

	// SnapshotNamesLabel is the label of the list of snapshots associated with PipelineRun
	SnapshotNamesLabel = fmt.Sprintf("%s/%s", ResourceLabelSuffix, "snapshots")

	// EnvironmentNameLabel is the label of specific the name of the environment associated with PipelineRun
	EnvironmentNameLabel = fmt.Sprintf("%s/%s", ResourceLabelSuffix, "environment")

	// ApplicationNameLabel is the label of specific the name of the Application associated with PipelineRun
	ApplicationNameLabel = fmt.Sprintf("%s/%s", ResourceLabelSuffix, "application")

	// ComponentGroupNameLabel is the label containing the name of the ComponentGroup associated with PipelineRun
	ComponentGroupNameLabel = fmt.Sprintf("%s/%s", ResourceLabelSuffix, "component-group")

	// ComponentNameLabel is the label of specific the name of the component associated with PipelineRun
	ComponentNameLabel = fmt.Sprintf("%s/%s", ResourceLabelSuffix, "component")

	// OptionalLabel is the label used to specify if an IntegrationTestScenario is allowed to fail
	OptionalLabel = fmt.Sprintf("%s/%s", TestLabelPrefix, "optional")
)
