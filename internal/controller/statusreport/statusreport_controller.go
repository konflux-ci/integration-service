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

package statusreport

import (
	"context"

	"github.com/go-logr/logr"
	konfluxapiv1alpha1 "github.com/konflux-ci/application-api/api/konflux/v1alpha1"
	applicationapiv1alpha1 "github.com/konflux-ci/application-api/api/v1alpha1"
	"github.com/konflux-ci/integration-service/gitops"
	"github.com/konflux-ci/integration-service/helpers"
	"github.com/konflux-ci/integration-service/loader"
	"github.com/konflux-ci/integration-service/pkg/conversion"
	"github.com/konflux-ci/operator-toolkit/controller"
	toolkitpredicates "github.com/konflux-ci/operator-toolkit/predicates"
	toolkitutils "github.com/konflux-ci/operator-toolkit/utils"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	crcontroller "sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
)

// Reconciler reconciles an Snapshot object
type Reconciler struct {
	client.Client
	Log    logr.Logger
	Scheme *runtime.Scheme
}

// NewStatusReportReconciler creates and returns a Reconciler.
func NewStatusReportReconciler(client client.Client, logger *logr.Logger, scheme *runtime.Scheme) *Reconciler {
	return &Reconciler{
		Client: client,
		Log:    logger.WithName("statusreport"),
		Scheme: scheme,
	}
}

//+kubebuilder:rbac:groups=appstudio.redhat.com,resources=snapshots,verbs=get;list;watch
//+kubebuilder:rbac:groups=appstudio.redhat.com,resources=snapshots/status,verbs=get
// TODO: remove when we remove support for the old apiGroup
//+kubebuilder:rbac:groups=konflux-ci.dev,resources=snapshots,verbs=get;list;watch
//+kubebuilder:rbac:groups=konflux-ci.dev,resources=snapshots/status,verbs=get
//+kubebuilder:rbac:groups=appstudio.redhat.com,resources=applications,verbs=get;list;watch
//+kubebuilder:rbac:groups=appstudio.redhat.com,resources=applications/status,verbs=get
//+kubebuilder:rbac:groups="",resources=secrets,verbs=get
//+kubebuilder:rbac:groups=pipelinesascode.tekton.dev,resources=repositories,verbs=get;list;watch

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := helpers.IntegrationLogger{Logger: r.Log.WithValues("snapshot", req.NamespacedName)}
	loader := loader.NewLoader()

	logger.Info("start to process snapshot test status since there is change in annotation test.appstudio.openshift.io/status", "snapshot", req.NamespacedName)

	// Default to the konflux-ci.dev Snapshot and convert it to the canonical type.
	// TODO: remove when we remove support for the old apiGroup
	snapshot := &applicationapiv1alpha1.Snapshot{}
	konfluxSnapshot := &konfluxapiv1alpha1.Snapshot{}
	err := r.Get(ctx, req.NamespacedName, konfluxSnapshot)
	if err != nil {
		if !errors.IsNotFound(err) {
			logger.Error(err, "Failed to get snapshot for", "req", req.NamespacedName)
			return ctrl.Result{}, err
		}
		// Fall back to the appstudio.redhat.com Snapshot.
		if appstudioErr := r.Get(ctx, req.NamespacedName, snapshot); appstudioErr != nil {
			if errors.IsNotFound(appstudioErr) {
				return ctrl.Result{}, nil
			}
			logger.Error(appstudioErr, "Failed to get snapshot for", "req", req.NamespacedName)
			return ctrl.Result{}, appstudioErr
		}
	} else {
		converted := conversion.ConvertSnapshotNewToOld(*konfluxSnapshot)
		snapshot = &converted
	}

	if toolkitutils.IsObjectRestoredFromBackup(snapshot) {
		logger.Info("Snapshot restored from backup has been updated, we cannot reconcile it, skipping.")
		return ctrl.Result{}, nil
	}

	var adapter *Adapter
	// TODO: remove application branch when old application-specific code is removed
	if snapshot.Spec.Application != "" {
		application, err := loader.GetApplicationFromSnapshot(ctx, r.Client, snapshot)
		if err != nil {
			logger.Error(err, "Failed to get Application from the Snapshot")
			return ctrl.Result{}, err
		}
		if application != nil {
			logger = logger.WithApp(*application)
		}
		adapter = NewAdapterWithApplication(ctx, snapshot, application, logger, loader, r.Client)
	} else {
		componentGroup, err := loader.GetComponentGroupFromSnapshot(ctx, r.Client, snapshot)
		if err != nil {
			logger.Error(err, "Failed to get ComponentGroup from the Snapshot",
				"snapshot.Namespace", snapshot.Namespace, "snapshot.Name", snapshot.Name)
			return ctrl.Result{}, err
		}
		adapter = NewAdapter(ctx, snapshot, componentGroup, logger, loader, r.Client)
	}

	return controller.ReconcileHandler([]controller.Operation{
		adapter.EnsureSnapshotFinishedAllTests,
		adapter.EnsureSnapshotTestStatusReportedToGitProvider,
		adapter.EnsureGroupSnapshotCreationStatusReportedToGitProvider,
	})
}

// AdapterInterface is an interface defining all the operations that should be defined in an Integration adapter.
type AdapterInterface interface {
	EnsureSnapshotTestStatusReportedToGitProvider() (controller.OperationResult, error)
	EnsureGroupSnapshotCreationStatusReportedToGitProvider(controller.OperationResult, error)
	EnsureSnapshotFinishedAllTests() (controller.OperationResult, error)
}

// SetupController creates a new Integration controller and adds it to the Manager.
func SetupController(manager ctrl.Manager, log *logr.Logger) error {
	return setupControllerWithManager(manager, NewStatusReportReconciler(manager.GetClient(), log, manager.GetScheme()))
}

// setupControllerWithManager sets up the controller with the Manager which monitors new Snapshots
func setupControllerWithManager(manager ctrl.Manager, controller *Reconciler) error {
	return ctrl.NewControllerManagedBy(manager).
		For(&applicationapiv1alpha1.Snapshot{}).
		// Also watch konflux-ci.dev Snapshots. The global event filter below applies to all
		// sources, so the same predicates are reused for both apiGroups.
		// TODO: remove when we remove support for the old apiGroup
		Watches(&konfluxapiv1alpha1.Snapshot{}, &handler.EnqueueRequestForObject{}).
		Named("statusreport").
		WithEventFilter(
			predicate.And(
				toolkitpredicates.IgnoreBackups{},
				gitops.SnapshotTestAnnotationChangePredicate(),
			)).
		// 2 workers so a goroutine blocked on an external git-provider API call
		// (Forgejo/GitHub/GitLab) cannot stall reconciliation of other Snapshots.
		// Safe: each Reconcile creates its own loader+adapter with no shared mutable state;
		// controller-runtime never runs two goroutines for the same Snapshot key concurrently.
		WithOptions(crcontroller.Options{MaxConcurrentReconciles: 2}).
		Complete(controller)
}
