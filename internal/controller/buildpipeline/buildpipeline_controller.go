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

package buildpipeline

import (
	"context"
	"fmt"

	"github.com/go-logr/logr"
	applicationapiv1alpha1 "github.com/konflux-ci/application-api/api/v1alpha1"
	"github.com/konflux-ci/integration-service/cache"
	"github.com/konflux-ci/integration-service/helpers"
	"github.com/konflux-ci/integration-service/loader"
	"github.com/konflux-ci/integration-service/pkg/keys"
	"github.com/konflux-ci/integration-service/tekton"
	tektonconsts "github.com/konflux-ci/integration-service/tekton/consts"
	"github.com/konflux-ci/operator-toolkit/controller"
	tektonv1 "github.com/tektoncd/pipeline/pkg/apis/pipeline/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
)

// Reconciler reconciles a build PipelineRun object
type Reconciler struct {
	client.Client
	APIReader client.Reader
	Log       logr.Logger
	Scheme    *runtime.Scheme
}

// NewIntegrationReconciler creates and returns a Reconciler.
func NewIntegrationReconciler(client client.Client, logger *logr.Logger, scheme *runtime.Scheme) *Reconciler {
	return &Reconciler{
		Client: client,
		Log:    logger.WithName("build pipeline"),
		Scheme: scheme,
	}
}

//+kubebuilder:rbac:groups=tekton.dev,resources=pipelineruns,verbs=get;list;watch;create;update;patch;delete;deletecollection
//+kubebuilder:rbac:groups=tekton.dev,resources=pipelineruns/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=tekton.dev,resources=pipelineruns/finalizers,verbs=update
//+kubebuilder:rbac:groups=tekton.dev,resources=taskruns,verbs=get;list;watch
//+kubebuilder:rbac:groups=tekton.dev,resources=taskruns/status,verbs=get
//+kubebuilder:rbac:groups=appstudio.redhat.com,resources=applications/finalizers,verbs=update
//+kubebuilder:rbac:groups=appstudio.redhat.com,resources=applications,verbs=get;list;watch
//+kubebuilder:rbac:groups=appstudio.redhat.com,resources=applications/status,verbs=get
//+kubebuilder:rbac:groups="",resources=secrets,verbs=get
//+kubebuilder:rbac:groups=pipelinesascode.tekton.dev,resources=repositories,verbs=get;list;watch
//+kubebuilder:rbac:groups=konflux-ci.dev,resources=nudgeconfigs,verbs=get;list;watch
//+kubebuilder:rbac:groups=konflux-ci.dev,resources=nudgeconfigs/status,verbs=get;patch
//+kubebuilder:rbac:groups=appstudio.redhat.com,resources=releaseplanadmissions,verbs=get;list;watch
//+kubebuilder:rbac:groups="",resources=configmaps,verbs=get;list;watch;create
//+kubebuilder:rbac:groups="",resources=serviceaccounts,verbs=get;list
//+kubebuilder:rbac:groups=appstudio.redhat.com,resources=components,verbs=get;list
//+kubebuilder:rbac:groups=konflux-ci.dev,resources=components,verbs=get;list
//+kubebuilder:rbac:groups="",resources=events,verbs=create;patch

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := helpers.IntegrationLogger{Logger: r.Log.WithValues("buildpipelineRun", req.NamespacedName)}
	loader := loader.NewLoader()

	pipelineRun := &tektonv1.PipelineRun{}
	err := r.Get(ctx, req.NamespacedName, pipelineRun)
	if err != nil {
		logger.Error(err, "Failed to get build pipelineRun for", "req", req.NamespacedName)
		if errors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}

		return ctrl.Result{}, err
	}

	if tekton.IsNewModelBuildPipelineRun(pipelineRun) {
		logger.Info("Skipping new-model build PipelineRun; Snapshot creation is not enabled yet",
			"name", pipelineRun.Name, "namespace", pipelineRun.Namespace)
		// Gated PLRs must not retain either build-pipeline finalizer. Clear them whenever
		// present so a PLR that gained new-model keys after an earlier reconcile cannot
		// get stuck terminating behind this gate (cache may also lag DeletionTimestamp).
		if helpers.HasFinalizer(pipelineRun, helpers.IntegrationPipelineRunFinalizer) ||
			helpers.HasFinalizer(pipelineRun, helpers.NudgePipelineRunFinalizer) {
			err = retry.RetryOnConflict(retry.DefaultRetry, func() error {
				err := r.Get(ctx, req.NamespacedName, pipelineRun)
				if err != nil {
					return err
				}
				for _, finalizer := range []string{
					helpers.IntegrationPipelineRunFinalizer,
					helpers.NudgePipelineRunFinalizer,
				} {
					if err := helpers.RemoveFinalizerFromPipelineRun(ctx, r.Client, logger, pipelineRun, finalizer); err != nil {
						return err
					}
				}
				return nil
			})
			if err != nil && !errors.IsNotFound(err) {
				return ctrl.Result{}, err
			}
		}
		return ctrl.Result{}, nil
	}

	componentName, _ := keys.GetLabel(pipelineRun, keys.BuildComponent())
	if componentName == "" {
		componentErr := fmt.Errorf("component label does not exist on pipelineRun %s/%s", pipelineRun.Namespace, pipelineRun.Name)
		if tknErr := tekton.AnnotateBuildPipelineRunWithCreateSnapshotAnnotation(ctx, pipelineRun, r.Client, componentErr); tknErr != nil {
			return ctrl.Result{}, tknErr
		}
		return ctrl.Result{}, nil
	}

	var adapter *Adapter
	// Get version and context from pipelinerun
	// if version does not exist, we must be using an application
	// otherwise we are using a componentGroup
	version, ok := pipelineRun.Labels[tektonconsts.PipelineRunComponentVersionLabel]
	if !ok || version == "" {
		var component *applicationapiv1alpha1.Component
		err = retry.OnError(retry.DefaultRetry, func(_ error) bool { return true }, func() error {
			component, err = loader.GetAppstudioComponent(ctx, r.Client, componentName, pipelineRun.Namespace)
			return err
		})
		if err != nil {
			tknErr := tekton.AnnotateBuildPipelineRunWithCreateSnapshotAnnotation(ctx, pipelineRun, r.Client, err)
			if tknErr != nil {
				return ctrl.Result{}, fmt.Errorf("failed to annotate build pipelineRun %s/%s with snapshot creation error: %w", pipelineRun.Namespace, pipelineRun.Name, tknErr)
			}
			if errors.IsNotFound(err) {
				// Use retry logic to handle etcd timeouts when removing finalizer
				err = retry.RetryOnConflict(retry.DefaultRetry, func() error {
					// Refetch the PipelineRun to get the latest version before removing finalizer
					if err := r.Get(ctx, req.NamespacedName, pipelineRun); err != nil {
						return err
					}
					return helpers.RemoveFinalizerFromPipelineRun(ctx, r.Client, logger, pipelineRun, helpers.IntegrationPipelineRunFinalizer)
				})
				if err != nil {
					return ctrl.Result{}, fmt.Errorf("failed to remove finalizer from build pipelineRun %s/%s: %w", pipelineRun.Namespace, pipelineRun.Name, err)
				}
				return ctrl.Result{}, nil
			}
			return helpers.HandleLoaderError(logger, err, "component", "pipelineRun")
		}
		application, err := loader.GetApplicationFromComponent(ctx, r.Client, component)
		if err != nil {
			logger.Error(err, "Failed to get Application from Component",
				"Component.Name ", component.Name, "Component.Namespace ", component.Namespace)
			tknErr := tekton.AnnotateBuildPipelineRunWithCreateSnapshotAnnotation(ctx, pipelineRun, r.Client, err)
			if tknErr != nil {
				return ctrl.Result{}, tknErr
			}
			return helpers.HandleLoaderError(logger, err, "application", "component")

		}

		logger = logger.WithApp(*application)

		adapter = NewAdapterWithApplication(ctx, pipelineRun, component, application, logger, loader, r.Client)
	} else {
		componentGroups, err := loader.GetComponentGroupsForComponentVersion(ctx, r.Client, componentName, pipelineRun.Namespace, version)
		if err != nil {
			logger.Error(err, "Failed to get ComponentGroups for Component",
				"Component.Name ", componentName, "Component.Namespace ", pipelineRun.Namespace)
			tknErr := tekton.AnnotateBuildPipelineRunWithCreateSnapshotAnnotation(ctx, pipelineRun, r.Client, err)
			if tknErr != nil {
				return ctrl.Result{}, tknErr
			}
			return helpers.HandleLoaderError(logger, err, "componentgroups", "component")
		}

		adapter = NewAdapter(ctx, pipelineRun, componentName, componentGroups, logger, loader, r.Client)
	}

	adapter.apiReader = r.APIReader

	return controller.ReconcileHandler([]controller.Operation{
		adapter.EnsurePipelineIsFinalized,
		adapter.EnsurePRSnapshotAnnotatedForMergedPR,
		adapter.EnsurePRGroupAnnotated,
		adapter.EnsureIntegrationTestReportedToGitProvider,
		adapter.EnsureGlobalCandidateImageUpdated,
		adapter.EnsureSnapshotExists,
		adapter.EnsureSnapshotExistsApplication,
		adapter.EnsureNudgePipelineRunsExist,
		adapter.RecordFailedBatchedNudgeBuilds,
		adapter.EnsureSupercededSnapshotsCanceled,
	})
}

// AdapterInterface is an interface defining all the operations that should be defined in an Integration adapter.
type AdapterInterface interface {
	EnsurePRSnapshotAnnotatedForMergedPR() (controller.OperationResult, error)
	EnsurePipelineIsFinalized() (controller.OperationResult, error)
	EnsurePRGroupAnnotated() (controller.OperationResult, error)
	EnsureIntegrationTestReportedToGitProvider() (controller.OperationResult, error)
	EnsureGlobalCandidateImageUpdated() (controller.OperationResult, error)
	EnsureNudgePipelineRunsExist() (controller.OperationResult, error)
	RecordFailedBatchedNudgeBuilds() (controller.OperationResult, error)
	EnsureSnapshotExists() (controller.OperationResult, error)
	EnsureSnapshotExistsApplication() (controller.OperationResult, error)
	EnsureSupercededSnapshotsCanceled() (controller.OperationResult, error)
}

// SetupController creates a new Integration controller and adds it to the Manager.
func SetupController(manager ctrl.Manager, log *logr.Logger) error {
	reconciler := NewIntegrationReconciler(manager.GetClient(), log, manager.GetScheme())
	reconciler.APIReader = manager.GetAPIReader()
	return setupControllerWithManager(manager, reconciler)
}

// setupCache indexes fields for each of the resources used in the build pipeline adapter in those cases where
// filtering by field is required.
func setupCache(mgr ctrl.Manager) error {
	return cache.SetupApplicationComponentCache(mgr)
}

// setupControllerWithManager sets up the controller with the Manager which monitors new build PipelineRuns and filters
// out status updates.
func setupControllerWithManager(manager ctrl.Manager, controller *Reconciler) error {
	err := setupCache(manager)
	if err != nil {
		return err
	}

	return ctrl.NewControllerManagedBy(manager).
		For(&tektonv1.PipelineRun{}).
		Named("buildpipelinerun").
		WithEventFilter(predicate.Or(
			tekton.BuildPipelineRunSignedAndSucceededPredicate(),
			tekton.BuildPipelineRunGroupInfoAddedPredicate(),
			tekton.BuildPipelineRunFailedPredicate(),
			tekton.BuildPipelineRunCreatedPredicate(),
			tekton.BuildPipelineRunDeletingPredicate(),
		)).
		Complete(controller)
}
