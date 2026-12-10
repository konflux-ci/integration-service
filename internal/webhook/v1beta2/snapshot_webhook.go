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

package v1beta2

import (
	konfluxapiv1alpha1 "github.com/konflux-ci/application-api/api/konflux/v1alpha1"
	applicationapiv1alpha1 "github.com/konflux-ci/application-api/api/v1alpha1"
	"github.com/konflux-ci/integration-service/gitops"
	"github.com/konflux-ci/integration-service/helpers"
	"github.com/konflux-ci/integration-service/pkg/conversion"
	"github.com/konflux-ci/integration-service/pkg/keys"
	tektonv1 "github.com/tektoncd/pipeline/pkg/apis/pipeline/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"context"
	"fmt"
	"reflect"
)

// nolint:unused
// log is for logging in this package.
var snapshotlog = logf.Log.WithName("snapshot-webhook")

func SetupSnapshotWebhookWithManager(mgr ctrl.Manager) error {
	if err := ctrl.NewWebhookManagedBy(mgr).
		For(&applicationapiv1alpha1.Snapshot{}).
		WithDefaulter(&SnapshotCustomDefaulter{}).
		WithValidator(&SnapshotCustomValidator{Client: mgr.GetClient()}).
		Complete(); err != nil {
		return err
	}

	// Register the same webhooks for the konflux-ci.dev Snapshot kind.
	// TODO: remove when we remove support for the old apiGroup
	return ctrl.NewWebhookManagedBy(mgr).
		For(&konfluxapiv1alpha1.Snapshot{}).
		WithDefaulter(&KonfluxSnapshotCustomDefaulter{}).
		WithValidator(&KonfluxSnapshotCustomValidator{Client: mgr.GetClient()}).
		Complete()
}

// SnapshotCustomValidator is a webhook handler and does not need deepcopy methods. (validator = validating webhook)
// +k8s:deepcopy-gen=false
type SnapshotCustomValidator struct {
	Client client.Client
	// TODO(user): Add more fields as needed for validation
}

// +kubebuilder:webhook:path=/validate-appstudio-redhat-com-v1alpha1-snapshot,mutating=false,failurePolicy=fail,sideEffects=None,groups=appstudio.redhat.com,resources=snapshots,verbs=create;update;delete,versions=v1alpha1,name=vsnapshot.kb.io,admissionReviewVersions=v1

var _ webhook.CustomValidator = &SnapshotCustomValidator{}

// SnapshotCustomDefaulter is a webhook handler and does not need deepcopy methods. (defaulter = mutating webhook)
// +k8s:deepcopy-gen=false
type SnapshotCustomDefaulter struct {
	// no fields required at this time
}

// +kubebuilder:webhook:path=/mutate-appstudio-redhat-com-v1alpha1-snapshot,mutating=true,failurePolicy=ignore,sideEffects=None,groups=appstudio.redhat.com,resources=snapshots,verbs=create,versions=v1alpha1,name=vsnapshot.kb.io,admissionReviewVersions=v1

var _ webhook.CustomDefaulter = &SnapshotCustomDefaulter{}

func (d *SnapshotCustomDefaulter) Default(ctx context.Context, obj runtime.Object) error {
	snapshot, ok := obj.(*applicationapiv1alpha1.Snapshot)
	if !ok {
		return fmt.Errorf("expected a Snapshot object but got %T", obj)
	}

	defaultCanonicalSnapshot(snapshot)
	return nil
}

// defaultCanonicalSnapshot applies the Snapshot defaulting logic (application/componentgroup labels)
// to a canonical (appstudio.redhat.com) Snapshot object.
func defaultCanonicalSnapshot(snapshot *applicationapiv1alpha1.Snapshot) {
	// TODO: remove "application or" when we remove old application-specific code
	snapshotlog.Info("Setting application or componentgroup label on Snapshot", "name", snapshot.GetName())

	if snapshot.Labels == nil {
		snapshot.Labels = make(map[string]string)
	}

	if snapshot.Spec.Application != "" {
		snapshot.Labels[gitops.ApplicationNameLabel] = snapshot.Spec.Application
	} else {
		snapshot.Labels[gitops.ComponentGroupNameLabel] = snapshot.Spec.ComponentGroup
	}

	snapshotlog.Info("Set application label", "snapshot", snapshot.GetName(), "application", snapshot.Spec.Application)
}

// ValidateCreate implements webhook.Validator so a webhook will be registered for the type
func (v *SnapshotCustomValidator) ValidateCreate(ctx context.Context, obj runtime.Object) (warnings admission.Warnings, err error) {
	snapshot, ok := obj.(*applicationapiv1alpha1.Snapshot)
	if !ok {
		return nil, fmt.Errorf("expected a Snapshot object but got %T", obj)
	}
	return validateCanonicalSnapshotCreate(snapshot)
}

func validateCanonicalSnapshotCreate(snapshot *applicationapiv1alpha1.Snapshot) (admission.Warnings, error) {
	snapshotlog.Info("Validating Snapshot upon creation", "name", snapshot.GetName())

	const maxK8sNameLength = 63
	// validate user created override snapshots do not exceed max name length
	if snapshot.Name != "" && len(snapshot.Name) > maxK8sNameLength {
		return nil, field.Invalid(
			field.NewPath("metadata").Child("name"),
			snapshot.Name,
			fmt.Sprintf("name is too long (%d characters); must be at most %d characters",
				len(snapshot.Name), maxK8sNameLength),
		)
	}

	return nil, nil
}

// ValidateUpdate implements webhook.Validator so a webhook will be registered for the type
func (v *SnapshotCustomValidator) ValidateUpdate(ctx context.Context, oldObj, newObj runtime.Object) (warnings admission.Warnings, err error) {
	oldSnapshot, ok := oldObj.(*applicationapiv1alpha1.Snapshot)
	if !ok {
		return nil, fmt.Errorf("expected a Snapshot object for oldObj but got %T", oldObj)
	}

	newSnapshot, ok := newObj.(*applicationapiv1alpha1.Snapshot)
	if !ok {
		return nil, fmt.Errorf("expected a Snapshot object for newObj but got %T", newObj)
	}
	return validateCanonicalSnapshotUpdate(oldSnapshot, newSnapshot)
}

func validateCanonicalSnapshotUpdate(oldSnapshot, newSnapshot *applicationapiv1alpha1.Snapshot) (admission.Warnings, error) {
	snapshotlog.Info("Validating Snapshot upon update", "name", newSnapshot.GetName())

	// Check if components field has been modified
	if !reflect.DeepEqual(oldSnapshot.Spec.Components, newSnapshot.Spec.Components) {
		snapshotlog.Info("Components field modification detected", "name", newSnapshot.GetName())
		return nil, field.Invalid(
			field.NewPath("spec").Child("components"),
			newSnapshot.Spec.Components,
			"components field is immutable and cannot be modified after creation",
		)
	}

	return nil, nil
}

// ValidateDelete implements webhook.Validator so a webhook will be registered for the type
func (v *SnapshotCustomValidator) ValidateDelete(ctx context.Context, obj runtime.Object) (admission.Warnings, error) {
	snapshot, ok := obj.(*applicationapiv1alpha1.Snapshot)
	if !ok {
		return nil, fmt.Errorf("expected a Snapshot object but got %T", obj)
	}
	return v.validateCanonicalSnapshotDelete(ctx, snapshot)
}

func (v *SnapshotCustomValidator) validateCanonicalSnapshotDelete(ctx context.Context, snapshot *applicationapiv1alpha1.Snapshot) (admission.Warnings, error) {
	var logger helpers.IntegrationLogger
	logger.Logger = snapshotlog

	snapshotlog.Info("Validating Snapshot upon deletion", "name", snapshot.GetName())
	integrationPipelineList := &tektonv1.PipelineRunList{}
	err := keys.ListEither(ctx, v.Client, integrationPipelineList, snapshot.Namespace, []keys.Requirement{
		{Pair: keys.PipelineType(), Operator: selection.In, Values: []string{"test"}},
		{Pair: keys.SnapshotName(), Operator: selection.In, Values: []string{snapshot.Name}},
	})
	if err != nil {
		return nil, err
	}
	for i := range integrationPipelineList.Items {
		plr := &integrationPipelineList.Items[i]
		err = retry.RetryOnConflict(retry.DefaultRetry, func() error {
			fresh := &tektonv1.PipelineRun{}
			if getErr := v.Client.Get(ctx, client.ObjectKeyFromObject(plr), fresh); getErr != nil {
				if apierrors.IsNotFound(getErr) {
					return nil
				}
				return getErr
			}
			return helpers.RemoveFinalizerFromPipelineRun(ctx, v.Client, logger, fresh, helpers.IntegrationPipelineRunFinalizer)
		})
		if err != nil {
			snapshotlog.Error(err, "failed to remove finalizer from integration pipelinerun", "integration pipelineRun", plr.Name)
			return nil, err
		}
	}
	snapshotlog.Info("finalizer has been removed from integration pipelineRuns before deleting Snapshot", "snapshot.Namespace", snapshot.Namespace, "snapshot", snapshot.Name)

	return nil, nil
}

// --- konflux-ci.dev Snapshot webhook handlers ---
// These reuse the canonical (appstudio.redhat.com) validation and defaulting logic by converting
// konflux-ci.dev Snapshots to the canonical type.
// TODO: remove when we remove support for the old apiGroup

// KonfluxSnapshotCustomDefaulter is a webhook handler and does not need deepcopy methods.
// +k8s:deepcopy-gen=false
type KonfluxSnapshotCustomDefaulter struct {
	// no fields required at this time
}

// +kubebuilder:webhook:path=/mutate-konflux-ci-dev-v1alpha1-snapshot,mutating=true,failurePolicy=ignore,sideEffects=None,groups=konflux-ci.dev,resources=snapshots,verbs=create,versions=v1alpha1,name=mkonfluxsnapshot.kb.io,admissionReviewVersions=v1

var _ webhook.CustomDefaulter = &KonfluxSnapshotCustomDefaulter{}

func (d *KonfluxSnapshotCustomDefaulter) Default(ctx context.Context, obj runtime.Object) error {
	konfluxSnapshot, ok := obj.(*konfluxapiv1alpha1.Snapshot)
	if !ok {
		return fmt.Errorf("expected a konflux-ci.dev Snapshot object but got %T", obj)
	}

	canonical := conversion.ConvertSnapshotNewToOld(*konfluxSnapshot)
	defaultCanonicalSnapshot(&canonical)
	// Only labels are mutated by defaulting; copy them back onto the konflux object.
	konfluxSnapshot.Labels = canonical.Labels
	return nil
}

// KonfluxSnapshotCustomValidator is a webhook handler and does not need deepcopy methods.
// +k8s:deepcopy-gen=false
type KonfluxSnapshotCustomValidator struct {
	Client client.Client
}

// +kubebuilder:webhook:path=/validate-konflux-ci-dev-v1alpha1-snapshot,mutating=false,failurePolicy=fail,sideEffects=None,groups=konflux-ci.dev,resources=snapshots,verbs=create;update;delete,versions=v1alpha1,name=vkonfluxsnapshot.kb.io,admissionReviewVersions=v1

var _ webhook.CustomValidator = &KonfluxSnapshotCustomValidator{}

func (v *KonfluxSnapshotCustomValidator) ValidateCreate(ctx context.Context, obj runtime.Object) (admission.Warnings, error) {
	konfluxSnapshot, ok := obj.(*konfluxapiv1alpha1.Snapshot)
	if !ok {
		return nil, fmt.Errorf("expected a konflux-ci.dev Snapshot object but got %T", obj)
	}
	canonical := conversion.ConvertSnapshotNewToOld(*konfluxSnapshot)
	return validateCanonicalSnapshotCreate(&canonical)
}

func (v *KonfluxSnapshotCustomValidator) ValidateUpdate(ctx context.Context, oldObj, newObj runtime.Object) (admission.Warnings, error) {
	oldKonfluxSnapshot, ok := oldObj.(*konfluxapiv1alpha1.Snapshot)
	if !ok {
		return nil, fmt.Errorf("expected a konflux-ci.dev Snapshot object for oldObj but got %T", oldObj)
	}
	newKonfluxSnapshot, ok := newObj.(*konfluxapiv1alpha1.Snapshot)
	if !ok {
		return nil, fmt.Errorf("expected a konflux-ci.dev Snapshot object for newObj but got %T", newObj)
	}
	oldCanonical := conversion.ConvertSnapshotNewToOld(*oldKonfluxSnapshot)
	newCanonical := conversion.ConvertSnapshotNewToOld(*newKonfluxSnapshot)
	return validateCanonicalSnapshotUpdate(&oldCanonical, &newCanonical)
}

func (v *KonfluxSnapshotCustomValidator) ValidateDelete(ctx context.Context, obj runtime.Object) (admission.Warnings, error) {
	konfluxSnapshot, ok := obj.(*konfluxapiv1alpha1.Snapshot)
	if !ok {
		return nil, fmt.Errorf("expected a konflux-ci.dev Snapshot object but got %T", obj)
	}
	canonical := conversion.ConvertSnapshotNewToOld(*konfluxSnapshot)
	appstudioValidator := &SnapshotCustomValidator{Client: v.Client}
	return appstudioValidator.validateCanonicalSnapshotDelete(ctx, &canonical)
}
