package integration

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	konfluxappv1alpha1 "github.com/konflux-ci/application-api/api/konflux/v1alpha1"
	imagecontroller "github.com/konflux-ci/image-controller/api/v1alpha1"
	"github.com/konflux-ci/image-controller/pkg/quay"
	"github.com/konflux-ci/operator-toolkit/metadata"

	"github.com/konflux-ci/integration-service/e2e-tests/pkg/constants"
	"github.com/konflux-ci/integration-service/e2e-tests/pkg/framework"
	"github.com/konflux-ci/integration-service/e2e-tests/pkg/utils"
	"github.com/konflux-ci/integration-service/e2e-tests/pkg/utils/oci"
	"github.com/konflux-ci/integration-service/gitops"
	"github.com/konflux-ci/integration-service/helpers"
	"github.com/konflux-ci/integration-service/tekton"
	tektonconsts "github.com/konflux-ci/integration-service/tekton/consts"
	pipeline "github.com/tektoncd/pipeline/pkg/apis/pipeline/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	integrationv1beta2 "github.com/konflux-ci/integration-service/api/v1beta2"
	intgteststat "github.com/konflux-ci/integration-service/pkg/integrationteststatus"

	appstudioApi "github.com/konflux-ci/application-api/api/v1alpha1"

	ginkgo "github.com/onsi/ginkgo/v2"
	gomega "github.com/onsi/gomega"
)

// prebuiltPullRequestNumber is a shared, monotonically increasing pull request number used by both
// the ComponentGroup (this file) and the legacy Application (integration-application.go) prebuilt
// PipelineRun helpers.
var prebuiltPullRequestNumber int64 = 13650

// componentVersionForGeneralIntegration is the ComponentVersion name used by the ComponentGroup e2e
// tests. It must match the build.konflux-ci.dev/version label applied to the prebuilt build
// PipelineRuns so the build pipeline controller associates them with the ComponentGroup.
const componentVersionForGeneralIntegration = "main"

var _ = framework.IntegrationServiceSuiteDescribe("Integration Service ComponentGroup E2E tests", ginkgo.Label("integration-service", "happy-path", "component-group"), func() {
	defer ginkgo.GinkgoRecover()

	var f *framework.Framework
	var err error

	var integrationTestScenario *integrationv1beta2.IntegrationTestScenario
	var defaultIntegrationTestScenario *integrationv1beta2.IntegrationTestScenario
	var newIntegrationTestScenario *integrationv1beta2.IntegrationTestScenario
	var skippedIntegrationTestScenario *integrationv1beta2.IntegrationTestScenario
	var timeout, interval time.Duration
	var pipelineRun *pipeline.PipelineRun
	var pipelineRunPush *pipeline.PipelineRun
	var snapshot *appstudioApi.Snapshot
	var snapshotPush *appstudioApi.Snapshot
	var componentGroupName, componentName, testNamespace string

	ginkgo.AfterEach(framework.ReportFailure(&f))

	ginkgo.Describe("with happy path for general flow of Integration service", ginkgo.Ordered, func() {
		ginkgo.BeforeAll(func() {
			// Initialize the tests controllers
			f, err = framework.NewFramework(utils.GetGeneratedNamespace("integration1"))
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			testNamespace = f.UserNamespace

			// The ComponentGroup references its Components, so the Component must be created first.
			componentName = createComponentWithoutPACMergeRequest(*f, testNamespace)
			componentGroupName = createComponentGroup(*f, testNamespace, componentName)

			// This scenario is created already opted into its-pipeline-<component>. default-its has no
			// annotation and runs on the pull-request component Snapshot as the shared runner.
			// The skipped scenario matches push only.
			integrationTestScenario, err = f.AsKubeAdmin.IntegrationController.CreateIntegrationTestScenario("", componentGroupName, testNamespace, gitURL, revision, pathInRepoPass, "", []string{"application"}, map[string]string{
				tektonconsts.ComponentServiceAccountAnnotation: "true",
			}, true)
			gomega.Expect(err).ShouldNot(gomega.HaveOccurred())

			defaultIntegrationTestScenario, err = f.AsKubeAdmin.IntegrationController.CreateIntegrationTestScenario("default-its", componentGroupName, testNamespace, gitURL, revision, pathInRepoPass, "", []string{"pull_request"}, nil, true)
			gomega.Expect(err).ShouldNot(gomega.HaveOccurred())

			skippedIntegrationTestScenario, err = f.AsKubeAdmin.IntegrationController.CreateIntegrationTestScenario("skipped-its", componentGroupName, testNamespace, gitURL, revision, pathInRepoPass, "", []string{"push"}, nil, true)
			gomega.Expect(err).ShouldNot(gomega.HaveOccurred())

			// A prebuilt PipelineRun can produce a Snapshot in seconds, so make sure the component account
			// and ImageRepository are ready before we apply it. The push secret itself is linked to
			// its-pipeline-<component> later by snapshot reconciliation (linkComponentPushSecret), not here.
			accountName := helpers.ComponentIntegrationPipelineServiceAccountName(componentName)
			gomega.Eventually(func() error {
				if _, err := f.AsKubeAdmin.CommonController.KubeInterface().CoreV1().ServiceAccounts(testNamespace).Get(context.Background(), accountName, metav1.GetOptions{}); err != nil {
					return err
				}
				imageRepositories := &imagecontroller.ImageRepositoryList{}
				if err := f.AsKubeAdmin.CommonController.KubeRest().List(context.Background(), imageRepositories, client.InNamespace(testNamespace),
					client.MatchingLabels{tektonconsts.ImageRepositoryComponentLabel: componentName}); err != nil {
					return err
				}
				if len(imageRepositories.Items) != 1 {
					return fmt.Errorf("expected 1 ImageRepository for component %s, found %d", componentName, len(imageRepositories.Items))
				}
				if imageRepositories.Items[0].Status.Credentials.PushSecretName == "" {
					return fmt.Errorf("ImageRepository %s has no push secret name yet", imageRepositories.Items[0].Name)
				}
				return nil
			}, time.Minute, 2*time.Second).Should(gomega.Succeed(),
				fmt.Sprintf("timeout waiting for ServiceAccount %s and ImageRepository push secret readiness", accountName))

			pipelineRun, err = applyPrebuiltBuildPLR(f, testNamespace, componentGroupName, componentName, prebuiltBuildPLRSpec{}, true)
			gomega.Expect(err).NotTo(gomega.HaveOccurred(), "Failed to create PipelineRun from pre-built artifact")

			ginkgo.GinkgoWriter.Printf("Created pre-built PipelineRun %s in namespace %s\n", pipelineRun.Name, testNamespace)
		})

		ginkgo.AfterAll(func() {
			if !ginkgo.CurrentSpecReport().Failed() {
				cleanup(*f, testNamespace, componentGroupName, componentName, snapshotPush)
			}
			// Note: No PaC branch cleanup needed - configure-pac-no-mr doesn't create branches
		})
		ginkgo.When("the pre-built PipelineRun is applied", func() {
			ginkgo.It("checks if the BuildPipelineRun have the annotation of chains signed", func() {
				gomega.Expect(f.AsKubeDeveloper.IntegrationController.WaitForBuildPipelineRunToGetAnnotated(testNamespace, componentGroupName, componentName, chainsSignedAnnotation)).To(gomega.Succeed())
			})

			ginkgo.It("checks if the Snapshot is created", func() {
				snapshot, err = f.AsKubeDeveloper.IntegrationController.WaitForSnapshotToGetCreated("", pipelineRun.Name, componentName, testNamespace)
				gomega.Expect(err).ShouldNot(gomega.HaveOccurred())
			})

			ginkgo.It("checks if the Build PipelineRun got annotated with Snapshot name", func() {
				gomega.Expect(f.AsKubeDeveloper.IntegrationController.WaitForBuildPipelineRunToGetAnnotated(testNamespace, componentGroupName, componentName, snapshotAnnotation)).To(gomega.Succeed())
			})

			ginkgo.It("verifies that the finalizer has been removed from the build pipelinerun", func() {
				timeout := "60s"
				interval := "1s"
				gomega.Eventually(func() error {
					pipelineRun, err = f.AsKubeDeveloper.IntegrationController.GetBuildPipelineRun(componentName, componentGroupName, testNamespace, false, "")
					gomega.Expect(err).ShouldNot(gomega.HaveOccurred())
					if controllerutil.ContainsFinalizer(pipelineRun, pipelinerunFinalizerByIntegrationService) {
						return fmt.Errorf("build pipelineRun %s/%s still contains the finalizer: %s", pipelineRun.GetNamespace(), pipelineRun.GetName(), pipelinerunFinalizerByIntegrationService)
					}
					return nil
				}, timeout, interval).Should(gomega.Succeed(), "timeout when waiting for finalizer to be removed")
			})

			ginkgo.It("checks if all of the integrationPipelineRuns passed", ginkgo.Label("slow"), func() {
				gomega.Expect(f.AsKubeDeveloper.IntegrationController.WaitForAllIntegrationPipelinesToBeFinished(testNamespace, componentGroupName, snapshot, []string{integrationTestScenario.Name, defaultIntegrationTestScenario.Name}, true)).To(gomega.Succeed())
			})

			ginkgo.It("runs the integration PipelineRun as the its-pipeline ServiceAccount with the component image params", func() {
				accountName := helpers.ComponentIntegrationPipelineServiceAccountName(componentName)
				testPipelineRun, err := f.AsKubeDeveloper.IntegrationController.GetIntegrationPipelineRun(integrationTestScenario.Name, snapshot.Name, testNamespace)
				gomega.Expect(err).ShouldNot(gomega.HaveOccurred())
				// On a fallback the integration PipelineRun ran as the shared runner because the component
				// ServiceAccount was missing or the push secret was not yet linked; surface the reason.
				fallback := testPipelineRun.GetAnnotations()[tektonconsts.ServiceAccountFallbackAnnotation]
				gomega.Expect(testPipelineRun.Spec.TaskRunTemplate.ServiceAccountName).To(gomega.Equal(accountName),
					fmt.Sprintf("integration PipelineRun %s did not run as %s; %s=%q", testPipelineRun.Name, accountName, tektonconsts.ServiceAccountFallbackAnnotation, fallback))
				gomega.Expect(testPipelineRun.Annotations).NotTo(gomega.HaveKey(tektonconsts.ServiceAccountFallbackAnnotation))

				image := gitops.FindMatchingSnapshotComponent(snapshot, componentName, "").ContainerImage
				parsed, err := name.NewDigest(image)
				gomega.Expect(err).NotTo(gomega.HaveOccurred(), "the Snapshot's containerImage %s has no digest", image)
				gomega.Expect(testPipelineRun.Spec.Params).To(gomega.ContainElements(
					pipeline.Param{Name: tektonconsts.ComponentImageUrlParamName, Value: *pipeline.NewStructuredValues(parsed.Context().Name())},
					pipeline.Param{Name: tektonconsts.ComponentImageDigestParamName, Value: *pipeline.NewStructuredValues(parsed.DigestStr())},
				))

				imageRepositories := &imagecontroller.ImageRepositoryList{}
				gomega.Expect(f.AsKubeAdmin.CommonController.KubeRest().List(context.Background(), imageRepositories, client.InNamespace(testNamespace),
					client.MatchingLabels{tektonconsts.ImageRepositoryComponentLabel: componentName})).To(gomega.Succeed())
				gomega.Expect(imageRepositories.Items).To(gomega.HaveLen(1))
				pushSecretName := imageRepositories.Items[0].Status.Credentials.PushSecretName
				gomega.Expect(pushSecretName).NotTo(gomega.BeEmpty())
				sa, err := f.AsKubeAdmin.CommonController.KubeInterface().CoreV1().ServiceAccounts(testNamespace).Get(context.Background(), accountName, metav1.GetOptions{})
				gomega.Expect(err).ShouldNot(gomega.HaveOccurred())
				gomega.Expect(sa.Secrets).To(gomega.ContainElement(gomega.HaveField("Name", imageRepositories.Items[0].Status.Credentials.PushSecretName)))

				// Verify the ServiceAccount and its RoleBinding are owned by the Component and the
				// RoleBinding references the expected integration pipeline ClusterRole.
				component, err := f.AsKubeAdmin.HasController.GetKonfluxComponent(componentName, testNamespace)
				gomega.Expect(err).ShouldNot(gomega.HaveOccurred())
				gomega.Expect(sa.OwnerReferences).To(gomega.ContainElement(gomega.HaveField("UID", component.UID)))
				rb, err := f.AsKubeAdmin.CommonController.KubeInterface().RbacV1().RoleBindings(testNamespace).Get(context.Background(), accountName, metav1.GetOptions{})
				gomega.Expect(err).ShouldNot(gomega.HaveOccurred())
				gomega.Expect(rb.RoleRef.Name).To(gomega.Equal(tektonconsts.DefaultIntegrationPipelineClusterRoleName))
				gomega.Expect(rb.OwnerReferences).To(gomega.ContainElement(gomega.HaveField("UID", component.UID)))
			})

			ginkgo.It("runs a scenario without the component-service-account annotation as the shared runner ServiceAccount", func() {
				testPipelineRun, err := f.AsKubeDeveloper.IntegrationController.GetIntegrationPipelineRun(defaultIntegrationTestScenario.Name, snapshot.Name, testNamespace)
				gomega.Expect(err).ShouldNot(gomega.HaveOccurred())
				gomega.Expect(testPipelineRun.Spec.TaskRunTemplate.ServiceAccountName).To(gomega.Equal(tektonconsts.DefaultIntegrationPipelineServiceAccount))
				gomega.Expect(testPipelineRun.Annotations).NotTo(gomega.HaveKey(tektonconsts.ServiceAccountFallbackAnnotation))
				gomega.Expect(testPipelineRun.Spec.Params).NotTo(gomega.ContainElement(gomega.HaveField("Name", tektonconsts.ComponentImageUrlParamName)))
				gomega.Expect(testPipelineRun.Spec.Params).NotTo(gomega.ContainElement(gomega.HaveField("Name", tektonconsts.ComponentImageDigestParamName)))
			})

			ginkgo.It("checks if the passed status of integration test is reported in the Snapshot", func() {
				gomega.Eventually(func() error {
					snapshot, err = f.AsKubeAdmin.IntegrationController.GetSnapshot(snapshot.Name, "", "", testNamespace)
					gomega.Expect(err).ShouldNot(gomega.HaveOccurred())

					statusDetail, err := f.AsKubeDeveloper.IntegrationController.GetIntegrationTestStatusDetailFromSnapshot(snapshot, integrationTestScenario.Name)
					gomega.Expect(err).ToNot(gomega.HaveOccurred())

					if statusDetail.Status != intgteststat.IntegrationTestStatusTestPassed {
						return fmt.Errorf("test status for scenario: %s, doesn't have expected value %s, within the snapshot: %s", integrationTestScenario.Name, intgteststat.IntegrationTestStatusTestPassed, snapshot.Name)
					}
					return nil
				}, longTimeout, constants.PipelineRunPollingInterval).Should(gomega.Succeed())
			})

			ginkgo.It("checks if the skipped integration test is absent from the Snapshot's status annotation", func() {
				snapshot, err = f.AsKubeAdmin.IntegrationController.GetSnapshot(snapshot.Name, "", "", testNamespace)
				gomega.Expect(err).ShouldNot(gomega.HaveOccurred())

				statusDetail, err := f.AsKubeDeveloper.IntegrationController.GetIntegrationTestStatusDetailFromSnapshot(snapshot, skippedIntegrationTestScenario.Name)
				gomega.Expect(err).To(gomega.HaveOccurred())
				gomega.Expect(err.Error()).To(gomega.ContainSubstring(skippedIntegrationTestScenario.Name))
				gomega.Expect(statusDetail).To(gomega.BeNil())
			})

			ginkgo.It("checks if the finalizer was removed from all of the related Integration pipelineRuns", func() {
				gomega.Expect(f.AsKubeDeveloper.IntegrationController.WaitForFinalizerToGetRemovedFromAllIntegrationPipelineRuns(testNamespace, componentGroupName, snapshot, []string{integrationTestScenario.Name, defaultIntegrationTestScenario.Name}, true)).To(gomega.Succeed())
			})
		})

		// The built Snapshot's component has an ImageRepository, so this fallback needs its own Snapshot.
		// The Snapshot names a component that was never created, so the ImageRepository list is empty
		// and LinkComponentPushSecrets returns before it reads its-pipeline-<component>. The run falls
		// back with no-push-secret. account-missing is out of scope: that reason is returned only when
		// a push secret exists and the ServiceAccount read is NotFound.
		// Creating this Snapshot does not create a Component or start a build.
		ginkgo.When("a component Snapshot names a component that has no ImageRepository", func() {
			ginkgo.It("should run the integration PipelineRun as the shared runner ServiceAccount with the no-push-secret reason", func() {
				sampleImage := "quay.io/redhat-appstudio/sample-image@sha256:841328df1b9f8c4087adbdcfec6cc99ac8308805dea83f6d415d6fb8d40227c1"
				fallbackSnapshot, err := f.AsKubeAdmin.IntegrationController.CreateSnapshotWithImage(componentName+"-no-repository", componentGroupName, testNamespace, sampleImage, true)
				gomega.Expect(err).ShouldNot(gomega.HaveOccurred())

				testPipelineRun, err := f.AsKubeDeveloper.IntegrationController.WaitForIntegrationPipelineToGetStarted(integrationTestScenario.Name, fallbackSnapshot.Name, testNamespace)
				gomega.Expect(err).ShouldNot(gomega.HaveOccurred())
				gomega.Expect(testPipelineRun.Spec.TaskRunTemplate.ServiceAccountName).To(gomega.Equal(tektonconsts.DefaultIntegrationPipelineServiceAccount))
				gomega.Expect(testPipelineRun.Annotations).To(gomega.HaveKeyWithValue(tektonconsts.ServiceAccountFallbackAnnotation, tektonconsts.ServiceAccountFallbackNoPushSecret))
			})
		})

		ginkgo.It("creates a ReleasePlan", func() {
			_, err = f.AsKubeAdmin.ReleaseController.CreateReleasePlan(autoReleasePlan, testNamespace, componentGroupName, targetReleaseNamespace, "", nil, nil, nil)
			gomega.Expect(err).ShouldNot(gomega.HaveOccurred())
			testScenarios, err := f.AsKubeAdmin.IntegrationController.GetIntegrationTestScenarios(componentGroupName, testNamespace, true)
			gomega.Expect(err).ShouldNot(gomega.HaveOccurred())
			for _, testScenario := range *testScenarios {
				ginkgo.GinkgoWriter.Printf("IntegrationTestScenario %s is found\n", testScenario.Name)
			}
		})

		ginkgo.It("applies a pre-built PipelineRun for a push event", func() {
			pipelineRunPush, err = applyPrebuiltBuildPLR(f, testNamespace, componentGroupName, componentName, prebuiltBuildPLRSpec{
				EventType:  tektonconsts.PipelineAsCodePushType,
				TimeOffset: 2 * time.Minute,
			}, true)
			gomega.Expect(err).NotTo(gomega.HaveOccurred(), "Failed to create push PipelineRun from pre-built artifact")

			snapshotPush, err = f.AsKubeDeveloper.IntegrationController.WaitForSnapshotToGetCreated("", pipelineRunPush.Name, componentName, testNamespace)
			gomega.Expect(err).ShouldNot(gomega.HaveOccurred())
		})

		ginkgo.When("A push event pre-built PipelineRun is applied", func() {
			ginkgo.It("checks if the global candidate is updated after push event", func() {
				expectedLastPromotedImage, err := tekton.GetImagePullSpecFromPipelineRun(pipelineRunPush)
				gomega.Expect(err).ShouldNot(gomega.HaveOccurred())

				gomega.Eventually(func() error {
					snapshotPush, err = f.AsKubeAdmin.IntegrationController.GetSnapshot(snapshotPush.Name, "", "", testNamespace)
					if err != nil {
						return fmt.Errorf("failed to get push Snapshot %s/%s: %w", testNamespace, snapshotPush.Name, err)
					}

					// In the ComponentGroup model the Global Candidate List lives on the ComponentGroup
					// status rather than the Component status.
					componentGroup, err := f.AsKubeAdmin.HasController.GetComponentGroup(componentGroupName, testNamespace)
					if err != nil {
						return fmt.Errorf("failed to get ComponentGroup %s/%s: %w", testNamespace, componentGroupName, err)
					}
					var lastPromotedImage string
					found := false
					for _, entry := range componentGroup.Status.GlobalCandidateList {
						if entry.Name == componentName && entry.Version == componentVersionForGeneralIntegration {
							lastPromotedImage = entry.LastPromotedImage
							found = true
							break
						}
					}
					if !found {
						return fmt.Errorf("ComponentGroup %s/%s has no Global Candidate List entry for component %s version %s", componentGroup.Namespace, componentGroup.Name, componentName, componentVersionForGeneralIntegration)
					}
					if lastPromotedImage != expectedLastPromotedImage {
						return fmt.Errorf("ComponentGroup %s/%s global candidate lastPromotedImage = %q, want %q", componentGroup.Namespace, componentGroup.Name, lastPromotedImage, expectedLastPromotedImage)
					}
					return nil

				}, shortTimeout, constants.PipelineRunPollingInterval).Should(gomega.Succeed(), fmt.Sprintf("time out when waiting for updating the global candidate in %s namespace", testNamespace))
			})

			ginkgo.It("checks if all of the integrationPipelineRuns created by push event passed", ginkgo.Label("slow"), func() {
				gomega.Expect(f.AsKubeAdmin.IntegrationController.WaitForAllIntegrationPipelinesToBeFinished(testNamespace, componentGroupName, snapshotPush, []string{integrationTestScenario.Name}, true)).To(gomega.Succeed(), "Error when waiting for one of the integration pipelines to finish in %s namespace", testNamespace)
			})

			ginkgo.It("checks if a Release is created successfully", func() {
				timeout = time.Second * 60
				interval = time.Second * 5
				gomega.Eventually(func() error {
					_, err := f.AsKubeAdmin.ReleaseController.GetReleases(testNamespace)
					return err
				}, timeout, interval).Should(gomega.Succeed(), fmt.Sprintf("time out when waiting for release created for snapshot %s/%s", snapshotPush.GetNamespace(), snapshotPush.GetName()))
			})
		})

		ginkgo.It("removes the its-pipeline ServiceAccount and RoleBinding when the Component is deleted", func() {
			accountName := helpers.ComponentIntegrationPipelineServiceAccountName(componentName)
			gomega.Expect(f.AsKubeAdmin.HasController.DeleteKonfluxComponent(componentName, testNamespace, false)).To(gomega.Succeed())

			// The Component owns both objects, so garbage collection removes them once it is gone.
			// This ComponentGroup has no other component, so deletion does not build a replacement snapshot.
			gomega.Eventually(func(g gomega.Gomega) {
				_, err := f.AsKubeAdmin.CommonController.KubeInterface().CoreV1().ServiceAccounts(testNamespace).Get(context.Background(), accountName, metav1.GetOptions{})
				g.Expect(k8serrors.IsNotFound(err)).To(gomega.BeTrue())
				_, err = f.AsKubeAdmin.CommonController.KubeInterface().RbacV1().RoleBindings(testNamespace).Get(context.Background(), accountName, metav1.GetOptions{})
				g.Expect(k8serrors.IsNotFound(err)).To(gomega.BeTrue())
			}, 2*time.Minute, 1*time.Second).Should(gomega.Succeed(), "timeout when waiting for the its-pipeline ServiceAccount and RoleBinding to be removed")
		})
	})

	ginkgo.Describe("with an integration test fail", ginkgo.Ordered, func() {
		ginkgo.BeforeAll(func() {
			// Initialize the tests controllers
			f, err = framework.NewFramework(utils.GetGeneratedNamespace("integration2"))
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			testNamespace = f.UserNamespace

			componentName = createComponentWithoutPACMergeRequest(*f, testNamespace)
			componentGroupName = createComponentGroup(*f, testNamespace, componentName)

			integrationTestScenario, err = f.AsKubeAdmin.IntegrationController.CreateIntegrationTestScenario("", componentGroupName, testNamespace, gitURL, revision, pathInRepoFail, "", []string{"pull_request"}, nil, true)
			gomega.Expect(err).ShouldNot(gomega.HaveOccurred())

			skippedIntegrationTestScenario, err = f.AsKubeAdmin.IntegrationController.CreateIntegrationTestScenario("skipped-its-fail", componentGroupName, testNamespace, gitURL, revision, pathInRepoFail, "", []string{"group"}, nil, true)
			gomega.Expect(err).ShouldNot(gomega.HaveOccurred())

			pipelineRun, err = applyPrebuiltBuildPLR(f, testNamespace, componentGroupName, componentName, prebuiltBuildPLRSpec{
				TimeOffset: time.Minute,
			}, true)
			gomega.Expect(err).NotTo(gomega.HaveOccurred(), "Failed to create PipelineRun from pre-built artifact")
		})

		ginkgo.AfterAll(func() {
			if !ginkgo.CurrentSpecReport().Failed() {
				cleanup(*f, testNamespace, componentGroupName, componentName, snapshotPush)
			}
			// Note: No PaC branch cleanup needed - configure-pac-no-mr doesn't create branches
		})

		ginkgo.It("checks if the BuildPipelineRun have the annotation of chains signed", func() {
			gomega.Expect(f.AsKubeDeveloper.IntegrationController.WaitForBuildPipelineRunToGetAnnotated(testNamespace, componentGroupName, componentName, chainsSignedAnnotation)).To(gomega.Succeed())
		})

		ginkgo.It("checks if the Snapshot is created", func() {
			snapshot, err = f.AsKubeDeveloper.IntegrationController.WaitForSnapshotToGetCreated("", pipelineRun.Name, componentName, testNamespace)
			gomega.Expect(err).ShouldNot(gomega.HaveOccurred())
		})

		ginkgo.It("checks if the Build PipelineRun got annotated with Snapshot name", func() {
			gomega.Expect(f.AsKubeDeveloper.IntegrationController.WaitForBuildPipelineRunToGetAnnotated(testNamespace, componentGroupName, componentName, snapshotAnnotation)).To(gomega.Succeed())
		})

		ginkgo.It("checks if all of the integrationPipelineRuns finished", ginkgo.Label("slow"), func() {
			gomega.Expect(f.AsKubeDeveloper.IntegrationController.WaitForAllIntegrationPipelinesToBeFinished(testNamespace, componentGroupName, snapshot, []string{integrationTestScenario.Name}, true)).To(gomega.Succeed())
		})

		ginkgo.It("checks if the failed status of integration test is reported in the Snapshot", func() {
			gomega.Eventually(func() error {
				snapshot, err = f.AsKubeAdmin.IntegrationController.GetSnapshot(snapshot.Name, "", "", testNamespace)
				gomega.Expect(err).ShouldNot(gomega.HaveOccurred())

				statusDetail, err := f.AsKubeDeveloper.IntegrationController.GetIntegrationTestStatusDetailFromSnapshot(snapshot, integrationTestScenario.Name)
				gomega.Expect(err).ToNot(gomega.HaveOccurred())

				if statusDetail.Status != intgteststat.IntegrationTestStatusTestFail {
					return fmt.Errorf("test status doesn't have expected value %s", intgteststat.IntegrationTestStatusTestFail)
				}
				return nil
			}, shortTimeout, constants.PipelineRunPollingInterval).Should(gomega.Succeed())
		})

		ginkgo.It("checks if the skipped integration test is absent from the Snapshot's status annotation", func() {
			snapshot, err = f.AsKubeAdmin.IntegrationController.GetSnapshot(snapshot.Name, "", "", testNamespace)
			gomega.Expect(err).ShouldNot(gomega.HaveOccurred())

			statusDetail, err := f.AsKubeDeveloper.IntegrationController.GetIntegrationTestStatusDetailFromSnapshot(snapshot, skippedIntegrationTestScenario.Name)
			gomega.Expect(err).To(gomega.HaveOccurred())
			gomega.Expect(err.Error()).To(gomega.ContainSubstring(skippedIntegrationTestScenario.Name))
			gomega.Expect(statusDetail).To(gomega.BeNil())
		})

		ginkgo.It("checks if snapshot is marked as failed", ginkgo.FlakeAttempts(3), func() {
			snapshot, err = f.AsKubeAdmin.IntegrationController.GetSnapshot(snapshot.Name, "", "", testNamespace)
			gomega.Expect(err).ShouldNot(gomega.HaveOccurred())
			gomega.Expect(gitops.HaveAppStudioTestsSucceeded(snapshot)).To(gomega.BeFalse(), "expected tests to fail for snapshot %s/%s", snapshot.GetNamespace(), snapshot.GetName())
		})

		ginkgo.It("checks if the finalizer was removed from all of the related Integration pipelineRuns", func() {
			gomega.Expect(f.AsKubeDeveloper.IntegrationController.WaitForFinalizerToGetRemovedFromAllIntegrationPipelineRuns(testNamespace, componentGroupName, snapshot, []string{integrationTestScenario.Name}, true)).To(gomega.Succeed())
		})

		ginkgo.It("creates a new IntegrationTestScenario", func() {
			newIntegrationTestScenario, err = f.AsKubeAdmin.IntegrationController.CreateIntegrationTestScenario("", componentGroupName, testNamespace, gitURL, revision, pathInRepoPass, "", []string{}, nil, true)
			gomega.Expect(err).ShouldNot(gomega.HaveOccurred())
		})

		ginkgo.It("updates the Snapshot with the re-run label for the new scenario", ginkgo.FlakeAttempts(3), func() {
			updatedSnapshot := snapshot.DeepCopy()
			err := metadata.AddLabels(updatedSnapshot, map[string]string{snapshotRerunLabel: newIntegrationTestScenario.Name})
			gomega.Expect(err).ShouldNot(gomega.HaveOccurred())
			gomega.Expect(f.AsKubeAdmin.IntegrationController.PatchSnapshot(snapshot, updatedSnapshot)).Should(gomega.Succeed())
			gomega.Expect(metadata.GetLabelsWithPrefix(updatedSnapshot, snapshotRerunLabel)).NotTo(gomega.BeEmpty())
		})

		ginkgo.When("An snapshot is updated with a re-run label for a given scenario", func() {
			ginkgo.It("checks if the new integration pipelineRun started", ginkgo.Label("slow"), func() {
				reRunPipelineRun, err := f.AsKubeDeveloper.IntegrationController.WaitForIntegrationPipelineToGetStarted(newIntegrationTestScenario.Name, snapshot.Name, testNamespace)
				gomega.Expect(err).ShouldNot(gomega.HaveOccurred())
				gomega.Expect(reRunPipelineRun).ShouldNot(gomega.BeNil())
			})

			ginkgo.It("checks if the re-run label was removed from the Snapshot", func() {
				gomega.Eventually(func() error {
					snapshot, err = f.AsKubeAdmin.IntegrationController.GetSnapshot(snapshot.Name, "", "", testNamespace)
					if err != nil {
						return fmt.Errorf("encountered error while getting Snapshot %s/%s: %w", snapshot.Name, snapshot.Namespace, err)
					}

					if metadata.HasLabel(snapshot, snapshotRerunLabel) {
						return fmt.Errorf("the Snapshot %s/%s shouldn't contain the %s label", snapshot.Name, snapshot.Namespace, snapshotRerunLabel)
					}
					return nil
				}, timeout, interval).Should(gomega.Succeed())
			})

			ginkgo.It("checks if all integration pipelineRuns finished successfully", ginkgo.Label("slow"), func() {
				gomega.Expect(f.AsKubeDeveloper.IntegrationController.WaitForAllIntegrationPipelinesToBeFinished(testNamespace, componentGroupName, snapshot, []string{integrationTestScenario.Name, newIntegrationTestScenario.Name}, true)).To(gomega.Succeed())
			})

			ginkgo.It("checks if the name of the re-triggered pipelinerun is reported in the Snapshot", ginkgo.FlakeAttempts(3), func() {
				gomega.Eventually(func(g gomega.Gomega) {
					snapshot, err = f.AsKubeAdmin.IntegrationController.GetSnapshot(snapshot.Name, "", "", testNamespace)
					g.Expect(err).ShouldNot(gomega.HaveOccurred())

					statusDetail, err := f.AsKubeDeveloper.IntegrationController.GetIntegrationTestStatusDetailFromSnapshot(snapshot, newIntegrationTestScenario.Name)
					g.Expect(err).ToNot(gomega.HaveOccurred())
					g.Expect(statusDetail).NotTo(gomega.BeNil())

					integrationPipelineRun, err := f.AsKubeDeveloper.IntegrationController.GetIntegrationPipelineRun(newIntegrationTestScenario.Name, snapshot.Name, testNamespace)
					g.Expect(err).ToNot(gomega.HaveOccurred())
					g.Expect(integrationPipelineRun).NotTo(gomega.BeNil())

					g.Expect(statusDetail.TestPipelineRunName).To(gomega.Equal(integrationPipelineRun.Name))
				}, timeout, interval).Should(gomega.Succeed())
			})

			ginkgo.It("checks if snapshot is still marked as failed", func() {
				snapshot, err = f.AsKubeAdmin.IntegrationController.GetSnapshot(snapshot.Name, "", "", testNamespace)
				gomega.Expect(err).ShouldNot(gomega.HaveOccurred())
				gomega.Expect(gitops.HaveAppStudioTestsSucceeded(snapshot)).To(gomega.BeFalse(), "expected tests to fail for snapshot %s/%s", snapshot.GetNamespace(), snapshot.GetName())
			})
		})

		ginkgo.It("applies a pre-built PipelineRun for a push event", func() {
			pipelineRunPush, err = applyPrebuiltBuildPLR(f, testNamespace, componentGroupName, componentName, prebuiltBuildPLRSpec{
				EventType:  tektonconsts.PipelineAsCodePushType,
				TimeOffset: 3 * time.Minute,
			}, true)
			gomega.Expect(err).NotTo(gomega.HaveOccurred(), "Failed to create push PipelineRun from pre-built artifact")

			snapshotPush, err = f.AsKubeDeveloper.IntegrationController.WaitForSnapshotToGetCreated("", pipelineRunPush.Name, componentName, testNamespace)
			gomega.Expect(err).ShouldNot(gomega.HaveOccurred())
		})

		ginkgo.When("A push event pre-built PipelineRun is applied", func() {
			ginkgo.It("checks no Release CRs are created", func() {
				releases, err := f.AsKubeAdmin.ReleaseController.GetReleases(testNamespace)
				gomega.Expect(err).NotTo(gomega.HaveOccurred(), "Error when fetching the Releases")
				gomega.Expect(releases.Items).To(gomega.BeEmpty(), "Expected no Release CRs to be present, but found some")
			})
		})
	})
})

type prebuiltBuildPLRSpec struct {
	EventType             string
	TimeOffset            time.Duration
	Image                 string
	PullRequestNumber     int
	SourceBranch          string
	TargetBranch          string
	SHA                   string
	RepoName              string
	RepoURL               string
	SourceRepoOrg         string
	GitProvider           string
	SourceProjectID       string
	TargetProjectID       string
	BreakSnapshotCreation bool
}

// applyPrebuiltBuildPLR creates a prebuilt build PipelineRun. When usingComponentGroups is true the
// run targets the ComponentGroup (new) model; otherwise it targets the Application (legacy) model.
// The ownerName is used as the appstudio.openshift.io/application label value so the e2e PipelineRun
// selectors can find the run; the build pipeline controller itself keys the ComponentGroup model off
// the build.konflux-ci.dev/version label instead.
// TODO: remove usingComponentGroups bool when we get rid of old application-specific code
func applyPrebuiltBuildPLR(f *framework.Framework, namespace, ownerName, componentName string, spec prebuiltBuildPLRSpec, usingComponentGroups bool) (*pipeline.PipelineRun, error) {
	image := spec.Image
	if image == "" {
		image = prebuiltImageForGeneralIntegration
	}
	preBuildPLR, err := oci.FetchPipelineRunFromOCIArtifact(image, e2eImageTag)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch PipelineRun from OCI artifact: %w", err)
	}

	if spec.EventType == "" {
		spec.EventType = gitops.PipelineAsCodePullRequestType
	}
	if spec.TargetBranch == "" {
		spec.TargetBranch = componentDefaultBranch
	}
	if spec.SourceRepoOrg == "" {
		spec.SourceRepoOrg = utils.GetEnv(constants.GITHUB_E2E_ORGANIZATION_ENV, "redhat-appstudio-qe")
	}

	preBuildPLRStatus := oci.PreparePipelineRunForPrebuiltUsage(
		preBuildPLR,
		namespace,
		utils.GeneratePipelineRunName("prebuilt-plr"),
		ownerName,
		componentName,
	)

	if preBuildPLR.Labels == nil {
		preBuildPLR.Labels = map[string]string{}
	}
	if preBuildPLR.Annotations == nil {
		preBuildPLR.Annotations = map[string]string{}
	}

	preBuildPLR.Labels[tektonconsts.PipelineRunTypeLabel] = tektonconsts.PipelineRunBuildType
	preBuildPLR.Labels[tektonconsts.PipelineRunApplicationLabel] = ownerName
	preBuildPLR.Labels[tektonconsts.PipelineRunComponentLabel] = componentName
	preBuildPLR.Labels["app.kubernetes.io/managed-by"] = "pipelinesascode.tekton.dev"
	preBuildPLR.Labels[tektonconsts.PipelineAsCodeEventTypeLabel] = spec.EventType
	// Processing for the ComponentGroup model: the build pipeline controller treats a build PLR as a
	// ComponentGroup build when it carries the component version label, so ensure it is set to the
	// ComponentGroup's ComponentVersion name.
	if usingComponentGroups {
		setComponentVersionLabel(preBuildPLR)
	} else {
		removeComponentVersionLabel(preBuildPLR)
	}
	preBuildPLR.Annotations[tektonconsts.PipelineRunChainsSignedAnnotation] = "true"
	preBuildPLR.Annotations[tektonconsts.PipelineAsCodeTargetBranchAnnotation] = spec.TargetBranch
	preBuildPLR.Annotations[tektonconsts.PipelineAsCodeSourceRepoOrg] = spec.SourceRepoOrg
	controllerutil.AddFinalizer(preBuildPLR, pipelinerunFinalizerByIntegrationService)

	if spec.SHA != "" {
		preBuildPLR.Labels["pipelinesascode.tekton.dev/sha"] = spec.SHA
		preBuildPLR.Annotations["pipelinesascode.tekton.dev/sha"] = spec.SHA
		preBuildPLR.Labels[gitops.PipelineAsCodeSHALabel] = spec.SHA
		preBuildPLR.Annotations[gitops.PipelineAsCodeSHAAnnotation] = spec.SHA
	}
	if spec.RepoName != "" {
		preBuildPLR.Labels["pipelinesascode.tekton.dev/url-repository"] = spec.RepoName
		preBuildPLR.Labels[gitops.PipelineAsCodeURLRepositoryLabel] = spec.RepoName
	}
	if spec.RepoURL != "" {
		preBuildPLR.Annotations["pipelinesascode.tekton.dev/repo-url"] = spec.RepoURL
		preBuildPLR.Annotations["pipelinesascode.tekton.dev/source-repo-url"] = spec.RepoURL
		preBuildPLR.Annotations[gitops.PipelineAsCodeRepoURLAnnotation] = spec.RepoURL
		preBuildPLR.Annotations[gitops.PipelineAsCodeGitSourceURLAnnotation] = spec.RepoURL
	}
	if spec.SourceRepoOrg != "" {
		preBuildPLR.Labels["pipelinesascode.tekton.dev/url-org"] = spec.SourceRepoOrg
		preBuildPLR.Labels[gitops.PipelineAsCodeURLOrgLabel] = spec.SourceRepoOrg
	}
	if spec.GitProvider != "" {
		preBuildPLR.Labels["pipelinesascode.tekton.dev/git-provider"] = spec.GitProvider
		preBuildPLR.Annotations["pipelinesascode.tekton.dev/git-provider"] = spec.GitProvider
		preBuildPLR.Labels[gitops.PipelineAsCodeGitProviderLabel] = spec.GitProvider
		preBuildPLR.Annotations[gitops.PipelineAsCodeGitProviderAnnotation] = spec.GitProvider
	}
	if spec.SourceProjectID != "" {
		preBuildPLR.Annotations["pipelinesascode.tekton.dev/source-project-id"] = spec.SourceProjectID
		preBuildPLR.Labels["pipelinesascode.tekton.dev/source-project-id"] = spec.SourceProjectID
		preBuildPLR.Annotations[gitops.PipelineAsCodeSourceProjectIDAnnotation] = spec.SourceProjectID
	}
	if spec.TargetProjectID != "" {
		preBuildPLR.Annotations["pipelinesascode.tekton.dev/target-project-id"] = spec.TargetProjectID
		preBuildPLR.Labels["pipelinesascode.tekton.dev/target-project-id"] = spec.TargetProjectID
		preBuildPLR.Annotations[gitops.PipelineAsCodeTargetProjectIDAnnotation] = spec.TargetProjectID
	}
	if spec.GitProvider == gitops.PipelineAsCodeGitHubProviderType {
		installationID := preBuildPLR.Annotations["pipelinesascode.tekton.dev/installation-id"]
		if installationID == "" {
			installationID = preBuildPLR.Annotations[gitops.PipelineAsCodeInstallationIDAnnotation]
		}
		if installationID == "" {
			// Prebuilt artifacts are not created by a real PaC event, so they may not
			// carry this annotation. Integration Service only uses the annotation's
			// presence to select GitHub App CheckRun reporting; the actual installation
			// ID is resolved from GitHub during reporter authentication.
			installationID = "0"
		}
		preBuildPLR.Annotations["pipelinesascode.tekton.dev/installation-id"] = installationID
		preBuildPLR.Annotations[gitops.PipelineAsCodeInstallationIDAnnotation] = installationID
	}

	if spec.EventType == tektonconsts.PipelineAsCodePushType || spec.EventType == gitops.PipelineAsCodeGLPushType {
		delete(preBuildPLR.Labels, tektonconsts.PipelineAsCodePullRequestLabel)
		delete(preBuildPLR.Annotations, tektonconsts.PipelineAsCodePullRequestLabel)
		delete(preBuildPLR.Annotations, gitops.PipelineAsCodePullRequestAnnotation)
		if spec.SourceBranch == "" {
			spec.SourceBranch = spec.TargetBranch
		}
		preBuildPLR.Annotations[tektonconsts.PipelineAsCodeSourceBranchAnnotation] = spec.SourceBranch
	} else {
		pullRequestNumber := strconv.FormatInt(atomic.AddInt64(&prebuiltPullRequestNumber, 1), 10)
		if spec.PullRequestNumber > 0 {
			pullRequestNumber = strconv.Itoa(spec.PullRequestNumber)
		}
		if spec.SourceBranch == "" {
			spec.SourceBranch = "konflux-" + componentName
		}
		preBuildPLR.Labels[tektonconsts.PipelineAsCodePullRequestLabel] = pullRequestNumber
		preBuildPLR.Annotations[tektonconsts.PipelineAsCodePullRequestLabel] = pullRequestNumber
		preBuildPLR.Annotations[gitops.PipelineAsCodePullRequestAnnotation] = pullRequestNumber
		preBuildPLR.Annotations[tektonconsts.PipelineAsCodeSourceBranchAnnotation] = spec.SourceBranch
		prGroup := tekton.GetPRGroupFromBuildPLR(preBuildPLR)
		preBuildPLR.Annotations[gitops.PRGroupAnnotation] = prGroup
		preBuildPLR.Labels[gitops.PRGroupHashLabel] = tekton.GenerateSHA(prGroup)
		preBuildPLR.Annotations[snapshotCreationReport] = intgteststat.BuildPLRInProgress.String()
	}

	if spec.BreakSnapshotCreation {
		preBuildPLR.Annotations[createSnapshotStatusAnnotation] = "Failed to create snapshot. Error: prebuilt status-reporting e2e intentionally prevents snapshot creation"
		filteredResults := preBuildPLRStatus.Results[:0]
		for _, result := range preBuildPLRStatus.Results {
			if result.Name == tektonconsts.PipelineRunImageUrlParamName || result.Name == tektonconsts.PipelineRunImageDigestParamName {
				continue
			}
			filteredResults = append(filteredResults, result)
		}
		preBuildPLRStatus.Results = filteredResults
	}

	startTime := time.Now().UTC().Add(spec.TimeOffset)
	completionTime := startTime.Add(time.Minute)
	preBuildPLRStatus.StartTime = &metav1.Time{Time: startTime}
	preBuildPLRStatus.CompletionTime = &metav1.Time{Time: completionTime}
	// Apply the PipelineRun to the cluster, then restore the completed status from the artifact.
	// PipelineRun status uses a status subresource, so status from the create payload is not persisted.
	return f.AsKubeAdmin.TektonController.CreatePipelineRunAndRestoreStatus(preBuildPLR, preBuildPLRStatus, namespace)
}

// setComponentVersionLabel adds the component version label to the build PipelineRun if it is not
// already present, setting its value to the ComponentGroup's ComponentVersion name. The presence of
// this label is what tells the build pipeline controller to process the PipelineRun as part of a
// ComponentGroup rather than an Application.
// TODO: remove this function when we deprecate the old model. It will be redundant at this point
func setComponentVersionLabel(preBuildPLR *pipeline.PipelineRun) {
	if _, ok := preBuildPLR.Labels[tektonconsts.PipelineRunComponentVersionLabel]; !ok {
		preBuildPLR.Labels[tektonconsts.PipelineRunComponentVersionLabel] = componentVersionForGeneralIntegration
	}
}

// createComponentGroup creates a ComponentGroup grouping the given component at the
// componentVersionForGeneralIntegration version and returns its name.
func createComponentGroup(f framework.Framework, testNamespace, componentName string) string {
	componentGroupName := fmt.Sprintf("integ-cg-%s", utils.GenerateRandomString(4))

	_, err := f.AsKubeAdmin.HasController.CreateComponentGroup(componentGroupName, testNamespace, componentVersionForGeneralIntegration, componentName)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	return componentGroupName
}

// ensureBuildPipelineServiceAccount pre-creates the per-component build ServiceAccount before the
// Component exists. build-service creates the same ServiceAccount asynchronously while reconciling
// the Component, so without this the first build PipelineRun can fail with
// `serviceaccounts "build-pipeline-<component>" not found`. When REDHAT_REGISTRY_DOCKERCONFIGJSON is
// configured, the registry pull secret is attached as well so the build pipelines can pull
// entitlement-gated images such as registry.redhat.io inside the Kind cluster; build-service keeps
// existing imagePullSecrets when it reconciles the Component.
func ensureBuildPipelineServiceAccount(f framework.Framework, testNamespace, componentName string) {
	err := f.AsKubeAdmin.CommonController.EnsureBuildPipelineServiceAccount(testNamespace, componentName)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
}

// createComponentWithoutPACMergeRequest creates a konflux-ci.dev Component (new model) without
// opening a PaC merge request and returns its name.
func createComponentWithoutPACMergeRequest(f framework.Framework, testNamespace string) string {
	componentName := fmt.Sprintf("%s-%s", "test-component-prebuilt", utils.GenerateRandomString(6))
	createComponentWithoutPACMergeRequestForRepo(f, testNamespace, componentName, componentGitSourceURLForGeneralIntegration, componentDefaultBranch)
	return componentName
}

// createComponentWithoutPACMergeRequestForRepo creates a konflux-ci.dev Component (new model) for the
// given repository without opening a PaC merge request, so no automatic build PipelineRun is
// triggered. The image-controller still provisions an ImageRepository via the request annotation.
func createComponentWithoutPACMergeRequestForRepo(f framework.Framework, testNamespace, componentName, componentRepoURL, revision string) *konfluxappv1alpha1.Component {
	ensureBuildPipelineServiceAccount(f, testNamespace, componentName)

	annotations := utils.MergeMaps(constants.ComponentPaCNoMRRequestAnnotation, constants.ImageControllerAnnotationRequestPublicRepo)
	component, err := f.AsKubeAdmin.HasController.CreateKonfluxComponent(componentName, testNamespace, componentRepoURL, revision, componentVersionForGeneralIntegration, annotations)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	return component
}

func cleanup(f framework.Framework, testNamespace, componentGroupName, componentName string, snapshot *appstudioApi.Snapshot) {
	if !ginkgo.CurrentSpecReport().Failed() {
		gomega.Expect(f.AsKubeAdmin.IntegrationController.DeleteSnapshot(snapshot, testNamespace)).To(gomega.Succeed())
		integrationTestScenarios, err := f.AsKubeAdmin.IntegrationController.GetIntegrationTestScenarios(componentGroupName, testNamespace, true)
		gomega.Expect(err).ShouldNot(gomega.HaveOccurred())

		for _, testScenario := range *integrationTestScenarios {
			gomega.Expect(f.AsKubeAdmin.IntegrationController.DeleteIntegrationTestScenario(&testScenario, testNamespace)).To(gomega.Succeed())
		}
		gomega.Expect(f.AsKubeAdmin.HasController.DeleteKonfluxComponent(componentName, testNamespace, false)).To(gomega.Succeed())
		gomega.Expect(f.AsKubeAdmin.HasController.DeleteComponentGroup(componentGroupName, testNamespace, false)).To(gomega.Succeed())
		err = deleteQuayRepo(componentName, testNamespace)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
	}
}

func deleteQuayRepo(componentName string, testNamespace string) error {
	quayOrgToken := os.Getenv("DEFAULT_QUAY_ORG_TOKEN")
	if quayOrgToken == "" {
		return fmt.Errorf("%s", "DEFAULT_QUAY_ORG_TOKEN env var was not found")
	}
	quayOrg := utils.GetEnv("DEFAULT_QUAY_ORG", "redhat-appstudio-qe")

	quayClient := quay.NewQuayClient(&http.Client{Transport: utils.NewRetryTransport(&http.Transport{})}, quayOrgToken, "https://quay.io/api/v1")

	r, err := regexp.Compile(fmt.Sprintf(`^(%s)`, testNamespace))
	if err != nil {
		return err
	}

	repos, err := quayClient.GetAllRepositories(quayOrg)
	if err != nil {
		return err
	}
	// Key is the repo name without slashes which is the same as robot name
	// Value is the repo name with slashes
	reposMap := make(map[string]string)

	for _, repo := range repos {
		if r.MatchString(repo.Name) {
			sanitizedRepoName := strings.ReplaceAll(repo.Name, "/", "") // repo name without slashes
			reposMap[sanitizedRepoName] = repo.Name
		}
	}

	sanitizedName := testNamespace + componentName
	if repo, exists := reposMap[sanitizedName]; exists {
		deleted, err := quayClient.DeleteRepository(quayOrg, repo)
		if err != nil {
			return fmt.Errorf("failed to delete repository %s, error: %s", repo, err)
		}
		if !deleted {
			fmt.Printf("repository %s has already been deleted, skipping\n", repo)
		}
	}
	return nil
}
