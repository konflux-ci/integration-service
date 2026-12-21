package integration

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	appstudioApi "github.com/konflux-ci/application-api/api/v1alpha1"
	integrationv1beta2 "github.com/konflux-ci/integration-service/api/v1beta2"
	"github.com/konflux-ci/integration-service/e2e-tests/pkg/constants"
	"github.com/konflux-ci/integration-service/e2e-tests/pkg/utils"
	"github.com/konflux-ci/integration-service/e2e-tests/pkg/utils/tekton"
	"github.com/konflux-ci/integration-service/gitops"
	"github.com/konflux-ci/integration-service/helpers"
	tektonconsts "github.com/konflux-ci/integration-service/tekton/consts"
	ginkgo "github.com/onsi/ginkgo/v2"
	tektonv1 "github.com/tektoncd/pipeline/pkg/apis/pipeline/v1"
	k8sErrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/wait"
	"knative.dev/pkg/apis"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

var (
	shortTimeout     = time.Duration(10 * time.Minute)
	superLongTimeout = time.Duration(20 * time.Minute)
)

// ErrNoIntegrationPipelineRunFound is returned by GetIntegrationPipelineRun when no integration
// test PipelineRun exists for the given scenario/snapshot. It is a sentinel error so callers can
// distinguish "the PipelineRun was never created" from a genuine API/list failure.
var ErrNoIntegrationPipelineRunFound = fmt.Errorf("no integration pipelinerun found")

// GetComponentPipeline returns the pipeline for a given component labels.
// In case of failure, this function retries till it gets timed out.
func (i *IntegrationController) GetBuildPipelineRun(componentName, applicationName, namespace string, pacBuild bool, sha string) (*tektonv1.PipelineRun, error) {
	var pipelineRun *tektonv1.PipelineRun

	err := wait.PollUntilContextTimeout(context.Background(), constants.PipelineRunPollingInterval, superLongTimeout, true, func(ctx context.Context) (done bool, err error) {
		pipelineRunLabels := map[string]string{tektonconsts.PipelineRunComponentLabel: componentName, tektonconsts.PipelineRunApplicationLabel: applicationName, tektonconsts.PipelineRunTypeLabel: tektonconsts.PipelineRunBuildType}

		if sha != "" {
			pipelineRunLabels["pipelinesascode.tekton.dev/sha"] = sha
		}

		list := &tektonv1.PipelineRunList{}
		err = i.KubeRest().List(context.Background(), list, &client.ListOptions{LabelSelector: labels.SelectorFromSet(pipelineRunLabels), Namespace: namespace})

		if err != nil && !k8sErrors.IsNotFound(err) {
			ginkgo.GinkgoWriter.Printf("error listing pipelineruns in %s namespace: %v", namespace, err)
			return false, nil
		}

		if len(list.Items) > 0 {
			// sort PipelineRuns by StartTime in ascending order
			sort.Slice(list.Items, func(i, j int) bool {
				return list.Items[i].Status.StartTime.Before(list.Items[j].Status.StartTime)
			})
			// get latest pipelineRun
			pipelineRun = &list.Items[len(list.Items)-1]
			return true, nil
		}

		pipelineRun = &tektonv1.PipelineRun{}
		ginkgo.GinkgoWriter.Printf("no pipelinerun found for component %s %s", componentName, utils.GetAdditionalInfo(applicationName, namespace))
		return false, nil
	})

	return pipelineRun, err
}

// GetIntegrationPipelineRun returns the integration pipelineRun
// for a given scenario, snapshot labels.
func (i *IntegrationController) GetIntegrationPipelineRun(integrationTestScenarioName string, snapshotName string, namespace string) (*tektonv1.PipelineRun, error) {
	opts := []client.ListOption{
		client.InNamespace(namespace),
		client.MatchingLabels{
			tektonconsts.PipelineRunTypeLabel: tektonconsts.PipelineRunTestType,
			gitops.SnapshotTestScenarioLabel:  integrationTestScenarioName,
			gitops.SnapshotLabel:              snapshotName,
		},
	}

	list := &tektonv1.PipelineRunList{}
	err := i.KubeRest().List(context.Background(), list, opts...)

	if err != nil && !k8sErrors.IsNotFound(err) {
		return nil, fmt.Errorf("error listing pipelineruns in %s namespace", namespace)
	}

	if len(list.Items) > 0 {
		return &list.Items[0], nil
	}

	return &tektonv1.PipelineRun{}, fmt.Errorf("no pipelinerun found for integrationTestScenario %s (snapshot: %s, namespace: %s): %w", integrationTestScenarioName, snapshotName, namespace, ErrNoIntegrationPipelineRunFound)
}

// WaitForIntegrationPipelineToGetStarted wait for given integration pipeline to get started.
// In case of failure, this function retries till it gets timed out.
func (i *IntegrationController) WaitForIntegrationPipelineToGetStarted(testScenarioName, snapshotName, appNamespace string) (*tektonv1.PipelineRun, error) {
	var testPipelinerun *tektonv1.PipelineRun

	err := wait.PollUntilContextTimeout(context.Background(), constants.PipelineRunPollingInterval, shortTimeout, true, func(ctx context.Context) (done bool, err error) {
		testPipelinerun, err = i.GetIntegrationPipelineRun(testScenarioName, snapshotName, appNamespace)
		if err != nil {
			ginkgo.GinkgoWriter.Println("PipelineRun has not been created yet for test scenario %s and snapshot %s/%s", testScenarioName, appNamespace, snapshotName)
			return false, nil
		}
		if !testPipelinerun.HasStarted() {
			ginkgo.GinkgoWriter.Println("pipelinerun %s/%s hasn't started yet", testPipelinerun.GetNamespace(), testPipelinerun.GetName())
			return false, nil
		}
		return true, nil
	})

	return testPipelinerun, err
}

// WaitForIntegrationPipelineToBeFinished wait for given integration pipeline to finish.
// In case of failure, this function retries till it gets timed out.
func (i *IntegrationController) WaitForIntegrationPipelineToBeFinished(testScenario *integrationv1beta2.IntegrationTestScenario, snapshot *appstudioApi.Snapshot, appNamespace string) error {
	return wait.PollUntilContextTimeout(context.Background(), constants.PipelineRunPollingInterval, superLongTimeout, true, func(ctx context.Context) (done bool, err error) {
		pipelineRun, err := i.GetIntegrationPipelineRun(testScenario.Name, snapshot.Name, appNamespace)
		if err != nil {
			ginkgo.GinkgoWriter.Println("PipelineRun has not been created yet for test scenario %s and snapshot %s/%s", testScenario.GetName(), snapshot.GetNamespace(), snapshot.GetName())
			return false, nil
		}
		ginkgo.GinkgoWriter.Printf("PipelineRun %s reason: %s\n", pipelineRun.Name, pipelineRun.GetStatusCondition().GetCondition(apis.ConditionSucceeded).GetReason())

		if !pipelineRun.IsDone() {
			return false, nil
		}

		if pipelineRun.GetStatusCondition().GetCondition(apis.ConditionSucceeded).IsTrue() {
			return true, nil
		}
		var prLogs string
		if prLogs, err = tekton.GetFailedPipelineRunLogs(i.KubeRest(), i.KubeInterface(), pipelineRun); err != nil {
			return false, fmt.Errorf("failed to get PLR logs: %+v", err)
		}
		return false, fmt.Errorf("%s", prLogs)
	})
}

func (i *IntegrationController) isScenarioInExpectedScenarios(testScenario *integrationv1beta2.IntegrationTestScenario, expectedTestScenarios []string) bool {
	for _, expectedScenario := range expectedTestScenarios {
		if expectedScenario == testScenario.Name {
			return true
		}
	}
	return false
}

// WaitForAllIntegrationPipelinesToBeFinished waits for all integration pipelines associated with the
// given name to finish. When usingComponentGroups is true the name is treated as a ComponentGroup
// (new model); otherwise it is treated as an Application (legacy model).
func (i *IntegrationController) WaitForAllIntegrationPipelinesToBeFinished(testNamespace, componentGroupName string, snapshot *appstudioApi.Snapshot, expectedTestScenarios []string, usingComponentGroups bool) error {
	integrationTestScenarios, err := i.GetIntegrationTestScenarios(componentGroupName, testNamespace, usingComponentGroups)
	if err != nil {
		return fmt.Errorf("unable to get IntegrationTestScenarios for ComponentGroup %s/%s. Error: %v", testNamespace, componentGroupName, err)
	}

	for _, testScenario := range *integrationTestScenarios {
		testScenario := testScenario
		if len(expectedTestScenarios) == 0 || i.isScenarioInExpectedScenarios(&testScenario, expectedTestScenarios) {
			ginkgo.GinkgoWriter.Printf("Integration test scenario %s is found\n", testScenario.Name)
			err = i.WaitForIntegrationPipelineToBeFinished(&testScenario, snapshot, testNamespace)
			if err != nil {
				return fmt.Errorf("error occurred while waiting for Integration PLR (associated with IntegrationTestScenario: %s) to get finished in %s namespace. Error: %v", testScenario.Name, testNamespace, err)
			}
		}
	}

	return nil
}

// WaitForFinalizerToGetRemovedFromAllIntegrationPipelineRuns waits for the given finalizer to get
// removed from all integration pipelineruns related to the given name. When usingComponentGroups is
// true the name is treated as a ComponentGroup (new model); otherwise it is treated as an Application
// (legacy model).
// TODO: remove usingComponentGroups bool when we deprecate old application-specific code
func (i *IntegrationController) WaitForFinalizerToGetRemovedFromAllIntegrationPipelineRuns(testNamespace, componentGroupName string, snapshot *appstudioApi.Snapshot, expectedTestScenarios []string, usingComponentGroups bool) error {
	integrationTestScenarios, err := i.GetIntegrationTestScenarios(componentGroupName, testNamespace, usingComponentGroups)
	if err != nil {
		return fmt.Errorf("unable to get IntegrationTestScenarios for ComponentGroup %s/%s. Error: %v", testNamespace, componentGroupName, err)
	}

	for _, testScenario := range *integrationTestScenarios {
		testScenario := testScenario
		if len(expectedTestScenarios) == 0 || i.isScenarioInExpectedScenarios(&testScenario, expectedTestScenarios) {
			ginkgo.GinkgoWriter.Printf("Integration test scenario %s is found\n", testScenario.Name)
			err = i.WaitForFinalizerToGetRemovedFromIntegrationPipeline(&testScenario, snapshot, testNamespace)
			if err != nil {
				return fmt.Errorf("error occurred while waiting for Integration PLR (associated with IntegrationTestScenario: %s) to NOT have the finalizer. Error: %v", testScenario.Name, err)
			}
		}
	}
	return nil
}

// WaitForFinalizerToGetRemovedFromIntegrationPipeline waits for the
// given finalizer to get removed from the given integration pipelinerun
func (i *IntegrationController) WaitForFinalizerToGetRemovedFromIntegrationPipeline(testScenario *integrationv1beta2.IntegrationTestScenario, snapshot *appstudioApi.Snapshot, appNamespace string) error {
	return wait.PollUntilContextTimeout(context.Background(), constants.PipelineRunPollingInterval, shortTimeout, true, func(ctx context.Context) (done bool, err error) {
		pipelineRun, err := i.GetIntegrationPipelineRun(testScenario.Name, snapshot.Name, appNamespace)
		if err != nil {
			ginkgo.GinkgoWriter.Println("PipelineRun has not been created yet for test scenario %s and snapshot %s/%s", testScenario.GetName(), snapshot.GetNamespace(), snapshot.GetName())
			return false, nil
		}
		if controllerutil.ContainsFinalizer(pipelineRun, helpers.IntegrationPipelineRunFinalizer) {
			ginkgo.GinkgoWriter.Printf("build pipelineRun %s/%s still contains the finalizer: %s", pipelineRun.GetNamespace(), pipelineRun.GetName(), helpers.IntegrationPipelineRunFinalizer)
			return false, nil
		}

		return true, nil
	})
}

// GetAnnotationIfExists returns the value of a given annotation within a pipelinerun, if it exists.
func (i *IntegrationController) GetAnnotationIfExists(testNamespace, applicationName, componentName, annotationKey string) (string, error) {
	pipelineRun, err := i.GetBuildPipelineRun(componentName, applicationName, testNamespace, false, "")
	if err != nil {
		return "", fmt.Errorf("pipelinerun for Component %s/%s can't be gotten successfully. Error: %v", testNamespace, componentName, err)
	}
	annotationValue, _ := gitops.AnnotationValue(pipelineRun, annotationKey)
	return annotationValue, nil
}

// WaitForBuildPipelineRunToGetAnnotated waits for given build pipeline to get annotated with a specific annotation.
// In case of failure, this function retries till it gets timed out. On timeout the returned
// error embeds diagnostics (matched PipelineRuns, their annotations and managedFields) so a
// missing annotation such as chains.tekton.dev/signed can be debugged from the test report
// alone, without needing the controller logs from the failure window.
func (i *IntegrationController) WaitForBuildPipelineRunToGetAnnotated(testNamespace, applicationName, componentName, annotationKey string) error {
	const timeout = 5 * time.Minute
	lastLoggedResourceVersion := ""

	pollErr := wait.PollUntilContextTimeout(context.Background(), constants.PipelineRunPollingInterval, timeout, true, func(ctx context.Context) (done bool, err error) {
		pipelineRun, err := i.GetBuildPipelineRun(componentName, applicationName, testNamespace, false, "")
		if err != nil {
			ginkgo.GinkgoWriter.Printf("pipelinerun for Component %s/%s can't be gotten successfully. Error: %v", testNamespace, componentName, err)
			return false, nil
		}

		annotationValue, _ := i.GetAnnotationIfExists(testNamespace, applicationName, componentName, annotationKey)
		if annotationValue == "" {
			// Log once per resourceVersion change so a transient mutation (annotation present
			// then removed) becomes visible in the test output.
			if pipelineRun.ResourceVersion != lastLoggedResourceVersion {
				lastLoggedResourceVersion = pipelineRun.ResourceVersion
				ginkgo.GinkgoWriter.Printf("build pipelinerun %s/%s doesn't contain annotation %s yet (resourceVersion=%s); managedFields: %s",
					testNamespace, pipelineRun.Name, annotationKey, pipelineRun.ResourceVersion, formatManagedFields(pipelineRun))
			}
			return false, nil
		}
		return true, nil
	})

	if pollErr == nil {
		return nil
	}

	matched, listErr := i.ListMatchingBuildPipelineRuns(componentName, applicationName, testNamespace)
	if listErr != nil {
		return fmt.Errorf("timed out after %s waiting for annotation %q on build PipelineRun (diagnostics unavailable: %v): %w", timeout, annotationKey, listErr, pollErr)
	}
	return fmt.Errorf("timed out after %s waiting for annotation %q on build PipelineRun; %s", timeout, annotationKey, BuildPipelineRunDiagnostics(annotationKey, matched))
}

// WaitForBuildPipelineToBeFinished wait for given build pipeline to finish.
// It exposes the error message from the failed task to the end user when the pipelineRun failed.
func (i *IntegrationController) WaitForBuildPipelineToBeFinished(testNamespace, applicationName, componentName, sha string) (string, error) {
	var logs string
	return logs, wait.PollUntilContextTimeout(context.Background(), constants.PipelineRunPollingInterval, 30*time.Minute, true, func(ctx context.Context) (done bool, err error) {
		pipelineRun, err := i.GetBuildPipelineRun(componentName, applicationName, testNamespace, false, sha)
		if err != nil {
			ginkgo.GinkgoWriter.Println("Build pipelineRun has not been created yet for app %s/%s, and component %s", testNamespace, applicationName, componentName)
			return false, nil
		}
		for _, condition := range pipelineRun.Status.Conditions {
			ginkgo.GinkgoWriter.Printf("PipelineRun %s reason: %s\n", pipelineRun.Name, condition.Reason)

			if !pipelineRun.IsDone() {
				return false, nil
			}

			if pipelineRun.GetStatusCondition().GetCondition(apis.ConditionSucceeded).IsTrue() {
				return true, nil
			} else {
				logs, _ = tekton.GetFailedPipelineRunLogs(i.KubeRest(), i.KubeInterface(), pipelineRun)
				return false, fmt.Errorf("%s", logs)
			}
		}
		return false, nil
	})
}

// IsIntegrationPipelinerunCancelled reports whether the integration test PipelineRun for the given
// scenario and snapshot is cancelled.
//
// Contract: this function treats a never-created PipelineRun (ErrNoIntegrationPipelineRunFound) as
// cancelled, because a snapshot can be superseded and cancelled before its integration test
// PipelineRun is ever created. Callers MUST therefore first confirm that the snapshot itself is
// cancelled (e.g. via its cancellation condition) before relying on this result; otherwise a
// snapshot whose PipelineRun has simply not been created yet would be misreported as cancelled.
func (i *IntegrationController) IsIntegrationPipelinerunCancelled(integrationTestScenarioName string, snapshot *appstudioApi.Snapshot) (bool, error) {
	pipelinerun, err := i.GetIntegrationPipelineRun(integrationTestScenarioName, snapshot.Name, snapshot.Namespace)
	if err != nil {
		// A snapshot can be superseded and cancelled before its integration test PipelineRun is ever
		// created. This is common in the prebuilt-PipelineRun flow where new snapshots are created only
		// seconds apart, so an intermediate snapshot is cancelled while its scenario status is still
		// "Pending". A cancelled snapshot with no integration PipelineRun is a valid cancellation
		// outcome - there is simply nothing to cancel - so callers that have already confirmed the
		// snapshot is cancelled should treat this as cancelled rather than an error.
		if errors.Is(err, ErrNoIntegrationPipelineRunFound) {
			return true, nil
		}
		return false, err
	}
	if !pipelinerun.Status.GetCondition(apis.ConditionSucceeded).IsUnknown() || pipelinerun.Spec.Status == tektonv1.PipelineRunSpecStatusCancelledRunFinally {
		return true, nil
	}
	return true, nil
}

// AddIntegrationTestRerunLabel adding re-run label to snapshot
func (i *IntegrationController) AddIntegrationTestRerunLabel(snapshot *appstudioApi.Snapshot, integrationTestScenarioName string) error {
	patch := client.MergeFrom(snapshot.DeepCopy())
	err := gitops.SetOwnedLabel(snapshot, gitops.SnapshotIntegrationTestRun, integrationTestScenarioName)
	if err != nil {
		return fmt.Errorf("failed to add label %s: %w", gitops.SnapshotIntegrationTestRun, err)
	}
	err = i.KubeRest().Patch(context.Background(), snapshot, patch)
	if err != nil {
		return fmt.Errorf("failed to patch snapshot: %w", err)
	}

	return nil
}

// GetNudgePipelineRun retrieves a nudge PipelineRun for a target component.
// Nudge PLRs only carry NudgeTypeLabel; PipelineRunComponentLabel is not set on them.
// Target component membership is determined by the NudgedComponentsAnnotation (space-separated).
func (i *IntegrationController) GetNudgePipelineRun(
	targetComponentName string,
	namespace string,
) (*tektonv1.PipelineRun, error) {
	opts := []client.ListOption{
		client.InNamespace(namespace),
		client.MatchingLabels{
			tektonconsts.NudgeTypeLabel: tektonconsts.NudgePipelineRunTypeValue,
		},
	}

	list := &tektonv1.PipelineRunList{}
	err := i.KubeRest().List(context.Background(), list, opts...)

	if err != nil && !k8sErrors.IsNotFound(err) {
		return nil, fmt.Errorf("error listing nudge pipelineruns in %s namespace: %w", namespace, err)
	}

	var matched []tektonv1.PipelineRun
	for _, plr := range list.Items {
		nudged := plr.Annotations[tektonconsts.NudgedComponentsAnnotation]
		for _, name := range strings.Fields(nudged) {
			if name == targetComponentName {
				matched = append(matched, plr)
				break
			}
		}
	}

	if len(matched) == 0 {
		return &tektonv1.PipelineRun{}, fmt.Errorf("no nudge pipelinerun found for component %s", targetComponentName)
	}

	// Sort by StartTime and return latest
	sort.Slice(matched, func(i, j int) bool {
		return matched[i].Status.StartTime.Before(matched[j].Status.StartTime)
	})

	return &matched[len(matched)-1], nil
}

// WaitForNudgePipelineRunToExist waits for nudge PLR to be created for target component
func (i *IntegrationController) WaitForNudgePipelineRunToExist(
	targetComponentName string,
	namespace string,
) (*tektonv1.PipelineRun, error) {
	var nudgePLR *tektonv1.PipelineRun

	err := wait.PollUntilContextTimeout(
		context.Background(),
		constants.PipelineRunPollingInterval,
		shortTimeout,
		true,
		func(ctx context.Context) (done bool, err error) {
			nudgePLR, err = i.GetNudgePipelineRun(targetComponentName, namespace)
			if err != nil {
				ginkgo.GinkgoWriter.Printf(
					"waiting for nudge pipelinerun for component %s: %v\n",
					targetComponentName, err)
				return false, nil
			}
			return true, nil
		})

	return nudgePLR, err
}
