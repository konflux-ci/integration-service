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

package conversion

import (
	newapi "github.com/konflux-ci/application-api/api/konflux/v1alpha1"
	oldapi "github.com/konflux-ci/application-api/api/v1alpha1"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

var _ = Describe("Snapshot conversion", func() {
	// canonicalSnapshot returns an appstudio.redhat.com Snapshot whose Source only uses fields
	// that round-trip cleanly between the two schemas.
	canonicalSnapshot := func() oldapi.Snapshot {
		return oldapi.Snapshot{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "my-snapshot",
				Namespace: "default",
				Labels:    map[string]string{"test-label": "value"},
			},
			Spec: oldapi.SnapshotSpec{
				Application:        "my-app",
				ComponentGroup:     "my-cg",
				DisplayName:        "display",
				DisplayDescription: "description",
				Components: []oldapi.SnapshotComponent{
					{
						Name:           "comp-a",
						Version:        "v1",
						ContainerImage: "quay.io/org/image@sha256:abc",
						Source: oldapi.ComponentSource{
							ComponentSourceUnion: oldapi.ComponentSourceUnion{
								GitSource: &oldapi.GitSource{
									URL:      "https://github.com/org/repo",
									Revision: "deadbeef",
								},
								GitURL:        "https://github.com/org/repo",
								DockerfileURI: "docker/Dockerfile",
							},
						},
					},
				},
			},
			Status: oldapi.SnapshotStatus{
				Conditions: []metav1.Condition{
					{Type: "Test", Status: metav1.ConditionTrue, Reason: "Passed", Message: "ok"},
				},
				ParentSnapshots: map[string]oldapi.ParentSnapshotData{
					"parent-cg": {Name: "parent-snap", Created: true, Message: "done"},
				},
			},
		}
	}

	Describe("ConvertSnapshotNewToOld", func() {
		It("tags the canonical object with the konflux-ci.dev TypeMeta", func() {
			src := newapi.Snapshot{
				ObjectMeta: metav1.ObjectMeta{Name: "snap", Namespace: "ns"},
			}
			dst := ConvertSnapshotNewToOld(src)
			Expect(dst.APIVersion).To(Equal("konflux-ci.dev/v1alpha1"))
			Expect(dst.Kind).To(Equal("Snapshot"))
			Expect(IsKonfluxSnapshot(&dst)).To(BeTrue())
		})

		It("copies spec and status fields, including the component source", func() {
			src := newapi.Snapshot{
				ObjectMeta: metav1.ObjectMeta{Name: "snap", Namespace: "ns"},
				Spec: newapi.SnapshotSpec{
					Application:    "app",
					ComponentGroup: "cg",
					Components: []newapi.SnapshotComponent{
						{
							Name:           "comp",
							ContainerImage: "img@sha256:abc",
							Source: &newapi.SnapshotComponentSource{
								GitURL:         "https://github.com/org/repo",
								Commit:         "deadbeef",
								DockerfilePath: "docker/Dockerfile",
							},
						},
					},
				},
				Status: newapi.SnapshotStatus{
					ParentSnapshots: map[string]newapi.ParentSnapshotData{
						"cg": {Name: "p", Created: true, Message: "m"},
					},
				},
			}
			dst := ConvertSnapshotNewToOld(src)
			Expect(dst.Spec.Application).To(Equal("app"))
			Expect(dst.Spec.ComponentGroup).To(Equal("cg"))
			Expect(dst.Spec.Components).To(HaveLen(1))
			Expect(dst.Spec.Components[0].Source.GitURL).To(Equal("https://github.com/org/repo"))
			Expect(dst.Spec.Components[0].Source.GitSource).ToNot(BeNil())
			Expect(dst.Spec.Components[0].Source.GitSource.Revision).To(Equal("deadbeef"))
			Expect(dst.Spec.Components[0].Source.DockerfileURI).To(Equal("docker/Dockerfile"))
			Expect(dst.Status.ParentSnapshots).To(HaveKey("cg"))
			Expect(dst.Status.ParentSnapshots["cg"].Created).To(BeTrue())
		})
	})

	Describe("IsKonfluxSnapshot", func() {
		It("returns false for a nil Snapshot", func() {
			Expect(IsKonfluxSnapshot(nil)).To(BeFalse())
		})

		It("returns false for an untagged (appstudio) Snapshot", func() {
			s := canonicalSnapshot()
			Expect(IsKonfluxSnapshot(&s)).To(BeFalse())
		})

		It("returns true for a konflux-tagged Snapshot", func() {
			s := canonicalSnapshot()
			s.APIVersion = "konflux-ci.dev/v1alpha1"
			s.Kind = "Snapshot"
			Expect(IsKonfluxSnapshot(&s)).To(BeTrue())
		})
	})

	Describe("round-trip old -> new -> old", func() {
		It("preserves ObjectMeta, Spec and Status", func() {
			original := canonicalSnapshot()
			roundTripped := ConvertSnapshotNewToOld(ConvertSnapshotOldToNew(original))

			// The round-trip stamps the konflux TypeMeta; clear it before comparing the rest.
			roundTripped.TypeMeta = original.TypeMeta
			Expect(roundTripped.ObjectMeta).To(Equal(original.ObjectMeta))
			Expect(roundTripped.Spec.Application).To(Equal(original.Spec.Application))
			Expect(roundTripped.Spec.ComponentGroup).To(Equal(original.Spec.ComponentGroup))
			Expect(roundTripped.Spec.DisplayName).To(Equal(original.Spec.DisplayName))
			Expect(roundTripped.Spec.Components).To(HaveLen(1))
			Expect(roundTripped.Spec.Components[0].Name).To(Equal("comp-a"))
			Expect(roundTripped.Spec.Components[0].ContainerImage).To(Equal("quay.io/org/image@sha256:abc"))
			Expect(roundTripped.Spec.Components[0].Source.GitURL).To(Equal("https://github.com/org/repo"))
			Expect(roundTripped.Spec.Components[0].Source.GitSource.Revision).To(Equal("deadbeef"))
			Expect(roundTripped.Spec.Components[0].Source.DockerfileURI).To(Equal("docker/Dockerfile"))
			Expect(roundTripped.Status).To(Equal(original.Status))
		})
	})

	Describe("component versions and build pipeline conversion", func() {
		// oldSource builds an appstudio ComponentSource that exercises every nested
		// conversion helper (versions, build pipeline, pipeline definitions).
		oldSource := func() oldapi.ComponentSource {
			return oldapi.ComponentSource{
				ComponentSourceUnion: oldapi.ComponentSourceUnion{
					GitSource:     &oldapi.GitSource{URL: "https://github.com/org/repo", Revision: "deadbeef"},
					GitURL:        "https://github.com/org/repo",
					DockerfileURI: "docker/Dockerfile",
					Versions: []oldapi.ComponentVersion{
						{
							Name:          "v1",
							Context:       "ctx",
							Revision:      "main",
							DockerfileURI: "v1/Dockerfile",
							SkipBuilds:    true,
							BuildPipeline: &oldapi.ComponentBuildPipeline{
								PullAndPush: &oldapi.PipelineDefinition{
									PipelineRefName: "pap",
									PipelineRefGit: &oldapi.PipelineRefGit{
										PathInRepo: "pipeline/push.yaml",
										Revision:   "main",
										Url:        "https://github.com/org/pipelines",
									},
								},
								Pull: &oldapi.PipelineDefinition{
									PipelineSpecFromBundle: &oldapi.PipelineSpecFromBundle{
										Bundle: "quay.io/org/bundle:latest",
										Name:   "pull-pipeline",
									},
								},
								Push: &oldapi.PipelineDefinition{PipelineRefName: "push"},
							},
						},
					},
				},
			}
		}

		It("round-trips nested versions and build pipeline definitions", func() {
			newSrc := convertSnapshotComponentSourceOldToNew(oldSource())
			Expect(newSrc).ToNot(BeNil())
			Expect(newSrc.Versions).To(HaveLen(1))
			v := newSrc.Versions[0]
			Expect(v.Name).To(Equal("v1"))
			Expect(v.Context).To(Equal("ctx"))
			Expect(v.DockerfilePath).To(Equal("v1/Dockerfile"))
			Expect(v.SkipBuilds).To(BeTrue())
			Expect(v.BuildPipeline).ToNot(BeNil())
			Expect(v.BuildPipeline.PullAndPush.PipelineRefName).To(Equal("pap"))
			Expect(v.BuildPipeline.PullAndPush.PipelineRefGit.PathInRepo).To(Equal("pipeline/push.yaml"))
			Expect(v.BuildPipeline.PullAndPush.PipelineRefGit.Url).To(Equal("https://github.com/org/pipelines"))
			Expect(v.BuildPipeline.Pull.PipelineSpecFromBundle.Bundle).To(Equal("quay.io/org/bundle:latest"))
			Expect(v.BuildPipeline.Pull.PipelineSpecFromBundle.Name).To(Equal("pull-pipeline"))
			Expect(v.BuildPipeline.Push.PipelineRefName).To(Equal("push"))

			// Convert back to old and confirm nested values survive.
			backToOld := convertSnapshotComponentSourceNewToOld(newSrc)
			Expect(backToOld.Versions).To(HaveLen(1))
			oldV := backToOld.Versions[0]
			Expect(oldV.DockerfileURI).To(Equal("v1/Dockerfile"))
			Expect(oldV.SkipBuilds).To(BeTrue())
			Expect(oldV.BuildPipeline.PullAndPush.PipelineRefGit.Url).To(Equal("https://github.com/org/pipelines"))
			Expect(oldV.BuildPipeline.Pull.PipelineSpecFromBundle.Name).To(Equal("pull-pipeline"))
		})

		It("returns nil for an empty component source (old -> new)", func() {
			Expect(convertSnapshotComponentSourceOldToNew(oldapi.ComponentSource{})).To(BeNil())
		})

		It("returns an empty component source for a nil source (new -> old)", func() {
			Expect(convertSnapshotComponentSourceNewToOld(nil)).To(Equal(oldapi.ComponentSource{}))
		})

		It("falls back to GitSource URL when the flattened GitURL is empty", func() {
			src := oldapi.ComponentSource{
				ComponentSourceUnion: oldapi.ComponentSourceUnion{
					GitSource: &oldapi.GitSource{URL: "https://github.com/org/fallback", Revision: "abc123"},
				},
			}
			converted := convertSnapshotComponentSourceOldToNew(src)
			Expect(converted).ToNot(BeNil())
			Expect(converted.GitURL).To(Equal("https://github.com/org/fallback"))
			Expect(converted.Commit).To(Equal("abc123"))
		})

		It("returns nil versions for nil input in both directions", func() {
			Expect(convertComponentVersionsOldToNew(nil)).To(BeNil())
			Expect(convertComponentVersionsNewToOld(nil)).To(BeNil())
		})

		It("returns nil components for nil input in both directions", func() {
			Expect(convertSnapshotComponentsOldToNew(nil)).To(BeNil())
			Expect(convertSnapshotComponentsNewToOld(nil)).To(BeNil())
		})

		It("returns nil build pipeline and definitions for nil input", func() {
			Expect(convertBuildPipelineOldToNew(nil)).To(BeNil())
			Expect(convertPipelineDefOldToNew(nil)).To(BeNil())
			Expect(convertPipelineRefGitOldToNew(nil)).To(BeNil())
			Expect(convertPipelineSpecBundleOldToNew(nil)).To(BeNil())
		})
	})

	Describe("artifacts and parent snapshot conversion", func() {
		It("deep-copies UnstableFields in both directions", func() {
			raw := &apiextensionsv1.JSON{Raw: []byte(`{"key":"value"}`)}

			oldArtifacts := convertSnapshotArtifactsNewToOld(newapi.SnapshotArtifacts{UnstableFields: raw})
			Expect(oldArtifacts.UnstableFields).ToNot(BeNil())
			Expect(oldArtifacts.UnstableFields.Raw).To(Equal(raw.Raw))

			newArtifacts := convertSnapshotArtifactsOldToNew(oldapi.SnapshotArtifacts{UnstableFields: raw})
			Expect(newArtifacts.UnstableFields).ToNot(BeNil())
			Expect(newArtifacts.UnstableFields.Raw).To(Equal(raw.Raw))
		})

		It("leaves UnstableFields nil when absent", func() {
			Expect(convertSnapshotArtifactsNewToOld(newapi.SnapshotArtifacts{}).UnstableFields).To(BeNil())
			Expect(convertSnapshotArtifactsOldToNew(oldapi.SnapshotArtifacts{}).UnstableFields).To(BeNil())
		})

		It("returns nil parent snapshots for nil input in both directions", func() {
			Expect(convertParentSnapshotsOldToNew(nil)).To(BeNil())
			Expect(convertParentSnapshotsNewToOld(nil)).To(BeNil())
		})
	})

	Describe("ConvertSnapshotListNewToOld", func() {
		It("returns nil for a nil slice", func() {
			Expect(ConvertSnapshotListNewToOld(nil)).To(BeNil())
		})

		It("converts and tags each element", func() {
			list := []newapi.Snapshot{
				{ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "ns"}},
				{ObjectMeta: metav1.ObjectMeta{Name: "b", Namespace: "ns"}},
			}
			out := ConvertSnapshotListNewToOld(list)
			Expect(out).To(HaveLen(2))
			for i := range out {
				Expect(IsKonfluxSnapshot(&out[i])).To(BeTrue())
			}
		})
	})
})
