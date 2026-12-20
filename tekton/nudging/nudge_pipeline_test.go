/*
Copyright 2025 Red Hat Inc.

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

package nudging_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	applicationapiv1alpha1 "github.com/konflux-ci/application-api/api/v1alpha1"
	tektonconsts "github.com/konflux-ci/integration-service/tekton/consts"
	nudging "github.com/konflux-ci/integration-service/tekton/nudging"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	tektonv1 "github.com/tektoncd/pipeline/pkg/apis/pipeline/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// nudgeTestScheme builds a runtime.Scheme containing the types needed by the
// nudge pipeline tests (core, Tekton, Application API).
func nudgeTestScheme() *runtime.Scheme {
	s := runtime.NewScheme()
	Expect(corev1.AddToScheme(s)).To(Succeed())
	Expect(tektonv1.AddToScheme(s)).To(Succeed())
	Expect(applicationapiv1alpha1.AddToScheme(s)).To(Succeed())
	return s
}

// nudgeBuildPLR returns a minimal build PipelineRun with the given results and
// annotations, suitable for passing to ExtractBuildResultForNudging.
func nudgeBuildPLR(name string, results []tektonv1.PipelineRunResult, annotations map[string]string) *tektonv1.PipelineRun {
	return &tektonv1.PipelineRun{
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Namespace:   "default",
			Annotations: annotations,
		},
		Status: tektonv1.PipelineRunStatus{
			PipelineRunStatusFields: tektonv1.PipelineRunStatusFields{
				Results: results,
			},
		},
	}
}

// nudgeSampleComponent returns a Component with optional annotations.
func nudgeSampleComponent(name, namespace string, annotations map[string]string) *applicationapiv1alpha1.Component {
	return &applicationapiv1alpha1.Component{
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Namespace:   namespace,
			Annotations: annotations,
		},
		Spec: applicationapiv1alpha1.ComponentSpec{
			ComponentName: name,
			Application:   "test-app",
		},
	}
}

var _ = Describe("Nudge Pipeline", func() {

	// ------------------------------------------------------------------
	// ExtractBuildResultForNudging
	// ------------------------------------------------------------------
	Describe("ExtractBuildResultForNudging", func() {
		var component *applicationapiv1alpha1.Component

		BeforeEach(func() {
			component = nudgeSampleComponent("my-component", "default", nil)
		})

		It("extracts IMAGE_URL and IMAGE_DIGEST from PLR results (happy path)", func() {
			plr := nudgeBuildPLR("build-plr-1", []tektonv1.PipelineRunResult{
				{Name: tektonconsts.PipelineRunImageUrlParamName, Value: tektonv1.ParamValue{Type: tektonv1.ParamTypeString, StringVal: "quay.io/org/repo:v1.0"}},
				{Name: tektonconsts.PipelineRunImageDigestParamName, Value: tektonv1.ParamValue{Type: tektonv1.ParamTypeString, StringVal: "sha256:abc123"}},
			}, nil)

			result, err := nudging.ExtractBuildResultForNudging(plr, component)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.BuiltImageRepository).To(Equal("quay.io/org/repo"))
			Expect(result.BuiltImageTag).To(Equal("v1.0"))
			Expect(result.Digest).To(Equal("sha256:abc123"))
			Expect(result.SourceComponentName).To(Equal("my-component"))
		})

		It("handles IMAGE_URL without a tag", func() {
			plr := nudgeBuildPLR("build-plr-notag", []tektonv1.PipelineRunResult{
				{Name: tektonconsts.PipelineRunImageUrlParamName, Value: tektonv1.ParamValue{Type: tektonv1.ParamTypeString, StringVal: "quay.io/org/repo"}},
				{Name: tektonconsts.PipelineRunImageDigestParamName, Value: tektonv1.ParamValue{Type: tektonv1.ParamTypeString, StringVal: "sha256:def456"}},
			}, nil)

			result, err := nudging.ExtractBuildResultForNudging(plr, component)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.BuiltImageRepository).To(Equal("quay.io/org/repo"))
			Expect(result.BuiltImageTag).To(BeEmpty())
		})

		It("returns an error when IMAGE_URL is missing", func() {
			plr := nudgeBuildPLR("build-plr-nourl", []tektonv1.PipelineRunResult{
				{Name: tektonconsts.PipelineRunImageDigestParamName, Value: tektonv1.ParamValue{Type: tektonv1.ParamTypeString, StringVal: "sha256:abc123"}},
			}, nil)

			_, err := nudging.ExtractBuildResultForNudging(plr, component)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("IMAGE_URL"))
		})

		It("returns an error when IMAGE_DIGEST is missing", func() {
			plr := nudgeBuildPLR("build-plr-nodigest", []tektonv1.PipelineRunResult{
				{Name: tektonconsts.PipelineRunImageUrlParamName, Value: tektonv1.ParamValue{Type: tektonv1.ParamTypeString, StringVal: "quay.io/org/repo:v1"}},
			}, nil)

			_, err := nudging.ExtractBuildResultForNudging(plr, component)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("IMAGE_DIGEST"))
		})

		It("uses DefaultNudgeFiles when nudge-files annotation is absent", func() {
			plr := nudgeBuildPLR("build-plr-defaults", []tektonv1.PipelineRunResult{
				{Name: tektonconsts.PipelineRunImageUrlParamName, Value: tektonv1.ParamValue{Type: tektonv1.ParamTypeString, StringVal: "quay.io/org/repo:latest"}},
				{Name: tektonconsts.PipelineRunImageDigestParamName, Value: tektonv1.ParamValue{Type: tektonv1.ParamTypeString, StringVal: "sha256:aaa"}},
			}, nil)

			result, err := nudging.ExtractBuildResultForNudging(plr, component)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.FileMatches).To(Equal(tektonconsts.DefaultNudgeFiles))
		})

		It("uses the nudge-files annotation when present", func() {
			plr := nudgeBuildPLR("build-plr-custom-files", []tektonv1.PipelineRunResult{
				{Name: tektonconsts.PipelineRunImageUrlParamName, Value: tektonv1.ParamValue{Type: tektonv1.ParamTypeString, StringVal: "quay.io/org/repo:latest"}},
				{Name: tektonconsts.PipelineRunImageDigestParamName, Value: tektonv1.ParamValue{Type: tektonv1.ParamTypeString, StringVal: "sha256:bbb"}},
			}, map[string]string{
				tektonconsts.NudgeFilesAnnotation: ".*\\.yaml",
			})

			result, err := nudging.ExtractBuildResultForNudging(plr, component)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.FileMatches).To(Equal(".*\\.yaml"))
		})

		It("reads the git-repo-at-sha annotation", func() {
			plr := nudgeBuildPLR("build-plr-sha", []tektonv1.PipelineRunResult{
				{Name: tektonconsts.PipelineRunImageUrlParamName, Value: tektonv1.ParamValue{Type: tektonv1.ParamTypeString, StringVal: "quay.io/org/repo:tag"}},
				{Name: tektonconsts.PipelineRunImageDigestParamName, Value: tektonv1.ParamValue{Type: tektonv1.ParamTypeString, StringVal: "sha256:ccc"}},
			}, map[string]string{
				tektonconsts.GitRepoAtShaAnnotation: "https://github.com/org/repo/commit/abc123def456abc123def456abc123def456abcd",
			})

			result, err := nudging.ExtractBuildResultForNudging(plr, component)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.GitRepoAtShaLink).To(Equal("https://github.com/org/repo/commit/abc123def456abc123def456abc123def456abcd"))
		})
	})

	// ------------------------------------------------------------------
	// GenerateRenovateConfig
	// ------------------------------------------------------------------
	Describe("GenerateRenovateConfig", func() {
		var (
			target      nudging.NudgeTarget
			buildResult *nudging.NudgeBuildResult
		)

		BeforeEach(func() {
			target = nudging.NudgeTarget{
				ComponentName: "target-comp",
				GitProvider:   "github",
				Username:      "test-user",
				GitAuthor:     "Test User <test@example.com>",
				Token:         "ghp_fake",
				Endpoint:      "https://api.github.com",
				Repositories:  []nudging.RenovateRepository{{Repository: "org/downstream"}},
			}
			buildResult = &nudging.NudgeBuildResult{
				BuiltImageRepository: "quay.io/org/image",
				BuiltImageTag:        "latest",
				Digest:               "sha256:abcdef",
				FileMatches:          ".*Dockerfile.*, .*.yaml",
				SourceComponentName:  "source-comp",
				GitRepoAtShaLink:     "https://github.com/org/repo/commit/aabbccddaabbccddaabbccddaabbccddaabbccdd",
			}
		})

		It("builds custom managers with correct regex match strings", func() {
			config := nudging.GenerateRenovateConfig(target, buildResult, false)

			Expect(config.CustomManagers).To(HaveLen(1))
			cm := config.CustomManagers[0]
			Expect(cm.CustomType).To(Equal("regex"))
			Expect(cm.DatasourceTemplate).To(Equal("docker"))
			Expect(cm.CurrentValueTemplate).To(Equal("latest"))
			Expect(cm.DepNameTemplate).To(Equal("quay.io/org/image"))
			Expect(cm.MatchStrings).To(HaveLen(1))
			Expect(cm.MatchStrings[0]).To(ContainSubstring(`quay\.io/org/image`))
			Expect(cm.MatchStrings[0]).To(ContainSubstring("(?<currentDigest>sha256:[a-f0-9]+)"))
		})

		It("produces file match parts by splitting on comma", func() {
			config := nudging.GenerateRenovateConfig(target, buildResult, false)

			Expect(config.CustomManagers[0].FileMatch).To(ConsistOf(".*Dockerfile.*", ".*.yaml"))
		})

		It("starts packageRules with DisableAll then an enable rule", func() {
			config := nudging.GenerateRenovateConfig(target, buildResult, false)

			Expect(config.PackageRules).To(HaveLen(2))
			Expect(config.PackageRules[0]).To(Equal(nudging.DisableAllPackageRules))
			Expect(config.PackageRules[1].Enabled).To(BeTrue())
			Expect(config.PackageRules[1].MatchPackageNames).To(ContainElement("quay.io/org/image"))
			Expect(config.PackageRules[1].RecreateWhen).To(Equal("always"))
		})

		It("sets branch naming with component prefix when simpleBranchName is false", func() {
			config := nudging.GenerateRenovateConfig(target, buildResult, false)

			enableRule := config.PackageRules[1]
			Expect(enableRule.BranchPrefix).To(Equal(tektonconsts.BranchPrefix))
			Expect(enableRule.AdditionalBranchPrefix).To(Equal("target-comp-"))
			Expect(enableRule.BranchTopic).To(Equal("source-comp"))
		})

		It("sets empty additional branch prefix when simpleBranchName is true", func() {
			config := nudging.GenerateRenovateConfig(target, buildResult, true)

			enableRule := config.PackageRules[1]
			Expect(enableRule.AdditionalBranchPrefix).To(BeEmpty())
		})

		It("includes DefaultRenovateLabel in labels", func() {
			config := nudging.GenerateRenovateConfig(target, buildResult, false)

			Expect(config.Labels).To(ContainElement(tektonconsts.DefaultRenovateLabel))
		})

		It("appends custom labels from CustomRenovateOptions", func() {
			target.ComponentCustomRenovateOptions = &nudging.CustomRenovateOptions{
				Labels: []string{"extra-label-1", "extra-label-2"},
			}
			config := nudging.GenerateRenovateConfig(target, buildResult, false)

			Expect(config.Labels).To(ContainElement(tektonconsts.DefaultRenovateLabel))
			Expect(config.Labels).To(ContainElement("extra-label-1"))
			Expect(config.Labels).To(ContainElement("extra-label-2"))
		})

		It("creates registry aliases for distribution repositories", func() {
			buildResult.DistributionRepositories = []string{
				"registry.access.redhat.com/org/image",
				"registry.redhat.io/org/image",
			}
			config := nudging.GenerateRenovateConfig(target, buildResult, false)

			Expect(config.RegistryAliases).To(HaveLen(2))
			Expect(config.RegistryAliases["registry.access.redhat.com/org/image"]).To(Equal("quay.io/org/image"))
			Expect(config.RegistryAliases["registry.redhat.io/org/image"]).To(Equal("quay.io/org/image"))

			// Distribution repos should also appear in matchStrings and matchPackageNames
			Expect(config.CustomManagers[0].MatchStrings).To(HaveLen(3))
			Expect(config.PackageRules[1].MatchPackageNames).To(HaveLen(3))
		})

		It("uses custom fileMatch from CustomRenovateOptions when provided", func() {
			target.ComponentCustomRenovateOptions = &nudging.CustomRenovateOptions{
				FileMatch: []string{"custom-dir/.*\\.yaml"},
			}
			config := nudging.GenerateRenovateConfig(target, buildResult, false)

			Expect(config.CustomManagers[0].FileMatch).To(Equal([]string{"custom-dir/.*\\.yaml"}))
		})

		It("propagates automerge settings from CustomRenovateOptions", func() {
			target.ComponentCustomRenovateOptions = &nudging.CustomRenovateOptions{
				Automerge:         true,
				PlatformAutomerge: true,
				IgnoreTests:       true,
				AutomergeType:     "pr",
			}
			config := nudging.GenerateRenovateConfig(target, buildResult, false)

			Expect(config.Automerge).To(BeTrue())
			Expect(config.PlatformAutomerge).To(BeTrue())
			Expect(config.IgnoreTests).To(BeTrue())
			Expect(config.AutomergeType).To(Equal("pr"))
		})

		It("propagates commit message settings from CustomRenovateOptions", func() {
			target.ComponentCustomRenovateOptions = &nudging.CustomRenovateOptions{
				CommitMessagePrefix: "chore(deps):",
				CommitMessageSuffix: "[skip-ci]",
			}
			config := nudging.GenerateRenovateConfig(target, buildResult, false)

			enableRule := config.PackageRules[1]
			Expect(enableRule.CommitMessagePrefix).To(Equal("chore(deps):"))
			Expect(enableRule.CommitMessageSuffix).To(Equal("[skip-ci]"))
		})

		It("sets static fields correctly", func() {
			config := nudging.GenerateRenovateConfig(target, buildResult, false)

			Expect(config.GitProvider).To(Equal("github"))
			Expect(config.Username).To(Equal("test-user"))
			Expect(config.Onboarding).To(BeFalse())
			Expect(config.RequireConfig).To(Equal("ignored"))
			Expect(config.EnabledManagers).To(Equal([]string{"custom.regex"}))
			Expect(config.ForkProcessing).To(Equal("enabled"))
			Expect(config.DependencyDashboard).To(BeFalse())
			Expect(config.DependencyDashboardTitle).To(Equal("konflux-nudge-unused-dependency-dashboard"))
			Expect(config.Extends).To(BeEmpty())
		})

		It("includes PRHeader and CommitBody with git-repo-at-sha link", func() {
			config := nudging.GenerateRenovateConfig(target, buildResult, false)

			enableRule := config.PackageRules[1]
			Expect(enableRule.PRHeader).To(ContainSubstring(buildResult.GitRepoAtShaLink))
			Expect(enableRule.CommitBody).To(ContainSubstring(buildResult.GitRepoAtShaLink))
			Expect(enableRule.CommitBody).To(ContainSubstring("Signed-off-by:"))
		})
	})

	Describe("GenerateBatchedRenovateConfig", func() {
		It("builds renovate config for three accumulated sources with batch branch prefix", func() {
			target := nudging.NudgeTarget{
				ComponentName: "downstream-comp",
				GitProvider:   "github",
				Username:      "user",
				GitAuthor:     "Author <author@example.com>",
				Token:         "token",
				Endpoint:      "https://github.com",
				Repositories:  []nudging.RenovateRepository{{Repository: "org/downstream"}},
			}
			entries := []nudging.BatchedRenovateEntry{
				{BuildResult: &nudging.NudgeBuildResult{
					BuiltImageRepository: "quay.io/ns/image-a", BuiltImageTag: "v1", Digest: "sha256:aaa",
					FileMatches: "Dockerfile", SourceComponentName: "source-a", GitRepoAtShaLink: "https://example.com/a",
				}},
				{BuildResult: &nudging.NudgeBuildResult{
					BuiltImageRepository: "quay.io/ns/image-b", BuiltImageTag: "v2", Digest: "sha256:bbb",
					FileMatches: "Containerfile, Dockerfile", SourceComponentName: "source-b", GitRepoAtShaLink: "https://example.com/b",
				}},
				{BuildResult: &nudging.NudgeBuildResult{
					BuiltImageRepository: "quay.io/ns/image-c", BuiltImageTag: "v3", Digest: "sha256:ccc",
					FileMatches: "Dockerfile", SourceComponentName: "source-c", GitRepoAtShaLink: "https://example.com/c",
				}},
			}

			config := nudging.GenerateBatchedRenovateConfig(target, target.ComponentName, entries)

			Expect(config.CustomManagers).To(HaveLen(3))
			Expect(config.PackageRules).To(HaveLen(4))
			Expect(config.PackageRules[0].Enabled).To(BeFalse())
			expectedBranchPrefix := tektonconsts.NudgeBatchBranchPrefix + target.ComponentName + "/"
			for i := 1; i <= 3; i++ {
				Expect(config.PackageRules[i].BranchPrefix).To(Equal(expectedBranchPrefix))
				Expect(config.PackageRules[i].GroupName).To(Equal("Component Update " + target.ComponentName))
				Expect(config.PackageRules[i].BranchTopic).To(Equal(target.ComponentName))
				Expect(config.PackageRules[i].CommitMessageTopic).To(Equal(entries[i-1].BuildResult.SourceComponentName))
			}
			for _, manager := range config.CustomManagers {
				Expect(manager.FileMatch).To(ConsistOf("Dockerfile", "Containerfile"))
			}
			Expect(config.DependencyDashboardTitle).To(Equal("konflux-nudge-unused-dependency-dashboard"))
		})

		It("uses batch branch prefix instead of per-source simple-branch preferences", func() {
			target := nudging.NudgeTarget{
				ComponentName: "downstream-comp",
				GitProvider:   "github",
				Username:      "user",
				GitAuthor:     "Author <author@example.com>",
				Token:         "token",
				Endpoint:      "https://github.com",
				Repositories:  []nudging.RenovateRepository{{Repository: "org/downstream"}},
			}
			buildResult := &nudging.NudgeBuildResult{
				BuiltImageRepository: "quay.io/ns/image-a",
				BuiltImageTag:        "v1",
				Digest:               "sha256:aaa",
				FileMatches:          "Dockerfile",
				SourceComponentName:  "source-a",
				GitRepoAtShaLink:     "https://example.com/a",
			}
			immediate := nudging.GenerateRenovateConfig(target, buildResult, true)
			Expect(immediate.PackageRules[1].AdditionalBranchPrefix).To(BeEmpty())

			batched := nudging.GenerateBatchedRenovateConfig(target, target.ComponentName, []nudging.BatchedRenovateEntry{
				{BuildResult: buildResult},
			})
			expectedPrefix := tektonconsts.NudgeBatchBranchPrefix + target.ComponentName + "/"
			Expect(batched.PackageRules[1].BranchPrefix).To(Equal(expectedPrefix))
			Expect(batched.PackageRules[1].AdditionalBranchPrefix).To(BeEmpty())
		})

		It("returns an empty config when there are no entries", func() {
			target := nudging.NudgeTarget{ComponentName: "downstream-comp"}
			Expect(nudging.GenerateBatchedRenovateConfig(target, "downstream-comp", nil)).To(Equal(nudging.RenovateConfig{}))
		})

		It("uses custom file match, labels, and distribution mirrors from renovate options", func() {
			target := nudging.NudgeTarget{
				ComponentName: "downstream-comp",
				GitProvider:   "github",
				Username:      "user",
				GitAuthor:     "Author <author@example.com>",
				Token:         "token",
				Endpoint:      "https://github.com",
				Repositories:  []nudging.RenovateRepository{{Repository: "org/downstream"}},
				ComponentCustomRenovateOptions: &nudging.CustomRenovateOptions{
					FileMatch: []string{".custom"},
					Labels:    []string{"batched-extra"},
				},
			}
			entry := &nudging.NudgeBuildResult{
				BuiltImageRepository: "quay.io/ns/image",
				BuiltImageTag:        "v1",
				Digest:               "sha256:aaa",
				FileMatches:          "ignored-when-custom",
				SourceComponentName:  "source-a",
				GitRepoAtShaLink:     "https://example.com/a",
				DistributionRepositories: []string{
					"registry.redhat.io/ns/mirror",
				},
			}
			config := nudging.GenerateBatchedRenovateConfig(target, target.ComponentName, []nudging.BatchedRenovateEntry{{BuildResult: entry}})

			Expect(config.CustomManagers).To(HaveLen(1))
			Expect(config.CustomManagers[0].FileMatch).To(Equal([]string{".custom"}))
			Expect(config.CustomManagers[0].MatchStrings).To(HaveLen(2))
			Expect(config.PackageRules[1].MatchPackageNames).To(ContainElement("registry.redhat.io/ns/mirror"))
			Expect(config.RegistryAliases["registry.redhat.io/ns/mirror"]).To(Equal("quay.io/ns/image"))
			Expect(config.Labels).To(ContainElements(tektonconsts.DefaultRenovateLabel, "batched-extra"))
		})

		It("applies target custom renovate options from the two-tier ConfigMap lookup", func() {
			testCtx := context.Background()
			cm := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: tektonconsts.NamespaceWideRenovateConfigMapName, Namespace: "test-ns"},
				Data: map[string]string{
					"automerge": "true",
				},
			}
			fakeClient := fake.NewClientBuilder().WithScheme(nudgeTestScheme()).WithObjects(cm).Build()
			targetComp := nudgeSampleComponent("downstream-comp", "test-ns", nil)

			opts, err := nudging.ReadCustomRenovateConfigMap(testCtx, fakeClient, targetComp)
			Expect(err).NotTo(HaveOccurred())

			target := nudging.NudgeTarget{
				ComponentName:                  "downstream-comp",
				ComponentCustomRenovateOptions: opts,
				GitProvider:                    "github",
				Username:                       "user",
				GitAuthor:                      "Author <author@example.com>",
				Token:                          "token",
				Endpoint:                       "https://github.com",
				Repositories:                   []nudging.RenovateRepository{{Repository: "org/downstream"}},
			}
			config := nudging.GenerateBatchedRenovateConfig(target, target.ComponentName, []nudging.BatchedRenovateEntry{
				{BuildResult: &nudging.NudgeBuildResult{
					BuiltImageRepository: "quay.io/ns/a", BuiltImageTag: "v1", Digest: "sha256:aaa",
					FileMatches: "Dockerfile", SourceComponentName: "source-a",
				}},
			})
			Expect(config.Automerge).To(BeTrue())
		})
	})

	Describe("BatchedNudgePipelineRunName", func() {
		It("derives a deterministic Tekton-safe name from batchId", func() {
			batchID := "my-target_1700000000"
			Expect(nudging.BatchedNudgePipelineRunName(batchID, 0)).To(Equal("nudge-batch-my-target-1700000000"))
			Expect(nudging.BatchedNudgePipelineRunName(batchID, 0)).To(Equal(nudging.BatchedNudgePipelineRunName(batchID, 0)))
		})

		It("appends retry suffix when retryAttempt is positive", func() {
			Expect(nudging.BatchedNudgePipelineRunName("target_1", 2)).To(Equal("nudge-batch-target-1-retry2"))
		})

		It("keeps long batch names within Tekton's 63-character limit", func() {
			batchID := strings.Repeat("long-target-", 6) + "1700000000"
			name := nudging.BatchedNudgePipelineRunName(batchID, 12)
			Expect(name).To(HaveLen(63))
			Expect(name).To(HaveSuffix("-retry12"))
			Expect(name).To(Equal(nudging.BatchedNudgePipelineRunName(batchID, 12)))
		})

		It("normalizes hyphenated target names in batchId for Tekton object names", func() {
			Expect(nudging.BatchedNudgePipelineRunName("fbc-catalog_1721126400", 0)).To(Equal("nudge-batch-fbc-catalog-1721126400"))
		})
	})

	Describe("CreateBatchedNudgePipelineRun", func() {
		var (
			testCtx      context.Context
			fakeClient   client.Client
			referencePLR *tektonv1.PipelineRun
			target       nudging.NudgeTarget
			entries      []nudging.BatchedRenovateEntry
			batchID      string
		)

		BeforeEach(func() {
			testCtx = context.Background()
			scheme := nudgeTestScheme()
			sa := &corev1.ServiceAccount{
				ObjectMeta: metav1.ObjectMeta{Name: "appstudio-pipeline", Namespace: "test-ns"},
			}
			fakeClient = fake.NewClientBuilder().WithScheme(scheme).WithObjects(sa).Build()

			referencePLR = &tektonv1.PipelineRun{
				ObjectMeta: metav1.ObjectMeta{Name: "build-plr-0", Namespace: "test-ns"},
				Spec:       tektonv1.PipelineRunSpec{TaskRunTemplate: tektonv1.PipelineTaskRunTemplate{}},
			}
			target = nudging.NudgeTarget{
				ComponentName:           "downstream-comp",
				GitProvider:             "github",
				Username:                "test-user",
				GitAuthor:               "Test <test@example.com>",
				Token:                   "ghp_token",
				Endpoint:                "https://api.github.com",
				Repositories:            []nudging.RenovateRepository{{Repository: "org/downstream"}},
				ImageRepositoryHost:     "quay.io",
				ImageRepositoryUsername: "robot",
				ImageRepositoryPassword: "secret",
			}
			batchID = "downstream-comp_1700000000"
			entries = []nudging.BatchedRenovateEntry{
				{BuildResult: &nudging.NudgeBuildResult{
					BuiltImageRepository: "quay.io/ns/a", BuiltImageTag: "v1", Digest: "sha256:111",
					FileMatches: ".*.yaml", SourceComponentName: "source-a", GitRepoAtShaLink: "https://example.com/a",
				}},
				{BuildResult: &nudging.NudgeBuildResult{
					BuiltImageRepository: "quay.io/ns/b", BuiltImageTag: "v2", Digest: "sha256:222",
					FileMatches: ".*.yaml", SourceComponentName: "source-b", GitRepoAtShaLink: "https://example.com/b",
				}},
				{BuildResult: &nudging.NudgeBuildResult{
					BuiltImageRepository: "quay.io/ns/c", BuiltImageTag: "v3", Digest: "sha256:333",
					FileMatches: ".*.yaml", SourceComponentName: "source-c", GitRepoAtShaLink: "https://example.com/c",
				}},
			}
		})

		It("creates a batched PipelineRun with plural annotations and aggregated renovate config", func() {
			expectedName := nudging.BatchedNudgePipelineRunName(batchID, 0)
			name, err := nudging.CreateBatchedNudgePipelineRun(testCtx, fakeClient, referencePLR, target, entries, batchID, 0)
			Expect(err).NotTo(HaveOccurred())
			Expect(name).To(Equal(expectedName))

			created := &tektonv1.PipelineRun{}
			Expect(fakeClient.Get(testCtx, types.NamespacedName{Name: expectedName, Namespace: "test-ns"}, created)).To(Succeed())
			Expect(created.Annotations[tektonconsts.NudgedComponentsAnnotation]).To(Equal("downstream-comp"))
			Expect(created.Annotations).NotTo(HaveKey(tektonconsts.NudgingComponentAnnotation))
			Expect(created.Annotations).NotTo(HaveKey(tektonconsts.NudgingImageAnnotation))
			Expect(created.Annotations).NotTo(HaveKey(tektonconsts.NudgingPipelineAnnotation))
			Expect(created.Annotations[tektonconsts.NudgeBatchIDAnnotation]).To(Equal(batchID))

			var components []string
			Expect(json.Unmarshal([]byte(created.Annotations[tektonconsts.NudgingComponentsAnnotation]), &components)).To(Succeed())
			Expect(components).To(Equal([]string{"source-a", "source-b", "source-c"}))

			var digests map[string]string
			Expect(json.Unmarshal([]byte(created.Annotations[tektonconsts.NudgingDigestsAnnotation]), &digests)).To(Succeed())
			Expect(digests).To(Equal(map[string]string{
				"source-a": "sha256:111",
				"source-b": "sha256:222",
				"source-c": "sha256:333",
			}))

			cm := &corev1.ConfigMap{}
			Expect(fakeClient.Get(testCtx, types.NamespacedName{Name: expectedName, Namespace: "test-ns"}, cm)).To(Succeed())
			configKey := "downstream-comp-batch.json"
			Expect(cm.Data).To(HaveKey(configKey))

			var renovateConfig nudging.RenovateConfig
			Expect(json.Unmarshal([]byte(cm.Data[configKey]), &renovateConfig)).To(Succeed())
			Expect(renovateConfig.CustomManagers).To(HaveLen(3))
			Expect(renovateConfig.PackageRules).To(HaveLen(4))
		})

		It("configures Renovate credentials for every source registry", func() {
			target.RegistryCredentials = []nudging.RegistryCredential{
				{Host: "quay.io", Username: "quay-user", Password: "quay-password"},
				{Host: "registry.example", Username: "example-user", Password: "example-password"},
			}

			_, err := nudging.CreateBatchedNudgePipelineRun(testCtx, fakeClient, referencePLR, target, entries, batchID, 0)
			Expect(err).NotTo(HaveOccurred())

			created := &tektonv1.PipelineRun{}
			Expect(fakeClient.Get(testCtx, types.NamespacedName{Name: nudging.BatchedNudgePipelineRunName(batchID, 0), Namespace: "test-ns"}, created)).To(Succeed())
			command := created.Spec.PipelineSpec.Tasks[0].TaskSpec.Steps[0].Command[2]
			Expect(command).To(ContainSubstring(`\"matchHost\":\"quay.io\"`))
			Expect(command).To(ContainSubstring(`\"matchHost\":\"registry.example\"`))
			Expect(command).To(ContainSubstring("${TOKEN_image_0}"))
			Expect(command).To(ContainSubstring("${TOKEN_image_1}"))

			secret := &corev1.Secret{}
			Expect(fakeClient.Get(testCtx, types.NamespacedName{Name: nudging.BatchedNudgePipelineRunName(batchID, 0), Namespace: "test-ns"}, secret)).To(Succeed())
			Expect(secret.StringData["image_0"]).To(Equal("quay-password"))
			Expect(secret.StringData["image_1"]).To(Equal("example-password"))
		})

		It("treats an already-existing PipelineRun as success (idempotent create)", func() {
			expectedName := nudging.BatchedNudgePipelineRunName(batchID, 0)
			existing := &tektonv1.PipelineRun{
				ObjectMeta: metav1.ObjectMeta{Name: expectedName, Namespace: "test-ns"},
			}
			Expect(fakeClient.Create(testCtx, existing)).To(Succeed())

			name, err := nudging.CreateBatchedNudgePipelineRun(testCtx, fakeClient, referencePLR, target, entries, batchID, 0)
			Expect(err).NotTo(HaveOccurred())
			Expect(name).To(Equal(expectedName))

			plrList := &tektonv1.PipelineRunList{}
			Expect(fakeClient.List(testCtx, plrList, client.InNamespace("test-ns"))).To(Succeed())
			Expect(plrList.Items).To(HaveLen(1))
		})
	})

	Describe("GenerateRenovateConfigForBatchedSources", func() {
		It("returns an empty config when no build results are provided", func() {
			target := nudging.NudgeTarget{ComponentName: "target-comp"}
			config := nudging.GenerateRenovateConfigForBatchedSources(target, nil, false)
			Expect(config).To(Equal(nudging.RenovateConfig{}))
		})

		It("delegates to GenerateRenovateConfig for a single build result", func() {
			target := nudging.NudgeTarget{
				ComponentName: "target-comp",
				GitProvider:   "github",
				Username:      "user",
				Token:         "token",
				Endpoint:      "https://github.com",
				Repositories:  []nudging.RenovateRepository{{Repository: "org/target-repo"}},
			}
			buildResult := &nudging.NudgeBuildResult{
				BuiltImageRepository: "quay.io/ns/image-a",
				BuiltImageTag:        "latest",
				Digest:               "sha256:aaa",
				FileMatches:          "Dockerfile",
				SourceComponentName:  "source-a",
			}
			single := nudging.GenerateRenovateConfigForBatchedSources(target, []*nudging.NudgeBuildResult{buildResult}, false)
			direct := nudging.GenerateRenovateConfig(target, buildResult, false)
			Expect(single).To(Equal(direct))
		})

		It("merges custom managers and enable rules for multiple source builds", func() {
			batchTarget := nudging.NudgeTarget{
				ComponentName: "target-comp",
				GitProvider:   "github",
				Username:      "user",
				GitAuthor:     "Author <author@example.com>",
				Token:         "token",
				Endpoint:      "https://github.com",
				Repositories:  []nudging.RenovateRepository{{Repository: "org/target-repo"}},
			}
			buildResultA := &nudging.NudgeBuildResult{
				BuiltImageRepository: "quay.io/ns/image-a",
				BuiltImageTag:        "latest",
				Digest:               "sha256:aaa",
				FileMatches:          "Dockerfile",
				SourceComponentName:  "source-a",
				GitRepoAtShaLink:     "https://example.com/a",
			}
			buildResultB := &nudging.NudgeBuildResult{
				BuiltImageRepository: "quay.io/ns/image-b",
				BuiltImageTag:        "latest",
				Digest:               "sha256:bbb",
				FileMatches:          "Dockerfile",
				SourceComponentName:  "source-b",
				DistributionRepositories: []string{
					"quay.io/ns/mirror-b",
				},
			}

			config := nudging.GenerateRenovateConfigForBatchedSources(batchTarget, []*nudging.NudgeBuildResult{buildResultA, buildResultB}, false)

			Expect(config.CustomManagers).To(HaveLen(2))
			Expect(config.RegistryAliases).To(HaveKeyWithValue("quay.io/ns/mirror-b", "quay.io/ns/image-b"))
			Expect(config.PackageRules).To(HaveLen(3))
			Expect(config.PackageRules[0].Enabled).To(BeFalse())
			Expect(config.PackageRules[1].CommitMessageTopic).To(Equal("source-a"))
			Expect(config.PackageRules[2].CommitMessageTopic).To(Equal("source-b"))
		})

		It("initializes registry aliases when merging a source that defines distribution mirrors", func() {
			batchTarget := nudging.NudgeTarget{
				ComponentName: "target-comp",
				GitProvider:   "github",
				Username:      "user",
				GitAuthor:     "Author <author@example.com>",
				Token:         "token",
				Endpoint:      "https://github.com",
				Repositories:  []nudging.RenovateRepository{{Repository: "org/target-repo"}},
			}
			buildResultA := &nudging.NudgeBuildResult{
				BuiltImageRepository: "quay.io/ns/image-a",
				BuiltImageTag:        "latest",
				Digest:               "sha256:aaa",
				FileMatches:          "Dockerfile",
				SourceComponentName:  "source-a",
			}
			buildResultB := &nudging.NudgeBuildResult{
				BuiltImageRepository: "quay.io/ns/image-b",
				BuiltImageTag:        "latest",
				Digest:               "sha256:bbb",
				FileMatches:          "Dockerfile",
				SourceComponentName:  "source-b",
				DistributionRepositories: []string{
					"quay.io/ns/mirror-b",
				},
			}

			config := nudging.GenerateRenovateConfigForBatchedSources(batchTarget, []*nudging.NudgeBuildResult{buildResultA, buildResultB}, false)
			Expect(config.RegistryAliases).To(HaveKeyWithValue("quay.io/ns/mirror-b", "quay.io/ns/image-b"))
		})
	})

	// ------------------------------------------------------------------
	// CreateNudgePipelineRun
	// ------------------------------------------------------------------
	Describe("CreateNudgePipelineRun", func() {
		var (
			fakeClient  client.Client
			nudgingPLR  *tektonv1.PipelineRun
			buildResult *nudging.NudgeBuildResult
			targets     []nudging.NudgeTarget
			testCtx     context.Context
		)

		BeforeEach(func() {
			testCtx = context.Background()

			scheme := nudgeTestScheme()
			sa := &corev1.ServiceAccount{
				ObjectMeta: metav1.ObjectMeta{Name: "appstudio-pipeline", Namespace: "test-ns"},
			}

			fakeClient = fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(sa).
				Build()

			nudgingPLR = &tektonv1.PipelineRun{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "build-plr-source",
					Namespace: "test-ns",
				},
				Spec: tektonv1.PipelineRunSpec{
					TaskRunTemplate: tektonv1.PipelineTaskRunTemplate{},
				},
			}

			buildResult = &nudging.NudgeBuildResult{
				BuiltImageRepository: "quay.io/org/image",
				BuiltImageTag:        "v1",
				Digest:               "sha256:aaa",
				FileMatches:          ".*.yaml",
				SourceComponentName:  "source-comp",
				GitRepoAtShaLink:     "https://github.com/org/repo/commit/aabbccddaabbccddaabbccddaabbccddaabbccdd",
			}

			targets = []nudging.NudgeTarget{
				{
					ComponentName:           "downstream-comp",
					GitProvider:             "github",
					Username:                "test-user",
					GitAuthor:               "Test <test@example.com>",
					Token:                   "ghp_token",
					Endpoint:                "https://api.github.com",
					Repositories:            []nudging.RenovateRepository{{Repository: "org/downstream"}},
					ImageRepositoryHost:     "quay.io",
					ImageRepositoryUsername: "robot",
					ImageRepositoryPassword: "secret",
				},
			}
		})

		It("returns nil when targets is empty", func() {
			err := nudging.CreateNudgePipelineRun(testCtx, fakeClient, nudgingPLR, nil, buildResult, false)
			Expect(err).NotTo(HaveOccurred())
		})

		It("creates a PipelineRun, Secret, and ConfigMap", func() {
			err := nudging.CreateNudgePipelineRun(testCtx, fakeClient, nudgingPLR, targets, buildResult, false)
			Expect(err).NotTo(HaveOccurred())

			// List PipelineRuns to find the created one
			plrList := &tektonv1.PipelineRunList{}
			Expect(fakeClient.List(testCtx, plrList, client.InNamespace("test-ns"))).To(Succeed())
			Expect(plrList.Items).To(HaveLen(1))
			createdPLR := plrList.Items[0]

			// Verify nudge type label
			Expect(createdPLR.Labels[tektonconsts.NudgeTypeLabel]).To(Equal(tektonconsts.NudgePipelineRunTypeValue))

			// Verify annotations
			Expect(createdPLR.Annotations[tektonconsts.NudgingComponentAnnotation]).To(Equal("source-comp"))
			Expect(createdPLR.Annotations[tektonconsts.NudgingImageAnnotation]).To(Equal("quay.io/org/image:v1"))
			Expect(createdPLR.Annotations[tektonconsts.NudgingPipelineAnnotation]).To(Equal("build-plr-source"))
			Expect(createdPLR.Annotations[tektonconsts.NudgedComponentsAnnotation]).To(Equal("downstream-comp"))

			// Verify ServiceAccount falls back to default
			Expect(createdPLR.Spec.TaskRunTemplate.ServiceAccountName).To(Equal("appstudio-pipeline"))

			// Verify security context
			step := createdPLR.Spec.PipelineSpec.Tasks[0].TaskSpec.Steps[0]
			Expect(step.SecurityContext).NotTo(BeNil())
			Expect(step.SecurityContext.RunAsNonRoot).NotTo(BeNil())
			Expect(*step.SecurityContext.RunAsNonRoot).To(BeTrue())
			Expect(*step.SecurityContext.AllowPrivilegeEscalation).To(BeFalse())
			Expect(step.SecurityContext.Capabilities.Drop).To(ContainElement(corev1.Capability("ALL")))
			Expect(step.SecurityContext.SeccompProfile.Type).To(Equal(corev1.SeccompProfileTypeRuntimeDefault))

			// Verify Secret was created
			secretList := &corev1.SecretList{}
			Expect(fakeClient.List(testCtx, secretList, client.InNamespace("test-ns"))).To(Succeed())
			Expect(secretList.Items).To(HaveLen(1))

			// Verify ConfigMap was created
			cmList := &corev1.ConfigMapList{}
			Expect(fakeClient.List(testCtx, cmList, client.InNamespace("test-ns"))).To(Succeed())
			Expect(cmList.Items).To(HaveLen(1))
		})

		It("uses the ServiceAccount from the source PLR when specified", func() {
			nudgingPLR.Spec.TaskRunTemplate.ServiceAccountName = "custom-sa"

			customSA := &corev1.ServiceAccount{
				ObjectMeta: metav1.ObjectMeta{Name: "custom-sa", Namespace: "test-ns"},
			}
			Expect(fakeClient.Create(testCtx, customSA)).To(Succeed())

			err := nudging.CreateNudgePipelineRun(testCtx, fakeClient, nudgingPLR, targets, buildResult, false)
			Expect(err).NotTo(HaveOccurred())

			plrList := &tektonv1.PipelineRunList{}
			Expect(fakeClient.List(testCtx, plrList, client.InNamespace("test-ns"))).To(Succeed())
			Expect(plrList.Items).To(HaveLen(1))
			Expect(plrList.Items[0].Spec.TaskRunTemplate.ServiceAccountName).To(Equal("custom-sa"))
		})

		It("returns an error when the service account does not exist", func() {
			nudgingPLR.Spec.TaskRunTemplate.ServiceAccountName = "nonexistent-sa"

			err := nudging.CreateNudgePipelineRun(testCtx, fakeClient, nudgingPLR, targets, buildResult, false)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("service account nonexistent-sa not found"))
		})

		It("creates multiple renovate commands for multiple targets", func() {
			targets = append(targets, nudging.NudgeTarget{
				ComponentName:           "another-downstream",
				GitProvider:             "gitlab",
				Username:                "gl-user",
				GitAuthor:               "GL <gl@example.com>",
				Token:                   "glpat_token",
				Endpoint:                "https://gitlab.com/api/v4",
				Repositories:            []nudging.RenovateRepository{{Repository: "org/another"}},
				ImageRepositoryHost:     "quay.io",
				ImageRepositoryUsername: "robot2",
				ImageRepositoryPassword: "secret2",
			})

			err := nudging.CreateNudgePipelineRun(testCtx, fakeClient, nudgingPLR, targets, buildResult, false)
			Expect(err).NotTo(HaveOccurred())

			plrList := &tektonv1.PipelineRunList{}
			Expect(fakeClient.List(testCtx, plrList, client.InNamespace("test-ns"))).To(Succeed())
			Expect(plrList.Items).To(HaveLen(1))

			// ConfigMap should have two entries (one per target)
			cmList := &corev1.ConfigMapList{}
			Expect(fakeClient.List(testCtx, cmList, client.InNamespace("test-ns"))).To(Succeed())
			Expect(cmList.Items).To(HaveLen(1))
			Expect(cmList.Items[0].Data).To(HaveLen(2))

			// Annotation should list both component names
			Expect(plrList.Items[0].Annotations[tektonconsts.NudgedComponentsAnnotation]).To(ContainSubstring("downstream-comp"))
			Expect(plrList.Items[0].Annotations[tektonconsts.NudgedComponentsAnnotation]).To(ContainSubstring("another-downstream"))
		})

		It("extracts the commit hash from GitRepoAtShaLink into annotation", func() {
			err := nudging.CreateNudgePipelineRun(testCtx, fakeClient, nudgingPLR, targets, buildResult, false)
			Expect(err).NotTo(HaveOccurred())

			plrList := &tektonv1.PipelineRunList{}
			Expect(fakeClient.List(testCtx, plrList, client.InNamespace("test-ns"))).To(Succeed())
			Expect(plrList.Items[0].Annotations[tektonconsts.NudgingCommitAnnotation]).To(Equal("aabbccddaabbccddaabbccddaabbccddaabbccdd"))
		})

		Context("volume setup", func() {
			It("mounts the config ConfigMap and the Secret as volumes", func() {
				err := nudging.CreateNudgePipelineRun(testCtx, fakeClient, nudgingPLR, targets, buildResult, false)
				Expect(err).NotTo(HaveOccurred())

				plrList := &tektonv1.PipelineRunList{}
				Expect(fakeClient.List(testCtx, plrList, client.InNamespace("test-ns"))).To(Succeed())
				createdPLR := plrList.Items[0]

				step := createdPLR.Spec.PipelineSpec.Tasks[0].TaskSpec.Steps[0]

				// The Secret is a volume, not envFrom, so a missing Secret makes the pod wait
				// instead of failing the TaskRun, and the command exports its files as TOKEN_<key>.
				Expect(step.EnvFrom).To(BeEmpty())
				expectNudgeSecretMountedAsVolume(&createdPLR, createdPLR.Name)

				// Verify volume mount for configs
				var foundConfigMount bool
				for _, vm := range step.VolumeMounts {
					if vm.MountPath == "/configs" {
						foundConfigMount = true
						Expect(vm.Name).To(Equal(createdPLR.Name))
					}
				}
				Expect(foundConfigMount).To(BeTrue(), "expected /configs volume mount")

				// Verify volume definition
				volumes := createdPLR.Spec.PipelineSpec.Tasks[0].TaskSpec.Volumes
				var foundConfigVolume bool
				for _, v := range volumes {
					if v.Name == createdPLR.Name {
						foundConfigVolume = true
						Expect(v.ConfigMap).NotTo(BeNil())
						Expect(v.ConfigMap.Name).To(Equal(createdPLR.Name))
					}
				}
				Expect(foundConfigVolume).To(BeTrue(), "expected ConfigMap volume")
			})
		})

		Context("renovate debug logging", func() {
			// STONEINTG-1905: without LOG_LEVEL=debug the GraphQL error that names
			// the missing GitHub permission is logged at debug level and never
			// printed, leaving only the opaque platform-unknown-error.
			It("sets LOG_LEVEL=debug on the renovate step", func() {
				err := nudging.CreateNudgePipelineRun(testCtx, fakeClient, nudgingPLR, targets, buildResult, false)
				Expect(err).NotTo(HaveOccurred())

				plrList := &tektonv1.PipelineRunList{}
				Expect(fakeClient.List(testCtx, plrList, client.InNamespace("test-ns"))).To(Succeed())
				Expect(plrList.Items).To(HaveLen(1))

				step := plrList.Items[0].Spec.PipelineSpec.Tasks[0].TaskSpec.Steps[0]
				Expect(step.Env).To(ContainElement(corev1.EnvVar{Name: "LOG_LEVEL", Value: "debug"}))
			})
		})

		Context("naming consistency", func() {
			It("creates Secret and ConfigMap with the same name as the PipelineRun", func() {
				err := nudging.CreateNudgePipelineRun(testCtx, fakeClient, nudgingPLR, targets, buildResult, false)
				Expect(err).NotTo(HaveOccurred())

				plrList := &tektonv1.PipelineRunList{}
				Expect(fakeClient.List(testCtx, plrList, client.InNamespace("test-ns"))).To(Succeed())
				plrName := plrList.Items[0].Name

				// Secret should have the same name
				secret := &corev1.Secret{}
				Expect(fakeClient.Get(testCtx, types.NamespacedName{Name: plrName, Namespace: "test-ns"}, secret)).To(Succeed())

				// ConfigMap should have the same name
				cm := &corev1.ConfigMap{}
				Expect(fakeClient.Get(testCtx, types.NamespacedName{Name: plrName, Namespace: "test-ns"}, cm)).To(Succeed())
			})
		})

		Context("ConfigMap data shape", func() {
			It("contains valid JSON config entries keyed by component name", func() {
				err := nudging.CreateNudgePipelineRun(testCtx, fakeClient, nudgingPLR, targets, buildResult, false)
				Expect(err).NotTo(HaveOccurred())

				cmList := &corev1.ConfigMapList{}
				Expect(fakeClient.List(testCtx, cmList, client.InNamespace("test-ns"))).To(Succeed())
				Expect(cmList.Items).To(HaveLen(1))

				// Verify the data has exactly one entry keyed like "downstream-comp-<random>.json"
				Expect(cmList.Items[0].Data).To(HaveLen(1))
				for key, value := range cmList.Items[0].Data {
					Expect(key).To(HavePrefix("downstream-comp-"))
					Expect(key).To(HaveSuffix(".json"))

					// Verify it's valid JSON that can be deserialized into RenovateConfig
					var config nudging.RenovateConfig
					Expect(json.Unmarshal([]byte(value), &config)).To(Succeed())
					Expect(config.GitProvider).To(Equal("github"))
					Expect(config.Repositories).To(HaveLen(1))
				}
			})
		})

		Context("Secret data shape", func() {
			It("contains token entries for each target", func() {
				err := nudging.CreateNudgePipelineRun(testCtx, fakeClient, nudgingPLR, targets, buildResult, false)
				Expect(err).NotTo(HaveOccurred())

				secretList := &corev1.SecretList{}
				Expect(fakeClient.List(testCtx, secretList, client.InNamespace("test-ns"))).To(Succeed())
				Expect(secretList.Items).To(HaveLen(1))

				// The Secret is created with StringData (the fake client does not
				// auto-convert StringData to Data like a real API server).
				secret := secretList.Items[0]
				Expect(secret.StringData).To(HaveLen(2))

				// Verify the actual token values are stored
				var foundGitToken, foundRegistryPassword bool
				for _, v := range secret.StringData {
					if v == "ghp_token" {
						foundGitToken = true
					}
					if v == "secret" {
						foundRegistryPassword = true
					}
				}
				Expect(foundGitToken).To(BeTrue(), "expected git token to be stored in secret")
				Expect(foundRegistryPassword).To(BeTrue(), "expected registry password to be stored in secret")
			})
		})

		Context("renovate image", func() {
			It("uses default renovate image when env var is not set", func() {
				GinkgoT().Setenv(tektonconsts.RenovateImageEnvName, "")

				err := nudging.CreateNudgePipelineRun(testCtx, fakeClient, nudgingPLR, targets, buildResult, false)
				Expect(err).NotTo(HaveOccurred())

				plrList := &tektonv1.PipelineRunList{}
				Expect(fakeClient.List(testCtx, plrList, client.InNamespace("test-ns"))).To(Succeed())

				image := plrList.Items[0].Spec.PipelineSpec.Tasks[0].TaskSpec.TaskSpec.Steps[0].Image
				Expect(image).To(Equal(tektonconsts.DefaultRenovateImageUrl))
			})

			It("uses custom renovate image when env var is set", func() {
				GinkgoT().Setenv(tektonconsts.RenovateImageEnvName, "my-custom-renovate:v99")

				err := nudging.CreateNudgePipelineRun(testCtx, fakeClient, nudgingPLR, targets, buildResult, false)
				Expect(err).NotTo(HaveOccurred())

				plrList := &tektonv1.PipelineRunList{}
				Expect(fakeClient.List(testCtx, plrList, client.InNamespace("test-ns"))).To(Succeed())

				image := plrList.Items[0].Spec.PipelineSpec.Tasks[0].TaskSpec.TaskSpec.Steps[0].Image
				Expect(image).To(Equal("my-custom-renovate:v99"))
			})
		})

		Context("with CA bundle", func() {
			It("mounts the CA ConfigMap volume when a CA bundle exists in the operator namespace", func() {
				scheme := nudgeTestScheme()

				sa := &corev1.ServiceAccount{
					ObjectMeta: metav1.ObjectMeta{Name: "appstudio-pipeline", Namespace: "test-ns"},
				}

				caCM := &corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "trusted-ca-bundle",
						Namespace: "integration-service",
						Labels:    map[string]string{tektonconsts.CaConfigMapLabel: "true"},
					},
					Data: map[string]string{
						tektonconsts.CaConfigMapKey: "-----BEGIN CERTIFICATE-----\nfake\n-----END CERTIFICATE-----",
					},
				}

				caFakeClient := fake.NewClientBuilder().
					WithScheme(scheme).
					WithObjects(sa, caCM).
					Build()

				err := nudging.CreateNudgePipelineRun(testCtx, caFakeClient, nudgingPLR, targets, buildResult, false)
				Expect(err).NotTo(HaveOccurred())

				plrList := &tektonv1.PipelineRunList{}
				Expect(caFakeClient.List(testCtx, plrList, client.InNamespace("test-ns"))).To(Succeed())
				Expect(plrList.Items).To(HaveLen(1))
				createdPLR := plrList.Items[0]

				// Verify the CA volume was added
				volumes := createdPLR.Spec.PipelineSpec.Tasks[0].TaskSpec.Volumes
				var foundCAVolume bool
				for _, v := range volumes {
					if v.Name == tektonconsts.CaVolumeMountName {
						foundCAVolume = true
						Expect(v.ConfigMap).NotTo(BeNil())
					}
				}
				Expect(foundCAVolume).To(BeTrue(), "expected CA volume to be present")

				// Verify the CA volume mount was added
				volumeMounts := createdPLR.Spec.PipelineSpec.Tasks[0].TaskSpec.TaskSpec.Steps[0].VolumeMounts
				var foundCAMount bool
				for _, vm := range volumeMounts {
					if vm.Name == tektonconsts.CaVolumeMountName {
						foundCAMount = true
						Expect(vm.MountPath).To(Equal(tektonconsts.CaMountPath))
						Expect(vm.ReadOnly).To(BeTrue())
					}
				}
				Expect(foundCAMount).To(BeTrue(), "expected CA volume mount to be present")

				// Verify the CA ConfigMap was created in test-ns
				caConfigMaps := &corev1.ConfigMapList{}
				Expect(caFakeClient.List(testCtx, caConfigMaps, client.InNamespace("test-ns"))).To(Succeed())
				// Should have 2 ConfigMaps: the renovate config + the CA
				Expect(caConfigMaps.Items).To(HaveLen(2))

				var foundCACM bool
				for _, cm := range caConfigMaps.Items {
					if _, ok := cm.Data[tektonconsts.CaConfigMapKey]; ok {
						foundCACM = true
					}
				}
				Expect(foundCACM).To(BeTrue(), "expected CA ConfigMap to be created in test-ns")
			})

			It("mounts the tenant trusted-ca ConfigMap directly and creates no CA copy", func() {
				c := fake.NewClientBuilder().WithScheme(nudgeTestScheme()).WithObjects(
					&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "appstudio-pipeline", Namespace: "test-ns"}},
					tenantCAConfigMap("tenant-bundle"),
					&corev1.ConfigMap{
						ObjectMeta: metav1.ObjectMeta{Name: "operator-ca", Namespace: "integration-service",
							Labels: map[string]string{tektonconsts.CaConfigMapLabel: "true"}},
						Data: map[string]string{tektonconsts.CaConfigMapKey: "operator-bundle"},
					},
				).Build()

				Expect(nudging.CreateNudgePipelineRun(testCtx, c, nudgingPLR, targets, buildResult, false)).To(Succeed())

				plrList := &tektonv1.PipelineRunList{}
				Expect(c.List(testCtx, plrList, client.InNamespace("test-ns"))).To(Succeed())
				Expect(plrList.Items).To(HaveLen(1))
				Expect(caVolumeSource(&plrList.Items[0])).To(Equal(tektonconsts.TenantCaConfigMapName))

				cms := &corev1.ConfigMapList{}
				Expect(c.List(testCtx, cms, client.InNamespace("test-ns"))).To(Succeed())
				// trusted-ca + the renovate config, and no renovate-ca- copy
				Expect(cms.Items).To(HaveLen(2))
				for _, cm := range cms.Items {
					Expect(cm.Name).NotTo(HavePrefix("renovate-ca-"))
				}
			})

			It("falls back to the operator CA copy when trusted-ca has no bundle", func() {
				c := fake.NewClientBuilder().WithScheme(nudgeTestScheme()).WithObjects(
					&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "appstudio-pipeline", Namespace: "test-ns"}},
					tenantCAConfigMap(""),
					&corev1.ConfigMap{
						ObjectMeta: metav1.ObjectMeta{Name: "operator-ca", Namespace: "integration-service",
							Labels: map[string]string{tektonconsts.CaConfigMapLabel: "true"}},
						Data: map[string]string{tektonconsts.CaConfigMapKey: "operator-bundle"},
					},
				).Build()

				Expect(nudging.CreateNudgePipelineRun(testCtx, c, nudgingPLR, targets, buildResult, false)).To(Succeed())

				plrList := &tektonv1.PipelineRunList{}
				Expect(c.List(testCtx, plrList, client.InNamespace("test-ns"))).To(Succeed())
				Expect(caVolumeSource(&plrList.Items[0])).To(HavePrefix("renovate-ca-"))
			})

			It("mounts no CA volume when neither source exists", func() {
				c := fake.NewClientBuilder().WithScheme(nudgeTestScheme()).WithObjects(
					&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "appstudio-pipeline", Namespace: "test-ns"}},
				).Build()

				Expect(nudging.CreateNudgePipelineRun(testCtx, c, nudgingPLR, targets, buildResult, false)).To(Succeed())

				plrList := &tektonv1.PipelineRunList{}
				Expect(c.List(testCtx, plrList, client.InNamespace("test-ns"))).To(Succeed())
				Expect(caVolumeSource(&plrList.Items[0])).To(BeEmpty())
			})
		})
	})

	// ------------------------------------------------------------------
	// CreateBatchedNudgePipelineRun
	// ------------------------------------------------------------------
	Describe("CreateBatchedNudgePipelineRun", func() {
		var (
			fakeClient   client.Client
			referencePLR *tektonv1.PipelineRun
			target       nudging.NudgeTarget
			entries      []nudging.BatchedRenovateEntry
			testCtx      context.Context
		)

		BeforeEach(func() {
			testCtx = context.Background()
			scheme := nudgeTestScheme()
			sa := &corev1.ServiceAccount{
				ObjectMeta: metav1.ObjectMeta{Name: "appstudio-pipeline", Namespace: "test-ns"},
			}
			fakeClient = fake.NewClientBuilder().WithScheme(scheme).WithObjects(sa).Build()

			referencePLR = &tektonv1.PipelineRun{
				ObjectMeta: metav1.ObjectMeta{Name: "build-plr-source", Namespace: "test-ns"},
				Spec:       tektonv1.PipelineRunSpec{},
			}
			target = nudging.NudgeTarget{
				ComponentName:           "downstream-comp",
				GitProvider:             "github",
				Username:                "test-user",
				GitAuthor:               "Test <test@example.com>",
				Token:                   "ghp_token",
				Endpoint:                "https://api.github.com",
				Repositories:            []nudging.RenovateRepository{{Repository: "org/downstream"}},
				ImageRepositoryHost:     "quay.io",
				ImageRepositoryUsername: "robot",
				ImageRepositoryPassword: "secret",
			}
			entries = []nudging.BatchedRenovateEntry{{
				BuildResult: &nudging.NudgeBuildResult{
					BuiltImageRepository: "quay.io/org/image-a",
					BuiltImageTag:        "v1",
					Digest:               "sha256:aaa",
					FileMatches:          ".*.yaml",
					SourceComponentName:  "source-a",
					GitRepoAtShaLink:     "https://github.com/org/repo/commit/aabbccddaabbccddaabbccddaabbccddaabbccdd",
				},
			}}
		})

		It("rejects an empty entry list", func() {
			_, err := nudging.CreateBatchedNudgePipelineRun(testCtx, fakeClient, referencePLR, target, nil, "batch-1", 0)
			Expect(err).To(MatchError(ContainSubstring("at least one build entry")))
		})

		It("creates a batched PipelineRun, Secret, and ConfigMap", func() {
			name, err := nudging.CreateBatchedNudgePipelineRun(testCtx, fakeClient, referencePLR, target, entries, "my-target-1", 0)
			Expect(err).NotTo(HaveOccurred())
			Expect(name).To(Equal("nudge-batch-my-target-1"))

			plr := &tektonv1.PipelineRun{}
			Expect(fakeClient.Get(testCtx, types.NamespacedName{Name: name, Namespace: "test-ns"}, plr)).To(Succeed())
			Expect(plr.Labels[tektonconsts.NudgeTypeLabel]).To(Equal(tektonconsts.NudgePipelineRunTypeValue))
			Expect(plr.Annotations[tektonconsts.NudgedComponentsAnnotation]).To(Equal("downstream-comp"))
			Expect(plr.Annotations[tektonconsts.NudgeBatchIDAnnotation]).To(Equal("my-target-1"))
			Expect(plr.Annotations[tektonconsts.NudgingComponentsAnnotation]).To(ContainSubstring("source-a"))
			Expect(plr.Annotations[tektonconsts.NudgingDigestsAnnotation]).To(ContainSubstring("sha256:aaa"))

			secretList := &corev1.SecretList{}
			Expect(fakeClient.List(testCtx, secretList, client.InNamespace("test-ns"))).To(Succeed())
			Expect(secretList.Items).To(HaveLen(1))

			cmList := &corev1.ConfigMapList{}
			Expect(fakeClient.List(testCtx, cmList, client.InNamespace("test-ns"))).To(Succeed())
			Expect(cmList.Items).To(HaveLen(1))
		})

		It("configures credentials for every source registry", func() {
			twoSourceEntries := []nudging.BatchedRenovateEntry{
				{BuildResult: &nudging.NudgeBuildResult{
					BuiltImageRepository: "quay.io/org/image-a", BuiltImageTag: "v1", Digest: "sha256:aaa",
					FileMatches: "Dockerfile", SourceComponentName: "source-a",
				}},
				{BuildResult: &nudging.NudgeBuildResult{
					BuiltImageRepository: "registry.example.com/org/image-b", BuiltImageTag: "v2", Digest: "sha256:bbb",
					FileMatches: "Containerfile", SourceComponentName: "source-b",
				}},
			}
			target.RegistryCredentials = []nudging.RegistryCredential{
				{Host: "quay.io", Username: "quay-user", Password: "quay-password"},
				{Host: "registry.example.com", Username: "example-user", Password: "example-password"},
			}
			name, err := nudging.CreateBatchedNudgePipelineRun(testCtx, fakeClient, referencePLR, target, twoSourceEntries, "multi-registry", 0)
			Expect(err).NotTo(HaveOccurred())

			plr := &tektonv1.PipelineRun{}
			Expect(fakeClient.Get(testCtx, types.NamespacedName{Name: name, Namespace: "test-ns"}, plr)).To(Succeed())
			command := plr.Spec.PipelineSpec.Tasks[0].TaskSpec.Steps[0].Command[2]
			Expect(command).To(ContainSubstring("quay.io"))
			Expect(command).To(ContainSubstring("registry.example.com"))
			Expect(command).To(ContainSubstring("${TOKEN_image_0}"))
			Expect(command).To(ContainSubstring("${TOKEN_image_1}"))

			configMap := &corev1.ConfigMap{}
			Expect(fakeClient.Get(testCtx, types.NamespacedName{Name: name, Namespace: "test-ns"}, configMap)).To(Succeed())
			var renovateConfig nudging.RenovateConfig
			Expect(json.Unmarshal([]byte(configMap.Data[target.ComponentName+"-batch.json"]), &renovateConfig)).To(Succeed())
			for _, manager := range renovateConfig.CustomManagers {
				Expect(manager.FileMatch).To(ConsistOf("Dockerfile", "Containerfile"))
			}
		})

		It("uses a retry suffix in the PipelineRun name", func() {
			name, err := nudging.CreateBatchedNudgePipelineRun(testCtx, fakeClient, referencePLR, target, entries, "my-target-1", 2)
			Expect(err).NotTo(HaveOccurred())
			Expect(name).To(Equal("nudge-batch-my-target-1-retry2"))
		})

		It("returns an error when the service account is missing", func() {
			referencePLR.Spec.TaskRunTemplate.ServiceAccountName = "missing-sa"
			_, err := nudging.CreateBatchedNudgePipelineRun(testCtx, fakeClient, referencePLR, target, entries, "batch-1", 0)
			Expect(err).To(MatchError(ContainSubstring("service account missing-sa not found")))
		})

		It("mounts operator CA bundles when present", func() {
			caCM := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "trusted-ca-bundle",
					Namespace: "integration-service",
					Labels:    map[string]string{tektonconsts.CaConfigMapLabel: "true"},
				},
				Data: map[string]string{
					tektonconsts.CaConfigMapKey: "-----BEGIN CERTIFICATE-----\nfake\n-----END CERTIFICATE-----",
				},
			}
			caClient := fake.NewClientBuilder().
				WithScheme(nudgeTestScheme()).
				WithObjects(
					&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "appstudio-pipeline", Namespace: "test-ns"}},
					caCM,
				).
				Build()

			name, err := nudging.CreateBatchedNudgePipelineRun(testCtx, caClient, referencePLR, target, entries, "ca-batch", 0)
			Expect(err).NotTo(HaveOccurred())

			plr := &tektonv1.PipelineRun{}
			Expect(caClient.Get(testCtx, types.NamespacedName{Name: name, Namespace: "test-ns"}, plr)).To(Succeed())
			volumes := plr.Spec.PipelineSpec.Tasks[0].TaskSpec.Volumes
			var foundCA bool
			for _, v := range volumes {
				if v.Name == tektonconsts.CaVolumeMountName {
					foundCA = true
				}
			}
			Expect(foundCA).To(BeTrue())

			cmList := &corev1.ConfigMapList{}
			Expect(caClient.List(testCtx, cmList, client.InNamespace("test-ns"))).To(Succeed())
			Expect(cmList.Items).To(HaveLen(2))
		})

		It("mounts the tenant trusted-ca ConfigMap directly and creates no CA copy", func() {
			c := fake.NewClientBuilder().WithScheme(nudgeTestScheme()).WithObjects(
				&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "appstudio-pipeline", Namespace: "test-ns"}},
				tenantCAConfigMap("tenant-bundle"),
			).Build()

			name, err := nudging.CreateBatchedNudgePipelineRun(testCtx, c, referencePLR, target, entries, "tenant-ca-batch", 0)
			Expect(err).NotTo(HaveOccurred())

			plr := &tektonv1.PipelineRun{}
			Expect(c.Get(testCtx, types.NamespacedName{Name: name, Namespace: "test-ns"}, plr)).To(Succeed())
			Expect(caVolumeSource(plr)).To(Equal(tektonconsts.TenantCaConfigMapName))

			cms := &corev1.ConfigMapList{}
			Expect(c.List(testCtx, cms, client.InNamespace("test-ns"))).To(Succeed())
			Expect(cms.Items).To(HaveLen(2))
			for _, cm := range cms.Items {
				Expect(cm.Name).NotTo(HavePrefix("renovate-ca-"))
			}
		})

		It("is idempotent when called twice with the same batch ID", func() {
			name, err := nudging.CreateBatchedNudgePipelineRun(testCtx, fakeClient, referencePLR, target, entries, "idempotent-batch", 0)
			Expect(err).NotTo(HaveOccurred())
			name2, err := nudging.CreateBatchedNudgePipelineRun(testCtx, fakeClient, referencePLR, target, entries, "idempotent-batch", 0)
			Expect(err).NotTo(HaveOccurred())
			Expect(name2).To(Equal(name))

			plrList := &tektonv1.PipelineRunList{}
			Expect(fakeClient.List(testCtx, plrList, client.InNamespace("test-ns"))).To(Succeed())
			Expect(plrList.Items).To(HaveLen(1))
		})
	})

	Describe("BatchedNudgePipelineRunName", func() {
		It("returns the deterministic batch PipelineRun name", func() {
			Expect(nudging.BatchedNudgePipelineRunName("target-1", 0)).To(Equal("nudge-batch-target-1"))
			Expect(nudging.BatchedNudgePipelineRunName("target_1", 1)).To(Equal("nudge-batch-target-1-retry1"))
		})
	})

	// ------------------------------------------------------------------
	// ReadCustomRenovateConfigMap
	// ------------------------------------------------------------------
	Describe("CreateBatchedNudgePipelineRun", func() {
		// STONEINTG-1905: the batched builder is a second code path that builds the
		// renovate step; debug logging must be set there too, or batched nudges keep
		// failing with an opaque platform-unknown-error.
		It("sets LOG_LEVEL=debug on the renovate step", func() {
			testCtx := context.Background()

			scheme := nudgeTestScheme()
			sa := &corev1.ServiceAccount{
				ObjectMeta: metav1.ObjectMeta{Name: "appstudio-pipeline", Namespace: "test-ns"},
			}
			fakeClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(sa).
				Build()

			referencePLR := &tektonv1.PipelineRun{
				ObjectMeta: metav1.ObjectMeta{Name: "build-plr-source", Namespace: "test-ns"},
			}

			target := nudging.NudgeTarget{
				ComponentName:           "downstream-comp",
				GitProvider:             "github",
				Username:                "test-user",
				Token:                   "ghp_token",
				Endpoint:                "https://api.github.com",
				Repositories:            []nudging.RenovateRepository{{Repository: "org/downstream"}},
				ImageRepositoryHost:     "quay.io",
				ImageRepositoryUsername: "robot",
				ImageRepositoryPassword: "secret",
			}
			entries := []nudging.BatchedRenovateEntry{{
				BuildResult: &nudging.NudgeBuildResult{
					BuiltImageRepository: "quay.io/org/image",
					BuiltImageTag:        "v1",
					Digest:               "sha256:aaa",
					SourceComponentName:  "source-comp",
				},
			}}

			name, err := nudging.CreateBatchedNudgePipelineRun(testCtx, fakeClient, referencePLR, target, entries, "batch-1", 0)
			Expect(err).NotTo(HaveOccurred())

			createdPLR := &tektonv1.PipelineRun{}
			Expect(fakeClient.Get(testCtx, types.NamespacedName{Name: name, Namespace: "test-ns"}, createdPLR)).To(Succeed())

			step := createdPLR.Spec.PipelineSpec.Tasks[0].TaskSpec.Steps[0]
			Expect(step.Env).To(ContainElement(corev1.EnvVar{Name: "LOG_LEVEL", Value: "debug"}))
		})
	})

	Describe("ReadCustomRenovateConfigMap", func() {
		var (
			fakeClient client.Client
			component  *applicationapiv1alpha1.Component
			testCtx    context.Context
		)

		BeforeEach(func() {
			testCtx = context.Background()
			component = nudgeSampleComponent("test-comp", "test-ns", nil)
		})

		It("returns zero-value options when no ConfigMap exists", func() {
			fakeClient = fake.NewClientBuilder().WithScheme(nudgeTestScheme()).Build()

			opts, err := nudging.ReadCustomRenovateConfigMap(testCtx, fakeClient, component)
			Expect(err).NotTo(HaveOccurred())
			Expect(opts).NotTo(BeNil())
			Expect(opts.Automerge).To(BeFalse())
		})

		It("reads from per-component annotation-referenced ConfigMap", func() {
			cm := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: "custom-renovate-cm", Namespace: "test-ns"},
				Data: map[string]string{
					"automerge":   "true",
					"ignoreTests": "true",
				},
			}
			fakeClient = fake.NewClientBuilder().
				WithScheme(nudgeTestScheme()).
				WithObjects(cm).
				Build()

			component.Annotations = map[string]string{
				tektonconsts.CustomRenovateConfigMapAnnotation: "custom-renovate-cm",
			}

			opts, err := nudging.ReadCustomRenovateConfigMap(testCtx, fakeClient, component)
			Expect(err).NotTo(HaveOccurred())
			Expect(opts.Automerge).To(BeTrue())
			Expect(opts.IgnoreTests).To(BeTrue())
		})

		It("falls back to namespace-wide ConfigMap when no annotation is set", func() {
			cm := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: tektonconsts.NamespaceWideRenovateConfigMapName, Namespace: "test-ns"},
				Data: map[string]string{
					"automergeType": "branch",
				},
			}
			fakeClient = fake.NewClientBuilder().
				WithScheme(nudgeTestScheme()).
				WithObjects(cm).
				Build()

			opts, err := nudging.ReadCustomRenovateConfigMap(testCtx, fakeClient, component)
			Expect(err).NotTo(HaveOccurred())
			Expect(opts.AutomergeType).To(Equal("branch"))
		})

		It("returns zero-value when annotation-referenced ConfigMap does not exist (not-found is not an error)", func() {
			fakeClient = fake.NewClientBuilder().WithScheme(nudgeTestScheme()).Build()

			component.Annotations = map[string]string{
				tektonconsts.CustomRenovateConfigMapAnnotation: "nonexistent-cm",
			}

			opts, err := nudging.ReadCustomRenovateConfigMap(testCtx, fakeClient, component)
			Expect(err).NotTo(HaveOccurred())
			Expect(opts).NotTo(BeNil())
		})

		It("defaults platformAutomerge to true when key is absent", func() {
			cm := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: tektonconsts.NamespaceWideRenovateConfigMapName, Namespace: "test-ns"},
				Data:       map[string]string{},
			}
			fakeClient = fake.NewClientBuilder().
				WithScheme(nudgeTestScheme()).
				WithObjects(cm).
				Build()

			opts, err := nudging.ReadCustomRenovateConfigMap(testCtx, fakeClient, component)
			Expect(err).NotTo(HaveOccurred())
			Expect(opts.PlatformAutomerge).To(BeTrue())
		})

		It("parses platformAutomerge as false when explicitly set", func() {
			cm := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: tektonconsts.NamespaceWideRenovateConfigMapName, Namespace: "test-ns"},
				Data: map[string]string{
					"platformAutomerge": "false",
				},
			}
			fakeClient = fake.NewClientBuilder().
				WithScheme(nudgeTestScheme()).
				WithObjects(cm).
				Build()

			opts, err := nudging.ReadCustomRenovateConfigMap(testCtx, fakeClient, component)
			Expect(err).NotTo(HaveOccurred())
			Expect(opts.PlatformAutomerge).To(BeFalse())
		})

		It("parses comma-separated fileMatch", func() {
			cm := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: tektonconsts.NamespaceWideRenovateConfigMapName, Namespace: "test-ns"},
				Data: map[string]string{
					"fileMatch": ".*Dockerfile.*, .*.yaml, .*Containerfile.*",
				},
			}
			fakeClient = fake.NewClientBuilder().
				WithScheme(nudgeTestScheme()).
				WithObjects(cm).
				Build()

			opts, err := nudging.ReadCustomRenovateConfigMap(testCtx, fakeClient, component)
			Expect(err).NotTo(HaveOccurred())
			Expect(opts.FileMatch).To(Equal([]string{".*Dockerfile.*", ".*.yaml", ".*Containerfile.*"}))
		})

		It("parses semicolon-separated automergeSchedule", func() {
			cm := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: tektonconsts.NamespaceWideRenovateConfigMapName, Namespace: "test-ns"},
				Data: map[string]string{
					"automergeSchedule": "after 10pm; before 5am",
				},
			}
			fakeClient = fake.NewClientBuilder().
				WithScheme(nudgeTestScheme()).
				WithObjects(cm).
				Build()

			opts, err := nudging.ReadCustomRenovateConfigMap(testCtx, fakeClient, component)
			Expect(err).NotTo(HaveOccurred())
			Expect(opts.AutomergeSchedule).To(Equal([]string{"after 10pm", "before 5am"}))
		})

		It("parses comma-separated labels", func() {
			cm := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: tektonconsts.NamespaceWideRenovateConfigMapName, Namespace: "test-ns"},
				Data: map[string]string{
					"labels": "label-a, label-b",
				},
			}
			fakeClient = fake.NewClientBuilder().
				WithScheme(nudgeTestScheme()).
				WithObjects(cm).
				Build()

			opts, err := nudging.ReadCustomRenovateConfigMap(testCtx, fakeClient, component)
			Expect(err).NotTo(HaveOccurred())
			Expect(opts.Labels).To(Equal([]string{"label-a", "label-b"}))
		})

		It("reads commitMessagePrefix and commitMessageSuffix", func() {
			cm := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: tektonconsts.NamespaceWideRenovateConfigMapName, Namespace: "test-ns"},
				Data: map[string]string{
					"commitMessagePrefix": "chore:",
					"commitMessageSuffix": "[auto]",
				},
			}
			fakeClient = fake.NewClientBuilder().
				WithScheme(nudgeTestScheme()).
				WithObjects(cm).
				Build()

			opts, err := nudging.ReadCustomRenovateConfigMap(testCtx, fakeClient, component)
			Expect(err).NotTo(HaveOccurred())
			Expect(opts.CommitMessagePrefix).To(Equal("chore:"))
			Expect(opts.CommitMessageSuffix).To(Equal("[auto]"))
		})

		It("parses gitLabIgnoreApprovals", func() {
			cm := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: tektonconsts.NamespaceWideRenovateConfigMapName, Namespace: "test-ns"},
				Data: map[string]string{
					"gitLabIgnoreApprovals": "true",
				},
			}
			fakeClient = fake.NewClientBuilder().
				WithScheme(nudgeTestScheme()).
				WithObjects(cm).
				Build()

			opts, err := nudging.ReadCustomRenovateConfigMap(testCtx, fakeClient, component)
			Expect(err).NotTo(HaveOccurred())
			Expect(opts.GitLabIgnoreApprovals).To(BeTrue())
		})
	})

	// ------------------------------------------------------------------
	// Helper functions (tested via exported API)
	// ------------------------------------------------------------------
	Describe("RandomString", func() {
		It("returns a string of the requested length", func() {
			s := nudging.RandomString(10)
			Expect(s).To(HaveLen(10))
		})

		It("returns different values on successive calls", func() {
			s1 := nudging.RandomString(16)
			s2 := nudging.RandomString(16)
			Expect(s1).NotTo(Equal(s2))
		})

		It("returns only hex characters", func() {
			s := nudging.RandomString(20)
			Expect(s).To(MatchRegexp("^[a-f0-9]+$"))
		})
	})

	// joinNudgedComponentNames and extractCommitHash are unexported, so we
	// test them indirectly through CreateNudgePipelineRun annotations.
	Describe("unexported helpers (tested indirectly via CreateNudgePipelineRun)", func() {
		It("joinNudgedComponentNames joins multiple target names with spaces", func() {
			testCtx := context.Background()
			scheme := nudgeTestScheme()
			sa := &corev1.ServiceAccount{
				ObjectMeta: metav1.ObjectMeta{Name: "appstudio-pipeline", Namespace: "test-ns"},
			}
			fc := fake.NewClientBuilder().WithScheme(scheme).WithObjects(sa).Build()

			plr := &tektonv1.PipelineRun{
				ObjectMeta: metav1.ObjectMeta{Name: "build-plr", Namespace: "test-ns"},
				Spec:       tektonv1.PipelineRunSpec{},
			}
			buildResult := &nudging.NudgeBuildResult{
				BuiltImageRepository: "quay.io/org/img",
				BuiltImageTag:        "v1",
				Digest:               "sha256:aaa",
				FileMatches:          ".*.yaml",
				SourceComponentName:  "src",
				GitRepoAtShaLink:     "https://github.com/o/r/commit/aabbccddaabbccddaabbccddaabbccddaabbccdd",
			}
			targets := []nudging.NudgeTarget{
				{ComponentName: "comp-a", GitProvider: "github", Username: "u", GitAuthor: "A <a@b.c>",
					Token: "t", Endpoint: "https://api.github.com",
					Repositories:        []nudging.RenovateRepository{{Repository: "o/a"}},
					ImageRepositoryHost: "quay.io", ImageRepositoryUsername: "r", ImageRepositoryPassword: "s"},
				{ComponentName: "comp-b", GitProvider: "github", Username: "u", GitAuthor: "A <a@b.c>",
					Token: "t", Endpoint: "https://api.github.com",
					Repositories:        []nudging.RenovateRepository{{Repository: "o/b"}},
					ImageRepositoryHost: "quay.io", ImageRepositoryUsername: "r", ImageRepositoryPassword: "s"},
				{ComponentName: "comp-c", GitProvider: "github", Username: "u", GitAuthor: "A <a@b.c>",
					Token: "t", Endpoint: "https://api.github.com",
					Repositories:        []nudging.RenovateRepository{{Repository: "o/c"}},
					ImageRepositoryHost: "quay.io", ImageRepositoryUsername: "r", ImageRepositoryPassword: "s"},
			}

			Expect(nudging.CreateNudgePipelineRun(testCtx, fc, plr, targets, buildResult, false)).To(Succeed())

			plrList := &tektonv1.PipelineRunList{}
			Expect(fc.List(testCtx, plrList, client.InNamespace("test-ns"))).To(Succeed())
			Expect(plrList.Items[0].Annotations[tektonconsts.NudgedComponentsAnnotation]).To(Equal("comp-a comp-b comp-c"))
		})

		DescribeTable("extractCommitHash tested via nudging-commit annotation",
			func(gitRepoAtShaLink, expectedCommit string) {
				testCtx := context.Background()
				scheme := nudgeTestScheme()
				sa := &corev1.ServiceAccount{
					ObjectMeta: metav1.ObjectMeta{Name: "appstudio-pipeline", Namespace: "test-ns"},
				}
				fc := fake.NewClientBuilder().WithScheme(scheme).WithObjects(sa).Build()

				plr := &tektonv1.PipelineRun{
					ObjectMeta: metav1.ObjectMeta{Name: "build-plr", Namespace: "test-ns"},
					Spec:       tektonv1.PipelineRunSpec{},
				}
				buildResult := &nudging.NudgeBuildResult{
					BuiltImageRepository: "quay.io/org/img",
					BuiltImageTag:        "v1",
					Digest:               "sha256:aaa",
					FileMatches:          ".*.yaml",
					SourceComponentName:  "src",
					GitRepoAtShaLink:     gitRepoAtShaLink,
				}
				targets := []nudging.NudgeTarget{{
					ComponentName: "d", GitProvider: "github", Username: "u", GitAuthor: "A <a@b.c>",
					Token: "t", Endpoint: "https://api.github.com",
					Repositories:        []nudging.RenovateRepository{{Repository: "o/d"}},
					ImageRepositoryHost: "quay.io", ImageRepositoryUsername: "r", ImageRepositoryPassword: "s",
				}}

				Expect(nudging.CreateNudgePipelineRun(testCtx, fc, plr, targets, buildResult, false)).To(Succeed())

				plrList := &tektonv1.PipelineRunList{}
				Expect(fc.List(testCtx, plrList, client.InNamespace("test-ns"))).To(Succeed())
				Expect(plrList.Items[0].Annotations[tektonconsts.NudgingCommitAnnotation]).To(Equal(expectedCommit))
			},
			Entry("valid GitHub commit URL",
				"https://github.com/org/repo/commit/aabbccddaabbccddaabbccddaabbccddaabbccdd",
				"aabbccddaabbccddaabbccddaabbccddaabbccdd",
			),
			Entry("URL without a valid hash at the end",
				"https://github.com/org/repo/tree/main",
				"",
			),
			Entry("empty string",
				"",
				"",
			),
		)
	})

	Describe("Nudge PipelineRun naming", func() {
		It("derives stable names from build PipelineRun UIDs and batched targets", func() {
			buildPLR := &tektonv1.PipelineRun{
				ObjectMeta: metav1.ObjectMeta{UID: "build-uid-123"},
			}
			immediate := nudging.NudgePipelineRunNameForBuild(buildPLR)
			batched := nudging.NudgePipelineRunNameForBatchedTarget(buildPLR, "downstream")
			fromUID := nudging.NudgePipelineRunNameForBatchedTargetUID(buildPLR.UID, "downstream")

			Expect(immediate).To(HavePrefix("renovate-pipeline-"))
			Expect(batched).To(HavePrefix("renovate-pipeline-"))
			Expect(fromUID).To(Equal(batched))
			Expect(immediate).NotTo(Equal(batched))
		})
	})
})

// caVolumeSource returns the ConfigMap name the CA volume of the PipelineRun mounts, or "".
func caVolumeSource(plr *tektonv1.PipelineRun) string {
	for _, v := range plr.Spec.PipelineSpec.Tasks[0].TaskSpec.Volumes {
		if v.Name == tektonconsts.CaVolumeMountName && v.ConfigMap != nil {
			return v.ConfigMap.Name
		}
	}
	return ""
}

func tenantCAConfigMap(data string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: tektonconsts.TenantCaConfigMapName, Namespace: "test-ns"},
		Data:       map[string]string{tektonconsts.CaConfigMapKey: data},
	}
}

var _ = Describe("nudge CA bundle resolution errors", func() {
	var (
		sa            *corev1.ServiceAccount
		nudgingPLR    *tektonv1.PipelineRun
		targets       []nudging.NudgeTarget
		buildResult   *nudging.NudgeBuildResult
		batchTarget   nudging.NudgeTarget
		batchEntries  []nudging.BatchedRenovateEntry
		failTenantGet = interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*corev1.ConfigMap); ok && key.Name == tektonconsts.TenantCaConfigMapName {
					return errors.New("injected CA get failure")
				}
				return c.Get(ctx, key, obj, opts...)
			},
		}
		failCAList = interceptor.Funcs{
			List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if _, ok := list.(*corev1.ConfigMapList); ok {
					return errors.New("injected CA list failure")
				}
				return c.List(ctx, list, opts...)
			},
		}
	)

	BeforeEach(func() {
		sa = &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "appstudio-pipeline", Namespace: "test-ns"}}
		nudgingPLR = &tektonv1.PipelineRun{ObjectMeta: metav1.ObjectMeta{Name: "build-plr", Namespace: "test-ns", UID: "uid-1"}}
		targets = []nudging.NudgeTarget{{ComponentName: "comp", Token: "t", ImageRepositoryHost: "quay.io", ImageRepositoryUsername: "u", ImageRepositoryPassword: "p"}}
		buildResult = &nudging.NudgeBuildResult{BuiltImageRepository: "quay.io/org/img", BuiltImageTag: "v1", Digest: "sha256:aaa", FileMatches: ".*.yaml", SourceComponentName: "src"}
		batchTarget = targets[0]
		batchEntries = []nudging.BatchedRenovateEntry{{BuildResult: buildResult}}
	})

	newClient := func(funcs interceptor.Funcs, objs ...client.Object) client.Client {
		return fake.NewClientBuilder().WithScheme(nudgeTestScheme()).
			WithObjects(append([]client.Object{sa}, objs...)...).WithInterceptorFuncs(funcs).Build()
	}

	It("returns an error when the tenant CA lookup fails (immediate)", func() {
		err := nudging.CreateNudgePipelineRun(context.Background(), newClient(failTenantGet), nudgingPLR, targets, buildResult, false)
		Expect(err).To(MatchError(ContainSubstring("getting CA config map")))
	})

	It("returns an error when the tenant CA lookup fails (batched)", func() {
		_, err := nudging.CreateBatchedNudgePipelineRun(context.Background(), newClient(failTenantGet), nudgingPLR, batchTarget, batchEntries, "b1", 0)
		Expect(err).To(MatchError(ContainSubstring("getting CA config map")))
	})

	It("returns an error when listing the operator CA bundles fails", func() {
		err := nudging.CreateNudgePipelineRun(context.Background(), newClient(failCAList), nudgingPLR, targets, buildResult, false)
		Expect(err).To(MatchError(ContainSubstring("listing CA config maps")))
	})

	It("mounts no CA volume when the operator CA ConfigMap has no bundle", func() {
		c := newClient(interceptor.Funcs{}, &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: "operator-ca", Namespace: "integration-service",
				Labels: map[string]string{tektonconsts.CaConfigMapLabel: "true"}},
		})
		Expect(nudging.CreateNudgePipelineRun(context.Background(), c, nudgingPLR, targets, buildResult, false)).To(Succeed())
		plrList := &tektonv1.PipelineRunList{}
		Expect(c.List(context.Background(), plrList, client.InNamespace("test-ns"))).To(Succeed())
		Expect(caVolumeSource(&plrList.Items[0])).To(BeEmpty())
	})
})
