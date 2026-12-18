/*
Copyright 2023 Red Hat Inc.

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

package scenario

import (
	"context"

	"github.com/konflux-ci/integration-service/loader"

	"github.com/go-logr/logr"
	konfluxv1beta2 "github.com/konflux-ci/integration-service/api/konflux/v1beta2"
	"github.com/konflux-ci/integration-service/api/v1beta2"
	"github.com/konflux-ci/integration-service/helpers"
	"github.com/konflux-ci/operator-toolkit/controller"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
)

// Reconciler reconciles an scenario object
type Reconciler struct {
	client.Client
	Log    logr.Logger
	Scheme *runtime.Scheme
}

// NewScenarioReconciler creates and returns a Reconciler.
func NewScenarioReconciler(client client.Client, logger *logr.Logger, scheme *runtime.Scheme) *Reconciler {
	return &Reconciler{
		Client: client,
		Log:    logger.WithName("integrationTestScenario"),
		Scheme: scheme,
	}
}

//+kubebuilder:rbac:groups=appstudio.redhat.com,resources=integrationtestscenarios,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=appstudio.redhat.com,resources=integrationtestscenarios/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=konflux-ci.dev,resources=integrationtestscenarios,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=konflux-ci.dev,resources=integrationtestscenarios/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=appstudio.redhat.com,resources=environments,verbs=get;list;watch;
//+kubebuilder:rbac:groups=appstudio.redhat.com,resources=environments/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=appstudio.redhat.com,resources=applications,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=appstudio.redhat.com,resources=applications/status,verbs=get
//+kubebuilder:rbac:groups=konflux-ci.dev,resources=componentgroups,verbs=get;list;watch
//+kubebuilder:rbac:groups=konflux-ci.dev,resources=componentgroups/status,verbs=get
//+kubebuilder:rbac:groups="",resources=serviceaccounts,verbs=get;list;watch;create;update
//+kubebuilder:rbac:groups="",resources=secrets,verbs=get;create
//+kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=rolebindings,verbs=get;list;watch;create
//+kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=clusterroles,verbs=bind,resourceNames=konflux-integration-runner

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := helpers.IntegrationLogger{Logger: r.Log.WithValues("integrationTestScenario", req.NamespacedName)}
	loader := loader.NewLoader()

	scenario, err := r.integrationTestScenario(ctx, req.NamespacedName)
	if err != nil {
		logger.Error(err, "Failed to get IntegrationTestScenario from request", "req", req.NamespacedName)
		return ctrl.Result{}, err
	}
	if scenario == nil {
		return ctrl.Result{}, nil
	}

	adapter := NewAdapter(ctx, scenario, logger, loader, r.Client)

	return controller.ReconcileHandler([]controller.Operation{
		adapter.EnsureIntegrationPipelineServiceAccountCreated,
	})
}

// AdapterInterface is an interface defining all the operations that should be defined in an Integration adapter.
type AdapterInterface interface {
	EnsureIntegrationPipelineServiceAccountCreated() (controller.OperationResult, error)
}

// SetupController creates a new Integration controller and adds it to the Manager.
func SetupController(manager ctrl.Manager, log *logr.Logger) error {
	return setupControllerWithManager(manager, NewScenarioReconciler(manager.GetClient(), log, manager.GetScheme()))
}

// integrationTestScenario loads the object for this reconcile request.
// A watch reconciles the object from that event. The request carries only the
// name, so the konflux-ci.dev object is preferred and the appstudio object is
// used as a fallback.
// Spec and status assign directly because both root types share those structs.
// When both names exist, either event still ensures the namespace service account.
func (r *Reconciler) integrationTestScenario(ctx context.Context, name types.NamespacedName) (*v1beta2.IntegrationTestScenario, error) {
	konfluxScenario := &konfluxv1beta2.IntegrationTestScenario{}
	err := r.Get(ctx, name, konfluxScenario)
	if err == nil {
		return &v1beta2.IntegrationTestScenario{
			TypeMeta: metav1.TypeMeta{
				APIVersion: konfluxv1beta2.GroupVersion.String(),
				Kind:       "IntegrationTestScenario",
			},
			ObjectMeta: konfluxScenario.ObjectMeta,
			Spec:       konfluxScenario.Spec,
			Status:     konfluxScenario.Status,
		}, nil
	}
	if !errors.IsNotFound(err) {
		return nil, err
	}

	scenario := &v1beta2.IntegrationTestScenario{}
	err = r.Get(ctx, name, scenario)
	if errors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return scenario, nil
}

func setupControllerWithManager(manager ctrl.Manager, controller *Reconciler) error {
	return ctrl.NewControllerManagedBy(manager).
		For(&v1beta2.IntegrationTestScenario{}).
		Watches(&konfluxv1beta2.IntegrationTestScenario{}, &handler.EnqueueRequestForObject{}).
		WithEventFilter(ScenarioCreatedPredicate()).
		Complete(controller)
}
