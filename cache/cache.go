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

// TODO: remove application caching when we remove old model
package cache

import (
	"context"

	konfluxapiv1alpha1 "github.com/konflux-ci/application-api/api/konflux/v1alpha1"
	applicationapiv1alpha1 "github.com/konflux-ci/application-api/api/v1alpha1"
	konfluxv1beta2 "github.com/konflux-ci/integration-service/api/konflux/v1beta2"
	"github.com/konflux-ci/integration-service/api/v1beta2"

	releasev1alpha1 "github.com/konflux-ci/release-service/api/v1alpha1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// SetupReleasePlanCache adds a new index field to be able to search ReleasePlans by component group.
func SetupReleasePlanCache(mgr ctrl.Manager) error {
	releasePlanIndexFunc := func(obj client.Object) []string {
		return []string{obj.(*releasev1alpha1.ReleasePlan).Spec.ComponentGroup}
	}

	return mgr.GetCache().IndexField(context.Background(), &releasev1alpha1.ReleasePlan{},
		"spec.componentGroup", releasePlanIndexFunc)
}

// TODO: remove when we remove old application-specific code
// SetupReleasePlanCacheApplication adds a new index field to be able to search ReleasePlans by application.
func SetupReleasePlanCacheApplication(mgr ctrl.Manager) error {
	releasePlanIndexFunc := func(obj client.Object) []string {
		return []string{obj.(*releasev1alpha1.ReleasePlan).Spec.Application}
	}

	return mgr.GetCache().IndexField(context.Background(), &releasev1alpha1.ReleasePlan{},
		"spec.application", releasePlanIndexFunc)
}

// SetupReleaseCache adds a new index field to be able to search Releases by Snapshot.
func SetupReleaseCache(mgr ctrl.Manager) error {
	releaseIndexFunc := func(obj client.Object) []string {
		return []string{obj.(*releasev1alpha1.Release).Spec.Snapshot}
	}

	return mgr.GetCache().IndexField(context.Background(), &releasev1alpha1.Release{},
		"spec.snapshot", releaseIndexFunc)
}

// SetupApplicationComponentCache adds a new index field to be able to search Components by application.
func SetupApplicationComponentCache(mgr ctrl.Manager) error {
	applicationComponentIndexFunc := func(obj client.Object) []string {
		return []string{obj.(*applicationapiv1alpha1.Component).Spec.Application}
	}

	return mgr.GetCache().IndexField(context.Background(), &applicationapiv1alpha1.Component{},
		"spec.application", applicationComponentIndexFunc)
}

// SetupSnapshotCache adds a new index field to be able to search Snapshots by Application.
func SetupSnapshotCache(mgr ctrl.Manager) error {
	snapshotIndexFunc := func(obj client.Object) []string {
		return []string{obj.(*applicationapiv1alpha1.Snapshot).Spec.Application}
	}

	return mgr.GetCache().IndexField(context.Background(), &applicationapiv1alpha1.Snapshot{},
		"spec.application", snapshotIndexFunc)
}

// SetupKonfluxSnapshotCache adds a new index field to be able to search konflux-ci.dev Snapshots by Application.
// TODO: remove when we remove support for the old apiGroup
func SetupKonfluxSnapshotCache(mgr ctrl.Manager) error {
	snapshotIndexFunc := func(obj client.Object) []string {
		return []string{obj.(*konfluxapiv1alpha1.Snapshot).Spec.Application}
	}

	return mgr.GetCache().IndexField(context.Background(), &konfluxapiv1alpha1.Snapshot{},
		"spec.application", snapshotIndexFunc)
}

// SetupIntegrationTestScenarioCache adds a new index field to be able to search IntegrationTestScenarios by ComponentGroup.
func SetupIntegrationTestScenarioCache(mgr ctrl.Manager) error {
	if err := mgr.GetCache().IndexField(context.Background(), &v1beta2.IntegrationTestScenario{},
		"spec.componentGroup", integrationTestScenarioComponentGroup); err != nil {
		return err
	}
	return mgr.GetCache().IndexField(context.Background(), &konfluxv1beta2.IntegrationTestScenario{},
		"spec.componentGroup", konfluxIntegrationTestScenarioComponentGroup)
}

func integrationTestScenarioComponentGroup(obj client.Object) []string {
	return []string{obj.(*v1beta2.IntegrationTestScenario).Spec.ComponentGroup}
}

func konfluxIntegrationTestScenarioComponentGroup(obj client.Object) []string {
	return []string{obj.(*konfluxv1beta2.IntegrationTestScenario).Spec.ComponentGroup}
}

// TODO: remove when we remove old application-specific code
// SetupIntegrationTestScenarioCacheApplication adds a new index field to be able to search IntegrationTestScenarios by Application
func SetupIntegrationTestScenarioCacheApplication(mgr ctrl.Manager) error {
	if err := mgr.GetCache().IndexField(context.Background(), &v1beta2.IntegrationTestScenario{},
		"spec.application", integrationTestScenarioApplication); err != nil {
		return err
	}
	return mgr.GetCache().IndexField(context.Background(), &konfluxv1beta2.IntegrationTestScenario{},
		"spec.application", konfluxIntegrationTestScenarioApplication)
}

func integrationTestScenarioApplication(obj client.Object) []string {
	return []string{obj.(*v1beta2.IntegrationTestScenario).Spec.Application}
}

func konfluxIntegrationTestScenarioApplication(obj client.Object) []string {
	return []string{obj.(*konfluxv1beta2.IntegrationTestScenario).Spec.Application}
}
