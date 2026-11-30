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

package loader

import (
	"context"
	"fmt"

	oldapplicationapiv1alpha1 "github.com/konflux-ci/application-api/api/v1alpha1"
	imagerepositoryv1alpha1 "github.com/konflux-ci/image-controller/api/v1alpha1"
	"github.com/konflux-ci/integration-service/api/konflux/v1beta2"
	integrationv1beta2 "github.com/konflux-ci/integration-service/api/v1beta2"
	toolkit "github.com/konflux-ci/operator-toolkit/loader"
	releasev1alpha1 "github.com/konflux-ci/release-service/api/v1alpha1"
	pacv1alpha1 "github.com/openshift-pipelines/pipelines-as-code/pkg/apis/pipelinesascode/v1alpha1"
	tektonv1 "github.com/tektoncd/pipeline/pkg/apis/pipeline/v1"
	resolutionv1beta1 "github.com/tektoncd/pipeline/pkg/apis/resolution/v1beta1"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type mockLoader struct {
	loader    ObjectLoader
	apiReader client.Reader
}

const (
	ApplicationContextKey toolkit.ContextKey = iota
	ComponentGroupContextKey
	ComponentContextKey
	SnapshotContextKey
	SnapshotEnvironmentBindingContextKey
	DeploymentTargetContextKey
	DeploymentTargetClaimContextKey
	IntegrationTestScenarioContextKey
	TaskRunContextKey
	ApplicationComponentsContextKey
	SnapshotComponentsContextKey
	EnvironmentContextKey
	ReleaseContextKey
	PipelineRunsContextKey
	AllIntegrationTestScenariosContextKey
	AllIntegrationTestScenariosForComponentGroupContextKey
	AllIntegrationTestScenariosForComponentGroupsContextKey
	AllIntegrationTestScenariosForSnapshotContextKey
	AllSnapshotsContextKey
	AutoReleasePlansContextKey
	GetScenarioContextKey
	AllEnvironmentsForScenarioContextKey
	AllSnapshotsForBuildPipelineRunApplicationContextKey
	AllSnapshotsForBuildPipelineRunContextKey
	AllSnapshotsForGivenPRContextKey
	AllPullSnapshotsForGivenPRContextKey
	AllTaskRunsWithMatchingPipelineRunLabelContextKey
	GetPipelineRunContextKey
	GetComponentContextKey
	GetBuildPLRContextKey
	GetComponentSnapshotsKey
	GetPRSnapshotsKey
	GetPipelineRunforSnapshotsKey
	GetComponentsFromSnapshotForPRGroupKey
	GetGroupSnapshotsKey
	ResolutionRequestContextKey
	GetPRComponentSnapshotsForComponentContextKey
	ComponentGroupsContextKey
	NestedComponentGroupsContextKey
	RequiredIntegrationTestScenariosForSnapshotContextKey
	GetPushComponentSnapshotsForComponentContextKey
	NudgeConfigContextKey
	NamespaceComponentsContextKey
	SecretContextKey
	ServiceAccountContextKey
	RepositoriesContextKey
	ImageRepositoriesContextKey
	ReleasePlanAdmissionsContextKey
)

func (l *mockLoader) objectLoader() {}

func NewMockLoader() ObjectLoader {
	return NewMockLoaderWithAPIReader(nil)
}

// NewMockLoaderWithAPIReader returns a mock loader that reads TaskRuns missing
// from the context list with apiReader. A nil apiReader uses the client passed
// to GetTaskRunsReferencedByPipelineRun. Context overrides still take precedence.
func NewMockLoaderWithAPIReader(apiReader client.Reader) ObjectLoader {
	return &mockLoader{
		loader:    NewLoaderWithAPIReader(apiReader),
		apiReader: apiReader,
	}
}

// GetReleasesWithSnapshot returns the resource and error passed as values of the context.
func (l *mockLoader) GetReleasesWithSnapshot(ctx context.Context, c client.Client, snapshot *oldapplicationapiv1alpha1.Snapshot) (*[]releasev1alpha1.Release, error) {
	if ctx.Value(ReleaseContextKey) == nil {
		return l.loader.GetReleasesWithSnapshot(ctx, c, snapshot)
	}
	release, err := toolkit.GetMockedResourceAndErrorFromContext(ctx, ReleaseContextKey, &releasev1alpha1.Release{})
	return &[]releasev1alpha1.Release{*release}, err
}

// GetAllApplicationComponents returns the resource and error passed as values of the context.
func (l *mockLoader) GetAllApplicationComponents(ctx context.Context, c client.Client, application *oldapplicationapiv1alpha1.Application) (*[]oldapplicationapiv1alpha1.Component, error) {
	if ctx.Value(ApplicationComponentsContextKey) == nil {
		return l.loader.GetAllApplicationComponents(ctx, c, application)
	}
	components, err := toolkit.GetMockedResourceAndErrorFromContext(ctx, ApplicationComponentsContextKey, []oldapplicationapiv1alpha1.Component{})
	return &components, err
}

// GetAllComponentsInNamespace returns the resource and error passed as values of the context.
func (l *mockLoader) GetAllComponentsInNamespace(ctx context.Context, c client.Client, namespace string) (*[]oldapplicationapiv1alpha1.Component, error) {
	if ctx.Value(NamespaceComponentsContextKey) == nil {
		return l.loader.GetAllComponentsInNamespace(ctx, c, namespace)
	}
	components, err := toolkit.GetMockedResourceAndErrorFromContext(ctx, NamespaceComponentsContextKey, []oldapplicationapiv1alpha1.Component{})
	return &components, err
}

// GetApplicationFromSnapshot returns the resource and error passed as values of the context.
func (l *mockLoader) GetApplicationFromSnapshot(ctx context.Context, c client.Client, snapshot *oldapplicationapiv1alpha1.Snapshot) (*oldapplicationapiv1alpha1.Application, error) {
	if ctx.Value(ApplicationContextKey) == nil {
		return l.loader.GetApplicationFromSnapshot(ctx, c, snapshot)
	}
	return toolkit.GetMockedResourceAndErrorFromContext(ctx, ApplicationContextKey, &oldapplicationapiv1alpha1.Application{})
}

// GetComponentFromSnapshot returns the resource and error passed as values of the context.
func (l *mockLoader) GetComponentFromSnapshot(ctx context.Context, c client.Client, snapshot *oldapplicationapiv1alpha1.Snapshot) (*oldapplicationapiv1alpha1.Component, error) {
	if ctx.Value(ComponentContextKey) == nil {
		return l.loader.GetComponentFromSnapshot(ctx, c, snapshot)
	}
	return toolkit.GetMockedResourceAndErrorFromContext(ctx, ComponentContextKey, &oldapplicationapiv1alpha1.Component{})
}

// GetComponentFromPipelineRun returns the resource and error passed as values of the context.
func (l *mockLoader) GetComponentFromPipelineRun(ctx context.Context, c client.Client, pipelineRun *tektonv1.PipelineRun) (*oldapplicationapiv1alpha1.Component, error) {
	if ctx.Value(ComponentContextKey) == nil {
		return l.loader.GetComponentFromPipelineRun(ctx, c, pipelineRun)
	}
	return toolkit.GetMockedResourceAndErrorFromContext(ctx, ComponentContextKey, &oldapplicationapiv1alpha1.Component{})
}

// GetApplicationFromPipelineRun returns the resource and error passed as values of the context.
func (l *mockLoader) GetApplicationFromPipelineRun(ctx context.Context, c client.Client, pipelineRun *tektonv1.PipelineRun) (*oldapplicationapiv1alpha1.Application, error) {
	if ctx.Value(ApplicationContextKey) == nil {
		return l.loader.GetApplicationFromPipelineRun(ctx, c, pipelineRun)
	}
	return toolkit.GetMockedResourceAndErrorFromContext(ctx, ApplicationContextKey, &oldapplicationapiv1alpha1.Application{})
}

// GetApplicationFromComponent returns the resource and error passed as values of the context.
func (l *mockLoader) GetApplicationFromComponent(ctx context.Context, c client.Client, component *oldapplicationapiv1alpha1.Component) (*oldapplicationapiv1alpha1.Application, error) {
	if ctx.Value(ApplicationContextKey) == nil {
		return l.loader.GetApplicationFromComponent(ctx, c, component)
	}
	return toolkit.GetMockedResourceAndErrorFromContext(ctx, ApplicationContextKey, &oldapplicationapiv1alpha1.Application{})
}

// GetComponentGroupsForComponentVersion returns the r esource and error passed as values of the context
func (l *mockLoader) GetComponentGroupsForComponentVersion(ctx context.Context, c client.Client, componentName, namespace, version string) (*[]v1beta2.ComponentGroup, error) {
	if ctx.Value(ComponentGroupsContextKey) == nil {
		return l.loader.GetComponentGroupsForComponentVersion(ctx, c, componentName, namespace, version)
	}
	//cg, err := toolkit.GetMockedResourceAndErrorFromContext(ctx, ComponentGroupsContextKey, &v1beta2.ComponentGroup{})
	//return &[]v1beta2.ComponentGroup{*cg}, err
	return toolkit.GetMockedResourceAndErrorFromContext(ctx, ComponentGroupsContextKey, &[]v1beta2.ComponentGroup{})
}

// GetSnapshotFromPipelineRun returns the resource and error passed as values of the context.
func (l *mockLoader) GetSnapshotFromPipelineRun(ctx context.Context, c client.Client, pipelineRun *tektonv1.PipelineRun) (*oldapplicationapiv1alpha1.Snapshot, error) {
	if ctx.Value(SnapshotContextKey) == nil {
		return l.loader.GetSnapshotFromPipelineRun(ctx, c, pipelineRun)
	}
	return toolkit.GetMockedResourceAndErrorFromContext(ctx, SnapshotContextKey, &oldapplicationapiv1alpha1.Snapshot{})
}

// GetAllIntegrationTestScenariosForApplication returns the resource and error passed as values of the context.
func (l *mockLoader) GetAllIntegrationTestScenariosForApplication(ctx context.Context, c client.Client, application *oldapplicationapiv1alpha1.Application) (*[]integrationv1beta2.IntegrationTestScenario, error) {
	if ctx.Value(AllIntegrationTestScenariosContextKey) == nil {
		return l.loader.GetAllIntegrationTestScenariosForApplication(ctx, c, application)
	}
	integrationTestScenarios, err := toolkit.GetMockedResourceAndErrorFromContext(ctx, AllIntegrationTestScenariosContextKey, []integrationv1beta2.IntegrationTestScenario{})
	return &integrationTestScenarios, err
}

// GetAllIntegrationTestScenariosForComponentGroup returns the resource and error passed as values of the context.
func (l *mockLoader) GetAllIntegrationTestScenariosForComponentGroup(ctx context.Context, c client.Client, componentGroup *v1beta2.ComponentGroup) (*[]integrationv1beta2.IntegrationTestScenario, error) {
	if ctx.Value(AllIntegrationTestScenariosForComponentGroupContextKey) == nil {
		return l.loader.GetAllIntegrationTestScenariosForComponentGroup(ctx, c, componentGroup)
	}
	integrationTestScenarios, err := toolkit.GetMockedResourceAndErrorFromContext(ctx, AllIntegrationTestScenariosForComponentGroupContextKey, []integrationv1beta2.IntegrationTestScenario{})
	if integrationTestScenarios == nil {
		return nil, err
	}
	return &integrationTestScenarios, err
}

// GetAllIntegrationTestScenariosForComponentGroups returns the resource and error passed as values of the context.
func (l *mockLoader) GetAllIntegrationTestScenariosForComponentGroups(ctx context.Context, c client.Client, componentGroups *[]v1beta2.ComponentGroup) (*[]integrationv1beta2.IntegrationTestScenario, error) {
	if ctx.Value(AllIntegrationTestScenariosForComponentGroupContextKey) == nil {
		return l.loader.GetAllIntegrationTestScenariosForComponentGroups(ctx, c, componentGroups)
	}
	integrationTestScenarios, err := toolkit.GetMockedResourceAndErrorFromContext(ctx, AllIntegrationTestScenariosForComponentGroupsContextKey, []integrationv1beta2.IntegrationTestScenario{})
	return &integrationTestScenarios, err
}

// GetRequiredIntegrationTestScenariosForSnapshot returns the resource and error passed as values of the context.
func (l *mockLoader) GetRequiredIntegrationTestScenariosForSnapshotApplication(ctx context.Context, c client.Client, application *oldapplicationapiv1alpha1.Application, snapshot *oldapplicationapiv1alpha1.Snapshot) (*[]integrationv1beta2.IntegrationTestScenario, error) {
	if ctx.Value(RequiredIntegrationTestScenariosForSnapshotContextKey) == nil {
		return l.loader.GetRequiredIntegrationTestScenariosForSnapshotApplication(ctx, c, application, snapshot)
	}
	integrationTestScenarios, err := toolkit.GetMockedResourceAndErrorFromContext(ctx, RequiredIntegrationTestScenariosForSnapshotContextKey, []integrationv1beta2.IntegrationTestScenario{})
	return &integrationTestScenarios, err
}

// GetAllIntegrationTestScenariosForSnapshotApplication returns the resource and error passed as values of the context.
func (l *mockLoader) GetAllIntegrationTestScenariosForSnapshotApplication(ctx context.Context, c client.Client, application *oldapplicationapiv1alpha1.Application, snapshot *oldapplicationapiv1alpha1.Snapshot) (*[]integrationv1beta2.IntegrationTestScenario, error) {
	if ctx.Value(AllIntegrationTestScenariosForSnapshotContextKey) == nil {
		return l.loader.GetAllIntegrationTestScenariosForSnapshotApplication(ctx, c, application, snapshot)
	}
	integrationTestScenarios, err := toolkit.GetMockedResourceAndErrorFromContext(ctx, AllIntegrationTestScenariosForSnapshotContextKey, []integrationv1beta2.IntegrationTestScenario{})
	return &integrationTestScenarios, err
}

// GetAllIntegrationTestScenariosForSnapshot returns the resource and error passed as values of the context.
func (l *mockLoader) GetAllIntegrationTestScenariosForSnapshot(ctx context.Context, c client.Client, componentGroup *v1beta2.ComponentGroup, snapshot *oldapplicationapiv1alpha1.Snapshot) (*[]integrationv1beta2.IntegrationTestScenario, error) {
	if ctx.Value(AllIntegrationTestScenariosForSnapshotContextKey) == nil {
		return l.loader.GetAllIntegrationTestScenariosForSnapshot(ctx, c, componentGroup, snapshot)
	}
	integrationTestScenarios, err := toolkit.GetMockedResourceAndErrorFromContext(ctx, AllIntegrationTestScenariosForSnapshotContextKey, []integrationv1beta2.IntegrationTestScenario{})
	return &integrationTestScenarios, err
}

// GetAllPipelineRunsForSnapshotAndScenario returns the resource and error passed as values of the context.
func (l *mockLoader) GetAllPipelineRunsForSnapshotAndScenario(ctx context.Context, c client.Client, snapshot *oldapplicationapiv1alpha1.Snapshot, integrationTestScenario *integrationv1beta2.IntegrationTestScenario) (*[]tektonv1.PipelineRun, error) {
	if ctx.Value(PipelineRunsContextKey) == nil {
		return l.loader.GetAllPipelineRunsForSnapshotAndScenario(ctx, c, snapshot, integrationTestScenario)
	}
	pipelineRuns, err := toolkit.GetMockedResourceAndErrorFromContext(ctx, PipelineRunsContextKey, []tektonv1.PipelineRun{})
	return &pipelineRuns, err
}

// GetAllSnapshots returns the resource and error passed as values of the context.
func (l *mockLoader) GetAllSnapshots(ctx context.Context, c client.Client, application *oldapplicationapiv1alpha1.Application) (*[]oldapplicationapiv1alpha1.Snapshot, error) {
	if ctx.Value(AllSnapshotsContextKey) == nil {
		return l.loader.GetAllSnapshots(ctx, c, application)
	}
	snapshots, err := toolkit.GetMockedResourceAndErrorFromContext(ctx, AllSnapshotsContextKey, []oldapplicationapiv1alpha1.Snapshot{})
	return &snapshots, err
}

// GetAutoReleasePlansForApplication returns the resource and error passed as values of the context.
func (l *mockLoader) GetAutoReleasePlansForApplication(ctx context.Context, c client.Client, application *oldapplicationapiv1alpha1.Application, snapshot *oldapplicationapiv1alpha1.Snapshot, shouldRelease bool) (*[]releasev1alpha1.ReleasePlan, error) {
	if ctx.Value(AutoReleasePlansContextKey) == nil {
		return l.loader.GetAutoReleasePlansForApplication(ctx, c, application, snapshot, shouldRelease)
	}
	autoReleasePlans, err := toolkit.GetMockedResourceAndErrorFromContext(ctx, AutoReleasePlansContextKey, []releasev1alpha1.ReleasePlan{})
	return &autoReleasePlans, err
}

// GetAutoReleasePlansForComponentGroup returns the resource and error passed as values of the context.
func (l *mockLoader) GetAutoReleasePlansForComponentGroup(ctx context.Context, c client.Client, componentGroup *v1beta2.ComponentGroup, snapshot *oldapplicationapiv1alpha1.Snapshot, shouldRelease bool) (*[]releasev1alpha1.ReleasePlan, error) {
	if ctx.Value(AutoReleasePlansContextKey) == nil {
		return l.loader.GetAutoReleasePlansForComponentGroup(ctx, c, componentGroup, snapshot, shouldRelease)
	}
	autoReleasePlans, err := toolkit.GetMockedResourceAndErrorFromContext(ctx, AutoReleasePlansContextKey, []releasev1alpha1.ReleasePlan{})
	return &autoReleasePlans, err
}

// GetScenario returns the resource and error passed as values of the context.
func (l *mockLoader) GetScenario(ctx context.Context, c client.Client, name, namespace string) (*integrationv1beta2.IntegrationTestScenario, error) {
	if ctx.Value(GetScenarioContextKey) == nil {
		return l.loader.GetScenario(ctx, c, name, namespace)
	}
	return toolkit.GetMockedResourceAndErrorFromContext(ctx, GetScenarioContextKey, &integrationv1beta2.IntegrationTestScenario{})
}

// GetComponentGroup returns the resource and error passed as values of the context.
func (l *mockLoader) GetComponentGroup(ctx context.Context, c client.Client, name, namespace string) (*v1beta2.ComponentGroup, error) {
	if ctx.Value(ComponentGroupContextKey) == nil {
		return l.loader.GetComponentGroup(ctx, c, name, namespace)
	}
	return toolkit.GetMockedResourceAndErrorFromContext(ctx, ComponentGroupContextKey, &v1beta2.ComponentGroup{})
}

// TODO: remove when we deprecate old application-specific code
func (l *mockLoader) GetAllSnapshotsForBuildPipelineRunApplication(ctx context.Context, c client.Client, pipelineRun *tektonv1.PipelineRun) (*[]oldapplicationapiv1alpha1.Snapshot, error) {
	if ctx.Value(AllSnapshotsForBuildPipelineRunApplicationContextKey) == nil {
		return l.loader.GetAllSnapshotsForBuildPipelineRunApplication(ctx, c, pipelineRun)
	}
	snapshots, err := toolkit.GetMockedResourceAndErrorFromContext(ctx, AllSnapshotsForBuildPipelineRunApplicationContextKey, []oldapplicationapiv1alpha1.Snapshot{})
	return &snapshots, err
}

func (l *mockLoader) GetAllSnapshotsForBuildPipelineRun(ctx context.Context, c client.Client, pipelineRun *tektonv1.PipelineRun, componentNames []string) (*map[string][]oldapplicationapiv1alpha1.Snapshot, error) {
	if ctx.Value(AllSnapshotsForBuildPipelineRunContextKey) == nil {
		return l.loader.GetAllSnapshotsForBuildPipelineRun(ctx, c, pipelineRun, componentNames)
	}
	snapshots, err := toolkit.GetMockedResourceAndErrorFromContext(ctx, AllSnapshotsForBuildPipelineRunContextKey, map[string][]oldapplicationapiv1alpha1.Snapshot{})
	return &snapshots, err
}

func (l *mockLoader) GetAllSnapshotsForPR(ctx context.Context, c client.Client, object metav1.ObjectMeta, componentName, pullRequest string) (*[]oldapplicationapiv1alpha1.Snapshot, error) {
	if ctx.Value(AllSnapshotsForGivenPRContextKey) == nil {
		return l.loader.GetAllSnapshotsForPR(ctx, c, object, componentName, pullRequest)
	}
	snapshots, err := toolkit.GetMockedResourceAndErrorFromContext(ctx, AllSnapshotsForGivenPRContextKey, []oldapplicationapiv1alpha1.Snapshot{})
	return &snapshots, err
}

func (l *mockLoader) GetAllPullSnapshotsForPR(ctx context.Context, c client.Client, object metav1.ObjectMeta, componentName, pullRequest string) (*[]oldapplicationapiv1alpha1.Snapshot, error) {
	if ctx.Value(AllPullSnapshotsForGivenPRContextKey) == nil {
		return l.loader.GetAllPullSnapshotsForPR(ctx, c, object, componentName, pullRequest)
	}
	snapshots, err := toolkit.GetMockedResourceAndErrorFromContext(ctx, AllPullSnapshotsForGivenPRContextKey, []oldapplicationapiv1alpha1.Snapshot{})
	return &snapshots, err
}

func (l *mockLoader) GetAllTaskRunsWithMatchingPipelineRunLabel(ctx context.Context, c client.Client, pipelineRun *tektonv1.PipelineRun) (*[]tektonv1.TaskRun, error) {
	if ctx.Value(AllTaskRunsWithMatchingPipelineRunLabelContextKey) == nil {
		return l.loader.GetAllTaskRunsWithMatchingPipelineRunLabel(ctx, c, pipelineRun)
	}
	taskRuns, err := toolkit.GetMockedResourceAndErrorFromContext(ctx, AllTaskRunsWithMatchingPipelineRunLabelContextKey, []tektonv1.TaskRun{})
	return &taskRuns, err
}

// GetTaskRun returns the context TaskRun whose name matches the request.
// The context resource may be one *tektonv1.TaskRun or a slice of TaskRuns.
// A name that is not present is reported as NotFound. An error with no resource
// is returned for every name. A context entry with neither a resource nor an
// error is reported as an error. When the context has no TaskRun, the read is
// delegated to the real loader, which uses the provided reader.
func (l *mockLoader) GetTaskRun(ctx context.Context, c client.Reader, name, namespace string) (*tektonv1.TaskRun, error) {
	if ctx.Value(TaskRunContextKey) == nil {
		return l.loader.GetTaskRun(ctx, c, name, namespace)
	}

	data, ok := ctx.Value(TaskRunContextKey).(toolkit.MockData)
	if !ok {
		return nil, fmt.Errorf("TaskRun context value has type %T", ctx.Value(TaskRunContextKey))
	}
	if data.Resource == nil {
		if data.Err == nil {
			return nil, fmt.Errorf("TaskRun context for %q has no resource or error", name)
		}
		return nil, data.Err
	}

	taskRun, found, err := selectMockTaskRun(data.Resource, name, namespace)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, k8serrors.NewNotFound(tektonv1.Resource("taskruns"), name)
	}
	return taskRun, data.Err
}

// selectMockTaskRun returns the TaskRun from resource that matches name.
// resource may be *tektonv1.TaskRun, []*tektonv1.TaskRun, or []tektonv1.TaskRun.
func selectMockTaskRun(resource any, name, namespace string) (*tektonv1.TaskRun, bool, error) {
	switch taskRuns := resource.(type) {
	case *tektonv1.TaskRun:
		if taskRunMatches(taskRuns, name, namespace) {
			return taskRuns, true, nil
		}
		return nil, false, nil
	case []*tektonv1.TaskRun:
		for _, taskRun := range taskRuns {
			if taskRunMatches(taskRun, name, namespace) {
				return taskRun, true, nil
			}
		}
		return nil, false, nil
	case []tektonv1.TaskRun:
		for i := range taskRuns {
			if taskRunMatches(&taskRuns[i], name, namespace) {
				return &taskRuns[i], true, nil
			}
		}
		return nil, false, nil
	default:
		return nil, false, fmt.Errorf("TaskRun context resource has type %T, want *tektonv1.TaskRun, []*tektonv1.TaskRun, or []tektonv1.TaskRun", resource)
	}
}

// taskRunMatches reports whether taskRun is the object requested by name and namespace.
// A TaskRun with an empty namespace matches any requested namespace.
func taskRunMatches(taskRun *tektonv1.TaskRun, name, namespace string) bool {
	if taskRun == nil || taskRun.Name != name {
		return false
	}
	if namespace != "" && taskRun.Namespace != "" && taskRun.Namespace != namespace {
		return false
	}
	return true
}

// GetTaskRunsReferencedByPipelineRun resolves referenced TaskRuns through the mock
// list and Get methods, so context overrides still apply. Names missing from the
// list are read with the API reader supplied to NewMockLoaderWithAPIReader.
func (l *mockLoader) GetTaskRunsReferencedByPipelineRun(ctx context.Context, c client.Client, pipelineRun *tektonv1.PipelineRun) (map[string]*tektonv1.TaskRun, []string, error) {
	listed, err := l.GetAllTaskRunsWithMatchingPipelineRunLabel(ctx, c, pipelineRun)
	if err != nil {
		return nil, nil, err
	}
	apiReader := readerOr(l.apiReader, c)
	return taskRunsForChildReferences(ctx, pipelineRun, listed, func(name string) (*tektonv1.TaskRun, error) {
		return l.GetTaskRun(ctx, apiReader, name, pipelineRun.Namespace)
	})
}

// GetPipelineRun returns the resource and error passed as values of the context.
func (l *mockLoader) GetPipelineRun(ctx context.Context, c client.Client, name, namespace string) (*tektonv1.PipelineRun, error) {
	if ctx.Value(GetPipelineRunContextKey) == nil {
		return l.loader.GetPipelineRun(ctx, c, name, namespace)
	}
	return toolkit.GetMockedResourceAndErrorFromContext(ctx, GetPipelineRunContextKey, &tektonv1.PipelineRun{})
}

// GetComponent returns the resource and error passed as values of the context.
func (l *mockLoader) GetComponent(ctx context.Context, c client.Client, name, namespace string) (*oldapplicationapiv1alpha1.Component, error) {
	if ctx.Value(GetComponentContextKey) == nil {
		return l.loader.GetComponent(ctx, c, name, namespace)
	}
	return toolkit.GetMockedResourceAndErrorFromContext(ctx, GetComponentContextKey, &oldapplicationapiv1alpha1.Component{})
}

// GetAppstudioComponent returns the resource and error passed as values of the context.
func (l *mockLoader) GetAppstudioComponent(ctx context.Context, c client.Client, name, namespace string) (*oldapplicationapiv1alpha1.Component, error) {
	if ctx.Value(GetComponentContextKey) == nil {
		return l.loader.GetAppstudioComponent(ctx, c, name, namespace)
	}
	return toolkit.GetMockedResourceAndErrorFromContext(ctx, GetComponentContextKey, &oldapplicationapiv1alpha1.Component{})
}

// GetPipelineRunsWithPRGroupHash returns the resource and error passed as values of the context.
func (l *mockLoader) GetPipelineRunsWithPRGroupHash(ctx context.Context, c client.Client, namespace, prGroupHash string) (*[]tektonv1.PipelineRun, error) {
	if ctx.Value(GetBuildPLRContextKey) == nil {
		return l.loader.GetPipelineRunsWithPRGroupHash(ctx, c, namespace, prGroupHash)
	}
	pipelineRuns, err := toolkit.GetMockedResourceAndErrorFromContext(ctx, GetBuildPLRContextKey, []tektonv1.PipelineRun{})
	return &pipelineRuns, err
}

// GetPipelineRunsWithPRGroupHashForApplication returns the resource and error passed as values of the context.
func (l *mockLoader) GetPipelineRunsWithPRGroupHashForApplication(ctx context.Context, c client.Client, namespace, prGroupHash, applicationName string) (*[]tektonv1.PipelineRun, error) {
	if ctx.Value(GetBuildPLRContextKey) == nil {
		return l.loader.GetPipelineRunsWithPRGroupHashForApplication(ctx, c, namespace, prGroupHash, applicationName)
	}
	pipelineRuns, err := toolkit.GetMockedResourceAndErrorFromContext(ctx, GetBuildPLRContextKey, []tektonv1.PipelineRun{})
	return &pipelineRuns, err
}

// GetMatchingComponentSnapshotsForComponentAndPRGroupHash returns the resource and error passed as values of the context
func (l *mockLoader) GetMatchingComponentSnapshotsForComponentAndPRGroupHash(ctx context.Context, c client.Client, namespace, componentName, componentVersion, prGroupHash, ownerName, ownerLabel string) (*[]oldapplicationapiv1alpha1.Snapshot, error) {
	if ctx.Value(GetComponentSnapshotsKey) == nil {
		return l.loader.GetMatchingComponentSnapshotsForComponentAndPRGroupHash(ctx, c, namespace, componentName, componentVersion, prGroupHash, ownerName, ownerLabel)
	}
	snapshots, err := toolkit.GetMockedResourceAndErrorFromContext(ctx, GetComponentSnapshotsKey, []oldapplicationapiv1alpha1.Snapshot{})
	return &snapshots, err
}

// GetMatchingComponentSnapshotsForPRGroupHash returns the resource and error passed as values of the context
func (l *mockLoader) GetMatchingComponentSnapshotsForPRGroupHash(ctx context.Context, c client.Client, nameSpace, prGroupHash, ownerName, ownerLabel string) (*[]oldapplicationapiv1alpha1.Snapshot, error) {
	if ctx.Value(GetPRSnapshotsKey) == nil {
		return l.loader.GetMatchingComponentSnapshotsForPRGroupHash(ctx, c, nameSpace, prGroupHash, ownerName, ownerLabel)
	}
	snapshots, err := toolkit.GetMockedResourceAndErrorFromContext(ctx, GetPRSnapshotsKey, []oldapplicationapiv1alpha1.Snapshot{})
	return &snapshots, err
}

func (l *mockLoader) GetMatchingGroupSnapshotsForPRGroupHash(ctx context.Context, c client.Client, nameSpace, prGroupHash, ownerName, ownerLabel string) (*[]oldapplicationapiv1alpha1.Snapshot, error) {
	if ctx.Value(GetGroupSnapshotsKey) == nil {
		return l.loader.GetMatchingGroupSnapshotsForPRGroupHash(ctx, c, nameSpace, prGroupHash, ownerName, ownerLabel)
	}
	snapshots, err := toolkit.GetMockedResourceAndErrorFromContext(ctx, GetGroupSnapshotsKey, []oldapplicationapiv1alpha1.Snapshot{})
	return &snapshots, err
}

// GetAllIntegrationPipelineRunsForSnapshot returns the resource and error passed as values of the context
func (l *mockLoader) GetAllIntegrationPipelineRunsForSnapshot(ctx context.Context, adapterClient client.Client, snapshot *oldapplicationapiv1alpha1.Snapshot) ([]tektonv1.PipelineRun, error) {
	if ctx.Value(GetPipelineRunforSnapshotsKey) == nil {
		return l.loader.GetAllIntegrationPipelineRunsForSnapshot(ctx, adapterClient, snapshot)
	}
	pipelineRuns, err := toolkit.GetMockedResourceAndErrorFromContext(ctx, GetPipelineRunforSnapshotsKey, []tektonv1.PipelineRun{})
	return pipelineRuns, err
}

func (l *mockLoader) GetComponentsFromSnapshotForPRGroup(ctx context.Context, c client.Client, namespace, prGroupHash, ownerName, ownerLabel string) ([]Tuple, error) {
	if ctx.Value(GetComponentsFromSnapshotForPRGroupKey) == nil {
		return l.loader.GetComponentsFromSnapshotForPRGroup(ctx, c, namespace, prGroupHash, ownerName, ownerLabel)
	}
	components, err := toolkit.GetMockedResourceAndErrorFromContext(ctx, GetComponentsFromSnapshotForPRGroupKey, []Tuple{})
	return components, err
}

func (l *mockLoader) GetResolutionRequest(ctx context.Context, c client.Client, namespace, name string) (resolutionv1beta1.ResolutionRequest, error) {
	if ctx.Value(ResolutionRequestContextKey) == nil {
		return l.loader.GetResolutionRequest(ctx, c, namespace, name)
	}
	resolutionRequest, err := toolkit.GetMockedResourceAndErrorFromContext(ctx, ResolutionRequestContextKey, resolutionv1beta1.ResolutionRequest{})
	return resolutionRequest, err
}

func (l *mockLoader) GetPRComponentSnapshotsForComponent(ctx context.Context, c client.Client, componentGroupNames []string, namespace, componentName, prNumber string) (*[]oldapplicationapiv1alpha1.Snapshot, error) {
	if ctx.Value(GetPRComponentSnapshotsForComponentContextKey) == nil {
		return l.loader.GetPRComponentSnapshotsForComponent(ctx, c, componentGroupNames, namespace, componentName, prNumber)
	}
	snapshots, err := toolkit.GetMockedResourceAndErrorFromContext(ctx, GetPRComponentSnapshotsForComponentContextKey, []oldapplicationapiv1alpha1.Snapshot{})
	return &snapshots, err
}

// GetComponentGroupFromSnapshot returns the resource and error passed as values of the context.
func (l *mockLoader) GetComponentGroupFromSnapshot(ctx context.Context, c client.Client, snapshot *oldapplicationapiv1alpha1.Snapshot) (*v1beta2.ComponentGroup, error) {
	if ctx.Value(ComponentGroupContextKey) == nil {
		return l.loader.GetComponentGroupFromSnapshot(ctx, c, snapshot)
	}
	return toolkit.GetMockedResourceAndErrorFromContext(ctx, ComponentGroupContextKey, &v1beta2.ComponentGroup{})
}

// GetRequiredIntegrationTestScenariosForSnapshot returns the resource and error passed as values of the context.
func (l *mockLoader) GetRequiredIntegrationTestScenariosForSnapshot(ctx context.Context, c client.Client, componentGroup *v1beta2.ComponentGroup, snapshot *oldapplicationapiv1alpha1.Snapshot) (*[]integrationv1beta2.IntegrationTestScenario, error) {
	if ctx.Value(RequiredIntegrationTestScenariosForSnapshotContextKey) == nil {
		return l.loader.GetRequiredIntegrationTestScenariosForSnapshot(ctx, c, componentGroup, snapshot)
	}
	integrationTestScenarios, err := toolkit.GetMockedResourceAndErrorFromContext(ctx, RequiredIntegrationTestScenariosForSnapshotContextKey, []integrationv1beta2.IntegrationTestScenario{})
	return &integrationTestScenarios, err
}

func (l *mockLoader) GetPRComponentSnapshotsForComponentApplication(ctx context.Context, c client.Client, namespace, applicationName, componentName, prNumber string) (*[]oldapplicationapiv1alpha1.Snapshot, error) {
	if ctx.Value(GetPRComponentSnapshotsForComponentContextKey) == nil {
		return l.loader.GetPRComponentSnapshotsForComponentApplication(ctx, c, namespace, applicationName, componentName, prNumber)
	}
	snapshots, err := toolkit.GetMockedResourceAndErrorFromContext(ctx, GetPRComponentSnapshotsForComponentContextKey, []oldapplicationapiv1alpha1.Snapshot{})
	return &snapshots, err
}

func (l *mockLoader) GetPushComponentSnapshotsForComponent(ctx context.Context, c client.Client, snapshot *oldapplicationapiv1alpha1.Snapshot) (*[]oldapplicationapiv1alpha1.Snapshot, error) {
	if ctx.Value(GetPushComponentSnapshotsForComponentContextKey) == nil {
		return l.loader.GetPushComponentSnapshotsForComponent(ctx, c, snapshot)
	}
	snapshots, err := toolkit.GetMockedResourceAndErrorFromContext(ctx, GetPushComponentSnapshotsForComponentContextKey, []oldapplicationapiv1alpha1.Snapshot{})
	return &snapshots, err
}

func (l *mockLoader) GetComponentGroupsContainingComponentGroup(ctx context.Context, c client.Client, childComponentGroup *v1beta2.ComponentGroup) ([]v1beta2.ComponentGroup, error) {
	if ctx.Value(ComponentGroupsContextKey) == nil {
		return l.loader.GetComponentGroupsContainingComponentGroup(ctx, c, childComponentGroup)
	}
	componentGroups, err := toolkit.GetMockedResourceAndErrorFromContext(ctx, ComponentGroupsContextKey, []v1beta2.ComponentGroup{})
	return componentGroups, err
}

func (l *mockLoader) GetAllComponentGroupsInNamespace(ctx context.Context, c client.Client, namespace string) ([]v1beta2.ComponentGroup, error) {
	if ctx.Value(ComponentGroupsContextKey) == nil {
		return l.loader.GetAllComponentGroupsInNamespace(ctx, c, namespace)
	}
	componentGroups, err := toolkit.GetMockedResourceAndErrorFromContext(ctx, ComponentGroupsContextKey, []v1beta2.ComponentGroup{})
	return componentGroups, err
}

func (l *mockLoader) GetNestedComponentGroupsForComponentGroup(ctx context.Context, c client.Client, componentGroup *v1beta2.ComponentGroup) ([]v1beta2.ComponentGroup, error) {
	if ctx.Value(NestedComponentGroupsContextKey) == nil {
		return l.loader.GetNestedComponentGroupsForComponentGroup(ctx, c, componentGroup)
	}
	componentGroups, err := toolkit.GetMockedResourceAndErrorFromContext(ctx, NestedComponentGroupsContextKey, []v1beta2.ComponentGroup{})
	return componentGroups, err
}

// GetNudgeConfigForNamespace returns the resource and error passed as values of the context.
func (l *mockLoader) GetNudgeConfigForNamespace(ctx context.Context, c client.Client, namespace string) (*v1beta2.NudgeConfig, error) {
	if ctx.Value(NudgeConfigContextKey) == nil {
		return l.loader.GetNudgeConfigForNamespace(ctx, c, namespace)
	}
	return toolkit.GetMockedResourceAndErrorFromContext(ctx, NudgeConfigContextKey, &v1beta2.NudgeConfig{})
}

func (l *mockLoader) GetSecret(ctx context.Context, c client.Client, name, namespace string) (*corev1.Secret, error) {
	if ctx.Value(SecretContextKey) == nil {
		return l.loader.GetSecret(ctx, c, name, namespace)
	}
	return toolkit.GetMockedResourceAndErrorFromContext(ctx, SecretContextKey, &corev1.Secret{})
}

func (l *mockLoader) GetServiceAccount(ctx context.Context, c client.Client, name, namespace string) (*corev1.ServiceAccount, error) {
	if ctx.Value(ServiceAccountContextKey) == nil {
		return l.loader.GetServiceAccount(ctx, c, name, namespace)
	}
	return toolkit.GetMockedResourceAndErrorFromContext(ctx, ServiceAccountContextKey, &corev1.ServiceAccount{})
}

func (l *mockLoader) GetAllRepositoriesInNamespace(ctx context.Context, c client.Client, namespace string) (*[]pacv1alpha1.Repository, error) {
	if ctx.Value(RepositoriesContextKey) == nil {
		return l.loader.GetAllRepositoriesInNamespace(ctx, c, namespace)
	}
	repositories, err := toolkit.GetMockedResourceAndErrorFromContext(ctx, RepositoriesContextKey, []pacv1alpha1.Repository{})
	return &repositories, err
}

// GetImageRepositoriesForComponent returns the resource and error passed as values of the context.
func (l *mockLoader) GetImageRepositoriesForComponent(ctx context.Context, c client.Client, componentName, namespace string) (*[]imagerepositoryv1alpha1.ImageRepository, error) {
	if ctx.Value(ImageRepositoriesContextKey) == nil {
		return l.loader.GetImageRepositoriesForComponent(ctx, c, componentName, namespace)
	}
	imageRepositories, err := toolkit.GetMockedResourceAndErrorFromContext(ctx, ImageRepositoriesContextKey, []imagerepositoryv1alpha1.ImageRepository{})
	return &imageRepositories, err
}

// GetReleasePlanAdmissions returns the resource and error passed as values of the context.
func (l *mockLoader) GetReleasePlanAdmissions(ctx context.Context, c client.Client) (*[]releasev1alpha1.ReleasePlanAdmission, error) {
	if ctx.Value(ReleasePlanAdmissionsContextKey) == nil {
		return l.loader.GetReleasePlanAdmissions(ctx, c)
	}
	releasePlanAdmissions, err := toolkit.GetMockedResourceAndErrorFromContext(ctx, ReleasePlanAdmissionsContextKey, []releasev1alpha1.ReleasePlanAdmission{})
	return &releasePlanAdmissions, err
}
