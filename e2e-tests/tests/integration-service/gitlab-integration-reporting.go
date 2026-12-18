package integration

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	appstudioApi "github.com/konflux-ci/application-api/api/v1alpha1"
	integrationv1beta2 "github.com/konflux-ci/integration-service/api/v1beta2"
	"github.com/konflux-ci/integration-service/e2e-tests/pkg/constants"
	"github.com/konflux-ci/integration-service/e2e-tests/pkg/framework"
	"github.com/konflux-ci/integration-service/e2e-tests/pkg/utils"
	"github.com/konflux-ci/integration-service/e2e-tests/pkg/utils/build"
	"github.com/konflux-ci/integration-service/gitops"
	ginkgo "github.com/onsi/ginkgo/v2"
	gomega "github.com/onsi/gomega"
	pipeline "github.com/tektoncd/pipeline/pkg/apis/pipeline/v1"
)

var _ = framework.IntegrationServiceSuiteDescribe("Gitlab Status Reporting of Integration tests", ginkgo.Label("integration-service", "gitlab-status-reporting"), func() {
	defer ginkgo.GinkgoRecover()

	var f *framework.Framework
	var err error

	var mrID int64
	var mrSha, mrBranchName, projectID, projectNumericID, gitlabToken string
	var snapshot, snapshotPush *appstudioApi.Snapshot
	var component *appstudioApi.Component
	var buildPipelineRun, buildPipelineRunPush, testPipelinerun *pipeline.PipelineRun
	var integrationTestScenarioPass, integrationTestScenarioFail *integrationv1beta2.IntegrationTestScenario
	var applicationName, componentName, testNamespace string

	ginkgo.AfterEach(framework.ReportFailure(&f))

	ginkgo.Describe("Gitlab with status reporting of Integration tests in the assosiated merge request", ginkgo.Ordered, func() {
		ginkgo.BeforeAll(func() {
			if os.Getenv(constants.SKIP_PAC_TESTS_ENV) == "true" {
				ginkgo.Skip("Skipping this test due to configuration issue with Spray proxy")
			}

			f, err = framework.NewFramework(utils.GetGeneratedNamespace("gitlab-rep"))
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			testNamespace = f.UserNamespace

			if utils.IsPrivateHostname(f.OpenshiftConsoleHost) {
				ginkgo.Skip("Using private cluster (not reachable from GitLab), skipping...")
			}

			projectID = gitlabProjectIDForStatusReporting

			gitlabToken = utils.GetEnv(constants.GITLAB_BOT_TOKEN_ENV, "")
			gomega.Expect(gitlabToken).ShouldNot(gomega.BeEmpty(), fmt.Sprintf("'%s' env var is not set", constants.GITLAB_BOT_TOKEN_ENV))

			// Delete any pre-existing PAC-managed webhooks so PAC can register a
			// fresh one with the correct per-run HMAC token. Without this, the
			// stale webhook carries an old token that no longer matches what PAC
			// writes into pipelines-as-code-webhooks-secret, causing every GitLab
			// event to be rejected with "token does not match". Filtered to the
			// SMEE URL so only PAC-managed hooks are removed, not any manually
			// configured developer webhooks on the shared test repo.
			smeeChannel := utils.GetEnv("SMEE_CHANNEL", "")
			if smeeChannel != "" {
				gomega.Expect(f.AsKubeAdmin.CommonController.Gitlab.DeleteWebhooksByURL(projectID, smeeChannel)).To(gomega.Succeed())
			}

			err = f.AsKubeAdmin.CommonController.Gitlab.EnsureBranchExists(projectID, componentDefaultBranch, fallbackBranchName)
			gomega.Expect(err).ShouldNot(gomega.HaveOccurred())

			projectNumericIDInt, err := f.AsKubeAdmin.CommonController.Gitlab.GetProjectNumericID(projectID)
			gomega.Expect(err).ShouldNot(gomega.HaveOccurred())
			projectNumericID = strconv.FormatInt(projectNumericIDInt, 10)

			componentName = fmt.Sprintf("%s-%s", "test-comp-prebuilt-gitlab", utils.GenerateRandomString(6))
			mrID, mrSha, mrBranchName, err = createEphemeralGitlabStatusReportingMergeRequest(f, testNamespace, componentName, projectID)
			gomega.Expect(err).ShouldNot(gomega.HaveOccurred())

			applicationName = createApplication(*f, testNamespace)

			// Wait for application to be available before creating integration test scenarios
			gomega.Eventually(func() error {
				_, err := f.AsKubeAdmin.HasController.GetApplication(applicationName, testNamespace)
				return err
			}, time.Minute*2, time.Second*5).Should(gomega.Succeed(),
				fmt.Sprintf("Application %s should be available in namespace %s", applicationName, testNamespace))

			secretAnnotations := map[string]string{}
			err = build.CreateGitlabBuildSecret(f, "gitlab-build-secret", secretAnnotations, gitlabToken)
			gomega.Expect(err).ShouldNot(gomega.HaveOccurred())

			component = createGitlabComponentWithoutPACMergeRequest(*f, testNamespace, applicationName, componentName)
			gomega.Eventually(func() error {
				_, err := f.AsKubeAdmin.TektonController.GetRepositoryParams(componentName, testNamespace)
				return err
			}, time.Minute*5, time.Second*5).Should(gomega.Succeed(),
				fmt.Sprintf("timed out waiting for PaC Repository CR for component %s in namespace %s", componentName, testNamespace))

			integrationTestScenarioPass, err = f.AsKubeAdmin.IntegrationController.CreateIntegrationTestScenario("", applicationName, testNamespace, gitURL, revision, pathInRepoPass, "", []string{}, nil, false)
			gomega.Expect(err).ShouldNot(gomega.HaveOccurred())

			integrationTestScenarioFail, err = f.AsKubeAdmin.IntegrationController.CreateIntegrationTestScenario("", applicationName, testNamespace, gitURL, revision, pathInRepoFail, "", []string{}, nil, false)
			gomega.Expect(err).ShouldNot(gomega.HaveOccurred())
		})

		ginkgo.AfterAll(func() {
			// Cleanup test: close MR if opened, delete created branch, delete associated Webhooks
			if mrID != 0 {
				if err := f.AsKubeAdmin.CommonController.Gitlab.CloseMergeRequest(projectID, mrID); err != nil {
					ginkgo.GinkgoWriter.Printf("failed to close merge request !%d in project %s: %v\n", mrID, projectID, err)
				}
			}
			if mrBranchName != "" {
				if err := f.AsKubeAdmin.CommonController.Gitlab.DeleteBranch(projectID, mrBranchName); err != nil && !strings.Contains(err.Error(), "404") {
					ginkgo.GinkgoWriter.Printf("failed to delete branch %s in project %s: %v\n", mrBranchName, projectID, err)
				}
			}
			if err := f.AsKubeAdmin.CommonController.Gitlab.DeleteWebhooks(projectID, f.ClusterAppDomain); err != nil {
				ginkgo.GinkgoWriter.Printf("failed to delete GitLab webhooks in project %s: %v\n", projectID, err)
			}

			if !ginkgo.CurrentSpecReport().Failed() {
				gomega.Expect(f.AsKubeAdmin.HasController.DeleteAllComponentsInASpecificNamespace(testNamespace, time.Minute*2)).To(gomega.Succeed())
				gomega.Expect(f.AsKubeAdmin.HasController.DeleteAllApplicationsInASpecificNamespace(testNamespace, time.Minute*2)).To(gomega.Succeed())
			}
		})

		ginkgo.When("a new Component with specified custom branch is created", ginkgo.Label("custom-branch"), func() {
			ginkgo.It("should have a related ephemeral MR created", func() {
				gomega.Expect(mrID).To(gomega.BeNumerically(">", 0))
				gomega.Expect(mrSha).ToNot(gomega.BeEmpty())
				gomega.Expect(mrBranchName).ToNot(gomega.BeEmpty())
			})

			ginkgo.It("applies a pre-built merge request PipelineRun", func() {
				buildPipelineRun, err = applyPrebuiltGitlabStatusReportingBuildPLR(f, testNamespace, applicationName, componentName, mrID, mrSha, mrBranchName, projectNumericID, prebuiltBuildPLRSpec{})
				gomega.Expect(err).NotTo(gomega.HaveOccurred(), "Failed to create GitLab status-reporting pre-built PipelineRun")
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
			ginkgo.It("checks if the BuildPipelineRun have the annotation of chains signed", func() {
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

				gomega.Expect(testPipelinerun.Labels[snapshotAnnotation]).To(gomega.ContainSubstring(snapshot.Name))
			})
		})

		ginkgo.When("Integration PipelineRun is created", func() {
			ginkgo.It("should eventually complete successfully", func() {
				gomega.Expect(f.AsKubeAdmin.IntegrationController.WaitForIntegrationPipelineToBeFinished(integrationTestScenarioPass, snapshot, testNamespace)).To(gomega.Succeed(), fmt.Sprintf("Error when waiting for an integration pipelinerun for snapshot %s/%s to finish", testNamespace, snapshot.GetName()))
				gomega.Expect(f.AsKubeAdmin.IntegrationController.WaitForIntegrationPipelineToBeFinished(integrationTestScenarioFail, snapshot, testNamespace)).To(gomega.Succeed(), fmt.Sprintf("Error when waiting for an integration pipelinerun for snapshot %s/%s to finish", testNamespace, snapshot.GetName()))
			})

			ginkgo.It("validates the Integration test scenario PipelineRun is reported to merge request CommitStatus, and it pass", func() {
				gomega.Eventually(func() string {
					commitStatuses, _, err := f.AsKubeAdmin.CommonController.Gitlab.GetClient().Commits.GetCommitStatuses(projectID, mrSha, nil)
					gomega.Expect(err).ShouldNot(gomega.HaveOccurred())

					for _, commitStatus := range commitStatuses {
						commitStatusNames := strings.Split(commitStatus.Name, "/")
						if len(commitStatusNames) > 2 {
							if strings.Contains(integrationTestScenarioPass.Name, strings.TrimSpace(commitStatusNames[1])) {
								return commitStatus.Status
							}
						}
					}
					return ""
				}, shortTimeout, constants.PipelineRunPollingInterval).Should(gomega.Equal(integrationPipelineRunCommitStatusSuccess), fmt.Sprintf("timed out when waiting for expected commitStatus to be created for sha %s in %s repository", mrSha, componentRepoNameForStatusReporting))
			})

			ginkgo.It("eventually leads to the integration test PipelineRun's Pass status reported at MR commit status", func() {
				gomega.Expect(f.AsKubeAdmin.HasController.GitLab.GetCommitStatusConclusion(integrationTestScenarioPass.Name, projectID, mrSha, mrID)).To(gomega.Equal(integrationPipelineRunCommitStatusSuccess))
			})

			ginkgo.It("validates the Integration test scenario PipelineRun is reported to merge request CommitStatus, and it fails", func() {
				gomega.Eventually(func() string {
					commitStatuses, _, err := f.AsKubeAdmin.CommonController.Gitlab.GetClient().Commits.GetCommitStatuses(projectID, mrSha, nil)
					gomega.Expect(err).ShouldNot(gomega.HaveOccurred())

					for _, commitStatus := range commitStatuses {
						commitStatusNames := strings.Split(commitStatus.Name, "/")
						if len(commitStatusNames) > 2 {
							if strings.Contains(integrationTestScenarioFail.Name, strings.TrimSpace(commitStatusNames[1])) {
								return commitStatus.Status
							}
						}
					}
					return ""
				}, longTimeout, constants.PipelineRunPollingInterval).Should(gomega.Equal(integrationPipelineRunCommitStatusFail), fmt.Sprintf("timed out when waiting for expected commitStatus to be created for sha %s in %s repository", mrSha, componentRepoNameForStatusReporting))
			})

			ginkgo.It("eventually leads to the integration test PipelineRun's Fail status reported at MR commit status", func() {
				gomega.Expect(f.AsKubeAdmin.HasController.GitLab.GetCommitStatusConclusion(integrationTestScenarioFail.Name, projectID, mrSha, mrID)).To(gomega.Equal(integrationPipelineRunCommitStatusFail))
			})

			ginkgo.It("validates at least one MR note contains the final integration test result", func() {
				gomega.Eventually(func() bool {
					notes, _, err := f.AsKubeAdmin.CommonController.Gitlab.GetClient().Notes.ListMergeRequestNotes(projectID, mrID, nil)
					if err != nil {
						ginkgo.GinkgoWriter.Printf("failed to list MR notes: %v\n", err)
						return false
					}
					for _, note := range notes {
						if note.System {
							continue
						}
						body := note.Body
						if strings.Contains(body, integrationTestScenarioPass.Name) || strings.Contains(body, integrationTestScenarioFail.Name) {
							return true
						}
						if strings.Contains(body, "integration") &&
							(strings.Contains(body, "pass") || strings.Contains(body, "fail") || strings.Contains(body, "success") || strings.Contains(body, "failed")) {
							return true
						}
					}
					return false
				}, shortTimeout, constants.PipelineRunPollingInterval).Should(gomega.BeTrue(), fmt.Sprintf("no MR note found containing integration test result for MR #%d in project %s", mrID, componentRepoNameForStatusReporting))
			})

			ginkgo.It("applies a pre-built push PipelineRun", func() {
				buildPipelineRunPush, err = applyPrebuiltGitlabStatusReportingBuildPLR(f, testNamespace, applicationName, componentName, mrID, mrSha, componentDefaultBranch, projectNumericID, prebuiltBuildPLRSpec{
					EventType:  gitops.PipelineAsCodeGLPushType,
					TimeOffset: 2 * time.Minute,
				})
				gomega.Expect(err).NotTo(gomega.HaveOccurred(), "Failed to create GitLab status-reporting pre-built push PipelineRun")
			})

			ginkgo.It("checks if the push Snapshot is created", func() {
				snapshotPush, err = f.AsKubeDeveloper.IntegrationController.WaitForSnapshotToGetCreated("", buildPipelineRunPush.Name, componentName, testNamespace)
				gomega.Expect(err).ToNot(gomega.HaveOccurred())
			})
		})

		ginkgo.When("Run integration tests after Merged MR", func() {
			ginkgo.It("should eventually complete successfully", func() {
				gomega.Expect(f.AsKubeAdmin.IntegrationController.WaitForIntegrationPipelineToBeFinished(integrationTestScenarioPass, snapshotPush, testNamespace)).To(gomega.Succeed(), fmt.Sprintf("Error when waiting for an integration pipelinerun for snapshot %s/%s to finish", testNamespace, snapshotPush.GetName()))
				gomega.Expect(f.AsKubeAdmin.IntegrationController.WaitForIntegrationPipelineToBeFinished(integrationTestScenarioFail, snapshotPush, testNamespace)).To(gomega.Succeed(), fmt.Sprintf("Error when waiting for an integration pipelinerun for snapshot %s/%s to finish", testNamespace, snapshotPush.GetName()))
			})

			ginkgo.It("validates the Integration test scenario PipelineRun is reported to merge request CommitStatus, and it pass", func() {
				gomega.Eventually(func() string {
					commitStatuses, _, err := f.AsKubeAdmin.CommonController.Gitlab.GetClient().Commits.GetCommitStatuses(projectID, mrSha, nil)
					gomega.Expect(err).ShouldNot(gomega.HaveOccurred())

					for _, commitStatus := range commitStatuses {
						commitStatusNames := strings.Split(commitStatus.Name, "/")
						if len(commitStatusNames) > 2 {
							if strings.Contains(integrationTestScenarioPass.Name, strings.TrimSpace(commitStatusNames[1])) {
								return commitStatus.Status
							}
						}
					}
					return ""
				}, shortTimeout, constants.PipelineRunPollingInterval).Should(gomega.Equal(integrationPipelineRunCommitStatusSuccess), fmt.Sprintf("timed out when waiting for expected commitStatus to be created for sha %s in %s repository", mrSha, componentRepoNameForStatusReporting))
			})

			ginkgo.It("eventually leads to the integration test PipelineRun's Pass status reported at MR commit status", func() {
				gomega.Expect(f.AsKubeAdmin.HasController.GitLab.GetCommitStatusConclusion(integrationTestScenarioPass.Name, projectID, mrSha, mrID)).To(gomega.Equal(integrationPipelineRunCommitStatusSuccess))
			})

			ginkgo.It("validates the Integration test scenario PipelineRun is reported to merge request CommitStatus, and it fails", func() {
				gomega.Eventually(func() string {
					commitStatuses, _, err := f.AsKubeAdmin.CommonController.Gitlab.GetClient().Commits.GetCommitStatuses(projectID, mrSha, nil)
					gomega.Expect(err).ShouldNot(gomega.HaveOccurred())

					for _, commitStatus := range commitStatuses {
						commitStatusNames := strings.Split(commitStatus.Name, "/")
						if len(commitStatusNames) > 2 {
							if strings.Contains(integrationTestScenarioFail.Name, strings.TrimSpace(commitStatusNames[1])) {
								return commitStatus.Status
							}
						}
					}
					return ""
				}, shortTimeout, constants.PipelineRunPollingInterval).Should(gomega.Equal(integrationPipelineRunCommitStatusFail), fmt.Sprintf("timed out when waiting for expected commitStatus to be created for sha %s in %s repository", mrSha, componentRepoNameForStatusReporting))
			})

			ginkgo.It("eventually leads to the integration test PipelineRun's Fail status reported at MR commit status", func() {
				gomega.Expect(f.AsKubeAdmin.HasController.GitLab.GetCommitStatusConclusion(integrationTestScenarioFail.Name, projectID, mrSha, mrID)).To(gomega.Equal(integrationPipelineRunCommitStatusFail))
			})
		})
	})
})

func createEphemeralGitlabStatusReportingMergeRequest(f *framework.Framework, testNamespace, componentName, projectID string) (int64, string, string, error) {
	branchName := fmt.Sprintf("mock-plr-mr-%s-%s", testNamespace, utils.GenerateRandomString(6))
	if err := f.AsKubeAdmin.CommonController.Gitlab.CreateGitlabNewBranch(projectID, branchName, "", componentDefaultBranch); err != nil {
		return 0, "", branchName, fmt.Errorf("failed to create GitLab status-reporting MR branch %q: %w", branchName, err)
	}

	content := fmt.Sprintf("Temporary file for integration-service GitLab status-reporting e2e tests.\n\nNamespace: %s\nComponent: %s\nBranch: %s\nCreatedAt: %s\nPurpose: provide a harmless diff for the prebuilt PipelineRun MR reporting test.\n",
		testNamespace, componentName, branchName, time.Now().UTC().Format(time.RFC3339))
	if _, err := f.AsKubeAdmin.CommonController.Gitlab.CreateFile(projectID, gitlabStatusReportingDummyMRFilePath, content, branchName); err != nil {
		return 0, "", branchName, fmt.Errorf("failed to create GitLab status-reporting MR dummy file %q on branch %q: %w", gitlabStatusReportingDummyMRFilePath, branchName, err)
	}

	mr, err := f.AsKubeAdmin.CommonController.Gitlab.CreateMergeRequest(
		projectID,
		fmt.Sprintf("E2E prebuilt PLR status reporting %s", testNamespace),
		"Temporary MR for integration-service GitLab status-reporting e2e tests. This MR is closed automatically.",
		branchName,
		componentDefaultBranch,
	)
	if err != nil {
		return 0, "", branchName, fmt.Errorf("failed to create GitLab status-reporting merge request from branch %q: %w", branchName, err)
	}

	sha := mr.SHA
	if sha == "" {
		sha, err = f.AsKubeAdmin.CommonController.Gitlab.GetBranchCommitSHA(projectID, branchName)
		if err != nil {
			return mr.IID, "", branchName, err
		}
	}
	if mr.IID == 0 || sha == "" {
		return mr.IID, sha, branchName, fmt.Errorf("created GitLab status-reporting merge request from branch %q but MR IID or head SHA was empty", branchName)
	}
	return mr.IID, sha, branchName, nil
}

func createGitlabComponentWithoutPACMergeRequest(f framework.Framework, testNamespace, applicationName, componentName string) *appstudioApi.Component {
	componentObj := appstudioApi.ComponentSpec{
		ComponentName: componentName,
		Application:   applicationName,
		Source: appstudioApi.ComponentSource{
			ComponentSourceUnion: appstudioApi.ComponentSourceUnion{
				GitSource: &appstudioApi.GitSource{
					URL:           gitlabComponentGitSourceURLForStatusReporting,
					Revision:      componentDefaultBranch,
					DockerfileURL: "Dockerfile",
				},
			},
		},
	}
	buildPipelineAnnotation := build.GetBuildPipelineBundleAnnotation(constants.DockerBuild)
	gitProviderAnnotation := map[string]string{"git-provider": gitops.PipelineAsCodeGitLabProviderType}
	component, err := f.AsKubeAdmin.HasController.CreateComponentWithoutPACMergeRequest(componentObj, testNamespace, applicationName,
		utils.MergeMaps(buildPipelineAnnotation, gitProviderAnnotation))
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	return component
}

func applyPrebuiltGitlabStatusReportingBuildPLR(f *framework.Framework, namespace, applicationName, componentName string, mrID int64, mrSha, sourceBranch, projectNumericID string, spec prebuiltBuildPLRSpec) (*pipeline.PipelineRun, error) {
	if spec.Image == "" {
		spec.Image = prebuiltImageForStatusReporting
	}
	if spec.EventType == "" {
		spec.EventType = gitops.PipelineAsCodeMergeUnderscoreRequestType
	}
	if spec.PullRequestNumber == 0 {
		spec.PullRequestNumber = int(mrID)
	}
	if spec.SHA == "" {
		spec.SHA = mrSha
	}
	if spec.SourceBranch == "" {
		spec.SourceBranch = sourceBranch
	}
	if spec.TargetBranch == "" {
		spec.TargetBranch = componentDefaultBranch
	}
	if spec.RepoName == "" {
		spec.RepoName = gitlabComponentRepoName
	}
	if spec.RepoURL == "" {
		spec.RepoURL = gitlabComponentGitSourceURLForStatusReporting
	}
	if spec.SourceRepoOrg == "" {
		spec.SourceRepoOrg = gitlabOrg
	}
	if spec.GitProvider == "" {
		spec.GitProvider = gitops.PipelineAsCodeGitLabProviderType
	}
	if spec.SourceProjectID == "" {
		spec.SourceProjectID = projectNumericID
	}
	if spec.TargetProjectID == "" {
		spec.TargetProjectID = projectNumericID
	}
	return applyPrebuiltBuildPLR(f, namespace, applicationName, componentName, spec, false)
}
