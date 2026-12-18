/*
Copyright 2026 Red Hat Inc.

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
	"context"
	"errors"
	"fmt"
	"reflect"

	"github.com/konflux-ci/integration-service/api/konflux/v1beta2"
	"github.com/konflux-ci/integration-service/helpers"
	"github.com/konflux-ci/integration-service/loader"
	"github.com/konflux-ci/integration-service/pkg/dag"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

var nudgeconfiglog = logf.Log.WithName("nudgeconfig-webhook")

func SetupNudgeConfigWebhookWithManager(mgr ctrl.Manager) error {
	return ctrl.NewWebhookManagedBy(mgr).
		For(&v1beta2.NudgeConfig{}).
		WithValidator(&NudgeConfigCustomValidator{Client: mgr.GetClient()}).
		Complete()
}

// NudgeConfigCustomValidator is a webhook handler and does not need deepcopy methods. (validator = validating webhook)
// +k8s:deepcopy-gen=false
type NudgeConfigCustomValidator struct {
	Client client.Client
}

// +kubebuilder:webhook:path=/validate-konflux-ci-dev-v1beta2-nudgeconfig,mutating=false,failurePolicy=fail,sideEffects=None,groups=konflux-ci.dev,resources=nudgeconfigs,verbs=create;update,versions=v1beta2,name=vnudgeconfig.kb.io,admissionReviewVersions=v1

var _ webhook.CustomValidator = &NudgeConfigCustomValidator{}

func (v *NudgeConfigCustomValidator) ValidateCreate(ctx context.Context, obj runtime.Object) (admission.Warnings, error) {
	nudgeConfig, ok := obj.(*v1beta2.NudgeConfig)
	if !ok {
		return nil, fmt.Errorf("expected a NudgeConfig object but got %T", obj)
	}

	nudgeconfiglog.Info("Validating NudgeConfig upon creation", "name", nudgeConfig.Name)

	if len(nudgeConfig.Spec.Nudges) > 0 {
		if err := dag.ValidateNudgeGraph(nudgeConfig.Spec.Nudges); err != nil {
			return nil, fmt.Errorf("error validating nudge graph: %v", err)
		}
	}

	if err := v.validateComponentsExist(ctx, nudgeConfig.Namespace, nudgeConfig.Spec.Nudges); err != nil {
		return nil, err
	}
	if err := nudgeConfig.Spec.ValidateUniqueNudges(); err != nil {
		return nil, err
	}
	if err := nudgeConfig.Spec.ValidateBatchConfig(); err != nil {
		return nil, err
	}

	return batchDefaultsAdmissionWarnings(nudgeConfig.Spec.BatchDefaults), nil
}

func (v *NudgeConfigCustomValidator) ValidateUpdate(ctx context.Context, oldObj, newObj runtime.Object) (admission.Warnings, error) {
	oldNudgeConfig, ok := oldObj.(*v1beta2.NudgeConfig)
	if !ok {
		return nil, fmt.Errorf("expected a NudgeConfig for oldObj but got %T", oldObj)
	}
	newNudgeConfig, ok := newObj.(*v1beta2.NudgeConfig)
	if !ok {
		return nil, fmt.Errorf("expected a NudgeConfig for newObj but got %T", newObj)
	}

	nudgeconfiglog.Info("Validating NudgeConfig upon update", "name", newNudgeConfig.Name)

	// Cycle detection: whole-graph validation when anything changes.
	// A new edge can close a cycle through pre-existing edges, so the
	// entire graph must be re-validated.
	if !reflect.DeepEqual(oldNudgeConfig.Spec.Nudges, newNudgeConfig.Spec.Nudges) {
		if len(newNudgeConfig.Spec.Nudges) > 0 {
			if err := dag.ValidateNudgeGraph(newNudgeConfig.Spec.Nudges); err != nil {
				return nil, fmt.Errorf("error validating nudge graph: %v", err)
			}
		}
	}

	// Existence: per-pair validation of only newly-added (from,to) pairs.
	// Pre-existing pairs are NOT re-validated — a Component deleted after
	// its entry was added does not block updates; pruning references to
	// deleted Components is intentionally out of scope for this webhook.
	oldKeys := nudgeKeySet(oldNudgeConfig.Spec.Nudges)
	var added []v1beta2.NudgeRelationship
	for _, n := range newNudgeConfig.Spec.Nudges {
		if _, existed := oldKeys[nudgeKey(n)]; !existed {
			added = append(added, n)
		}
	}
	if err := v.validateComponentsExist(ctx, newNudgeConfig.Namespace, added); err != nil {
		return nil, err
	}
	if err := newNudgeConfig.Spec.ValidateUniqueNudges(); err != nil {
		return nil, err
	}
	if err := newNudgeConfig.Spec.ValidateBatchConfig(); err != nil {
		return nil, err
	}

	warnings := batchDefaultsAdmissionWarnings(newNudgeConfig.Spec.BatchDefaults)
	if len(oldNudgeConfig.Spec.TargetConfig) > 0 && len(newNudgeConfig.Spec.TargetConfig) == 0 {
		warnings = append(warnings, "update removed spec.targetConfig; automation must patch NudgeConfig with merge semantics or include targetConfig to avoid dropping batch settings")
	}
	if oldNudgeConfig.Spec.Actions != nil && newNudgeConfig.Spec.Actions == nil &&
		reflect.DeepEqual(oldNudgeConfig.Spec.Nudges, newNudgeConfig.Spec.Nudges) &&
		reflect.DeepEqual(oldNudgeConfig.Spec.TargetConfig, newNudgeConfig.Spec.TargetConfig) &&
		reflect.DeepEqual(oldNudgeConfig.Spec.BatchDefaults, newNudgeConfig.Spec.BatchDefaults) {
		// Likely an operator replace that omitted spec.actions while leaving other fields unchanged.
		warnings = append(warnings, "update removed spec.actions; automation must patch NudgeConfig with merge semantics or include actions when re-applying spec")
	}

	return warnings, nil
}

func (v *NudgeConfigCustomValidator) ValidateDelete(_ context.Context, _ runtime.Object) (admission.Warnings, error) {
	return nil, nil
}

func (v *NudgeConfigCustomValidator) validateComponentsExist(ctx context.Context, namespace string, nudges []v1beta2.NudgeRelationship) error {
	if len(nudges) == 0 {
		return nil
	}

	// List components from BOTH models (legacy components.appstudio.redhat.com and
	// new components.konflux-ci.dev) so that NudgeConfig edges referencing new-model
	// components are not wrongly rejected as non-existent (STONEINTG-1967). The
	// nudge firing path (buildpipeline adapter) already resolves components from
	// both groups; the webhook must validate against the same set.
	components, err := loader.NewLoader().GetAllComponentsInNamespace(ctx, v.Client, namespace)
	if err != nil {
		return fmt.Errorf("failed to list Components in namespace %q: %w", namespace, err)
	}

	missing := helpers.FindMissingNudgeConfigReferences(*components, nudges)

	if missing.Found() {
		msg := missing.Message(namespace)
		nudgeconfiglog.V(1).Info(msg)
		return errors.New(msg)
	}
	return nil
}

func nudgeKey(n v1beta2.NudgeRelationship) string { return n.From.String() + "\x00" + n.To.String() }

func nudgeKeySet(nudges []v1beta2.NudgeRelationship) map[string]struct{} {
	keys := make(map[string]struct{}, len(nudges))
	for _, n := range nudges {
		keys[nudgeKey(n)] = struct{}{}
	}
	return keys
}

func batchDefaultsAdmissionWarnings(batchDefaults *v1beta2.BatchDefaults) admission.Warnings {
	if batchDefaults == nil {
		return nil
	}
	return admission.Warnings{helpers.BatchDefaultsNotImplementedMessage}
}
