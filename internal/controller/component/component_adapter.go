/*
Copyright 2023.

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

package component

import (
	"context"
	"time"

	applicationapiv1alpha1 "github.com/konflux-ci/application-api/api/konflux/v1alpha1"
	h "github.com/konflux-ci/integration-service/helpers"
	"github.com/konflux-ci/integration-service/loader"
	"github.com/konflux-ci/operator-toolkit/controller"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Adapter holds the objects needed to reconcile a integration PipelineRun.
type Adapter struct {
	component *applicationapiv1alpha1.Component
	loader    loader.ObjectLoader
	logger    h.IntegrationLogger
	client    client.Client
	context   context.Context
}

// NewAdapter creates and returns an Adapter instance.
func NewAdapter(context context.Context, component *applicationapiv1alpha1.Component,
	logger h.IntegrationLogger, loader loader.ObjectLoader, client client.Client,
) *Adapter {
	return &Adapter{
		component: component,
		logger:    logger,
		loader:    loader,
		client:    client,
		context:   context,
	}
}

// EnsureComponentServiceAccountCreated is an operation that makes sure the per-component integration
// pipeline ServiceAccount its-pipeline-<component> and its RoleBinding exist and are owned by the
// Component (STONEINTG-1799). A Component marked for deletion gets nothing. An existing object left by
// a previous Component of the same name is waited out: requeue, and the garbage collector removes it.
func (a *Adapter) EnsureComponentServiceAccountCreated() (controller.OperationResult, error) {
	if isComponentMarkedForDeletion(a.component) {
		return controller.ContinueProcessing()
	}

	if err := h.EnsureIntegrationPipelineServiceAccountExists(a.context, a.client, a.logger, a.component); err != nil {
		if h.IsStaleOwnerError(err) {
			a.logger.Info("The integration pipeline ServiceAccount or RoleBinding still belongs to a previous Component of the same name, requeueing until garbage collection removes it", "component.Name", a.component.Name)
			return controller.RequeueAfter(time.Second*10, nil)
		}
		a.logger.Error(err, "Failed to ensure the integration pipeline ServiceAccount for the component", "component.Name", a.component.Name)
		return controller.RequeueWithError(err)
	}

	return controller.ContinueProcessing()
}

func isComponentMarkedForDeletion(object client.Object) bool {
	if comp, ok := object.(*applicationapiv1alpha1.Component); ok {
		return !comp.DeletionTimestamp.IsZero()
	}
	return false
}
