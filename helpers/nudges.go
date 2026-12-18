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

package helpers

import (
	"fmt"
	"strings"

	applicationapiv1alpha1 "github.com/konflux-ci/application-api/api/v1alpha1"
	v1beta2 "github.com/konflux-ci/integration-service/api/konflux/v1beta2"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	// StaleReferencesStatusCondition is the status condition indicating if a given NudgeConfig has stale Component references
	StaleReferencesStatusCondition = "StaleReferences"
	// StaleReferencesDetectedReason is the status condition reason indicating that stale references were detected in the NudgeConfig
	StaleReferencesDetectedReason = "StaleReferencesDetected"
	// NoStaleReferencesReason is the status condition reason indicating that no stale references were detected in the NudgeConfig
	NoStaleReferencesReason = "NoStaleReferences"

	// BatchDefaultsSupportedStatusCondition indicates whether spec.batchDefaults is applied by integration-service.
	BatchDefaultsSupportedStatusCondition = "BatchDefaultsSupported"
	// BatchDefaultsNotImplementedReason indicates batchDefaults is set but not yet enforced.
	BatchDefaultsNotImplementedReason = "NotImplemented"
	// BatchDefaultsNotImplementedMessage is used in status and admission warnings when batchDefaults is set but not enforced.
	BatchDefaultsNotImplementedMessage = "spec.batchDefaults is reserved; integration-service does not apply these defaults yet."
)

// MissingNudgeReferences holds the deduplicated missing 'from' and 'to' component
// references of a NudgeConfig, computed by FindMissingNudgeConfigReferences.
type MissingNudgeReferences struct {
	// From lists the missing 'from' references as component or component/version strings.
	From []string
	// To lists the missing 'to' references as component or component/version strings.
	To []string
}

// Found returns true when any nudge reference is missing.
func (m MissingNudgeReferences) Found() bool {
	return len(m.From) > 0 || len(m.To) > 0
}

// Message returns the human-readable message describing the missing references
// in the given namespace. Returns an empty string when nothing is missing.
func (m MissingNudgeReferences) Message(namespace string) string {
	if !m.Found() {
		return ""
	}
	msg := fmt.Sprintf("NudgeConfig references non-existent Component(s) in namespace %q", namespace)
	if len(m.From) > 0 {
		msg += fmt.Sprintf("; missing 'from' component(s): %s", strings.Join(m.From, ", "))
	}
	if len(m.To) > 0 {
		msg += fmt.Sprintf("; missing 'to' component(s): %s", strings.Join(m.To, ", "))
	}
	return msg
}

// FindMissingNudgeConfigReferences returns the missing nudgeConfig references
// (deduplicated, separately as 'from' and 'to' lists) for a given list of
// components and nudge relationships
func FindMissingNudgeConfigReferences(components []applicationapiv1alpha1.Component, nudges []v1beta2.NudgeRelationship) MissingNudgeReferences {
	existing := make(map[string]struct{}, len(components))
	for i := range components {
		existing[components[i].Name] = struct{}{}
	}

	var missing MissingNudgeReferences
	seenFrom, seenTo := map[string]struct{}{}, map[string]struct{}{}
	for _, n := range nudges {
		fromComponent, toComponent := n.From.Component, n.To.Component
		fromRef, toRef := n.From.String(), n.To.String()
		if _, ok := existing[fromComponent]; !ok {
			if _, dup := seenFrom[fromRef]; !dup {
				seenFrom[fromRef] = struct{}{}
				missing.From = append(missing.From, fromRef)
			}
		}
		if _, ok := existing[toComponent]; !ok {
			if _, dup := seenTo[toRef]; !dup {
				seenTo[toRef] = struct{}{}
				missing.To = append(missing.To, toRef)
			}
		}
	}
	return missing
}

// ApplyBatchDefaultsSupportedStatusCondition updates status.conditions for spec.batchDefaults.
// It returns true when conditions were modified and a status patch is required.
func ApplyBatchDefaultsSupportedStatusCondition(conditions *[]metav1.Condition, batchDefaults *v1beta2.BatchDefaults) bool {
	if batchDefaults == nil {
		return meta.RemoveStatusCondition(conditions, BatchDefaultsSupportedStatusCondition)
	}

	existing := meta.FindStatusCondition(*conditions, BatchDefaultsSupportedStatusCondition)

	desired := metav1.Condition{
		Type:    BatchDefaultsSupportedStatusCondition,
		Status:  metav1.ConditionFalse,
		Reason:  BatchDefaultsNotImplementedReason,
		Message: BatchDefaultsNotImplementedMessage,
	}
	if existing != nil &&
		existing.Status == desired.Status &&
		existing.Reason == desired.Reason &&
		existing.Message == desired.Message {
		return false
	}

	meta.SetStatusCondition(conditions, desired)
	return true
}
