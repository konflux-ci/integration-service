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

// TODO: this entire package can be removed when we remove support for the old apiGroup
package conversion

import (
	newapi "github.com/konflux-ci/application-api/api/konflux/v1alpha1"
	oldapi "github.com/konflux-ci/application-api/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

const (
	// KonfluxAPIGroup is the new apiGroup for Snapshots.
	KonfluxAPIGroup = "konflux-ci.dev"
	// konfluxSnapshotAPIVersion is the apiVersion stamped on canonical Snapshots that originate
	// from the konflux-ci.dev apiGroup so that writes can be routed back to the correct kind.
	konfluxSnapshotAPIVersion = "konflux-ci.dev/v1alpha1"
	// snapshotKind is the Kind used in the Snapshot TypeMeta.
	snapshotKind = "Snapshot"
)

// IsKonfluxSnapshot returns true when the canonical (appstudio.redhat.com) Snapshot object is
// tagged, via its TypeMeta, as originating from the konflux-ci.dev apiGroup. An empty/absent
// TypeMeta group is treated as appstudio.redhat.com (back-compat safe).
func IsKonfluxSnapshot(s *oldapi.Snapshot) bool {
	if s == nil {
		return false
	}
	return schema.FromAPIVersionAndKind(s.APIVersion, s.Kind).Group == KonfluxAPIGroup
}

// ConvertSnapshotNewToOld converts a konflux-ci.dev Snapshot to the canonical
// appstudio.redhat.com Snapshot type used internally, tagging its origin via TypeMeta.
func ConvertSnapshotNewToOld(src newapi.Snapshot) oldapi.Snapshot {
	dst := oldapi.Snapshot{
		TypeMeta: metav1.TypeMeta{
			APIVersion: konfluxSnapshotAPIVersion,
			Kind:       snapshotKind,
		},
		ObjectMeta: *src.ObjectMeta.DeepCopy(),
		Spec: oldapi.SnapshotSpec{
			Application:        src.Spec.Application,
			ComponentGroup:     src.Spec.ComponentGroup,
			DisplayName:        src.Spec.DisplayName,
			DisplayDescription: src.Spec.DisplayDescription,
			Components:         convertSnapshotComponentsNewToOld(src.Spec.Components),
			Artifacts:          convertSnapshotArtifactsNewToOld(src.Spec.Artifacts),
		},
		Status: oldapi.SnapshotStatus{
			Conditions:      src.Status.DeepCopy().Conditions,
			ParentSnapshots: convertParentSnapshotsNewToOld(src.Status.ParentSnapshots),
		},
	}
	return dst
}

// ConvertSnapshotOldToNew converts the canonical appstudio.redhat.com Snapshot type to a
// konflux-ci.dev Snapshot, used when writing (patch/create/delete) to the new apiGroup.
func ConvertSnapshotOldToNew(src oldapi.Snapshot) newapi.Snapshot {
	dst := newapi.Snapshot{
		TypeMeta: metav1.TypeMeta{
			APIVersion: konfluxSnapshotAPIVersion,
			Kind:       snapshotKind,
		},
		ObjectMeta: *src.ObjectMeta.DeepCopy(),
		Spec: newapi.SnapshotSpec{
			Application:        src.Spec.Application,
			ComponentGroup:     src.Spec.ComponentGroup,
			DisplayName:        src.Spec.DisplayName,
			DisplayDescription: src.Spec.DisplayDescription,
			Components:         convertSnapshotComponentsOldToNew(src.Spec.Components),
			Artifacts:          convertSnapshotArtifactsOldToNew(src.Spec.Artifacts),
		},
		Status: newapi.SnapshotStatus{
			Conditions:      src.Status.DeepCopy().Conditions,
			ParentSnapshots: convertParentSnapshotsOldToNew(src.Status.ParentSnapshots),
		},
	}
	return dst
}

// ConvertSnapshotListNewToOld converts a slice of konflux-ci.dev Snapshots to canonical ones.
func ConvertSnapshotListNewToOld(src []newapi.Snapshot) []oldapi.Snapshot {
	if src == nil {
		return nil
	}
	out := make([]oldapi.Snapshot, len(src))
	for i := range src {
		out[i] = ConvertSnapshotNewToOld(src[i])
	}
	return out
}

// --- Spec helpers ---

func convertSnapshotComponentsNewToOld(components []newapi.SnapshotComponent) []oldapi.SnapshotComponent {
	if components == nil {
		return nil
	}
	out := make([]oldapi.SnapshotComponent, len(components))
	for i, c := range components {
		out[i] = oldapi.SnapshotComponent{
			Name:           c.Name,
			Version:        c.Version,
			ContainerImage: c.ContainerImage,
			Source:         convertSnapshotComponentSourceNewToOld(c.Source),
		}
	}
	return out
}

func convertSnapshotComponentsOldToNew(components []oldapi.SnapshotComponent) []newapi.SnapshotComponent {
	if components == nil {
		return nil
	}
	out := make([]newapi.SnapshotComponent, len(components))
	for i, c := range components {
		out[i] = newapi.SnapshotComponent{
			Name:           c.Name,
			Version:        c.Version,
			ContainerImage: c.ContainerImage,
			Source:         convertSnapshotComponentSourceOldToNew(c.Source),
		}
	}
	return out
}

// convertSnapshotComponentSourceNewToOld maps the konflux SnapshotComponentSource (a pointer with a
// flattened schema) onto the canonical appstudio ComponentSource (value, union with a GitSource).
func convertSnapshotComponentSourceNewToOld(src *newapi.SnapshotComponentSource) oldapi.ComponentSource {
	if src == nil {
		return oldapi.ComponentSource{}
	}
	return oldapi.ComponentSource{
		ComponentSourceUnion: oldapi.ComponentSourceUnion{
			GitSource: &oldapi.GitSource{
				URL:      src.GitURL,
				Revision: src.Commit,
			},
			GitURL:        src.GitURL,
			DockerfileURI: src.DockerfilePath,
			Versions:      convertComponentVersionsNewToOld(src.Versions),
		},
	}
}

// convertSnapshotComponentSourceOldToNew maps the canonical appstudio ComponentSource back to the
// konflux SnapshotComponentSource. Returns nil when there is no meaningful source data to carry.
func convertSnapshotComponentSourceOldToNew(src oldapi.ComponentSource) *newapi.SnapshotComponentSource {
	dst := &newapi.SnapshotComponentSource{
		GitURL:         src.GitURL,
		DockerfilePath: src.DockerfileURI,
		Versions:       convertComponentVersionsOldToNew(src.Versions),
	}
	if src.GitSource != nil {
		if dst.GitURL == "" {
			dst.GitURL = src.GitSource.URL
		}
		dst.Commit = src.GitSource.Revision
	}
	if dst.GitURL == "" && dst.Commit == "" && dst.DockerfilePath == "" && dst.Versions == nil {
		return nil
	}
	return dst
}

func convertComponentVersionsNewToOld(versions []newapi.ComponentVersion) []oldapi.ComponentVersion {
	if versions == nil {
		return nil
	}
	out := make([]oldapi.ComponentVersion, len(versions))
	for i, v := range versions {
		out[i] = oldapi.ComponentVersion{
			BuildPipeline: convertBuildPipelineNewToOld(v.BuildPipeline),
			Context:       v.Context,
			DockerfileURI: v.DockerfilePath,
			Name:          v.Name,
			Revision:      v.Revision,
			SkipBuilds:    v.SkipBuilds,
		}
	}
	return out
}

func convertComponentVersionsOldToNew(versions []oldapi.ComponentVersion) []newapi.ComponentVersion {
	if versions == nil {
		return nil
	}
	out := make([]newapi.ComponentVersion, len(versions))
	for i, v := range versions {
		out[i] = newapi.ComponentVersion{
			BuildPipeline:  convertBuildPipelineOldToNew(v.BuildPipeline),
			Context:        v.Context,
			DockerfilePath: v.DockerfileURI,
			Name:           v.Name,
			Revision:       v.Revision,
			SkipBuilds:     v.SkipBuilds,
		}
	}
	return out
}

func convertBuildPipelineOldToNew(src *oldapi.ComponentBuildPipeline) *newapi.ComponentBuildPipeline {
	if src == nil {
		return nil
	}
	return &newapi.ComponentBuildPipeline{
		PullAndPush: convertPipelineDefOldToNew(src.PullAndPush),
		Pull:        convertPipelineDefOldToNew(src.Pull),
		Push:        convertPipelineDefOldToNew(src.Push),
	}
}

func convertPipelineDefOldToNew(src *oldapi.PipelineDefinition) *newapi.PipelineDefinition {
	if src == nil {
		return nil
	}
	return &newapi.PipelineDefinition{
		PipelineRefGit:         convertPipelineRefGitOldToNew(src.PipelineRefGit),
		PipelineRefName:        src.PipelineRefName,
		PipelineSpecFromBundle: convertPipelineSpecBundleOldToNew(src.PipelineSpecFromBundle),
	}
}

func convertPipelineRefGitOldToNew(src *oldapi.PipelineRefGit) *newapi.PipelineRefGit {
	if src == nil {
		return nil
	}
	return &newapi.PipelineRefGit{
		PathInRepo: src.PathInRepo,
		Revision:   src.Revision,
		Url:        src.Url,
	}
}

func convertPipelineSpecBundleOldToNew(src *oldapi.PipelineSpecFromBundle) *newapi.PipelineSpecFromBundle {
	if src == nil {
		return nil
	}
	return &newapi.PipelineSpecFromBundle{
		Bundle: src.Bundle,
		Name:   src.Name,
	}
}

func convertSnapshotArtifactsNewToOld(src newapi.SnapshotArtifacts) oldapi.SnapshotArtifacts {
	dst := oldapi.SnapshotArtifacts{}
	if src.UnstableFields != nil {
		dst.UnstableFields = src.UnstableFields.DeepCopy()
	}
	return dst
}

func convertSnapshotArtifactsOldToNew(src oldapi.SnapshotArtifacts) newapi.SnapshotArtifacts {
	dst := newapi.SnapshotArtifacts{}
	if src.UnstableFields != nil {
		dst.UnstableFields = src.UnstableFields.DeepCopy()
	}
	return dst
}

// --- Status helpers ---

func convertParentSnapshotsNewToOld(src map[string]newapi.ParentSnapshotData) map[string]oldapi.ParentSnapshotData {
	if src == nil {
		return nil
	}
	out := make(map[string]oldapi.ParentSnapshotData, len(src))
	for k, v := range src {
		out[k] = oldapi.ParentSnapshotData{
			Name:    v.Name,
			Created: v.Created,
			Message: v.Message,
		}
	}
	return out
}

func convertParentSnapshotsOldToNew(src map[string]oldapi.ParentSnapshotData) map[string]newapi.ParentSnapshotData {
	if src == nil {
		return nil
	}
	out := make(map[string]newapi.ParentSnapshotData, len(src))
	for k, v := range src {
		out[k] = newapi.ParentSnapshotData{
			Name:    v.Name,
			Created: v.Created,
			Message: v.Message,
		}
	}
	return out
}
