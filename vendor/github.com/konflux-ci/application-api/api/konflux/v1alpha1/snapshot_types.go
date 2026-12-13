/*
Copyright 2023-2026 Red Hat, Inc.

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

package v1alpha1

import (
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// SnapshotSpec defines the desired state of Snapshot.
type SnapshotSpec struct {
	// Application is a reference to the name of an Application resource within the same namespace, which defines the target application for the Snapshot (when used with a Binding).
	Application string `json:"application,omitempty"`

	// ComponentGroup is a reference to the name of a ComponentGroup resource within the same namespace, which defines the target ComponentGroup for the Snapshot.
	ComponentGroup string `json:"componentGroup,omitempty"`

	// DisplayName is a user-visible, user-definable name for the resource (and is not used for any functional behaviour).
	DisplayName string `json:"displayName,omitempty"`

	// DisplayDescription is a user-visible, user definable description for the resource (and is not used for any functional behaviour).
	DisplayDescription string `json:"displayDescription,omitempty"`

	// Components field contains the sets of components to deploy as part of this snapshot.
	Components []SnapshotComponent `json:"components,omitempty"`

	// Artifacts is a placeholder section for 'artifact links' we want to maintain to other AppStudio resources.
	// See Environment API doc for details.
	Artifacts SnapshotArtifacts `json:"artifacts,omitempty"`
}

// SnapshotComponent describes a component in a Snapshot.
type SnapshotComponent struct {
	// Name is the name of the component.
	Name string `json:"name"`

	// Version is the component version. Only required if multiple versions of the same Component are in the Snapshot.
	// +optional
	Version string `json:"version,omitempty"`

	// ContainerImage is the container image to use when deploying the component, as part of a Snapshot.
	ContainerImage string `json:"containerImage"`

	// Source describes the Component source.
	// Optional.
	// +optional
	Source *SnapshotComponentSource `json:"source,omitempty"`
}

// SnapshotComponentSource describes the source of a component in a Snapshot.
// It mirrors ComponentSource without the transition rule that prevents a
// component source URL from changing. Snapshot components are array items, so
// Kubernetes cannot correlate their old and new values for that rule.
type SnapshotComponentSource struct {
	// Git repository URL for the component.
	// Required.
	// +required
	// +kubebuilder:validation:MaxLength=2048
	// +kubebuilder:validation:XValidation:rule="self.startsWith('https://')",message="git repository URL can't be empty and must use https"
	GitURL string `json:"url"`

	// Resolved commit SHA used to build the component image in this Snapshot.
	// Optional for compatibility with Snapshots that do not include source details.
	// +optional
	Commit string `json:"commit,omitempty"`

	// Dockerfile path for all versions, unless explicitly specified for a version.
	// Used only when sending a PR with build pipeline configuration was requested via 'spec.actions.create-pipeline-configuration-pr'.
	// Default: "Dockerfile"
	// Optional.
	DockerfilePath string `json:"dockerfilePath,omitempty"`

	// List of all versions for this component.
	// Optional.
	Versions []ComponentVersion `json:"versions,omitempty"`
}

// SnapshotArtifacts is a placeholder section for 'artifact links' we want to maintain to other AppStudio resources.
//
// For example: here I'm imagining we might want to keep track of container image <=> (source code repo, commit sha) links,
// Which might be useful to present to the user within the UI.
type SnapshotArtifacts struct {
	// NOTE: This field (and struct) are placeholders.
	// - Until this API is stabilized, consumers of the API may store any unstructured JSON/YAML data here,
	//   but no backwards compatibility will be preserved.
	UnstableFields *apiextensionsv1.JSON `json:"unstableFields,omitempty"`
}

// SnapshotStatus defines the observed state of Snapshot.
type SnapshotStatus struct {
	// Conditions represent the latest available observations for the Snapshot.
	// +optional
	Conditions []metav1.Condition `json:"conditions"`

	// ParentSnapshots contains a map of ComponentGroups that are parents of the
	// ComponentGroup for which the snapshot was created and their corresponding
	// snapshots.
	ParentSnapshots map[string]ParentSnapshotData `json:"parentSnapshots,omitempty"`
}

// ParentSnapshotData describes a parent Snapshot creation result.
type ParentSnapshotData struct {
	// Name of the parent snapshot.
	// +optional
	Name string `json:"name,omitempty"`

	// Whether the Snapshot has been created.
	Created bool `json:"created"`

	// If the snapshot could not be created, this will contain an error string.
	// If it was created, this will contain a success message.
	// +optional
	Message string `json:"err,omitempty"`
}

//+kubebuilder:object:root=true
//+kubebuilder:subresource:status

// Snapshot is the Schema for the snapshots API.
// +kubebuilder:resource:path=snapshots
type Snapshot struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   SnapshotSpec   `json:"spec,omitempty"`
	Status SnapshotStatus `json:"status,omitempty"`
}

//+kubebuilder:object:root=true

// SnapshotList contains a list of Snapshot.
type SnapshotList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Snapshot `json:"items"`
}

func init() {
	SchemeBuilder.Register(&Snapshot{}, &SnapshotList{})
}
