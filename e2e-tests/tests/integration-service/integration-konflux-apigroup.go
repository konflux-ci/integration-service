// TODO: remove this entire file when the integration service creates konflux-ci.dev Snapshots by
// default. These tests exist only to verify the konflux-ci.dev apiGroup dual-serve path: they mirror
// the appstudio.redhat.com Snapshot produced by a prebuilt build PipelineRun into an identical
// konflux-ci.dev Snapshot and assert that the integration service processes the Snapshot in both
// apiGroups identically. Once creation of konflux-ci.dev Snapshots becomes the default, the regular
// suite already covers this flow, so this file (together with the konflux Snapshot helpers in
// e2e-tests/pkg/clients/integration/snapshots_konflux.go and the konflux-ci.dev scheme registration
// in e2e-tests/pkg/clients/common/client.go) can simply be deleted.
package integration

import (
	"fmt"

	appstudioApi "github.com/konflux-ci/application-api/api/v1alpha1"
	integrationv1beta2 "github.com/konflux-ci/integration-service/api/v1beta2"
	"github.com/konflux-ci/integration-service/e2e-tests/pkg/constants"
	"github.com/konflux-ci/integration-service/e2e-tests/pkg/framework"
	"github.com/konflux-ci/integration-service/e2e-tests/pkg/utils"
	intgteststat "github.com/konflux-ci/integration-service/pkg/integrationteststatus"
	pipeline "github.com/tektoncd/pipeline/pkg/apis/pipeline/v1"

	ginkgo "github.com/onsi/ginkgo/v2"
	gomega "github.com/onsi/gomega"
)

var _ = framework.IntegrationServiceSuiteDescribe("Integration Service E2E tests - konflux-ci.dev Snapshot dual-serve", ginkgo.Label("integration-service", "konflux-apigroup"), func() {
	defer ginkgo.GinkgoRecover()

	var f *framework.Framework
	var err error

	var integrationTestScenario *integrationv1beta2.IntegrationTestScenario
	var defaultIntegrationTestScenario *integrationv1beta2.IntegrationTestScenario
	var skippedIntegrationTestScenario *integrationv1beta2.IntegrationTestScenario
	var pipelineRun *pipeline.PipelineRun
	var appstudioSnapshot *appstudioApi.Snapshot
	var konfluxSnapshotName string
	var applicationName, componentName, testNamespace string

	ginkgo.AfterEach(framework.ReportFailure(&f))

	ginkgo.Describe("with a konflux-ci.dev Snapshot mirrored from the appstudio.redhat.com Snapshot", ginkgo.Ordered, func() {
		ginkgo.BeforeAll(func() {
			// Initialize the tests controllers
			f, err = framework.NewFramework(utils.GetGeneratedNamespace("integration-konflux"))
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			testNamespace = f.UserNamespace

			applicationName = createApp(*f, testNamespace)
			componentName = createComponentWithoutPACMergeRequest(*f, testNamespace, applicationName)

			// Mirror the happy-path scenario set: one scenario that always applies, one that applies to
			// pull-request Snapshots, and one that only applies to push Snapshots (and so is skipped).
			integrationTestScenario, err = f.AsKubeAdmin.IntegrationController.CreateIntegrationTestScenario("", applicationName, testNamespace, gitURL, revision, pathInRepoPass, "", []string{"application"}, nil)
			gomega.Expect(err).ShouldNot(gomega.HaveOccurred())

			defaultIntegrationTestScenario, err = f.AsKubeAdmin.IntegrationController.CreateIntegrationTestScenario("default-its", applicationName, testNamespace, gitURL, revision, pathInRepoPass, "", []string{"pull_request"}, nil)
			gomega.Expect(err).ShouldNot(gomega.HaveOccurred())

			skippedIntegrationTestScenario, err = f.AsKubeAdmin.IntegrationController.CreateIntegrationTestScenario("skipped-its", applicationName, testNamespace, gitURL, revision, pathInRepoPass, "", []string{"push"}, nil)
			gomega.Expect(err).ShouldNot(gomega.HaveOccurred())

			pipelineRun, err = applyPrebuiltBuildPLR(f, testNamespace, applicationName, componentName, prebuiltBuildPLRSpec{})
			gomega.Expect(err).NotTo(gomega.HaveOccurred(), "Failed to create PipelineRun from pre-built artifact")

			// Wait for the integration service to create the appstudio.redhat.com Snapshot from the PLR,
			// then mirror it into an identical konflux-ci.dev Snapshot so both apiGroups hold the same
			// Snapshot content and get reconciled independently.
			appstudioSnapshot, err = f.AsKubeDeveloper.IntegrationController.WaitForSnapshotToGetCreated("", pipelineRun.Name, componentName, testNamespace)
			gomega.Expect(err).ShouldNot(gomega.HaveOccurred())

			konfluxSnapshotName = appstudioSnapshot.Name + "-konflux"
			_, err = f.AsKubeAdmin.IntegrationController.CreateKonfluxSnapshotFromAppstudio(appstudioSnapshot, konfluxSnapshotName)
			gomega.Expect(err).ShouldNot(gomega.HaveOccurred(), "Failed to mirror appstudio.redhat.com Snapshot into the konflux-ci.dev apiGroup")
		})

		ginkgo.AfterAll(func() {
			if !ginkgo.CurrentSpecReport().Failed() {
				gomega.Expect(f.AsKubeAdmin.IntegrationController.DeleteKonfluxSnapshot(konfluxSnapshotName, testNamespace)).To(gomega.Succeed())
				cleanup(*f, testNamespace, applicationName, componentName, appstudioSnapshot)
			}
			// Note: No PaC branch cleanup needed - configure-pac-no-mr doesn't create branches
		})

		// Run the same checks against the Snapshot in each apiGroup. refreshSnapshot returns the current
		// state of the Snapshot (converted to the canonical type for the konflux-ci.dev case) so the
		// assertions below are identical regardless of which apiGroup the Snapshot lives in.
		for _, tc := range []struct {
			apiGroup        string
			refreshSnapshot func() (*appstudioApi.Snapshot, error)
		}{
			{
				apiGroup: "appstudio.redhat.com",
				refreshSnapshot: func() (*appstudioApi.Snapshot, error) {
					return f.AsKubeAdmin.IntegrationController.GetSnapshot(appstudioSnapshot.Name, "", "", testNamespace)
				},
			},
			{
				apiGroup: "konflux-ci.dev",
				refreshSnapshot: func() (*appstudioApi.Snapshot, error) {
					return f.AsKubeAdmin.IntegrationController.GetKonfluxSnapshotAsAppstudioView(konfluxSnapshotName, testNamespace)
				},
			},
		} {
			tc := tc
			ginkgo.When(fmt.Sprintf("the Snapshot exists in the %s apiGroup", tc.apiGroup), func() {
				ginkgo.It("checks if all of the integration PipelineRuns passed", ginkgo.Label("slow"), func() {
					snapshot, err := tc.refreshSnapshot()
					gomega.Expect(err).ShouldNot(gomega.HaveOccurred())
					gomega.Expect(f.AsKubeAdmin.IntegrationController.WaitForAllIntegrationPipelinesToBeFinished(testNamespace, applicationName, snapshot, []string{integrationTestScenario.Name, defaultIntegrationTestScenario.Name})).To(gomega.Succeed())
				})

				ginkgo.It("checks if the passed status of the integration test is reported in the Snapshot", func() {
					gomega.Eventually(func() error {
						snapshot, err := tc.refreshSnapshot()
						if err != nil {
							return err
						}
						statusDetail, err := f.AsKubeDeveloper.IntegrationController.GetIntegrationTestStatusDetailFromSnapshot(snapshot, integrationTestScenario.Name)
						if err != nil {
							return err
						}
						if statusDetail.Status != intgteststat.IntegrationTestStatusTestPassed {
							return fmt.Errorf("test status for scenario %s doesn't have expected value %s in the %s Snapshot %s", integrationTestScenario.Name, intgteststat.IntegrationTestStatusTestPassed, tc.apiGroup, snapshot.Name)
						}
						return nil
					}, longTimeout, constants.PipelineRunPollingInterval).Should(gomega.Succeed())
				})

				ginkgo.It("checks if the skipped integration test is absent from the Snapshot's status annotation", func() {
					snapshot, err := tc.refreshSnapshot()
					gomega.Expect(err).ShouldNot(gomega.HaveOccurred())

					statusDetail, err := f.AsKubeDeveloper.IntegrationController.GetIntegrationTestStatusDetailFromSnapshot(snapshot, skippedIntegrationTestScenario.Name)
					gomega.Expect(err).To(gomega.HaveOccurred())
					gomega.Expect(err.Error()).To(gomega.ContainSubstring(skippedIntegrationTestScenario.Name))
					gomega.Expect(statusDetail).To(gomega.BeNil())
				})

				ginkgo.It("checks if the finalizer was removed from all of the related integration PipelineRuns", func() {
					snapshot, err := tc.refreshSnapshot()
					gomega.Expect(err).ShouldNot(gomega.HaveOccurred())
					gomega.Expect(f.AsKubeDeveloper.IntegrationController.WaitForFinalizerToGetRemovedFromAllIntegrationPipelineRuns(testNamespace, applicationName, snapshot, []string{integrationTestScenario.Name, defaultIntegrationTestScenario.Name})).To(gomega.Succeed())
				})
			})
		}
	})
})
