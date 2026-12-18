/*
Copyright 2024 Red Hat Inc.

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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	konfluxv1beta2 "github.com/konflux-ci/integration-service/api/konflux/v1beta2"
)

const (
	// TestLabelPrefix contains the prefix applied to labels and annotations related to testing.
	TestLabelPrefix = "test.appstudio.openshift.io"

	// PipelineTimeoutAnnotation contains the pipeline timeout limit, users are allowed to customize this values
	PipelineTimeoutAnnotation = TestLabelPrefix + "/pipeline_timeout"

	// TasksTimeoutAnnotation contains the task timeout limit, users are allowed to customize this values
	TasksTimeoutAnnotation = TestLabelPrefix + "/tasks_timeout"

	// FinallyTimeoutAnnotation contains the finally timeout limit, users are allowed to customize this values
	FinallyTimeoutAnnotation = TestLabelPrefix + "/finally_timeout"
)

// Spec and parameter types are shared with the konflux-ci.dev root type so the
// two CRDs stay on one schema. The root types stay distinct so each group has
// its own GVK.
type (
	IntegrationTestScenarioSpec   = konfluxv1beta2.IntegrationTestScenarioSpec
	IntegrationTestScenarioStatus = konfluxv1beta2.IntegrationTestScenarioStatus
	PipelineParameter             = konfluxv1beta2.PipelineParameter
	TestContext                   = konfluxv1beta2.TestContext
	ResolverRef                   = konfluxv1beta2.ResolverRef
	ResolverParameter             = konfluxv1beta2.ResolverParameter
)

// +kubebuilder:object:root=true
// +kubebuilder:resource:shortName=its
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Application",type=string,JSONPath=`.spec.application`
// +kubebuilder:printcolumn:name="ComponentGroup",type=string,JSONPath=`.spec.componentGroup`
// +kubebuilder:storageversion

// IntegrationTestScenario is the Schema for the integrationtestscenarios API, holds a definiton for integration test with specified attributes like pipeline reference,
// application and environment. It is a test template triggered after successful creation of a snapshot.
type IntegrationTestScenario struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   IntegrationTestScenarioSpec   `json:"spec,omitempty"`
	Status IntegrationTestScenarioStatus `json:"status,omitempty"`
}

// HasApplication returns true if the IntegrationTestScenario is associated with an Application.
func (its *IntegrationTestScenario) HasApplication() bool {
	return its.Spec.Application != ""
}

// HasComponentGroup returns true if the IntegrationTestScenario is associated with a ComponentGroup.
func (its *IntegrationTestScenario) HasComponentGroup() bool {
	return its.Spec.ComponentGroup != ""
}

// OwnerName returns the name of the owner (Application or ComponentGroup).
func (its *IntegrationTestScenario) OwnerName() string {
	if its.HasApplication() {
		return its.Spec.Application
	}
	return its.Spec.ComponentGroup
}

// +kubebuilder:object:root=true

// IntegrationTestScenarioList contains a list of IntegrationTestScenarios
type IntegrationTestScenarioList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []IntegrationTestScenario `json:"items"`
}

func init() {
	SchemeBuilder.Register(&IntegrationTestScenario{}, &IntegrationTestScenarioList{})
}
