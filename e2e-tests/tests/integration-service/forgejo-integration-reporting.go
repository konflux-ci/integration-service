package integration

import (
	"fmt"
	"os"
	"strings"
	"time"

	"codeberg.org/mvdkleijn/forgejo-sdk/forgejo/v4"

	appstudioApi "github.com/konflux-ci/application-api/api/v1alpha1"
	integrationv1beta2 "github.com/konflux-ci/integration-service/api/v1beta2"
	"github.com/konflux-ci/integration-service/e2e-tests/pkg/clients/git"
	"github.com/konflux-ci/integration-service/e2e-tests/pkg/constants"
	"github.com/konflux-ci/integration-service/e2e-tests/pkg/framework"
	"github.com/konflux-ci/integration-service/e2e-tests/pkg/utils"
	"github.com/konflux-ci/integration-service/e2e-tests/pkg/utils/build"
	"github.com/konflux-ci/integration-service/gitops"

	ginkgo "github.com/onsi/ginkgo/v2"
	gomega "github.com/onsi/gomega"
	pipeline "github.com/tektoncd/pipeline/pkg/apis/pipeline/v1"
)

var _ = framework.IntegrationServiceSuiteDescribe("Forgejo Status Reporting of Integration tests", ginkgo.Label("integration-service", "forgejo-status-reporting"), func() {
	defer ginkgo.GinkgoRecover()

	var f *framework.Framework
	var err error

	var mrID int
	var mrSha, forgejoToken string
	var snapshot, snapshotPush *appstudioApi.Snapshot
	var component *appstudioApi.Component
	var buildPipelineRun, buildPipelineRunPush, testPipelinerun *pipeline.PipelineRun
	var integrationTestScenarioPass *integrationv1beta2.IntegrationTestScenario
	var applicationName, componentName, componentBaseBranchName, pacBranchName, testNamespace string

	var gitClient git.Client
	var forgejoGitClient *git.ForgejoClient
	var reportingRepoURL, reportingRepository string

	ginkgo.AfterEach(framework.ReportFailure(&f))

	ginkgo.Describe("Forgejo with status reporting of Integration tests in the associated merge request", ginkgo.Ordered, func() {
		ginkgo.BeforeAll(func() {
			if os.Getenv(constants.SKIP_PAC_TESTS_ENV) == "true" {
				ginkgo.Skip("Skipping this test due to configuration issue with Spray proxy")
			}

			f, err = framework.NewFramework(utils.GetGeneratedNamespace("forgejo-rep"))
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			testNamespace = f.UserNamespace

			if utils.IsPrivateHostname(f.OpenshiftConsoleHost) {
				ginkgo.Skip("Using private cluster (not reachable from Forgejo/Codeberg), skipping...")
			}

			if f.AsKubeAdmin.CommonController.Forgejo == nil {
				ginkgo.Fail("Codeberg/Forgejo client unavailable; check Codeberg access from CI")
			}

			applicationName = createApplication(*f, testNamespace)

			gomega.Eventually(func() error {
				_, err := f.AsKubeAdmin.HasController.GetApplication(applicationName, testNamespace)
				return err
			}, time.Minute*2, time.Second*5).Should(gomega.Succeed(),
				fmt.Sprintf("Application %s should be available in namespace %s", applicationName, testNamespace))

			integrationTestScenarioPass, err = f.AsKubeAdmin.IntegrationController.CreateIntegrationTestScenario("", applicationName, testNamespace, gitURL, revision, pathInRepoPass, "", []string{}, nil, false)
			gomega.Expect(err).ShouldNot(gomega.HaveOccurred())

			componentName = fmt.Sprintf("%s-%s", "test-comp-pac-forgejo", utils.GenerateRandomString(6))
			pacBranchName = constants.PaCPullRequestBranchPrefix + componentName
			componentBaseBranchName = fmt.Sprintf("base-forgejo-%s", utils.GenerateRandomString(6))

			forgejoToken = utils.GetEnv(constants.CODEBERG_BOT_TOKEN_ENV, "")
			gomega.Expect(forgejoToken).ShouldNot(gomega.BeEmpty(), fmt.Sprintf("'%s' env var is not set", constants.CODEBERG_BOT_TOKEN_ENV))
			forgejoGitClient = git.NewForgejoClient(f.AsKubeAdmin.CommonController.Forgejo)
			gitClient = forgejoGitClient

			reportingRepository = fmt.Sprintf("%s/%s", forgejoOrg, forgejoComponentRepoName+"-"+utils.GenerateRandomString(6))
			err = gitClient.ForkRepository(forgejoProjectIDForStatusReporting, reportingRepository)
			gomega.Expect(err).ShouldNot(gomega.HaveOccurred())

			reportingRepoURL = fmt.Sprintf("https://codeberg.org/%s", reportingRepository)

			err = build.CreateCodebergBuildSecret(f, "forgejo-build-secret", map[string]string{}, forgejoToken)
			gomega.Expect(err).ShouldNot(gomega.HaveOccurred())

			err = gitClient.CreateBranch(reportingRepository, componentDefaultBranch, "", componentBaseBranchName)
			gomega.Expect(err).ShouldNot(gomega.HaveOccurred())
		})

		ginkgo.AfterAll(func() {
			// Always remove the fork. Forgejo allows one fork per org per source
			// repo, so a fork leaked by a failed run makes the next run fail with
			// 409 (STONEINTG-1952). Deletion is best-effort so a Codeberg error
			// does not mask the original test failure.
			if gitClient != nil && reportingRepository != "" {
				if mrID != 0 {
					if err := gitClient.DeleteBranchAndClosePullRequest(reportingRepository, mrID); err != nil {
						ginkgo.GinkgoWriter.Printf("failed to close pull request #%d in %s: %v\n", mrID, reportingRepository, err)
					}
				}
				if err := gitClient.DeleteRepositoryIfExists(reportingRepository); err != nil {
					ginkgo.GinkgoWriter.Printf("failed to delete repository %s: %v\n", reportingRepository, err)
				}
			}

			if !ginkgo.CurrentSpecReport().Failed() {
				gomega.Expect(f.AsKubeAdmin.HasController.DeleteAllComponentsInASpecificNamespace(testNamespace, time.Minute*2)).To(gomega.Succeed())
				gomega.Expect(f.AsKubeAdmin.HasController.DeleteAllApplicationsInASpecificNamespace(testNamespace, time.Minute*2)).To(gomega.Succeed())
			}
		})

		ginkgo.When("a new Component with specified custom branch is created", ginkgo.Label("custom-branch"), func() {
			ginkgo.BeforeAll(func() {
				componentObj := appstudioApi.ComponentSpec{
					ComponentName: componentName,
					Application:   applicationName,
					Source: appstudioApi.ComponentSource{
						ComponentSourceUnion: appstudioApi.ComponentSourceUnion{
							GitSource: &appstudioApi.GitSource{
								URL:           reportingRepoURL,
								Revision:      componentBaseBranchName,
								DockerfileURL: "Dockerfile",
							},
						},
					},
				}
				buildPipelineAnnotation := build.GetBuildPipelineBundleAnnotation(constants.DockerBuild)
				gitProviderAnnotation := map[string]string{"git-provider": "forgejo"}

				ensureBuildPipelineServiceAccount(*f, testNamespace, componentName)
				component, err = f.AsKubeAdmin.HasController.CreateComponentCheckImageRepository(componentObj, testNamespace, "", "", applicationName, false,
					utils.MergeMaps(
						utils.MergeMaps(utils.MergeMaps(constants.ComponentPaCRequestAnnotation, constants.ImageControllerAnnotationRequestPublicRepo), buildPipelineAnnotation),
						gitProviderAnnotation,
					))
				gomega.Expect(err).ShouldNot(gomega.HaveOccurred())

				gomega.Eventually(func() error {
					_, getErr := f.AsKubeAdmin.TektonController.GetRepositoryParams(componentName, testNamespace)
					return getErr
				}, time.Minute*5, time.Second*5).Should(gomega.Succeed(),
					fmt.Sprintf("timed out waiting for PaC Repository CR for component %s in namespace %s", componentName, testNamespace))

				gomega.Eventually(func() bool {
					prs, listErr := git.ListPullRequestsWithRetry(gitClient, reportingRepository)
					if listErr != nil {
						ginkgo.GinkgoWriter.Printf("error listing pull requests while waiting for PaC init PR: %v\n", listErr)
						return false
					}
					for _, pr := range prs {
						if pr.SourceBranch == pacBranchName {
							mrID = pr.Number
							mrSha = pr.HeadSHA
							return true
						}
					}
					return false
				}, shortTimeout, constants.PipelineRunPollingInterval).Should(gomega.BeTrue(),
					fmt.Sprintf("timed out waiting for PaC init PR (branch %s) to be created in %s", pacBranchName, reportingRepository))
			})

			ginkgo.It("should have a related ephemeral PR created", func() {
				gomega.Expect(mrID).NotTo(gomega.BeZero())
				gomega.Expect(mrSha).ToNot(gomega.BeEmpty())
				gomega.Expect(pacBranchName).ToNot(gomega.BeEmpty())
			})

			ginkgo.It("applies a pre-built pull request PipelineRun", func() {
				buildPipelineRun, err = applyPrebuiltForgejoStatusReportingBuildPLR(f, testNamespace, applicationName, componentName, mrID, mrSha, pacBranchName, reportingRepoURL, reportingRepository, prebuiltBuildPLRSpec{})
				gomega.Expect(err).NotTo(gomega.HaveOccurred(), "Failed to create Forgejo status-reporting pre-built PipelineRun")
			})

			ginkgo.It("does not contain an annotation with a Snapshot Name", func() {
				gomega.Expect(buildPipelineRun.Annotations[snapshotAnnotation]).To(gomega.Equal(""))
			})

			ginkgo.It(fmt.Sprintf("the PipelineRun should eventually finish successfully for component %s", componentName), func() {
				str, err := f.AsKubeAdmin.IntegrationController.WaitForBuildPipelineToBeFinished(testNamespace, applicationName, component.Name, mrSha)
				gomega.Expect(str).To(gomega.BeEmpty())
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
			})
		})

		ginkgo.When("the PaC build pipelineRun run succeeded", func() {
			ginkgo.It("checks if the BuildPipelineRun has the annotation of chains signed", func() {
				gomega.Expect(f.AsKubeDeveloper.IntegrationController.WaitForBuildPipelineRunToGetAnnotated(testNamespace, applicationName, componentName, chainsSignedAnnotation)).To(gomega.Succeed())
			})

			ginkgo.It("checks if the Snapshot is created", func() {
				snapshot, err = f.AsKubeDeveloper.IntegrationController.WaitForSnapshotToGetCreated("", buildPipelineRun.Name, componentName, testNamespace)
				gomega.Expect(err).ToNot(gomega.HaveOccurred())
			})

			ginkgo.It("checks if the Build PipelineRun got annotated with Snapshot name", func() {
				gomega.Expect(f.AsKubeDeveloper.IntegrationController.WaitForBuildPipelineRunToGetAnnotated(testNamespace, applicationName, componentName, snapshotAnnotation)).To(gomega.Succeed())
			})
		})

		ginkgo.When("the Snapshot was created", func() {
			ginkgo.It("should find the Integration Test Scenario PipelineRun", func() {
				testPipelinerun, err = f.AsKubeDeveloper.IntegrationController.WaitForIntegrationPipelineToGetStarted(integrationTestScenarioPass.Name, snapshot.Name, testNamespace)
				gomega.Expect(err).ToNot(gomega.HaveOccurred())
				gomega.Expect(testPipelinerun.Labels[snapshotAnnotation]).To(gomega.ContainSubstring(snapshot.Name))
				gomega.Expect(testPipelinerun.Labels[scenarioAnnotation]).To(gomega.ContainSubstring(integrationTestScenarioPass.Name))
			})
		})

		ginkgo.When("Integration PipelineRun is created", func() {
			ginkgo.It("should eventually complete successfully", func() {
				gomega.Expect(f.AsKubeAdmin.IntegrationController.WaitForIntegrationPipelineToBeFinished(integrationTestScenarioPass, snapshot, testNamespace)).To(gomega.Succeed(),
					fmt.Sprintf("Error when waiting for an integration pipelinerun for snapshot %s/%s to finish", testNamespace, snapshot.GetName()))
			})

			ginkgo.It("eventually leads to the integration test PipelineRun's Pass status reported at MR commit status", func() {
				gomega.Expect(
					forgejoGitClient.GetCommitStatusConclusion(integrationTestScenarioPass.Name, reportingRepository, mrSha, mrID),
				).To(gomega.Equal(integrationPipelineRunCommitStatusSuccess))
			})

			ginkgo.It("validates at least one MR comment contains the final integration test result", func() {
				gomega.Eventually(func() bool {
					owner, repo, ok := strings.Cut(reportingRepository, "/")
					if !ok {
						return false
					}
					comments, _, err := f.AsKubeAdmin.CommonController.Forgejo.GetClient().ListIssueComments(owner, repo, int64(mrID), forgejo.ListIssueCommentOptions{})
					if err != nil {
						ginkgo.GinkgoWriter.Printf("failed to list issue/PR comments: %v\n", err)
						return false
					}
					for _, c := range comments {
						if c == nil {
							continue
						}
						body := c.Body
						if strings.Contains(body, integrationTestScenarioPass.Name) {
							return true
						}
						if strings.Contains(body, "integration") &&
							(strings.Contains(body, "pass") || strings.Contains(body, "success")) {
							return true
						}
					}
					return false
				}, shortTimeout, constants.PipelineRunPollingInterval).Should(gomega.BeTrue(),
					fmt.Sprintf("no MR comment found containing integration test result for PR #%d in project %s", mrID, reportingRepository))
			})

			ginkgo.It("applies a pre-built push PipelineRun", func() {
				buildPipelineRunPush, err = applyPrebuiltForgejoStatusReportingBuildPLR(f, testNamespace, applicationName, componentName, mrID, mrSha, componentDefaultBranch, reportingRepoURL, reportingRepository, prebuiltBuildPLRSpec{
					EventType:  gitops.PipelineAsCodePushType,
					TimeOffset: 2 * time.Minute,
				})
				gomega.Expect(err).NotTo(gomega.HaveOccurred(), "Failed to create Forgejo status-reporting pre-built push PipelineRun")
			})

			ginkgo.It("checks if the push Snapshot is created", func() {
				snapshotPush, err = f.AsKubeDeveloper.IntegrationController.WaitForSnapshotToGetCreated("", buildPipelineRunPush.Name, componentName, testNamespace)
				gomega.Expect(err).ToNot(gomega.HaveOccurred())
			})
		})

		ginkgo.When("Run integration tests after Merged MR", func() {
			ginkgo.It("should eventually complete successfully", func() {
				gomega.Expect(f.AsKubeAdmin.IntegrationController.WaitForIntegrationPipelineToBeFinished(integrationTestScenarioPass, snapshotPush, testNamespace)).To(gomega.Succeed(),
					fmt.Sprintf("Error when waiting for an integration pipelinerun for snapshot %s/%s to finish", testNamespace, snapshotPush.GetName()))
			})

			ginkgo.It("eventually leads to the integration test PipelineRun's Pass status reported at MR commit status", func() {
				gomega.Expect(
					forgejoGitClient.GetCommitStatusConclusion(integrationTestScenarioPass.Name, reportingRepository, mrSha, mrID),
				).To(gomega.Equal(integrationPipelineRunCommitStatusSuccess))
			})
		})
	})
})

func applyPrebuiltForgejoStatusReportingBuildPLR(f *framework.Framework, namespace, applicationName, componentName string, prNumber int, prHeadSha, sourceBranch, reportingRepoURL, reportingRepository string, spec prebuiltBuildPLRSpec) (*pipeline.PipelineRun, error) {
	if spec.Image == "" {
		spec.Image = prebuiltImageForStatusReporting
	}
	if spec.PullRequestNumber == 0 {
		spec.PullRequestNumber = prNumber
	}
	if spec.SHA == "" {
		spec.SHA = prHeadSha
	}
	if spec.SourceBranch == "" {
		spec.SourceBranch = sourceBranch
	}
	if spec.TargetBranch == "" {
		spec.TargetBranch = componentDefaultBranch
	}
	if spec.RepoName == "" {
		_, repo, ok := strings.Cut(reportingRepository, "/")
		if ok {
			spec.RepoName = repo
		}
	}
	if spec.RepoURL == "" {
		spec.RepoURL = reportingRepoURL
	}
	if spec.SourceRepoOrg == "" {
		spec.SourceRepoOrg = forgejoOrg
	}
	if spec.GitProvider == "" {
		spec.GitProvider = gitops.PipelineAsCodeForgejoProviderType
	}
	return applyPrebuiltBuildPLR(f, namespace, applicationName, componentName, spec, false)
}
