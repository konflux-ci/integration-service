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

// Package loader contains functions used to load resource from the cluster
package loader

import (
	"context"
	"fmt"
	"strings"

	applicationapiv1alpha1 "github.com/konflux-ci/application-api/api/konflux/v1alpha1"
	oldapplicationapiv1alpha1 "github.com/konflux-ci/application-api/api/v1alpha1"
	imagerepositoryv1alpha1 "github.com/konflux-ci/image-controller/api/v1alpha1"
	konfluxv1beta2 "github.com/konflux-ci/integration-service/api/konflux/v1beta2"
	integrationv1beta2 "github.com/konflux-ci/integration-service/api/v1beta2"
	"github.com/konflux-ci/integration-service/gitops"
	"github.com/konflux-ci/integration-service/helpers"
	"github.com/konflux-ci/integration-service/pkg/conversion"
	"github.com/konflux-ci/integration-service/pkg/keys"
	tektonconsts "github.com/konflux-ci/integration-service/tekton/consts"
	toolkit "github.com/konflux-ci/operator-toolkit/loader"
	"github.com/konflux-ci/operator-toolkit/metadata"
	releasev1alpha1 "github.com/konflux-ci/release-service/api/v1alpha1"
	pacv1alpha1 "github.com/openshift-pipelines/pipelines-as-code/pkg/apis/pipelinesascode/v1alpha1"
	tektonv1 "github.com/tektoncd/pipeline/pkg/apis/pipeline/v1"
	resolutionv1beta1 "github.com/tektoncd/pipeline/pkg/apis/resolution/v1beta1"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
)

// ObjectLoader loads Kubernetes objects for the integration service.
// It is not meant to be implemented outside this package. The unexported
// objectLoader method keeps the interface sealed, so new methods can be
// added here without breaking external code.
type ObjectLoader interface {
	GetReleasesWithSnapshot(ctx context.Context, c client.Client, snapshot *oldapplicationapiv1alpha1.Snapshot) (*[]releasev1alpha1.Release, error)
	GetReleasePlanAdmissions(ctx context.Context, c client.Client) (*[]releasev1alpha1.ReleasePlanAdmission, error)
	GetAllApplicationComponents(ctx context.Context, c client.Client, application *oldapplicationapiv1alpha1.Application) (*[]oldapplicationapiv1alpha1.Component, error)
	GetAllComponentsInNamespace(ctx context.Context, c client.Client, namespace string) (*[]oldapplicationapiv1alpha1.Component, error)
	GetApplicationFromSnapshot(ctx context.Context, c client.Client, snapshot *oldapplicationapiv1alpha1.Snapshot) (*oldapplicationapiv1alpha1.Application, error)
	GetComponentGroupFromSnapshot(ctx context.Context, c client.Client, snapshot *oldapplicationapiv1alpha1.Snapshot) (*konfluxv1beta2.ComponentGroup, error)
	GetComponentFromSnapshot(ctx context.Context, c client.Client, snapshot *oldapplicationapiv1alpha1.Snapshot) (*oldapplicationapiv1alpha1.Component, error)
	GetComponentFromPipelineRun(ctx context.Context, c client.Client, pipelineRun *tektonv1.PipelineRun) (*oldapplicationapiv1alpha1.Component, error)
	GetApplicationFromPipelineRun(ctx context.Context, c client.Client, pipelineRun *tektonv1.PipelineRun) (*oldapplicationapiv1alpha1.Application, error)
	GetApplicationFromComponent(ctx context.Context, c client.Client, component *oldapplicationapiv1alpha1.Component) (*oldapplicationapiv1alpha1.Application, error)
	GetComponentGroupsForComponentVersion(ctx context.Context, c client.Client, componentName, namespace, version string) (*[]konfluxv1beta2.ComponentGroup, error)
	GetSnapshotFromPipelineRun(ctx context.Context, c client.Client, pipelineRun *tektonv1.PipelineRun) (*oldapplicationapiv1alpha1.Snapshot, error)
	GetAllIntegrationTestScenariosForApplication(ctx context.Context, c client.Client, application *oldapplicationapiv1alpha1.Application) (*[]integrationv1beta2.IntegrationTestScenario, error)
	GetAllIntegrationTestScenariosForComponentGroup(ctx context.Context, c client.Client, componentGroup *konfluxv1beta2.ComponentGroup) (*[]integrationv1beta2.IntegrationTestScenario, error)
	GetAllIntegrationTestScenariosForComponentGroups(ctx context.Context, c client.Client, componentGroups *[]konfluxv1beta2.ComponentGroup) (*[]integrationv1beta2.IntegrationTestScenario, error)
	GetRequiredIntegrationTestScenariosForSnapshotApplication(ctx context.Context, c client.Client, application *oldapplicationapiv1alpha1.Application, snapshot *oldapplicationapiv1alpha1.Snapshot) (*[]integrationv1beta2.IntegrationTestScenario, error)
	GetRequiredIntegrationTestScenariosForSnapshot(ctx context.Context, c client.Client, componentGroup *konfluxv1beta2.ComponentGroup, snapshot *oldapplicationapiv1alpha1.Snapshot) (*[]integrationv1beta2.IntegrationTestScenario, error)
	GetAllIntegrationTestScenariosForSnapshotApplication(ctx context.Context, c client.Client, application *oldapplicationapiv1alpha1.Application, snapshot *oldapplicationapiv1alpha1.Snapshot) (*[]integrationv1beta2.IntegrationTestScenario, error)
	GetAllIntegrationTestScenariosForSnapshot(ctx context.Context, c client.Client, componentGroup *konfluxv1beta2.ComponentGroup, snapshot *oldapplicationapiv1alpha1.Snapshot) (*[]integrationv1beta2.IntegrationTestScenario, error)
	GetAllPipelineRunsForSnapshotAndScenario(ctx context.Context, c client.Client, snapshot *oldapplicationapiv1alpha1.Snapshot, integrationTestScenario *integrationv1beta2.IntegrationTestScenario) (*[]tektonv1.PipelineRun, error)
	GetAllSnapshots(ctx context.Context, c client.Client, application *oldapplicationapiv1alpha1.Application) (*[]oldapplicationapiv1alpha1.Snapshot, error)
	GetAutoReleasePlansForApplication(ctx context.Context, c client.Client, application *oldapplicationapiv1alpha1.Application, snapshot *oldapplicationapiv1alpha1.Snapshot, shouldRelease bool) (*[]releasev1alpha1.ReleasePlan, error)
	GetAutoReleasePlansForComponentGroup(ctx context.Context, c client.Client, componentGroup *konfluxv1beta2.ComponentGroup, snapshot *oldapplicationapiv1alpha1.Snapshot, shouldRelease bool) (*[]releasev1alpha1.ReleasePlan, error)
	GetScenario(ctx context.Context, c client.Client, name, namespace string) (*integrationv1beta2.IntegrationTestScenario, error)
	GetComponentGroup(ctx context.Context, c client.Client, name, namespace string) (*konfluxv1beta2.ComponentGroup, error)
	GetAllSnapshotsForBuildPipelineRunApplication(ctx context.Context, c client.Client, pipelineRun *tektonv1.PipelineRun) (*[]oldapplicationapiv1alpha1.Snapshot, error)
	GetAllSnapshotsForBuildPipelineRun(ctx context.Context, c client.Client, pipelineRun *tektonv1.PipelineRun, componentGroupNames []string) (*map[string][]oldapplicationapiv1alpha1.Snapshot, error)
	GetAllSnapshotsForPR(ctx context.Context, c client.Client, object metav1.ObjectMeta, componentName, pullRequest string) (*[]oldapplicationapiv1alpha1.Snapshot, error)
	GetAllPullSnapshotsForPR(ctx context.Context, c client.Client, object metav1.ObjectMeta, componentName, pullRequest string) (*[]oldapplicationapiv1alpha1.Snapshot, error)
	GetAllTaskRunsWithMatchingPipelineRunLabel(ctx context.Context, c client.Client, pipelineRun *tektonv1.PipelineRun) (*[]tektonv1.TaskRun, error)
	GetTaskRun(ctx context.Context, c client.Reader, name, namespace string) (*tektonv1.TaskRun, error)
	GetTaskRunsReferencedByPipelineRun(ctx context.Context, c client.Client, pipelineRun *tektonv1.PipelineRun) (map[string]*tektonv1.TaskRun, []string, error)
	GetPipelineRun(ctx context.Context, c client.Client, name, namespace string) (*tektonv1.PipelineRun, error)
	GetComponent(ctx context.Context, c client.Client, name, namespace string) (*oldapplicationapiv1alpha1.Component, error)
	GetAppstudioComponent(ctx context.Context, c client.Client, name, namespace string) (*oldapplicationapiv1alpha1.Component, error)
	GetMatchingComponentSnapshotsForPRGroupHash(ctx context.Context, c client.Client, nameSpace, prGroupHash, ownerName string, ownerLabel string) (*[]oldapplicationapiv1alpha1.Snapshot, error)
	GetPipelineRunsWithPRGroupHash(ctx context.Context, c client.Client, namespace, prGroupHash string) (*[]tektonv1.PipelineRun, error)
	GetPipelineRunsWithPRGroupHashForApplication(ctx context.Context, c client.Client, namespace, prGroupHash, applicationName string) (*[]tektonv1.PipelineRun, error)
	GetMatchingComponentSnapshotsForComponentAndPRGroupHash(ctx context.Context, c client.Client, snapshot, componentName, componentVersion, prGroupHash, ownerName string, ownerLabel string) (*[]oldapplicationapiv1alpha1.Snapshot, error)
	GetAllIntegrationPipelineRunsForSnapshot(ctx context.Context, adapterClient client.Client, snapshot *oldapplicationapiv1alpha1.Snapshot) ([]tektonv1.PipelineRun, error)
	GetComponentsFromSnapshotForPRGroup(ctx context.Context, c client.Client, namespace, prGroupHash, ownerName string, ownerLabel string) ([]Tuple, error)
	GetMatchingGroupSnapshotsForPRGroupHash(ctx context.Context, c client.Client, namespace, prGroupHash, ownerName string, ownerLabel string) (*[]oldapplicationapiv1alpha1.Snapshot, error)
	GetResolutionRequest(ctx context.Context, c client.Client, namespace, name string) (resolutionv1beta1.ResolutionRequest, error)
	GetPRComponentSnapshotsForComponentApplication(ctx context.Context, c client.Client, namespace, applicationName, componentName, prNumber string) (*[]oldapplicationapiv1alpha1.Snapshot, error)
	GetPRComponentSnapshotsForComponent(ctx context.Context, c client.Client, componentGroupNames []string, namespace, componentName, prNumber string) (*[]oldapplicationapiv1alpha1.Snapshot, error)
	GetPushComponentSnapshotsForComponent(ctx context.Context, c client.Client, snapshot *oldapplicationapiv1alpha1.Snapshot) (*[]oldapplicationapiv1alpha1.Snapshot, error)
	GetComponentGroupsContainingComponentGroup(ctx context.Context, c client.Client, childComponentGroup *konfluxv1beta2.ComponentGroup) ([]konfluxv1beta2.ComponentGroup, error)
	GetAllComponentGroupsInNamespace(ctx context.Context, c client.Client, namespace string) ([]konfluxv1beta2.ComponentGroup, error)
	GetNestedComponentGroupsForComponentGroup(ctx context.Context, c client.Client, componentGroup *konfluxv1beta2.ComponentGroup) ([]konfluxv1beta2.ComponentGroup, error)
	GetNudgeConfigForNamespace(ctx context.Context, c client.Client, namespace string) (*konfluxv1beta2.NudgeConfig, error)
	GetSecret(ctx context.Context, c client.Client, name, namespace string) (*corev1.Secret, error)
	GetServiceAccount(ctx context.Context, c client.Client, name, namespace string) (*corev1.ServiceAccount, error)
	GetAllRepositoriesInNamespace(ctx context.Context, c client.Client, namespace string) (*[]pacv1alpha1.Repository, error)
	GetImageRepositoriesForComponent(ctx context.Context, c client.Client, componentName, namespace string) (*[]imagerepositoryv1alpha1.ImageRepository, error)

	// objectLoader prevents implementations outside this package.
	objectLoader()
}

type loader struct {
	// apiReader reads TaskRuns that are missing from the informer cache directly
	// from the API server. A nil reader uses the client passed to the method.
	apiReader client.Reader
}

type Tuple struct {
	ComponentName    string `json:"componentName"`
	ComponentVersion string `json:"componentVersion"`
}

func (l *loader) objectLoader() {}

func NewLoader() ObjectLoader {
	return NewLoaderWithAPIReader(nil)
}

// NewLoaderWithAPIReader returns a loader that reads TaskRuns missing from the
// informer cache directly from apiReader. A nil apiReader uses the client passed
// to GetTaskRunsReferencedByPipelineRun.
func NewLoaderWithAPIReader(apiReader client.Reader) ObjectLoader {
	return &loader{apiReader: apiReader}
}

// GetReleasesWithSnapshot returns all Releases associated with the given snapshot.
// In the case the List operation fails, an error will be returned.
func (l *loader) GetReleasesWithSnapshot(ctx context.Context, c client.Client, snapshot *oldapplicationapiv1alpha1.Snapshot) (*[]releasev1alpha1.Release, error) {
	releases := &releasev1alpha1.ReleaseList{}
	opts := []client.ListOption{
		client.InNamespace(snapshot.Namespace),
		client.MatchingFields{"spec.snapshot": snapshot.Name},
	}

	err := c.List(ctx, releases, opts...)
	if err != nil {
		return nil, err
	}

	return &releases.Items, nil
}

// GetReleasePlanAdmissions returns all ReleasePlanAdmissions in the cluster.
// Nudging needs the release repositories defined by ReleasePlanAdmissions across namespaces,
// because they live in the release-service namespace while their spec.origin points at the tenant.
// In the case the List operation fails, an error will be returned.
func (l *loader) GetReleasePlanAdmissions(ctx context.Context, c client.Client) (*[]releasev1alpha1.ReleasePlanAdmission, error) {
	releasePlanAdmissions := &releasev1alpha1.ReleasePlanAdmissionList{}

	err := c.List(ctx, releasePlanAdmissions)
	if err != nil {
		return nil, err
	}

	return &releasePlanAdmissions.Items, nil
}

// GetAllApplicationComponents loads from the cluster all Components associated with the given Application.
// If the Application doesn't have any Components or this is not found in the cluster, an error will be returned.
func (l *loader) GetAllApplicationComponents(ctx context.Context, c client.Client, application *oldapplicationapiv1alpha1.Application) (*[]oldapplicationapiv1alpha1.Component, error) {
	applicationComponents := &oldapplicationapiv1alpha1.ComponentList{}
	opts := []client.ListOption{
		client.InNamespace(application.Namespace),
		client.MatchingFields{"spec.application": application.Name},
	}

	err := c.List(ctx, applicationComponents, opts...)
	if err != nil {
		return nil, err
	}

	return &applicationComponents.Items, nil
}

// GetAllComponentsInNamespace loads from the cluster all Components located in the given namespace.
// TODO: remove old style component get and change return type when we deprecate old apiGroup
func (l *loader) GetAllComponentsInNamespace(ctx context.Context, c client.Client, namespace string) (*[]oldapplicationapiv1alpha1.Component, error) {
	logger := logf.FromContext(ctx)
	// Get old style components
	namespaceAppstudioComponents := &oldapplicationapiv1alpha1.ComponentList{}
	opts := []client.ListOption{
		client.InNamespace(namespace),
	}
	err := c.List(ctx, namespaceAppstudioComponents, opts...)
	if err != nil {
		return nil, err
	}

	// Get new style components
	namespaceKonfluxComponents := &applicationapiv1alpha1.ComponentList{}
	opts = []client.ListOption{
		client.InNamespace(namespace),
	}
	err = c.List(ctx, namespaceKonfluxComponents, opts...)
	if err != nil {
		return nil, err
	}

	// Deduplicate with dict
	components := make(map[string]oldapplicationapiv1alpha1.Component)
	for _, comp := range namespaceAppstudioComponents.Items {
		key := fmt.Sprintf("%s/%s", comp.Namespace, comp.Name)
		components[key] = comp
	}
	for _, comp := range namespaceKonfluxComponents.Items {
		key := fmt.Sprintf("%s/%s", comp.Namespace, comp.Name)
		if _, ok := components[key]; ok {
			logger.Info("Component exists in both appstudio.redhat.com and konflux-ci.dev apiGroups. Defaulting to konflux-ci.dev", "namespace", comp.Namespace, "component", comp.Name)
		}
		components[key] = conversion.ConvertNewToOld(comp)
	}

	result := make([]oldapplicationapiv1alpha1.Component, 0, len(components))
	for _, comp := range components {
		result = append(result, comp)
	}
	return &result, nil
}

// GetApplicationFromSnapshot loads from the cluster the Application referenced in the given Snapshot.
// If the Snapshot doesn't specify an Component or this is not found in the cluster, an error will be returned.
// TODO: delete when we get rid of application model
func (l *loader) GetApplicationFromSnapshot(ctx context.Context, c client.Client, snapshot *oldapplicationapiv1alpha1.Snapshot) (*oldapplicationapiv1alpha1.Application, error) {
	application := &oldapplicationapiv1alpha1.Application{}
	return application, toolkit.GetObject(snapshot.Spec.Application, snapshot.Namespace, c, ctx, application)
}

// GetComponentFromSnapshot loads from the cluster the Component referenced in the given Snapshot.
// If the Snapshot doesn't specify an Application or this is not found in the cluster, an error will be returned.
func (l *loader) GetComponentFromSnapshot(ctx context.Context, c client.Client, snapshot *oldapplicationapiv1alpha1.Snapshot) (*oldapplicationapiv1alpha1.Component, error) {
	if componentLabel, ok := gitops.LabelValue(snapshot, gitops.SnapshotComponentLabel); ok {
		return l.getComponentWithFallback(ctx, c, componentLabel, snapshot.Namespace)
	} else {
		groupResource := schema.GroupResource{Group: "", Resource: ""}
		return nil, k8serrors.NewNotFound(groupResource, fmt.Sprintf("Label '%s'", gitops.SnapshotComponentLabel))
	}
}

// GetComponentFromPipelineRun loads from the cluster the Component referenced in the given PipelineRun. If the PipelineRun doesn't
// specify a Component or this is not found in the cluster, an error will be returned.
func (l *loader) GetComponentFromPipelineRun(ctx context.Context, c client.Client, pipelineRun *tektonv1.PipelineRun) (*oldapplicationapiv1alpha1.Component, error) {
	// Check for annotation
	// If it has appstudio.openshift.io/component -> get old style Component (we're dealing with Application model)
	// If it has build.konflux-ci.dev/component -> get new style Component (we're dealing with ComponentGroup model)
	componentName, found := keys.GetLabel(pipelineRun, keys.BuildComponent())
	if !found {
		return nil, nil
	}
	if !keys.HasNewLabel(pipelineRun, keys.BuildComponent()) {
		appstudioComponent := &oldapplicationapiv1alpha1.Component{}
		appstudioErr := toolkit.GetObject(componentName, pipelineRun.Namespace, c, ctx, appstudioComponent)
		return appstudioComponent, appstudioErr
	} else {
		konfluxComponent := &applicationapiv1alpha1.Component{}
		konfluxErr := toolkit.GetObject(componentName, pipelineRun.Namespace, c, ctx, konfluxComponent)
		if konfluxErr != nil {
			return nil, konfluxErr
		}
		converted := conversion.ConvertNewToOld(*konfluxComponent)
		return &converted, nil

	}
}

// GetApplicationFromPipelineRun loads from the cluster the Application referenced in the given PipelineRun. If the PipelineRun doesn't
// specify an Application or this is not found in the cluster, an error will be returned.
func (l *loader) GetApplicationFromPipelineRun(ctx context.Context, c client.Client, pipelineRun *tektonv1.PipelineRun) (*oldapplicationapiv1alpha1.Application, error) {
	if applicationName, found := pipelineRun.Labels[tektonconsts.PipelineRunApplicationLabel]; found {
		application := &oldapplicationapiv1alpha1.Application{}
		err := c.Get(ctx, types.NamespacedName{
			Namespace: pipelineRun.Namespace,
			Name:      applicationName,
		}, application)

		if err != nil {
			return nil, err
		}

		return application, nil
	}

	return nil, nil
}

// GetApplicationFromComponent loads from the cluster the Application referenced in the given Component. If the Component doesn't
// specify an Application or this is not found in the cluster, an error will be returned.
func (l *loader) GetApplicationFromComponent(ctx context.Context, c client.Client, component *oldapplicationapiv1alpha1.Component) (*oldapplicationapiv1alpha1.Application, error) {
	application := &oldapplicationapiv1alpha1.Application{}
	err := c.Get(ctx, types.NamespacedName{
		Namespace: component.Namespace,
		Name:      component.Spec.Application,
	}, application)

	if err != nil {
		return nil, err
	}

	return application, nil
}

// GetComponentGroupsForComponentVersion loads from the cluster a list of ComponentGroups that use the given ComponentVerison. If
// the Component does not belong to any ComponentGroups then an empty list will be returned
func (l *loader) GetComponentGroupsForComponentVersion(ctx context.Context, c client.Client, componentName, namespace, version string) (*[]konfluxv1beta2.ComponentGroup, error) {
	// Kubernetes FieldSelector cannot filter by "spec.components contains item where name=X and componentBranch.name=Y"
	// (only top-level or CRD selectableFields are supported, not array containment). List all in namespace and filter in Go.
	componentGroups, err := l.GetAllComponentGroupsInNamespace(ctx, c, namespace)
	if err != nil {
		return nil, err
	}

	// Fields inside of arrays are not selectable, so we need to filter in code. This means we will be querying etcd for large
	// amounts of data every time a build pipeline completes.  If this becomes a performance issue we can implement an annotation
	// that contains a list of all components in the ComponentGroup. Then we just have to filter the (smaller) list of
	// ComponentGroups for matching versions.
	var result []konfluxv1beta2.ComponentGroup
	for i := range componentGroups {
		cg := componentGroups[i]
		for j := range cg.Spec.Components {
			ref := &cg.Spec.Components[j]
			if strings.EqualFold(ref.Kind, "componentgroup") {
				continue
			}
			if ref.Name == componentName && ref.ComponentVersion.Name == version {
				result = append(result, cg)
				break
			}
		}
	}
	return &result, nil
}

// GetSnapshotFromPipelineRun loads from the cluster the Snapshot referenced in the given PipelineRun.
// If the PipelineRun doesn't specify an Snapshot or this is not found in the cluster, an error will be returned.
func (l *loader) GetSnapshotFromPipelineRun(ctx context.Context, c client.Client, pipelineRun *tektonv1.PipelineRun) (*oldapplicationapiv1alpha1.Snapshot, error) {
	if snapshotName, found := gitops.LabelValue(pipelineRun, tektonconsts.SnapshotNameLabel); found {
		return getSnapshotWithFallback(ctx, c, snapshotName, pipelineRun.Namespace)
	}

	return nil, fmt.Errorf("the pipeline has no snapshot associated with it")
}

// getSnapshotWithFallback attempts to Get a Snapshot by name and namespace. It tries the
// konflux-ci.dev apiGroup first, then falls back to the appstudio.redhat.com version if the
// konflux one is not found. konflux-ci.dev Snapshots are converted to the canonical type and
// tagged (via TypeMeta) so later writes route back to the correct kind.
// TODO: remove when we remove support for the old apiGroup
func getSnapshotWithFallback(ctx context.Context, c client.Client, name, namespace string) (*oldapplicationapiv1alpha1.Snapshot, error) {
	return gitops.GetSnapshotWithFallback(ctx, c, name, namespace)
}

// listKonfluxSnapshotsEither lists konflux-ci.dev Snapshots matching reqs (using the dual label
// style of keys.ListEither) and converts them to the canonical appstudio.redhat.com type.
// TODO: remove when we remove support for the old apiGroup
func listKonfluxSnapshotsEither(ctx context.Context, c client.Client, namespace string, reqs []keys.Requirement, extra ...client.ListOption) ([]oldapplicationapiv1alpha1.Snapshot, error) {
	konfluxSnapshots := &applicationapiv1alpha1.SnapshotList{}
	if err := keys.ListEither(ctx, c, konfluxSnapshots, namespace, reqs, extra...); err != nil {
		return nil, err
	}
	return conversion.ConvertSnapshotListNewToOld(konfluxSnapshots.Items), nil
}

// mergeSnapshotsPreferKonflux merges appstudio.redhat.com and konflux-ci.dev Snapshots, deduping
// by namespace/name. When the same namespace/name exists in both apiGroups the konflux-ci.dev one
// wins (and a message is logged), mirroring the existing Component behavior.
// TODO: remove when we remove support for the old apiGroup
func mergeSnapshotsPreferKonflux(ctx context.Context, appstudio, konflux []oldapplicationapiv1alpha1.Snapshot) []oldapplicationapiv1alpha1.Snapshot {
	logger := logf.FromContext(ctx)
	index := make(map[string]int, len(appstudio)+len(konflux))
	merged := make([]oldapplicationapiv1alpha1.Snapshot, 0, len(appstudio)+len(konflux))
	for _, s := range appstudio {
		key := s.Namespace + "/" + s.Name
		index[key] = len(merged)
		merged = append(merged, s)
	}
	for _, s := range konflux {
		key := s.Namespace + "/" + s.Name
		if i, ok := index[key]; ok {
			logger.Info("Snapshot exists in both appstudio.redhat.com and konflux-ci.dev apiGroups. Defaulting to konflux-ci.dev", "namespace", s.Namespace, "snapshot", s.Name)
			merged[i] = s
			continue
		}
		index[key] = len(merged)
		merged = append(merged, s)
	}
	return merged
}

// GetAllIntegrationTestScenariosForApplication returns all IntegrationTestScenarios used by the application being processed.
func (l *loader) GetAllIntegrationTestScenariosForApplication(ctx context.Context, c client.Client, application *oldapplicationapiv1alpha1.Application) (*[]integrationv1beta2.IntegrationTestScenario, error) {
	scenarios, err := l.listScenariosByField(ctx, c, application.Namespace, "spec.application", application.Name)
	if err != nil {
		return nil, err
	}
	return &scenarios, nil
}

// GetAllIntegrationTestScenariosForComponentGroup returns all IntegrationTestScenarios used by a single ComponentGroup
func (l *loader) GetAllIntegrationTestScenariosForComponentGroup(ctx context.Context, c client.Client, componentGroup *konfluxv1beta2.ComponentGroup) (*[]integrationv1beta2.IntegrationTestScenario, error) {
	scenarios, err := l.listScenariosByField(ctx, c, componentGroup.Namespace, "spec.componentGroup", componentGroup.Name)
	if err != nil {
		return nil, err
	}
	return &scenarios, nil
}

// GetAllIntegrationTestScenariosForComponentGroup returns all IntegrationTestScenarios used by all ComponentGroups in the list. No deduplication is required since an ITS can only belong to one ComponentGroup
func (l *loader) GetAllIntegrationTestScenariosForComponentGroups(ctx context.Context, c client.Client, componentGroups *[]konfluxv1beta2.ComponentGroup) (*[]integrationv1beta2.IntegrationTestScenario, error) {
	scenarios := []integrationv1beta2.IntegrationTestScenario{}
	for _, componentGroup := range *componentGroups {
		items, err := l.GetAllIntegrationTestScenariosForComponentGroup(ctx, c, &componentGroup)
		if err != nil {
			return nil, err
		}

		scenarios = append(scenarios, *items...)
	}

	return &scenarios, nil
}

// GetRequiredIntegrationTestScenariosForSnapshotApplication returns the IntegrationTestScenarios used by the Application and snapshot being processed (legacy Application model).
// An IntegrationTestScenario will only be returned if it has the test.appstudio.openshift.io/optional
// label not set to true or if it is missing the label entirely, and have the correct context for the defined snapshot.
// TODO: delete when we remove old application-specific code
func (l *loader) GetRequiredIntegrationTestScenariosForSnapshotApplication(ctx context.Context, c client.Client, application *oldapplicationapiv1alpha1.Application, snapshot *oldapplicationapiv1alpha1.Snapshot) (*[]integrationv1beta2.IntegrationTestScenario, error) {
	scenarios, err := l.listScenariosByField(ctx, c, application.Namespace, "spec.application", application.Name)
	if err != nil {
		return nil, err
	}

	requiredScenarios := filterRequiredIntegrationTestScenarios(scenarios)
	integrationTestScenarios := gitops.FilterIntegrationTestScenariosWithContext(&requiredScenarios, snapshot)
	return integrationTestScenarios, nil
}

// GetComponentGroupFromSnapshot loads from the cluster the ComponentGroup referenced in the given Snapshot.
// If the Snapshot doesn't specify a ComponentGroup or it is not found in the cluster, an error will be returned.
func (l *loader) GetComponentGroupFromSnapshot(ctx context.Context, c client.Client, snapshot *oldapplicationapiv1alpha1.Snapshot) (*konfluxv1beta2.ComponentGroup, error) {
	componentGroup := &konfluxv1beta2.ComponentGroup{}
	return componentGroup, toolkit.GetObject(snapshot.Spec.ComponentGroup, snapshot.Namespace, c, ctx, componentGroup)
}

// GetRequiredIntegrationTestScenariosForSnapshot returns the IntegrationTestScenarios used by the ComponentGroup and snapshot being processed.
// An IntegrationTestScenario will only be returned if it has the test.appstudio.openshift.io/optional
// label not set to true or if it is missing the label entirely, and has the correct context for the defined snapshot.
func (l *loader) GetRequiredIntegrationTestScenariosForSnapshot(ctx context.Context, c client.Client, componentGroup *konfluxv1beta2.ComponentGroup, snapshot *oldapplicationapiv1alpha1.Snapshot) (*[]integrationv1beta2.IntegrationTestScenario, error) {
	scenarios, err := l.listScenariosByField(ctx, c, componentGroup.Namespace, "spec.componentGroup", componentGroup.Name)
	if err != nil {
		return nil, err
	}

	requiredScenarios := filterRequiredIntegrationTestScenarios(scenarios)
	integrationTestScenarios := gitops.FilterIntegrationTestScenariosWithContext(&requiredScenarios, snapshot)
	return integrationTestScenarios, nil
}

// GetAllIntegrationTestScenariosForSnapshotApplication returns the IntegrationTestScenarios used by the application and snapshot being processed.
// All the IntegrationTestScenarios will be returned regardless of whether it has the test.appstudio.openshift.io/optional
// label not set to true or if it is missing the label entirely, but they will have the correct context for the defined snapshot.
// TODO: delete when we remove old application-specific code
func (l *loader) GetAllIntegrationTestScenariosForSnapshotApplication(ctx context.Context, c client.Client, application *oldapplicationapiv1alpha1.Application, snapshot *oldapplicationapiv1alpha1.Snapshot) (*[]integrationv1beta2.IntegrationTestScenario, error) {
	integrationList, err := l.GetAllIntegrationTestScenariosForApplication(ctx, c, application)
	if err != nil {
		return nil, err
	}

	integrationTestScenarios := gitops.FilterIntegrationTestScenariosWithContext(integrationList, snapshot)
	return integrationTestScenarios, nil
}

// GetAllIntegrationTestScenariosForSnapshot returns the IntegrationTestScenarios used by the application and snapshot being processed.
// All the IntegrationTestScenarios will be returned regardless of whether it has the test.appstudio.openshift.io/optional
// label not set to true or if it is missing the label entirely, but they will have the correct context for the defined snapshot.
func (l *loader) GetAllIntegrationTestScenariosForSnapshot(ctx context.Context, c client.Client, componentGroup *konfluxv1beta2.ComponentGroup, snapshot *oldapplicationapiv1alpha1.Snapshot) (*[]integrationv1beta2.IntegrationTestScenario, error) {
	integrationList, err := l.GetAllIntegrationTestScenariosForComponentGroup(ctx, c, componentGroup)
	if err != nil {
		return nil, err
	}

	integrationTestScenarios := gitops.FilterIntegrationTestScenariosWithContext(integrationList, snapshot)
	return integrationTestScenarios, nil
}

// GetAllPipelineRunsForSnapshotAndScenario returns all Integration PipelineRun for the
// associated Snapshot and IntegrationTestScenario. In the case the List operation fails,
// an error will be returned.
func (l *loader) GetAllPipelineRunsForSnapshotAndScenario(ctx context.Context, adapterClient client.Client, snapshot *oldapplicationapiv1alpha1.Snapshot, integrationTestScenario *integrationv1beta2.IntegrationTestScenario) (*[]tektonv1.PipelineRun, error) {
	integrationPipelineRuns := &tektonv1.PipelineRunList{}
	err := keys.ListEither(ctx, adapterClient, integrationPipelineRuns, snapshot.Namespace, []keys.Requirement{
		{Pair: keys.PipelineType(), Operator: selection.In, Values: []string{"test"}},
		{Pair: keys.SnapshotName(), Operator: selection.In, Values: []string{snapshot.Name}},
		{Pair: keys.Test("scenario"), Operator: selection.In, Values: []string{integrationTestScenario.Name}},
	})
	if err != nil {
		return nil, err
	}
	return &integrationPipelineRuns.Items, nil
}

// GetAllSnapshots returns all Snapshots in the Application's namespace nil if it's not found.
// In the case the List operation fails, an error will be returned.
func (l *loader) GetAllSnapshots(ctx context.Context, c client.Client, application *oldapplicationapiv1alpha1.Application) (*[]oldapplicationapiv1alpha1.Snapshot, error) {
	snapshots := &oldapplicationapiv1alpha1.SnapshotList{}
	opts := []client.ListOption{
		client.InNamespace(application.Namespace),
		client.MatchingFields{"spec.application": application.Name},
	}

	err := c.List(ctx, snapshots, opts...)
	if err != nil {
		return nil, err
	}

	// Also list konflux-ci.dev Snapshots and merge (prefer konflux on collision).
	// TODO: remove when we remove support for the old apiGroup
	konfluxSnapshots := &applicationapiv1alpha1.SnapshotList{}
	if err := c.List(ctx, konfluxSnapshots, opts...); err != nil {
		return nil, err
	}
	merged := mergeSnapshotsPreferKonflux(ctx, snapshots.Items, conversion.ConvertSnapshotListNewToOld(konfluxSnapshots.Items))
	return &merged, nil
}

// GetAutoReleasePlansForApplication returns the ReleasePlans used by the application being processed. If matching
// ReleasePlans are not found, an error will be returned. A ReleasePlan will only be returned if it has the
// release.appstudio.openshift.io/auto-release or release.konflux-ci.dev/auto-release label set to true, or if it is missing the label entirely.
// TODO: delete function when we remove support for old application model
func (l *loader) GetAutoReleasePlansForApplication(ctx context.Context, c client.Client, application *oldapplicationapiv1alpha1.Application, snapshot *oldapplicationapiv1alpha1.Snapshot, shouldRelease bool) (*[]releasev1alpha1.ReleasePlan, error) {
	allReleasePlans := &releasev1alpha1.ReleasePlanList{}
	filteredReleasePlans := &releasev1alpha1.ReleasePlanList{}

	opts := &client.ListOptions{
		Namespace:     application.Namespace,
		FieldSelector: fields.OneTermEqualSelector("spec.application", application.Name),
	}

	err := c.List(ctx, allReleasePlans, opts)
	if err != nil {
		return nil, err
	}

	for _, rp := range allReleasePlans.Items {
		annotationValue, _ := keys.GetAnnotation(&rp, keys.AutoRelease()) // label and annotation have same value
		if annotationValue != "" {
			// If the annotation exists we evaluate the CEL expression and include the plan when it allows release
			canRelease, err := gitops.EvaluateSnapshotAutoReleaseAnnotation(annotationValue, snapshot, shouldRelease)
			if err != nil {
				return nil, fmt.Errorf("failed to evaluate auto-release CEL expression for ReleasePlan %s: %w", rp.Name, err)
			}
			if canRelease {
				filteredReleasePlans.Items = append(filteredReleasePlans.Items, rp)
			}
		} else if labelValue, found := keys.GetLabel(&rp, keys.AutoRelease()); !found || labelValue != "false" {
			// Label-based plan: apply default SHOULD_RELEASE gating
			if shouldRelease {
				filteredReleasePlans.Items = append(filteredReleasePlans.Items, rp)
			}
		}
	}

	return &filteredReleasePlans.Items, nil
}

// GetAutoReleasePlansForComponentGroup returns the ReleasePlans used by the component group being processed. If matching
// ReleasePlans are not found, an error will be returned. A ReleasePlan will only be returned if it has the
// release.appstudio.openshift.io/auto-release or release.konflux-ci.dev/auto-release label set to true, or if it is missing the label entirely.
func (l *loader) GetAutoReleasePlansForComponentGroup(ctx context.Context, c client.Client, componentGroup *konfluxv1beta2.ComponentGroup, snapshot *oldapplicationapiv1alpha1.Snapshot, shouldRelease bool) (*[]releasev1alpha1.ReleasePlan, error) {
	allReleasePlans := &releasev1alpha1.ReleasePlanList{}
	filteredReleasePlans := &releasev1alpha1.ReleasePlanList{}

	opts := &client.ListOptions{
		Namespace:     componentGroup.Namespace,
		FieldSelector: fields.OneTermEqualSelector("spec.componentGroup", componentGroup.Name),
	}

	err := c.List(ctx, allReleasePlans, opts)
	if err != nil {
		return nil, err
	}

	for _, rp := range allReleasePlans.Items {
		annotationValue, _ := keys.GetAnnotation(&rp, keys.AutoRelease()) // label and annotation have same value
		if annotationValue != "" {
			// If the annotation exists we evaluate the CEL expression and include the plan when it allows release
			canRelease, err := gitops.EvaluateSnapshotAutoReleaseAnnotation(annotationValue, snapshot, shouldRelease)
			if err != nil {
				return nil, fmt.Errorf("failed to evaluate auto-release CEL expression for ReleasePlan %s: %w", rp.Name, err)
			}
			if canRelease {
				filteredReleasePlans.Items = append(filteredReleasePlans.Items, rp)
			}
		} else if labelValue, found := keys.GetLabel(&rp, keys.AutoRelease()); !found || labelValue != "false" {
			// Label-based plan: apply default SHOULD_RELEASE gating
			if shouldRelease {
				filteredReleasePlans.Items = append(filteredReleasePlans.Items, rp)
			}
		}
	}

	return &filteredReleasePlans.Items, nil
}

// GetScenario returns the IntegrationTestScenario requested by name and namespace.
// PipelineRuns and Snapshots store the scenario name without an apiGroup, so this
// tries konflux-ci.dev first and falls back to appstudio.redhat.com. When both
// names exist in one namespace, the konflux-ci.dev object is returned.
// The appstudio GET also detects that pair. Its failure does not discard a
// konflux-ci.dev scenario that was already fetched.
// The returned value uses the appstudio Go type so existing callers keep working.
// TypeMeta keeps the source apiGroup, so StyleOf still treats a konflux-ci.dev
// scenario as the new metadata style. Callers must not client.Update that
// object: the scheme maps this Go type to appstudio.redhat.com.
func (l *loader) GetScenario(ctx context.Context, c client.Client, name, namespace string) (*integrationv1beta2.IntegrationTestScenario, error) {
	logger := logf.FromContext(ctx)

	konfluxScenario := &konfluxv1beta2.IntegrationTestScenario{}
	konfluxErr := toolkit.GetObject(name, namespace, c, ctx, konfluxScenario)
	if konfluxErr != nil && !k8serrors.IsNotFound(konfluxErr) && !k8serrors.IsForbidden(konfluxErr) {
		return nil, konfluxErr
	}
	if k8serrors.IsForbidden(konfluxErr) {
		logger.Info("RBAC does not permit GET on konflux-ci.dev IntegrationTestScenario; falling back to appstudio.redhat.com", "namespace", namespace, "scenario", name)
	}

	appstudioScenario := &integrationv1beta2.IntegrationTestScenario{}
	appstudioErr := toolkit.GetObject(name, namespace, c, ctx, appstudioScenario)
	if konfluxErr == nil {
		if appstudioErr == nil {
			logger.Info("Found IntegrationTestScenario in both konflux-ci.dev and appstudio.redhat.com apiGroups. Defaulting to konflux-ci.dev", "namespace", namespace, "scenario", name)
		}
		projected := projectKonfluxScenario(*konfluxScenario)
		return &projected, nil
	}
	if appstudioErr != nil && !k8serrors.IsNotFound(appstudioErr) {
		return nil, appstudioErr
	}
	if appstudioErr == nil {
		return appstudioScenario, nil
	}
	logger.Info("IntegrationTestScenario does not exist in apiGroup konflux-ci.dev or appstudio.redhat.com", "namespace", namespace, "name", name)
	return nil, k8serrors.NewNotFound(schema.GroupResource{Group: konfluxv1beta2.GroupVersion.Group, Resource: "integrationtestscenarios"}, name)
}

// listScenariosByField lists IntegrationTestScenarios from both apiGroups.
// A name that exists in both groups contributes the konflux-ci.dev object once.
func (l *loader) listScenariosByField(ctx context.Context, c client.Client, namespace, field, value string) ([]integrationv1beta2.IntegrationTestScenario, error) {
	opts := &client.ListOptions{
		Namespace:     namespace,
		FieldSelector: fields.OneTermEqualSelector(field, value),
	}

	appstudioList := &integrationv1beta2.IntegrationTestScenarioList{}
	if err := c.List(ctx, appstudioList, opts); err != nil {
		return nil, err
	}
	konfluxList := &konfluxv1beta2.IntegrationTestScenarioList{}
	if err := c.List(ctx, konfluxList, opts); err != nil {
		return nil, err
	}
	return mergeScenarios(appstudioList.Items, konfluxList.Items), nil
}

// mergeScenarios keeps appstudio order, replaces same-name entries with the
// konflux-ci.dev object, and appends konflux-only names.
func mergeScenarios(appstudio []integrationv1beta2.IntegrationTestScenario, konflux []konfluxv1beta2.IntegrationTestScenario) []integrationv1beta2.IntegrationTestScenario {
	merged := make([]integrationv1beta2.IntegrationTestScenario, 0, len(appstudio)+len(konflux))
	index := make(map[string]int, len(appstudio)+len(konflux))
	for _, scenario := range appstudio {
		index[scenario.Name] = len(merged)
		merged = append(merged, scenario)
	}
	for _, scenario := range konflux {
		projected := projectKonfluxScenario(scenario)
		if i, ok := index[scenario.Name]; ok {
			merged[i] = projected
			continue
		}
		index[scenario.Name] = len(merged)
		merged = append(merged, projected)
	}
	return merged
}

// projectKonfluxScenario copies a konflux-ci.dev scenario into the appstudio Go
// type and preserves the konflux apiGroup on TypeMeta.
func projectKonfluxScenario(in konfluxv1beta2.IntegrationTestScenario) integrationv1beta2.IntegrationTestScenario {
	out := integrationv1beta2.IntegrationTestScenario{
		TypeMeta: metav1.TypeMeta{
			APIVersion: konfluxv1beta2.GroupVersion.String(),
			Kind:       "IntegrationTestScenario",
		},
		ObjectMeta: *in.ObjectMeta.DeepCopy(),
		Spec:       *in.Spec.DeepCopy(),
		Status:     *in.Status.DeepCopy(),
	}
	return out
}

// GetComponentGroup returns ComponentGroup requested by name and namespace
func (l *loader) GetComponentGroup(ctx context.Context, c client.Client, name, namespace string) (*konfluxv1beta2.ComponentGroup, error) {
	componentGroup := &konfluxv1beta2.ComponentGroup{}
	return componentGroup, toolkit.GetObject(name, namespace, c, ctx, componentGroup)
}

// GetAllSnapshotsForBuildPipelineRunApplication returns all Snapshots for the associated build pipelineRun.
// In the case the List operation fails, an error will be returned.
// TODO: remove when we deprecate the old Application model
func (l *loader) GetAllSnapshotsForBuildPipelineRunApplication(ctx context.Context, c client.Client, pipelineRun *tektonv1.PipelineRun) (*[]oldapplicationapiv1alpha1.Snapshot, error) {
	snapshots := &oldapplicationapiv1alpha1.SnapshotList{}
	reqs := []keys.Requirement{
		{Pair: keys.BuildPipelineRunName(), Operator: selection.In, Values: []string{pipelineRun.Name}},
	}
	err := keys.ListEither(ctx, c, snapshots, pipelineRun.Namespace, reqs)
	if err != nil {
		return nil, err
	}
	konflux, err := listKonfluxSnapshotsEither(ctx, c, pipelineRun.Namespace, reqs)
	if err != nil {
		return nil, err
	}
	merged := mergeSnapshotsPreferKonflux(ctx, snapshots.Items, konflux)
	return &merged, nil
}

func (l *loader) GetAllSnapshotsForBuildPipelineRun(ctx context.Context, c client.Client, pipelineRun *tektonv1.PipelineRun, componentGroupNames []string) (*map[string][]oldapplicationapiv1alpha1.Snapshot, error) {
	mappedSnapshots := make(map[string][]oldapplicationapiv1alpha1.Snapshot)
	snapshots := &oldapplicationapiv1alpha1.SnapshotList{}
	reqs := []keys.Requirement{
		{Pair: keys.BuildPipelineRunName(), Operator: selection.In, Values: []string{pipelineRun.Name}},
	}
	err := keys.ListEither(ctx, c, snapshots, pipelineRun.Namespace, reqs)
	if err != nil {
		return nil, err
	}
	konflux, err := listKonfluxSnapshotsEither(ctx, c, pipelineRun.Namespace, reqs)
	if err != nil {
		return nil, err
	}
	allSnapshots := mergeSnapshotsPreferKonflux(ctx, snapshots.Items, konflux)

	// Add all componentGroups to the map. This way if any ComponentGroup does not have an associated
	// snapshot the key will still exist in the map
	for _, componentGroupName := range componentGroupNames {
		mappedSnapshots[componentGroupName] = []oldapplicationapiv1alpha1.Snapshot{}
	}

	for _, snapshot := range allSnapshots {
		componentGroup, ok := keys.GetLabel(&snapshot, keys.ComponentGroupName())
		if !ok {
			// TODO: remove after deprecated application model
			// We need this so that the existence of application-based snapshots on the cluster
			// does not cause this function to return an error
			if _, ok = snapshot.Labels[gitops.ApplicationNameLabel]; ok {
				continue
			}
			return nil, fmt.Errorf("snapshot %s in namespace %s does not contain the ComponentGroupNameLabel", snapshot.Name, snapshot.Namespace)
		}
		mappedSnapshots[componentGroup] = append(mappedSnapshots[componentGroup], snapshot)
	}
	return &mappedSnapshots, nil
}

// GetAllSnapshotsForPR returns all Snapshots for the associated Pull Request.
// In the case the List operation fails, an error will be returned.
// PipelineAsCodePullRequestAnnotation is also a label
func (l *loader) GetAllSnapshotsForPR(ctx context.Context, c client.Client, object metav1.ObjectMeta, componentName, pullRequest string) (*[]oldapplicationapiv1alpha1.Snapshot, error) {
	snapshots := &oldapplicationapiv1alpha1.SnapshotList{}
	reqs := []keys.Requirement{
		{Pair: keys.PAC("pull-request"), Operator: selection.In, Values: []string{pullRequest}},
		{Pair: keys.BuildComponent(), Operator: selection.In, Values: []string{componentName}},
	}
	err := keys.ListEither(ctx, c, snapshots, object.Namespace, reqs)
	if err != nil {
		return nil, err
	}
	konflux, err := listKonfluxSnapshotsEither(ctx, c, object.Namespace, reqs)
	if err != nil {
		return nil, err
	}
	merged := mergeSnapshotsPreferKonflux(ctx, snapshots.Items, konflux)
	return &merged, nil
}

// GetAllPullSnapshotsForPR returns all pull-request workflow Snapshots for the associated Pull Request.
// In the case the List operation fails, an error will be returned.
// PipelineAsCodePullRequestAnnotation is also a label
// Only snapshots with IntegrationWorkflowAnnotation set to "pull-request" are returned,
// so on-push snapshots that carry the same PR label are excluded.
func (l *loader) GetAllPullSnapshotsForPR(ctx context.Context, c client.Client, object metav1.ObjectMeta, componentName, pullRequest string) (*[]oldapplicationapiv1alpha1.Snapshot, error) {
	snapshots := &oldapplicationapiv1alpha1.SnapshotList{}
	reqs := []keys.Requirement{
		{Pair: keys.PAC("pull-request"), Operator: selection.In, Values: []string{pullRequest}},
		{Pair: keys.BuildComponent(), Operator: selection.In, Values: []string{componentName}},
	}
	err := keys.ListEither(ctx, c, snapshots, object.Namespace, reqs)
	if err != nil {
		return nil, err
	}
	konflux, err := listKonfluxSnapshotsEither(ctx, c, object.Namespace, reqs)
	if err != nil {
		return nil, err
	}
	allSnapshots := mergeSnapshotsPreferKonflux(ctx, snapshots.Items, konflux)

	pullSnapshots := make([]oldapplicationapiv1alpha1.Snapshot, 0, len(allSnapshots))
	for _, s := range allSnapshots {
		if workflow, _ := keys.ReadAnnotation(&s, gitops.IntegrationWorkflowAnnotation); workflow == gitops.IntegrationWorkflowPullRequestValue {
			pullSnapshots = append(pullSnapshots, s)
		}
	}
	return &pullSnapshots, nil
}

// GetAllTaskRunsWithMatchingPipelineRunLabel finds all Child TaskRuns
// whose "tekton.dev/pipeline" label points to the given PipelineRun
func (l *loader) GetAllTaskRunsWithMatchingPipelineRunLabel(ctx context.Context, c client.Client, pipelineRun *tektonv1.PipelineRun) (*[]tektonv1.TaskRun, error) {
	taskRuns := &tektonv1.TaskRunList{}
	opts := []client.ListOption{
		client.InNamespace(pipelineRun.Namespace),
		client.MatchingLabels{
			"tekton.dev/pipelineRun": pipelineRun.Name,
		},
	}

	err := c.List(ctx, taskRuns, opts...)
	if err != nil {
		return nil, err
	}

	return &taskRuns.Items, nil
}

// GetTaskRun returns the TaskRun requested by name and namespace.
// c may be the cached client or a direct API reader. Pass the API reader when
// the informer cache may not yet contain the TaskRun.
func (l *loader) GetTaskRun(ctx context.Context, c client.Reader, name, namespace string) (*tektonv1.TaskRun, error) {
	taskRun := &tektonv1.TaskRun{}
	err := c.Get(ctx, types.NamespacedName{Name: name, Namespace: namespace}, taskRun)
	if err != nil {
		return nil, err
	}
	return taskRun, nil
}

// GetTaskRunsReferencedByPipelineRun returns the TaskRuns named by the PipelineRun's
// TaskRun childReferences. Retried TaskRuns that share the PipelineRun label but are
// no longer referenced, and CustomRun childReferences, are ignored.
// c lists TaskRuns from the informer cache. Names missing from that list are read
// with the API reader supplied to NewLoaderWithAPIReader, or with c when that reader
// was not set.
func (l *loader) GetTaskRunsReferencedByPipelineRun(ctx context.Context, c client.Client, pipelineRun *tektonv1.PipelineRun) (map[string]*tektonv1.TaskRun, []string, error) {
	listed, err := l.GetAllTaskRunsWithMatchingPipelineRunLabel(ctx, c, pipelineRun)
	if err != nil {
		return nil, nil, err
	}
	apiReader := readerOr(l.apiReader, c)
	return taskRunsForChildReferences(ctx, pipelineRun, listed, func(name string) (*tektonv1.TaskRun, error) {
		return l.GetTaskRun(ctx, apiReader, name, pipelineRun.Namespace)
	})
}

// readerOr returns preferred when it is set and fallback otherwise.
func readerOr(preferred, fallback client.Reader) client.Reader {
	if preferred != nil {
		return preferred
	}
	return fallback
}

// taskRunsForChildReferences returns the TaskRuns named by pipelineRun's TaskRun
// childReferences. Names found in listed are returned from that slice. getTaskRun
// reads the rest. NotFound names are returned as missing. Any other error from
// getTaskRun is returned immediately.
func taskRunsForChildReferences(
	ctx context.Context,
	pipelineRun *tektonv1.PipelineRun,
	listed *[]tektonv1.TaskRun,
	getTaskRun func(name string) (*tektonv1.TaskRun, error),
) (map[string]*tektonv1.TaskRun, []string, error) {
	expected := helpers.TaskRunChildReferenceNames(pipelineRun)
	byName := make(map[string]*tektonv1.TaskRun, len(*listed))
	for i := range *listed {
		byName[(*listed)[i].Name] = &(*listed)[i]
	}

	resolved := make(map[string]*tektonv1.TaskRun, len(expected))
	missing := make([]string, 0)
	for _, name := range expected {
		if taskRun, ok := byName[name]; ok {
			resolved[name] = taskRun
			continue
		}
		missing = append(missing, name)
	}
	if len(missing) == 0 {
		return resolved, missing, nil
	}

	logf.FromContext(ctx).Info("Some referenced TaskRuns were missing from the cache, reading them from the API server",
		"pipelineRun.Name", pipelineRun.Name, "missingTaskRuns", missing)
	stillMissing := make([]string, 0, len(missing))
	for _, name := range missing {
		taskRun, err := getTaskRun(name)
		if err != nil {
			if k8serrors.IsNotFound(err) {
				stillMissing = append(stillMissing, name)
				continue
			}
			return nil, nil, err
		}
		resolved[name] = taskRun
	}
	return resolved, stillMissing, nil
}

// GetPipelineRun returns Tekton pipelineRun requested by name and namespace
func (l *loader) GetPipelineRun(ctx context.Context, c client.Client, name, namespace string) (*tektonv1.PipelineRun, error) {
	pipelineRun := &tektonv1.PipelineRun{}
	return pipelineRun, toolkit.GetObject(name, namespace, c, ctx, pipelineRun)
}

// GetComponent returns a component requested by name and namespace
func (l *loader) GetComponent(ctx context.Context, c client.Client, name, namespace string) (*oldapplicationapiv1alpha1.Component, error) {
	return l.getComponentWithFallback(ctx, c, name, namespace)
}

// GetAppstudioComponent returns an old-style (appstudio.redhat.com apiGroup) component
// TODO: remove when we remove application-specific code
func (l *loader) GetAppstudioComponent(ctx context.Context, c client.Client, name, namespace string) (*oldapplicationapiv1alpha1.Component, error) {
	component := &oldapplicationapiv1alpha1.Component{}
	return component, toolkit.GetObject(name, namespace, c, ctx, component)
}

// getComponentWithFallback is a helper function that attempts to get a component via name and namespace. It tries to get the konflux-ci.dev
// apiGroup version of the component first, then falls back on the appstudio.redhat.com version if it cannot be found.
// NOTE: because of the architecture of this function, users CANNOT have a konflux-ci.dev Component and a redhat.appstudio.io Component with the
// same name in the same namespace. If a collision occurs, the integration service will default to the new version. Supporting both will add significant
// complexity for a temporary problem. Instead, we should document the incompatibility to users. If that is not enough we can run both GETS and log a warning
// or add a validating webhook to block the creation of Components with matching names
func (l *loader) getComponentWithFallback(ctx context.Context, c client.Client, name, namespace string) (*oldapplicationapiv1alpha1.Component, error) {
	logger := logf.FromContext(ctx)

	// Get the konflux-ci.dev Component
	konfluxComponent := &applicationapiv1alpha1.Component{}
	konfluxErr := toolkit.GetObject(name, namespace, c, ctx, konfluxComponent)
	if konfluxErr != nil && !k8serrors.IsNotFound(konfluxErr) && !k8serrors.IsForbidden(konfluxErr) {
		return nil, konfluxErr
	}
	if k8serrors.IsForbidden(konfluxErr) {
		logger.Info("RBAC does not permit GET on konflux-ci.dev Component; falling back to appstudio.redhat.com", "namespace", namespace, "component", name)
	}
	// Get the redhat.appstudio.io Component
	appstudioComponent := &oldapplicationapiv1alpha1.Component{}
	appstudioErr := toolkit.GetObject(name, namespace, c, ctx, appstudioComponent)
	if appstudioErr != nil && !k8serrors.IsNotFound(appstudioErr) {
		return nil, appstudioErr
	}

	if konfluxErr == nil {
		if appstudioErr == nil {
			// both components were found. log warning
			logger.Info("Found Component in both konflux-ci.dev and appstudio.redhat.com apiGroups. Defaulting to konflux-ci.dev", "namespace", namespace, "component", name)
		}
		// return konflux component
		converted := conversion.ConvertNewToOld(*konfluxComponent)
		return &converted, nil
	} else {
		if appstudioErr == nil {
			// only appstudio component was found
			return appstudioComponent, nil
		}
		logger.Info("Component does not exist in apiGroup konflux-ci.dev or appstudio.redhat.com", "namespace", namespace, "name", name)
		return nil, k8serrors.NewNotFound(schema.GroupResource{Group: applicationapiv1alpha1.GroupVersion.Group, Resource: "components"}, name)
	}
}

// GetPipelineRunsWithPRGroupHash gets the build pipelineRun with the given pr group hash string and the same namespace with the given snapshot
func (l *loader) GetPipelineRunsWithPRGroupHash(ctx context.Context, adapterClient client.Client, namespace, prGroupHash string) (*[]tektonv1.PipelineRun, error) {
	buildPipelineRuns := &tektonv1.PipelineRunList{}
	err := keys.ListEither(ctx, adapterClient, buildPipelineRuns, namespace, []keys.Requirement{
		{Pair: keys.Test("pr-group-sha"), Operator: selection.In, Values: []string{prGroupHash}},
		{Pair: keys.PipelineType(), Operator: selection.In, Values: []string{"build"}},
	})
	if err != nil {
		return nil, err
	}
	return &buildPipelineRuns.Items, nil
}

// GetPipelineRunsWithPRGroupHashForApplication gets the build pipelineRun with the given pr group hash string, application name and the same namespace with the given snapshot
func (l *loader) GetPipelineRunsWithPRGroupHashForApplication(ctx context.Context, adapterClient client.Client, namespace, prGroupHash, applicationName string) (*[]tektonv1.PipelineRun, error) {
	buildPipelineRuns := &tektonv1.PipelineRunList{}
	err := keys.ListEither(ctx, adapterClient, buildPipelineRuns, namespace, []keys.Requirement{
		labelRequirement("appstudio.openshift.io/application", selection.In, []string{applicationName}),
		{Pair: keys.Test("pr-group-sha"), Operator: selection.In, Values: []string{prGroupHash}},
		{Pair: keys.PipelineType(), Operator: selection.In, Values: []string{"build"}},
	})
	if err != nil {
		return nil, err
	}
	return &buildPipelineRuns.Items, nil
}

// GetMatchingComponentSnapshotsForComponentAndPRGroupHash gets the component snapshot with the given pr group hash string and the the same namespace with the given snapshot
func (l *loader) GetMatchingComponentSnapshotsForComponentAndPRGroupHash(ctx context.Context, c client.Client, namespace, componentName, componentVersion, prGroupHash, ownerName, ownerLabel string) (*[]oldapplicationapiv1alpha1.Snapshot, error) {
	snapshots := &oldapplicationapiv1alpha1.SnapshotList{}
	reqs := []keys.Requirement{
		labelRequirement(ownerLabel, selection.In, []string{ownerName}),
		{Pair: keys.BuildComponent(), Operator: selection.In, Values: []string{componentName}},
		{Pair: keys.Test("pr-group-sha"), Operator: selection.In, Values: []string{prGroupHash}},
		{Pair: keys.Test("type"), Operator: selection.In, Values: []string{"component"}},
	}
	if componentVersion != "" {
		reqs = append(reqs, labelRequirement(gitops.SnapshotComponentVersionLabel, selection.In, []string{componentVersion}))
	}
	err := keys.ListEither(ctx, c, snapshots, namespace, reqs)
	if err != nil {
		return nil, err
	}
	konflux, err := listKonfluxSnapshotsEither(ctx, c, namespace, reqs)
	if err != nil {
		return nil, err
	}
	merged := mergeSnapshotsPreferKonflux(ctx, snapshots.Items, konflux)
	return &merged, nil
}

// GetMatchingGroupSnapshotsForPRGroupHash gets the group snapshots with the given pr group hash string and the same namespace
func (l *loader) GetMatchingGroupSnapshotsForPRGroupHash(ctx context.Context, c client.Client, namespace, prGroupHash, ownerName string, ownerLabel string) (*[]oldapplicationapiv1alpha1.Snapshot, error) {
	snapshots := &oldapplicationapiv1alpha1.SnapshotList{}
	reqs := []keys.Requirement{
		labelRequirement(ownerLabel, selection.In, []string{ownerName}),
		{Pair: keys.Test("pr-group-sha"), Operator: selection.In, Values: []string{prGroupHash}},
		{Pair: keys.Test("type"), Operator: selection.In, Values: []string{"group"}},
	}
	err := keys.ListEither(ctx, c, snapshots, namespace, reqs)
	if err != nil {
		return nil, err
	}
	konflux, err := listKonfluxSnapshotsEither(ctx, c, namespace, reqs)
	if err != nil {
		return nil, err
	}
	merged := mergeSnapshotsPreferKonflux(ctx, snapshots.Items, konflux)
	return &merged, nil
}

// GetMatchingComponentSnapshotsForPRGroupHash gets the component snapshot with the given pr group hash string and the same namespace with the given snapshot
func (l *loader) GetMatchingComponentSnapshotsForPRGroupHash(ctx context.Context, c client.Client, namespace, prGroupHash, ownerName string, ownerLabel string) (*[]oldapplicationapiv1alpha1.Snapshot, error) {
	snapshots := &oldapplicationapiv1alpha1.SnapshotList{}
	reqs := []keys.Requirement{
		labelRequirement(ownerLabel, selection.In, []string{ownerName}),
		{Pair: keys.Test("pr-group-sha"), Operator: selection.In, Values: []string{prGroupHash}},
		{Pair: keys.Test("type"), Operator: selection.In, Values: []string{"component"}},
	}
	err := keys.ListEither(ctx, c, snapshots, namespace, reqs)
	if err != nil {
		return nil, err
	}
	konflux, err := listKonfluxSnapshotsEither(ctx, c, namespace, reqs)
	if err != nil {
		return nil, err
	}
	merged := mergeSnapshotsPreferKonflux(ctx, snapshots.Items, konflux)
	return &merged, nil
}

// function GetAllIntegrationPipelineRunsForSnapshot returns list of integration pipelineruns that matches the required labels specified in the function
func (l *loader) GetAllIntegrationPipelineRunsForSnapshot(ctx context.Context, adapterClient client.Client, snapshot *oldapplicationapiv1alpha1.Snapshot) ([]tektonv1.PipelineRun, error) {
	integrationPipelineRuns := &tektonv1.PipelineRunList{}
	err := keys.ListEither(ctx, adapterClient, integrationPipelineRuns, snapshot.Namespace, []keys.Requirement{
		{Pair: keys.PipelineType(), Operator: selection.In, Values: []string{"test"}},
		{Pair: keys.SnapshotName(), Operator: selection.In, Values: []string{snapshot.Name}},
	})
	if err != nil {
		return nil, err
	}

	return integrationPipelineRuns.Items, err
}

// GetComponentsFromSnapshotForPRGroup returns the component names affected by the given pr group hash
func (l *loader) GetComponentsFromSnapshotForPRGroup(ctx context.Context, client client.Client, namespace, prGroupHash, ownerName string, ownerLabel string) ([]Tuple, error) {
	snapshots, err := l.GetMatchingComponentSnapshotsForPRGroupHash(ctx, client, namespace, prGroupHash, ownerName, ownerLabel)
	if err != nil {
		return []Tuple{}, err
	}

	componentTuples := []Tuple{}
	for _, snapshot := range *snapshots {
		// We skip a push-type workflow Snapshot just in case
		if workflow, _ := keys.ReadAnnotation(&snapshot, gitops.IntegrationWorkflowAnnotation); workflow == gitops.IntegrationWorkflowPushValue {
			continue
		}
		componentVersion := ""
		componentName, _ := keys.GetLabel(&snapshot, keys.BuildComponent())
		if metadata.HasLabel(&snapshot, gitops.SnapshotComponentVersionLabel) {
			componentVersion = snapshot.Labels[gitops.SnapshotComponentVersionLabel]
		}
		//modify below
		alreadySeen := false
		addTup := false
		for _, tup := range componentTuples {
			if (tup.ComponentName == componentName && tup.ComponentVersion == componentVersion) || (tup.ComponentName == componentName) {
				alreadySeen = true
				break
			}
			if tup.ComponentName == componentName && tup.ComponentVersion != componentVersion {
				addTup = true
			}
		}
		if alreadySeen {
			continue
		}
		if addTup {
			componentTuples = append(componentTuples, Tuple{componentName, componentVersion})
		}
		componentTuples = append(componentTuples, Tuple{componentName, ""})
	}
	//return list of tuples
	return componentTuples, nil
}

func (l *loader) GetResolutionRequest(ctx context.Context, c client.Client, namespace, name string) (resolutionv1beta1.ResolutionRequest, error) {
	var resolutionRequest resolutionv1beta1.ResolutionRequest
	err := c.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, &resolutionRequest)

	return resolutionRequest, err
}

// GetPRComponentSnapshotsForComponent gets the pull request component snapshots for a specific component and PR number
func (l *loader) GetPRComponentSnapshotsForComponent(ctx context.Context, c client.Client, componentGroupNames []string, namespace, componentName, prNumber string) (*[]oldapplicationapiv1alpha1.Snapshot, error) {
	snapshots := &oldapplicationapiv1alpha1.SnapshotList{}
	reqs := []keys.Requirement{
		{Pair: keys.ComponentGroupName(), Operator: selection.In, Values: componentGroupNames},
		{Pair: keys.BuildComponent(), Operator: selection.In, Values: []string{componentName}},
		{Pair: keys.PAC("pull-request"), Operator: selection.In, Values: []string{prNumber}},
		{Pair: keys.Test("type"), Operator: selection.In, Values: []string{"component"}},
		{Pair: keys.PAC("event-type"), Operator: selection.In, Values: []string{gitops.PipelineAsCodePullRequestType, gitops.PipelineAsCodeRetestType, gitops.PipelineAsCodeMergeUnderscoreRequestType}},
	}
	err := keys.ListEither(ctx, c, snapshots, namespace, reqs)
	if err != nil {
		return nil, err
	}
	konflux, err := listKonfluxSnapshotsEither(ctx, c, namespace, reqs)
	if err != nil {
		return nil, err
	}
	merged := mergeSnapshotsPreferKonflux(ctx, snapshots.Items, konflux)
	return &merged, nil
}

// GetPushComponentSnapshotsForComponent returns all push component snapshots for the same component
// as the given snapshot, scoped to the same application or component group.
func (l *loader) GetPushComponentSnapshotsForComponent(ctx context.Context, c client.Client, snapshot *oldapplicationapiv1alpha1.Snapshot) (*[]oldapplicationapiv1alpha1.Snapshot, error) {
	componentName, _ := keys.GetLabel(snapshot, keys.BuildComponent())
	if componentName == "" {
		empty := []oldapplicationapiv1alpha1.Snapshot{}
		return &empty, nil
	}

	reqs := []keys.Requirement{
		{Pair: keys.BuildComponent(), Operator: selection.In, Values: []string{componentName}},
		{Pair: keys.Test("type"), Operator: selection.In, Values: []string{gitops.SnapshotComponentType}},
	}

	appName := snapshot.Labels[gitops.ApplicationNameLabel]
	cgName, _ := keys.GetLabel(snapshot, keys.ComponentGroupName())

	// TODO: remove application scoping when we remove old application-specific code
	if appName != "" {
		reqs = append(reqs, labelRequirement(gitops.ApplicationNameLabel, selection.In, []string{appName}))
	} else if cgName != "" {
		reqs = append(reqs, keys.Requirement{Pair: keys.ComponentGroupName(), Operator: selection.In, Values: []string{cgName}})
	} else {
		empty := []oldapplicationapiv1alpha1.Snapshot{}
		return &empty, nil
	}

	snapshotList := &oldapplicationapiv1alpha1.SnapshotList{}
	err := keys.ListEither(ctx, c, snapshotList, snapshot.Namespace, reqs)
	if err != nil {
		return nil, err
	}
	konflux, err := listKonfluxSnapshotsEither(ctx, c, snapshot.Namespace, reqs)
	if err != nil {
		return nil, err
	}
	allSnapshots := mergeSnapshotsPreferKonflux(ctx, snapshotList.Items, konflux)

	pushSnapshots := make([]oldapplicationapiv1alpha1.Snapshot, 0, len(allSnapshots))
	for i := range allSnapshots {
		if gitops.IsSnapshotCreatedByPACPushEvent(&allSnapshots[i]) {
			pushSnapshots = append(pushSnapshots, allSnapshots[i])
		}
	}

	return &pushSnapshots, nil
}

// TODO: delete this function when we remove old application-specific code
func (l *loader) GetPRComponentSnapshotsForComponentApplication(ctx context.Context, c client.Client, namespace, applicationName, componentName, prNumber string) (*[]oldapplicationapiv1alpha1.Snapshot, error) {
	snapshots := &oldapplicationapiv1alpha1.SnapshotList{}
	reqs := []keys.Requirement{
		labelRequirement("appstudio.openshift.io/application", selection.In, []string{applicationName}),
		{Pair: keys.BuildComponent(), Operator: selection.In, Values: []string{componentName}},
		{Pair: keys.PAC("pull-request"), Operator: selection.In, Values: []string{prNumber}},
		{Pair: keys.Test("type"), Operator: selection.In, Values: []string{"component"}},
		{Pair: keys.PAC("event-type"), Operator: selection.In, Values: []string{gitops.PipelineAsCodePullRequestType, gitops.PipelineAsCodeRetestType, gitops.PipelineAsCodeMergeUnderscoreRequestType}},
	}
	err := keys.ListEither(ctx, c, snapshots, namespace, reqs)
	if err != nil {
		return nil, err
	}
	konflux, err := listKonfluxSnapshotsEither(ctx, c, namespace, reqs)
	if err != nil {
		return nil, err
	}
	merged := mergeSnapshotsPreferKonflux(ctx, snapshots.Items, konflux)
	return &merged, nil
}

// Gets all of the ComponentGroups that contain the ComponentGroup
func (l *loader) GetComponentGroupsContainingComponentGroup(ctx context.Context, c client.Client, childComponentGroup *konfluxv1beta2.ComponentGroup) ([]konfluxv1beta2.ComponentGroup, error) {
	allComponentGroups, err := l.GetAllComponentGroupsInNamespace(ctx, c, childComponentGroup.Namespace)
	if err != nil {
		return nil, err
	}

	var parentComponentGroups []konfluxv1beta2.ComponentGroup
	for _, componentGroup := range allComponentGroups {
		if componentGroup.Name == childComponentGroup.Name {
			continue
		}

		for _, component := range componentGroup.Spec.Components {
			if strings.EqualFold(component.Kind, "componentgroup") && component.Name == childComponentGroup.Name {
				parentComponentGroups = append(parentComponentGroups, componentGroup)
			}
		}
	}

	return parentComponentGroups, nil
}

func (l *loader) GetAllComponentGroupsInNamespace(ctx context.Context, c client.Client, namespace string) ([]konfluxv1beta2.ComponentGroup, error) {
	componentGroupList := &konfluxv1beta2.ComponentGroupList{}

	// Kubernetes FieldSelector cannot filter by "spec.components contains item where name=X and componentBranch.name=Y"
	// (only top-level or CRD selectableFields are supported, not array containment). List all in namespace and filter in Go.
	options := &client.ListOptions{
		Namespace: namespace,
	}

	err := c.List(ctx, componentGroupList, options)
	return componentGroupList.Items, err
}

// GetNudgeConfigForNamespace returns the NudgeConfig singleton from the given namespace.
func (l *loader) GetNudgeConfigForNamespace(ctx context.Context, c client.Client, namespace string) (*konfluxv1beta2.NudgeConfig, error) {
	nudgeConfig := &konfluxv1beta2.NudgeConfig{}
	err := c.Get(ctx, types.NamespacedName{
		Namespace: namespace,
		Name:      konfluxv1beta2.NudgeConfigSingletonName,
	}, nudgeConfig)
	if err != nil {
		return nil, err
	}
	return nudgeConfig, nil
}

func (l *loader) GetNestedComponentGroupsForComponentGroup(ctx context.Context, c client.Client, componentGroup *konfluxv1beta2.ComponentGroup) ([]konfluxv1beta2.ComponentGroup, error) {
	namespace := componentGroup.Namespace
	var nestedComponentGroups []konfluxv1beta2.ComponentGroup
	for _, component := range componentGroup.Spec.Components {
		if strings.EqualFold(component.Kind, "componentgroup") {
			nestedComponentGroup, err := l.GetComponentGroup(ctx, c, component.Name, namespace)
			if err != nil {
				return nil, fmt.Errorf("could not get componentGroup %s nested in componentGroup %s: %+v", component.Name, componentGroup.Name, err)
			}
			nestedComponentGroups = append(nestedComponentGroups, *nestedComponentGroup)
		}
	}
	return nestedComponentGroups, nil
}

// GetSecret returns the Secret requested by name and namespace.
func (l *loader) GetSecret(ctx context.Context, c client.Client, name, namespace string) (*corev1.Secret, error) {
	secret := &corev1.Secret{}
	return secret, toolkit.GetObject(name, namespace, c, ctx, secret)
}

// GetServiceAccount returns the ServiceAccount requested by name and namespace.
func (l *loader) GetServiceAccount(ctx context.Context, c client.Client, name, namespace string) (*corev1.ServiceAccount, error) {
	serviceAccount := &corev1.ServiceAccount{}
	return serviceAccount, toolkit.GetObject(name, namespace, c, ctx, serviceAccount)
}

// GetAllRepositoriesInNamespace returns all Pipelines-as-Code Repository CRs in the given namespace.
func (l *loader) GetAllRepositoriesInNamespace(ctx context.Context, c client.Client, namespace string) (*[]pacv1alpha1.Repository, error) {
	repositories := &pacv1alpha1.RepositoryList{}
	opts := []client.ListOption{
		client.InNamespace(namespace),
	}

	err := c.List(ctx, repositories, opts...)
	if err != nil {
		return nil, err
	}

	return &repositories.Items, nil
}

// GetImageRepositoriesForComponent returns the ImageRepositories in the given namespace that carry the given Component's label.
func (l *loader) GetImageRepositoriesForComponent(ctx context.Context, c client.Client, componentName, namespace string) (*[]imagerepositoryv1alpha1.ImageRepository, error) {
	imageRepositories := &imagerepositoryv1alpha1.ImageRepositoryList{}
	opts := []client.ListOption{
		client.InNamespace(namespace),
		client.MatchingLabels{tektonconsts.ImageRepositoryComponentLabel: componentName},
	}

	err := c.List(ctx, imageRepositories, opts...)
	if err != nil {
		return nil, err
	}

	return &imageRepositories.Items, nil
}

// labelRequirement builds a ListEither clause. Owned keys are queried in both
// styles. The component name is read either way and is not rewritten.
// Unmigrated keys, including the application label, are required in both queries.
func labelRequirement(key string, op selection.Operator, values []string) keys.Requirement {
	if key == gitops.SnapshotComponentLabel || key == "appstudio.openshift.io/component" {
		return keys.Requirement{Pair: keys.BuildComponent(), Operator: op, Values: values}
	}
	if pair, ok := keys.PairForKey(key); ok {
		return keys.Requirement{Pair: pair, Operator: op, Values: values}
	}
	return keys.Requirement{Pair: keys.Same(key), Operator: op, Values: values}
}

// filterRequiredIntegrationTestScenarios excludes optional scenarios using the
// effective optional label: new style wins when both styles are present, and
// old style is used only when the new label is absent.
func filterRequiredIntegrationTestScenarios(scenarios []integrationv1beta2.IntegrationTestScenario) []integrationv1beta2.IntegrationTestScenario {
	required := make([]integrationv1beta2.IntegrationTestScenario, 0, len(scenarios))
	for i := range scenarios {
		optional, found := keys.GetLabel(&scenarios[i], keys.Test("optional"))
		if found && optional == "true" {
			continue
		}
		required = append(required, scenarios[i])
	}
	return required
}
