package integration

import (
	"context"
	"fmt"
	"time"

	appstudioApi "github.com/konflux-ci/application-api/api/v1alpha1"
	"github.com/konflux-ci/integration-service/e2e-tests/pkg/constants"
	"github.com/konflux-ci/integration-service/e2e-tests/pkg/utils"
	"github.com/konflux-ci/integration-service/gitops"
	intgteststat "github.com/konflux-ci/integration-service/pkg/integrationteststatus"
	"github.com/konflux-ci/integration-service/pkg/keys"
	tektonconsts "github.com/konflux-ci/integration-service/tekton/consts"
	ginkgo "github.com/onsi/ginkgo/v2"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// CreateSnapshotWithComponents creates a Snapshot. When usingComponentGroups is true the Snapshot is
// associated with a ComponentGroup (new model); otherwise it is associated with an Application (legacy
// model). Exactly one of Application or ComponentGroup is set.
func (i *IntegrationController) CreateSnapshotWithComponents(snapshotName, componentName, componentGroupName, namespace string, snapshotComponents []appstudioApi.SnapshotComponent, usingComponentGroups bool) (*appstudioApi.Snapshot, error) {
	snapshot := &appstudioApi.Snapshot{
		ObjectMeta: metav1.ObjectMeta{
			Name:      snapshotName,
			Namespace: namespace,
			Labels: map[string]string{
				gitops.SnapshotTypeLabel:               gitops.SnapshotComponentType,
				tektonconsts.PipelineRunComponentLabel: componentName,
				gitops.PipelineAsCodeEventTypeLabel:    gitops.PipelineAsCodePushType,
			},
		},
		Spec: appstudioApi.SnapshotSpec{
			Components: snapshotComponents,
		},
	}

	// TODO: remove this if statement and set spec.ComponentGroup in the block
	// above when we remove old application model-specific code
	if usingComponentGroups {
		snapshot.Spec.ComponentGroup = componentGroupName
	} else {
		snapshot.Spec.Application = componentGroupName
	}

	return snapshot, i.KubeRest().Create(context.Background(), snapshot)
}

// CreateSnapshotWithImage creates a snapshot using an image. When usingComponentGroups is true the
// Snapshot is associated with a ComponentGroup (new model); otherwise it is associated with an
// Application (legacy model).
func (i *IntegrationController) CreateSnapshotWithImage(componentName, componentGroupName, namespace, containerImage string, usingComponentGroups bool) (*appstudioApi.Snapshot, error) {
	snapshotComponents := []appstudioApi.SnapshotComponent{
		{
			Name:           componentName,
			ContainerImage: containerImage,
		},
	}
	snapshotName := "snapshot-sample-" + utils.GenerateRandomString(4)
	return i.CreateSnapshotWithComponents(snapshotName, componentName, componentGroupName, namespace, snapshotComponents, usingComponentGroups)
}

// GetSnapshot returns the Snapshot in the namespace and nil if it's not found
// It will search for the Snapshot based on the Snapshot name, associated PipelineRun name or Component name
// In the case the List operation fails, an error will be returned.
func (i *IntegrationController) GetSnapshot(snapshotName, pipelineRunName, componentName, namespace string) (*appstudioApi.Snapshot, error) {
	ctx := context.Background()
	// If Snapshot name is provided, try to get the resource directly
	if len(snapshotName) > 0 {
		snapshot := &appstudioApi.Snapshot{}
		if err := i.KubeRest().Get(ctx, types.NamespacedName{Name: snapshotName, Namespace: namespace}, snapshot); err != nil {
			return nil, fmt.Errorf("couldn't find Snapshot with name '%s' in '%s' namespace", snapshotName, namespace)
		}
		return snapshot, nil
	}
	// Search for the Snapshot in the namespace based on the associated Component or PipelineRun
	snapshots := &appstudioApi.SnapshotList{}
	opts := []client.ListOption{
		client.InNamespace(namespace),
	}
	err := i.KubeRest().List(ctx, snapshots, opts...)
	if err != nil {
		return nil, fmt.Errorf("error when listing Snapshots in '%s' namespace", namespace)
	}
	for _, snapshot := range snapshots.Items {
		if snapshot.Name == snapshotName {
			return &snapshot, nil
		}
		// find snapshot by pipelinerun name
		buildPipelineRunName, _ := gitops.LabelValue(&snapshot, gitops.BuildPipelineRunNameLabel)
		if len(pipelineRunName) > 0 && buildPipelineRunName == pipelineRunName {
			return &snapshot, nil
		}
		// find snapshot by component name only when a pipelinerun name was not provided
		snapshotComponentName, _ := gitops.LabelValue(&snapshot, tektonconsts.PipelineRunComponentLabel)
		if len(componentName) > 0 && snapshotComponentName == componentName {
			return &snapshot, nil
		}
	}
	return nil, fmt.Errorf("no snapshot found for component '%s', pipelineRun '%s' in '%s' namespace", componentName, pipelineRunName, namespace)
}

// DeleteSnapshot removes given snapshot from specified namespace.
// A NotFound error is treated as success: the snapshot garbage collector
// (cmd/snapshotgc) may delete a merged or cancelled PR snapshot at any time,
// including between the PR merge and the test teardown (STONEINTG-1952).
func (i *IntegrationController) DeleteSnapshot(hasSnapshot *appstudioApi.Snapshot, namespace string) error {
	if hasSnapshot == nil {
		return nil
	}
	if err := i.KubeRest().Delete(context.Background(), hasSnapshot); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("failed to delete snapshot %s/%s: %w", namespace, hasSnapshot.Name, err)
	}
	return nil
}

// KeepSnapshot annotates the snapshot with keep-snapshot=true so the snapshot
// garbage collector does not delete it while the e2e suite is still using it
// (STONEINTG-1952). It is best-effort: a failed patch is logged but does not
// fail the test, and the DeleteSnapshot teardown tolerates a GC deletion.
func (i *IntegrationController) KeepSnapshot(snapshot *appstudioApi.Snapshot, namespace string) {
	if snapshot == nil {
		return
	}
	annotation := keys.Test("keep-snapshot")
	if snapshot.Annotations[annotation.Old] == "true" || snapshot.Annotations[annotation.New] == "true" {
		return
	}
	updated := snapshot.DeepCopy()
	if updated.Annotations == nil {
		updated.Annotations = map[string]string{}
	}
	updated.Annotations[annotation.Old] = "true"
	if err := i.KubeRest().Patch(context.Background(), updated, client.MergeFrom(snapshot)); err != nil {
		ginkgo.GinkgoWriter.Printf("unable to annotate snapshot %s/%s with keep-snapshot: %v\n", namespace, snapshot.Name, err)
		return
	}
	snapshot.Annotations = updated.Annotations
}

// PatchSnapshot patches the given snapshot with the provided patch.
func (i *IntegrationController) PatchSnapshot(oldSnapshot *appstudioApi.Snapshot, newSnapshot *appstudioApi.Snapshot) error {
	patch := client.MergeFrom(oldSnapshot)
	return i.KubeRest().Patch(context.Background(), newSnapshot, patch)
}

// WaitForSnapshotToGetCreated wait for the Snapshot to get created successfully.
func (i *IntegrationController) WaitForSnapshotToGetCreated(snapshotName, pipelinerunName, componentName, testNamespace string) (*appstudioApi.Snapshot, error) {
	var snapshot *appstudioApi.Snapshot

	err := wait.PollUntilContextTimeout(context.Background(), constants.PipelineRunPollingInterval, 10*time.Minute, true, func(ctx context.Context) (done bool, err error) {
		snapshot, err = i.GetSnapshot(snapshotName, pipelinerunName, componentName, testNamespace)
		if err != nil {
			ginkgo.GinkgoWriter.Printf("unable to get the Snapshot within the namespace %s. Error: %v", testNamespace, err)
			return false, nil
		}
		return true, nil
	})

	if err == nil {
		// Protect the snapshot from the GC for as long as the suite uses it.
		i.KeepSnapshot(snapshot, testNamespace)
	}

	return snapshot, err
}

// GetIntegrationTestStatusDetailFromSnapshot parses snapshot annotation and returns integration test status detail
func (i *IntegrationController) GetIntegrationTestStatusDetailFromSnapshot(snapshot *appstudioApi.Snapshot, scenarioName string) (*intgteststat.IntegrationTestStatusDetail, error) {
	resultsJson, _ := gitops.AnnotationValue(snapshot, gitops.SnapshotTestsStatusAnnotation)
	statuses, err := intgteststat.NewSnapshotIntegrationTestStatuses(resultsJson)
	if err != nil {
		return nil, fmt.Errorf("failed to create new SnapshotIntegrationTestStatuses object: %w", err)
	}
	statusDetail, ok := statuses.GetScenarioStatus(scenarioName)
	if !ok {
		return nil, fmt.Errorf("status detail for scenario %s not found", scenarioName)
	}
	return statusDetail, nil
}

// IsSnapshotMarkedAsCanceled returns true if snapshot is marked as AppStudioIntegrationStatusCanceled
func (i *IntegrationController) IsSnapshotMarkedAsCanceled(snapshot *appstudioApi.Snapshot) bool {
	return gitops.IsSnapshotMarkedAsCanceled(snapshot)
}

// IsSnapshotStatusConditionSet checks if the condition with the conditionType in the status of Snapshot has been marked as the conditionStatus and reason.
func (i *IntegrationController) IsSnapshotStatusConditionSet(snapshot *appstudioApi.Snapshot, conditionType string, conditionStatus metav1.ConditionStatus, reason string) bool {
	return gitops.IsSnapshotStatusConditionSet(snapshot, conditionType, conditionStatus, reason)
}

// SortSnapshots sorts the snapshots according to the snapshot annotation BuildPipelineRunStartTime
func (i *IntegrationController) SortSnapshots(snapshots []appstudioApi.Snapshot) []appstudioApi.Snapshot {
	return gitops.SortSnapshots(snapshots)
}

func (i *IntegrationController) IsOlderSnapshotAndIntegrationPlrCancelled(snapshots []appstudioApi.Snapshot, integrationTestScenarioName string) (bool, error) {
	snapshots = i.SortSnapshots(snapshots)
	if len(snapshots) < 2 {
		return false, fmt.Errorf("the length of snapshots < 2, there is no older snapshot")
	}

	if !i.IsSnapshotMarkedAsCanceled(&snapshots[1]) {
		return false, fmt.Errorf("older snapshot has not been cancelled as expected")
	}
	isCancelled, err := i.IsIntegrationPipelinerunCancelled(integrationTestScenarioName, &snapshots[1])
	if err != nil {
		return false, err
	}
	if !isCancelled {
		return false, fmt.Errorf("integration pipelinerun has not been cancelled as expected")
	}
	return true, nil
}
