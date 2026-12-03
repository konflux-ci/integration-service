/*
Copyright 2023.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions andF
limitations under the License.
*/

package component

import (
	"context"
	"fmt"

	"github.com/go-logr/logr"
	applicationapiv1alpha1 "github.com/konflux-ci/application-api/api/v1alpha1"
	"github.com/konflux-ci/integration-service/helpers"
	"github.com/konflux-ci/integration-service/loader"
	"github.com/konflux-ci/operator-toolkit/controller"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
)

// Reconciler reconciles a component object
type Reconciler struct {
	client.Client
	Log    logr.Logger
	Scheme *runtime.Scheme
}

// NewComponentReconciler creates and returns a Reconciler.
func NewComponentReconciler(client client.Client, logger *logr.Logger, scheme *runtime.Scheme) *Reconciler {
	return &Reconciler{
		Client: client,
		Log:    logger.WithName("appstudio-component"),
		Scheme: scheme,
	}
}

//+kubebuilder:rbac:groups=appstudio.redhat.com,resources=components,verbs=get;list;watch;update;patch
//+kubebuilder:rbac:groups=appstudio.redhat.com,resources=components/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=appstudio.redhat.com,resources=components/finalizers,verbs=update
//+kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=rolebindings,verbs=get;list;watch;create
//+kubebuilder:rbac:groups="",resources=serviceaccounts,verbs=get;list;watch;create
//+kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=clusterroles,verbs=bind,resourceNames=konflux-integration-runner

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := helpers.IntegrationLogger{Logger: r.Log.WithValues("appstudio-component", req.NamespacedName)}
	loader := loader.NewLoader()

	component := &applicationapiv1alpha1.Component{}
	err := r.Get(ctx, req.NamespacedName, component)
	if err != nil {
		logger.Error(err, "Failed to get component for", "req", req.NamespacedName)
		if errors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	// Components without an Application are the ComponentGroup model as it runs today. They get the
	// per-component integration pipeline ServiceAccount and nothing else: the finalizer and the cleanup
	// Snapshot belong to the Application model.
	if component.Spec.Application == "" {
		adapter := NewAdapter(ctx, component, nil, logger, loader, r.Client)
		return controller.ReconcileHandler([]controller.Operation{
			adapter.EnsureComponentServiceAccountCreated,
		})
	}

	// TODO: remove everything from here to the end of the function when we deprecate the old application model
	var application *applicationapiv1alpha1.Application
	application, err = loader.GetApplicationFromComponent(ctx, r.Client, component)
	if err != nil {
		if errors.IsNotFound(err) {
			if err := helpers.RemoveFinalizerFromComponent(ctx, r.Client, logger, component, helpers.ComponentFinalizer); err != nil {
				return ctrl.Result{}, err
			}
		}
		return helpers.HandleLoaderError(logger, err, "Application", "Component")
	}

	if application == nil {
		err := fmt.Errorf("failed to get Application")
		logger.Error(err, "reconcile cannot resolve application")
		return ctrl.Result{}, err
	}
	logger = logger.WithApp(*application)

	adapter := NewAdapter(ctx, component, application, logger, loader, r.Client)

	return controller.ReconcileHandler([]controller.Operation{
		adapter.EnsureComponentHasFinalizer,
		adapter.EnsureComponentServiceAccountCreated,
		adapter.EnsureComponentIsCleanedUp,
	})
}

// AdapterInterface is an interface defining all the operations that should be defined in an Integration adapter.
type AdapterInterface interface {
	EnsureComponentHasFinalizer() (controller.OperationResult, error)
	EnsureComponentServiceAccountCreated() (controller.OperationResult, error)
	EnsureComponentIsCleanedUp() (controller.OperationResult, error)
}

// SetupController creates a new Component controller and adds it to the Manager.
func SetupController(manager ctrl.Manager, log *logr.Logger) error {
	return setupControllerWithManager(manager, NewComponentReconciler(manager.GetClient(), log, manager.GetScheme()))

}

// setupControllerWithManager sets up the controller with the Manager which monitors Components and filters
// out status updates.
// This controller watches appstudio.redhat.com Components only. The konflux-ci.dev Component kind gets
// its its-pipeline-<component> ServiceAccount from a separate controller (follow-on story); the ensure
// in serviceaccount.go takes the owner as a generic object for that reason.
func setupControllerWithManager(manager ctrl.Manager, controller *Reconciler) error {
	return ctrl.NewControllerManagedBy(manager).
		For(&applicationapiv1alpha1.Component{}).
		WithEventFilter(predicate.Or(
			ComponentCreatedPredicate(),
			ComponentDeletedPredicate())).
		Complete(controller)
}
