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

package loader

import (
	"context"
	"sort"
	"time"

	tektonconsts "github.com/konflux-ci/integration-service/tekton/consts"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/gstruct"

	applicationapiv1alpha1 "github.com/konflux-ci/application-api/api/konflux/v1alpha1"
	konfluxv1beta2 "github.com/konflux-ci/integration-service/api/konflux/v1beta2"
	"github.com/konflux-ci/integration-service/api/v1beta2"
	tektonv1 "github.com/tektoncd/pipeline/pkg/apis/pipeline/v1"
	resolutionv1beta1 "github.com/tektoncd/pipeline/pkg/apis/resolution/v1beta1"

	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/selection"
	types "k8s.io/apimachinery/pkg/types"

	oldapplicationapiv1alpha1 "github.com/konflux-ci/application-api/api/v1alpha1"
	imagerepositoryv1alpha1 "github.com/konflux-ci/image-controller/api/v1alpha1"
	"github.com/konflux-ci/integration-service/gitops"
	"github.com/konflux-ci/integration-service/pkg/keys"
	releasev1alpha1 "github.com/konflux-ci/release-service/api/v1alpha1"
	pacv1alpha1 "github.com/openshift-pipelines/pipelines-as-code/pkg/apis/pipelinesascode/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

var _ = Describe("Loader", Ordered, func() {
	var (
		loader                      ObjectLoader
		hasSnapshot                 *oldapplicationapiv1alpha1.Snapshot
		hasCGSnapshot               *oldapplicationapiv1alpha1.Snapshot
		hasGroupSnapshot            *oldapplicationapiv1alpha1.Snapshot
		hasApp                      *oldapplicationapiv1alpha1.Application
		hasComponentGroup1          *konfluxv1beta2.ComponentGroup
		hasComponentGroup2          *konfluxv1beta2.ComponentGroup
		hasContainerCompGroup       *konfluxv1beta2.ComponentGroup
		hasComp                     *oldapplicationapiv1alpha1.Component
		integrationTestScenario     *v1beta2.IntegrationTestScenario
		integrationTestScenarioOpt  *v1beta2.IntegrationTestScenario
		integrationTestScenarioCG   *v1beta2.IntegrationTestScenario
		hasCGSnapshotForLoaderTests *oldapplicationapiv1alpha1.Snapshot
		successfulTaskRun           *tektonv1.TaskRun
		taskRunSample               *tektonv1.TaskRun
		buildPipelineRun            *tektonv1.PipelineRun
		integrationPipelineRun      *tektonv1.PipelineRun
	)

	const (
		SampleRepoLink         = "https://github.com/devfile-samples/devfile-sample-java-springboot-basic"
		applicationName        = "application-sample"
		componentGroupName     = "component-group-sample"
		snapshotName           = "snapshot-sample"
		cgSnapshotName         = "componentgroup-snapshot-sample"
		groupSnapshotName      = "group-snapshot-sample"
		sample_image           = "quay.io/redhat-appstudio/sample-image"
		sample_revision        = "random-value"
		namespace              = "default"
		prGroupSha             = "featuresha"
		prGroup                = "feature"
		mergeQueueHash         = "merge-queue-hash"
		mergeQueueSourceBranch = "gh-readonly-queue/main/pr-2987-bda9b312bf224a6b5fb1e7ed6ae76dd9e6b1b75b"
	)

	BeforeAll(func() {
		loader = NewLoader()

		hasApp = &oldapplicationapiv1alpha1.Application{
			ObjectMeta: metav1.ObjectMeta{
				Name:      applicationName,
				Namespace: "default",
			},
			Spec: oldapplicationapiv1alpha1.ApplicationSpec{
				DisplayName: "application-sample",
				Description: "This is an example application",
			},
		}
		Expect(k8sClient.Create(ctx, hasApp)).Should(Succeed())

		hasComponentGroup1 = &konfluxv1beta2.ComponentGroup{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "componentgroup-1",
				Namespace: "default",
			},
			Spec: konfluxv1beta2.ComponentGroupSpec{
				Components: []konfluxv1beta2.ComponentReference{
					{
						Name: "component-sample",
						ComponentVersion: konfluxv1beta2.ComponentVersionReference{
							Name: "main",
						},
					},
				},
			},
		}
		Expect(k8sClient.Create(ctx, hasComponentGroup1)).Should(Succeed())

		hasComponentGroup2 = &konfluxv1beta2.ComponentGroup{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "componentgroup-2",
				Namespace: "default",
			},
			Spec: konfluxv1beta2.ComponentGroupSpec{
				Components: []konfluxv1beta2.ComponentReference{
					{
						Name: "component-sample",
						ComponentVersion: konfluxv1beta2.ComponentVersionReference{
							Name: "main",
						},
					},
				},
			},
		}
		Expect(k8sClient.Create(ctx, hasComponentGroup2)).Should(Succeed())

		hasContainerCompGroup = &konfluxv1beta2.ComponentGroup{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "container-componentgroup",
				Namespace: "default",
			},
			Spec: konfluxv1beta2.ComponentGroupSpec{
				Components: []konfluxv1beta2.ComponentReference{
					{
						Name: "componentgroup-1",
						Kind: "componentgroup",
					},
					{
						Name: "componentgroup-2",
						Kind: "componentgroup",
					},
				},
			},
		}
		Expect(k8sClient.Create(ctx, hasContainerCompGroup)).Should(Succeed())

		hasComp = &oldapplicationapiv1alpha1.Component{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "component-sample",
				Namespace: "default",
			},
			Spec: oldapplicationapiv1alpha1.ComponentSpec{
				ComponentName:  "component-sample",
				Application:    applicationName,
				ContainerImage: "",
				Source: oldapplicationapiv1alpha1.ComponentSource{
					ComponentSourceUnion: oldapplicationapiv1alpha1.ComponentSourceUnion{
						GitSource: &oldapplicationapiv1alpha1.GitSource{
							URL: SampleRepoLink,
						},
					},
				},
			},
			Status: oldapplicationapiv1alpha1.ComponentStatus{
				LastBuiltCommit: "",
			},
		}
		Expect(k8sClient.Create(ctx, hasComp)).Should(Succeed())

		hasSnapshot = &oldapplicationapiv1alpha1.Snapshot{
			ObjectMeta: metav1.ObjectMeta{
				Name:      snapshotName,
				Namespace: "default",
				Labels: map[string]string{
					gitops.SnapshotTypeLabel:                   "component",
					gitops.SnapshotComponentLabel:              "component-sample",
					gitops.BuildPipelineRunNameLabel:           "pipelinerun-sample",
					gitops.PRGroupHashLabel:                    prGroupSha,
					gitops.PipelineAsCodeEventTypeLabel:        "pull_request",
					gitops.PipelineAsCodePullRequestAnnotation: "1",
					gitops.ApplicationNameLabel:                hasApp.Name,
				},
				Annotations: map[string]string{
					gitops.PipelineAsCodeInstallationIDAnnotation: "123",
				},
			},
			Spec: oldapplicationapiv1alpha1.SnapshotSpec{
				Application: hasApp.Name,
				Components: []oldapplicationapiv1alpha1.SnapshotComponent{
					{
						Name:           "component-sample",
						ContainerImage: sample_image,
						Source: oldapplicationapiv1alpha1.ComponentSource{
							ComponentSourceUnion: oldapplicationapiv1alpha1.ComponentSourceUnion{
								GitSource: &oldapplicationapiv1alpha1.GitSource{
									Revision: sample_revision,
								},
							},
						},
					},
				},
			},
		}
		Expect(k8sClient.Create(ctx, hasSnapshot)).Should(Succeed())

		hasCGSnapshot = &oldapplicationapiv1alpha1.Snapshot{
			ObjectMeta: metav1.ObjectMeta{
				Name:      cgSnapshotName,
				Namespace: "default",
				Labels: map[string]string{
					gitops.SnapshotTypeLabel:                   "component",
					gitops.SnapshotComponentLabel:              "component-sample",
					gitops.BuildPipelineRunNameLabel:           "pipelinerun-sample",
					gitops.PRGroupHashLabel:                    prGroupSha,
					gitops.PipelineAsCodeEventTypeLabel:        "pull_request",
					gitops.PipelineAsCodePullRequestAnnotation: "1",
					gitops.ComponentGroupNameLabel:             hasComponentGroup1.Name,
				},
				Annotations: map[string]string{
					gitops.PipelineAsCodeInstallationIDAnnotation: "123",
				},
			},
			Spec: oldapplicationapiv1alpha1.SnapshotSpec{
				ComponentGroup: hasComponentGroup1.Name,
				Components: []oldapplicationapiv1alpha1.SnapshotComponent{
					{
						Name:           "component-sample",
						ContainerImage: sample_image,
						Source: oldapplicationapiv1alpha1.ComponentSource{
							ComponentSourceUnion: oldapplicationapiv1alpha1.ComponentSourceUnion{
								GitSource: &oldapplicationapiv1alpha1.GitSource{
									Revision: sample_revision,
								},
							},
						},
					},
				},
			},
		}
		Expect(k8sClient.Create(ctx, hasCGSnapshot)).Should(Succeed())

		hasGroupSnapshot = &oldapplicationapiv1alpha1.Snapshot{
			ObjectMeta: metav1.ObjectMeta{
				Name:      groupSnapshotName,
				Namespace: "default",
				Labels: map[string]string{
					gitops.SnapshotTypeLabel:            "group",
					gitops.PRGroupHashLabel:             prGroupSha,
					gitops.PipelineAsCodeEventTypeLabel: "pull_request",
					gitops.ApplicationNameLabel:         hasApp.Name,
				},
				Annotations: map[string]string{
					gitops.PRGroupAnnotation: prGroup,
				},
			},
			Spec: oldapplicationapiv1alpha1.SnapshotSpec{
				Application: hasApp.Name,
				Components: []oldapplicationapiv1alpha1.SnapshotComponent{
					{
						Name:           "component-sample",
						ContainerImage: sample_image,
						Source: oldapplicationapiv1alpha1.ComponentSource{
							ComponentSourceUnion: oldapplicationapiv1alpha1.ComponentSourceUnion{
								GitSource: &oldapplicationapiv1alpha1.GitSource{
									Revision: sample_revision,
								},
							},
						},
					},
				},
			},
		}
		Expect(k8sClient.Create(ctx, hasGroupSnapshot)).Should(Succeed())

		successfulTaskRun = &tektonv1.TaskRun{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-taskrun-pass",
				Namespace: "default",
			},
			Spec: tektonv1.TaskRunSpec{
				TaskRef: &tektonv1.TaskRef{
					Name: "test-taskrun-pass",
					ResolverRef: tektonv1.ResolverRef{
						Resolver: "bundle",
						Params: tektonv1.Params{
							{
								Name:  "bundle",
								Value: tektonv1.ParamValue{Type: "string", StringVal: "quay.io/kpavic/test-bundle:component-pipeline-pass"},
							},
							{
								Name:  "name",
								Value: tektonv1.ParamValue{Type: "string", StringVal: "test-task"},
							},
						},
					},
				},
			},
		}

		Expect(k8sClient.Create(ctx, successfulTaskRun)).Should(Succeed())

		now := time.Now()
		successfulTaskRun.Status = tektonv1.TaskRunStatus{
			TaskRunStatusFields: tektonv1.TaskRunStatusFields{
				StartTime:      &metav1.Time{Time: now},
				CompletionTime: &metav1.Time{Time: now.Add(5 * time.Minute)},
				Results: []tektonv1.TaskRunResult{
					{
						Name: "HACBS_TEST_OUTPUT",
						Value: *tektonv1.NewStructuredValues(`{
											"result": "SUCCESS",
											"timestamp": "2024-05-22T06:42:21+00:00",
											"failures": 0,
											"successes": 10,
											"warnings": 0
										}`),
					},
				},
			},
		}
		Expect(k8sClient.Status().Update(ctx, successfulTaskRun)).Should(Succeed())

		integrationTestScenario = &v1beta2.IntegrationTestScenario{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "example-pass",
				Namespace: "default",

				Labels: map[string]string{
					"test.appstudio.openshift.io/optional": "false",
				},
			},
			Spec: v1beta2.IntegrationTestScenarioSpec{
				Application: hasApp.Name,
				ResolverRef: v1beta2.ResolverRef{
					Resolver: "git",
					Params: []v1beta2.ResolverParameter{
						{
							Name:  "url",
							Value: "https://github.com/redhat-appstudio/integration-examples.git",
						},
						{
							Name:  "revision",
							Value: "main",
						},
						{
							Name:  "pathInRepo",
							Value: "pipelineruns/integration_pipelinerun_pass.yaml",
						},
					},
				},
			},
		}
		Expect(k8sClient.Create(ctx, integrationTestScenario)).Should(Succeed())

		integrationTestScenarioCG = &v1beta2.IntegrationTestScenario{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "example-pass-componentgroup",
				Namespace: "default",

				Labels: map[string]string{
					"test.appstudio.openshift.io/optional": "false",
				},
			},
			Spec: v1beta2.IntegrationTestScenarioSpec{
				ComponentGroup: hasComponentGroup1.Name,
				ResolverRef: v1beta2.ResolverRef{
					Resolver: "git",
					Params: []v1beta2.ResolverParameter{
						{
							Name:  "url",
							Value: "https://github.com/redhat-appstudio/integration-examples.git",
						},
						{
							Name:  "revision",
							Value: "main",
						},
						{
							Name:  "pathInRepo",
							Value: "pipelineruns/integration_pipelinerun_pass.yaml",
						},
					},
				},
			},
		}
		Expect(k8sClient.Create(ctx, integrationTestScenarioCG)).Should(Succeed())

		integrationTestScenarioOpt = &v1beta2.IntegrationTestScenario{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "example-pass-optional",
				Namespace: "default",

				Labels: map[string]string{
					"test.appstudio.openshift.io/optional": "true",
				},
			},
			Spec: v1beta2.IntegrationTestScenarioSpec{
				Application: hasApp.Name,
				ResolverRef: v1beta2.ResolverRef{
					Resolver: "git",
					Params: []v1beta2.ResolverParameter{
						{
							Name:  "url",
							Value: "https://github.com/redhat-appstudio/integration-examples.git",
						},
						{
							Name:  "revision",
							Value: "main",
						},
						{
							Name:  "pathInRepo",
							Value: "pipelineruns/integration_pipelinerun_pass.yaml",
						},
					},
				},
				Contexts: []v1beta2.TestContext{
					{Name: "component_non-existent-component", Description: "Single component testing"},
				},
			},
		}
		Expect(k8sClient.Create(ctx, integrationTestScenarioOpt)).Should(Succeed())

		hasCGSnapshotForLoaderTests = &oldapplicationapiv1alpha1.Snapshot{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "cg-snapshot-loader-test",
				Namespace: "default",
				Labels: map[string]string{
					gitops.SnapshotTypeLabel:      gitops.SnapshotComponentType,
					gitops.SnapshotComponentLabel: "component-sample",
				},
			},
			Spec: oldapplicationapiv1alpha1.SnapshotSpec{
				ComponentGroup: hasComponentGroup1.Name,
				Components: []oldapplicationapiv1alpha1.SnapshotComponent{
					{
						Name:           "component-sample",
						ContainerImage: sample_image,
						Source: oldapplicationapiv1alpha1.ComponentSource{
							ComponentSourceUnion: oldapplicationapiv1alpha1.ComponentSourceUnion{
								GitSource: &oldapplicationapiv1alpha1.GitSource{
									Revision: sample_revision,
								},
							},
						},
					},
				},
			},
		}
		Expect(k8sClient.Create(ctx, hasCGSnapshotForLoaderTests)).Should(Succeed())
		// The Snapshot CRD doesn't yet include the componentGroup field, so the API server
		// strips it during creation. Re-set it on the local object for tests that read it.
		hasCGSnapshotForLoaderTests.Spec.ComponentGroup = hasComponentGroup1.Name

		buildPipelineRun = &tektonv1.PipelineRun{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "pipelinerun-sample",
				Namespace: "default",
				Labels: map[string]string{
					"pipelines.appstudio.openshift.io/type":    "build",
					"pipelines.openshift.io/used-by":           "build-cloud",
					"pipelines.openshift.io/runtime":           "nodejs",
					"pipelines.openshift.io/strategy":          "s2i",
					"appstudio.openshift.io/component":         "component-sample",
					"appstudio.openshift.io/application":       applicationName,
					"appstudio.openshift.io/snapshot":          snapshotName,
					"test.appstudio.openshift.io/scenario":     integrationTestScenario.Name,
					"pipelinesascode.tekton.dev/event-type":    "pull_request",
					"test.appstudio.openshift.io/pr-group-sha": prGroupSha,
					"appstudio.openshift.io/version":           "not-main",
				},
				Annotations: map[string]string{
					"appstudio.redhat.com/updateComponentOnSuccess": "false",
					"appstudio.openshift.io/snapshot":               hasSnapshot.Name,
				},
			},
			Spec: tektonv1.PipelineRunSpec{
				PipelineRef: &tektonv1.PipelineRef{
					Name: "build-pipeline-pass",
					ResolverRef: tektonv1.ResolverRef{
						Resolver: "bundle",
						Params: tektonv1.Params{
							{
								Name:  "bundle",
								Value: tektonv1.ParamValue{Type: "string", StringVal: "quay.io/kpavic/test-bundle:component-pipeline-pass"},
							},
							{
								Name:  "name",
								Value: tektonv1.ParamValue{Type: "string", StringVal: "test-task"},
							},
						},
					},
				},
				Params: []tektonv1.Param{
					{
						Name: "output-image",
						Value: tektonv1.ParamValue{
							Type:      tektonv1.ParamTypeString,
							StringVal: "quay.io/redhat-appstudio/sample-image",
						},
					},
				},
			},
		}
		Expect(k8sClient.Create(ctx, buildPipelineRun)).Should(Succeed())

		buildPipelineRun.Status = tektonv1.PipelineRunStatus{
			PipelineRunStatusFields: tektonv1.PipelineRunStatusFields{
				ChildReferences: []tektonv1.ChildStatusReference{
					{
						Name:             successfulTaskRun.Name,
						PipelineTaskName: "task1",
					},
				},
			},
		}
		Expect(k8sClient.Status().Update(ctx, buildPipelineRun)).Should(Succeed())

		integrationPipelineRun = &tektonv1.PipelineRun{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "pipelinerun-component-sample",
				Namespace: "default",
				Labels: map[string]string{
					"pipelines.appstudio.openshift.io/type":           "test",
					"pac.test.appstudio.openshift.io/url-org":         "redhat-appstudio",
					"pac.test.appstudio.openshift.io/original-prname": "build-service-on-push",
					"pac.test.appstudio.openshift.io/url-repository":  "build-service",
					"pac.test.appstudio.openshift.io/repository":      "build-service-pac",
					"appstudio.openshift.io/snapshot":                 hasSnapshot.Name,
					"test.appstudio.openshift.io/scenario":            integrationTestScenario.Name,
					"appstudio.openshift.io/application":              hasApp.Name,
					"appstudio.openshift.io/component":                hasComp.Name,
				},
				Annotations: map[string]string{
					"pac.test.appstudio.openshift.io/on-target-branch": "[main]",
				},
			},
			Spec: tektonv1.PipelineRunSpec{
				PipelineRef: &tektonv1.PipelineRef{
					Name: "component-pipeline-pass",
					ResolverRef: tektonv1.ResolverRef{
						Resolver: "bundle",
						Params: tektonv1.Params{
							{
								Name:  "bundle",
								Value: tektonv1.ParamValue{Type: "string", StringVal: "quay.io/redhat-appstudio/test-bundle:component-pipeline-pass"},
							},
							{
								Name:  "name",
								Value: tektonv1.ParamValue{Type: "string", StringVal: "test-task"},
							},
						},
					},
				},
			},
		}

		Expect(k8sClient.Create(ctx, integrationPipelineRun)).Should(Succeed())

		taskRunSample = &tektonv1.TaskRun{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "taskrun-sample",
				Namespace: "default",
				Labels: map[string]string{
					"tekton.dev/pipelineRun": buildPipelineRun.Name,
				},
			},
		}
		Expect(k8sClient.Create(ctx, taskRunSample)).Should(Succeed())
	})

	deleteComponentGroup := func(cg *konfluxv1beta2.ComponentGroup) {
		err := k8sClient.Delete(ctx, cg)
		Expect(err == nil || k8serrors.IsNotFound(err)).To(BeTrue())

		// Wait for the component group to be removed
		Eventually(func() bool {
			tmpCg := &konfluxv1beta2.ComponentGroup{}
			err := k8sClient.Get(ctx, types.NamespacedName{
				Namespace: cg.Namespace,
				Name:      cg.Name,
			}, tmpCg)
			return k8serrors.IsNotFound(err)
		}, time.Second*10).Should(BeTrue())
	}

	AfterAll(func() {
		_ = k8sClient.Delete(ctx, hasSnapshot)
		_ = k8sClient.Delete(ctx, hasCGSnapshotForLoaderTests)
		_ = k8sClient.Delete(ctx, buildPipelineRun)
		_ = k8sClient.Delete(ctx, integrationPipelineRun)
		_ = k8sClient.Delete(ctx, successfulTaskRun)
		_ = k8sClient.Delete(ctx, integrationTestScenario)
		_ = k8sClient.Delete(ctx, integrationTestScenarioCG)
		_ = k8sClient.Delete(ctx, hasApp)
		_ = k8sClient.Delete(ctx, hasComp)
		deleteComponentGroup(hasComponentGroup1)
		deleteComponentGroup(hasComponentGroup2)
		deleteComponentGroup(hasContainerCompGroup)
	})

	createReleasePlan := func(releasePlan *releasev1alpha1.ReleasePlan) {
		Expect(k8sClient.Create(ctx, releasePlan)).Should(Succeed())

		// Wait for the release plan to be created
		Eventually(func() bool {
			tmpPlan := &releasev1alpha1.ReleasePlan{}
			err := k8sClient.Get(ctx, types.NamespacedName{
				Namespace: releasePlan.Namespace,
				Name:      releasePlan.Name,
			}, tmpPlan)
			return err == nil
		}, time.Second*10).Should(BeTrue())
	}

	deleteReleasePlan := func(releasePlan *releasev1alpha1.ReleasePlan) {
		err := k8sClient.Delete(ctx, releasePlan)
		Expect(err == nil || k8serrors.IsNotFound(err)).To(BeTrue())

		// Wait for the release plan to be removed
		Eventually(func() bool {
			tmpPlan := &releasev1alpha1.ReleasePlan{}
			err := k8sClient.Get(ctx, types.NamespacedName{
				Namespace: releasePlan.Namespace,
				Name:      releasePlan.Name,
			}, tmpPlan)
			return k8serrors.IsNotFound(err)
		}, time.Second*10).Should(BeTrue())
	}

	createPipelineRun := func(pipelineRun *tektonv1.PipelineRun) {
		Expect(k8sClient.Create(ctx, pipelineRun)).Should(Succeed())

		// Wait for the pipelineRun to be created
		Eventually(func() bool {
			tmpPlr := &tektonv1.PipelineRun{}
			err := k8sClient.Get(ctx, types.NamespacedName{
				Namespace: pipelineRun.Namespace,
				Name:      pipelineRun.Name,
			}, tmpPlr)
			return err == nil
		}, time.Second*10).Should(BeTrue())
	}

	deletePipelineRun := func(pipelineRun *tektonv1.PipelineRun) {
		err := k8sClient.Delete(ctx, pipelineRun)
		Expect(err == nil || k8serrors.IsNotFound(err)).To(BeTrue())

		// Wait for the release plan to be removed
		Eventually(func() bool {
			tmpPlr := &tektonv1.PipelineRun{}
			err := k8sClient.Get(ctx, types.NamespacedName{
				Namespace: pipelineRun.Namespace,
				Name:      pipelineRun.Name,
			}, tmpPlr)
			return k8serrors.IsNotFound(err)
		}, time.Second*10).Should(BeTrue())
	}

	createSnapshot := func(snapshot *oldapplicationapiv1alpha1.Snapshot) {
		Expect(k8sClient.Create(ctx, snapshot)).Should(Succeed())

		// Wait for the pipelineRun plan to be created
		Eventually(func() bool {
			tmpSnapshot := &oldapplicationapiv1alpha1.Snapshot{}
			err := k8sClient.Get(ctx, types.NamespacedName{
				Namespace: snapshot.Namespace,
				Name:      snapshot.Name,
			}, tmpSnapshot)
			return err == nil
		}, time.Second*10).Should(BeTrue())
	}

	deleteSnapshot := func(snapshot *oldapplicationapiv1alpha1.Snapshot) {
		err := k8sClient.Delete(ctx, snapshot)
		Expect(err == nil || k8serrors.IsNotFound(err)).To(BeTrue())

		// Wait for the release plan to be removed
		Eventually(func() bool {
			tmpSnapshot := &oldapplicationapiv1alpha1.Snapshot{}
			err := k8sClient.Get(ctx, types.NamespacedName{
				Namespace: snapshot.Namespace,
				Name:      snapshot.Name,
			}, tmpSnapshot)
			return k8serrors.IsNotFound(err)
		}, time.Second*10).Should(BeTrue())
	}

	It("ensures all Releases exists when HACBSTests succeeded", func() {
		Expect(k8sClient).NotTo(BeNil())
		Expect(ctx).NotTo(BeNil())
		Expect(hasSnapshot).NotTo(BeNil())
		err := gitops.MarkSnapshotAsPassed(ctx, k8sClient, hasSnapshot, "test passed")
		Expect(err).To(Succeed())
		Expect(gitops.HaveAppStudioTestsSucceeded(hasSnapshot)).To(BeTrue())

		// Normally we would Ensure that releases exist here, but that requires
		// importing the snapshot package which causes an import cycle

		releases, err := loader.GetReleasesWithSnapshot(ctx, k8sClient, hasSnapshot)
		Expect(err).ToNot(HaveOccurred())
		Expect(releases).NotTo(BeNil())
		for _, release := range *releases {
			Expect(k8sClient.Delete(ctx, &release)).Should(Succeed())
		}
	})

	It("ensures all ReleasePlanAdmissions can be found across namespaces", func() {
		releasePlanAdmission := &releasev1alpha1.ReleasePlanAdmission{
			ObjectMeta: metav1.ObjectMeta{Name: "loader-test-rpa", Namespace: "default"},
			Spec: releasev1alpha1.ReleasePlanAdmissionSpec{
				Applications: []string{"loader-test-application"},
				Origin:       "default",
				Policy:       "loader-test-policy",
				Data:         &runtime.RawExtension{Raw: []byte(`{"mapping":{"components":[]}}`)},
			},
		}
		Expect(k8sClient.Create(ctx, releasePlanAdmission)).To(Succeed())
		DeferCleanup(func() {
			err := k8sClient.Delete(ctx, releasePlanAdmission)
			Expect(err == nil || k8serrors.IsNotFound(err)).To(BeTrue())
		})

		Eventually(func(g Gomega) {
			releasePlanAdmissions, err := loader.GetReleasePlanAdmissions(ctx, k8sClient)
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(releasePlanAdmissions).NotTo(BeNil())
			names := make([]string, 0, len(*releasePlanAdmissions))
			for i := range *releasePlanAdmissions {
				names = append(names, (*releasePlanAdmissions)[i].Name)
			}
			g.Expect(names).To(ContainElement("loader-test-rpa"))
		}, time.Second*5).Should(Succeed())
	})

	It("returns an error when ReleasePlanAdmissions cannot be listed", func() {
		brokenClient := fake.NewClientBuilder().WithScheme(runtime.NewScheme()).Build()
		_, err := loader.GetReleasePlanAdmissions(ctx, brokenClient)
		Expect(err).To(HaveOccurred())
	})

	It("ensures the Application Components can be found ", func() {
		applicationComponents, err := loader.GetAllApplicationComponents(ctx, k8sClient, hasApp)
		Expect(err).ToNot(HaveOccurred())
		Expect(applicationComponents).NotTo(BeNil())
	})

	It("ensures the Components in Namespace can be found ", func() {
		namespaceComponents, err := loader.GetAllComponentsInNamespace(ctx, k8sClient, namespace)
		Expect(err).ToNot(HaveOccurred())
		Expect(namespaceComponents).NotTo(BeNil())
	})

	It("ensures we can get an Application from a Snapshot [APPLICATION]", func() {
		app, err := loader.GetApplicationFromSnapshot(ctx, k8sClient, hasSnapshot)
		Expect(err).ToNot(HaveOccurred())
		Expect(app).NotTo(BeNil())
		Expect(app.ObjectMeta).To(Equal(hasApp.ObjectMeta))
	})

	It("ensures we can get a ComponentGroup from a Snapshot", func() {
		cg, err := loader.GetComponentGroupFromSnapshot(ctx, k8sClient, hasCGSnapshotForLoaderTests)
		Expect(err).ToNot(HaveOccurred())
		Expect(cg).NotTo(BeNil())
		Expect(cg.Name).To(Equal(hasComponentGroup1.Name))
	})

	It("ensures we can get a Component from a Snapshot ", func() {
		comp, err := loader.GetComponentFromSnapshot(ctx, k8sClient, hasSnapshot)
		Expect(err).ToNot(HaveOccurred())
		Expect(comp).NotTo(BeNil())
		Expect(comp.ObjectMeta).To(Equal(hasComp.ObjectMeta))
	})

	It("ensures we can get a Component from a new-style Snapshot label", func() {
		newStyleSnapshot := hasSnapshot.DeepCopy()
		delete(newStyleSnapshot.Labels, gitops.SnapshotComponentLabel)
		newStyleSnapshot.Labels[keys.BuildComponent().New] = hasComp.Name

		comp, err := loader.GetComponentFromSnapshot(ctx, k8sClient, newStyleSnapshot)
		Expect(err).ToNot(HaveOccurred())
		Expect(comp).NotTo(BeNil())
		Expect(comp.ObjectMeta).To(Equal(hasComp.ObjectMeta))
	})

	It("ensures a non-nil error is returned when we cannot get a Component from a Snapshot if the label is missing", func() {
		// Temporarily remove the component label from Snapshot
		delete(hasSnapshot.Labels, gitops.SnapshotComponentLabel)

		comp, err := loader.GetComponentFromSnapshot(ctx, k8sClient, hasSnapshot)
		Expect(err).To(HaveOccurred())
		Expect(comp).To(BeNil())

		// Restore the component label
		hasSnapshot.Labels[gitops.SnapshotComponentLabel] = hasComp.Name
	})

	It("ensures we can get a Component from a Pipeline Run ", func() {
		comp, err := loader.GetComponentFromPipelineRun(ctx, k8sClient, buildPipelineRun)
		Expect(err).ToNot(HaveOccurred())
		Expect(comp).NotTo(BeNil())
		Expect(comp.ObjectMeta).To(Equal(hasComp.ObjectMeta))
	})

	It("returns no Component when a PipelineRun has no component label", func() {
		pipelineRun := buildPipelineRun.DeepCopy()
		delete(pipelineRun.Labels, keys.BuildComponent().Old)
		delete(pipelineRun.Labels, keys.BuildComponent().New)

		comp, err := loader.GetComponentFromPipelineRun(ctx, k8sClient, pipelineRun)
		Expect(err).NotTo(HaveOccurred())
		Expect(comp).To(BeNil())
	})

	It("ensures a new-style component label is preferred on a Pipeline Run", func() {
		newComponent := &applicationapiv1alpha1.Component{
			ObjectMeta: metav1.ObjectMeta{Name: hasComp.Name, Namespace: hasComp.Namespace},
			Spec: applicationapiv1alpha1.ComponentSpec{
				Source: applicationapiv1alpha1.ComponentSource{GitURL: SampleRepoLink},
			},
		}
		Expect(k8sClient.Create(ctx, newComponent)).To(Succeed())
		DeferCleanup(func() {
			_ = k8sClient.Delete(ctx, newComponent)
		})

		newStylePipelineRun := buildPipelineRun.DeepCopy()
		delete(newStylePipelineRun.Labels, tektonconsts.PipelineRunComponentLabel)
		newStylePipelineRun.Labels[keys.BuildComponent().New] = hasComp.Name

		comp, err := loader.GetComponentFromPipelineRun(ctx, k8sClient, newStylePipelineRun)
		Expect(err).ToNot(HaveOccurred())
		Expect(comp).NotTo(BeNil())
		Expect(comp.Name).To(Equal(hasComp.Name))
		Expect(comp.Namespace).To(Equal(hasComp.Namespace))
	})

	It("ensures we can get the application from the Pipeline Run", func() {
		app, err := loader.GetApplicationFromPipelineRun(ctx, k8sClient, buildPipelineRun)
		Expect(err).ToNot(HaveOccurred())
		Expect(app).NotTo(BeNil())
		Expect(app.ObjectMeta).To(Equal(hasApp.ObjectMeta))
	})

	It("ensures we can get the Application from a Component", func() {
		app, err := loader.GetApplicationFromComponent(ctx, k8sClient, hasComp)
		Expect(err).ToNot(HaveOccurred())
		Expect(app).NotTo(BeNil())
		Expect(app.ObjectMeta).To(Equal(hasApp.ObjectMeta))
	})

	It("ensures we can get the Snapshot from a Pipeline Run", func() {
		snapshot, err := loader.GetSnapshotFromPipelineRun(ctx, k8sClient, buildPipelineRun)
		Expect(err).ToNot(HaveOccurred())
		Expect(snapshot).NotTo(BeNil())
		Expect(snapshot.ObjectMeta).To(Equal(hasSnapshot.ObjectMeta))
	})

	It("ensures we can get the Snapshot from a Pipeline Run with a new-style snapshot annotation", func() {
		pipelineRun := buildPipelineRun.DeepCopy()
		pipelineRun.Labels = map[string]string{
			keys.SnapshotName().New: hasSnapshot.Name,
		}

		snapshot, err := loader.GetSnapshotFromPipelineRun(ctx, k8sClient, pipelineRun)
		Expect(err).ToNot(HaveOccurred())
		Expect(snapshot).NotTo(BeNil())
		Expect(snapshot.ObjectMeta).To(Equal(hasSnapshot.ObjectMeta))
	})

	It("ensures we can get the Snapshot from a Pipeline Run [APPLICATION]", func() {
		snapshots, err := loader.GetAllSnapshotsForBuildPipelineRunApplication(ctx, k8sClient, buildPipelineRun)
		Expect(err).ToNot(HaveOccurred())
		Expect(snapshots).NotTo(BeNil())
		Expect(*snapshots).To(HaveLen(2))
		snapshotNames := [...]string{hasSnapshot.Name, hasCGSnapshot.Name}
		Expect(snapshotNames).To(ContainElement(hasSnapshot.Name))
		Expect(snapshotNames).To(ContainElement(hasCGSnapshot.Name))
	})

	It("ensures we can get the Snapshot from a Pipeline Run", func() {
		componentGroupNames := []string{hasComponentGroup1.Name, hasComponentGroup2.Name}

		snapshots, err := loader.GetAllSnapshotsForBuildPipelineRun(ctx, k8sClient, buildPipelineRun, componentGroupNames)
		Expect(err).ToNot(HaveOccurred())
		Expect(snapshots).NotTo(BeNil())
		Expect(*snapshots).To(HaveKey(hasComponentGroup1.Name))
		Expect((*snapshots)[hasComponentGroup1.Name]).To(HaveLen(1))
		Expect((*snapshots)[hasComponentGroup1.Name][0].Name).To(Equal(hasCGSnapshot.Name))
		Expect(*snapshots).To(HaveKey(hasComponentGroup2.Name))
		Expect((*snapshots)[hasComponentGroup2.Name]).To(BeEmpty())
	})

	It("can fetch all pipelineRuns for snapshot and scenario", func() {
		pipelineRuns, err := loader.GetAllPipelineRunsForSnapshotAndScenario(ctx, k8sClient, hasSnapshot, integrationTestScenario)
		Expect(err).ToNot(HaveOccurred())
		Expect(pipelineRuns).NotTo(BeNil())
		Expect(*pipelineRuns).To(HaveLen(1))
		Expect((*pipelineRuns)[0].Name).To(Equal(integrationPipelineRun.Name))
	})

	It("can fetch all integrationTestScenario for application", func() {
		integrationTestScenarios, err := loader.GetAllIntegrationTestScenariosForApplication(ctx, k8sClient, hasApp)
		Expect(err).ToNot(HaveOccurred())
		Expect(integrationTestScenarios).NotTo(BeNil())
		Expect(*integrationTestScenarios).To(HaveLen(2))
	})

	It("can fetch all integrationTestScenario for component groups", func() {
		componentGroups := []konfluxv1beta2.ComponentGroup{*hasComponentGroup1, *hasComponentGroup2}
		integrationTestScenarios, err := loader.GetAllIntegrationTestScenariosForComponentGroups(ctx, k8sClient, &componentGroups)
		Expect(err).ToNot(HaveOccurred())
		Expect(integrationTestScenarios).NotTo(BeNil())
		Expect(*integrationTestScenarios).To(HaveLen(1))
		Expect((*integrationTestScenarios)[0].Name).To(Equal(integrationTestScenarioCG.Name))
	})

	It("can fetch required integrationTestScenario for application [APPLICATION]", func() {
		integrationTestScenarios, err := loader.GetRequiredIntegrationTestScenariosForSnapshotApplication(ctx, k8sClient, hasApp, hasSnapshot)
		Expect(err).ToNot(HaveOccurred())
		Expect(integrationTestScenarios).NotTo(BeNil())
		Expect(*integrationTestScenarios).To(HaveLen(1))
		Expect((*integrationTestScenarios)[0].Name).To(Equal(integrationTestScenario.Name))
	})

	It("can fetch required integrationTestScenario for component group", func() {
		integrationTestScenarios, err := loader.GetRequiredIntegrationTestScenariosForSnapshot(ctx, k8sClient, hasComponentGroup1, hasCGSnapshot)
		Expect(err).ToNot(HaveOccurred())
		Expect(integrationTestScenarios).NotTo(BeNil())
		Expect(*integrationTestScenarios).To(HaveLen(1))
		Expect((*integrationTestScenarios)[0].Name).To(Equal(integrationTestScenarioCG.Name))
	})

	It("can fetch all integrationTestScenario for Snapshot, based on the context [APPLICATION]", func() {
		integrationTestScenarios, err := loader.GetAllIntegrationTestScenariosForSnapshotApplication(ctx, k8sClient, hasApp, hasSnapshot)
		Expect(err).ToNot(HaveOccurred())
		Expect(integrationTestScenarios).NotTo(BeNil())
		Expect(*integrationTestScenarios).To(HaveLen(1))
		Expect((*integrationTestScenarios)[0].Name).To(Equal(integrationTestScenario.Name))
	})

	It("can fetch required integrationTestScenario for snapshot (ComponentGroup model)", func() {
		integrationTestScenarios, err := loader.GetRequiredIntegrationTestScenariosForSnapshot(ctx, k8sClient, hasComponentGroup1, hasCGSnapshotForLoaderTests)
		Expect(err).ToNot(HaveOccurred())
		Expect(integrationTestScenarios).NotTo(BeNil())
		Expect(*integrationTestScenarios).To(HaveLen(1))
		Expect((*integrationTestScenarios)[0].Name).To(Equal(integrationTestScenarioCG.Name))
	})

	It("can fetch all integrationTestScenario for Snapshot, based on the context", func() {
		integrationTestScenarios, err := loader.GetAllIntegrationTestScenariosForSnapshot(ctx, k8sClient, hasComponentGroup1, hasCGSnapshot)
		Expect(err).ToNot(HaveOccurred())
		Expect(integrationTestScenarios).NotTo(BeNil())
		Expect(*integrationTestScenarios).To(HaveLen(1))
		Expect((*integrationTestScenarios)[0].Name).To(Equal(integrationTestScenarioCG.Name))
	})

	It("ensures that all Snapshots for a given application can be found", func() {
		snapshots, err := loader.GetAllSnapshots(ctx, k8sClient, hasApp)
		Expect(err).ToNot(HaveOccurred())
		Expect(*snapshots).To(HaveLen(2))
	})

	It("ensures the ReleasePlan can be gotten for Application [APPLICATION]", func() {
		gottenReleasePlanItems, err := loader.GetAutoReleasePlansForApplication(ctx, k8sClient, hasApp, hasSnapshot, true)
		Expect(err).ToNot(HaveOccurred())
		Expect(gottenReleasePlanItems).NotTo(BeNil())

	})

	It("ensures the ReleasePlan can be gotten for ComponentGroup", func() {
		gottenReleasePlanItems, err := loader.GetAutoReleasePlansForComponentGroup(ctx, k8sClient, hasComponentGroup1, hasSnapshot, true)
		Expect(err).ToNot(HaveOccurred())
		Expect(gottenReleasePlanItems).NotTo(BeNil())

	})

	It("reads new auto-release annotations and default label behavior for ComponentGroup plans", func() {
		annotatedPlan := &releasev1alpha1.ReleasePlan{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "component-group-annotated-release-plan",
				Namespace:   hasComponentGroup1.Namespace,
				Annotations: map[string]string{keys.AutoRelease().New: "true"},
			},
			Spec: releasev1alpha1.ReleasePlanSpec{
				ComponentGroup: hasComponentGroup1.Name,
				Target:         "default",
			},
		}
		defaultPlan := &releasev1alpha1.ReleasePlan{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "component-group-default-release-plan",
				Namespace: hasComponentGroup1.Namespace,
			},
			Spec: releasev1alpha1.ReleasePlanSpec{
				ComponentGroup: hasComponentGroup1.Name,
				Target:         "default",
			},
		}
		createReleasePlan(annotatedPlan)
		createReleasePlan(defaultPlan)
		DeferCleanup(func() {
			deleteReleasePlan(annotatedPlan)
			deleteReleasePlan(defaultPlan)
		})

		plans, err := loader.GetAutoReleasePlansForComponentGroup(ctx, k8sClient, hasComponentGroup1, hasSnapshot, true)
		Expect(err).NotTo(HaveOccurred())
		Expect(*plans).To(HaveLen(2))
	})

	When("ReleasePlan labels use both styles", func() {
		It("should prefer the new auto-release label", func() {
			plan := &releasev1alpha1.ReleasePlan{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "component-group-both-style-release-plan",
					Namespace: hasComponentGroup1.Namespace,
					Labels: map[string]string{
						keys.AutoRelease().Old: "false",
						keys.AutoRelease().New: "true",
					},
				},
				Spec: releasev1alpha1.ReleasePlanSpec{
					ComponentGroup: hasComponentGroup1.Name,
					Target:         "default",
				},
			}
			createReleasePlan(plan)
			DeferCleanup(func() { deleteReleasePlan(plan) })

			plans, err := loader.GetAutoReleasePlansForComponentGroup(ctx, k8sClient, hasComponentGroup1, hasSnapshot, true)
			Expect(err).NotTo(HaveOccurred())
			Expect(*plans).To(ContainElement(gstruct.MatchFields(gstruct.IgnoreExtras, gstruct.Fields{
				"ObjectMeta": gstruct.MatchFields(gstruct.IgnoreExtras, gstruct.Fields{
					"Name": Equal(plan.Name),
				}),
			})))
		})

		It("should exclude the plan when the preferred new auto-release label is false", func() {
			plan := &releasev1alpha1.ReleasePlan{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "component-group-both-style-disabled-release-plan",
					Namespace: hasComponentGroup1.Namespace,
					Labels: map[string]string{
						keys.AutoRelease().Old: "true",
						keys.AutoRelease().New: "false",
					},
				},
				Spec: releasev1alpha1.ReleasePlanSpec{
					ComponentGroup: hasComponentGroup1.Name,
					Target:         "default",
				},
			}
			createReleasePlan(plan)
			DeferCleanup(func() { deleteReleasePlan(plan) })

			plans, err := loader.GetAutoReleasePlansForComponentGroup(ctx, k8sClient, hasComponentGroup1, hasSnapshot, true)
			Expect(err).NotTo(HaveOccurred())
			Expect(*plans).NotTo(ContainElement(gstruct.MatchFields(gstruct.IgnoreExtras, gstruct.Fields{
				"ObjectMeta": gstruct.MatchFields(gstruct.IgnoreExtras, gstruct.Fields{
					"Name": Equal(plan.Name),
				}),
			})))
		})
	})

	It("lists snapshots for a pull request using either metadata style", func() {
		object := metav1.ObjectMeta{Namespace: hasSnapshot.Namespace}
		all, err := loader.GetAllSnapshotsForPR(ctx, k8sClient, object, hasComp.Name, "1")
		Expect(err).NotTo(HaveOccurred())
		Expect(all).NotTo(BeNil())
		Expect(*all).NotTo(BeEmpty())

		pull, err := loader.GetAllPullSnapshotsForPR(ctx, k8sClient, object, hasComp.Name, "1")
		Expect(err).NotTo(HaveOccurred())
		Expect(pull).NotTo(BeNil())
		Expect(*pull).To(BeEmpty())
	})

	It("can get all TaskRuns present in the cluster that are associated with the given pipelineRun", func() {
		taskRuns, err := loader.GetAllTaskRunsWithMatchingPipelineRunLabel(ctx, k8sClient, buildPipelineRun)
		Expect(err).ToNot(HaveOccurred())
		Expect(*taskRuns).To(HaveLen(1))
		Expect((*taskRuns)[0].Name).To(Equal(taskRunSample.Name))
	})

	When("release plan with auto-release label is created", func() {

		const (
			releasePlanName = "test-release-plan-with-label"
		)

		var (
			releasePlanWithLabel *releasev1alpha1.ReleasePlan
		)

		BeforeEach(func() {
			// Create ReleasePlan with "auto-release" label set to true
			releasePlanWithLabel = &releasev1alpha1.ReleasePlan{
				ObjectMeta: metav1.ObjectMeta{
					Name:      releasePlanName,
					Namespace: hasApp.Namespace,
					Labels: map[string]string{
						"release.appstudio.openshift.io/auto-release": "true",
					},
				},
				Spec: releasev1alpha1.ReleasePlanSpec{
					Application: hasApp.Name,
					Target:      "default",
				},
			}
			createReleasePlan(releasePlanWithLabel)
		})

		AfterEach(func() {
			deleteReleasePlan(releasePlanWithLabel)
		})

		It("ensures the auto-release plans for application are returned correctly when the auto-release label is set to true", func() {
			// Get auto-release plans for application
			autoReleasePlans, err := loader.GetAutoReleasePlansForApplication(ctx, k8sClient, hasApp, hasSnapshot, true)
			Expect(err).ToNot(HaveOccurred())
			Expect(autoReleasePlans).ToNot(BeNil())
			Expect(*autoReleasePlans).To(HaveLen(1))
			Expect((*autoReleasePlans)[0].Name).To(Equal(releasePlanWithLabel.Name))

		})
	})

	When("release plan without auto-release label is created", func() {

		const (
			releasePlanName = "test-release-plan-no-label"
		)

		var (
			releasePlanNoLabel *releasev1alpha1.ReleasePlan
		)

		BeforeEach(func() {
			// Create ReleasePlan without "auto-release" label
			releasePlanNoLabel = &releasev1alpha1.ReleasePlan{
				ObjectMeta: metav1.ObjectMeta{
					Name:      releasePlanName,
					Namespace: hasApp.Namespace,
				},
				Spec: releasev1alpha1.ReleasePlanSpec{
					Application: hasApp.Name,
					Target:      "default",
				},
			}
			createReleasePlan(releasePlanNoLabel)
		})

		AfterEach(func() {
			deleteReleasePlan(releasePlanNoLabel)
		})

		It("ensures the auto-release plans for application are returned correctly when the auto-release label is missing", func() {
			// Get auto-release plans for application
			autoReleasePlans, err := loader.GetAutoReleasePlansForApplication(ctx, k8sClient, hasApp, hasSnapshot, true)
			Expect(err).ToNot(HaveOccurred())
			Expect(autoReleasePlans).ToNot(BeNil())
			Expect(*autoReleasePlans).To(HaveLen(1))
			Expect((*autoReleasePlans)[0].Name).To(Equal(releasePlanNoLabel.Name))

		})
	})

	When("merge queue build pipeline run is created", func() {
		var (
			mergeQueueBuildPipelineRun *tektonv1.PipelineRun
		)

		BeforeEach(func() {
			mergeQueueBuildPipelineRun = buildPipelineRun.DeepCopy()
			mergeQueueBuildPipelineRun.Annotations[tektonconsts.PipelineAsCodeSourceBranchAnnotation] = "gh-readonly-queue/main/pr-2987-bda9b312bf224a6b5fb1e7ed6ae76dd9e6b1b75b"
			mergeQueueBuildPipelineRun.Labels[tektonconsts.PipelineAsCodeEventTypeLabel] = "push"
			mergeQueueBuildPipelineRun.Labels[tektonconsts.PipelineAsCodePullRequestLabel] = ""
			mergeQueueBuildPipelineRun.Labels[tektonconsts.ApplicationNameLabel] = applicationName
			mergeQueueBuildPipelineRun.Labels[gitops.PRGroupHashLabel] = mergeQueueHash
			mergeQueueBuildPipelineRun.Annotations[tektonconsts.PipelineAsCodePullRequestLabel] = ""
			mergeQueueBuildPipelineRun.Name = "merge-queue-build"
			mergeQueueBuildPipelineRun.ResourceVersion = ""

			createPipelineRun(mergeQueueBuildPipelineRun)
		})

		AfterEach(func() {
			deletePipelineRun(mergeQueueBuildPipelineRun)
		})

		It("ensures the merge queue build pipeline runs can be found", func() {
			groupShaPipelineRuns, err := loader.GetPipelineRunsWithPRGroupHash(ctx, k8sClient, mergeQueueBuildPipelineRun.Namespace, mergeQueueHash)
			Expect(err).ToNot(HaveOccurred())
			Expect(groupShaPipelineRuns).ToNot(BeNil())
			Expect(*groupShaPipelineRuns).To(HaveLen(1))
			Expect((*groupShaPipelineRuns)[0].Name).To(Equal(mergeQueueBuildPipelineRun.Name))
			Expect((*groupShaPipelineRuns)[0].Labels[gitops.PRGroupHashLabel]).To(Equal(mergeQueueHash))
		})
	})

	When("multiple merge queue snapshots are created", func() {
		var (
			mergeQueueSnapshot  *oldapplicationapiv1alpha1.Snapshot
			mergeQueueSnapshot2 *oldapplicationapiv1alpha1.Snapshot
			mergeQueueSnapshot3 *oldapplicationapiv1alpha1.Snapshot
			mergeQueueSnapshot4 *oldapplicationapiv1alpha1.Snapshot
		)

		BeforeEach(func() {
			mergeQueueSnapshot = hasSnapshot.DeepCopy()
			mergeQueueSnapshot.Annotations[gitops.PipelineAsCodeSourceBranchAnnotation] = ""
			mergeQueueSnapshot.Labels[gitops.PipelineAsCodeEventTypeLabel] = "push"
			mergeQueueSnapshot.Labels[gitops.PipelineAsCodePullRequestAnnotation] = ""
			mergeQueueSnapshot.Labels[gitops.ApplicationNameLabel] = applicationName
			mergeQueueSnapshot.Labels[gitops.SnapshotComponentLabel] = hasComp.Name
			mergeQueueSnapshot.Labels[gitops.PRGroupHashLabel] = mergeQueueHash
			mergeQueueSnapshot.Annotations[gitops.PipelineAsCodePullRequestAnnotation] = ""
			mergeQueueSnapshot.Name = "merge-queue-build"
			mergeQueueSnapshot.ResourceVersion = ""
			mergeQueueSnapshot.Labels[gitops.SnapshotComponentVersionLabel] = "v1"

			createSnapshot(mergeQueueSnapshot)

			mergeQueueSnapshot2 = mergeQueueSnapshot.DeepCopy()
			mergeQueueSnapshot2.Name = "merge-queue-build2"
			mergeQueueSnapshot2.ResourceVersion = ""

			createSnapshot(mergeQueueSnapshot2)

			mergeQueueSnapshot3 = mergeQueueSnapshot.DeepCopy()
			mergeQueueSnapshot3.Name = "merge-queue-build3"
			mergeQueueSnapshot3.Labels[gitops.SnapshotComponentLabel] = "someothercomponent"
			mergeQueueSnapshot3.ResourceVersion = ""

			createSnapshot(mergeQueueSnapshot3)

			mergeQueueSnapshot4 = mergeQueueSnapshot.DeepCopy()
			mergeQueueSnapshot4.Name = "merge-queue-build4"
			mergeQueueSnapshot4.Labels[gitops.SnapshotComponentLabel] = ""
			mergeQueueSnapshot4.Labels[gitops.SnapshotTypeLabel] = gitops.SnapshotGroupType
			mergeQueueSnapshot4.ResourceVersion = ""

			createSnapshot(mergeQueueSnapshot4)
		})

		AfterEach(func() {
			deleteSnapshot(mergeQueueSnapshot)
			deleteSnapshot(mergeQueueSnapshot2)
			deleteSnapshot(mergeQueueSnapshot3)
			deleteSnapshot(mergeQueueSnapshot4)
		})

		It("ensures all merge queue snapshots can be found for a given PR group hash", func() {
			groupShaComponentSnapshots, err := loader.GetMatchingComponentSnapshotsForPRGroupHash(ctx, k8sClient, mergeQueueSnapshot.Namespace, mergeQueueHash, applicationName, gitops.ApplicationNameLabel)
			Expect(err).ToNot(HaveOccurred())
			Expect(groupShaComponentSnapshots).ToNot(BeNil())
			Expect(*groupShaComponentSnapshots).To(HaveLen(3))
			Expect((*groupShaComponentSnapshots)[0].Name).To(ContainSubstring(mergeQueueSnapshot.Name))
			Expect((*groupShaComponentSnapshots)[0].Labels[gitops.PRGroupHashLabel]).To(Equal(mergeQueueHash))
			Expect((*groupShaComponentSnapshots)[0].Labels[gitops.ApplicationNameLabel]).To(Equal(applicationName))
		})

		It("ensures all merge queue component snapshots can be found for a given component and PR group hash", func() {
			groupShaComponentSnapshots, err := loader.GetMatchingComponentSnapshotsForComponentAndPRGroupHash(ctx, k8sClient, mergeQueueSnapshot.Namespace, hasComp.Name, "", mergeQueueHash, applicationName, gitops.ApplicationNameLabel)
			Expect(err).ToNot(HaveOccurred())
			Expect(groupShaComponentSnapshots).ToNot(BeNil())
			Expect(*groupShaComponentSnapshots).To(HaveLen(2))
			Expect((*groupShaComponentSnapshots)[0].Name).To(ContainSubstring(mergeQueueSnapshot.Name))
			Expect((*groupShaComponentSnapshots)[0].Labels[gitops.PRGroupHashLabel]).To(Equal(mergeQueueHash))
			Expect((*groupShaComponentSnapshots)[0].Labels[gitops.ApplicationNameLabel]).To(Equal(applicationName))
			Expect((*groupShaComponentSnapshots)[0].Labels[gitops.SnapshotComponentLabel]).To(Equal(hasComp.Name))
		})

		It("ensures all merge queue component snapshots can be found for a given component and its version and PR group hash", func() {
			groupShaComponentSnapshots, err := loader.GetMatchingComponentSnapshotsForComponentAndPRGroupHash(ctx, k8sClient, mergeQueueSnapshot.Namespace, hasComp.Name, "", mergeQueueHash, applicationName, gitops.ApplicationNameLabel)
			Expect(err).ToNot(HaveOccurred())
			Expect(groupShaComponentSnapshots).ToNot(BeNil())
			Expect(*groupShaComponentSnapshots).To(HaveLen(2))
			Expect((*groupShaComponentSnapshots)[0].Name).To(ContainSubstring(mergeQueueSnapshot.Name))
			Expect((*groupShaComponentSnapshots)[0].Labels[gitops.PRGroupHashLabel]).To(Equal(mergeQueueHash))
			Expect((*groupShaComponentSnapshots)[0].Labels[gitops.ApplicationNameLabel]).To(Equal(applicationName))
			Expect((*groupShaComponentSnapshots)[0].Labels[gitops.SnapshotComponentLabel]).To(Equal(hasComp.Name))
			Expect((*groupShaComponentSnapshots)[0].Labels[gitops.SnapshotComponentVersionLabel]).To(Equal("v1"))
		})

		It("ensures all merge queue group snapshots can be found for a given component and PR group hash", func() {
			groupShaComponentSnapshots, err := loader.GetMatchingGroupSnapshotsForPRGroupHash(ctx, k8sClient, mergeQueueSnapshot.Namespace, mergeQueueHash, applicationName, gitops.ApplicationNameLabel)
			Expect(err).ToNot(HaveOccurred())
			Expect(groupShaComponentSnapshots).ToNot(BeNil())
			Expect(*groupShaComponentSnapshots).To(HaveLen(1))
			Expect((*groupShaComponentSnapshots)[0].Name).To(ContainSubstring(mergeQueueSnapshot4.Name))
			Expect((*groupShaComponentSnapshots)[0].Labels[gitops.PRGroupHashLabel]).To(Equal(mergeQueueHash))
			Expect((*groupShaComponentSnapshots)[0].Labels[gitops.ApplicationNameLabel]).To(Equal(applicationName))
			Expect((*groupShaComponentSnapshots)[0].Labels[gitops.SnapshotTypeLabel]).To(Equal(gitops.SnapshotGroupType))
		})
	})

	When("release plan with auto-release label is set to false", func() {
		var (
			hasCompGroup1  *konfluxv1beta2.ComponentGroup
			hasCompGroup2  *konfluxv1beta2.ComponentGroup
			hasCGSnapshot1 *oldapplicationapiv1alpha1.Snapshot
			hasCGSnapshot2 *oldapplicationapiv1alpha1.Snapshot
		)

		BeforeAll(func() {
			hasCompGroup1 = &konfluxv1beta2.ComponentGroup{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "component-group-sample",
					Namespace: "default",
				},
				Spec: konfluxv1beta2.ComponentGroupSpec{
					Components: []konfluxv1beta2.ComponentReference{
						konfluxv1beta2.ComponentReference{
							Name: "component-sample",
							ComponentVersion: konfluxv1beta2.ComponentVersionReference{
								Name:     "v1",
								Revision: "main",
							},
						},
					},
				},
			}
			Expect(k8sClient.Create(ctx, hasCompGroup1)).Should(Succeed())

			hasCompGroup2 = &konfluxv1beta2.ComponentGroup{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "another-component-group-sample",
					Namespace: "default",
				},
				Spec: konfluxv1beta2.ComponentGroupSpec{
					Components: []konfluxv1beta2.ComponentReference{
						konfluxv1beta2.ComponentReference{
							Name: "another-component-sample",
							ComponentVersion: konfluxv1beta2.ComponentVersionReference{
								Name:     "v1",
								Revision: "main",
							},
						},
					},
				},
			}
			Expect(k8sClient.Create(ctx, hasCompGroup2)).Should(Succeed())

			hasCGSnapshot1 = &oldapplicationapiv1alpha1.Snapshot{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "component-group-sample-snapshot",
					Namespace: "default",
					Labels: map[string]string{
						gitops.SnapshotTypeLabel:                   "component",
						gitops.SnapshotComponentLabel:              "component-sample",
						gitops.BuildPipelineRunNameLabel:           "pipelinerun-sample",
						gitops.PRGroupHashLabel:                    prGroupSha,
						gitops.PipelineAsCodeEventTypeLabel:        "pull_request",
						gitops.PipelineAsCodePullRequestAnnotation: "1",
						gitops.ComponentGroupNameLabel:             hasCompGroup1.Name,
					},
					Annotations: map[string]string{
						gitops.PipelineAsCodeInstallationIDAnnotation: "123",
					},
				},
				Spec: oldapplicationapiv1alpha1.SnapshotSpec{
					Application: hasApp.Name,
					Components: []oldapplicationapiv1alpha1.SnapshotComponent{
						{
							Name:           "component-sample",
							ContainerImage: sample_image,
							Source: oldapplicationapiv1alpha1.ComponentSource{
								ComponentSourceUnion: oldapplicationapiv1alpha1.ComponentSourceUnion{
									GitSource: &oldapplicationapiv1alpha1.GitSource{
										Revision: sample_revision,
									},
								},
							},
						},
					},
				},
			}
			Expect(k8sClient.Create(ctx, hasCGSnapshot1)).Should(Succeed())

			hasCGSnapshot2 = &oldapplicationapiv1alpha1.Snapshot{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "another-component-group-sample-snapshot",
					Namespace: "default",
					Labels: map[string]string{
						gitops.SnapshotTypeLabel:                   "component",
						gitops.SnapshotComponentLabel:              "component-sample",
						gitops.BuildPipelineRunNameLabel:           "pipelinerun-sample",
						gitops.PRGroupHashLabel:                    prGroupSha,
						gitops.PipelineAsCodeEventTypeLabel:        "pull_request",
						gitops.PipelineAsCodePullRequestAnnotation: "1",
						gitops.ComponentGroupNameLabel:             hasCompGroup2.Name,
					},
					Annotations: map[string]string{
						gitops.PipelineAsCodeInstallationIDAnnotation: "123",
					},
				},
				Spec: oldapplicationapiv1alpha1.SnapshotSpec{
					Application: hasApp.Name,
					Components: []oldapplicationapiv1alpha1.SnapshotComponent{
						{
							Name:           "another-component-sample",
							ContainerImage: sample_image,
							Source: oldapplicationapiv1alpha1.ComponentSource{
								ComponentSourceUnion: oldapplicationapiv1alpha1.ComponentSourceUnion{
									GitSource: &oldapplicationapiv1alpha1.GitSource{
										Revision: sample_revision,
									},
								},
							},
						},
					},
				},
			}
			Expect(k8sClient.Create(ctx, hasCGSnapshot2)).Should(Succeed())
		})

		// Clean up ComponentGroups created in BeforeAll to prevent them leaking into subsequent test blocks
		AfterAll(func() {
			deleteComponentGroup(hasCompGroup1)
			deleteComponentGroup(hasCompGroup2)
			deleteSnapshot(hasCGSnapshot1)
			deleteSnapshot(hasCGSnapshot2)
		})

		const (
			releasePlanName = "test-release-plan-false-label"
		)

		var (
			releasePlanFalseLabel *releasev1alpha1.ReleasePlan
		)

		BeforeEach(func() {
			// Create ReleasePlan with the "auto-release" label set to false
			releasePlanFalseLabel = &releasev1alpha1.ReleasePlan{
				ObjectMeta: metav1.ObjectMeta{
					Name:      releasePlanName,
					Namespace: hasApp.Namespace,
					Labels: map[string]string{
						"release.appstudio.openshift.io/auto-release": "false",
					},
				},
				Spec: releasev1alpha1.ReleasePlanSpec{
					Application: hasApp.Name,
					Target:      "default",
				},
			}
			createReleasePlan(releasePlanFalseLabel)
		})

		AfterEach(func() {
			deleteReleasePlan(releasePlanFalseLabel)
		})

		It("ensures the auto-release plans for application are returned correctly when the auto-release label is set to false", func() {
			// Get auto-release plans for application
			autoReleasePlans, err := loader.GetAutoReleasePlansForApplication(ctx, k8sClient, hasApp, hasSnapshot, true)
			Expect(err).ToNot(HaveOccurred())
			Expect(autoReleasePlans).ToNot(BeNil())
			Expect(*autoReleasePlans).To(BeEmpty())
		})

		It("Can fetch integration test scenario", func() {
			fetchedScenario, err := loader.GetScenario(ctx, k8sClient, integrationTestScenario.Name, integrationTestScenario.Namespace)
			Expect(err).To(Succeed())
			Expect(fetchedScenario.Name).To(Equal(integrationTestScenario.Name))
			Expect(fetchedScenario.Namespace).To(Equal(integrationTestScenario.Namespace))
			Expect(fetchedScenario.Spec).To(Equal(integrationTestScenario.Spec))
		})

		It("Can fetch pipelineRun", func() {
			fetchedBuildPipelineRun, err := loader.GetPipelineRun(ctx, k8sClient, buildPipelineRun.Name, buildPipelineRun.Namespace)
			Expect(err).To(Succeed())
			Expect(fetchedBuildPipelineRun.Name).To(Equal(buildPipelineRun.Name))
			Expect(fetchedBuildPipelineRun.Namespace).To(Equal(buildPipelineRun.Namespace))
			Expect(fetchedBuildPipelineRun.Spec).To(Equal(buildPipelineRun.Spec))
		})

		It("Can fetch a TaskRun by name", func() {
			fetchedTaskRun, err := loader.GetTaskRun(ctx, k8sClient, successfulTaskRun.Name, successfulTaskRun.Namespace)
			Expect(err).To(Succeed())
			Expect(fetchedTaskRun.Name).To(Equal(successfulTaskRun.Name))
			Expect(fetchedTaskRun.Namespace).To(Equal(successfulTaskRun.Namespace))
			Expect(fetchedTaskRun.Spec).To(Equal(successfulTaskRun.Spec))
		})

		It("returns not found when the TaskRun does not exist", func() {
			fetchedTaskRun, err := loader.GetTaskRun(ctx, k8sClient, "absent-taskrun", namespace)
			Expect(k8serrors.IsNotFound(err)).To(BeTrue())
			Expect(fetchedTaskRun).To(BeNil())
		})

		It("loads a TaskRun through the mock loader when the context has no TaskRun", func() {
			mockLoader := NewMockLoader()
			fetchedTaskRun, err := mockLoader.GetTaskRun(ctx, k8sClient, successfulTaskRun.Name, successfulTaskRun.Namespace)
			Expect(err).To(Succeed())
			Expect(fetchedTaskRun.Name).To(Equal(successfulTaskRun.Name))
		})

		It("returns referenced TaskRuns from the cache and ignores CustomRuns and extra labeled TaskRuns", func() {
			referenced := &tektonv1.TaskRun{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "referenced-taskrun",
					Namespace: namespace,
					Labels: map[string]string{
						"tekton.dev/pipelineRun": "referenced-plr",
					},
				},
			}
			extra := &tektonv1.TaskRun{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "retry-taskrun",
					Namespace: namespace,
					Labels: map[string]string{
						"tekton.dev/pipelineRun": "referenced-plr",
					},
				},
			}
			Expect(k8sClient.Create(ctx, referenced)).To(Succeed())
			Expect(k8sClient.Create(ctx, extra)).To(Succeed())
			DeferCleanup(func() {
				Expect(k8sClient.Delete(ctx, referenced)).To(Succeed())
				Expect(k8sClient.Delete(ctx, extra)).To(Succeed())
			})

			customRun := tektonv1.ChildStatusReference{
				Name:             "custom-run",
				PipelineTaskName: "custom-task",
			}
			customRun.Kind = "CustomRun"
			pipelineRun := &tektonv1.PipelineRun{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "referenced-plr",
					Namespace: namespace,
				},
				Status: tektonv1.PipelineRunStatus{
					PipelineRunStatusFields: tektonv1.PipelineRunStatusFields{
						ChildReferences: []tektonv1.ChildStatusReference{
							{
								Name:             referenced.Name,
								PipelineTaskName: "task1",
							},
							customRun,
						},
					},
				},
			}

			resolved, missing, err := loader.GetTaskRunsReferencedByPipelineRun(ctx, k8sClient, pipelineRun)
			Expect(err).To(Succeed())
			Expect(resolved).To(HaveKey(referenced.Name))
			Expect(resolved).NotTo(HaveKey(extra.Name))
			Expect(resolved).NotTo(HaveKey(customRun.Name))
			Expect(missing).To(BeEmpty())
		})

		It("reads a referenced TaskRun from the API reader when the cache list does not contain it", func() {
			pipelineRun := &tektonv1.PipelineRun{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "unlabeled-plr",
					Namespace: namespace,
				},
				Status: tektonv1.PipelineRunStatus{
					PipelineRunStatusFields: tektonv1.PipelineRunStatusFields{
						ChildReferences: []tektonv1.ChildStatusReference{
							{
								Name:             successfulTaskRun.Name,
								PipelineTaskName: "task1",
							},
						},
					},
				},
			}

			objectLoader := NewLoaderWithAPIReader(k8sClient)
			resolved, missing, err := objectLoader.GetTaskRunsReferencedByPipelineRun(ctx, k8sClient, pipelineRun)
			Expect(err).To(Succeed())
			Expect(resolved).To(HaveKey(successfulTaskRun.Name))
			Expect(resolved[successfulTaskRun.Name].Namespace).To(Equal(successfulTaskRun.Namespace))
			Expect(missing).To(BeEmpty())
		})

		It("returns names the API reader reports as not found", func() {
			pipelineRun := &tektonv1.PipelineRun{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "missing-taskrun-plr",
					Namespace: namespace,
				},
				Status: tektonv1.PipelineRunStatus{
					PipelineRunStatusFields: tektonv1.PipelineRunStatusFields{
						ChildReferences: []tektonv1.ChildStatusReference{
							{
								Name:             "absent-taskrun",
								PipelineTaskName: "task1",
							},
							{
								Name:             "another-absent-taskrun",
								PipelineTaskName: "task2",
							},
						},
					},
				},
			}

			resolved, missing, err := loader.GetTaskRunsReferencedByPipelineRun(ctx, k8sClient, pipelineRun)
			Expect(err).To(Succeed())
			Expect(resolved).To(BeEmpty())
			Expect(missing).To(Equal([]string{"absent-taskrun", "another-absent-taskrun"}))
		})

		It("returns a non-NotFound error from the API reader", func() {
			readErr := k8serrors.NewServiceUnavailable("api server overloaded")
			pipelineRun := &tektonv1.PipelineRun{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "reader-error-plr",
					Namespace: namespace,
				},
				Status: tektonv1.PipelineRunStatus{
					PipelineRunStatusFields: tektonv1.PipelineRunStatusFields{
						ChildReferences: []tektonv1.ChildStatusReference{
							{
								Name:             "absent-taskrun",
								PipelineTaskName: "task1",
							},
						},
					},
				},
			}

			objectLoader := NewLoaderWithAPIReader(errReader{err: readErr})
			resolved, missing, err := objectLoader.GetTaskRunsReferencedByPipelineRun(ctx, k8sClient, pipelineRun)
			Expect(err).To(MatchError(readErr))
			Expect(k8serrors.IsNotFound(err)).To(BeFalse())
			Expect(resolved).To(BeNil())
			Expect(missing).To(BeNil())
		})

		It("loads referenced TaskRuns through the mock loader when the context has no overrides", func() {
			pipelineRun := &tektonv1.PipelineRun{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "mock-delegate-plr",
					Namespace: namespace,
				},
				Status: tektonv1.PipelineRunStatus{
					PipelineRunStatusFields: tektonv1.PipelineRunStatusFields{
						ChildReferences: []tektonv1.ChildStatusReference{
							{
								Name:             successfulTaskRun.Name,
								PipelineTaskName: "task1",
							},
						},
					},
				},
			}

			mockLoader := NewMockLoaderWithAPIReader(k8sClient)
			resolved, missing, err := mockLoader.GetTaskRunsReferencedByPipelineRun(ctx, k8sClient, pipelineRun)
			Expect(err).To(Succeed())
			Expect(resolved).To(HaveKey(successfulTaskRun.Name))
			Expect(missing).To(BeEmpty())
		})

		It("Can fetch component", func() {
			fetchedBuildComponent, err := loader.GetComponent(ctx, k8sClient, hasComp.Spec.ComponentName, hasComp.Namespace)
			Expect(err).To(Succeed())
			Expect(fetchedBuildComponent.Name).To(Equal(hasComp.Spec.ComponentName))
			Expect(fetchedBuildComponent.Namespace).To(Equal(hasComp.Namespace))
			Expect(fetchedBuildComponent.Spec).To(Equal(hasComp.Spec))
		})

		It("Can get build plr with pr group hash", func() {
			fetchedBuildPLRs, err := loader.GetPipelineRunsWithPRGroupHash(ctx, k8sClient, hasSnapshot.Namespace, prGroupSha)
			Expect(err).To(Succeed())
			Expect((*fetchedBuildPLRs)[0].Name).To(Equal(buildPipelineRun.Name))
			Expect((*fetchedBuildPLRs)[0].Namespace).To(Equal(buildPipelineRun.Namespace))
			Expect((*fetchedBuildPLRs)[0].Spec).To(Equal(buildPipelineRun.Spec))
		})

		It("Can get build plr with pr group hash [APPLICATION]", func() {
			fetchedBuildPLRs, err := loader.GetPipelineRunsWithPRGroupHashForApplication(ctx, k8sClient, hasSnapshot.Namespace, prGroupSha, hasApp.Name)
			Expect(err).To(Succeed())
			Expect((*fetchedBuildPLRs)[0].Name).To(Equal(buildPipelineRun.Name))
			Expect((*fetchedBuildPLRs)[0].Namespace).To(Equal(buildPipelineRun.Namespace))
			Expect((*fetchedBuildPLRs)[0].Spec).To(Equal(buildPipelineRun.Spec))
		})

		It("Can get matching snapshot for component and pr group hash", func() {
			fetchedSnapshots, err := loader.GetMatchingComponentSnapshotsForComponentAndPRGroupHash(ctx, k8sClient, hasSnapshot.Namespace, hasComp.Name, "", prGroupSha, hasApp.Name, gitops.ApplicationNameLabel)
			Expect(err).To(Succeed())
			Expect((*fetchedSnapshots)[0].Name).To(Equal(hasSnapshot.Name))
			Expect((*fetchedSnapshots)[0].Namespace).To(Equal(hasSnapshot.Namespace))
			Expect((*fetchedSnapshots)[0].Spec).To(Equal(hasSnapshot.Spec))
		})

		It("accepts a component version requirement when selecting snapshots", func() {
			fetchedSnapshots, err := loader.GetMatchingComponentSnapshotsForComponentAndPRGroupHash(ctx, k8sClient, hasSnapshot.Namespace, hasComp.Name, "version-that-is-not-present", prGroupSha, hasApp.Name, gitops.ApplicationNameLabel)
			Expect(err).ToNot(HaveOccurred())
			Expect(*fetchedSnapshots).To(BeEmpty())
		})

		It("Can get matching snapshot for pr group hash", func() {
			fetchedSnapshots, err := loader.GetMatchingComponentSnapshotsForPRGroupHash(ctx, k8sClient, "", prGroupSha, hasApp.Name, gitops.ApplicationNameLabel)
			Expect(err).To(Succeed())
			Expect((*fetchedSnapshots)[0].Name).To(Equal(hasSnapshot.Name))
			Expect((*fetchedSnapshots)[0].Namespace).To(Equal(hasSnapshot.Namespace))
			Expect((*fetchedSnapshots)[0].Spec).To(Equal(hasSnapshot.Spec))
		})

		It("Can get matching group snapshot for pr group hash", func() {
			fetchedSnapshots, err := loader.GetMatchingGroupSnapshotsForPRGroupHash(ctx, k8sClient, "", prGroupSha, hasApp.Name, gitops.ApplicationNameLabel)
			Expect(err).To(Succeed())
			Expect((*fetchedSnapshots)[0].Name).To(Equal(hasGroupSnapshot.Name))
			Expect((*fetchedSnapshots)[0].Namespace).To(Equal(hasGroupSnapshot.Namespace))
			Expect((*fetchedSnapshots)[0].Spec).To(Equal(hasGroupSnapshot.Spec))
		})

		It("Can get matching components from snapshots for pr group hash", func() {
			components, err := loader.GetComponentsFromSnapshotForPRGroup(ctx, k8sClient, "", prGroupSha, hasApp.Name, gitops.ApplicationNameLabel)
			Expect(err).To(Succeed())
			Expect((components[0].ComponentName)).To(Equal(hasComp.Name))

		})

		It("Can get all integration pipelineruns for snapshot", func() {
			plrs, err := loader.GetAllIntegrationPipelineRunsForSnapshot(ctx, k8sClient, hasSnapshot)
			Expect(err).ToNot(HaveOccurred())
			Expect(plrs).NotTo(BeNil())
			Expect(plrs).To(HaveLen(1))
			Expect((plrs)[0].Name).To(Equal(integrationPipelineRun.Name))
		})

		It("Can get a resolutionrequest", func() {
			reqName := "sample-resolutionrequest"
			reqNamespace := "default"
			rr := &resolutionv1beta1.ResolutionRequest{
				ObjectMeta: metav1.ObjectMeta{
					Name:      reqName,
					Namespace: reqNamespace,
				},
				Spec: resolutionv1beta1.ResolutionRequestSpec{
					Params: []tektonv1.Param{
						{
							Name: "url",
							Value: tektonv1.ParamValue{
								Type:      tektonv1.ParamTypeString,
								StringVal: "https://github.com/konflux-ci/integration-examples.git",
							},
						},
					},
				},
			}
			Expect(k8sClient.Create(ctx, rr)).Should(Succeed())

			request, err := loader.GetResolutionRequest(ctx, k8sClient, reqNamespace, reqName)
			Expect(err).NotTo(HaveOccurred())
			Expect(request).NotTo(BeNil())
			Expect(request.Name).To(Equal(reqName))
		})

		It("can get pull request component snapshot for specific component and PR number", func() {
			prNumber := "1"
			componentGroupNames := []string{hasCompGroup1.Name, hasCompGroup2.Name}
			snapshots, err := loader.GetPRComponentSnapshotsForComponent(ctx, k8sClient, componentGroupNames, hasCGSnapshot1.Namespace, hasComp.Name, prNumber)

			sort.Slice(*snapshots, func(i, j int) bool {
				return (*snapshots)[i].CreationTimestamp.After((*snapshots)[j].CreationTimestamp.Time)
			})
			Expect(err).To(Succeed())
			Expect(*snapshots).To(HaveLen(2))
			Expect(*snapshots).To(ContainElement(gstruct.MatchFields(gstruct.IgnoreExtras, gstruct.Fields{
				"ObjectMeta": gstruct.MatchFields(gstruct.IgnoreExtras, gstruct.Fields{
					"Name":      Equal(hasCGSnapshot1.Name),
					"Namespace": Equal(hasCGSnapshot1.Namespace),
				}),
				"Spec": Equal(hasCGSnapshot1.Spec),
			})))
			Expect(*snapshots).To(ContainElement(gstruct.MatchFields(gstruct.IgnoreExtras, gstruct.Fields{
				"ObjectMeta": gstruct.MatchFields(gstruct.IgnoreExtras, gstruct.Fields{
					"Name":      Equal(hasCGSnapshot2.Name),
					"Namespace": Equal(hasCGSnapshot2.Namespace),
				}),
				"Spec": Equal(hasCGSnapshot2.Spec),
			})))
		})

		It("can get pull request component snapshot for specific component and PR number [APPLICATION]", func() {
			prNumber := "1"
			snapshots, err := loader.GetPRComponentSnapshotsForComponentApplication(ctx, k8sClient, hasSnapshot.Namespace, hasApp.Name, hasComp.Name, prNumber)
			Expect(err).To(Succeed())
			Expect(*snapshots).To(HaveLen(1))
			Expect((*snapshots)[0].Name).To(Equal(hasSnapshot.Name))
			Expect((*snapshots)[0].Namespace).To(Equal(hasSnapshot.Namespace))
			Expect((*snapshots)[0].Spec).To(Equal(hasSnapshot.Spec))
		})
	})

	It("builds compatibility requirements for owned and unmigrated labels", func() {
		owned := labelRequirement(gitops.SnapshotComponentLabel, selection.In, []string{"component"})
		Expect(owned.Pair).To(Equal(keys.BuildComponent()))
		migrated := labelRequirement(keys.Test("scenario").Old, selection.In, []string{"scenario"})
		Expect(migrated.Pair).To(Equal(keys.Test("scenario")))
	})

	When("GetPushComponentSnapshotsForComponent is called", func() {
		const (
			pushComp   = "push-test-component"
			pushApp    = "push-test-app"
			pushCGName = "push-test-cg"
		)

		var (
			pushSnapApp      *oldapplicationapiv1alpha1.Snapshot
			pushSnapCG       *oldapplicationapiv1alpha1.Snapshot
			inputSnapApp     *oldapplicationapiv1alpha1.Snapshot
			inputSnapCG      *oldapplicationapiv1alpha1.Snapshot
			inputSnapNoComp  *oldapplicationapiv1alpha1.Snapshot
			inputSnapNoScope *oldapplicationapiv1alpha1.Snapshot
			pushCG           *konfluxv1beta2.ComponentGroup
		)

		BeforeAll(func() {
			pushCG = &konfluxv1beta2.ComponentGroup{
				ObjectMeta: metav1.ObjectMeta{
					Name:      pushCGName,
					Namespace: namespace,
				},
				Spec: konfluxv1beta2.ComponentGroupSpec{
					Components: []konfluxv1beta2.ComponentReference{
						{Name: pushComp, ComponentVersion: konfluxv1beta2.ComponentVersionReference{Name: "main"}},
					},
				},
			}
			Expect(k8sClient.Create(ctx, pushCG)).Should(Succeed())

			pushSnapApp = &oldapplicationapiv1alpha1.Snapshot{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "push-snap-app",
					Namespace: namespace,
					Labels: map[string]string{
						gitops.SnapshotTypeLabel:            gitops.SnapshotComponentType,
						gitops.SnapshotComponentLabel:       pushComp,
						gitops.PipelineAsCodeEventTypeLabel: gitops.PipelineAsCodePushType,
						gitops.ApplicationNameLabel:         pushApp,
					},
				},
				Spec: oldapplicationapiv1alpha1.SnapshotSpec{
					Application: pushApp,
					Components:  []oldapplicationapiv1alpha1.SnapshotComponent{{Name: pushComp, ContainerImage: sample_image}},
				},
			}
			Expect(k8sClient.Create(ctx, pushSnapApp)).Should(Succeed())

			pushSnapCG = &oldapplicationapiv1alpha1.Snapshot{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "push-snap-cg",
					Namespace: namespace,
					Labels: map[string]string{
						gitops.SnapshotTypeLabel:            gitops.SnapshotComponentType,
						gitops.SnapshotComponentLabel:       pushComp,
						gitops.PipelineAsCodeEventTypeLabel: gitops.PipelineAsCodePushType,
						gitops.ComponentGroupNameLabel:      pushCGName,
					},
				},
				Spec: oldapplicationapiv1alpha1.SnapshotSpec{
					ComponentGroup: pushCGName,
					Components:     []oldapplicationapiv1alpha1.SnapshotComponent{{Name: pushComp, ContainerImage: sample_image}},
				},
			}
			Expect(k8sClient.Create(ctx, pushSnapCG)).Should(Succeed())

			inputSnapApp = &oldapplicationapiv1alpha1.Snapshot{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "input-snap-app",
					Namespace: namespace,
					Labels: map[string]string{
						gitops.SnapshotTypeLabel:            gitops.SnapshotComponentType,
						gitops.SnapshotComponentLabel:       pushComp,
						gitops.PipelineAsCodeEventTypeLabel: gitops.PipelineAsCodePushType,
						gitops.ApplicationNameLabel:         pushApp,
					},
				},
				Spec: oldapplicationapiv1alpha1.SnapshotSpec{
					Application: pushApp,
					Components:  []oldapplicationapiv1alpha1.SnapshotComponent{{Name: pushComp, ContainerImage: sample_image}},
				},
			}
			Expect(k8sClient.Create(ctx, inputSnapApp)).Should(Succeed())

			inputSnapCG = &oldapplicationapiv1alpha1.Snapshot{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "input-snap-cg",
					Namespace: namespace,
					Labels: map[string]string{
						gitops.SnapshotTypeLabel:            gitops.SnapshotComponentType,
						gitops.SnapshotComponentLabel:       pushComp,
						gitops.PipelineAsCodeEventTypeLabel: gitops.PipelineAsCodePushType,
						gitops.ComponentGroupNameLabel:      pushCGName,
					},
				},
				Spec: oldapplicationapiv1alpha1.SnapshotSpec{
					ComponentGroup: pushCGName,
					Components:     []oldapplicationapiv1alpha1.SnapshotComponent{{Name: pushComp, ContainerImage: sample_image}},
				},
			}
			Expect(k8sClient.Create(ctx, inputSnapCG)).Should(Succeed())

			inputSnapNoComp = &oldapplicationapiv1alpha1.Snapshot{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "input-snap-no-comp",
					Namespace: namespace,
					Labels: map[string]string{
						gitops.SnapshotTypeLabel:    gitops.SnapshotComponentType,
						gitops.ApplicationNameLabel: pushApp,
					},
				},
				Spec: oldapplicationapiv1alpha1.SnapshotSpec{
					Application: pushApp,
					Components:  []oldapplicationapiv1alpha1.SnapshotComponent{{Name: pushComp, ContainerImage: sample_image}},
				},
			}
			Expect(k8sClient.Create(ctx, inputSnapNoComp)).Should(Succeed())

			inputSnapNoScope = &oldapplicationapiv1alpha1.Snapshot{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "input-snap-no-scope",
					Namespace: namespace,
					Labels: map[string]string{
						gitops.SnapshotTypeLabel:            gitops.SnapshotComponentType,
						gitops.SnapshotComponentLabel:       pushComp,
						gitops.PipelineAsCodeEventTypeLabel: gitops.PipelineAsCodePushType,
					},
				},
				Spec: oldapplicationapiv1alpha1.SnapshotSpec{
					Components: []oldapplicationapiv1alpha1.SnapshotComponent{{Name: pushComp, ContainerImage: sample_image}},
				},
			}
			Expect(k8sClient.Create(ctx, inputSnapNoScope)).Should(Succeed())
		})

		AfterAll(func() {
			_ = k8sClient.Delete(ctx, pushSnapApp)
			_ = k8sClient.Delete(ctx, pushSnapCG)
			_ = k8sClient.Delete(ctx, inputSnapApp)
			_ = k8sClient.Delete(ctx, inputSnapCG)
			_ = k8sClient.Delete(ctx, inputSnapNoComp)
			_ = k8sClient.Delete(ctx, inputSnapNoScope)
			_ = k8sClient.Delete(ctx, pushCG)
		})

		It("[APPLICATION] returns push component snapshots scoped by application", func() {
			snapshots, err := loader.GetPushComponentSnapshotsForComponent(ctx, k8sClient, inputSnapApp)
			Expect(err).To(Succeed())
			Expect(snapshots).ToNot(BeNil())

			names := make([]string, len(*snapshots))
			for i, s := range *snapshots {
				names[i] = s.Name
			}
			Expect(names).To(ContainElement(pushSnapApp.Name))
			Expect(names).To(ContainElement(inputSnapApp.Name))
			Expect(names).ToNot(ContainElement(pushSnapCG.Name))
		})

		It("returns push component snapshots scoped by component group", func() {
			snapshots, err := loader.GetPushComponentSnapshotsForComponent(ctx, k8sClient, inputSnapCG)
			Expect(err).To(Succeed())
			Expect(snapshots).ToNot(BeNil())

			names := make([]string, len(*snapshots))
			for i, s := range *snapshots {
				names[i] = s.Name
			}
			Expect(names).To(ContainElement(pushSnapCG.Name))
			Expect(names).To(ContainElement(inputSnapCG.Name))
			Expect(names).ToNot(ContainElement(pushSnapApp.Name))
		})

		It("returns empty non-nil slice when snapshot has no SnapshotComponentLabel", func() {
			snapshots, err := loader.GetPushComponentSnapshotsForComponent(ctx, k8sClient, inputSnapNoComp)
			Expect(err).To(Succeed())
			Expect(snapshots).ToNot(BeNil())
			Expect(*snapshots).To(BeEmpty())
		})

		It("returns empty non-nil slice when snapshot has neither application nor component-group label", func() {
			snapshots, err := loader.GetPushComponentSnapshotsForComponent(ctx, k8sClient, inputSnapNoScope)
			Expect(err).To(Succeed())
			Expect(snapshots).ToNot(BeNil())
			Expect(*snapshots).To(BeEmpty())
		})
	})

	It("can get all componentGroups in the namespace", func() {
		componentGroups, err := loader.GetAllComponentGroupsInNamespace(ctx, k8sClient, "default")
		Expect(err).NotTo(HaveOccurred())
		Expect(componentGroups).To(ContainElement(HaveField("Name", "componentgroup-1")))
		Expect(componentGroups).To(ContainElement(HaveField("Name", "componentgroup-2")))
		Expect(componentGroups).To(ContainElement(HaveField("Name", hasContainerCompGroup.Name)))
	})

	It("can get componentGroups that contain another componentGroup", func() {
		componentGroups, err := loader.GetComponentGroupsContainingComponentGroup(ctx, k8sClient, hasComponentGroup1)
		Expect(err).NotTo(HaveOccurred())
		Expect(componentGroups).To(HaveLen(1))
		Expect((componentGroups)[0].Name).To(Equal(hasContainerCompGroup.Name))
	})

	It("can get the componentGroups that are nested in a componentGroup", func() {
		componentGroups, err := loader.GetNestedComponentGroupsForComponentGroup(ctx, k8sClient, hasContainerCompGroup)
		Expect(err).NotTo(HaveOccurred())
		Expect(componentGroups).To(HaveLen(2))
		Expect((componentGroups)[0].Name).To(Equal(hasComponentGroup1.Name))
	})

})

var _ = Describe("Loader secret, service account, and repository fetches", func() {
	var objectLoader ObjectLoader

	BeforeEach(func() {
		objectLoader = NewLoader()
	})

	Context("When fetching a Secret by name", func() {
		It("should return the Secret from the cluster", func() {
			secret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "loader-test-secret", Namespace: "default"},
				Type:       corev1.SecretTypeOpaque,
				Data:       map[string][]byte{"token": []byte("value")},
			}
			Expect(k8sClient.Create(ctx, secret)).To(Succeed())
			defer func() {
				Expect(k8sClient.Delete(ctx, secret)).To(Succeed())
			}()

			Eventually(func() error {
				return k8sClient.Get(ctx, types.NamespacedName{Name: secret.Name, Namespace: secret.Namespace}, &corev1.Secret{})
			}).Should(Succeed())

			fetched, err := objectLoader.GetSecret(ctx, k8sClient, secret.Name, secret.Namespace)
			Expect(err).NotTo(HaveOccurred())
			Expect(fetched.Name).To(Equal(secret.Name))
			Expect(fetched.Data["token"]).To(Equal([]byte("value")))
		})
	})

	Context("When fetching a ServiceAccount by name", func() {
		It("should return the ServiceAccount from the cluster", func() {
			sa := &corev1.ServiceAccount{
				ObjectMeta: metav1.ObjectMeta{Name: "loader-test-sa", Namespace: "default"},
			}
			Expect(k8sClient.Create(ctx, sa)).To(Succeed())
			defer func() {
				Expect(k8sClient.Delete(ctx, sa)).To(Succeed())
			}()

			Eventually(func() error {
				return k8sClient.Get(ctx, types.NamespacedName{Name: sa.Name, Namespace: sa.Namespace}, &corev1.ServiceAccount{})
			}).Should(Succeed())

			fetched, err := objectLoader.GetServiceAccount(ctx, k8sClient, sa.Name, sa.Namespace)
			Expect(err).NotTo(HaveOccurred())
			Expect(fetched.Name).To(Equal(sa.Name))
		})
	})

	Context("When listing Repository CRs in a namespace", func() {
		It("should return the Repository from that namespace", func() {
			repo := &pacv1alpha1.Repository{
				ObjectMeta: metav1.ObjectMeta{Name: "loader-test-repo", Namespace: "default"},
				Spec: pacv1alpha1.RepositorySpec{
					URL: "https://github.com/org/loader-test-repo",
				},
			}
			Expect(k8sClient.Create(ctx, repo)).To(Succeed())
			defer func() {
				Expect(k8sClient.Delete(ctx, repo)).To(Succeed())
			}()

			Eventually(func() error {
				return k8sClient.Get(ctx, types.NamespacedName{Name: repo.Name, Namespace: repo.Namespace}, &pacv1alpha1.Repository{})
			}).Should(Succeed())

			repos, err := objectLoader.GetAllRepositoriesInNamespace(ctx, k8sClient, "default")
			Expect(err).NotTo(HaveOccurred())
			Expect(*repos).To(ContainElement(HaveField("Name", repo.Name)))
		})
	})

	Context("When listing the ImageRepositories of a Component", func() {
		It("should return only the ImageRepositories that carry the Component's label", func() {
			imageRepository := &imagerepositoryv1alpha1.ImageRepository{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "loader-test-image-repository",
					Namespace: "default",
					Labels:    map[string]string{tektonconsts.ImageRepositoryComponentLabel: "loader-test-component"},
				},
			}
			otherImageRepository := imageRepository.DeepCopy()
			otherImageRepository.Name = "loader-test-other-image-repository"
			otherImageRepository.Labels[tektonconsts.ImageRepositoryComponentLabel] = "loader-test-other-component"
			Expect(k8sClient.Create(ctx, imageRepository)).To(Succeed())
			Expect(k8sClient.Create(ctx, otherImageRepository)).To(Succeed())
			defer func() {
				Expect(k8sClient.Delete(ctx, imageRepository)).To(Succeed())
				Expect(k8sClient.Delete(ctx, otherImageRepository)).To(Succeed())
			}()

			Eventually(func() error {
				return k8sClient.Get(ctx, client.ObjectKeyFromObject(otherImageRepository), &imagerepositoryv1alpha1.ImageRepository{})
			}).Should(Succeed())

			imageRepositories, err := objectLoader.GetImageRepositoriesForComponent(ctx, k8sClient, "loader-test-component", "default")
			Expect(err).NotTo(HaveOccurred())
			Expect(*imageRepositories).To(ConsistOf(HaveField("Name", imageRepository.Name)))
		})
	})
})

var _ = Describe("mergeSnapshotsPreferKonflux", func() {
	// snap builds a canonical Snapshot identified by namespace/name, using Spec.Application as a
	// marker so tests can tell which apiGroup a merged entry came from.
	snap := func(namespace, name, marker string) oldapplicationapiv1alpha1.Snapshot {
		return oldapplicationapiv1alpha1.Snapshot{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
			Spec:       oldapplicationapiv1alpha1.SnapshotSpec{Application: marker},
		}
	}

	It("returns only the appstudio snapshots when there are no konflux ones", func() {
		appstudio := []oldapplicationapiv1alpha1.Snapshot{snap("ns", "a", "appstudio")}
		merged := mergeSnapshotsPreferKonflux(ctx, appstudio, nil)
		Expect(merged).To(HaveLen(1))
		Expect(merged[0].Name).To(Equal("a"))
		Expect(merged[0].Spec.Application).To(Equal("appstudio"))
	})

	It("returns only the konflux snapshots when there are no appstudio ones", func() {
		konflux := []oldapplicationapiv1alpha1.Snapshot{snap("ns", "a", "konflux")}
		merged := mergeSnapshotsPreferKonflux(ctx, nil, konflux)
		Expect(merged).To(HaveLen(1))
		Expect(merged[0].Name).To(Equal("a"))
		Expect(merged[0].Spec.Application).To(Equal("konflux"))
	})

	It("appends konflux snapshots that do not collide with appstudio ones", func() {
		appstudio := []oldapplicationapiv1alpha1.Snapshot{snap("ns", "a", "appstudio")}
		konflux := []oldapplicationapiv1alpha1.Snapshot{snap("ns", "b", "konflux")}
		merged := mergeSnapshotsPreferKonflux(ctx, appstudio, konflux)
		Expect(merged).To(HaveLen(2))
		names := []string{merged[0].Name, merged[1].Name}
		Expect(names).To(ConsistOf("a", "b"))
	})

	It("prefers the konflux snapshot when the same namespace/name exists in both apiGroups", func() {
		appstudio := []oldapplicationapiv1alpha1.Snapshot{
			snap("ns", "dup", "appstudio"),
			snap("ns", "only-appstudio", "appstudio"),
		}
		konflux := []oldapplicationapiv1alpha1.Snapshot{
			snap("ns", "dup", "konflux"),
			snap("ns", "only-konflux", "konflux"),
		}
		merged := mergeSnapshotsPreferKonflux(ctx, appstudio, konflux)
		Expect(merged).To(HaveLen(3))

		byName := map[string]oldapplicationapiv1alpha1.Snapshot{}
		for _, s := range merged {
			byName[s.Name] = s
		}
		// The duplicate is replaced in place by the konflux version.
		Expect(byName["dup"].Spec.Application).To(Equal("konflux"))
		Expect(byName["only-appstudio"].Spec.Application).To(Equal("appstudio"))
		Expect(byName["only-konflux"].Spec.Application).To(Equal("konflux"))
	})

	It("does not treat same-name snapshots in different namespaces as duplicates", func() {
		appstudio := []oldapplicationapiv1alpha1.Snapshot{snap("ns1", "same", "appstudio")}
		konflux := []oldapplicationapiv1alpha1.Snapshot{snap("ns2", "same", "konflux")}
		merged := mergeSnapshotsPreferKonflux(ctx, appstudio, konflux)
		Expect(merged).To(HaveLen(2))
	})
})

type errReader struct {
	err error
}

func (r errReader) Get(context.Context, client.ObjectKey, client.Object, ...client.GetOption) error {
	return r.err
}

func (r errReader) List(context.Context, client.ObjectList, ...client.ListOption) error {
	return r.err
}
