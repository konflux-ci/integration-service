package integration

import (
	"fmt"
	"time"

	"github.com/konflux-ci/integration-service/e2e-tests/pkg/constants"
	"github.com/konflux-ci/integration-service/e2e-tests/pkg/utils"
	"github.com/konflux-ci/integration-service/gitops"
	"github.com/konflux-ci/integration-service/helpers"
	tektonconsts "github.com/konflux-ci/integration-service/tekton/consts"
)

const (
	EnvironmentName                = "development"
	gitURL                         = "https://github.com/konflux-ci/integration-examples.git"
	revision                       = "6a7c81802e785aa869f82301afe61f4e9775772b"
	pathInRepoPass                 = "pipelines/integration_resolver_pipeline_pass.yaml"
	pathInRepoPassPipelinerun      = "pipelineruns/integration_resolver_pipelinerun_pass.yaml"
	pathIntegrationPipelineWithEnv = "pipelines/integration_resolver_pipeline_environment_pass.yaml"
	pathInRepoFail                 = "pipelines/integration_resolver_pipeline_fail.yaml"
	pathInRepoTask                 = "tasks/integration_resolver_task_pass.yaml"
	autoReleasePlan                = "auto-releaseplan"
	targetReleaseNamespace         = "default"

	// component Repo Names
	componentRepoNameForResolution         = "konflux-test-integration-resolution"
	componentRepoNameForGeneralIntegration = "konflux-test-integration"
	componentRepoNameForGroupIntegration   = "konflux-test-integration-clone"
	componentRepoNameForStatusReporting    = "konflux-test-integration-status-report"

	// prebuilt PLR dummy file paths
	statusReportingDummyPRFilePath        = ".e2e/status-reporting/prebuilt-plr-pr.txt"
	gitlabStatusReportingDummyMRFilePath  = ".e2e/status-reporting/prebuilt-plr-mr.txt"
	forgejoStatusReportingDummyPRFilePath = ".e2e/status-reporting/prebuilt-plr-pr.txt"

	// e2e image locations
	prebuiltImageForGeneralIntegration   = "quay.io/redhat-appstudio-qe/integ-svc-e2e"
	prebuiltImageForStatusReporting      = "quay.io/redhat-appstudio-qe/integ-svc-status-report-e2e"
	prebuiltImageForGroupIntegration     = "quay.io/redhat-appstudio-qe/integ-svc-clone-e2e"
	prebuiltImageForMultiComponentGo     = "quay.io/redhat-appstudio-qe/integ-svc-multi-go-e2e"
	prebuiltImageForMultiComponentPython = "quay.io/redhat-appstudio-qe/integ-svc-multi-python-e2e"
	e2eImageTag                          = "latest"

	multiComponentRepoNameForGroupSnapshot = "group-snapshot-multi-component"
	multiComponentDefaultBranch            = "onboarding"
	multiComponentGitRevision              = "3e28382b033d5bb9b8653fd976e95d4170576ecb"
	multiRepoComponentGitRevision          = "92ab60a700c21f78aeb689c4ad003347d93cedc0"
	gitlabComponentRepoName                = "hacbs-test-project-integration"
	// Codeberg template for Forgejo integration status-reporting tests (see https://codeberg.org/konflux-qe/konflux-test-integration).
	forgejoComponentRepoName                  = "konflux-test-integration"
	componentDefaultBranch                    = "onboarding"
	fallbackBranchName                        = "main"
	componentRevision                         = "db869021800130db9c2b12a2218ced0c014a8c25"
	statusReportComponentRevision             = "838721d47f9fc3e6ebd81264de0b486d58019bfc"
	gitlabComponentRevision                   = "b35755c9c3bfa81bf08c412ea01549791fbdeb0b"
	referenceDoesntExist                      = "Reference does not exist"
	checkrunStatusCompleted                   = "completed"
	checkrunConclusionSuccess                 = "success"
	checkrunConclusionFailure                 = "failure"
	integrationPipelineRunCommitStatusSuccess = "success"
	integrationPipelineRunCommitStatusFail    = "failed"
	spaceRequestCronJobNamespace              = "spacerequest-cleaner"
	spaceRequestCronJobName                   = "spacerequest-cleaner"
	spaceRequestNamePrefix                    = "task-spacerequest-"

	snapshotAnnotation                       = gitops.SnapshotLabel
	scenarioAnnotation                       = gitops.SnapshotTestScenarioLabel
	groupSnapshotAnnotation                  = gitops.PRGroupAnnotation
	testGroupSnapshotAnnotation              = gitops.GroupSnapshotInfoAnnotation
	snapshotStatusAnnotation                 = gitops.SnapshotTestsStatusAnnotation
	gitReportingFailureAnnotation            = gitops.GitReportingFailureAnnotation
	pipelinerunFinalizerByIntegrationService = helpers.IntegrationPipelineRunFinalizer
	snapshotRerunLabel                       = gitops.SnapshotIntegrationTestRun
	snapshotCreationReport                   = helpers.SnapshotCreationReportAnnotation
	createSnapshotStatusAnnotation           = helpers.CreateSnapshotAnnotationName
	pipelinesAsCodeGitProviderAnnotation     = gitops.PipelineAsCodeGitProviderAnnotation
	chainsSignedAnnotation                   = tektonconsts.PipelineRunChainsSignedAnnotation

	shortTimeout     = time.Duration(10 * time.Minute)
	longTimeout      = time.Duration(15 * time.Minute)
	superLongTimeout = time.Duration(20 * time.Minute)
)

var (
	componentGitSourceURLForGeneralIntegration    = fmt.Sprintf("https://github.com/%s/%s", utils.GetEnv(constants.GITHUB_E2E_ORGANIZATION_ENV, "redhat-appstudio-qe"), componentRepoNameForGeneralIntegration)
	componentGitSourceURLForGroupIntegration      = fmt.Sprintf("https://github.com/%s/%s", utils.GetEnv(constants.GITHUB_E2E_ORGANIZATION_ENV, "redhat-appstudio-qe"), componentRepoNameForGroupIntegration)
	componentGitSourceURLForStatusReporting       = fmt.Sprintf("https://github.com/%s/%s", utils.GetEnv(constants.GITHUB_E2E_ORGANIZATION_ENV, "redhat-appstudio-qe"), componentRepoNameForStatusReporting)
	multiComponentGitSourceURLForGroupSnapshotA   = fmt.Sprintf("https://github.com/%s/%s", utils.GetEnv(constants.GITHUB_E2E_ORGANIZATION_ENV, "redhat-appstudio-qe"), multiComponentRepoNameForGroupSnapshot)
	multiComponentGitSourceURLForGroupSnapshotB   = fmt.Sprintf("https://github.com/%s/%s", utils.GetEnv(constants.GITHUB_E2E_ORGANIZATION_ENV, "redhat-appstudio-qe"), multiComponentRepoNameForGroupSnapshot)
	multiComponentContextDirs                     = []string{"go-component", "python-component"}
	gitlabOrg                                     = utils.GetEnv(constants.GITLAB_QE_ORG_ENV, constants.DefaultGitLabQEOrg)
	gitlabProjectIDForStatusReporting             = fmt.Sprintf("%s/%s", gitlabOrg, gitlabComponentRepoName)
	gitlabComponentGitSourceURLForStatusReporting = fmt.Sprintf("https://gitlab.com/%s/%s", gitlabOrg, gitlabComponentRepoName)
	forgejoOrg                                    = utils.GetEnv(constants.CODEBERG_QE_ORG_ENV, constants.DefaultCodebergQEOrg)
	forgejoProjectIDForStatusReporting            = fmt.Sprintf("%s/%s", forgejoOrg, forgejoComponentRepoName)
)
