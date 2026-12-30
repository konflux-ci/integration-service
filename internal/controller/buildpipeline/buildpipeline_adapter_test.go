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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"strconv"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	konfluxv1beta2 "github.com/konflux-ci/integration-service/api/konflux/v1beta2"
	"github.com/konflux-ci/integration-service/api/v1beta2"
	"github.com/konflux-ci/integration-service/gitops"
	"github.com/konflux-ci/integration-service/helpers"
	"github.com/konflux-ci/integration-service/loader"
	intgteststat "github.com/konflux-ci/integration-service/pkg/integrationteststatus"
	"github.com/konflux-ci/integration-service/pkg/keys"
	"github.com/konflux-ci/integration-service/pkg/tracing"
	"github.com/konflux-ci/integration-service/snapshot"
	"github.com/konflux-ci/integration-service/status"
	"github.com/konflux-ci/integration-service/tekton"
	"github.com/konflux-ci/integration-service/tekton/nudging"
	"github.com/konflux-ci/operator-toolkit/metadata"
	"knative.dev/pkg/apis"
	v1 "knative.dev/pkg/apis/duck/v1"

	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.uber.org/mock/gomock"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/strings/slices"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	ctrl "sigs.k8s.io/controller-runtime"

	applicationapiv1alpha1 "github.com/konflux-ci/application-api/api/v1alpha1"
	tektonconsts "github.com/konflux-ci/integration-service/tekton/consts"
	toolkit "github.com/konflux-ci/operator-toolkit/loader"
	releasev1alpha1 "github.com/konflux-ci/release-service/api/v1alpha1"
	pacv1alpha1 "github.com/openshift-pipelines/pipelines-as-code/pkg/apis/pipelinesascode/v1alpha1"
	tektonv1 "github.com/tektoncd/pipeline/pkg/apis/pipeline/v1"
	"github.com/tonglil/buflogr"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clientsetscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

var _ = Describe("Pipeline Adapter", Ordered, func() {
	var (
		adapter                  *Adapter
		createAdapter            func() *Adapter
		createAdapterApplication func() *Adapter
		buf                      bytes.Buffer
		logger                   helpers.IntegrationLogger
		mockReporter             *status.MockReporterInterface
		mockStatus               *status.MockStatusInterface

		successfulTaskRun            *tektonv1.TaskRun
		failedTaskRun                *tektonv1.TaskRun
		buildPipelineRun             *tektonv1.PipelineRun
		buildPipelineRun2            *tektonv1.PipelineRun
		hasComp                      *applicationapiv1alpha1.Component
		hasComp2                     *applicationapiv1alpha1.Component
		hasApp                       *applicationapiv1alpha1.Application
		hasCompGroup                 *konfluxv1beta2.ComponentGroup
		hasSnapshot                  *applicationapiv1alpha1.Snapshot
		hasComSnapshot2              *applicationapiv1alpha1.Snapshot
		integrationTestScenario      *v1beta2.IntegrationTestScenario
		groupIntegrationTestScenario *v1beta2.IntegrationTestScenario
	)
	const (
		SampleRepoLink           = "https://github.com/devfile-samples/devfile-sample-java-springboot-basic"
		SampleCommit             = "a2ba645d50e471d5f084b"
		SampleDigest             = "sha256:841328df1b9f8c4087adbdcfec6cc99ac8308805dea83f6d415d6fb8d40227c1"
		SampleImageWithoutDigest = "quay.io/redhat-appstudio/sample-image"
		SampleImage              = SampleImageWithoutDigest + "@" + SampleDigest
		invalidDigest            = "invalidDigest"
		customLabel              = "custom.appstudio.openshift.io/custom-label"
		prGroup                  = "feature1"
		prGroupSha               = "feature1hash"
	)

	BeforeAll(func() {
		hasApp = &applicationapiv1alpha1.Application{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "application-sample",
				Namespace: "default",
			},
			Spec: applicationapiv1alpha1.ApplicationSpec{
				DisplayName: "application-sample",
				Description: "This is an example application",
			},
		}
		Expect(k8sClient.Create(ctx, hasApp)).Should(Succeed())

		logger = helpers.IntegrationLogger{Logger: ctrl.Log}.WithApp(*hasApp)

		hasComp = &applicationapiv1alpha1.Component{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "component-sample",
				Namespace: "default",
			},
			Spec: applicationapiv1alpha1.ComponentSpec{
				ComponentName:  "component-sample",
				Application:    "application-sample",
				ContainerImage: "invalidImage",
				Source: applicationapiv1alpha1.ComponentSource{
					ComponentSourceUnion: applicationapiv1alpha1.ComponentSourceUnion{
						GitSource: &applicationapiv1alpha1.GitSource{
							URL:      SampleRepoLink,
							Revision: SampleCommit,
							Context:  "rpms/my-component",
						},
					},
				},
			},
		}
		Expect(k8sClient.Create(ctx, hasComp)).Should(Succeed())

		hasComp2 = &applicationapiv1alpha1.Component{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "another-component-sample",
				Namespace: "default",
			},
			Spec: applicationapiv1alpha1.ComponentSpec{
				ComponentName:  "another-component-sample",
				Application:    "application-sample",
				ContainerImage: "",
				Source: applicationapiv1alpha1.ComponentSource{
					ComponentSourceUnion: applicationapiv1alpha1.ComponentSourceUnion{
						GitSource: &applicationapiv1alpha1.GitSource{
							URL:      SampleRepoLink,
							Revision: SampleCommit,
						},
					},
				},
			},
		}
		Expect(k8sClient.Create(ctx, hasComp2)).Should(Succeed())

		hasCompGroup = &konfluxv1beta2.ComponentGroup{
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
		Expect(k8sClient.Create(ctx, hasCompGroup)).Should(Succeed())

		hasCompGroup.Status = konfluxv1beta2.ComponentGroupStatus{
			Conditions: []metav1.Condition{
				metav1.Condition{
					Type:               "Succeeded",
					Status:             metav1.ConditionTrue,
					Reason:             "testing",
					Message:            "test condition",
					LastTransitionTime: metav1.Time{Time: time.Now()},
				},
			},
			GlobalCandidateList: []konfluxv1beta2.ComponentState{
				konfluxv1beta2.ComponentState{
					Name:                  "component-sample",
					Version:               "v1",
					URL:                   SampleRepoLink,
					LastPromotedImage:     SampleImage,
					LastPromotedCommit:    SampleCommit,
					LastPromotedBuildTime: &metav1.Time{Time: time.Now()},
				},
			},
		}
		Expect(k8sClient.Status().Update(ctx, hasCompGroup)).Should(Succeed())

		hasSnapshot = &applicationapiv1alpha1.Snapshot{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "snapshot-sample",
				Namespace: "default",
				Labels: map[string]string{
					gitops.SnapshotTypeLabel:                   "component",
					gitops.SnapshotComponentLabel:              hasComp.Name,
					gitops.PipelineAsCodeEventTypeLabel:        gitops.PipelineAsCodePullRequestType,
					gitops.PipelineAsCodePullRequestAnnotation: "1",
					gitops.PRGroupHashLabel:                    prGroupSha,
				},
				Annotations: map[string]string{
					gitops.PipelineAsCodeInstallationIDAnnotation: "123",
					gitops.PRGroupAnnotation:                      prGroup,
					gitops.PipelineAsCodeGitProviderAnnotation:    "github",
					gitops.IntegrationWorkflowAnnotation:          gitops.IntegrationWorkflowPullRequestValue,
				},
			},
			Spec: applicationapiv1alpha1.SnapshotSpec{
				Application: hasApp.Name,
				Components: []applicationapiv1alpha1.SnapshotComponent{
					{
						Name:           hasComp.Name,
						ContainerImage: SampleImage,
					},
				},
			},
		}
		Expect(k8sClient.Create(ctx, hasSnapshot)).Should(Succeed())

		hasComSnapshot2 = &applicationapiv1alpha1.Snapshot{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "hasComSnapshot2Name",
				Namespace: "default",
				Labels: map[string]string{
					gitops.SnapshotTypeLabel:                         gitops.SnapshotComponentType,
					gitops.SnapshotComponentLabel:                    hasComp2.Name,
					gitops.PipelineAsCodeEventTypeLabel:              gitops.PipelineAsCodePullRequestType,
					gitops.PRGroupHashLabel:                          prGroupSha,
					"pac.test.appstudio.openshift.io/url-org":        "testorg",
					"pac.test.appstudio.openshift.io/url-repository": "testrepo",
					gitops.PipelineAsCodeSHALabel:                    "sha",
					gitops.PipelineAsCodePullRequestAnnotation:       "1",
				},
				Annotations: map[string]string{
					gitops.PRGroupAnnotation:                      prGroup,
					gitops.PipelineAsCodeGitProviderAnnotation:    "github",
					gitops.PipelineAsCodePullRequestAnnotation:    "1",
					gitops.PipelineAsCodeInstallationIDAnnotation: "123",
				},
			},
			Spec: applicationapiv1alpha1.SnapshotSpec{
				Application: hasApp.Name,
			},
		}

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
							{Name: "bundle",
								Value: tektonv1.ParamValue{Type: "string", StringVal: "quay.io/redhat-appstudio/example-tekton-bundle:test"},
							},
							{Name: "name",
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
						Name: "TEST_OUTPUT",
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

		failedTaskRun = &tektonv1.TaskRun{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-taskrun-fail",
				Namespace: "default",
			},
			Spec: tektonv1.TaskRunSpec{
				TaskRef: &tektonv1.TaskRef{
					Name: "test-taskrun-fail",
					ResolverRef: tektonv1.ResolverRef{
						Resolver: "bundle",
						Params: tektonv1.Params{
							{Name: "bundle",
								Value: tektonv1.ParamValue{Type: "string", StringVal: "quay.io/redhat-appstudio/example-tekton-bundle:test"},
							},
							{Name: "name",
								Value: tektonv1.ParamValue{Type: "string", StringVal: "test-task"},
							},
						},
					},
				},
			},
		}

		Expect(k8sClient.Create(ctx, failedTaskRun)).Should(Succeed())

		failedTaskRun.Status = tektonv1.TaskRunStatus{
			TaskRunStatusFields: tektonv1.TaskRunStatusFields{
				StartTime:      &metav1.Time{Time: now},
				CompletionTime: &metav1.Time{Time: now.Add(5 * time.Minute)},
				Results: []tektonv1.TaskRunResult{
					{
						Name: "TEST_OUTPUT",
						Value: *tektonv1.NewStructuredValues(`{
											"result": "FAILURE",
											"timestamp": "2024-05-22T06:42:21+00:00",
											"failures": 1,
											"successes": 0,
											"warnings": 0
										}`),
					},
				},
			},
		}
		Expect(k8sClient.Status().Update(ctx, failedTaskRun)).Should(Succeed())

		integrationTestScenario = &v1beta2.IntegrationTestScenario{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "example-its",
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

		groupIntegrationTestScenario = &v1beta2.IntegrationTestScenario{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "example-its-group",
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
				Contexts: []v1beta2.TestContext{
					{
						Name:        "group",
						Description: "group testing",
					},
				},
			},
		}
	})

	BeforeEach(func() {
		buildPipelineRun = &tektonv1.PipelineRun{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "pipelinerun-build-sample",
				Namespace: "default",
				Labels: map[string]string{
					"pipelines.appstudio.openshift.io/type":    "build",
					"pipelines.openshift.io/used-by":           "build-cloud",
					"pipelines.openshift.io/runtime":           "nodejs",
					"pipelines.openshift.io/strategy":          "s2i",
					"appstudio.openshift.io/component":         "component-sample",
					"build.appstudio.redhat.com/target_branch": "main",
					"pipelinesascode.tekton.dev/event-type":    "pull_request",
					"pipelinesascode.tekton.dev/pull-request":  "1",
					customLabel: "custom-label",
					tektonconsts.PipelineRunComponentVersionLabel: "v1",
				},
				Annotations: map[string]string{
					"appstudio.redhat.com/updateComponentOnSuccess": "false",
					"pipelinesascode.tekton.dev/on-target-branch":   "[main,master]",
					"build.appstudio.openshift.io/repo":             "https://github.com/devfile-samples/devfile-sample-go-basic?rev=c713067b0e65fb3de50d1f7c457eb51c2ab0dbb0",
					"foo":                                           "bar",
					"chains.tekton.dev/signed":                      "true",
					"pipelinesascode.tekton.dev/source-branch":      "sourceBranch",
					"pipelinesascode.tekton.dev/url-org":            "redhat",
				},
				CreationTimestamp: metav1.Time{Time: time.Now()},
			},
			Spec: tektonv1.PipelineRunSpec{
				PipelineRef: &tektonv1.PipelineRef{
					Name: "build-pipeline-pass",
					ResolverRef: tektonv1.ResolverRef{
						Resolver: "bundle",
						Params: tektonv1.Params{
							{Name: "bundle",
								Value: tektonv1.ParamValue{Type: "string", StringVal: "quay.io/redhat-appstudio/example-tekton-bundle:test"},
							},
							{Name: "name",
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
							StringVal: SampleImageWithoutDigest,
						},
					},
				},
			},
		}
		Expect(k8sClient.Create(ctx, buildPipelineRun)).Should(Succeed())

		buildPipelineRun.Status = tektonv1.PipelineRunStatus{
			PipelineRunStatusFields: tektonv1.PipelineRunStatusFields{
				Results: []tektonv1.PipelineRunResult{
					{
						Name:  "IMAGE_DIGEST",
						Value: *tektonv1.NewStructuredValues(SampleDigest),
					},
					{
						Name:  "IMAGE_URL",
						Value: *tektonv1.NewStructuredValues(SampleImageWithoutDigest),
					},
					{
						Name:  "CHAINS-GIT_URL",
						Value: *tektonv1.NewStructuredValues(SampleRepoLink),
					},
					{
						Name:  "CHAINS-GIT_COMMIT",
						Value: *tektonv1.NewStructuredValues(SampleCommit),
					},
				},
				StartTime: &metav1.Time{Time: time.Now()},
			},
			Status: v1.Status{
				Conditions: v1.Conditions{
					apis.Condition{
						Reason: "Completed",
						Status: "True",
						Type:   apis.ConditionSucceeded,
					},
				},
			},
		}
		Expect(k8sClient.Status().Update(ctx, buildPipelineRun)).Should(Succeed())
	})

	AfterEach(func() {
		err := k8sClient.Delete(ctx, buildPipelineRun)
		Expect(err == nil || k8serrors.IsNotFound(err)).To(BeTrue())
	})

	AfterAll(func() {
		err := k8sClient.Delete(ctx, hasApp)
		Expect(err == nil || k8serrors.IsNotFound(err)).To(BeTrue())
		err = k8sClient.Delete(ctx, hasComp)
		Expect(err == nil || k8serrors.IsNotFound(err)).To(BeTrue())
		err = k8sClient.Delete(ctx, hasSnapshot)
		Expect(err == nil || k8serrors.IsNotFound(err)).To(BeTrue())
		err = k8sClient.Delete(ctx, successfulTaskRun)
		Expect(err == nil || k8serrors.IsNotFound(err)).To(BeTrue())
		err = k8sClient.Delete(ctx, failedTaskRun)
		Expect(err == nil || k8serrors.IsNotFound(err)).To(BeTrue())
		err = k8sClient.Delete(ctx, integrationTestScenario)
		Expect(err == nil || k8serrors.IsNotFound(err)).To(BeTrue())
	})

	When("NewAdapter is called", func() {
		It("creates and return a new adapter", func() {
			Expect(reflect.TypeOf(NewAdapter(ctx, buildPipelineRun, hasComp.Name, &[]konfluxv1beta2.ComponentGroup{*hasCompGroup}, logger, loader.NewMockLoader(), k8sClient))).To(Equal(reflect.TypeOf(&Adapter{})))
		})
	})

	When("NewAdapterWithApplication is called [APPLICATION]", func() {
		It("creates and return a new adapter", func() {
			Expect(reflect.TypeOf(NewAdapterWithApplication(ctx, buildPipelineRun, hasComp, hasApp, logger, loader.NewMockLoader(), k8sClient))).To(Equal(reflect.TypeOf(&Adapter{})))
		})
	})

	When("filterPipelineRunsForComponentGroups is called", func() {

		BeforeEach(func() {
			adapter = NewAdapter(ctx, buildPipelineRun, hasComp.Name, &[]konfluxv1beta2.ComponentGroup{*hasCompGroup}, logger, loader.NewMockLoader(), k8sClient)
		})

		It("returns an empty filtered list when there are no build PipelineRuns", func() {
			empty := []tektonv1.PipelineRun{}
			groups := &[]konfluxv1beta2.ComponentGroup{*hasCompGroup}

			result := adapter.filterPipelineRunsForComponentGroups(&empty, groups)
			Expect(result).NotTo(BeNil())
			Expect(*result).To(BeEmpty())
		})

		It("keeps PipelineRuns whose component label matches a component listed in some ComponentGroup, and skips others", func() {
			plrMatching := tektonv1.PipelineRun{
				ObjectMeta: metav1.ObjectMeta{
					Name: "build-plr-matching",
					Labels: map[string]string{
						tektonconsts.PipelineRunComponentLabel: "component-sample",
					},
				},
			}
			plrUnknownComponent := tektonv1.PipelineRun{
				ObjectMeta: metav1.ObjectMeta{
					Name: "build-plr-unknown",
					Labels: map[string]string{
						tektonconsts.PipelineRunComponentLabel: "not-in-any-group",
					},
				},
			}
			plrNoComponentLabel := tektonv1.PipelineRun{
				ObjectMeta: metav1.ObjectMeta{Name: "build-plr-no-label"},
			}

			stack := []tektonv1.PipelineRun{plrMatching, plrUnknownComponent, plrNoComponentLabel}
			groups := &[]konfluxv1beta2.ComponentGroup{*hasCompGroup}

			result := adapter.filterPipelineRunsForComponentGroups(&stack, groups)
			Expect(result).NotTo(BeNil())
			Expect(*result).To(HaveLen(1))
			Expect((*result)[0].Name).To(Equal("build-plr-matching"))
			Expect((*result)[0].Labels[tektonconsts.PipelineRunComponentLabel]).To(Equal("component-sample"))
		})

		It("keeps PipelineRuns whose new-style component label matches a component listed in some ComponentGroup", func() {
			plrMatching := tektonv1.PipelineRun{
				ObjectMeta: metav1.ObjectMeta{
					Name:   "build-plr-new-style",
					Labels: map[string]string{keys.BuildComponent().New: "component-sample"},
				},
			}
			stack := []tektonv1.PipelineRun{plrMatching}
			groups := &[]konfluxv1beta2.ComponentGroup{*hasCompGroup}

			result := adapter.filterPipelineRunsForComponentGroups(&stack, groups)
			Expect(result).NotTo(BeNil())
			Expect(*result).To(HaveLen(1))
			Expect((*result)[0].Name).To(Equal("build-plr-new-style"))
		})

		It("keeps PipelineRuns whose component label matches a component listed in some ComponentGroup and version, and skips others", func() {
			plrMatching := tektonv1.PipelineRun{
				ObjectMeta: metav1.ObjectMeta{
					Name: "build-plr-matching",
					Labels: map[string]string{
						tektonconsts.PipelineRunComponentLabel:        "component-sample",
						tektonconsts.PipelineRunComponentVersionLabel: "v1",
					},
				},
			}
			plrUnknownComponent := tektonv1.PipelineRun{
				ObjectMeta: metav1.ObjectMeta{
					Name: "build-plr-unknown",
					Labels: map[string]string{
						tektonconsts.PipelineRunComponentLabel: "not-in-any-group",
					},
				},
			}
			plrNoComponentLabel := tektonv1.PipelineRun{
				ObjectMeta: metav1.ObjectMeta{Name: "build-plr-no-label"},
			}

			stack := []tektonv1.PipelineRun{plrMatching, plrUnknownComponent, plrNoComponentLabel}
			groups := &[]konfluxv1beta2.ComponentGroup{*hasCompGroup}

			result := adapter.filterPipelineRunsForComponentGroups(&stack, groups)
			Expect(result).NotTo(BeNil())
			Expect(*result).To(HaveLen(1))
			Expect((*result)[0].Name).To(Equal("build-plr-matching"))
			Expect((*result)[0].Labels[tektonconsts.PipelineRunComponentLabel]).To(Equal("component-sample"))
		})

		It("includes a PipelineRun when the component matches any ComponentGroup in order", func() {
			groupAlpha := konfluxv1beta2.ComponentGroup{
				ObjectMeta: metav1.ObjectMeta{Name: "group-alpha"},
				Spec: konfluxv1beta2.ComponentGroupSpec{
					Components: []konfluxv1beta2.ComponentReference{
						{Name: "only-alpha", ComponentVersion: konfluxv1beta2.ComponentVersionReference{Name: "v1"}},
					},
				},
			}
			groupBeta := konfluxv1beta2.ComponentGroup{
				ObjectMeta: metav1.ObjectMeta{Name: "group-beta"},
				Spec: konfluxv1beta2.ComponentGroupSpec{
					Components: []konfluxv1beta2.ComponentReference{
						{Name: "only-beta", ComponentVersion: konfluxv1beta2.ComponentVersionReference{Name: "v1"}},
					},
				},
			}
			plr := tektonv1.PipelineRun{
				ObjectMeta: metav1.ObjectMeta{
					Name: "build-plr-only-beta",
					Labels: map[string]string{
						tektonconsts.PipelineRunComponentLabel: "only-beta",
					},
				},
			}
			stack := []tektonv1.PipelineRun{plr}
			groups := &[]konfluxv1beta2.ComponentGroup{groupAlpha, groupBeta}

			result := adapter.filterPipelineRunsForComponentGroups(&stack, groups)
			Expect(result).NotTo(BeNil())
			Expect(*result).To(HaveLen(1))
			Expect((*result)[0].Name).To(Equal("build-plr-only-beta"))
		})
	})

	When("NewAdapter is created", func() {
		BeforeEach(func() {
			adapter = createAdapter()
			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
				{
					ContextKey: loader.ComponentGroupContextKey,
					Resource:   hasCompGroup,
				},
				{
					ContextKey: loader.ComponentContextKey,
					Resource:   hasComp,
				},
				{
					ContextKey: loader.SnapshotContextKey,
					Resource:   hasSnapshot,
				},
				{
					ContextKey: loader.GetPipelineRunContextKey,
					Resource:   buildPipelineRun,
				},
			})
		})

		It("ensures snapshot creation handles name collisions with retry and suffix", func() {
			// Create a snapshot that will collide with the one we're trying to create
			collidingSnapshot := &applicationapiv1alpha1.Snapshot{
				ObjectMeta: metav1.ObjectMeta{
					Name:      gitops.GenerateSnapshotNameWithTimestamp(hasCompGroup.Name, buildPipelineRun.Status.StartTime.UnixMilli()),
					Namespace: hasCompGroup.Namespace,
				},
				Spec: applicationapiv1alpha1.SnapshotSpec{
					ComponentGroup: hasCompGroup.Name,
					Components:     []applicationapiv1alpha1.SnapshotComponent{},
				},
			}
			err := k8sClient.Create(ctx, collidingSnapshot)
			Expect(err).ToNot(HaveOccurred())

			// Now try to create another snapshot with the same name (will trigger collision)
			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
				{
					ContextKey: loader.ComponentGroupContextKey,
					Resource:   hasCompGroup,
				},
				{
					ContextKey: loader.NestedComponentGroupsContextKey,
					Resource:   []konfluxv1beta2.ComponentGroup{},
				},
				{
					ContextKey: loader.ComponentContextKey,
					Resource:   hasComp,
				},
				{
					ContextKey: loader.GetPipelineRunContextKey,
					Resource:   buildPipelineRun,
				},
				{
					ContextKey: loader.PipelineRunsContextKey,
					Resource:   []tektonv1.PipelineRun{*buildPipelineRun},
				},
				{
					ContextKey: loader.AllSnapshotsForBuildPipelineRunContextKey,
					Resource: map[string][]applicationapiv1alpha1.Snapshot{
						hasCompGroup.Name: nil,
					},
				},
				{
					ContextKey: loader.ApplicationComponentsContextKey,
					Resource:   []applicationapiv1alpha1.Component{*hasComp},
				},
			})

			// Should succeed after retry with suffix
			Eventually(func() bool {
				result, err := adapter.EnsureSnapshotExists()
				return !result.CancelRequest && err == nil
			}, time.Second*10).Should(BeTrue())

			// Wait for the cache to reflect the updated PipelineRun annotation
			var snapshotName string
			Eventually(func() bool {
				err = k8sClient.Get(ctx, client.ObjectKeyFromObject(buildPipelineRun), buildPipelineRun)
				if err != nil {
					return false
				}
				var found bool
				snapshotName, found = buildPipelineRun.Annotations[tektonconsts.SnapshotNamesLabel]
				return found
			}, time.Second*10).Should(BeTrue(), "PipelineRun should be annotated with snapshot name")

			// Verify the snapshot name either has a suffix or is different from colliding one
			// Format: prefix-YYYYMMDD-HHMMSS-mmm or prefix-YYYYMMDD-HHMMSS-mmm-xx
			Expect(snapshotName).To(MatchRegexp(`^component-group-sample-\d{8}-\d{6}-\d{3}(-[a-z0-9]{2})?$`))
			Expect(snapshotName).ToNot(Equal(collidingSnapshot.Name), "New snapshot should have different name than colliding one")

			// Verify the snapshot actually exists
			newSnapshot := &applicationapiv1alpha1.Snapshot{}
			err = k8sClient.Get(ctx, client.ObjectKey{Name: snapshotName, Namespace: hasCompGroup.Namespace}, newSnapshot)
			Expect(err).ToNot(HaveOccurred(), "Snapshot should exist in cluster")
			Expect(newSnapshot.Name).To(Equal(snapshotName))
		})

		It("ensure snapshot will not be created in instance when chains is incomplete", func() {
			var buf bytes.Buffer
			log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}
			// Set CreationTimestamp to recent time so timeout is not exceeded
			buildPipelineRun.CreationTimestamp = metav1.NewTime(time.Now())
			buildPipelineRun.Annotations = map[string]string{
				"appstudio.redhat.com/updateComponentOnSuccess": "false",
				"pipelinesascode.tekton.dev/on-target-branch":   "[main,master]",
				"build.appstudio.openshift.io/repo":             "https://github.com/devfile-samples/devfile-sample-go-basic?rev=c713067b0e65fb3de50d1f7c457eb51c2ab0dbb0",
				"foo":                                           "bar",
			}
			adapter = NewAdapter(ctx, buildPipelineRun, hasComp.Name, &[]konfluxv1beta2.ComponentGroup{*hasCompGroup}, log, loader.NewMockLoader(), k8sClient)

			Eventually(func() bool {
				result, err := adapter.EnsureSnapshotExists()
				return !result.CancelRequest && err != nil
			}, time.Second*10).Should(BeTrue())

			expectedLogEntry := "PipelineRun not yet signed by Chains, will requeue"
			Expect(buf.String()).Should(ContainSubstring(expectedLogEntry))
			unexpectedLogEntry := "Created new Snapshot"
			Expect(buf.String()).ShouldNot(ContainSubstring(unexpectedLogEntry))
			Expect(buildPipelineRun.Annotations).ShouldNot(HaveKey(helpers.CreateSnapshotAnnotationName))
		})

		It("ensure snapshot creation fails after exceeding chains signing timeout", func() {
			var buf bytes.Buffer
			log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}
			// Set CompletionTime far enough in the past to exceed the timeout
			buildPipelineRun.Status.CompletionTime = &metav1.Time{Time: time.Now().Add(-helpers.ChainsSignedCheckTimeout - time.Minute)}
			buildPipelineRun.Annotations = map[string]string{
				"appstudio.redhat.com/updateComponentOnSuccess": "false",
				"pipelinesascode.tekton.dev/on-target-branch":   "[main,master]",
				"build.appstudio.openshift.io/repo":             "https://github.com/devfile-samples/devfile-sample-go-basic?rev=c713067b0e65fb3de50d1f7c457eb51c2ab0dbb0",
				"foo":                                           "bar",
			}
			adapter = NewAdapter(ctx, buildPipelineRun, hasComp.Name, &[]konfluxv1beta2.ComponentGroup{*hasCompGroup}, log, loader.NewMockLoader(), k8sClient)

			Eventually(func() bool {
				result, err := adapter.EnsureSnapshotExists()
				return !result.CancelRequest && err != nil
			}, time.Second*15).Should(BeTrue())

			expectedLogEntry := "Exceeded timeout waiting for Chains signing"
			Expect(buf.String()).Should(ContainSubstring(expectedLogEntry))
		})

		It("ensure error info is added to build pipelineRun annotation", func() {
			buildPipelineRun.Status = tektonv1.PipelineRunStatus{
				PipelineRunStatusFields: tektonv1.PipelineRunStatusFields{
					Results: []tektonv1.PipelineRunResult{
						{
							Name:  "IMAGE_DIGEST",
							Value: *tektonv1.NewStructuredValues(invalidDigest),
						},
						{
							Name:  "IMAGE_URL",
							Value: *tektonv1.NewStructuredValues(SampleImageWithoutDigest),
						},
						{
							Name:  "CHAINS-GIT_URL",
							Value: *tektonv1.NewStructuredValues(SampleRepoLink),
						},
						{
							Name:  "CHAINS-GIT_COMMIT",
							Value: *tektonv1.NewStructuredValues(SampleCommit),
						},
					},
				},
				Status: v1.Status{
					Conditions: v1.Conditions{
						apis.Condition{
							Reason: "Completed",
							Status: "True",
							Type:   apis.ConditionSucceeded,
						},
					},
				},
			}
			Expect(k8sClient.Status().Update(ctx, buildPipelineRun)).Should(Succeed())
			adapter = createAdapter()
			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
				{
					ContextKey: loader.ComponentGroupContextKey,
					Resource:   hasCompGroup,
				},
				{
					ContextKey: loader.NestedComponentGroupsContextKey,
					Resource:   []konfluxv1beta2.ComponentGroup{},
				},
				{
					ContextKey: loader.ComponentContextKey,
					Resource:   hasComp,
				},
				{
					ContextKey: loader.SnapshotContextKey,
					Resource:   hasSnapshot,
				},
				{
					ContextKey: loader.GetPipelineRunContextKey,
					Resource:   buildPipelineRun,
				},
				{
					ContextKey: loader.AllSnapshotsForBuildPipelineRunContextKey,
					Resource: map[string][]applicationapiv1alpha1.Snapshot{
						hasCompGroup.Name: nil,
					},
				},
			})
			_, err := snapshot.PrepareSnapshotForPipelineRun(adapter.context, adapter.client, adapter.pipelineRun, adapter.componentName, hasCompGroup, adapter.loader)
			Expect(helpers.IsInvalidImageDigestError(err)).To(BeTrue())
			Eventually(func() bool {
				result, err := adapter.EnsureSnapshotExists()
				return result.CancelRequest && err == nil
			}, time.Second*10).Should(BeTrue())
			Expect(adapter.pipelineRun.GetAnnotations()[helpers.CreateSnapshotAnnotationName]).ToNot(BeNil())
			var info map[string]string
			err = json.Unmarshal([]byte(adapter.pipelineRun.GetAnnotations()[helpers.CreateSnapshotAnnotationName]), &info)
			Expect(err).NotTo(HaveOccurred())
			invalidDigestError := helpers.NewInvalidImageDigestError(hasComp.Name, SampleImageWithoutDigest+"@"+invalidDigest)
			Expect(info["status"]).To(Equal("failed"))
			Expect(info["message"]).Should(ContainSubstring(invalidDigestError.Error()))
		})
	})

	When("NewAdapterWithApplication is created [APPLICATION]", func() {
		BeforeEach(func() {
			adapter = createAdapterApplication()
			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
				{
					ContextKey: loader.ApplicationContextKey,
					Resource:   hasApp,
				},
				{
					ContextKey: loader.ComponentContextKey,
					Resource:   hasComp,
				},
				{
					ContextKey: loader.SnapshotContextKey,
					Resource:   hasSnapshot,
				},
				{
					ContextKey: loader.GetPipelineRunContextKey,
					Resource:   buildPipelineRun,
				},
				{
					ContextKey: loader.ApplicationComponentsContextKey,
					Resource:   []applicationapiv1alpha1.Component{*hasComp, *hasComp2},
				},
			})
		})

		It("ensures the Imagepullspec and ComponentSource from pipelinerun and prepare snapshot can be created", func() {
			imagePullSpec, err := tekton.GetImagePullSpecFromPipelineRun(buildPipelineRun)
			Expect(err).ToNot(HaveOccurred())
			Expect(imagePullSpec).NotTo(BeEmpty())

			componentSource, err := tekton.GetComponentSourceFromPipelineRun(buildPipelineRun)
			Expect(err).ToNot(HaveOccurred())

			applicationComponents, err := adapter.loader.GetAllApplicationComponents(adapter.context, adapter.client, adapter.application)
			Expect(err).ToNot(HaveOccurred())
			Expect(applicationComponents).NotTo(BeNil())

			snapshot, err := gitops.PrepareSnapshot(adapter.context, adapter.client, hasApp, applicationComponents, hasComp, imagePullSpec, componentSource)
			Expect(snapshot).NotTo(BeNil())
			Expect(err).ToNot(HaveOccurred())
			Expect(snapshot.Spec.Components).To(HaveLen(1), "One component should have been added to snapshot.  Other component should have been omited due to empty ContainerImage field or missing valid digest")
			Expect(snapshot.Spec.Components[0].Name).To(Equal(hasComp.Name), "The built component should have been added to the snapshot")
			Expect(snapshot.Annotations[helpers.CreateSnapshotAnnotationName]).To(Equal("Component(s) 'another-component-sample' is(are) not included in snapshot due to missing valid containerImage or git source"))
		})

		It("ensures that snapshot has label pointing to build pipelinerun", func() {
			expectedSnapshot, err := adapter.prepareSnapshotForPipelineRun(buildPipelineRun, hasComp, hasApp)
			Expect(err).ToNot(HaveOccurred())
			Expect(expectedSnapshot).NotTo(BeNil())

			Expect(expectedSnapshot.Labels).NotTo(BeNil())
			Expect(expectedSnapshot.Labels).Should(HaveKeyWithValue(Equal(gitops.BuildPipelineRunNameLabel), Equal(buildPipelineRun.Name)))
			Expect(expectedSnapshot.Labels).Should(HaveKeyWithValue(Equal(gitops.ApplicationNameLabel), Equal(hasApp.Name)))

			// Verify BuildPipelineRunStartTime annotation uses millisecond precision
			Expect(metadata.HasAnnotation(expectedSnapshot, gitops.BuildPipelineRunStartTime)).To(BeTrue())
			Expect(expectedSnapshot.Annotations[gitops.BuildPipelineRunStartTime]).NotTo(BeNil())

			// Verify annotation value is in milliseconds (should be > 1000000000000 for recent timestamps)
			startTimeMillis, err := strconv.ParseInt(expectedSnapshot.Annotations[gitops.BuildPipelineRunStartTime], 10, 64)
			Expect(err).ToNot(HaveOccurred())
			Expect(startTimeMillis).To(BeNumerically(">", 1000000000000)) // Millisecond timestamp

			// Verify snapshot name has timestamp format: prefix-YYYYMMDD-HHMMSS-mmm
			Expect(expectedSnapshot.Name).To(MatchRegexp(`^application-sample-\d{8}-\d{6}-\d{3}$`))

			// Verify the name matches the BuildPipelineRunStartTime annotation
			expectedName := gitops.GenerateSnapshotNameWithTimestamp(hasApp.Name, startTimeMillis)
			Expect(expectedSnapshot.Name).To(Equal(expectedName))
		})

		It("ensures snapshot name is set with fallback timestamp when StartTime is nil", func() {
			buildPipelineRunNoStartTime := buildPipelineRun.DeepCopy()
			buildPipelineRunNoStartTime.Status.StartTime = nil

			expectedSnapshot, err := adapter.prepareSnapshotForPipelineRun(buildPipelineRunNoStartTime, hasComp, hasApp)
			Expect(err).ToNot(HaveOccurred())
			Expect(expectedSnapshot).NotTo(BeNil())

			// Should still have a valid name with timestamp format
			Expect(expectedSnapshot.Name).To(MatchRegexp(`^application-sample-\d{8}-\d{6}-\d{3}$`))

			// Should have BuildPipelineRunStartTime annotation set (from fallback)
			Expect(metadata.HasAnnotation(expectedSnapshot, gitops.BuildPipelineRunStartTime)).To(BeTrue())

			// Verify annotation value is in milliseconds (from fallback)
			startTimeMillis, err := strconv.ParseInt(expectedSnapshot.Annotations[gitops.BuildPipelineRunStartTime], 10, 64)
			Expect(err).ToNot(HaveOccurred())
			Expect(startTimeMillis).To(BeNumerically(">", 1000000000000)) // Millisecond timestamp

			// Verify the name matches the fallback timestamp
			expectedName := gitops.GenerateSnapshotNameWithTimestamp(hasApp.Name, startTimeMillis)
			Expect(expectedSnapshot.Name).To(Equal(expectedName))
		})

		It("ensures snapshot creation handles name collisions with retry and suffix", func() {
			// Create a snapshot that will collide with the one we're trying to create
			collidingSnapshot := &applicationapiv1alpha1.Snapshot{
				ObjectMeta: metav1.ObjectMeta{
					Name:      gitops.GenerateSnapshotNameWithTimestamp(hasApp.Name, buildPipelineRun.Status.StartTime.UnixMilli()),
					Namespace: hasApp.Namespace,
				},
				Spec: applicationapiv1alpha1.SnapshotSpec{
					Application: hasApp.Name,
					Components:  []applicationapiv1alpha1.SnapshotComponent{},
				},
			}
			err := k8sClient.Create(ctx, collidingSnapshot)
			Expect(err).ToNot(HaveOccurred())

			// Now try to create another snapshot with the same name (will trigger collision)
			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
				{
					ContextKey: loader.ApplicationContextKey,
					Resource:   hasApp,
				},
				{
					ContextKey: loader.ComponentContextKey,
					Resource:   hasComp,
				},
				{
					ContextKey: loader.GetPipelineRunContextKey,
					Resource:   buildPipelineRun,
				},
				{
					ContextKey: loader.PipelineRunsContextKey,
					Resource:   []tektonv1.PipelineRun{*buildPipelineRun},
				},
				{
					ContextKey: loader.AllSnapshotsForBuildPipelineRunApplicationContextKey,
					Resource:   []applicationapiv1alpha1.Snapshot{},
				},
				{
					ContextKey: loader.ApplicationComponentsContextKey,
					Resource:   []applicationapiv1alpha1.Component{*hasComp},
				},
			})

			// Should succeed after retry with suffix
			Eventually(func() bool {
				result, err := adapter.EnsureSnapshotExistsApplication()
				return !result.CancelRequest && err == nil
			}, time.Second*10).Should(BeTrue())

			// Wait for the cache to reflect the updated PipelineRun annotation
			var snapshotName string
			Eventually(func() bool {
				err = k8sClient.Get(ctx, client.ObjectKeyFromObject(buildPipelineRun), buildPipelineRun)
				if err != nil {
					return false
				}
				var found bool
				snapshotName, found = buildPipelineRun.Annotations[tektonconsts.SnapshotNameLabel]
				return found
			}, time.Second*10).Should(BeTrue(), "PipelineRun should be annotated with snapshot name")

			// Verify the snapshot name either has a suffix or is different from colliding one
			// Format: prefix-YYYYMMDD-HHMMSS-mmm or prefix-YYYYMMDD-HHMMSS-mmm-xx
			Expect(snapshotName).To(MatchRegexp(`^application-sample-\d{8}-\d{6}-\d{3}(-[a-z0-9]{2})?$`))
			Expect(snapshotName).ToNot(Equal(collidingSnapshot.Name), "New snapshot should have different name than colliding one")

			// Verify the snapshot actually exists
			newSnapshot := &applicationapiv1alpha1.Snapshot{}
			err = k8sClient.Get(ctx, client.ObjectKey{Name: snapshotName, Namespace: hasApp.Namespace}, newSnapshot)
			Expect(err).ToNot(HaveOccurred(), "Snapshot should exist in cluster")
			Expect(newSnapshot.Name).To(Equal(snapshotName))
		})

		It("ensures that Labels and Annotations were copied to snapshot from pipelinerun", func() {
			copyToSnapshot, err := adapter.prepareSnapshotForPipelineRun(buildPipelineRun, hasComp, hasApp)
			Expect(err).ToNot(HaveOccurred())
			Expect(copyToSnapshot).NotTo(BeNil())

			prefixes := []string{gitops.BuildPipelineRunPrefix, gitops.CustomLabelPrefix, gitops.TestLabelPrefix}
			gitops.CopySnapshotLabelsAndAnnotations(&hasApp.ObjectMeta, copyToSnapshot, hasComp.Name, &buildPipelineRun.ObjectMeta, prefixes, true)
			Expect(copyToSnapshot.Labels[gitops.SnapshotTypeLabel]).To(Equal(gitops.SnapshotComponentType))
			Expect(copyToSnapshot.Labels[gitops.SnapshotComponentLabel]).To(Equal(hasComp.Name))
			Expect(copyToSnapshot.Labels[gitops.ApplicationNameLabel]).To(Equal(hasApp.Name))
			Expect(copyToSnapshot.Labels["build.appstudio.redhat.com/target_branch"]).To(Equal("main"))
			Expect(copyToSnapshot.Annotations["build.appstudio.openshift.io/repo"]).To(Equal("https://github.com/devfile-samples/devfile-sample-go-basic?rev=c713067b0e65fb3de50d1f7c457eb51c2ab0dbb0"))
			Expect(copyToSnapshot.Labels[gitops.PipelineAsCodeEventTypeLabel]).To(Equal(buildPipelineRun.Labels["pipelinesascode.tekton.dev/event-type"]))
			Expect(copyToSnapshot.Labels[customLabel]).To(Equal(buildPipelineRun.Labels[customLabel]))

		})

		It("ensures that snapshot has Pull request label based on the merge queue's temporary source branch extracted from build pipelinerun", func() {
			mergeQueueBuildPipelineRun := buildPipelineRun.DeepCopy()
			mergeQueueBuildPipelineRun.Annotations[tektonconsts.PipelineAsCodeSourceBranchAnnotation] = "gh-readonly-queue/main/pr-2987-bda9b312bf224a6b5fb1e7ed6ae76dd9e6b1b75b"
			mergeQueueBuildPipelineRun.Labels[tektonconsts.PipelineAsCodeEventTypeLabel] = "push"
			mergeQueueBuildPipelineRun.Labels[tektonconsts.PipelineAsCodePullRequestLabel] = ""
			mergeQueueBuildPipelineRun.Annotations[tektonconsts.PipelineAsCodePullRequestLabel] = ""
			mergeQueueBuildPipelineRun.Name = buildPipelineRun.Name + "-merge"
			expectedSnapshot, err := adapter.prepareSnapshotForPipelineRun(mergeQueueBuildPipelineRun, hasComp, hasApp)
			Expect(err).ToNot(HaveOccurred())
			Expect(expectedSnapshot).NotTo(BeNil())

			Expect(expectedSnapshot.Labels).NotTo(BeNil())
			Expect(expectedSnapshot.Labels).Should(HaveKeyWithValue(Equal(gitops.BuildPipelineRunNameLabel), Equal(mergeQueueBuildPipelineRun.Name)))
			Expect(expectedSnapshot.Labels).Should(HaveKeyWithValue(Equal(gitops.ApplicationNameLabel), Equal(hasApp.Name)))
			Expect(expectedSnapshot.Labels).Should(HaveKeyWithValue(Equal(gitops.PipelineAsCodePullRequestAnnotation), Equal("2987")))
			Expect(expectedSnapshot.Annotations).Should(HaveKeyWithValue(Equal(gitops.PipelineAsCodePullRequestAnnotation), Equal("2987")))
		})

		It("ensure err is returned when pipelinerun doesn't have Result for ", func() {
			// We don't need to update the underlying resource on the control plane,
			// so we create a copy and modify its status. This prevents update conflicts in other tests.
			buildPipelineRunNoSource := buildPipelineRun.DeepCopy()
			buildPipelineRunNoSource.Status = tektonv1.PipelineRunStatus{
				PipelineRunStatusFields: tektonv1.PipelineRunStatusFields{
					ChildReferences: []tektonv1.ChildStatusReference{
						{
							Name:             successfulTaskRun.Name,
							PipelineTaskName: "task1",
						},
					},
					Results: []tektonv1.PipelineRunResult{
						{
							Name:  "CHAINS-GIT_URL",
							Value: *tektonv1.NewStructuredValues(SampleRepoLink),
						},
					},
				},
				Status: v1.Status{
					Conditions: v1.Conditions{
						apis.Condition{
							Reason: "Completed",
							Status: "True",
							Type:   apis.ConditionSucceeded,
						},
					},
				},
			}

			componentSource, err := tekton.GetComponentSourceFromPipelineRun(buildPipelineRunNoSource)
			Expect(componentSource).To(BeNil())
			Expect(err).To(HaveOccurred())
		})

		It("ensure err is returned when pipelinerun doesn't have Result for customized error and build pipelineRun annotated ", func() {
			// We don't need to update the underlying resource on the control plane,
			// so we create a copy and modify its status. This prevents update conflicts in other tests.
			buildPipelineRunNoSource := buildPipelineRun.DeepCopy()
			buildPipelineRunNoSource.Status = tektonv1.PipelineRunStatus{
				PipelineRunStatusFields: tektonv1.PipelineRunStatusFields{
					ChildReferences: []tektonv1.ChildStatusReference{
						{
							Name:             successfulTaskRun.Name,
							PipelineTaskName: "task1",
						},
					},
					Results: []tektonv1.PipelineRunResult{
						{
							Name:  "CHAINS-GIT_URL",
							Value: *tektonv1.NewStructuredValues(SampleRepoLink),
						},
						{
							Name:  "IMAGE_URL",
							Value: *tektonv1.NewStructuredValues(SampleImageWithoutDigest),
						},
					},
				},
				Status: v1.Status{
					Conditions: v1.Conditions{
						apis.Condition{
							Reason: "Completed",
							Status: "True",
							Type:   apis.ConditionSucceeded,
						},
					},
				},
			}

			messageError := "Missing info IMAGE_DIGEST from pipelinerun pipelinerun-build-sample"
			var info map[string]string
			expectedSnap, err := adapter.prepareSnapshotForPipelineRun(buildPipelineRunNoSource, hasComp, hasApp)
			Expect(expectedSnap).To(BeNil())
			Expect(err).To(HaveOccurred())
			err = tekton.AnnotateBuildPipelineRunWithCreateSnapshotAnnotation(adapter.context, buildPipelineRun, adapter.client, err)
			Expect(err).NotTo(HaveOccurred())
			Expect(adapter.pipelineRun.GetAnnotations()[helpers.CreateSnapshotAnnotationName]).ToNot(BeNil())
			err = json.Unmarshal([]byte(adapter.pipelineRun.GetAnnotations()[helpers.CreateSnapshotAnnotationName]), &info)
			Expect(err).NotTo(HaveOccurred())
			Expect(info["status"]).To(Equal("failed"))
			Expect(info["message"]).To(Equal("Failed to create snapshot. Error: " + messageError))
		})

		It("ensures pipelines as code labels and annotations are propagated to the snapshot", func() {
			snapshot, err := adapter.prepareSnapshotForPipelineRun(buildPipelineRun, hasComp, hasApp)
			Expect(err).ToNot(HaveOccurred())
			Expect(snapshot).ToNot(BeNil())
			annotation, found := snapshot.GetAnnotations()["pac.test.appstudio.openshift.io/on-target-branch"]
			Expect(found).To(BeTrue())
			Expect(annotation).To(Equal("[main,master]"))
			label, found := snapshot.GetLabels()["pac.test.appstudio.openshift.io/event-type"]
			Expect(found).To(BeTrue())
			Expect(label).To(Equal("pull_request"))
		})

		It("ensures non-pipelines as code labels and annotations are NOT propagated to the snapshot", func() {
			snapshot, err := adapter.prepareSnapshotForPipelineRun(buildPipelineRun, hasComp, hasApp)
			Expect(err).ToNot(HaveOccurred())
			Expect(snapshot).ToNot(BeNil())

			// non-PaC labels are not copied
			_, found := buildPipelineRun.GetLabels()["pipelines.appstudio.openshift.io/type"]
			Expect(found).To(BeTrue())
			_, found = snapshot.GetLabels()["pipelines.appstudio.openshift.io/type"]
			Expect(found).To(BeFalse())

			// non-PaC annotations are not copied
			_, found = buildPipelineRun.GetAnnotations()["foo"]
			Expect(found).To(BeTrue())
			_, found = snapshot.GetAnnotations()["foo"]
			Expect(found).To(BeFalse())
		})

		It("ensures build labels and annotations prefixed with 'build.appstudio' are propagated to the snapshot", func() {
			snapshot, err := adapter.prepareSnapshotForPipelineRun(buildPipelineRun, hasComp, hasApp)
			Expect(err).ToNot(HaveOccurred())
			Expect(snapshot).ToNot(BeNil())

			annotation, found := snapshot.GetAnnotations()["build.appstudio.openshift.io/repo"]
			Expect(found).To(BeTrue())
			Expect(annotation).To(Equal("https://github.com/devfile-samples/devfile-sample-go-basic?rev=c713067b0e65fb3de50d1f7c457eb51c2ab0dbb0"))

			label, found := snapshot.GetLabels()["build.appstudio.redhat.com/target_branch"]
			Expect(found).To(BeTrue())
			Expect(label).To(Equal("main"))
		})

		It("ensures build labels and annotations non-prefixed with 'build.appstudio' are NOT propagated to the snapshot", func() {
			snapshot, err := adapter.prepareSnapshotForPipelineRun(buildPipelineRun, hasComp, hasApp)
			Expect(err).ToNot(HaveOccurred())
			Expect(snapshot).ToNot(BeNil())

			// build annotations non-prefixed with 'build.appstudio' are not copied
			_, found := buildPipelineRun.GetAnnotations()["appstudio.redhat.com/updateComponentOnSuccess"]
			Expect(found).To(BeTrue())
			_, found = snapshot.GetAnnotations()["appstudio.redhat.com/updateComponentOnSuccess"]
			Expect(found).To(BeFalse())

			// build labels non-prefixed with 'build.appstudio' are not copied
			_, found = buildPipelineRun.GetLabels()["pipelines.appstudio.openshift.io/type"]
			Expect(found).To(BeTrue())
			_, found = snapshot.GetLabels()["pipelines.appstudio.openshift.io/type"]
			Expect(found).To(BeFalse())
		})

		It("ensures integration workflow annotation is set to 'pull-request' for pr events", func() {
			// default buildPipelineRun already has event-type set to pull_request
			snapshot, err := adapter.prepareSnapshotForPipelineRun(buildPipelineRun, hasComp, hasApp)
			Expect(err).ToNot(HaveOccurred())
			Expect(snapshot).ToNot(BeNil())

			annotation, found := snapshot.GetAnnotations()[gitops.IntegrationWorkflowAnnotation]
			Expect(found).To(BeTrue())
			Expect(annotation).To(Equal(gitops.IntegrationWorkflowPullRequestValue))
			Expect(annotation).To(Equal("pull-request"))
		})

		It("ensures integration workflow annotation is set to 'push' for push events", func() {
			// copy buildPipelineRun and modify it to be a push event
			pushPipelineRun := buildPipelineRun.DeepCopy()
			pushPipelineRun.Labels["pipelinesascode.tekton.dev/event-type"] = "push"
			delete(pushPipelineRun.Labels, "pipelinesascode.tekton.dev/pull-request")

			snapshot, err := adapter.prepareSnapshotForPipelineRun(pushPipelineRun, hasComp, hasApp)
			Expect(err).ToNot(HaveOccurred())
			Expect(snapshot).ToNot(BeNil())

			annotation, found := snapshot.GetAnnotations()[gitops.IntegrationWorkflowAnnotation]
			Expect(found).To(BeTrue())
			Expect(annotation).To(Equal(gitops.IntegrationWorkflowPushValue))
			Expect(annotation).To(Equal("push"))
		})

		It("ensures built component snapshot includes git context from Component spec", func() {
			snapshot, err := adapter.prepareSnapshotForPipelineRun(buildPipelineRun, hasComp, hasApp)
			Expect(err).ToNot(HaveOccurred())
			Expect(snapshot).ToNot(BeNil())
			var built *applicationapiv1alpha1.SnapshotComponent
			for i := range snapshot.Spec.Components {
				if snapshot.Spec.Components[i].Name == hasComp.Name {
					built = &snapshot.Spec.Components[i]
					break
				}
			}
			Expect(built).NotTo(BeNil())
			Expect(built.Source.GitSource).NotTo(BeNil())
			Expect(built.Source.GitSource.Context).To(Equal("rpms/my-component"))
		})

		It("ensures PipelineRun context annotation overrides Component spec git context", func() {
			plr := buildPipelineRun.DeepCopy()
			plr.Annotations[tektonconsts.PipelineRunComponentVersionContextAnnotation] = "annotation-context"
			snapshot, err := adapter.prepareSnapshotForPipelineRun(plr, hasComp, hasApp)
			Expect(err).ToNot(HaveOccurred())
			Expect(snapshot).ToNot(BeNil())
			var built *applicationapiv1alpha1.SnapshotComponent
			for i := range snapshot.Spec.Components {
				if snapshot.Spec.Components[i].Name == hasComp.Name {
					built = &snapshot.Spec.Components[i]
					break
				}
			}
			Expect(built).NotTo(BeNil())
			Expect(built.Source.GitSource).NotTo(BeNil())
			Expect(built.Source.GitSource.Context).To(Equal("annotation-context"))
		})

		It("ensure snapshot will not be created in instance when chains is incomplete", func() {
			var buf bytes.Buffer
			log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}
			// Set CreationTimestamp to recent time so timeout is not exceeded
			buildPipelineRun.CreationTimestamp = metav1.NewTime(time.Now())
			buildPipelineRun.Annotations = map[string]string{
				"appstudio.redhat.com/updateComponentOnSuccess": "false",
				"pipelinesascode.tekton.dev/on-target-branch":   "[main,master]",
				"build.appstudio.openshift.io/repo":             "https://github.com/devfile-samples/devfile-sample-go-basic?rev=c713067b0e65fb3de50d1f7c457eb51c2ab0dbb0",
				"foo":                                           "bar",
			}
			adapter = NewAdapterWithApplication(ctx, buildPipelineRun, hasComp, hasApp, log, loader.NewMockLoader(), k8sClient)

			Eventually(func() bool {
				result, err := adapter.EnsureSnapshotExistsApplication()
				return !result.CancelRequest && err != nil
			}, time.Second*10).Should(BeTrue())

			expectedLogEntry := "PipelineRun not yet signed by Chains, will requeue"
			Expect(buf.String()).Should(ContainSubstring(expectedLogEntry))
			unexpectedLogEntry := "Created new Snapshot"
			Expect(buf.String()).ShouldNot(ContainSubstring(unexpectedLogEntry))
			Expect(buildPipelineRun.Annotations).ShouldNot(HaveKey(helpers.CreateSnapshotAnnotationName))
		})

		It("ensure snapshot creation fails after exceeding chains signing timeout (application)", func() {
			var buf bytes.Buffer
			log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}
			// Set CompletionTime far enough in the past to exceed the timeout
			buildPipelineRun.Status.CompletionTime = &metav1.Time{Time: time.Now().Add(-helpers.ChainsSignedCheckTimeout - time.Minute)}
			buildPipelineRun.Annotations = map[string]string{
				"appstudio.redhat.com/updateComponentOnSuccess": "false",
				"pipelinesascode.tekton.dev/on-target-branch":   "[main,master]",
				"build.appstudio.openshift.io/repo":             "https://github.com/devfile-samples/devfile-sample-go-basic?rev=c713067b0e65fb3de50d1f7c457eb51c2ab0dbb0",
				"foo":                                           "bar",
			}
			adapter = NewAdapterWithApplication(ctx, buildPipelineRun, hasComp, hasApp, log, loader.NewMockLoader(), k8sClient)

			Eventually(func() bool {
				result, err := adapter.EnsureSnapshotExistsApplication()
				return !result.CancelRequest && err != nil
			}, time.Second*10).Should(BeTrue())

			expectedLogEntry := "Exceeded timeout waiting for Chains signing"
			Expect(buf.String()).Should(ContainSubstring(expectedLogEntry))
		})

		It("ensure error info is added to build pipelineRun annotation", func() {
			buildPipelineRun.Status = tektonv1.PipelineRunStatus{
				PipelineRunStatusFields: tektonv1.PipelineRunStatusFields{
					Results: []tektonv1.PipelineRunResult{
						{
							Name:  "IMAGE_DIGEST",
							Value: *tektonv1.NewStructuredValues(invalidDigest),
						},
						{
							Name:  "IMAGE_URL",
							Value: *tektonv1.NewStructuredValues(SampleImageWithoutDigest),
						},
						{
							Name:  "CHAINS-GIT_URL",
							Value: *tektonv1.NewStructuredValues(SampleRepoLink),
						},
						{
							Name:  "CHAINS-GIT_COMMIT",
							Value: *tektonv1.NewStructuredValues(SampleCommit),
						},
					},
				},
				Status: v1.Status{
					Conditions: v1.Conditions{
						apis.Condition{
							Reason: "Completed",
							Status: "True",
							Type:   apis.ConditionSucceeded,
						},
					},
				},
			}
			Expect(k8sClient.Status().Update(ctx, buildPipelineRun)).Should(Succeed())
			adapter = createAdapterApplication()
			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
				{
					ContextKey: loader.ApplicationContextKey,
					Resource:   hasApp,
				},
				{
					ContextKey: loader.ComponentContextKey,
					Resource:   hasComp,
				},
				{
					ContextKey: loader.SnapshotContextKey,
					Resource:   hasSnapshot,
				},
				{
					ContextKey: loader.GetPipelineRunContextKey,
					Resource:   buildPipelineRun,
				},
				{
					ContextKey: loader.ApplicationComponentsContextKey,
					Resource:   []applicationapiv1alpha1.Component{*hasComp},
				},
				{
					ContextKey: loader.AllSnapshotsForBuildPipelineRunApplicationContextKey,
					Resource:   []applicationapiv1alpha1.Snapshot{},
				},
			})
			_, err := adapter.prepareSnapshotForPipelineRun(adapter.pipelineRun, adapter.component, adapter.application)
			Expect(helpers.IsInvalidImageDigestError(err)).To(BeTrue())
			Eventually(func() bool {
				result, err := adapter.EnsureSnapshotExistsApplication()
				return result.CancelRequest && err == nil
			}, time.Second*10).Should(BeTrue())
			Expect(adapter.pipelineRun.GetAnnotations()[helpers.CreateSnapshotAnnotationName]).ToNot(BeNil())
			var info map[string]string
			err = json.Unmarshal([]byte(adapter.pipelineRun.GetAnnotations()[helpers.CreateSnapshotAnnotationName]), &info)
			Expect(err).NotTo(HaveOccurred())
			invalidDigestError := helpers.NewInvalidImageDigestError(hasComp.Name, SampleImageWithoutDigest+"@"+invalidDigest)
			Expect(info["status"]).To(Equal("failed"))
			Expect(info["message"]).Should(ContainSubstring(invalidDigestError.Error()))
		})
	})

	When("Snapshot already exists", func() {
		It("ensures snapshot creation is skipped when snapshot already exists", func() {
			var buf bytes.Buffer
			log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}

			// check the behavior when there are multiple Snapshots associated with the build pipelineRun
			adapter = NewAdapter(ctx, buildPipelineRun, hasComp.Name, &[]konfluxv1beta2.ComponentGroup{*hasCompGroup}, log, loader.NewMockLoader(), k8sClient)
			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
				{
					ContextKey: loader.ComponentGroupContextKey,
					Resource:   hasCompGroup,
				},
				{
					ContextKey: loader.NestedComponentGroupsContextKey,
					Resource:   []konfluxv1beta2.ComponentGroup{},
				},
				{
					ContextKey: loader.ComponentContextKey,
					Resource:   hasComp,
				},
				{
					ContextKey: loader.SnapshotContextKey,
					Resource:   hasSnapshot,
				},
				{
					ContextKey: loader.GetPipelineRunContextKey,
					Resource:   buildPipelineRun,
				},
				{
					ContextKey: loader.PipelineRunsContextKey,
					Resource:   []tektonv1.PipelineRun{*buildPipelineRun},
				},
				{
					ContextKey: loader.AllSnapshotsForBuildPipelineRunContextKey,
					Resource: map[string][]applicationapiv1alpha1.Snapshot{
						hasCompGroup.Name: []applicationapiv1alpha1.Snapshot{*hasSnapshot, *hasSnapshot},
					},
				},
			})

			Eventually(func() bool {
				result, err := adapter.EnsureSnapshotExists()
				return !result.CancelRequest && err == nil
			}, time.Second*10).Should(BeTrue())

			expectedLogEntry := "The build pipelineRun is already associated with more than one existing Snapshot"
			Expect(buf.String()).Should(ContainSubstring(expectedLogEntry))
			unexpectedLogEntry := "Created new Snapshot"
			Expect(buf.String()).ShouldNot(ContainSubstring(unexpectedLogEntry))

			// check the behavior when there is only one Snapshot associated with the build pipelineRun
			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
				{
					ContextKey: loader.ComponentGroupContextKey,
					Resource:   hasCompGroup,
				},
				{
					ContextKey: loader.NestedComponentGroupsContextKey,
					Resource:   []konfluxv1beta2.ComponentGroup{},
				},
				{
					ContextKey: loader.ComponentContextKey,
					Resource:   hasComp,
				},
				{
					ContextKey: loader.SnapshotContextKey,
					Resource:   hasSnapshot,
				},
				{
					ContextKey: loader.GetPipelineRunContextKey,
					Resource:   buildPipelineRun,
				},
				{
					ContextKey: loader.PipelineRunsContextKey,
					Resource:   []tektonv1.PipelineRun{*buildPipelineRun},
				},
				{
					ContextKey: loader.AllSnapshotsForBuildPipelineRunContextKey,
					Resource: map[string][]applicationapiv1alpha1.Snapshot{
						hasCompGroup.Name: []applicationapiv1alpha1.Snapshot{*hasSnapshot},
					},
				},
			})

			Eventually(func() bool {
				result, err := adapter.EnsureSnapshotExists()
				return !result.CancelRequest && err == nil
			}, time.Second*10).Should(BeTrue())

			expectedLogEntry = "There is an existing Snapshot associated with this build pipelineRun, but the pipelineRun is not yet annotated"
			Expect(buf.String()).Should(ContainSubstring(expectedLogEntry))
			expectedLogEntry = "Updated build pipelineRun"
			Expect(buf.String()).Should(ContainSubstring(expectedLogEntry))
			unexpectedLogEntry = "Created new Snapshot"
			Expect(buf.String()).ShouldNot(ContainSubstring(unexpectedLogEntry))

			// The previous call should have added the Snapshot annotation to the buildPipelineRun
			// now we test if that is detected correctly
			Eventually(func() bool {
				result, err := adapter.EnsureSnapshotExists()
				return !result.CancelRequest && err == nil
			}, time.Second*10).Should(BeTrue())

			expectedLogEntry = "The build pipelineRun is already associated with existing Snapshot via annotation"
			Expect(buf.String()).Should(ContainSubstring(expectedLogEntry))
			unexpectedLogEntry = "Created new Snapshot"
			Expect(buf.String()).ShouldNot(ContainSubstring(unexpectedLogEntry))
		})
	})

	When("Snapshot already exists [APPLICATION]", func() {
		It("ensures snapshot creation is skipped when snapshot already exists", func() {
			var buf bytes.Buffer
			log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}

			// check the behavior when there are multiple Snapshots associated with the build pipelineRun
			adapter = NewAdapterWithApplication(ctx, buildPipelineRun, hasComp, hasApp, log, loader.NewMockLoader(), k8sClient)
			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
				{
					ContextKey: loader.ApplicationContextKey,
					Resource:   hasApp,
				},
				{
					ContextKey: loader.ComponentContextKey,
					Resource:   hasComp,
				},
				{
					ContextKey: loader.SnapshotContextKey,
					Resource:   hasSnapshot,
				},
				{
					ContextKey: loader.GetPipelineRunContextKey,
					Resource:   buildPipelineRun,
				},
				{
					ContextKey: loader.PipelineRunsContextKey,
					Resource:   []tektonv1.PipelineRun{*buildPipelineRun},
				},
				{
					ContextKey: loader.AllSnapshotsForBuildPipelineRunApplicationContextKey,
					Resource:   []applicationapiv1alpha1.Snapshot{*hasSnapshot, *hasSnapshot},
				},
				{
					ContextKey: loader.ApplicationComponentsContextKey,
					Resource:   []applicationapiv1alpha1.Component{*hasComp},
				},
			})

			Eventually(func() bool {
				result, err := adapter.EnsureSnapshotExistsApplication()
				return !result.CancelRequest && err == nil
			}, time.Second*10).Should(BeTrue())

			expectedLogEntry := "The build pipelineRun is already associated with more than one existing Snapshot"
			Expect(buf.String()).Should(ContainSubstring(expectedLogEntry))
			unexpectedLogEntry := "Created new Snapshot"
			Expect(buf.String()).ShouldNot(ContainSubstring(unexpectedLogEntry))

			// check the behavior when there is only one Snapshot associated with the build pipelineRun
			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
				{
					ContextKey: loader.ApplicationContextKey,
					Resource:   hasApp,
				},
				{
					ContextKey: loader.ComponentContextKey,
					Resource:   hasComp,
				},
				{
					ContextKey: loader.SnapshotContextKey,
					Resource:   hasSnapshot,
				},
				{
					ContextKey: loader.GetPipelineRunContextKey,
					Resource:   buildPipelineRun,
				},
				{
					ContextKey: loader.PipelineRunsContextKey,
					Resource:   []tektonv1.PipelineRun{*buildPipelineRun},
				},
				{
					ContextKey: loader.AllSnapshotsForBuildPipelineRunApplicationContextKey,
					Resource:   []applicationapiv1alpha1.Snapshot{*hasSnapshot},
				},
				{
					ContextKey: loader.ApplicationComponentsContextKey,
					Resource:   []applicationapiv1alpha1.Component{*hasComp},
				},
			})

			Eventually(func() bool {
				result, err := adapter.EnsureSnapshotExistsApplication()
				return !result.CancelRequest && err == nil
			}, time.Second*10).Should(BeTrue())

			expectedLogEntry = "There is an existing Snapshot associated with this build pipelineRun, but the pipelineRun is not yet annotated"
			Expect(buf.String()).Should(ContainSubstring(expectedLogEntry))
			expectedLogEntry = "Updated build pipelineRun"
			Expect(buf.String()).Should(ContainSubstring(expectedLogEntry))
			unexpectedLogEntry = "Created new Snapshot"
			Expect(buf.String()).ShouldNot(ContainSubstring(unexpectedLogEntry))

			// The previous call should have added the Snapshot annotation to the buildPipelineRun
			// now we test if that is detected correctly
			Eventually(func() bool {
				result, err := adapter.EnsureSnapshotExistsApplication()
				return !result.CancelRequest && err == nil
			}, time.Second*10).Should(BeTrue())

			expectedLogEntry = "The build pipelineRun is already associated with existing Snapshot via annotation"
			Expect(buf.String()).Should(ContainSubstring(expectedLogEntry))
			unexpectedLogEntry = "Created new Snapshot"
			Expect(buf.String()).ShouldNot(ContainSubstring(unexpectedLogEntry))
		})
	})

	When("multiple succesfull build pipeline runs exists for the same component", func() {
		BeforeAll(func() {
			buildPipelineRun2 = &tektonv1.PipelineRun{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "pipelinerun-build-sample-2",
					Namespace: "default",
					Labels: map[string]string{
						"pipelines.appstudio.openshift.io/type": "build",
						"pipelines.openshift.io/used-by":        "build-cloud",
						"pipelines.openshift.io/runtime":        "nodejs",
						"pipelines.openshift.io/strategy":       "s2i",
						"appstudio.openshift.io/component":      "component-sample",
						"pipelinesascode.tekton.dev/event-type": "pull_request",
					},
					Annotations: map[string]string{
						"appstudio.redhat.com/updateComponentOnSuccess": "false",
						"pipelinesascode.tekton.dev/on-target-branch":   "[main,master]",
						"foo": "bar",
					},
				},
				Spec: tektonv1.PipelineRunSpec{
					PipelineRef: &tektonv1.PipelineRef{
						Name: "build-pipeline-pass",
						ResolverRef: tektonv1.ResolverRef{
							Resolver: "bundle",
							Params: tektonv1.Params{
								{Name: "bundle",
									Value: tektonv1.ParamValue{Type: "string", StringVal: "quay.io/redhat-appstudio/example-tekton-bundle:test"},
								},
								{Name: "name",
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
								StringVal: SampleImageWithoutDigest,
							},
						},
					},
				},
			}
			Expect(k8sClient.Create(ctx, buildPipelineRun2)).Should(Succeed())

			buildPipelineRun2.Status = tektonv1.PipelineRunStatus{
				PipelineRunStatusFields: tektonv1.PipelineRunStatusFields{
					Results: []tektonv1.PipelineRunResult{
						{
							Name:  "IMAGE_DIGEST",
							Value: *tektonv1.NewStructuredValues(SampleDigest),
						},
					},
				},
				Status: v1.Status{
					Conditions: v1.Conditions{
						apis.Condition{
							Reason: "Completed",
							Status: "True",
							Type:   apis.ConditionSucceeded,
						},
					},
				},
			}
			Expect(k8sClient.Status().Update(ctx, buildPipelineRun2)).Should(Succeed())
			Expect(helpers.HasPipelineRunSucceeded(buildPipelineRun2)).To(BeTrue())
		})

		AfterAll(func() {
			err := k8sClient.Delete(ctx, buildPipelineRun2)
			Expect(err == nil || k8serrors.IsNotFound(err)).To(BeTrue())
		})

		It("can detect if a PipelineRun has succeeded", func() {
			buildPipelineRun.Status.SetCondition(&apis.Condition{
				Type:   apis.ConditionSucceeded,
				Status: "False",
			})
			Expect(helpers.HasPipelineRunSucceeded(buildPipelineRun)).To(BeFalse())
			buildPipelineRun.Status.SetCondition(&apis.Condition{
				Type:   apis.ConditionSucceeded,
				Status: "True",
			})
			Expect(helpers.HasPipelineRunSucceeded(buildPipelineRun)).To(BeTrue())
			Expect(helpers.HasPipelineRunSucceeded(&tektonv1.TaskRun{})).To(BeFalse())
		})

		It("Can add an annotation to the build pipelinerun", func() {
			err := tekton.AnnotateBuildPipelineRun(adapter.context, buildPipelineRun, "test", "value", adapter.client)
			Expect(err).NotTo(HaveOccurred())
			Expect(buildPipelineRun.Annotations["test"]).To(Equal("value"))
		})

		It("can annotate the build pipelineRun with the Snapshot name", func() {
			adapter = NewAdapter(ctx, buildPipelineRun, hasComp.Name, &[]konfluxv1beta2.ComponentGroup{*hasCompGroup}, logger, loader.NewMockLoader(), k8sClient)
			err := adapter.annotateBuildPipelineRunWithSnapshot(hasSnapshot)
			Expect(err).ToNot(HaveOccurred())
			Expect(adapter.pipelineRun.Annotations[tektonconsts.SnapshotNamesLabel]).To(Equal(hasSnapshot.Name))
		})

		It("Can annotate the build pipelineRun with the CreateSnapshot annotate", func() {
			sampleErr := errors.New("this is a sample error")
			adapter = NewAdapter(ctx, buildPipelineRun, hasComp.Name, &[]konfluxv1beta2.ComponentGroup{*hasCompGroup}, logger, loader.NewMockLoader(), k8sClient)
			err := tekton.AnnotateBuildPipelineRunWithCreateSnapshotAnnotation(adapter.context, buildPipelineRun, adapter.client, sampleErr)
			Expect(err).NotTo(HaveOccurred())

			time.Sleep(3 * time.Second)
			// Get pipeline run from cluster
			newPipelineRun := new(tektonv1.PipelineRun)
			err = k8sClient.Get(ctx, types.NamespacedName{
				Namespace: buildPipelineRun.Namespace,
				Name:      buildPipelineRun.Name,
			}, newPipelineRun)
			Expect(err).NotTo(HaveOccurred())

			// Check that annotation from pipelineRun contains the JSON string we expect
			Expect(newPipelineRun.Annotations[helpers.CreateSnapshotAnnotationName]).NotTo(BeNil())
			var info map[string]string
			err = json.Unmarshal([]byte(newPipelineRun.Annotations[helpers.CreateSnapshotAnnotationName]), &info)
			Expect(err).NotTo(HaveOccurred())
			Expect(info["status"]).To(Equal("failed"))
			Expect(info["message"]).To(Equal("Failed to create snapshot. Error: " + sampleErr.Error()))

			// Check that an attempt to modify a pipelineRun that's being deleted doesn't do anything
			newPipelineRun.DeletionTimestamp = &metav1.Time{Time: time.Now()}
			newSampleErr := errors.New("this is a different sample error")
			err = tekton.AnnotateBuildPipelineRunWithCreateSnapshotAnnotation(adapter.context, newPipelineRun, adapter.client, newSampleErr)
			Expect(err).NotTo(HaveOccurred())
			Expect(info["status"]).To(Equal("failed"))
			Expect(info["message"]).To(Equal("Failed to create snapshot. Error: " + sampleErr.Error()))
		})
	})

	When("A new Build pipelineRun is created", func() {

		When("can add and remove finalizers from the pipelineRun", func() {
			BeforeEach(func() {
				adapter = NewAdapter(ctx, buildPipelineRun, hasComp.Name, &[]konfluxv1beta2.ComponentGroup{*hasCompGroup}, logger, loader.NewMockLoader(), k8sClient)
			})
			It("can add and remove finalizers from build pipelineRun", func() {
				// Mark build PLR as incomplete
				buildPipelineRun.Status.Conditions = nil
				Expect(k8sClient.Status().Update(ctx, buildPipelineRun)).Should(Succeed())

				// Ensure PLR does not have finalizer
				existingBuildPLR := new(tektonv1.PipelineRun)
				err := k8sClient.Get(ctx, types.NamespacedName{
					Namespace: buildPipelineRun.Namespace,
					Name:      buildPipelineRun.Name,
				}, existingBuildPLR)
				Expect(err).ToNot(HaveOccurred())
				Expect(existingBuildPLR.ObjectMeta.Finalizers).To(BeNil())

				// Add Finalizer to PLR
				result, err := adapter.EnsurePipelineIsFinalized()
				Expect(result.CancelRequest).To(BeFalse())
				Expect(err).ToNot(HaveOccurred())

				// Ensure PLR has finalizer
				Eventually(func() bool {
					// Refetch the PipelineRun from the cluster to get the updated finalizer
					existingBuildPLR := new(tektonv1.PipelineRun)
					err := k8sClient.Get(ctx, types.NamespacedName{
						Namespace: buildPipelineRun.Namespace,
						Name:      buildPipelineRun.Name,
					}, existingBuildPLR)
					if err != nil {
						return false
					}
					return slices.Contains(existingBuildPLR.ObjectMeta.Finalizers, helpers.IntegrationPipelineRunFinalizer)
				}, time.Second*10).Should(BeTrue())

				// Refetch the PipelineRun to get the latest ResourceVersion before updating status
				err = k8sClient.Get(ctx, types.NamespacedName{
					Namespace: buildPipelineRun.Namespace,
					Name:      buildPipelineRun.Name,
				}, buildPipelineRun)
				Expect(err).ToNot(HaveOccurred())

				// Update build PLR as completed
				buildPipelineRun.Status = tektonv1.PipelineRunStatus{
					PipelineRunStatusFields: tektonv1.PipelineRunStatusFields{
						ChildReferences: []tektonv1.ChildStatusReference{
							{
								Name:             successfulTaskRun.Name,
								PipelineTaskName: "task1",
							},
						},
						Results: []tektonv1.PipelineRunResult{
							{
								Name:  "CHAINS-GIT_URL",
								Value: *tektonv1.NewStructuredValues(SampleRepoLink),
							},
							{
								Name:  "IMAGE_URL",
								Value: *tektonv1.NewStructuredValues(SampleImageWithoutDigest),
							},
						},
					},
					Status: v1.Status{
						Conditions: v1.Conditions{
							apis.Condition{
								Reason: "Completed",
								Status: "True",
								Type:   apis.ConditionSucceeded,
							},
						},
					},
				}
				Expect(k8sClient.Status().Update(ctx, buildPipelineRun)).Should(Succeed())

				// Mock context to return empty snapshots list so the error path is taken
				adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
					{
						ContextKey: loader.AllSnapshotsForBuildPipelineRunContextKey,
						Resource: map[string][]applicationapiv1alpha1.Snapshot{
							hasCompGroup.Name: nil,
						},
					},
					{
						ContextKey: loader.NestedComponentGroupsContextKey,
						Resource:   []konfluxv1beta2.ComponentGroup{},
					},
				})

				Eventually(func() bool {
					result, err := adapter.EnsureSnapshotExists()
					return result.CancelRequest && err == nil
				}, time.Second*10).Should(BeTrue())
				// Ensure the PLR on the control plane does not have finalizer
				Eventually(func() bool {
					updatedBuildPLR := new(tektonv1.PipelineRun)
					err := k8sClient.Get(ctx, types.NamespacedName{
						Namespace: buildPipelineRun.Namespace,
						Name:      buildPipelineRun.Name,
					}, updatedBuildPLR)
					return err == nil && !controllerutil.ContainsFinalizer(updatedBuildPLR, helpers.IntegrationPipelineRunFinalizer)
				}, time.Second*20).Should(BeTrue())
			})

			It("does not remove finalizer if the PLR is being deleted", func() {
				// Mark build PLR as incomplete
				buildPipelineRun.Status.Conditions = nil
				Expect(k8sClient.Status().Update(ctx, buildPipelineRun)).Should(Succeed())

				// Mark build PLR as deleted
				deletionTime := metav1.Now()
				buildPipelineRun.SetDeletionTimestamp(&deletionTime)

				// Ensure PLR does not have finalizer
				existingBuildPLR := new(tektonv1.PipelineRun)
				err := k8sClient.Get(ctx, types.NamespacedName{
					Namespace: buildPipelineRun.Namespace,
					Name:      buildPipelineRun.Name,
				}, existingBuildPLR)
				Expect(err).ToNot(HaveOccurred())
				Expect(existingBuildPLR.ObjectMeta.Finalizers).To(BeNil())

				// Attempt to add Finalizer to PLR
				result, err := adapter.EnsurePipelineIsFinalized()
				Expect(result.CancelRequest).To(BeFalse())
				Expect(err).ToNot(HaveOccurred())

				// Ensure PLR does not have finalizer
				reconciledBuildPLR := new(tektonv1.PipelineRun)
				err = k8sClient.Get(ctx, types.NamespacedName{
					Namespace: buildPipelineRun.Namespace,
					Name:      buildPipelineRun.Name,
				}, reconciledBuildPLR)
				Expect(err).ToNot(HaveOccurred())
				Expect(reconciledBuildPLR.ObjectMeta.Finalizers).To(BeNil())

			})

			It("does not requeue if build pipelinerun does not exist", func() {
				var buf bytes.Buffer
				log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}
				adapter.logger = log
				// Mark build PLR as incomplete
				buildPipelineRun.Status.Conditions = nil
				Expect(k8sClient.Status().Update(ctx, buildPipelineRun)).Should(Succeed())

				// Ensure PLR does not have finalizer
				existingBuildPLR := new(tektonv1.PipelineRun)
				err := k8sClient.Get(ctx, types.NamespacedName{
					Namespace: buildPipelineRun.Namespace,
					Name:      buildPipelineRun.Name,
				}, existingBuildPLR)
				Expect(err).ToNot(HaveOccurred())
				Expect(existingBuildPLR.ObjectMeta.Finalizers).To(BeNil())

				// Change name of build pipelinrun
				duplicateBuildPLR := buildPipelineRun.DeepCopy()
				duplicateBuildPLR.Name = "nonexistent-pipelinerun"
				adapter.pipelineRun = duplicateBuildPLR

				// Attempt to add Finalizer to PLR
				result, err := adapter.EnsurePipelineIsFinalized()
				Expect(result.CancelRequest).To(BeFalse())
				Expect(err).ToNot(HaveOccurred())
				expectedLogEntry := "Build pipeline could not be found."
				Expect(buf.String()).Should(ContainSubstring(expectedLogEntry))

				// Ensure PLR does not have finalizer
				reconciledBuildPLR := new(tektonv1.PipelineRun)
				_ = k8sClient.Get(ctx, types.NamespacedName{
					Namespace: duplicateBuildPLR.Namespace,
					Name:      duplicateBuildPLR.Name,
				}, reconciledBuildPLR)
				Expect(reconciledBuildPLR.ObjectMeta.Finalizers).To(BeNil())

			})
		})

		// TODO: Remove after the application model is deprecated
		When("add pr group to the build pipelineRun annotations and labels [APPLICATION]", func() {
			BeforeEach(func() {
				adapter = NewAdapterWithApplication(ctx, buildPipelineRun, hasComp, hasApp, logger, loader.NewMockLoader(), k8sClient)
			})
			It("add pr group to the build pipelineRun annotations and labels", func() {
				existingBuildPLR := new(tektonv1.PipelineRun)
				Eventually(func() bool {
					err := k8sClient.Get(ctx, types.NamespacedName{
						Namespace: buildPipelineRun.Namespace,
						Name:      buildPipelineRun.Name,
					}, existingBuildPLR)
					return err == nil
				}, time.Second*10).Should(BeTrue())

				Expect(metadata.HasAnnotation(existingBuildPLR, gitops.PRGroupAnnotation)).To(BeFalse())
				Expect(metadata.HasLabel(existingBuildPLR, gitops.PRGroupHashLabel)).To(BeFalse())

				// Add label and annotation to PLR
				result, err := adapter.EnsurePRGroupAnnotated()
				Expect(err).NotTo(HaveOccurred())
				Expect(result.CancelRequest).To(BeFalse())
				Expect(result.RequeueRequest).To(BeFalse())

				Eventually(func() bool {
					_ = adapter.client.Get(adapter.context, types.NamespacedName{
						Namespace: buildPipelineRun.Namespace,
						Name:      buildPipelineRun.Name,
					}, existingBuildPLR)
					return metadata.HasAnnotation(existingBuildPLR, gitops.PRGroupAnnotation) && metadata.HasLabel(existingBuildPLR, gitops.PRGroupHashLabel)
				}, time.Second*10).Should(BeTrue())

				Expect(existingBuildPLR.Annotations).Should(HaveKeyWithValue(Equal(gitops.PRGroupAnnotation), Equal("sourceBranch")))
				Expect(existingBuildPLR.Labels[gitops.PRGroupHashLabel]).NotTo(BeNil())
			})
		})

		When("add pr group to the build pipelineRun annotations and labels", func() {
			BeforeEach(func() {
				componentGroups := []konfluxv1beta2.ComponentGroup{*hasCompGroup}
				adapter = NewAdapter(ctx, buildPipelineRun, hasComp.Name, &componentGroups, logger, loader.NewMockLoader(), k8sClient)
			})
			It("add pr group to the build pipelineRun annotations and labels", func() {
				existingBuildPLR := new(tektonv1.PipelineRun)
				Eventually(func() bool {
					err := k8sClient.Get(ctx, types.NamespacedName{
						Namespace: buildPipelineRun.Namespace,
						Name:      buildPipelineRun.Name,
					}, existingBuildPLR)
					return err == nil
				}, time.Second*10).Should(BeTrue())

				Expect(metadata.HasAnnotation(existingBuildPLR, gitops.PRGroupAnnotation)).To(BeFalse())
				Expect(metadata.HasLabel(existingBuildPLR, gitops.PRGroupHashLabel)).To(BeFalse())

				// Add label and annotation to PLR
				result, err := adapter.EnsurePRGroupAnnotated()
				Expect(err).NotTo(HaveOccurred())
				Expect(result.CancelRequest).To(BeFalse())
				Expect(result.RequeueRequest).To(BeFalse())

				Eventually(func() bool {
					_ = adapter.client.Get(adapter.context, types.NamespacedName{
						Namespace: buildPipelineRun.Namespace,
						Name:      buildPipelineRun.Name,
					}, existingBuildPLR)
					return metadata.HasAnnotation(existingBuildPLR, gitops.PRGroupAnnotation) && metadata.HasLabel(existingBuildPLR, gitops.PRGroupHashLabel)
				}, time.Second*10).Should(BeTrue())

				Expect(existingBuildPLR.Annotations).Should(HaveKeyWithValue(Equal(gitops.PRGroupAnnotation), Equal("sourceBranch")))
				Expect(existingBuildPLR.Labels[gitops.PRGroupHashLabel]).NotTo(BeNil())
			})
		})

		When("running pipeline with deletion timestamp is processed", func() {

			var runningDeletingBuildPipeline *tektonv1.PipelineRun

			BeforeEach(func() {
				runningDeletingBuildPipeline = &tektonv1.PipelineRun{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "pipelinerun-build-running-deleting",
						Namespace: "default",
						Labels: map[string]string{
							"pipelines.appstudio.openshift.io/type":    "build",
							"pipelines.openshift.io/used-by":           "build-cloud",
							"pipelines.openshift.io/runtime":           "nodejs",
							"pipelines.openshift.io/strategy":          "s2i",
							"appstudio.openshift.io/component":         "component-sample",
							"pipelinesascode.tekton.dev/event-type":    "pull_request",
							"build.appstudio.redhat.com/target_branch": "main",
						},
						Annotations: map[string]string{
							"appstudio.redhat.com/updateComponentOnSuccess": "false",
							"pipelinesascode.tekton.dev/on-target-branch":   "[main,master]",
							"build.appstudio.openshift.io/repo":             "https://github.com/devfile-samples/devfile-sample-go-basic?rev=c713067b0e65fb3de50d1f7c457eb51c2ab0dbb0",
							"foo":                                           "bar",
						},
					},
					Spec: tektonv1.PipelineRunSpec{
						PipelineRef: &tektonv1.PipelineRef{
							Name: "build-pipeline-pass",
							ResolverRef: tektonv1.ResolverRef{
								Resolver: "bundle",
								Params: tektonv1.Params{
									{Name: "bundle",
										Value: tektonv1.ParamValue{Type: "string", StringVal: "quay.io/redhat-appstudio/example-tekton-bundle:test"},
									},
									{Name: "name",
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
									StringVal: SampleImageWithoutDigest,
								},
							},
						},
					},
				}
				Expect(k8sClient.Create(ctx, runningDeletingBuildPipeline)).Should(Succeed())

				runningDeletingBuildPipeline.Status = tektonv1.PipelineRunStatus{
					PipelineRunStatusFields: tektonv1.PipelineRunStatusFields{
						Results: []tektonv1.PipelineRunResult{},
					},
					Status: v1.Status{
						Conditions: v1.Conditions{
							apis.Condition{
								Reason: "Running",
								Status: "Unknown",
								Type:   apis.ConditionSucceeded,
							},
						},
					},
				}
				Expect(k8sClient.Status().Update(ctx, runningDeletingBuildPipeline)).Should(Succeed())

				adapter = NewAdapter(ctx, runningDeletingBuildPipeline, hasComp.Name, &[]konfluxv1beta2.ComponentGroup{*hasCompGroup}, logger, loader.NewMockLoader(), k8sClient)
				adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
					{
						ContextKey: loader.GetPipelineRunContextKey,
						Resource:   runningDeletingBuildPipeline,
					},
				})
			})

			AfterEach(func() {
				err := k8sClient.Delete(ctx, runningDeletingBuildPipeline)
				Expect(err == nil || k8serrors.IsNotFound(err)).To(BeTrue())
			})
			// tekton is keeping deleted pipelines in running state, we have to remove finalizer in this case
			It("removes finalizer", func() {
				// Add Finalizer to PLR
				result, err := adapter.EnsurePipelineIsFinalized()
				Expect(result.CancelRequest).To(BeFalse())
				Expect(err).ToNot(HaveOccurred())
				// make sure the finelizer is there
				Expect(controllerutil.ContainsFinalizer(runningDeletingBuildPipeline, helpers.IntegrationPipelineRunFinalizer)).To(BeTrue())

				// deletionTimestamp must be set here, create client call in BeforeEach() removes it
				runningDeletingBuildPipeline.DeletionTimestamp = &metav1.Time{Time: time.Now()}
				Eventually(func() bool {
					result, err := adapter.EnsureSnapshotExists()
					return !result.CancelRequest && err == nil
				}, time.Second*10).Should(BeTrue())
				Expect(controllerutil.ContainsFinalizer(runningDeletingBuildPipeline, helpers.IntegrationPipelineRunFinalizer)).To(BeFalse())
			})

		})

		When("attempting to update a problematic build pipelineRun", func() {
			It("handles an already deleted build pipelineRun", func() {
				notFoundErr := new(k8serrors.StatusError)
				notFoundErr.ErrStatus = metav1.Status{
					Message: "Resource Not Found",
					Code:    404,
					Status:  "Failure",
					Reason:  metav1.StatusReasonNotFound,
				}

				var buf bytes.Buffer
				log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}
				buildPipelineRun.Annotations[tektonconsts.SnapshotNamesLabel] = hasSnapshot.Name
				adapter = NewAdapter(ctx, buildPipelineRun, hasComp.Name, &[]konfluxv1beta2.ComponentGroup{*hasCompGroup}, log, loader.NewMockLoader(), k8sClient)
				adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
					{
						ContextKey: loader.GetPipelineRunContextKey,
						Resource:   nil,
						Err:        notFoundErr,
					},
					{
						ContextKey: loader.NestedComponentGroupsContextKey,
						Resource:   []konfluxv1beta2.ComponentGroup{},
					},
				})

				Eventually(func() bool {
					result, err := adapter.EnsureSnapshotExists()
					return !result.RequeueRequest && err == nil
				}, time.Second*10).Should(BeTrue())

				expectedLogEntry := "The build pipelineRun is already associated with existing Snapshot via annotation"
				Expect(buf.String()).Should(ContainSubstring(expectedLogEntry))
				unexpectedLogEntry := "Created new Snapshot"
				Expect(buf.String()).ShouldNot(ContainSubstring(unexpectedLogEntry))
				unexpectedLogEntry = "Updated build pipelineRun"
				Expect(buf.String()).ShouldNot(ContainSubstring(unexpectedLogEntry))
				unexpectedLogEntry = "Removed Finalizer from the PipelineRun"
				Expect(buf.String()).ShouldNot(ContainSubstring(unexpectedLogEntry))
			})
			It("handles a build pipelineRun that has Snapshot annotation, but runs into conflicts updating status", func() {
				conflictErr := new(k8serrors.StatusError)
				conflictErr.ErrStatus = metav1.Status{
					Message: "Operation cannot be fulfilled",
					Code:    409,
					Status:  "Failure",
					Reason:  metav1.StatusReasonConflict,
				}

				var buf bytes.Buffer
				log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}
				buildPipelineRun.Annotations[tektonconsts.SnapshotNamesLabel] = hasSnapshot.Name
				adapter = NewAdapter(ctx, buildPipelineRun, hasComp.Name, &[]konfluxv1beta2.ComponentGroup{*hasCompGroup}, log, loader.NewMockLoader(), k8sClient)
				adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
					{
						ContextKey: loader.GetPipelineRunContextKey,
						Resource:   buildPipelineRun,
						Err:        conflictErr,
					},
					{
						ContextKey: loader.NestedComponentGroupsContextKey,
						Resource:   []konfluxv1beta2.ComponentGroup{},
					},
				})

				Eventually(func() bool {
					result, err := adapter.EnsureSnapshotExists()
					return result.RequeueRequest && err != nil
				}, time.Second*10).Should(BeTrue())

				expectedLogEntry := "The build pipelineRun is already associated with existing Snapshot via annotation"
				Expect(buf.String()).Should(ContainSubstring(expectedLogEntry))
				expectedLogEntry = "Operation cannot be fulfilled"
				Expect(buf.String()).Should(ContainSubstring(expectedLogEntry))

				unexpectedLogEntry := "Created new Snapshot"
				Expect(buf.String()).ShouldNot(ContainSubstring(unexpectedLogEntry))
				unexpectedLogEntry = "Updated build pipelineRun"
				Expect(buf.String()).ShouldNot(ContainSubstring(unexpectedLogEntry))
				unexpectedLogEntry = "Removed Finalizer from the PipelineRun"
				Expect(buf.String()).ShouldNot(ContainSubstring(unexpectedLogEntry))
			})
			It("handles a build pipelineRun without Snapshot annotation that runs into conflicts when trying to add it", func() {
				conflictErr := new(k8serrors.StatusError)
				conflictErr.ErrStatus = metav1.Status{
					Message: "Operation cannot be fulfilled",
					Code:    409,
					Status:  "Failure",
					Reason:  metav1.StatusReasonConflict,
				}

				var buf bytes.Buffer
				log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}
				adapter = NewAdapter(ctx, buildPipelineRun, hasComp.Name, &[]konfluxv1beta2.ComponentGroup{*hasCompGroup}, log, loader.NewMockLoader(), k8sClient)
				adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
					{
						ContextKey: loader.GetPipelineRunContextKey,
						Resource:   buildPipelineRun,
						Err:        conflictErr,
					},
					{
						ContextKey: loader.AllSnapshotsContextKey,
						Resource:   []applicationapiv1alpha1.Snapshot{*hasSnapshot},
					},
					{
						ContextKey: loader.NestedComponentGroupsContextKey,
						Resource:   []konfluxv1beta2.ComponentGroup{},
					},
				})

				Eventually(func() bool {
					result, err := adapter.EnsureSnapshotExists()
					return result.RequeueRequest && err != nil
				}, time.Second*10).Should(BeTrue())

				expectedLogEntry := "Operation cannot be fulfilled"
				Expect(buf.String()).Should(ContainSubstring(expectedLogEntry))

				unexpectedLogEntry := "The build pipelineRun is already associated with existing Snapshot via annotation"
				Expect(buf.String()).ShouldNot(ContainSubstring(unexpectedLogEntry))
				unexpectedLogEntry = "Created new Snapshot"
				Expect(buf.String()).ShouldNot(ContainSubstring(unexpectedLogEntry))
				unexpectedLogEntry = "Updated build pipelineRun"
				Expect(buf.String()).ShouldNot(ContainSubstring(unexpectedLogEntry))
				unexpectedLogEntry = "Removed Finalizer from the PipelineRun"
				Expect(buf.String()).ShouldNot(ContainSubstring(unexpectedLogEntry))
			})
		})

		When("There is a snapshot currently being tested for that build pipeline", func() {
			It("Can cancel the snapshot", func() {
				duplicateSnapshot := hasSnapshot.DeepCopy()
				duplicateSnapshot.Name = "duplicate-snapshot"
				buildPipelineRun.Status.SetCondition(&apis.Condition{
					Type:   apis.ConditionSucceeded,
					Status: "Unknown",
				})
				var buf bytes.Buffer
				log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}
				adapter = NewAdapter(ctx, buildPipelineRun, hasComp.Name, &[]konfluxv1beta2.ComponentGroup{*hasCompGroup}, log, loader.NewMockLoader(), k8sClient)
				adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
					{
						ContextKey: loader.AllPullSnapshotsForGivenPRContextKey,
						Resource:   []applicationapiv1alpha1.Snapshot{*duplicateSnapshot},
					},
				})

				result, err := adapter.EnsureSupercededSnapshotsCanceled()
				Expect(err).NotTo(HaveOccurred())
				Expect(result.CancelRequest).To(BeFalse())
				Expect(result.RequeueRequest).To(BeFalse())
				// Expect snapshot to have been canceled
				expectedLogEntry := "has been superseded by build PLR"
				Expect(buf.String()).Should(ContainSubstring(expectedLogEntry))
			})

			It("Marks superseded snapshot as canceled even when tests have finished", func() {
				// Snapshot that has already finished testing (superseded by a newer build for same PR)
				finishedSnapshot := hasSnapshot.DeepCopy()
				finishedSnapshot.Name = "superseded-finished-snapshot"
				finishedSnapshot.ResourceVersion = ""

				Expect(k8sClient.Create(ctx, finishedSnapshot)).Should(Succeed())
				defer func() {
					_ = k8sClient.Delete(ctx, finishedSnapshot)
				}()

				finishedSnapshot.Status.Conditions = []metav1.Condition{
					{
						Type:               gitops.AppStudioTestSucceededCondition,
						Status:             metav1.ConditionTrue,
						Reason:             gitops.AppStudioTestSucceededConditionSatisfied,
						LastTransitionTime: metav1.NewTime(time.Now()),
					},
				}
				Expect(gitops.HaveAppStudioTestsFinished(finishedSnapshot)).To(BeTrue())

				Expect(k8sClient.Status().Update(ctx, finishedSnapshot)).Should(Succeed())

				buildPipelineRun.Status.SetCondition(&apis.Condition{
					Type:   apis.ConditionSucceeded,
					Status: "Unknown",
				})
				var buf bytes.Buffer
				log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}
				adapter = NewAdapter(ctx, buildPipelineRun, hasComp.Name, &[]konfluxv1beta2.ComponentGroup{*hasCompGroup}, log, loader.NewMockLoader(), k8sClient)
				adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
					{
						ContextKey: loader.AllPullSnapshotsForGivenPRContextKey,
						Resource:   []applicationapiv1alpha1.Snapshot{*finishedSnapshot},
					},
				})

				result, err := adapter.EnsureSupercededSnapshotsCanceled()
				Expect(err).NotTo(HaveOccurred())
				Expect(result.CancelRequest).To(BeFalse())
				Expect(result.RequeueRequest).To(BeFalse())

				Eventually(func() bool {
					updatedSnapshot := &applicationapiv1alpha1.Snapshot{}
					err = k8sClient.Get(ctx, types.NamespacedName{
						Namespace: finishedSnapshot.Namespace,
						Name:      finishedSnapshot.Name,
					}, updatedSnapshot)
					return err == nil && gitops.IsSnapshotMarkedAsCanceled(updatedSnapshot)
				}, time.Second*20).Should(BeTrue())

				// We do not cancel pipeline runs for finished snapshots, so this log should not appear
				Expect(buf.String()).ShouldNot(ContainSubstring("has been superseded by build PLR"))
			})
		})
	})

	When("A new Build pipelineRun has started running", func() {
		BeforeEach(func() {
			// Remove the PR group creation Annotation from the group Snapshot
			delete(hasSnapshot.Annotations, gitops.PRGroupCreationAnnotation)
			Expect(k8sClient.Update(ctx, hasSnapshot)).Should(Succeed())
			// Update build PLR as running
			buildPipelineRun.Status = tektonv1.PipelineRunStatus{
				PipelineRunStatusFields: tektonv1.PipelineRunStatusFields{
					ChildReferences: []tektonv1.ChildStatusReference{
						{
							Name:             successfulTaskRun.Name,
							PipelineTaskName: "task1",
						},
					},
					Results: []tektonv1.PipelineRunResult{
						{
							Name:  "CHAINS-GIT_URL",
							Value: *tektonv1.NewStructuredValues(SampleRepoLink),
						},
						{
							Name:  "IMAGE_URL",
							Value: *tektonv1.NewStructuredValues(SampleImageWithoutDigest),
						},
					},
				},
				Status: v1.Status{
					Conditions: v1.Conditions{
						apis.Condition{
							Reason: "Running",
							Status: "Unknown",
							Type:   apis.ConditionSucceeded,
						},
					},
				},
			}
			Expect(k8sClient.Status().Update(ctx, buildPipelineRun)).Should(Succeed())

			// Add label and annotation to PLR
			err := metadata.AddLabels(buildPipelineRun, map[string]string{gitops.PRGroupHashLabel: "b4e3bd082b29abdca3442e1e04ddf88ce82fc01ae6f577dd879de813ff5aa4"})
			Expect(err).NotTo(HaveOccurred())
			err = metadata.AddAnnotations(buildPipelineRun, map[string]string{gitops.PRGroupAnnotation: "sourceBranch"})
			Expect(err).NotTo(HaveOccurred())
			Expect(k8sClient.Update(ctx, buildPipelineRun)).Should(Succeed())

			Eventually(func() bool {
				updatedBuildPLR := new(tektonv1.PipelineRun)
				_ = k8sClient.Get(ctx, types.NamespacedName{
					Namespace: buildPipelineRun.Namespace,
					Name:      buildPipelineRun.Name,
				}, updatedBuildPLR)
				return !helpers.HasPipelineRunFinished(buildPipelineRun) && metadata.HasAnnotation(buildPipelineRun, gitops.PRGroupAnnotation) &&
					metadata.HasLabel(buildPipelineRun, gitops.PRGroupHashLabel)
			}, time.Second*20).Should(BeTrue())
		})

		// TODO: Remove after application model is deprecated
		When("add pr group to the build pipelineRun annotations and labels [APPLICATION]", func() {
			BeforeEach(func() {
				// Mock an in-flight component build PLR that belongs to the same PR group
				otherComp := hasComp.DeepCopy()
				otherComp.Name = "other-component"

				buildPipelineRun2 = buildPipelineRun.DeepCopy()
				buildPipelineRun2.Name = "incoming-build-pipeline-run"
				buildPipelineRun2.Labels[tektonconsts.ComponentNameLabel] = otherComp.Name
				delete(buildPipelineRun2.Annotations, gitops.PRGroupAnnotation)
				delete(buildPipelineRun2.Labels, gitops.PRGroupHashLabel)
				buildPipelineRun2.ResourceVersion = ""

				Expect(k8sClient.Create(ctx, buildPipelineRun2)).Should(Succeed())

				buildPipelineRun2.Status = tektonv1.PipelineRunStatus{
					PipelineRunStatusFields: tektonv1.PipelineRunStatusFields{
						Results: []tektonv1.PipelineRunResult{},
					},
					Status: v1.Status{
						Conditions: v1.Conditions{
							apis.Condition{
								Reason: "Running",
								Status: "Unknown",
								Type:   apis.ConditionSucceeded,
							},
						},
					},
				}
				Expect(k8sClient.Status().Update(ctx, buildPipelineRun2)).Should(Succeed())

				// Set the timestamp in the future, so it's newer than the original buildPipelineRun
				buildPipelineRun2.CreationTimestamp = metav1.NewTime(time.Now().Add(time.Hour * 12))

				buf = bytes.Buffer{}
				log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}
				adapter = NewAdapterWithApplication(ctx, buildPipelineRun2, otherComp, hasApp, log, loader.NewMockLoader(), k8sClient)
				adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
					{
						ContextKey: loader.ApplicationComponentsContextKey,
						Resource:   []applicationapiv1alpha1.Component{*hasComp},
					},
					{
						ContextKey: loader.GetComponentSnapshotsKey,
						Resource:   []applicationapiv1alpha1.Snapshot{*hasSnapshot},
					},
					{
						ContextKey: loader.GetBuildPLRContextKey,
						Resource:   []tektonv1.PipelineRun{*buildPipelineRun, *buildPipelineRun2},
					},
				})
			})
			AfterEach(func() {
				Expect(k8sClient.Delete(ctx, buildPipelineRun2)).Should(Succeed())
			})
			It("notifies the latest Snapshots and in-flight builds in the PR group about the incoming new build pipelineRun", func() {
				result, err := adapter.EnsurePRGroupAnnotated()
				Expect(err).NotTo(HaveOccurred())
				Expect(result.CancelRequest).To(BeFalse())
				Expect(result.RequeueRequest).To(BeFalse())

				expectedLogEntry := "pr group info is updated to build pipelineRun metadata"
				Expect(buf.String()).Should(ContainSubstring(expectedLogEntry))
				expectedLogEntry = "notified all component snapshots and build pipelines in the pr group about the build pipeline status"
				Expect(buf.String()).Should(ContainSubstring(expectedLogEntry))
				expectedLogEntry = "build pipelineRun has had pr group info in metadata, no need to update"
				Expect(buf.String()).ShouldNot(ContainSubstring(expectedLogEntry))

				Eventually(func() bool {
					err := adapter.client.Get(adapter.context, types.NamespacedName{
						Namespace: hasSnapshot.Namespace,
						Name:      hasSnapshot.Name,
					}, hasSnapshot)
					return err == nil && metadata.HasAnnotation(hasSnapshot, gitops.PRGroupCreationAnnotation)
				}, time.Second*10).Should(BeTrue())

				Eventually(func() bool {
					err = adapter.client.Get(adapter.context, types.NamespacedName{
						Namespace: buildPipelineRun.Namespace,
						Name:      buildPipelineRun.Name,
					}, buildPipelineRun)
					return err == nil && metadata.HasAnnotation(buildPipelineRun, gitops.PRGroupCreationAnnotation)
				}, time.Second*10).Should(BeTrue())
			})
		})
		When("add pr group to the build pipelineRun annotations and labels", func() {
			BeforeEach(func() {
				// Mock an in-flight component build PLR that belongs to the same PR group
				otherComp := hasComp.DeepCopy()
				otherComp.Name = "other-component"

				buildPipelineRun2 = buildPipelineRun.DeepCopy()
				buildPipelineRun2.Name = "incoming-build-pipeline-run"
				buildPipelineRun2.Labels[tektonconsts.ComponentNameLabel] = otherComp.Name
				delete(buildPipelineRun2.Annotations, gitops.PRGroupAnnotation)
				delete(buildPipelineRun2.Labels, gitops.PRGroupHashLabel)
				buildPipelineRun2.ResourceVersion = ""

				Expect(k8sClient.Create(ctx, buildPipelineRun2)).Should(Succeed())

				buildPipelineRun2.Status = tektonv1.PipelineRunStatus{
					PipelineRunStatusFields: tektonv1.PipelineRunStatusFields{
						Results: []tektonv1.PipelineRunResult{},
					},
					Status: v1.Status{
						Conditions: v1.Conditions{
							apis.Condition{
								Reason: "Running",
								Status: "Unknown",
								Type:   apis.ConditionSucceeded,
							},
						},
					},
				}
				Expect(k8sClient.Status().Update(ctx, buildPipelineRun2)).Should(Succeed())

				// Set the timestamp in the future, so it's newer than the original buildPipelineRun
				buildPipelineRun2.CreationTimestamp = metav1.NewTime(time.Now().Add(time.Hour * 12))

				buf = bytes.Buffer{}
				log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}
				componentGroups := &[]konfluxv1beta2.ComponentGroup{*hasCompGroup}
				adapter = NewAdapter(ctx, buildPipelineRun2, otherComp.Name, componentGroups, log, loader.NewMockLoader(), k8sClient)
				adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
					{
						ContextKey: loader.GetComponentSnapshotsKey,
						Resource:   []applicationapiv1alpha1.Snapshot{*hasSnapshot},
					},
					{
						ContextKey: loader.GetBuildPLRContextKey,
						Resource:   []tektonv1.PipelineRun{*buildPipelineRun, *buildPipelineRun2},
					},
				})
			})
			AfterEach(func() {
				Expect(k8sClient.Delete(ctx, buildPipelineRun2)).Should(Succeed())
			})
			It("notifies the latest Snapshots and in-flight builds in the PR group about the incoming new build pipelineRun", func() {
				result, err := adapter.EnsurePRGroupAnnotated()
				Expect(err).NotTo(HaveOccurred())
				Expect(result.CancelRequest).To(BeFalse())
				Expect(result.RequeueRequest).To(BeFalse())

				expectedLogEntry := "pr group info is updated to build pipelineRun metadata"
				Expect(buf.String()).Should(ContainSubstring(expectedLogEntry))
				expectedLogEntry = "notified all component snapshots and build pipelines in the pr group about the build pipeline status"
				Expect(buf.String()).Should(ContainSubstring(expectedLogEntry))
				expectedLogEntry = "build pipelineRun has had pr group info in metadata, no need to update"
				Expect(buf.String()).ShouldNot(ContainSubstring(expectedLogEntry))

				Eventually(func() bool {
					err := adapter.client.Get(adapter.context, types.NamespacedName{
						Namespace: hasSnapshot.Namespace,
						Name:      hasSnapshot.Name,
					}, hasSnapshot)
					return err == nil && metadata.HasAnnotation(hasSnapshot, gitops.PRGroupCreationAnnotation)
				}, time.Second*10).Should(BeTrue())

				Eventually(func() bool {
					err = adapter.client.Get(adapter.context, types.NamespacedName{
						Namespace: buildPipelineRun.Namespace,
						Name:      buildPipelineRun.Name,
					}, buildPipelineRun)
					return err == nil && metadata.HasAnnotation(buildPipelineRun, gitops.PRGroupCreationAnnotation)
				}, time.Second*10).Should(BeTrue())
			})
		})
	})

	When("A Build pipelineRun has failed", func() {
		BeforeEach(func() {
			// Remove the PR group creation Annotation from the group Snapshot
			delete(hasSnapshot.Annotations, gitops.PRGroupCreationAnnotation)
			Expect(k8sClient.Update(ctx, hasSnapshot)).Should(Succeed())

			// Update build PLR as failed
			buildPipelineRun.Status = tektonv1.PipelineRunStatus{
				PipelineRunStatusFields: tektonv1.PipelineRunStatusFields{
					ChildReferences: []tektonv1.ChildStatusReference{
						{
							Name:             failedTaskRun.Name,
							PipelineTaskName: "task1",
						},
					},
					Results: []tektonv1.PipelineRunResult{
						{
							Name:  "CHAINS-GIT_URL",
							Value: *tektonv1.NewStructuredValues(SampleRepoLink),
						},
						{
							Name:  "IMAGE_URL",
							Value: *tektonv1.NewStructuredValues(SampleImageWithoutDigest),
						},
					},
				},
				Status: v1.Status{
					Conditions: v1.Conditions{
						apis.Condition{
							Reason: "Failed",
							Status: "False",
							Type:   apis.ConditionSucceeded,
						},
					},
				},
			}
			Expect(k8sClient.Status().Update(ctx, buildPipelineRun)).Should(Succeed())

			Eventually(func() bool {
				updatedBuildPLR := new(tektonv1.PipelineRun)
				_ = k8sClient.Get(ctx, types.NamespacedName{
					Namespace: buildPipelineRun.Namespace,
					Name:      buildPipelineRun.Name,
				}, updatedBuildPLR)
				return helpers.HasPipelineRunFinished(buildPipelineRun) && !helpers.HasPipelineRunSucceeded(buildPipelineRun)
			}, time.Second*20).Should(BeTrue())
		})

		// TODO: Remove after application model is deprecated
		When("add pr group to the build pipelineRun annotations and labels [APPLICATION]", func() {
			BeforeEach(func() {
				// Add label and annotation to PLR
				err := metadata.AddLabels(buildPipelineRun, map[string]string{gitops.PRGroupHashLabel: prGroupSha})
				Expect(err).NotTo(HaveOccurred())
				err = metadata.AddAnnotations(buildPipelineRun, map[string]string{gitops.PRGroupAnnotation: prGroup})
				Expect(err).NotTo(HaveOccurred())
				Expect(k8sClient.Update(ctx, buildPipelineRun)).Should(Succeed())

				Eventually(func() bool {
					_ = k8sClient.Get(ctx, types.NamespacedName{
						Namespace: buildPipelineRun.Namespace,
						Name:      buildPipelineRun.Name,
					}, buildPipelineRun)
					return metadata.HasAnnotation(buildPipelineRun, gitops.PRGroupAnnotation) && metadata.HasLabel(buildPipelineRun, gitops.PRGroupHashLabel)
				}, time.Second*10).Should(BeTrue())

				Expect(helpers.HasPipelineRunFinished(buildPipelineRun)).Should(BeTrue())
				Expect(helpers.HasPipelineRunSucceeded(buildPipelineRun)).Should(BeFalse())

				// Mock an in-flight component build PLR that belongs to the same PR group and component and is newer
				inFlightBuildPLR := buildPipelineRun.DeepCopy()
				inFlightBuildPLR.Name = "in-flight-build-plr"
				inFlightBuildPLR.CreationTimestamp = metav1.NewTime(time.Now().Add(time.Hour * 12))
				inFlightBuildPLR.Status = tektonv1.PipelineRunStatus{
					PipelineRunStatusFields: tektonv1.PipelineRunStatusFields{
						Results: []tektonv1.PipelineRunResult{},
					},
					Status: v1.Status{
						Conditions: v1.Conditions{
							apis.Condition{
								Reason: "Running",
								Status: "Unknown",
								Type:   apis.ConditionSucceeded,
							},
						},
					},
				}

				buf = bytes.Buffer{}
				log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}
				adapter = NewAdapterWithApplication(ctx, buildPipelineRun, hasComp, hasApp, log, loader.NewMockLoader(), k8sClient)
				adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
					{
						ContextKey: loader.ApplicationComponentsContextKey,
						Resource:   []applicationapiv1alpha1.Component{*hasComp},
					},
					{
						ContextKey: loader.GetComponentSnapshotsKey,
						Resource:   []applicationapiv1alpha1.Snapshot{*hasSnapshot},
					},
					{
						ContextKey: loader.GetBuildPLRContextKey,
						Resource:   []tektonv1.PipelineRun{*inFlightBuildPLR, *buildPipelineRun},
					},
				})
			})
			It("doesn't notify latest Snapshots and in-flight builds in the PR group about the build pipeline failure because it's not the latest build", func() {
				result, err := adapter.EnsurePRGroupAnnotated()
				Expect(err).NotTo(HaveOccurred())
				Expect(result.CancelRequest).To(BeFalse())
				Expect(result.RequeueRequest).To(BeFalse())

				expectedLogEntry := "not the latest pipelineRun, skipping notifying the group about the failure"
				Expect(buf.String()).Should(ContainSubstring(expectedLogEntry))
				expectedLogEntry = "notified all component snapshots and build pipelines in the pr group about the build pipeline status"
				Expect(buf.String()).ShouldNot(ContainSubstring(expectedLogEntry))

				Eventually(func() bool {
					err := adapter.client.Get(adapter.context, types.NamespacedName{
						Namespace: hasSnapshot.Namespace,
						Name:      hasSnapshot.Name,
					}, hasSnapshot)
					return err == nil && !metadata.HasAnnotation(hasSnapshot, gitops.PRGroupCreationAnnotation)
				}, time.Second*10).Should(BeTrue())

				Eventually(func() bool {
					err = adapter.client.Get(adapter.context, types.NamespacedName{
						Namespace: buildPipelineRun.Namespace,
						Name:      buildPipelineRun.Name,
					}, buildPipelineRun)
					return err == nil && !metadata.HasAnnotation(buildPipelineRun, gitops.PRGroupCreationAnnotation)
				}, time.Second*10).Should(BeTrue())
			})
		})
		When("add pr group to the build pipelineRun annotations and labels", func() {
			BeforeEach(func() {
				// Add label and annotation to PLR
				err := metadata.AddLabels(buildPipelineRun, map[string]string{gitops.PRGroupHashLabel: prGroupSha})
				Expect(err).NotTo(HaveOccurred())
				err = metadata.AddAnnotations(buildPipelineRun, map[string]string{gitops.PRGroupAnnotation: prGroup})
				Expect(err).NotTo(HaveOccurred())
				Expect(k8sClient.Update(ctx, buildPipelineRun)).Should(Succeed())

				Eventually(func() bool {
					_ = k8sClient.Get(ctx, types.NamespacedName{
						Namespace: buildPipelineRun.Namespace,
						Name:      buildPipelineRun.Name,
					}, buildPipelineRun)
					return metadata.HasAnnotation(buildPipelineRun, gitops.PRGroupAnnotation) && metadata.HasLabel(buildPipelineRun, gitops.PRGroupHashLabel)
				}, time.Second*10).Should(BeTrue())

				Expect(helpers.HasPipelineRunFinished(buildPipelineRun)).Should(BeTrue())
				Expect(helpers.HasPipelineRunSucceeded(buildPipelineRun)).Should(BeFalse())

				// Mock an in-flight component build PLR that belongs to the same PR group and component and is newer
				inFlightBuildPLR := buildPipelineRun.DeepCopy()
				inFlightBuildPLR.Name = "in-flight-build-plr"
				inFlightBuildPLR.CreationTimestamp = metav1.NewTime(time.Now().Add(time.Hour * 12))
				inFlightBuildPLR.Status = tektonv1.PipelineRunStatus{
					PipelineRunStatusFields: tektonv1.PipelineRunStatusFields{
						Results: []tektonv1.PipelineRunResult{},
					},
					Status: v1.Status{
						Conditions: v1.Conditions{
							apis.Condition{
								Reason: "Running",
								Status: "Unknown",
								Type:   apis.ConditionSucceeded,
							},
						},
					},
				}

				buf = bytes.Buffer{}
				log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}
				componentGroups := &[]konfluxv1beta2.ComponentGroup{*hasCompGroup}
				adapter = NewAdapter(ctx, buildPipelineRun, hasComp.Name, componentGroups, log, loader.NewMockLoader(), k8sClient)
				adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
					{
						ContextKey: loader.GetComponentSnapshotsKey,
						Resource:   []applicationapiv1alpha1.Snapshot{*hasSnapshot},
					},
					{
						ContextKey: loader.GetBuildPLRContextKey,
						Resource:   []tektonv1.PipelineRun{*inFlightBuildPLR, *buildPipelineRun},
					},
				})
			})
			It("doesn't notify latest Snapshots and in-flight builds in the PR group about the build pipeline failure because it's not the latest build", func() {
				result, err := adapter.EnsurePRGroupAnnotated()
				Expect(err).NotTo(HaveOccurred())
				Expect(result.CancelRequest).To(BeFalse())
				Expect(result.RequeueRequest).To(BeFalse())

				expectedLogEntry := "not the latest pipelineRun, skipping notifying the group about the failure"
				Expect(buf.String()).Should(ContainSubstring(expectedLogEntry))
				expectedLogEntry = "notified all component snapshots and build pipelines in the pr group about the build pipeline status"
				Expect(buf.String()).ShouldNot(ContainSubstring(expectedLogEntry))

				Eventually(func() bool {
					err := adapter.client.Get(adapter.context, types.NamespacedName{
						Namespace: hasSnapshot.Namespace,
						Name:      hasSnapshot.Name,
					}, hasSnapshot)
					return err == nil && !metadata.HasAnnotation(hasSnapshot, gitops.PRGroupCreationAnnotation)
				}, time.Second*10).Should(BeTrue())

				Eventually(func() bool {
					err = adapter.client.Get(adapter.context, types.NamespacedName{
						Namespace: buildPipelineRun.Namespace,
						Name:      buildPipelineRun.Name,
					}, buildPipelineRun)
					return err == nil && !metadata.HasAnnotation(buildPipelineRun, gitops.PRGroupCreationAnnotation)
				}, time.Second*10).Should(BeTrue())
			})
		})

		// TODO: Remove after the application model is deprecated
		When("add pr group to the build pipelineRun annotations and labels [APPLICATION]", func() {
			BeforeEach(func() {
				// Remove the PR group creation Annotation from the group Snapshot
				delete(hasSnapshot.Annotations, gitops.PRGroupCreationAnnotation)
				Expect(k8sClient.Update(ctx, hasSnapshot)).Should(Succeed())
				// Add label and annotation to PLR
				err := metadata.AddLabels(buildPipelineRun, map[string]string{gitops.PRGroupHashLabel: prGroupSha})
				Expect(err).NotTo(HaveOccurred())
				err = metadata.AddAnnotations(buildPipelineRun, map[string]string{gitops.PRGroupAnnotation: prGroup})
				Expect(err).NotTo(HaveOccurred())
				Expect(k8sClient.Update(ctx, buildPipelineRun)).Should(Succeed())

				Eventually(func() bool {
					_ = k8sClient.Get(ctx, types.NamespacedName{
						Namespace: buildPipelineRun.Namespace,
						Name:      buildPipelineRun.Name,
					}, buildPipelineRun)
					return metadata.HasAnnotation(buildPipelineRun, gitops.PRGroupAnnotation) && metadata.HasLabel(buildPipelineRun, gitops.PRGroupHashLabel)
				}, time.Second*10).Should(BeTrue())

				Expect(helpers.HasPipelineRunFinished(buildPipelineRun)).Should(BeTrue())
				Expect(helpers.HasPipelineRunSucceeded(buildPipelineRun)).Should(BeFalse())

				// Mock an in-flight component build PLR that belongs to the same PR group
				inFlightBuildPLR := buildPipelineRun.DeepCopy()
				inFlightBuildPLR.Labels[tektonconsts.ComponentNameLabel] = "other-component"
				inFlightBuildPLR.Status = tektonv1.PipelineRunStatus{
					PipelineRunStatusFields: tektonv1.PipelineRunStatusFields{
						Results: []tektonv1.PipelineRunResult{},
					},
					Status: v1.Status{
						Conditions: v1.Conditions{
							apis.Condition{
								Reason: "Running",
								Status: "Unknown",
								Type:   apis.ConditionSucceeded,
							},
						},
					},
				}

				adapter = NewAdapterWithApplication(ctx, buildPipelineRun, hasComp, hasApp, logger, loader.NewMockLoader(), k8sClient)
				adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
					{
						ContextKey: loader.ApplicationComponentsContextKey,
						Resource:   []applicationapiv1alpha1.Component{*hasComp},
					},
					{
						ContextKey: loader.GetComponentSnapshotsKey,
						Resource:   []applicationapiv1alpha1.Snapshot{*hasSnapshot},
					},
					{
						ContextKey: loader.GetBuildPLRContextKey,
						Resource:   []tektonv1.PipelineRun{*inFlightBuildPLR},
					},
				})
			})
			It("notifies all latest Snapshots and in-flight builds in the PR group about the build pipeline failure", func() {
				result, err := adapter.EnsurePRGroupAnnotated()
				Expect(err).NotTo(HaveOccurred())
				Expect(result.CancelRequest).To(BeFalse())
				Expect(result.RequeueRequest).To(BeFalse())

				Eventually(func() bool {
					err = adapter.client.Get(adapter.context, types.NamespacedName{
						Namespace: hasSnapshot.Namespace,
						Name:      hasSnapshot.Name,
					}, hasSnapshot)
					return err == nil && metadata.HasAnnotation(hasSnapshot, gitops.PRGroupCreationAnnotation)
				}, time.Second*10).Should(BeTrue())

				expectedBuildFailureMsg := fmt.Sprintf("build PLR %s failed for component %s so it can't be added to the group Snapshot for PR group %s", buildPipelineRun.Name, hasComp.Name, prGroup)
				Expect(hasSnapshot.Annotations[gitops.PRGroupCreationAnnotation]).Should(ContainSubstring(expectedBuildFailureMsg))

				Eventually(func() bool {
					err = adapter.client.Get(adapter.context, types.NamespacedName{
						Namespace: buildPipelineRun.Namespace,
						Name:      buildPipelineRun.Name,
					}, buildPipelineRun)
					return err == nil && metadata.HasAnnotation(buildPipelineRun, gitops.PRGroupCreationAnnotation)
				}, time.Second*10).Should(BeTrue())

				Expect(buildPipelineRun.Annotations[gitops.PRGroupCreationAnnotation]).Should(ContainSubstring(expectedBuildFailureMsg))
			})
		})
		When("add pr group to the build pipelineRun annotations and labels", func() {
			BeforeEach(func() {
				// Remove the PR group creation Annotation from the group Snapshot
				delete(hasSnapshot.Annotations, gitops.PRGroupCreationAnnotation)
				Expect(k8sClient.Update(ctx, hasSnapshot)).Should(Succeed())
				// Add label and annotation to PLR
				err := metadata.AddLabels(buildPipelineRun, map[string]string{gitops.PRGroupHashLabel: prGroupSha})
				Expect(err).NotTo(HaveOccurred())
				err = metadata.AddAnnotations(buildPipelineRun, map[string]string{gitops.PRGroupAnnotation: prGroup})
				Expect(err).NotTo(HaveOccurred())
				Expect(k8sClient.Update(ctx, buildPipelineRun)).Should(Succeed())

				Eventually(func() bool {
					_ = k8sClient.Get(ctx, types.NamespacedName{
						Namespace: buildPipelineRun.Namespace,
						Name:      buildPipelineRun.Name,
					}, buildPipelineRun)
					return metadata.HasAnnotation(buildPipelineRun, gitops.PRGroupAnnotation) && metadata.HasLabel(buildPipelineRun, gitops.PRGroupHashLabel)
				}, time.Second*10).Should(BeTrue())

				Expect(helpers.HasPipelineRunFinished(buildPipelineRun)).Should(BeTrue())
				Expect(helpers.HasPipelineRunSucceeded(buildPipelineRun)).Should(BeFalse())

				// Mock an in-flight component build PLR that belongs to the same PR group
				inFlightBuildPLR := buildPipelineRun.DeepCopy()
				inFlightBuildPLR.Labels[tektonconsts.ComponentNameLabel] = "another-component-sample"
				inFlightBuildPLR.Status = tektonv1.PipelineRunStatus{
					PipelineRunStatusFields: tektonv1.PipelineRunStatusFields{
						Results: []tektonv1.PipelineRunResult{},
					},
					Status: v1.Status{
						Conditions: v1.Conditions{
							apis.Condition{
								Reason: "Running",
								Status: "Unknown",
								Type:   apis.ConditionSucceeded,
							},
						},
					},
				}

				componentGroups := []konfluxv1beta2.ComponentGroup{*hasCompGroup}
				adapter = NewAdapter(ctx, buildPipelineRun, hasComp.Name, &componentGroups, logger, loader.NewMockLoader(), k8sClient)
				adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
					{
						ContextKey: loader.GetComponentSnapshotsKey,
						Resource:   []applicationapiv1alpha1.Snapshot{*hasSnapshot},
					},
					{
						ContextKey: loader.GetBuildPLRContextKey,
						Resource:   []tektonv1.PipelineRun{*inFlightBuildPLR},
					},
				})
			})
			It("notifies all latest Snapshots and in-flight builds in the PR group about the build pipeline failure", func() {
				result, err := adapter.EnsurePRGroupAnnotated()
				Expect(err).NotTo(HaveOccurred())
				Expect(result.CancelRequest).To(BeFalse())
				Expect(result.RequeueRequest).To(BeFalse())

				Eventually(func() bool {
					err = adapter.client.Get(adapter.context, types.NamespacedName{
						Namespace: hasSnapshot.Namespace,
						Name:      hasSnapshot.Name,
					}, hasSnapshot)
					return err == nil && metadata.HasAnnotation(hasSnapshot, gitops.PRGroupCreationAnnotation)
				}, time.Second*10).Should(BeTrue())

				expectedBuildFailureMsg := fmt.Sprintf("build PLR %s failed for component %s so it can't be added to the group Snapshot for PR group %s", buildPipelineRun.Name, hasComp.Name, prGroup)
				Expect(hasSnapshot.Annotations[gitops.PRGroupCreationAnnotation]).Should(ContainSubstring(expectedBuildFailureMsg))

				Eventually(func() bool {
					err = adapter.client.Get(adapter.context, types.NamespacedName{
						Namespace: buildPipelineRun.Namespace,
						Name:      buildPipelineRun.Name,
					}, buildPipelineRun)
					return err == nil && metadata.HasAnnotation(buildPipelineRun, gitops.PRGroupCreationAnnotation)
				}, time.Second*10).Should(BeTrue())

				Expect(buildPipelineRun.Annotations[gitops.PRGroupCreationAnnotation]).Should(ContainSubstring(expectedBuildFailureMsg))
			})
		})

	})

	// TODO: Remove after the application model is deprecated
	When("a build PLR is triggered or retriggered, succeeded or failed [APPLICATION]", func() {
		BeforeEach(func() {
			patch := client.MergeFrom(buildPipelineRun.DeepCopy())
			_ = metadata.SetAnnotation(&buildPipelineRun.ObjectMeta, gitops.PRGroupAnnotation, prGroup)
			_ = metadata.SetLabel(&buildPipelineRun.ObjectMeta, gitops.PRGroupHashLabel, prGroupSha)
			Expect(k8sClient.Patch(ctx, buildPipelineRun, patch)).Should(Succeed())
			ctrl := gomock.NewController(GinkgoT())
			mockReporter = status.NewMockReporterInterface(ctrl)
			mockStatus = status.NewMockStatusInterface(ctrl)
			mockReporter.EXPECT().GetReporterName().Return("mocked-reporter").AnyTimes()
			mockStatus.EXPECT().GetReporter(gomock.Any()).Return(mockReporter).AnyTimes()
			mockStatus.EXPECT().FindSnapshotWithOpenedPR(gomock.Any(), gomock.Any(), gomock.Any()).Return(hasSnapshot, 0, nil).AnyTimes()
			mockReporter.EXPECT().GetReporterName().AnyTimes()
			mockReporter.EXPECT().Initialize(gomock.Any(), gomock.Any()).AnyTimes()
			mockReporter.EXPECT().ReportStatus(gomock.Any(), gomock.Any()).AnyTimes()
		})
		It("does not retry status reporting when the component is not found", func() {
			componentGroups := []konfluxv1beta2.ComponentGroup{*hasCompGroup}
			adapter = NewAdapter(ctx, buildPipelineRun, hasComp.Name, &componentGroups, logger, loader.NewMockLoader(), k8sClient)
			adapter.status = mockStatus
			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
				{
					ContextKey: loader.GetComponentContextKey,
					Err:        k8serrors.NewNotFound(applicationapiv1alpha1.GroupVersion.WithResource("components").GroupResource(), hasComp.Name),
				},
			})

			integrationTestScenarios := []v1beta2.IntegrationTestScenario{*integrationTestScenario}
			recoverable, err := adapter.ReportIntegrationTestStatusAccordingToBuildPLR(
				buildPipelineRun,
				hasSnapshot,
				&integrationTestScenarios,
				intgteststat.IntegrationTestStatusInProgress,
				hasComp.Name)

			Expect(err).NotTo(HaveOccurred())
			Expect(recoverable).To(BeFalse())
		})
		It("ensure integration test is initialized from build PLR", func() {
			buildPipelineRun.Status = tektonv1.PipelineRunStatus{
				Status: v1.Status{
					Conditions: v1.Conditions{
						apis.Condition{
							Reason: "Running",
							Status: "Unknown",
							Type:   apis.ConditionSucceeded,
						},
					},
				},
			}
			Expect(k8sClient.Status().Update(ctx, buildPipelineRun)).Should(Succeed())

			buf = bytes.Buffer{}
			log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}
			adapter = NewAdapterWithApplication(ctx, buildPipelineRun, hasComp, hasApp, log, loader.NewMockLoader(), k8sClient)
			adapter.status = mockStatus
			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
				{
					ContextKey: loader.ApplicationContextKey,
					Resource:   hasApp,
				},
				{
					ContextKey: loader.AllIntegrationTestScenariosContextKey,
					Resource:   []v1beta2.IntegrationTestScenario{*integrationTestScenario},
				},
			})

			result, err := adapter.EnsureIntegrationTestReportedToGitProvider()
			Expect(!result.CancelRequest && err == nil).To(BeTrue())
			Expect(metadata.HasAnnotationWithValue(buildPipelineRun, helpers.SnapshotCreationReportAnnotation, intgteststat.BuildPLRInProgress.String())).To(BeTrue())

			result, err = adapter.EnsureIntegrationTestReportedToGitProvider()
			Expect(!result.CancelRequest && err == nil).To(BeTrue())
			expectedLogEntry := "integration test has been set correctly or is being processed, no need to set integration test status from build pipelinerun"
			Expect(buf.String()).Should(ContainSubstring(expectedLogEntry))
		})

		It("ensure integration test is set from build PLR when build PLR fails", func() {
			buildPipelineRun.Status = tektonv1.PipelineRunStatus{
				Status: v1.Status{
					Conditions: v1.Conditions{
						apis.Condition{
							Reason: "Failed",
							Status: "False",
							Type:   apis.ConditionSucceeded,
						},
					},
				},
			}
			Expect(k8sClient.Status().Update(ctx, buildPipelineRun)).Should(Succeed())

			buf = bytes.Buffer{}
			log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}
			adapter = NewAdapterWithApplication(ctx, buildPipelineRun, hasComp, hasApp, log, loader.NewMockLoader(), k8sClient)
			adapter.status = mockStatus
			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
				{
					ContextKey: loader.ApplicationContextKey,
					Resource:   hasApp,
				},
				{
					ContextKey: loader.AllIntegrationTestScenariosContextKey,
					Resource:   []v1beta2.IntegrationTestScenario{*integrationTestScenario},
				},
			})

			result, err := adapter.EnsureIntegrationTestReportedToGitProvider()
			Expect(!result.CancelRequest && err == nil).To(BeTrue())
			Expect(metadata.HasAnnotationWithValue(buildPipelineRun, helpers.SnapshotCreationReportAnnotation, intgteststat.BuildPLRFailed.String())).To(BeTrue())

			result, err = adapter.EnsureIntegrationTestReportedToGitProvider()
			Expect(!result.CancelRequest && err == nil).To(BeTrue())
			expectedLogEntry := "integration test has been set correctly or is being processed, no need to set integration test status from build pipelinerun"
			Expect(buf.String()).Should(ContainSubstring(expectedLogEntry))
		})

		It("ensure integration test is set from build PLR when build PLR succeeded but snapshot is not created", func() {
			Expect(metadata.SetAnnotation(buildPipelineRun, helpers.CreateSnapshotAnnotationName, "failed to create snapshot due to error")).ShouldNot(HaveOccurred())
			buf = bytes.Buffer{}
			log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}
			adapter = NewAdapterWithApplication(ctx, buildPipelineRun, hasComp, hasApp, log, loader.NewMockLoader(), k8sClient)
			adapter.status = mockStatus
			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
				{
					ContextKey: loader.ApplicationContextKey,
					Resource:   hasApp,
				},
				{
					ContextKey: loader.AllIntegrationTestScenariosContextKey,
					Resource:   []v1beta2.IntegrationTestScenario{*integrationTestScenario},
				},
			})

			result, err := adapter.EnsureIntegrationTestReportedToGitProvider()
			Expect(!result.CancelRequest && err == nil).To(BeTrue())
			Expect(metadata.HasAnnotationWithValue(buildPipelineRun, helpers.SnapshotCreationReportAnnotation, intgteststat.SnapshotCreationFailed.String())).To(BeTrue())

			result, err = adapter.EnsureIntegrationTestReportedToGitProvider()
			Expect(!result.CancelRequest && err == nil).To(BeTrue())
			expectedLogEntry := "integration test has been set correctly or is being processed, no need to set integration test status from build pipelinerun"
			Expect(buf.String()).Should(ContainSubstring(expectedLogEntry))
		})

		It("add annotation to snapshot when no git provider is found", func() {
			// Create a snapshot WITHOUT git provider info but WITH proper component labels
			snapshotWithoutGitProvider := &applicationapiv1alpha1.Snapshot{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-snapshot-no-git",
					Namespace: "test-namespace",
					Labels: map[string]string{
						gitops.SnapshotTypeLabel:      gitops.SnapshotComponentType,
						gitops.SnapshotComponentLabel: "test-component",
					},
					Annotations: map[string]string{
						"test.appstudio.openshift.io/status": "[{\"scenario\":\"scenario1\",\"status\":\"InProgress\",\"startTime\":\"2023-07-26T16:57:49+02:00\",\"lastUpdateTime\":\"2023-08-26T17:57:50+02:00\",\"details\":\"Test in progress\"}]",
					},
					// NO git provider labels!
				},
			}

			// Create a buffer for logging
			var buf bytes.Buffer
			log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}

			// Set up mocks
			ctrl := gomock.NewController(GinkgoT())
			mockReporter = status.NewMockReporterInterface(ctrl)
			mockStatus := status.NewMockStatusInterface(ctrl)

			// Mock GetReporter to return nil (no git provider found)
			mockStatus.EXPECT().GetReporter(gomock.Any()).Return(nil)

			// Create adapter
			adapter = NewAdapterWithApplication(ctx, buildPipelineRun, hasComp, hasApp, log, loader.NewMockLoader(), k8sClient)
			adapter.status = mockStatus

			// Create the required test data
			integrationTestScenarios := []v1beta2.IntegrationTestScenario{*integrationTestScenario}
			testStatus := intgteststat.IntegrationTestStatusInProgress
			componentName := "test-component"

			// Call the method
			statusCode, err := adapter.ReportIntegrationTestStatusAccordingToBuildPLR(
				buildPipelineRun,
				snapshotWithoutGitProvider,
				&integrationTestScenarios,
				testStatus,
				componentName)

			// Check results
			Expect(err).ToNot(HaveOccurred())
			Expect(statusCode).To(BeTrue())
			Expect(snapshotWithoutGitProvider.Annotations).To(HaveKey(gitops.GitReportingFailureAnnotation))

			// Check that the error was logged
			Expect(buf.String()).Should(ContainSubstring("Failed to get git reporter for snapshot - missing required labels/annotations"))
		})

		It("Ensure group context integration test can be initialized", func() {
			var buf bytes.Buffer
			log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}
			buildPipelineRun = &tektonv1.PipelineRun{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "pipelinerun-build-sample",
					Namespace: "default",
					Labels: map[string]string{
						"pipelines.appstudio.openshift.io/type":    "build",
						"pipelines.openshift.io/used-by":           "build-cloud",
						"pipelines.openshift.io/runtime":           "nodejs",
						"pipelines.openshift.io/strategy":          "s2i",
						"appstudio.openshift.io/component":         "component-sample",
						"build.appstudio.redhat.com/target_branch": "main",
						"pipelinesascode.tekton.dev/event-type":    "pull_request",
						"pipelinesascode.tekton.dev/pull-request":  "1",
						"pipelinesascode.tekton.dev/git-provider":  "github",
						customLabel:             "custom-label",
						gitops.PRGroupHashLabel: prGroupSha,
					},
					Annotations: map[string]string{
						"appstudio.redhat.com/updateComponentOnSuccess": "false",
						"pipelinesascode.tekton.dev/on-target-branch":   "[main,master]",
						"build.appstudio.openshift.io/repo":             "https://github.com/devfile-samples/devfile-sample-go-basic?rev=c713067b0e65fb3de50d1f7c457eb51c2ab0dbb0",
						"chains.tekton.dev/signed":                      "true",
						"pipelinesascode.tekton.dev/source-branch":      "sourceBranch",
						"pipelinesascode.tekton.dev/url-org":            "redhat",
						"pipelinesascode.tekton.dev/git-provider":       "github",
						gitops.PRGroupAnnotation:                        prGroup,
					},
					CreationTimestamp: metav1.NewTime(time.Now().Add(time.Hour * 1)),
				},
				Spec: tektonv1.PipelineRunSpec{},
			}

			buildPipelineRun2 = &tektonv1.PipelineRun{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "pipelinerun-build-sample-2",
					Namespace: "default",
					Labels: map[string]string{
						"pipelines.appstudio.openshift.io/type":   "build",
						"pipelines.openshift.io/used-by":          "build-cloud",
						"pipelines.openshift.io/runtime":          "nodejs",
						"pipelines.openshift.io/strategy":         "s2i",
						"appstudio.openshift.io/component":        "component-sample",
						"pipelinesascode.tekton.dev/event-type":   "pull_request",
						"pipelinesascode.tekton.dev/git-provider": "github",
						gitops.PRGroupHashLabel:                   prGroupSha,
					},
					Annotations: map[string]string{
						"appstudio.redhat.com/updateComponentOnSuccess": "false",
						"pipelinesascode.tekton.dev/on-target-branch":   "[main,master]",
						gitops.PRGroupAnnotation:                        prGroup,
						"pipelinesascode.tekton.dev/git-provider":       "github",
					},
					CreationTimestamp: metav1.NewTime(time.Now()),
				},
				Spec: tektonv1.PipelineRunSpec{},
			}

			//mockStatus.EXPECT().IsPRMRInSnapshotOpened(gomock.Any(), hasComSnapshot2).Return(true, nil)
			mockStatus.EXPECT().IsPRMRInSnapshotOpened(gomock.Any(), gomock.Any()).Return(true, 0, nil).AnyTimes()

			adapter = NewAdapterWithApplication(ctx, buildPipelineRun, hasComp, hasApp, log, loader.NewMockLoader(), k8sClient)

			sampleTuple1 := loader.Tuple{ComponentName: hasComp.Name, ComponentVersion: ""}
			sampleTuple2 := loader.Tuple{ComponentName: hasComp2.Name, ComponentVersion: ""}
			adapter.status = mockStatus
			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
				{
					ContextKey: loader.ApplicationContextKey,
					Resource:   hasApp,
				},
				{
					ContextKey: loader.GetPRSnapshotsKey,
					Resource:   []applicationapiv1alpha1.Snapshot{*hasSnapshot, *hasComSnapshot2},
				},
				{
					ContextKey: loader.GetComponentSnapshotsKey,
					Resource:   []applicationapiv1alpha1.Snapshot{*hasSnapshot, *hasComSnapshot2},
				},
				{
					ContextKey: loader.GetBuildPLRContextKey,
					Resource:   []tektonv1.PipelineRun{*buildPipelineRun, *buildPipelineRun2},
				},
				{
					ContextKey: loader.ApplicationComponentsContextKey,
					Resource:   []applicationapiv1alpha1.Component{*hasComp, *hasComp2},
				},
				{
					ContextKey: loader.GetComponentsFromSnapshotForPRGroupKey,
					Resource:   []loader.Tuple{sampleTuple1, sampleTuple2},
				},
				{
					ContextKey: loader.AllIntegrationTestScenariosContextKey,
					Resource:   []v1beta2.IntegrationTestScenario{*integrationTestScenario, *groupIntegrationTestScenario},
				},
			})

			result, err := adapter.EnsureIntegrationTestReportedToGitProvider()
			expectedLogEntry := "Opened PR/MR in snapshot is found"
			Expect(buf.String()).Should(ContainSubstring(expectedLogEntry))
			expectedLogEntry = "group snapshot is expected to be created for build pipelinerun"
			Expect(buf.String()).Should(ContainSubstring(expectedLogEntry))
			expectedLogEntry = "there is more than 1 component with open pr or mr found, so group snapshot is expected for application-sample: [component-sample another-component-sample]"
			Expect(buf.String()).Should(ContainSubstring(expectedLogEntry))
			Expect(result.CancelRequest).To(BeFalse())
			Expect(result.RequeueRequest).To(BeFalse())
			Expect(err).NotTo(HaveOccurred())
		})

		It("should report group integration test when always-create-group-snapshots is set on Application", func() {
			buildPipelineRun.Status = tektonv1.PipelineRunStatus{
				Status: v1.Status{
					Conditions: v1.Conditions{
						apis.Condition{
							Reason: "Running",
							Status: "Unknown",
							Type:   apis.ConditionSucceeded,
						},
					},
				},
			}
			Expect(k8sClient.Status().Update(ctx, buildPipelineRun)).Should(Succeed())

			var buf bytes.Buffer
			log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}

			appWithAnnotation := hasApp.DeepCopy()
			if appWithAnnotation.Annotations == nil {
				appWithAnnotation.Annotations = map[string]string{}
			}
			appWithAnnotation.Annotations[helpers.AlwaysCreateGroupSnapshotAnnotationName] = "true"

			adapter = NewAdapterWithApplication(ctx, buildPipelineRun, hasComp, appWithAnnotation, log, loader.NewMockLoader(), k8sClient)
			adapter.status = mockStatus
			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
				{
					ContextKey: loader.ApplicationContextKey,
					Resource:   appWithAnnotation,
				},
				{
					ContextKey: loader.AllIntegrationTestScenariosContextKey,
					Resource:   []v1beta2.IntegrationTestScenario{*integrationTestScenario, *groupIntegrationTestScenario},
				},
			})

			result, err := adapter.EnsureIntegrationTestReportedToGitProvider()
			Expect(result.CancelRequest).To(BeFalse())
			Expect(result.RequeueRequest).To(BeFalse())
			Expect(err).NotTo(HaveOccurred())
			Expect(buf.String()).Should(ContainSubstring("group snapshot is expected to be created for build pipelinerun"))
			Expect(buf.String()).ShouldNot(ContainSubstring("less than 2, skipping group snapshot status report"))
		})
	})

	When("a build PLR is triggered or retriggered, succeeded or failed", func() {
		BeforeEach(func() {
			patch := client.MergeFrom(buildPipelineRun.DeepCopy())
			_ = metadata.SetAnnotation(&buildPipelineRun.ObjectMeta, gitops.PRGroupAnnotation, prGroup)
			_ = metadata.SetLabel(&buildPipelineRun.ObjectMeta, gitops.PRGroupHashLabel, prGroupSha)
			Expect(k8sClient.Patch(ctx, buildPipelineRun, patch)).Should(Succeed())
			ctrl := gomock.NewController(GinkgoT())
			mockReporter = status.NewMockReporterInterface(ctrl)
			mockStatus = status.NewMockStatusInterface(ctrl)
			mockReporter.EXPECT().GetReporterName().Return("mocked-reporter").AnyTimes()
			mockStatus.EXPECT().GetReporter(gomock.Any()).Return(mockReporter).AnyTimes()
			mockStatus.EXPECT().FindSnapshotWithOpenedPR(gomock.Any(), gomock.Any(), gomock.Any()).Return(hasSnapshot, 0, nil).AnyTimes()
			mockReporter.EXPECT().GetReporterName().AnyTimes()
			mockReporter.EXPECT().Initialize(gomock.Any(), gomock.Any()).AnyTimes()
			mockReporter.EXPECT().ReportStatus(gomock.Any(), gomock.Any()).AnyTimes()
		})
		It("ensure integration test is initialized from build PLR", func() {
			buildPipelineRun.Status = tektonv1.PipelineRunStatus{
				Status: v1.Status{
					Conditions: v1.Conditions{
						apis.Condition{
							Reason: "Running",
							Status: "Unknown",
							Type:   apis.ConditionSucceeded,
						},
					},
				},
			}
			Expect(k8sClient.Status().Update(ctx, buildPipelineRun)).Should(Succeed())

			buf = bytes.Buffer{}
			log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}
			componentGroups := []konfluxv1beta2.ComponentGroup{*hasCompGroup}
			adapter = NewAdapter(ctx, buildPipelineRun, hasComp.Name, &componentGroups, log, loader.NewMockLoader(), k8sClient)
			adapter.status = mockStatus
			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
				{
					ContextKey: loader.ComponentGroupsContextKey,
					Resource:   hasCompGroup,
				},
				{
					ContextKey: loader.AllIntegrationTestScenariosForComponentGroupsContextKey,
					Resource:   []v1beta2.IntegrationTestScenario{*integrationTestScenario},
				},
				{
					ContextKey: loader.AllIntegrationTestScenariosForComponentGroupContextKey,
					Resource:   []v1beta2.IntegrationTestScenario{*integrationTestScenario},
				},
			})

			result, err := adapter.EnsureIntegrationTestReportedToGitProvider()
			Expect(!result.CancelRequest && err == nil).To(BeTrue())
			Expect(metadata.HasAnnotationWithValue(buildPipelineRun, helpers.SnapshotCreationReportAnnotation, intgteststat.BuildPLRInProgress.String())).To(BeTrue())

			result, err = adapter.EnsureIntegrationTestReportedToGitProvider()
			Expect(!result.CancelRequest && err == nil).To(BeTrue())
			expectedLogEntry := "integration test has been set correctly or is being processed, no need to set integration test status from build pipelinerun"
			Expect(buf.String()).Should(ContainSubstring(expectedLogEntry))
		})

		It("ensure integration test is set from build PLR when build PLR fails", func() {
			buildPipelineRun.Status = tektonv1.PipelineRunStatus{
				Status: v1.Status{
					Conditions: v1.Conditions{
						apis.Condition{
							Reason: "Failed",
							Status: "False",
							Type:   apis.ConditionSucceeded,
						},
					},
				},
			}
			Expect(k8sClient.Status().Update(ctx, buildPipelineRun)).Should(Succeed())

			buf = bytes.Buffer{}
			log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}
			componentGroups := []konfluxv1beta2.ComponentGroup{*hasCompGroup}
			adapter = NewAdapter(ctx, buildPipelineRun, hasComp.Name, &componentGroups, log, loader.NewMockLoader(), k8sClient)
			adapter.status = mockStatus
			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
				{
					ContextKey: loader.ComponentGroupsContextKey,
					Resource:   hasCompGroup,
				},
				{
					ContextKey: loader.AllIntegrationTestScenariosForComponentGroupsContextKey,
					Resource:   []v1beta2.IntegrationTestScenario{*integrationTestScenario},
				},
				{
					ContextKey: loader.AllIntegrationTestScenariosForComponentGroupContextKey,
					Resource:   []v1beta2.IntegrationTestScenario{*integrationTestScenario},
				},
			})

			result, err := adapter.EnsureIntegrationTestReportedToGitProvider()
			Expect(!result.CancelRequest && err == nil).To(BeTrue())
			Expect(metadata.HasAnnotationWithValue(buildPipelineRun, helpers.SnapshotCreationReportAnnotation, intgteststat.BuildPLRFailed.String())).To(BeTrue())

			result, err = adapter.EnsureIntegrationTestReportedToGitProvider()
			Expect(!result.CancelRequest && err == nil).To(BeTrue())
			expectedLogEntry := "integration test has been set correctly or is being processed, no need to set integration test status from build pipelinerun"
			Expect(buf.String()).Should(ContainSubstring(expectedLogEntry))
		})

		It("ensure integration test is set from build PLR when build PLR succeeded but snapshot is not created", func() {
			Expect(metadata.SetAnnotation(buildPipelineRun, helpers.CreateSnapshotAnnotationName, "failed to create snapshot due to error")).ShouldNot(HaveOccurred())
			buf = bytes.Buffer{}
			log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}
			componentGroups := []konfluxv1beta2.ComponentGroup{*hasCompGroup}
			adapter = NewAdapter(ctx, buildPipelineRun, hasComp.Name, &componentGroups, log, loader.NewMockLoader(), k8sClient)
			adapter.status = mockStatus
			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
				{
					ContextKey: loader.ComponentGroupsContextKey,
					Resource:   hasCompGroup,
				},
				{
					ContextKey: loader.AllIntegrationTestScenariosForComponentGroupsContextKey,
					Resource:   []v1beta2.IntegrationTestScenario{*integrationTestScenario},
				},
				{
					ContextKey: loader.AllIntegrationTestScenariosForComponentGroupContextKey,
					Resource:   []v1beta2.IntegrationTestScenario{*integrationTestScenario},
				},
			})

			result, err := adapter.EnsureIntegrationTestReportedToGitProvider()
			Expect(!result.CancelRequest && err == nil).To(BeTrue())
			Expect(metadata.HasAnnotationWithValue(buildPipelineRun, helpers.SnapshotCreationReportAnnotation, intgteststat.SnapshotCreationFailed.String())).To(BeTrue())

			result, err = adapter.EnsureIntegrationTestReportedToGitProvider()
			Expect(!result.CancelRequest && err == nil).To(BeTrue())
			expectedLogEntry := "integration test has been set correctly or is being processed, no need to set integration test status from build pipelinerun"
			Expect(buf.String()).Should(ContainSubstring(expectedLogEntry))
		})

		It("add annotation to snapshot when no git provider is found", func() {
			// Create a snapshot WITHOUT git provider info but WITH proper component labels
			snapshotWithoutGitProvider := &applicationapiv1alpha1.Snapshot{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-snapshot-no-git",
					Namespace: "test-namespace",
					Labels: map[string]string{
						gitops.SnapshotTypeLabel:      gitops.SnapshotComponentType,
						gitops.SnapshotComponentLabel: "test-component",
					},
					Annotations: map[string]string{
						"test.appstudio.openshift.io/status": "[{\"scenario\":\"scenario1\",\"status\":\"InProgress\",\"startTime\":\"2023-07-26T16:57:49+02:00\",\"lastUpdateTime\":\"2023-08-26T17:57:50+02:00\",\"details\":\"Test in progress\"}]",
					},
					// NO git provider labels!
				},
			}

			// Create a buffer for logging
			var buf bytes.Buffer
			log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}

			// Set up mocks
			ctrl := gomock.NewController(GinkgoT())
			mockReporter = status.NewMockReporterInterface(ctrl)
			mockStatus := status.NewMockStatusInterface(ctrl)

			// Mock GetReporter to return nil (no git provider found)
			mockStatus.EXPECT().GetReporter(gomock.Any()).Return(nil)

			// Create adapter
			componentGroups := []konfluxv1beta2.ComponentGroup{*hasCompGroup}
			adapter = NewAdapter(ctx, buildPipelineRun, hasComp.Name, &componentGroups, log, loader.NewMockLoader(), k8sClient)
			adapter.status = mockStatus

			// Create the required test data
			integrationTestScenarios := []v1beta2.IntegrationTestScenario{*integrationTestScenario}
			testStatus := intgteststat.IntegrationTestStatusInProgress
			componentName := "test-component"

			// Call the method
			statusCode, err := adapter.ReportIntegrationTestStatusAccordingToBuildPLR(
				buildPipelineRun,
				snapshotWithoutGitProvider,
				&integrationTestScenarios,
				testStatus,
				componentName)

			// Check results
			Expect(err).ToNot(HaveOccurred())
			Expect(statusCode).To(BeTrue())
			Expect(snapshotWithoutGitProvider.Annotations).To(HaveKey(gitops.GitReportingFailureAnnotation))

			// Check that the error was logged
			Expect(buf.String()).Should(ContainSubstring("Failed to get git reporter for snapshot - missing required labels/annotations"))
		})

		It("Ensure group context integration test can be initialized", func() {
			var buf bytes.Buffer
			log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}
			buildPipelineRun = &tektonv1.PipelineRun{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "pipelinerun-build-sample",
					Namespace: "default",
					Labels: map[string]string{
						"pipelines.appstudio.openshift.io/type":    "build",
						"pipelines.openshift.io/used-by":           "build-cloud",
						"pipelines.openshift.io/runtime":           "nodejs",
						"pipelines.openshift.io/strategy":          "s2i",
						"appstudio.openshift.io/component":         "component-sample",
						"build.appstudio.redhat.com/target_branch": "main",
						"pipelinesascode.tekton.dev/event-type":    "pull_request",
						"pipelinesascode.tekton.dev/pull-request":  "1",
						"pipelinesascode.tekton.dev/git-provider":  "github",
						customLabel:             "custom-label",
						gitops.PRGroupHashLabel: prGroupSha,
					},
					Annotations: map[string]string{
						"appstudio.redhat.com/updateComponentOnSuccess": "false",
						"pipelinesascode.tekton.dev/on-target-branch":   "[main,master]",
						"build.appstudio.openshift.io/repo":             "https://github.com/devfile-samples/devfile-sample-go-basic?rev=c713067b0e65fb3de50d1f7c457eb51c2ab0dbb0",
						"chains.tekton.dev/signed":                      "true",
						"pipelinesascode.tekton.dev/source-branch":      "sourceBranch",
						"pipelinesascode.tekton.dev/url-org":            "redhat",
						"pipelinesascode.tekton.dev/git-provider":       "github",
						gitops.PRGroupAnnotation:                        prGroup,
					},
					CreationTimestamp: metav1.NewTime(time.Now().Add(time.Hour * 1)),
				},
				Spec: tektonv1.PipelineRunSpec{},
			}

			buildPipelineRun2 = &tektonv1.PipelineRun{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "pipelinerun-build-sample-2",
					Namespace: "default",
					Labels: map[string]string{
						"pipelines.appstudio.openshift.io/type":   "build",
						"pipelines.openshift.io/used-by":          "build-cloud",
						"pipelines.openshift.io/runtime":          "nodejs",
						"pipelines.openshift.io/strategy":         "s2i",
						"appstudio.openshift.io/component":        "component-sample",
						"pipelinesascode.tekton.dev/event-type":   "pull_request",
						"pipelinesascode.tekton.dev/git-provider": "github",
						gitops.PRGroupHashLabel:                   prGroupSha,
					},
					Annotations: map[string]string{
						"appstudio.redhat.com/updateComponentOnSuccess": "false",
						"pipelinesascode.tekton.dev/on-target-branch":   "[main,master]",
						gitops.PRGroupAnnotation:                        prGroup,
						"pipelinesascode.tekton.dev/git-provider":       "github",
					},
					CreationTimestamp: metav1.NewTime(time.Now()),
				},
				Spec: tektonv1.PipelineRunSpec{},
			}

			//mockStatus.EXPECT().IsPRMRInSnapshotOpened(gomock.Any(), hasComSnapshot2).Return(true, nil)
			mockStatus.EXPECT().IsPRMRInSnapshotOpened(gomock.Any(), gomock.Any()).Return(true, 0, nil).AnyTimes()

			// Add another componentGroup with only one component
			hasCompGroup2 := hasCompGroup.DeepCopy()
			hasCompGroup2.Name = "component-group-sample2"
			hasCompGroup2.Spec.Components = []konfluxv1beta2.ComponentReference{
				{
					Name: "component-sample",
					ComponentVersion: konfluxv1beta2.ComponentVersionReference{
						Name:     "v1",
						Revision: "main",
					},
				},
			}
			// Add another componentGroup with two components
			hasCompGroup3 := hasCompGroup.DeepCopy()
			hasCompGroup3.Name = "component-group-sample3"
			hasCompGroup3.Spec.Components = []konfluxv1beta2.ComponentReference{
				{
					Name: "component-sample",
					ComponentVersion: konfluxv1beta2.ComponentVersionReference{
						Name:     "v1",
						Revision: "main",
					},
				},
				{
					Name: "another-component-sample",
					ComponentVersion: konfluxv1beta2.ComponentVersionReference{
						Name:     "v1",
						Revision: "main",
					},
				},
			}
			componentGroups := []konfluxv1beta2.ComponentGroup{*hasCompGroup, *hasCompGroup2, *hasCompGroup3}
			adapter = NewAdapter(ctx, buildPipelineRun, hasComp.Name, &componentGroups, log, loader.NewMockLoader(), k8sClient)

			sampleTuple1 := loader.Tuple{ComponentName: hasComp.Name, ComponentVersion: ""}
			sampleTuple2 := loader.Tuple{ComponentName: hasComp2.Name, ComponentVersion: ""}
			adapter.status = mockStatus
			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
				{
					ContextKey: loader.ComponentGroupsContextKey,
					Resource:   *hasCompGroup,
				},
				{
					ContextKey: loader.GetPRSnapshotsKey,
					Resource:   []applicationapiv1alpha1.Snapshot{*hasSnapshot, *hasComSnapshot2},
				},
				{
					ContextKey: loader.GetComponentSnapshotsKey,
					Resource:   []applicationapiv1alpha1.Snapshot{*hasSnapshot, *hasComSnapshot2},
				},
				{
					ContextKey: loader.GetBuildPLRContextKey,
					Resource:   []tektonv1.PipelineRun{*buildPipelineRun, *buildPipelineRun2},
				},
				{
					ContextKey: loader.AllIntegrationTestScenariosForComponentGroupContextKey,
					Resource:   []v1beta2.IntegrationTestScenario{*integrationTestScenario},
				},
				{
					ContextKey: loader.GetComponentsFromSnapshotForPRGroupKey,
					Resource:   []loader.Tuple{sampleTuple1, sampleTuple2},
				},
				{
					ContextKey: loader.AllIntegrationTestScenariosForComponentGroupsContextKey,
					Resource:   []v1beta2.IntegrationTestScenario{*integrationTestScenario, *groupIntegrationTestScenario},
				},
			})

			result, err := adapter.EnsureIntegrationTestReportedToGitProvider()
			expectedLogEntry := "Opened PR/MR in snapshot is found"
			Expect(buf.String()).Should(ContainSubstring(expectedLogEntry))
			expectedLogEntry = "group snapshot is expected to be created for build pipelinerun"
			Expect(buf.String()).Should(ContainSubstring(expectedLogEntry))
			expectedLogEntry = "there is more than 1 component with open pr or mr found, so group snapshot is expected for component-group-sample: [component-sample another-component-sample]"
			Expect(buf.String()).Should(ContainSubstring(expectedLogEntry))
			// Since the second componentGroup contains only one component, it should not have an expected group Snapshot
			expectedLogEntry = "there is more than 1 component with open pr or mr found, so group snapshot is expected for component-group-sample2: [component-sample]"
			Expect(buf.String()).ShouldNot(ContainSubstring(expectedLogEntry))
			// Since the thirt componentGroup contains both components, it should have an expected group Snapshot
			expectedLogEntry = "there is more than 1 component with open pr or mr found, so group snapshot is expected for component-group-sample3: [component-sample another-component-sample]"
			Expect(buf.String()).Should(ContainSubstring(expectedLogEntry))
			Expect(result.CancelRequest).To(BeFalse())
			Expect(result.RequeueRequest).To(BeFalse())
			Expect(err).NotTo(HaveOccurred())
		})

		It("should report group integration test when always-create-group-snapshots is set on ComponentGroup", func() {
			buildPipelineRun.Status = tektonv1.PipelineRunStatus{
				Status: v1.Status{
					Conditions: v1.Conditions{
						apis.Condition{
							Reason: "Running",
							Status: "Unknown",
							Type:   apis.ConditionSucceeded,
						},
					},
				},
			}
			Expect(k8sClient.Status().Update(ctx, buildPipelineRun)).Should(Succeed())

			var buf bytes.Buffer
			log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}

			compGroupWithAnnotation := hasCompGroup.DeepCopy()
			if compGroupWithAnnotation.Annotations == nil {
				compGroupWithAnnotation.Annotations = map[string]string{}
			}
			compGroupWithAnnotation.Annotations[helpers.AlwaysCreateGroupSnapshotAnnotationName] = "true"
			compGroupWithAnnotation.Spec.Components = []konfluxv1beta2.ComponentReference{
				{
					Name: hasComp.Name,
					ComponentVersion: konfluxv1beta2.ComponentVersionReference{
						Name:     "v1",
						Revision: "main",
					},
				},
			}
			componentGroups := []konfluxv1beta2.ComponentGroup{*compGroupWithAnnotation}

			adapter = NewAdapter(ctx, buildPipelineRun, hasComp.Name, &componentGroups, log, loader.NewMockLoader(), k8sClient)
			adapter.status = mockStatus
			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
				{
					ContextKey: loader.ComponentGroupsContextKey,
					Resource:   compGroupWithAnnotation,
				},
				{
					ContextKey: loader.AllIntegrationTestScenariosForComponentGroupContextKey,
					Resource:   []v1beta2.IntegrationTestScenario{*integrationTestScenario, *groupIntegrationTestScenario},
				},
			})

			result, err := adapter.EnsureIntegrationTestReportedToGitProvider()
			Expect(result.CancelRequest).To(BeFalse())
			Expect(result.RequeueRequest).To(BeFalse())
			Expect(err).NotTo(HaveOccurred())
			Expect(buf.String()).Should(ContainSubstring("group snapshot is expected to be created for build pipelinerun"))
			Expect(buf.String()).ShouldNot(ContainSubstring("less than 2, skipping group snapshot status report"))
		})
	})

	// TODO: Remove after the application model is deprecated
	When("integration status should not be set from build PLR [APPLICATION]", func() {
		BeforeAll(func() {
			patch := client.MergeFrom(buildPipelineRun.DeepCopy())
			_ = metadata.SetAnnotation(&buildPipelineRun.ObjectMeta, gitops.PRGroupAnnotation, prGroup)
			_ = metadata.SetLabel(&buildPipelineRun.ObjectMeta, gitops.PRGroupHashLabel, prGroupSha)
			Expect(k8sClient.Patch(ctx, buildPipelineRun, patch)).Should(Succeed())
		})
		It("integration test will not be set from build PLR when build PLR succeeded and snapshot is created", func() {
			Expect(metadata.SetAnnotation(buildPipelineRun, tektonconsts.SnapshotNamesLabel, "snashot-sample")).ShouldNot(HaveOccurred())
			buf = bytes.Buffer{}
			log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}
			adapter = NewAdapterWithApplication(ctx, buildPipelineRun, hasComp, hasApp, log, loader.NewMockLoader(), k8sClient)
			adapter.status = mockStatus
			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
				{
					ContextKey: loader.ApplicationContextKey,
					Resource:   hasApp,
				},
			})

			result, err := adapter.EnsureIntegrationTestReportedToGitProvider()
			Expect(!result.CancelRequest && err == nil).To(BeTrue())
			Expect(metadata.HasAnnotationWithValue(buildPipelineRun, helpers.SnapshotCreationReportAnnotation, "SnapshotCreated")).To(BeTrue())
			expectedLogEntry := "snapshot has been created for build pipelineRun, no need to report integration status from build pipelinerun status"
			Expect(buf.String()).Should(ContainSubstring(expectedLogEntry))
		})

		It("integration test will not be set from build PLR when build PLR is not from pac pull request event", func() {
			Expect(metadata.DeleteLabel(buildPipelineRun, tektonconsts.PipelineAsCodePullRequestLabel)).ShouldNot(HaveOccurred())
			buf = bytes.Buffer{}
			log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}
			adapter = NewAdapterWithApplication(ctx, buildPipelineRun, hasComp, hasApp, log, loader.NewMockLoader(), k8sClient)
			adapter.status = mockStatus
			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
				{
					ContextKey: loader.ApplicationContextKey,
					Resource:   hasApp,
				},
			})

			result, err := adapter.EnsureIntegrationTestReportedToGitProvider()
			Expect(!result.CancelRequest && err == nil).To(BeTrue())
			expectedLogEntry := "build pipelineRun is not created by pull/merge request, no need to set integration test status in git provider"
			Expect(buf.String()).Should(ContainSubstring(expectedLogEntry))
		})

		It("integration test will not be set from build PLR when pr group is not annotated to build PLR", func() {
			Expect(metadata.DeleteLabel(buildPipelineRun, gitops.PRGroupHashLabel)).ShouldNot(HaveOccurred())
			Expect(metadata.DeleteAnnotation(buildPipelineRun, gitops.PRGroupAnnotation)).ShouldNot(HaveOccurred())
			buf = bytes.Buffer{}
			log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}
			adapter = NewAdapterWithApplication(ctx, buildPipelineRun, hasComp, hasApp, log, loader.NewMockLoader(), k8sClient)
			adapter.status = mockStatus
			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
				{
					ContextKey: loader.ApplicationContextKey,
					Resource:   hasApp,
				},
			})
			result, err := adapter.EnsureIntegrationTestReportedToGitProvider()
			expectedLogEntry := "pr group info has not been added to build pipelineRun metadata, skipping reporting tests for the build pipelineRun"
			Expect(buf.String()).Should(ContainSubstring(expectedLogEntry))
			Expect(!result.RequeueRequest && err == nil).To(BeTrue())
		})
	})

	When("integration status should not be set from build PLR", func() {
		BeforeAll(func() {
			patch := client.MergeFrom(buildPipelineRun.DeepCopy())
			_ = metadata.SetAnnotation(&buildPipelineRun.ObjectMeta, gitops.PRGroupAnnotation, prGroup)
			_ = metadata.SetLabel(&buildPipelineRun.ObjectMeta, gitops.PRGroupHashLabel, prGroupSha)
			Expect(k8sClient.Patch(ctx, buildPipelineRun, patch)).Should(Succeed())
		})
		It("integration test will not be set from build PLR when build PLR succeeded and snapshot is created", func() {
			Expect(metadata.SetAnnotation(buildPipelineRun, tektonconsts.SnapshotNamesLabel, "snashot-sample")).ShouldNot(HaveOccurred())
			buf = bytes.Buffer{}
			log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}
			componentGroups := []konfluxv1beta2.ComponentGroup{*hasCompGroup}
			adapter = NewAdapter(ctx, buildPipelineRun, hasComp.Name, &componentGroups, log, loader.NewMockLoader(), k8sClient)
			adapter.status = mockStatus
			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
				{
					ContextKey: loader.ComponentGroupContextKey,
					Resource:   hasCompGroup,
				},
			})

			result, err := adapter.EnsureIntegrationTestReportedToGitProvider()
			Expect(!result.CancelRequest && err == nil).To(BeTrue())
			Expect(metadata.HasAnnotationWithValue(buildPipelineRun, helpers.SnapshotCreationReportAnnotation, "SnapshotCreated")).To(BeTrue())
			expectedLogEntry := "snapshot has been created for build pipelineRun, no need to report integration status from build pipelinerun status"
			Expect(buf.String()).Should(ContainSubstring(expectedLogEntry))
		})

		It("integration test will not be set from build PLR when build PLR is not from pac pull request event", func() {
			Expect(metadata.DeleteLabel(buildPipelineRun, tektonconsts.PipelineAsCodePullRequestLabel)).ShouldNot(HaveOccurred())
			buf = bytes.Buffer{}
			log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}
			componentGroups := []konfluxv1beta2.ComponentGroup{*hasCompGroup}
			adapter = NewAdapter(ctx, buildPipelineRun, hasComp.Name, &componentGroups, log, loader.NewMockLoader(), k8sClient)
			adapter.status = mockStatus
			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
				{
					ContextKey: loader.ComponentGroupContextKey,
					Resource:   hasCompGroup,
				},
			})

			result, err := adapter.EnsureIntegrationTestReportedToGitProvider()
			Expect(!result.CancelRequest && err == nil).To(BeTrue())
			expectedLogEntry := "build pipelineRun is not created by pull/merge request, no need to set integration test status in git provider"
			Expect(buf.String()).Should(ContainSubstring(expectedLogEntry))
		})

		It("integration test will not be set from build PLR when pr group is not annotated to build PLR", func() {
			Expect(metadata.DeleteLabel(buildPipelineRun, gitops.PRGroupHashLabel)).ShouldNot(HaveOccurred())
			Expect(metadata.DeleteAnnotation(buildPipelineRun, gitops.PRGroupAnnotation)).ShouldNot(HaveOccurred())
			buf = bytes.Buffer{}
			log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}
			componentGroups := []konfluxv1beta2.ComponentGroup{*hasCompGroup}
			adapter = NewAdapter(ctx, buildPipelineRun, hasComp.Name, &componentGroups, log, loader.NewMockLoader(), k8sClient)
			adapter.status = mockStatus
			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
				{
					ContextKey: loader.ComponentGroupContextKey,
					Resource:   hasCompGroup,
				},
			})
			result, err := adapter.EnsureIntegrationTestReportedToGitProvider()
			expectedLogEntry := "pr group info has not been added to build pipelineRun metadata, skipping reporting tests for the build pipelineRun"
			Expect(buf.String()).Should(ContainSubstring(expectedLogEntry))
			Expect(!result.RequeueRequest && err == nil).To(BeTrue())
		})
	})

	// TODO: Duplicate for ComponentGroup (maybe)
	When("build pipelineRun succdeds and is signed", func() {
		BeforeEach(func() {
			Expect(metadata.DeleteLabel(buildPipelineRun, tektonconsts.PipelineAsCodePullRequestLabel)).ShouldNot(HaveOccurred())
			adapter = createAdapter()
			//adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
			//	{
			//		ContextKey: loader.ApplicationContextKey,
			//		Resource:   hasApp,
			//	},
			//	{
			//		ContextKey: loader.ComponentContextKey,
			//		Resource:   hasComp,
			//	},
			//	{
			//		ContextKey: loader.GetPipelineRunContextKey,
			//		Resource:   buildPipelineRun,
			//	},
			//	{
			//		ContextKey: loader.ApplicationComponentsContextKey,
			//		Resource:   []applicationapiv1alpha1.Component{*hasComp},
			//	},
			//})
		})

		It("Ensure Global Candidate List can be updated when componet has not updated GCL", func() {
			result, err := adapter.EnsureGlobalCandidateImageUpdated()
			Expect(!result.CancelRequest && err == nil).To(BeTrue())
			Eventually(func() bool {
				_ = k8sClient.Get(ctx, types.NamespacedName{
					Name:      buildPipelineRun.Name,
					Namespace: buildPipelineRun.Namespace,
				}, buildPipelineRun)
				return tekton.IsBuildPLRMarkedAsAddedToGlobalCandidateList(buildPipelineRun)
			}, time.Second*15).Should(BeTrue())
		})

		It("Ensure Global Candidate List can be updated when component has older lastbuilttime annotation", func() {
			err := gitops.AnnotateComponent(ctx, hasComp, gitops.BuildPipelineLastBuiltTime, strconv.FormatInt(time.Now().Add(time.Hour*-12).Unix(), 10), k8sClient)
			Expect(err).NotTo(HaveOccurred())
			Expect(tekton.IsBuildPLRMarkedAsAddedToGlobalCandidateList(buildPipelineRun)).To(BeFalse())
			adapter.component = hasComp
			result, err := adapter.EnsureGlobalCandidateImageUpdated()
			Expect(!result.CancelRequest && err == nil).To(BeTrue())
			Eventually(func() bool {
				_ = k8sClient.Get(ctx, types.NamespacedName{
					Name:      buildPipelineRun.Name,
					Namespace: buildPipelineRun.Namespace,
				}, buildPipelineRun)
				return tekton.IsBuildPLRMarkedAsAddedToGlobalCandidateList(buildPipelineRun)
			}, time.Second*15).Should(BeTrue())
		})
	})

	When("build pipelineRun succeeds and is signed [APPLICATION]", func() {
		BeforeEach(func() {
			Expect(metadata.DeleteLabel(buildPipelineRun, tektonconsts.PipelineAsCodePullRequestLabel)).ShouldNot(HaveOccurred())
			adapter = createAdapterApplication()
			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
				{
					ContextKey: loader.ApplicationContextKey,
					Resource:   hasApp,
				},
				{
					ContextKey: loader.ComponentContextKey,
					Resource:   hasComp,
				},
				{
					ContextKey: loader.GetPipelineRunContextKey,
					Resource:   buildPipelineRun,
				},
				{
					ContextKey: loader.ApplicationComponentsContextKey,
					Resource:   []applicationapiv1alpha1.Component{*hasComp},
				},
			})
		})

		It("Ensure Global Candidate List can be updated when componet has not updated GCL", func() {
			result, err := adapter.EnsureGlobalCandidateImageUpdated()
			Expect(!result.CancelRequest && err == nil).To(BeTrue())
			Eventually(func() bool {
				_ = k8sClient.Get(ctx, types.NamespacedName{
					Name:      hasComp.Name,
					Namespace: hasComp.Namespace,
				}, hasComp)
				fmt.Fprintf(GinkgoWriter, "-------BuildPipelineLastBuiltTime: %v\n", hasComp.Annotations[gitops.BuildPipelineLastBuiltTime])
				fmt.Fprintf(GinkgoWriter, "-------LastPromotedImage: %v\n", hasComp.Status.LastPromotedImage)
				return hasComp.Annotations[gitops.BuildPipelineLastBuiltTime] != "" && hasComp.Status.LastPromotedImage != ""
			}, time.Second*15).Should(BeTrue())

			Eventually(func() bool {
				_ = k8sClient.Get(ctx, types.NamespacedName{
					Name:      buildPipelineRun.Name,
					Namespace: buildPipelineRun.Namespace,
				}, buildPipelineRun)
				return tekton.IsBuildPLRMarkedAsAddedToGlobalCandidateList(buildPipelineRun)
			}, time.Second*15).Should(BeTrue())
		})

		It("Ensure Global Candidate List can be updated when component has older lastbuilttime annotation", func() {
			err := gitops.AnnotateComponent(ctx, hasComp, gitops.BuildPipelineLastBuiltTime, strconv.FormatInt(time.Now().Add(time.Hour*-12).Unix(), 10), k8sClient)
			Expect(err).NotTo(HaveOccurred())
			Expect(tekton.IsBuildPLRMarkedAsAddedToGlobalCandidateList(buildPipelineRun)).To(BeFalse())
			adapter.component = hasComp
			result, err := adapter.EnsureGlobalCandidateImageUpdated()
			Expect(!result.CancelRequest && err == nil).To(BeTrue())
			Eventually(func() bool {
				_ = k8sClient.Get(ctx, types.NamespacedName{
					Name:      hasComp.Name,
					Namespace: hasComp.Namespace,
				}, hasComp)
				return hasComp.Annotations[gitops.BuildPipelineLastBuiltTime] != "" && hasComp.Status.LastPromotedImage != ""
			}, time.Second*15).Should(BeTrue())

			Eventually(func() bool {
				_ = k8sClient.Get(ctx, types.NamespacedName{
					Name:      buildPipelineRun.Name,
					Namespace: buildPipelineRun.Namespace,
				}, buildPipelineRun)
				return tekton.IsBuildPLRMarkedAsAddedToGlobalCandidateList(buildPipelineRun)
			}, time.Second*15).Should(BeTrue())
		})
	})

	When("a Build pipelineRun is created from a push event for a merged PR/MR", func() {
		BeforeEach(func() {
			buildPipelineRun.Labels[tektonconsts.PipelineAsCodeEventTypeLabel] = gitops.PipelineAsCodePushType
			adapter = createAdapter()
			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
				{
					ContextKey: loader.ComponentContextKey,
					Resource:   hasComp,
				},
				{
					ContextKey: loader.GetPipelineRunContextKey,
					Resource:   buildPipelineRun,
				},
				{
					ContextKey: loader.ApplicationComponentsContextKey,
					Resource:   []applicationapiv1alpha1.Component{*hasComp},
				},
				{
					ContextKey: loader.GetPRComponentSnapshotsForComponentContextKey,
					Resource:   []applicationapiv1alpha1.Snapshot{*hasSnapshot},
				},
			})
		})

		It("Ensure Snapshot is created for a build pipelineRun", func() {
			buf = bytes.Buffer{}
			log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}
			adapter.logger = log
			result, err := adapter.EnsurePRSnapshotAnnotatedForMergedPR()
			Expect(!result.CancelRequest && err == nil).To(BeTrue())
			expectedLogEntry := "all component snapshots for the PR have been annotated with merged status"
			Expect(buf.String()).Should(ContainSubstring(expectedLogEntry))

			Eventually(func() bool {
				err := adapter.client.Get(adapter.context, types.NamespacedName{
					Namespace: hasSnapshot.Namespace,
					Name:      hasSnapshot.Name,
				}, hasSnapshot)
				return err == nil && metadata.HasAnnotationWithValue(hasSnapshot, gitops.PRStatusAnnotation, gitops.PRStatusMerged)
			}, time.Second*10).Should(BeTrue())

			Eventually(func() bool {
				err = adapter.client.Get(adapter.context, types.NamespacedName{
					Namespace: buildPipelineRun.Namespace,
					Name:      buildPipelineRun.Name,
				}, buildPipelineRun)
				return err == nil && metadata.HasAnnotationWithValue(buildPipelineRun, gitops.PRStatusAnnotation, gitops.PRStatusMerged)
			}, time.Second*10).Should(BeTrue())
		})

		It("requeues when application PR component snapshots cannot be loaded", func() {
			adapter = createAdapterApplication()
			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
				{
					ContextKey: loader.GetPRComponentSnapshotsForComponentContextKey,
					Err:        fmt.Errorf("boom"),
				},
			})

			result, err := adapter.EnsurePRSnapshotAnnotatedForMergedPR()
			Expect(result.RequeueRequest).To(BeTrue())
			Expect(err).To(MatchError("boom"))
		})

	})

	When("emitBuildTimingSpans is called", func() {
		BeforeEach(func() {
			adapter = createAdapter()
		})

		It("does nothing when the PipelineRun already has the timingEmitted annotation", func() {
			adapter.pipelineRun.Annotations[tracing.TimingEmittedAnnotation] = "true"
			adapter.emitBuildTimingSpans()
			Expect(adapter.pipelineRun.Annotations[tracing.TimingEmittedAnnotation]).To(Equal("true"))
		})

		It("does not annotate the PipelineRun when the global tracer provider is the noop", func() {
			adapter.pipelineRun.Status.StartTime = &metav1.Time{Time: time.Now().Add(-time.Minute)}
			adapter.pipelineRun.Status.CompletionTime = &metav1.Time{Time: time.Now()}
			Expect(k8sClient.Status().Update(ctx, adapter.pipelineRun)).To(Succeed())

			adapter.emitBuildTimingSpans()
			Expect(adapter.pipelineRun.GetAnnotations()).NotTo(HaveKey(tracing.TimingEmittedAnnotation))
		})

		It("does not annotate the PipelineRun when start or completion time is missing", func() {
			prev := otel.GetTracerProvider()
			tp := sdktrace.NewTracerProvider()
			otel.SetTracerProvider(tp)
			DeferCleanup(func() {
				otel.SetTracerProvider(prev)
				_ = tp.Shutdown(ctx)
			})

			adapter.emitBuildTimingSpans()
			Expect(adapter.pipelineRun.GetAnnotations()).NotTo(HaveKey(tracing.TimingEmittedAnnotation))
		})

		It("emits spans and patches the timingEmitted annotation when the run has completed", func() {
			prev := otel.GetTracerProvider()
			tp := sdktrace.NewTracerProvider()
			otel.SetTracerProvider(tp)
			DeferCleanup(func() {
				otel.SetTracerProvider(prev)
				_ = tp.Shutdown(ctx)
			})

			adapter.pipelineRun.Status.StartTime = &metav1.Time{Time: time.Now().Add(-time.Minute)}
			adapter.pipelineRun.Status.CompletionTime = &metav1.Time{Time: time.Now()}
			Expect(k8sClient.Status().Update(ctx, adapter.pipelineRun)).To(Succeed())
			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
				{
					ContextKey: loader.GetPipelineRunContextKey,
					Resource:   adapter.pipelineRun,
				},
			})

			adapter.emitBuildTimingSpans()

			Eventually(func(g Gomega) {
				updated := &tektonv1.PipelineRun{}
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: adapter.pipelineRun.Name, Namespace: adapter.pipelineRun.Namespace}, updated)).To(Succeed())
				g.Expect(updated.GetAnnotations()).To(HaveKeyWithValue(tracing.TimingEmittedAnnotation, "true"))
			}).Should(Succeed())
		})

		It("logs and returns without marking the run when the refetch errors, so reconciliation continues and the next pass retries", func() {
			prev := otel.GetTracerProvider()
			tp := sdktrace.NewTracerProvider()
			otel.SetTracerProvider(tp)
			DeferCleanup(func() {
				otel.SetTracerProvider(prev)
				_ = tp.Shutdown(ctx)
			})

			adapter.pipelineRun.Status.StartTime = &metav1.Time{Time: time.Now().Add(-time.Minute)}
			adapter.pipelineRun.Status.CompletionTime = &metav1.Time{Time: time.Now()}
			Expect(k8sClient.Status().Update(ctx, adapter.pipelineRun)).To(Succeed())
			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
				{
					ContextKey: loader.GetPipelineRunContextKey,
					Err:        errors.New("refetch boom"),
				},
			})

			Expect(func() { adapter.emitBuildTimingSpans() }).NotTo(Panic())
			Expect(adapter.pipelineRun.GetAnnotations()).NotTo(HaveKey(tracing.TimingEmittedAnnotation))

			stored := &tektonv1.PipelineRun{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: adapter.pipelineRun.Name, Namespace: adapter.pipelineRun.Namespace}, stored)).To(Succeed())
			Expect(stored.GetAnnotations()).NotTo(HaveKey(tracing.TimingEmittedAnnotation))
		})
	})

	When("componentVersionMatchesPipelineRun is called", func() {
		It("does not match a different component", func() {
			plr := buildPipelineRun.DeepCopy()
			plr.Labels[tektonconsts.PipelineRunComponentVersionLabel] = "main"

			Expect(componentVersionMatchesPipelineRun(v1beta2.ComponentVersion{Component: "other-component", Version: "main"}, hasComp.Name, plr)).To(BeFalse())
		})

		It("matches any PipelineRun version when the configured ComponentVersion has no version", func() {
			plr := buildPipelineRun.DeepCopy()
			plr.Labels[tektonconsts.PipelineRunComponentVersionLabel] = "main"

			Expect(componentVersionMatchesPipelineRun(v1beta2.ComponentVersion{Component: hasComp.Name}, hasComp.Name, plr)).To(BeTrue())
		})

		It("matches a versioned ComponentVersion to an appstudio PipelineRun without a version label", func() {
			plr := buildPipelineRun.DeepCopy()
			delete(plr.Labels, tektonconsts.PipelineRunComponentVersionLabel)

			Expect(componentVersionMatchesPipelineRun(v1beta2.ComponentVersion{Component: hasComp.Name, Version: "main"}, hasComp.Name, plr)).To(BeTrue())
		})

		It("matches when the PipelineRun version equals the configured ComponentVersion", func() {
			plr := buildPipelineRun.DeepCopy()
			plr.Labels[tektonconsts.PipelineRunComponentVersionLabel] = "main"

			Expect(componentVersionMatchesPipelineRun(v1beta2.ComponentVersion{Component: hasComp.Name, Version: "main"}, hasComp.Name, plr)).To(BeTrue())
		})

		It("does not match when the PipelineRun version differs from the configured ComponentVersion", func() {
			plr := buildPipelineRun.DeepCopy()
			plr.Labels[tektonconsts.PipelineRunComponentVersionLabel] = "beta"

			Expect(componentVersionMatchesPipelineRun(v1beta2.ComponentVersion{Component: hasComp.Name, Version: "main"}, hasComp.Name, plr)).To(BeFalse())
		})
	})

	When("EnsureNudgePipelineRunsExist is called", func() {
		makePushPLR := func() *tektonv1.PipelineRun {
			plr := buildPipelineRun.DeepCopy()
			plr.Labels["pipelinesascode.tekton.dev/event-type"] = "push"
			delete(plr.Labels, "pipelinesascode.tekton.dev/pull-request")
			delete(plr.Annotations, tektonconsts.NudgeProcessedAnnotation)
			return plr
		}

		// expectNudgeOwnerRef asserts the plain owner reference that makes the Kubernetes garbage
		// collector remove the nudge support objects together with their PipelineRun.
		expectNudgeOwnerRef := func(obj client.Object, owner *tektonv1.PipelineRun) {
			Expect(obj.GetOwnerReferences()).To(HaveLen(1))
			ref := obj.GetOwnerReferences()[0]
			Expect(ref.APIVersion).To(Equal("tekton.dev/v1"))
			Expect(ref.Kind).To(Equal("PipelineRun"))
			Expect(ref.Name).To(Equal(owner.Name))
			Expect(ref.UID).To(Equal(owner.UID))
			Expect(ref.Controller).To(BeNil())
			Expect(ref.BlockOwnerDeletion).To(BeNil())
		}

		It("deduplicates immediate target names when target versions resolve to the same appstudio Component", func() {
			pushPLR := makePushPLR()
			nudgeConfig := &v1beta2.NudgeConfig{
				Spec: v1beta2.NudgeConfigSpec{
					Nudges: []v1beta2.NudgeRelationship{
						{From: v1beta2.ComponentVersion{Component: hasComp.Name}, To: v1beta2.ComponentVersion{Component: hasComp2.Name, Version: "main"}, Mode: v1beta2.NudgeModeImmediate},
						{From: v1beta2.ComponentVersion{Component: hasComp.Name}, To: v1beta2.ComponentVersion{Component: hasComp2.Name, Version: "beta"}, Mode: v1beta2.NudgeModeImmediate},
					},
				},
			}

			immediateTargetNames, batchedTargetNames := nudgeTargetNamesForPipelineRun(nudgeConfig, hasComp.Name, pushPLR)

			Expect(immediateTargetNames).To(Equal([]string{hasComp2.Name}))
			Expect(batchedTargetNames).To(BeEmpty())
		})

		It("deduplicates batched target names when target versions resolve to the same appstudio Component", func() {
			pushPLR := makePushPLR()
			nudgeConfig := &v1beta2.NudgeConfig{
				Spec: v1beta2.NudgeConfigSpec{
					Nudges: []v1beta2.NudgeRelationship{
						{From: v1beta2.ComponentVersion{Component: hasComp.Name}, To: v1beta2.ComponentVersion{Component: hasComp2.Name, Version: "main"}, Mode: v1beta2.NudgeModeImmediate},
						{From: v1beta2.ComponentVersion{Component: hasComp.Name}, To: v1beta2.ComponentVersion{Component: hasComp2.Name, Version: "beta"}, Mode: v1beta2.NudgeModeImmediate},
					},
					TargetConfig: []v1beta2.TargetConfig{
						{Target: hasComp2.Name, BatchPolicy: &v1beta2.BatchPolicy{}},
					},
				},
			}

			immediateTargetNames, batchedTargetNames := nudgeTargetNamesForPipelineRun(nudgeConfig, hasComp.Name, pushPLR)

			Expect(immediateTargetNames).To(BeEmpty())
			Expect(batchedTargetNames).To(Equal([]string{hasComp2.Name}))
		})

		It("skips when PipelineRun is not a push event", func() {
			adapter = NewAdapter(ctx, buildPipelineRun, hasComp.Name, &[]konfluxv1beta2.ComponentGroup{*hasCompGroup}, logger, loader.NewMockLoader(), k8sClient)
			result, err := adapter.EnsureNudgePipelineRunsExist()
			Expect(err).NotTo(HaveOccurred())
			Expect(result.CancelRequest).To(BeFalse())
			Expect(result.RequeueRequest).To(BeFalse())
		})

		It("skips when build PipelineRun has not succeeded", func() {
			pushPLR := makePushPLR()
			pushPLR.Status.SetCondition(&apis.Condition{
				Type:   apis.ConditionSucceeded,
				Status: "False",
			})
			adapter = NewAdapter(ctx, pushPLR, hasComp.Name, &[]konfluxv1beta2.ComponentGroup{*hasCompGroup}, logger, loader.NewMockLoader(), k8sClient)
			result, err := adapter.EnsureNudgePipelineRunsExist()
			Expect(err).NotTo(HaveOccurred())
			Expect(result.CancelRequest).To(BeFalse())
		})

		It("skips when build PipelineRun has not finished", func() {
			pushPLR := makePushPLR()
			pushPLR.Status.CompletionTime = nil
			pushPLR.Status.Conditions = nil
			adapter = NewAdapter(ctx, pushPLR, hasComp.Name, &[]v1beta2.ComponentGroup{*hasCompGroup}, logger, loader.NewMockLoader(), k8sClient)
			result, err := adapter.EnsureNudgePipelineRunsExist()
			Expect(err).NotTo(HaveOccurred())
			Expect(result.CancelRequest).To(BeFalse())
			Expect(result.RequeueRequest).To(BeFalse())
		})

		It("skips when build PipelineRun is already nudge-processed", func() {
			pushPLR := makePushPLR()
			pushPLR.Annotations[tektonconsts.NudgeProcessedAnnotation] = "component-b"
			adapter = NewAdapter(ctx, pushPLR, hasComp.Name, &[]konfluxv1beta2.ComponentGroup{*hasCompGroup}, logger, loader.NewMockLoader(), k8sClient)
			result, err := adapter.EnsureNudgePipelineRunsExist()
			Expect(err).NotTo(HaveOccurred())
			Expect(result.CancelRequest).To(BeFalse())
		})

		It("removes the stale nudge finalizer when PLR is already annotated as nudge-processed", func() {
			// Simulate crash-recovery: IS crashed between nudge PLR creation and annotation
			// write, leaving the finalizer on a PLR that already has the processed annotation.
			// We use a unique name that is not on the server so the Patch returns NotFound,
			// which the idempotency guard path handles gracefully (no requeue). The important
			// invariant is that the in-memory finalizer is stripped and no error is returned.
			crashPLR := makePushPLR()
			crashPLR.Name = "pipelinerun-nudge-crash-nonexistent"
			crashPLR.ResourceVersion = "1" // MergeFromWithOptimisticLock requires non-empty RV; server returns NotFound (handled gracefully)
			crashPLR.Annotations[tektonconsts.NudgeProcessedAnnotation] = "component-b"
			controllerutil.AddFinalizer(crashPLR, helpers.NudgePipelineRunFinalizer)
			crashPLR.Status = buildPipelineRun.Status

			adapter = NewAdapter(ctx, crashPLR, hasComp.Name, &[]konfluxv1beta2.ComponentGroup{*hasCompGroup}, logger, loader.NewMockLoader(), k8sClient)
			result, err := adapter.EnsureNudgePipelineRunsExist()
			Expect(err).NotTo(HaveOccurred())
			Expect(result.CancelRequest).To(BeFalse())
			Expect(controllerutil.ContainsFinalizer(crashPLR, helpers.NudgePipelineRunFinalizer)).To(BeFalse())
		})

		It("removes stale nudge finalizer from a deleting PLR with no nudge-processed annotation", func() {
			// Simulate crash-recovery: IS crashed after adding the nudge finalizer but before
			// writing the annotation, and the PLR was subsequently deleted. The PLR is stuck in
			// Terminating. Verify the adapter removes the stale finalizer and returns without error.
			deletingPLR := makePushPLR()
			deletingPLR.Name = "pipelinerun-nudge-deleting-nonexistent"
			deletingPLR.ResourceVersion = "1"
			now := metav1.Now()
			deletingPLR.DeletionTimestamp = &now
			controllerutil.AddFinalizer(deletingPLR, helpers.NudgePipelineRunFinalizer)
			deletingPLR.Status = buildPipelineRun.Status

			adapter = NewAdapter(ctx, deletingPLR, hasComp.Name, &[]konfluxv1beta2.ComponentGroup{*hasCompGroup}, logger, loader.NewMockLoader(), k8sClient)
			result, err := adapter.EnsureNudgePipelineRunsExist()
			Expect(err).NotTo(HaveOccurred())
			Expect(result.CancelRequest).To(BeFalse())
			Expect(controllerutil.ContainsFinalizer(deletingPLR, helpers.NudgePipelineRunFinalizer)).To(BeFalse())
		})

		It("skips when NudgeConfig is not found", func() {
			pushPLR := makePushPLR()
			adapter = NewAdapter(ctx, pushPLR, hasComp.Name, &[]konfluxv1beta2.ComponentGroup{*hasCompGroup}, logger, loader.NewMockLoader(), k8sClient)
			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
				{
					ContextKey: loader.NudgeConfigContextKey,
					Err:        k8serrors.NewNotFound(konfluxv1beta2.GroupVersion.WithResource("nudgeconfigs").GroupResource(), "nudge-config"),
				},
			})
			result, err := adapter.EnsureNudgePipelineRunsExist()
			Expect(err).NotTo(HaveOccurred())
			Expect(result.CancelRequest).To(BeFalse())
		})

		It("requeues when NudgeConfig load fails with transient error", func() {
			pushPLR := makePushPLR()
			adapter = NewAdapter(ctx, pushPLR, hasComp.Name, &[]konfluxv1beta2.ComponentGroup{*hasCompGroup}, logger, loader.NewMockLoader(), k8sClient)
			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
				{
					ContextKey: loader.NudgeConfigContextKey,
					Err:        fmt.Errorf("transient API error"),
				},
			})
			result, err := adapter.EnsureNudgePipelineRunsExist()
			Expect(err).To(HaveOccurred())
			Expect(result.RequeueRequest).To(BeTrue())
		})

		It("annotates no-matching-edges when NudgeConfig has no edges for the built component", func() {
			pushPLR := makePushPLR()
			nudgeConfig := &konfluxv1beta2.NudgeConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name:      konfluxv1beta2.NudgeConfigSingletonName,
					Namespace: "default",
				},
				Spec: konfluxv1beta2.NudgeConfigSpec{
					Nudges: []konfluxv1beta2.NudgeRelationship{
						{From: konfluxv1beta2.ComponentVersion{Component: "other-component"}, To: konfluxv1beta2.ComponentVersion{Component: "another-component-sample"}, Mode: konfluxv1beta2.NudgeModeImmediate},
					},
				},
			}
			adapter = NewAdapter(ctx, pushPLR, hasComp.Name, &[]konfluxv1beta2.ComponentGroup{*hasCompGroup}, logger, loader.NewMockLoader(), k8sClient)
			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
				{
					ContextKey: loader.NudgeConfigContextKey,
					Resource:   nudgeConfig,
				},
				{
					ContextKey: loader.GetComponentContextKey,
					Err:        k8serrors.NewNotFound(applicationapiv1alpha1.GroupVersion.WithResource("components").GroupResource(), hasComp.Name),
				},
			})
			result, err := adapter.EnsureNudgePipelineRunsExist()
			Expect(err).NotTo(HaveOccurred())
			Expect(result.CancelRequest).To(BeFalse())

			Eventually(func(g Gomega) {
				updatedPLR := &tektonv1.PipelineRun{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(buildPipelineRun), updatedPLR)).To(Succeed())
				g.Expect(updatedPLR.Annotations[tektonconsts.NudgeProcessedAnnotation]).To(Equal("no-matching-edges"))
			}, time.Second*5).Should(Succeed())
		})

		It("annotates no-valid-targets when all target components are not found", func() {
			pushPLR := makePushPLR()
			nudgeConfig := &konfluxv1beta2.NudgeConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name:      konfluxv1beta2.NudgeConfigSingletonName,
					Namespace: "default",
				},
				Spec: konfluxv1beta2.NudgeConfigSpec{
					Nudges: []konfluxv1beta2.NudgeRelationship{
						{From: konfluxv1beta2.ComponentVersion{Component: hasComp.Name}, To: konfluxv1beta2.ComponentVersion{Component: "nonexistent-component"}, Mode: konfluxv1beta2.NudgeModeImmediate},
					},
				},
			}
			adapter = NewAdapter(ctx, pushPLR, hasComp.Name, &[]konfluxv1beta2.ComponentGroup{*hasCompGroup}, logger, loader.NewMockLoader(), k8sClient)
			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
				{
					ContextKey: loader.NudgeConfigContextKey,
					Resource:   nudgeConfig,
				},
			})
			result, err := adapter.EnsureNudgePipelineRunsExist()
			Expect(err).NotTo(HaveOccurred())
			Expect(result.CancelRequest).To(BeFalse())

			Eventually(func(g Gomega) {
				updatedPLR := &tektonv1.PipelineRun{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(buildPipelineRun), updatedPLR)).To(Succeed())
				g.Expect(updatedPLR.Annotations[tektonconsts.NudgeProcessedAnnotation]).To(Equal("no-valid-targets"))
			}, time.Second*5).Should(Succeed())
		})

		It("requeues when target component load returns transient error", func() {
			pushPLR := makePushPLR()
			nudgeConfig := &konfluxv1beta2.NudgeConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name:      konfluxv1beta2.NudgeConfigSingletonName,
					Namespace: "default",
				},
				Spec: konfluxv1beta2.NudgeConfigSpec{
					Nudges: []konfluxv1beta2.NudgeRelationship{
						{From: konfluxv1beta2.ComponentVersion{Component: hasComp.Name}, To: konfluxv1beta2.ComponentVersion{Component: "another-component-sample"}, Mode: konfluxv1beta2.NudgeModeImmediate},
					},
				},
			}
			adapter = NewAdapter(ctx, pushPLR, hasComp.Name, &[]konfluxv1beta2.ComponentGroup{*hasCompGroup}, logger, loader.NewMockLoader(), k8sClient)
			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
				{
					ContextKey: loader.NudgeConfigContextKey,
					Resource:   nudgeConfig,
				},
				{
					ContextKey: loader.GetComponentContextKey,
					Err:        fmt.Errorf("transient API error"),
				},
			})
			result, err := adapter.EnsureNudgePipelineRunsExist()
			Expect(err).To(HaveOccurred())
			Expect(result.RequeueRequest).To(BeTrue())
		})

		It("annotates build-result-error and stops when build result extraction fails", func() {
			pushPLR := makePushPLR()
			pushPLR.Status.Results = nil
			nudgeConfig := &konfluxv1beta2.NudgeConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name:      konfluxv1beta2.NudgeConfigSingletonName,
					Namespace: "default",
				},
				Spec: konfluxv1beta2.NudgeConfigSpec{
					Nudges: []konfluxv1beta2.NudgeRelationship{
						{From: konfluxv1beta2.ComponentVersion{Component: hasComp.Name}, To: konfluxv1beta2.ComponentVersion{Component: "another-component-sample"}, Mode: konfluxv1beta2.NudgeModeImmediate},
					},
				},
			}
			adapter = NewAdapter(ctx, pushPLR, hasComp.Name, &[]konfluxv1beta2.ComponentGroup{*hasCompGroup}, logger, loader.NewMockLoader(), k8sClient)
			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
				{
					ContextKey: loader.NudgeConfigContextKey,
					Resource:   nudgeConfig,
				},
			})
			result, err := adapter.EnsureNudgePipelineRunsExist()
			Expect(err).NotTo(HaveOccurred())
			Expect(result.CancelRequest).To(BeFalse())
			Expect(result.RequeueRequest).To(BeFalse())

			Eventually(func(g Gomega) {
				updatedPLR := &tektonv1.PipelineRun{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(buildPipelineRun), updatedPLR)).To(Succeed())
				g.Expect(updatedPLR.Annotations[tektonconsts.NudgeProcessedAnnotation]).To(Equal("build-result-error"))
			}, time.Second*5).Should(Succeed())
		})

		It("annotates credentials-error and stops when image registry credentials cannot be resolved", func() {
			pushPLR := makePushPLR()
			nudgeConfig := &konfluxv1beta2.NudgeConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name:      konfluxv1beta2.NudgeConfigSingletonName,
					Namespace: "default",
				},
				Spec: konfluxv1beta2.NudgeConfigSpec{
					Nudges: []konfluxv1beta2.NudgeRelationship{
						{From: konfluxv1beta2.ComponentVersion{Component: hasComp.Name}, To: konfluxv1beta2.ComponentVersion{Component: "another-component-sample"}, Mode: konfluxv1beta2.NudgeModeImmediate},
					},
				},
			}
			adapter = NewAdapter(ctx, pushPLR, hasComp.Name, &[]konfluxv1beta2.ComponentGroup{*hasCompGroup}, logger, loader.NewMockLoader(), k8sClient)
			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
				{
					ContextKey: loader.NudgeConfigContextKey,
					Resource:   nudgeConfig,
				},
			})
			result, err := adapter.EnsureNudgePipelineRunsExist()
			Expect(err).NotTo(HaveOccurred())
			Expect(result.CancelRequest).To(BeFalse())
			Expect(result.RequeueRequest).To(BeFalse())

			Eventually(func(g Gomega) {
				updatedPLR := &tektonv1.PipelineRun{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(buildPipelineRun), updatedPLR)).To(Succeed())
				g.Expect(updatedPLR.Annotations[tektonconsts.NudgeProcessedAnnotation]).To(Equal("credentials-error"))
				g.Expect(controllerutil.ContainsFinalizer(updatedPLR, helpers.NudgePipelineRunFinalizer)).To(BeFalse())
			}, time.Second*10).Should(Succeed())
		})

		It("records batched targets on the NudgeConfig without creating a nudge PipelineRun", func() {
			pushPLR := makePushPLR()
			nudgeConfig := &v1beta2.NudgeConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name:      v1beta2.NudgeConfigSingletonName,
					Namespace: "default",
				},
				Spec: v1beta2.NudgeConfigSpec{
					Nudges: []v1beta2.NudgeRelationship{
						{From: konfluxv1beta2.ComponentVersion{Component: hasComp.Name}, To: konfluxv1beta2.ComponentVersion{Component: hasComp2.Name}, Mode: v1beta2.NudgeModeImmediate},
					},
					TargetConfig: []v1beta2.TargetConfig{
						{Target: hasComp2.Name, BatchPolicy: &v1beta2.BatchPolicy{}},
					},
				},
			}
			Expect(k8sClient.Create(ctx, nudgeConfig)).To(Succeed())
			defer func() {
				_ = k8sClient.Delete(ctx, nudgeConfig)
			}()
			Eventually(func(g Gomega) {
				created := &v1beta2.NudgeConfig{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(nudgeConfig), created)).To(Succeed())
			}, "5s").Should(Succeed())

			adapter = NewAdapter(ctx, pushPLR, hasComp.Name, &[]v1beta2.ComponentGroup{*hasCompGroup}, logger, loader.NewMockLoader(), k8sClient)
			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
				{
					ContextKey: loader.NudgeConfigContextKey,
					Resource:   nudgeConfig,
				},
			})

			result, err := adapter.EnsureNudgePipelineRunsExist()
			Expect(err).NotTo(HaveOccurred())
			Expect(result.CancelRequest).To(BeFalse())

			// A debounce timer is now pending for the newly-created batch: the adapter must
			// requeue so the controller wakes up in time to fire it even without another build.
			Expect(result.RequeueRequest).To(BeTrue())
			Expect(result.RequeueDelay).To(BeNumerically(">", 0))
			Expect(result.RequeueDelay).To(BeNumerically("<=", v1beta2.DefaultBatchDebounceTimeout))

			Eventually(func(g Gomega) {
				updatedPLR := &tektonv1.PipelineRun{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(buildPipelineRun), updatedPLR)).To(Succeed())
				g.Expect(updatedPLR.Annotations[tektonconsts.NudgeProcessedAnnotation]).To(Equal(hasComp2.Name))
				// Write ordering: the finalizer is removed only after the NudgeConfig status
				// write and the processed annotation write both succeeded.
				g.Expect(controllerutil.ContainsFinalizer(updatedPLR, helpers.NudgePipelineRunFinalizer)).To(BeFalse())
			}, time.Second*5).Should(Succeed())

			updatedNC := &v1beta2.NudgeConfig{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(nudgeConfig), updatedNC)).To(Succeed())
			Expect(updatedNC.Status.ActiveBatches).To(HaveLen(1))
			batch := updatedNC.Status.ActiveBatches[0]
			Expect(batch.Target).To(Equal(hasComp2.Name))
			Expect(batch.Phase).To(Equal(v1beta2.BatchPhaseAccumulating))
			Expect(batch.BatchID).NotTo(BeEmpty())
			Expect(batch.CreatedAt.IsZero()).To(BeFalse())
			Expect(batch.FireAt).NotTo(BeNil())
			Expect(batch.HardDeadline.IsZero()).To(BeFalse())
			Expect(batch.Accumulated).To(HaveLen(1))
			Expect(batch.Accumulated[0].From).To(Equal(hasComp.Name))
			Expect(batch.Accumulated[0].BuildPipelineRun).To(Equal(pushPLR.Name))
			Expect(batch.Accumulated[0].CapturedAt.IsZero()).To(BeFalse())

			nudgePLRList := &tektonv1.PipelineRunList{}
			Expect(k8sClient.List(ctx, nudgePLRList, client.InNamespace("default"))).To(Succeed())
			for _, plr := range nudgePLRList.Items {
				Expect(plr.Name).NotTo(Equal("nudge-" + pushPLR.Name))
			}
		})

		It("skips validated-mode edges and only processes immediate-mode edges", func() {
			pushPLR := makePushPLR()
			nudgeConfig := &konfluxv1beta2.NudgeConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name:      konfluxv1beta2.NudgeConfigSingletonName,
					Namespace: "default",
				},
				Spec: konfluxv1beta2.NudgeConfigSpec{
					Nudges: []konfluxv1beta2.NudgeRelationship{
						{From: konfluxv1beta2.ComponentVersion{Component: hasComp.Name}, To: konfluxv1beta2.ComponentVersion{Component: "another-component-sample"}, Mode: konfluxv1beta2.NudgeModeValidated},
					},
				},
			}
			adapter = NewAdapter(ctx, pushPLR, hasComp.Name, &[]konfluxv1beta2.ComponentGroup{*hasCompGroup}, logger, loader.NewMockLoader(), k8sClient)
			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
				{
					ContextKey: loader.NudgeConfigContextKey,
					Resource:   nudgeConfig,
				},
			})
			result, err := adapter.EnsureNudgePipelineRunsExist()
			Expect(err).NotTo(HaveOccurred())
			Expect(result.CancelRequest).To(BeFalse())

			Eventually(func(g Gomega) {
				updatedPLR := &tektonv1.PipelineRun{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(buildPipelineRun), updatedPLR)).To(Succeed())
				g.Expect(updatedPLR.Annotations[tektonconsts.NudgeProcessedAnnotation]).To(Equal("no-matching-edges"))
			}, time.Second*5).Should(Succeed())
		})

		It("requeues when refreshing the build PLR before adding the nudge finalizer fails", func() {
			pushPLR := makePushPLR()
			nudgeConfig := &v1beta2.NudgeConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name:      v1beta2.NudgeConfigSingletonName,
					Namespace: "default",
				},
				Spec: v1beta2.NudgeConfigSpec{
					Nudges: []v1beta2.NudgeRelationship{
						{From: konfluxv1beta2.ComponentVersion{Component: hasComp.Name}, To: konfluxv1beta2.ComponentVersion{Component: hasComp2.Name}, Mode: v1beta2.NudgeModeImmediate},
					},
					TargetConfig: []v1beta2.TargetConfig{
						{Target: hasComp2.Name, BatchPolicy: &v1beta2.BatchPolicy{}},
					},
				},
			}
			adapter = NewAdapter(ctx, pushPLR, hasComp.Name, &[]v1beta2.ComponentGroup{*hasCompGroup}, logger, loader.NewMockLoader(), k8sClient)
			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
				{ContextKey: loader.NudgeConfigContextKey, Resource: nudgeConfig},
				{ContextKey: loader.GetPipelineRunContextKey, Err: fmt.Errorf("transient API error")},
			})

			result, err := adapter.EnsureNudgePipelineRunsExist()
			Expect(err).To(HaveOccurred())
			Expect(result.RequeueRequest).To(BeTrue())
		})

		It("continues when the build PLR disappears before the nudge finalizer is added", func() {
			pushPLR := makePushPLR()
			nudgeConfig := &v1beta2.NudgeConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name:      v1beta2.NudgeConfigSingletonName,
					Namespace: "default",
				},
				Spec: v1beta2.NudgeConfigSpec{
					Nudges: []v1beta2.NudgeRelationship{
						{From: konfluxv1beta2.ComponentVersion{Component: hasComp.Name}, To: konfluxv1beta2.ComponentVersion{Component: hasComp2.Name}, Mode: v1beta2.NudgeModeImmediate},
					},
					TargetConfig: []v1beta2.TargetConfig{
						{Target: hasComp2.Name, BatchPolicy: &v1beta2.BatchPolicy{}},
					},
				},
			}
			adapter = NewAdapter(ctx, pushPLR, hasComp.Name, &[]v1beta2.ComponentGroup{*hasCompGroup}, logger, loader.NewMockLoader(), k8sClient)
			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
				{ContextKey: loader.NudgeConfigContextKey, Resource: nudgeConfig},
				{
					ContextKey: loader.GetPipelineRunContextKey,
					Err:        k8serrors.NewNotFound(tektonv1.Resource("pipelineruns"), pushPLR.Name),
				},
			})

			result, err := adapter.EnsureNudgePipelineRunsExist()
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueRequest).To(BeFalse())
		})

		It("continues when the refreshed build PLR is already deleting before nudge processing", func() {
			pushPLR := makePushPLR()
			deletingCopy := pushPLR.DeepCopy()
			now := metav1.Now()
			deletingCopy.DeletionTimestamp = &now
			nudgeConfig := &v1beta2.NudgeConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name:      v1beta2.NudgeConfigSingletonName,
					Namespace: "default",
				},
				Spec: v1beta2.NudgeConfigSpec{
					Nudges: []v1beta2.NudgeRelationship{
						{From: konfluxv1beta2.ComponentVersion{Component: hasComp.Name}, To: konfluxv1beta2.ComponentVersion{Component: hasComp2.Name}, Mode: v1beta2.NudgeModeImmediate},
					},
					TargetConfig: []v1beta2.TargetConfig{
						{Target: hasComp2.Name, BatchPolicy: &v1beta2.BatchPolicy{}},
					},
				},
			}
			adapter = NewAdapter(ctx, pushPLR, hasComp.Name, &[]v1beta2.ComponentGroup{*hasCompGroup}, logger, loader.NewMockLoader(), k8sClient)
			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
				{ContextKey: loader.NudgeConfigContextKey, Resource: nudgeConfig},
				{ContextKey: loader.GetPipelineRunContextKey, Resource: deletingCopy},
			})

			result, err := adapter.EnsureNudgePipelineRunsExist()
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueRequest).To(BeFalse())
		})

		Context("batch routing via TargetConfig", func() {
			const (
				nudgeDockerSecretName = "nudge-docker-secret"
				nudgeSCMSecretName    = "nudge-scm-secret"
				nudgeRepositoryName   = "nudge-target-repo"
			)

			var (
				dockerSecret *corev1.Secret
				scmSecret    *corev1.Secret
				pacRepo      *pacv1alpha1.Repository
				pipelineSA   *corev1.ServiceAccount
			)

			setupNudgeCredentials := func() {
				dockerConfigBytes, err := json.Marshal(map[string]interface{}{
					"auths": map[string]interface{}{
						"quay.io": map[string]string{
							"username": "quay-user",
							"password": "quay-pass",
						},
					},
				})
				Expect(err).NotTo(HaveOccurred())

				dockerSecret = &corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: nudgeDockerSecretName, Namespace: "default"},
					Type:       corev1.SecretTypeDockerConfigJson,
					Data: map[string][]byte{
						corev1.DockerConfigJsonKey: dockerConfigBytes,
					},
				}
				Expect(k8sClient.Create(ctx, dockerSecret)).To(Succeed())

				pipelineSA = &corev1.ServiceAccount{
					ObjectMeta: metav1.ObjectMeta{Name: tektonconsts.DefaultPipelineServiceAccount, Namespace: "default"},
					Secrets:    []corev1.ObjectReference{{Name: nudgeDockerSecretName}},
				}
				Expect(k8sClient.Create(ctx, pipelineSA)).To(Succeed())

				scmSecret = &corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: nudgeSCMSecretName, Namespace: "default"},
					Type:       corev1.SecretTypeBasicAuth,
					Data: map[string][]byte{
						corev1.BasicAuthUsernameKey: []byte("nudge-bot"),
						corev1.BasicAuthPasswordKey: []byte("ghp_nudge-token"),
					},
				}
				Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())

				pacRepo = &pacv1alpha1.Repository{
					ObjectMeta: metav1.ObjectMeta{Name: nudgeRepositoryName, Namespace: "default"},
					Spec: pacv1alpha1.RepositorySpec{
						URL: SampleRepoLink,
						GitProvider: &pacv1alpha1.GitProvider{
							Secret: &pacv1alpha1.Secret{Name: nudgeSCMSecretName},
						},
					},
				}
				Expect(k8sClient.Create(ctx, pacRepo)).To(Succeed())
			}

			cleanupNudgeCredentials := func() {
				nudgePLRList := &tektonv1.PipelineRunList{}
				Expect(k8sClient.List(ctx, nudgePLRList, client.InNamespace("default"),
					client.MatchingLabels{tektonconsts.NudgeTypeLabel: tektonconsts.NudgePipelineRunTypeValue})).To(Succeed())

				// envtest runs no garbage collector, so delete by hand what the collector would
				// remove together with the nudge PipelineRun (STONEINTG-1907).
				ownedByNudgePLR := func(obj client.Object) bool {
					for _, ref := range obj.GetOwnerReferences() {
						if ref.Kind != "PipelineRun" {
							continue
						}
						for i := range nudgePLRList.Items {
							if ref.Name == nudgePLRList.Items[i].Name {
								return true
							}
						}
					}
					return false
				}
				secretList := &corev1.SecretList{}
				Expect(k8sClient.List(ctx, secretList, client.InNamespace("default"))).To(Succeed())
				for i := range secretList.Items {
					if !ownedByNudgePLR(&secretList.Items[i]) {
						continue
					}
					err := k8sClient.Delete(ctx, &secretList.Items[i])
					Expect(err == nil || k8serrors.IsNotFound(err)).To(BeTrue())
				}
				configMapList := &corev1.ConfigMapList{}
				Expect(k8sClient.List(ctx, configMapList, client.InNamespace("default"))).To(Succeed())
				for i := range configMapList.Items {
					if !ownedByNudgePLR(&configMapList.Items[i]) {
						continue
					}
					err := k8sClient.Delete(ctx, &configMapList.Items[i])
					Expect(err == nil || k8serrors.IsNotFound(err)).To(BeTrue())
				}

				for i := range nudgePLRList.Items {
					err := k8sClient.Delete(ctx, &nudgePLRList.Items[i])
					Expect(err == nil || k8serrors.IsNotFound(err)).To(BeTrue())
				}

				if pacRepo != nil {
					err := k8sClient.Delete(ctx, pacRepo)
					Expect(err == nil || k8serrors.IsNotFound(err)).To(BeTrue())
				}
				if scmSecret != nil {
					err := k8sClient.Delete(ctx, scmSecret)
					Expect(err == nil || k8serrors.IsNotFound(err)).To(BeTrue())
				}
				if pipelineSA != nil {
					err := k8sClient.Delete(ctx, pipelineSA)
					Expect(err == nil || k8serrors.IsNotFound(err)).To(BeTrue())
				}
				if dockerSecret != nil {
					err := k8sClient.Delete(ctx, dockerSecret)
					Expect(err == nil || k8serrors.IsNotFound(err)).To(BeTrue())
				}
			}

			nudgeConfigForTarget := func(targetConfig []v1beta2.TargetConfig) *v1beta2.NudgeConfig {
				return &v1beta2.NudgeConfig{
					ObjectMeta: metav1.ObjectMeta{
						Name:      v1beta2.NudgeConfigSingletonName,
						Namespace: "default",
					},
					Spec: v1beta2.NudgeConfigSpec{
						TargetConfig: targetConfig,
						Nudges: []v1beta2.NudgeRelationship{
							{From: v1beta2.ComponentVersion{
								Component: hasComp.Name,
							}, To: v1beta2.ComponentVersion{
								Component: hasComp2.Name,
							}, Mode: v1beta2.NudgeModeImmediate},
						},
					},
				}
			}

			// The suite's client reads through the informer cache, which lags writes made through
			// it. EnsureNudgePipelineRunsExist reads each input once, so a stale read would pick
			// the wrong credentials or miss a git target; wait until the cache serves them.
			waitForCachedNudgeInputs := func() {
				Eventually(func(g Gomega) {
					cachedComponent := &applicationapiv1alpha1.Component{}
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(hasComp), cachedComponent)).To(Succeed())
					g.Expect(cachedComponent.Spec.ContainerImage).To(Equal(SampleImageWithoutDigest + ":latest"))
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(dockerSecret), &corev1.Secret{})).To(Succeed())
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pipelineSA), &corev1.ServiceAccount{})).To(Succeed())
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(scmSecret), &corev1.Secret{})).To(Succeed())
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pacRepo), &pacv1alpha1.Repository{})).To(Succeed())
				}, time.Second*10).Should(Succeed())
			}

			BeforeEach(func() {
				setupNudgeCredentials()
			})

			AfterEach(func() {
				cleanupNudgeCredentials()
			})

			It("does not create a Renovate PLR when the target has a batchPolicy", func() {
				pushPLR := makePushPLR()

				// Set ContainerImage on hasComp so GetImageRegistryCredentials can parse the registry host.
				originalImage := hasComp.Spec.ContainerImage
				hasComp.Spec.ContainerImage = SampleImageWithoutDigest + ":latest"
				Expect(k8sClient.Update(ctx, hasComp)).To(Succeed())
				DeferCleanup(func() {
					hasComp.Spec.ContainerImage = originalImage
					_ = k8sClient.Update(ctx, hasComp)
				})

				nudgeConfig := nudgeConfigForTarget([]v1beta2.TargetConfig{
					{
						Target:      hasComp2.Name,
						BatchPolicy: &v1beta2.BatchPolicy{},
					},
				})

				// RecordBuildForBatchedNudge does a live k8s Get on the NudgeConfig,
				// so the object must exist in the test client (not just in the mock context).
				Expect(k8sClient.Create(ctx, nudgeConfig)).To(Succeed())
				DeferCleanup(func() {
					_ = k8sClient.Delete(ctx, nudgeConfig)
				})

				waitForCachedNudgeInputs()

				adapter = NewAdapter(ctx, pushPLR, hasComp.Name, &[]v1beta2.ComponentGroup{*hasCompGroup}, logger, loader.NewMockLoader(), k8sClient)
				adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
					{
						ContextKey: loader.NudgeConfigContextKey,
						Resource:   nudgeConfig,
					},
				})

				result, err := adapter.EnsureNudgePipelineRunsExist()
				Expect(err).NotTo(HaveOccurred())
				Expect(result.CancelRequest).To(BeFalse())

				Eventually(func(g Gomega) {
					nudgePLRList := &tektonv1.PipelineRunList{}
					g.Expect(k8sClient.List(ctx, nudgePLRList, client.InNamespace("default"),
						client.MatchingLabels{tektonconsts.NudgeTypeLabel: tektonconsts.NudgePipelineRunTypeValue})).To(Succeed())
					g.Expect(nudgePLRList.Items).To(BeEmpty())

					updatedPLR := &tektonv1.PipelineRun{}
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(buildPipelineRun), updatedPLR)).To(Succeed())
					// The batched component name is recorded directly (no "batched:" prefix).
					g.Expect(updatedPLR.Annotations[tektonconsts.NudgeProcessedAnnotation]).To(Equal(hasComp2.Name))
				}, time.Second*5).Should(Succeed())
			})

			It("waits for a removed-policy drain before creating the immediate delivery", func() {
				originalImage := hasComp.Spec.ContainerImage
				hasComp.Spec.ContainerImage = SampleImageWithoutDigest + ":latest"
				Expect(k8sClient.Update(ctx, hasComp)).To(Succeed())
				DeferCleanup(func() { hasComp.Spec.ContainerImage = originalImage; _ = k8sClient.Update(ctx, hasComp) })
				waitForCachedNudgeInputs()
				nc := nudgeConfigForTarget(nil)
				nc.Status.ActiveBatches = []v1beta2.ActiveBatch{{Target: hasComp2.Name, BatchID: "draining", Phase: v1beta2.BatchPhaseFiring}}
				staleConfig := nc.DeepCopy()
				staleConfig.Status.ActiveBatches = nil
				for _, phase := range []v1beta2.BatchPhase{v1beta2.BatchPhaseFiring, v1beta2.BatchPhaseFailed} {
					nc.Status.ActiveBatches[0].Phase = phase
					adapter = NewAdapter(ctx, makePushPLR(), hasComp.Name, &[]v1beta2.ComponentGroup{*hasCompGroup}, logger, loader.NewLoader(), k8sClient)
					adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{{ContextKey: loader.NudgeConfigContextKey, Resource: staleConfig}})
					adapter.apiReader = fake.NewClientBuilder().WithScheme(k8sClient.Scheme()).WithObjects(nc.DeepCopy()).Build()
					result, err := adapter.EnsureNudgePipelineRunsExist()
					Expect(err).NotTo(HaveOccurred())
					Expect(result.RequeueDelay).To(Equal(nudgeDrainRetryDelay))
					var runs tektonv1.PipelineRunList
					Expect(k8sClient.List(ctx, &runs, client.InNamespace("default"), client.MatchingLabels{tektonconsts.NudgeTypeLabel: tektonconsts.NudgePipelineRunTypeValue})).To(Succeed())
					Expect(runs.Items).To(BeEmpty())
				}
				Eventually(func(g Gomega) {
					stored := &tektonv1.PipelineRun{}
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(buildPipelineRun), stored)).To(Succeed())
					g.Expect(stored.Finalizers).To(ContainElement(helpers.NudgePipelineRunFinalizer))
					g.Expect(stored.Annotations).NotTo(HaveKey(tektonconsts.NudgeProcessedAnnotation))
				}, time.Second*5).Should(Succeed())
				nc.Status.ActiveBatches = nil
				adapter = NewAdapter(ctx, makePushPLR(), hasComp.Name, &[]v1beta2.ComponentGroup{*hasCompGroup}, logger, loader.NewLoader(), k8sClient)
				adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{{ContextKey: loader.NudgeConfigContextKey, Resource: staleConfig}})
				adapter.apiReader = fake.NewClientBuilder().WithScheme(k8sClient.Scheme()).WithObjects(nc.DeepCopy()).Build()
				result, err := adapter.EnsureNudgePipelineRunsExist()
				Expect(err).NotTo(HaveOccurred())
				Expect(result.RequeueRequest).To(BeFalse())
				Eventually(func(g Gomega) {
					var runs tektonv1.PipelineRunList
					g.Expect(k8sClient.List(ctx, &runs, client.InNamespace("default"), client.MatchingLabels{tektonconsts.NudgeTypeLabel: tektonconsts.NudgePipelineRunTypeValue})).To(Succeed())
					g.Expect(runs.Items).To(HaveLen(1))
				}, time.Second*5).Should(Succeed())
			})

			It("requeues if the authoritative NudgeConfig changes or becomes unavailable", func() {
				DeferCleanup(func() {
					Eventually(func() error {
						stored := &tektonv1.PipelineRun{}
						if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(buildPipelineRun), stored); err != nil {
							return err
						}
						return helpers.RemoveFinalizerFromPipelineRun(ctx, k8sClient, logger, stored, helpers.NudgePipelineRunFinalizer)
					}, time.Second*5).Should(Succeed())
				})
				originalImage := hasComp.Spec.ContainerImage
				hasComp.Spec.ContainerImage = SampleImageWithoutDigest + ":latest"
				Expect(k8sClient.Update(ctx, hasComp)).To(Succeed())
				DeferCleanup(func() { hasComp.Spec.ContainerImage = originalImage; _ = k8sClient.Update(ctx, hasComp) })
				waitForCachedNudgeInputs()
				for _, unavailable := range []bool{false, true} {
					nc := nudgeConfigForTarget(nil)
					base := fake.NewClientBuilder().WithScheme(k8sClient.Scheme()).WithObjects(nc).Build()
					reads := 0
					reader := interceptor.NewClient(base, interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
						reads++
						if reads == 2 && unavailable {
							return errors.New("NudgeConfig unavailable")
						}
						if err := c.Get(ctx, key, obj, opts...); err != nil {
							return err
						}
						if reads == 2 {
							obj.(*v1beta2.NudgeConfig).Generation++
						}
						return nil
					}})
					adapter = NewAdapter(ctx, makePushPLR(), hasComp.Name, &[]v1beta2.ComponentGroup{*hasCompGroup}, logger, loader.NewLoader(), k8sClient)
					adapter.apiReader = reader
					result, err := adapter.EnsureNudgePipelineRunsExist()
					Expect(result.RequeueRequest).To(BeTrue())
					if unavailable {
						Expect(err).To(MatchError(ContainSubstring("NudgeConfig unavailable")))
					} else {
						Expect(err).NotTo(HaveOccurred())
						Expect(result.RequeueDelay).To(Equal(nudgeDrainRetryDelay))
					}
				}
			})

			It("creates a Renovate PLR when the target has no batchPolicy", func() {
				pushPLR := makePushPLR()

				// Set ContainerImage on hasComp so GetImageRegistryCredentials can parse the registry host.
				originalImage := hasComp.Spec.ContainerImage
				hasComp.Spec.ContainerImage = SampleImageWithoutDigest + ":latest"
				Expect(k8sClient.Update(ctx, hasComp)).To(Succeed())
				DeferCleanup(func() {
					hasComp.Spec.ContainerImage = originalImage
					_ = k8sClient.Update(ctx, hasComp)
				})

				nudgeConfig := nudgeConfigForTarget(nil)

				waitForCachedNudgeInputs()

				adapter = NewAdapter(ctx, pushPLR, hasComp.Name, &[]v1beta2.ComponentGroup{*hasCompGroup}, logger, loader.NewMockLoader(), k8sClient)
				adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
					{
						ContextKey: loader.NudgeConfigContextKey,
						Resource:   nudgeConfig,
					},
				})

				result, err := adapter.EnsureNudgePipelineRunsExist()
				Expect(err).NotTo(HaveOccurred())
				Expect(result.CancelRequest).To(BeFalse())

				Eventually(func(g Gomega) {
					nudgePLRList := &tektonv1.PipelineRunList{}
					g.Expect(k8sClient.List(ctx, nudgePLRList, client.InNamespace("default"),
						client.MatchingLabels{tektonconsts.NudgeTypeLabel: tektonconsts.NudgePipelineRunTypeValue})).To(Succeed())
					g.Expect(nudgePLRList.Items).To(HaveLen(1))

					nudgePLR := &nudgePLRList.Items[0]
					g.Expect(nudgePLR.Spec.Status).To(BeEmpty(), "IS must not set spec.status, which tekton-kueue owns")
					nudgeSecret := &corev1.Secret{}
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(nudgePLR), nudgeSecret)).To(Succeed())
					expectNudgeOwnerRef(nudgeSecret, nudgePLR)
					nudgeConfigMap := &corev1.ConfigMap{}
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(nudgePLR), nudgeConfigMap)).To(Succeed())
					expectNudgeOwnerRef(nudgeConfigMap, nudgePLR)

					updatedPLR := &tektonv1.PipelineRun{}
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(buildPipelineRun), updatedPLR)).To(Succeed())
					g.Expect(updatedPLR.Annotations[tektonconsts.NudgeProcessedAnnotation]).To(Equal(hasComp2.Name))
				}, time.Second*5).Should(Succeed())
			})

			It("adopts a pending Renovate PLR left by an earlier attempt and leaves it pending", func() {
				pushPLR := makePushPLR()

				originalImage := hasComp.Spec.ContainerImage
				hasComp.Spec.ContainerImage = SampleImageWithoutDigest + ":latest"
				Expect(k8sClient.Update(ctx, hasComp)).To(Succeed())
				DeferCleanup(func() {
					hasComp.Spec.ContainerImage = originalImage
					_ = k8sClient.Update(ctx, hasComp)
				})

				// An earlier attempt created the PipelineRun and stopped before creating its support
				// objects, or tekton-kueue still holds it pending. The retry must adopt that object
				// and give the support objects an owner reference to it, rather than creating a
				// second PipelineRun. It must not clear spec.status: tekton-kueue owns that field.
				pendingName := nudging.NudgePipelineRunNameForBuild(pushPLR)
				pending := &tektonv1.PipelineRun{
					ObjectMeta: metav1.ObjectMeta{
						Name:      pendingName,
						Namespace: "default",
						Labels:    map[string]string{tektonconsts.NudgeTypeLabel: tektonconsts.NudgePipelineRunTypeValue},
					},
					Spec: tektonv1.PipelineRunSpec{Status: tektonv1.PipelineRunSpecStatusPending},
				}
				Expect(k8sClient.Create(ctx, pending)).To(Succeed())
				// The suite's client reads through the informer cache, which lags the create.
				var pendingUID types.UID
				Eventually(func(g Gomega) {
					stored := &tektonv1.PipelineRun{}
					g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: pendingName, Namespace: "default"}, stored)).To(Succeed())
					pendingUID = stored.UID
				}, time.Second*5).Should(Succeed())

				nudgeConfig := nudgeConfigForTarget(nil)

				waitForCachedNudgeInputs()

				adapter = NewAdapter(ctx, pushPLR, hasComp.Name, &[]v1beta2.ComponentGroup{*hasCompGroup}, logger, loader.NewMockLoader(), k8sClient)
				adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
					{
						ContextKey: loader.NudgeConfigContextKey,
						Resource:   nudgeConfig,
					},
				})

				result, err := adapter.EnsureNudgePipelineRunsExist()
				Expect(err).NotTo(HaveOccurred())
				Expect(result.CancelRequest).To(BeFalse())

				Eventually(func(g Gomega) {
					nudgePLRList := &tektonv1.PipelineRunList{}
					g.Expect(k8sClient.List(ctx, nudgePLRList, client.InNamespace("default"),
						client.MatchingLabels{tektonconsts.NudgeTypeLabel: tektonconsts.NudgePipelineRunTypeValue})).To(Succeed())
					g.Expect(nudgePLRList.Items).To(HaveLen(1))

					nudgePLR := &nudgePLRList.Items[0]
					g.Expect(nudgePLR.Name).To(Equal(pendingName))
					g.Expect(nudgePLR.UID).To(Equal(pendingUID))
					g.Expect(nudgePLR.IsPending()).To(BeTrue(), "IS must leave spec.status to tekton-kueue")

					nudgeSecret := &corev1.Secret{}
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(nudgePLR), nudgeSecret)).To(Succeed())
					expectNudgeOwnerRef(nudgeSecret, nudgePLR)
				}, time.Second*5).Should(Succeed())
			})

			Describe("handleNudgeCreateFailure", func() {
				failureAdapter := func(plr *tektonv1.PipelineRun) *Adapter {
					a := NewAdapter(ctx, plr, hasComp.Name, &[]v1beta2.ComponentGroup{*hasCompGroup}, logger, loader.NewMockLoader(), k8sClient)
					a.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
						{ContextKey: loader.GetPipelineRunContextKey, Resource: plr},
					})
					return a
				}

				// freshBuildPLR returns the build PipelineRun as stored, with the nudge finalizer on it.
				freshBuildPLR := func() *tektonv1.PipelineRun {
					plr := &tektonv1.PipelineRun{}
					Eventually(func() error {
						return k8sClient.Get(ctx, client.ObjectKeyFromObject(buildPipelineRun), plr)
					}, time.Second*5).Should(Succeed())
					Expect(helpers.AddFinalizerToPipelineRun(ctx, k8sClient, logger, plr, helpers.NudgePipelineRunFinalizer)).To(Succeed())
					// A finalizer left behind would keep the PipelineRun Terminating into the next spec.
					// The client reads through the informer cache, so retry until the stored object
					// no longer carries the finalizer.
					DeferCleanup(func() {
						Eventually(func(g Gomega) {
							latest := &tektonv1.PipelineRun{}
							if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(plr), latest); k8serrors.IsNotFound(err) {
								return
							} else {
								g.Expect(err).NotTo(HaveOccurred())
							}
							g.Expect(helpers.RemoveFinalizerFromPipelineRun(ctx, k8sClient, logger, latest, helpers.NudgePipelineRunFinalizer)).To(Succeed())
							g.Expect(controllerutil.ContainsFinalizer(latest, helpers.NudgePipelineRunFinalizer)).To(BeFalse())
						}, time.Second*10).Should(Succeed())
					})
					return plr
				}

				It("counts the failed attempt, warns and requeues with a growing delay", func() {
					plr := freshBuildPLR()
					a := failureAdapter(plr)

					result, err := a.handleNudgeCreateFailure(errors.New("exceeded quota"))
					Expect(err).NotTo(HaveOccurred())
					Expect(result.RequeueRequest).To(BeTrue())
					Expect(result.RequeueDelay).To(Equal(nudgeCreateRetryDelay))
					Expect(plr.Annotations[tektonconsts.NudgeCreateFailuresAnnotation]).To(Equal("1"))
					Expect(plr.Annotations).NotTo(HaveKey(tektonconsts.NudgeProcessedAnnotation))
					Expect(controllerutil.ContainsFinalizer(plr, helpers.NudgePipelineRunFinalizer)).To(BeTrue())

					result, err = a.handleNudgeCreateFailure(errors.New("exceeded quota"))
					Expect(err).NotTo(HaveOccurred())
					Expect(plr.Annotations[tektonconsts.NudgeCreateFailuresAnnotation]).To(Equal("2"))
					Expect(result.RequeueDelay).To(Equal(2 * nudgeCreateRetryDelay))
				})

				It("returns an error when the failed attempt cannot be recorded on the build PipelineRun", func() {
					missing := buildPipelineRun.DeepCopy()
					missing.Name = "build-plr-not-in-cluster"
					missing.ResourceVersion = ""
					a := failureAdapter(missing)

					_, err := a.handleNudgeCreateFailure(errors.New("exceeded quota"))
					Expect(err).To(HaveOccurred())
				})

				It("returns an error when giving up cannot release the finalizer", func() {
					plr := freshBuildPLR()
					Expect(tekton.AnnotateBuildPipelineRun(ctx, plr, tektonconsts.NudgeCreateFailuresAnnotation,
						strconv.Itoa(tektonconsts.NudgeMaxCreateAttempts-1), k8sClient)).To(Succeed())
					a := NewAdapter(ctx, plr, hasComp.Name, &[]v1beta2.ComponentGroup{*hasCompGroup}, logger, loader.NewMockLoader(), k8sClient)
					a.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
						{ContextKey: loader.GetPipelineRunContextKey, Err: errors.New("injected read failure")},
					})

					_, err := a.handleNudgeCreateFailure(errors.New("exceeded quota"))
					Expect(err).To(MatchError(ContainSubstring("injected read failure")))
				})

				It("gives up after the last attempt: marks the build PipelineRun processed and releases the finalizer", func() {
					plr := freshBuildPLR()
					Expect(tekton.AnnotateBuildPipelineRun(ctx, plr, tektonconsts.NudgeCreateFailuresAnnotation,
						strconv.Itoa(tektonconsts.NudgeMaxCreateAttempts-1), k8sClient)).To(Succeed())
					a := failureAdapter(plr)

					result, err := a.handleNudgeCreateFailure(errors.New("exceeded quota"))
					Expect(err).NotTo(HaveOccurred())
					Expect(result.RequeueRequest).To(BeFalse())
					Expect(result.CancelRequest).To(BeFalse())
					Expect(plr.Annotations[tektonconsts.NudgeCreateFailuresAnnotation]).To(Equal(strconv.Itoa(tektonconsts.NudgeMaxCreateAttempts)))
					Expect(plr.Annotations[tektonconsts.NudgeProcessedAnnotation]).To(Equal(tektonconsts.NudgeSkipCreateFailed))
					Expect(controllerutil.ContainsFinalizer(plr, helpers.NudgePipelineRunFinalizer)).To(BeFalse())
				})
			})

			It("counts a failed attempt and retries later when the nudge PLR was cancelled", func() {
				pushPLR := makePushPLR()

				originalImage := hasComp.Spec.ContainerImage
				hasComp.Spec.ContainerImage = SampleImageWithoutDigest + ":latest"
				Expect(k8sClient.Update(ctx, hasComp)).To(Succeed())
				DeferCleanup(func() {
					hasComp.Spec.ContainerImage = originalImage
					_ = k8sClient.Update(ctx, hasComp)
				})

				// The nudge PipelineRun of an earlier attempt was cancelled. It must not be adopted as
				// a success: the attempt is counted and the retry is scheduled.
				cancelledName := nudging.NudgePipelineRunNameForBuild(pushPLR)
				cancelled := &tektonv1.PipelineRun{
					ObjectMeta: metav1.ObjectMeta{
						Name:      cancelledName,
						Namespace: "default",
						Labels:    map[string]string{tektonconsts.NudgeTypeLabel: tektonconsts.NudgePipelineRunTypeValue},
					},
					Spec: tektonv1.PipelineRunSpec{Status: tektonv1.PipelineRunSpecStatusCancelled},
				}
				Expect(k8sClient.Create(ctx, cancelled)).To(Succeed())
				Eventually(func() error {
					return k8sClient.Get(ctx, types.NamespacedName{Name: cancelledName, Namespace: "default"}, &tektonv1.PipelineRun{})
				}, time.Second*5).Should(Succeed())
				DeferCleanup(func() {
					_ = k8sClient.Delete(ctx, cancelled)
					Eventually(func(g Gomega) {
						latest := &tektonv1.PipelineRun{}
						if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(buildPipelineRun), latest); err == nil {
							g.Expect(helpers.RemoveFinalizerFromPipelineRun(ctx, k8sClient, logger, latest, helpers.NudgePipelineRunFinalizer)).To(Succeed())
							g.Expect(controllerutil.ContainsFinalizer(latest, helpers.NudgePipelineRunFinalizer)).To(BeFalse())
						}
					}, time.Second*10).Should(Succeed())
				})

				nudgeConfig := nudgeConfigForTarget(nil)
				waitForCachedNudgeInputs()

				adapter = NewAdapter(ctx, pushPLR, hasComp.Name, &[]v1beta2.ComponentGroup{*hasCompGroup}, logger, loader.NewMockLoader(), k8sClient)
				adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
					{ContextKey: loader.NudgeConfigContextKey, Resource: nudgeConfig},
				})

				result, err := adapter.EnsureNudgePipelineRunsExist()
				Expect(err).NotTo(HaveOccurred())
				Expect(result.RequeueRequest).To(BeTrue())
				Expect(result.RequeueDelay).To(Equal(nudgeCreateRetryDelay))
				Eventually(func(g Gomega) {
					stored := &tektonv1.PipelineRun{}
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(buildPipelineRun), stored)).To(Succeed())
					g.Expect(stored.Annotations[tektonconsts.NudgeCreateFailuresAnnotation]).To(Equal("1"))
					g.Expect(stored.Annotations).NotTo(HaveKey(tektonconsts.NudgeProcessedAnnotation))
				}, time.Second*5).Should(Succeed())
			})

			It("adds ReleasePlanAdmission distribution repositories to the Renovate config", func() {
				pushPLR := makePushPLR()

				originalImage := hasComp.Spec.ContainerImage
				hasComp.Spec.ContainerImage = SampleImageWithoutDigest + ":latest"
				Expect(k8sClient.Update(ctx, hasComp)).To(Succeed())
				DeferCleanup(func() {
					hasComp.Spec.ContainerImage = originalImage
					_ = k8sClient.Update(ctx, hasComp)
				})

				nudgeConfig := nudgeConfigForTarget(nil)

				distributionRepository := "registry.redhat.io/rhel10/bootc-rhel10-operator"
				mappingData, err := json.Marshal(map[string]interface{}{
					"mapping": map[string]interface{}{
						"components": []map[string]interface{}{
							{
								"name":         hasComp.Name,
								"repositories": []map[string]string{{"url": distributionRepository}},
							},
						},
					},
				})
				Expect(err).NotTo(HaveOccurred())

				releasePlanAdmission := releasev1alpha1.ReleasePlanAdmission{
					ObjectMeta: metav1.ObjectMeta{Name: "nudge-distribution-rpa", Namespace: "default"},
					Spec: releasev1alpha1.ReleasePlanAdmissionSpec{
						Origin: "default",
						Data:   &runtime.RawExtension{Raw: mappingData},
					},
				}

				waitForCachedNudgeInputs()

				adapter = NewAdapter(ctx, pushPLR, hasComp.Name, &[]v1beta2.ComponentGroup{*hasCompGroup}, logger, loader.NewMockLoader(), k8sClient)
				adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
					{
						ContextKey: loader.NudgeConfigContextKey,
						Resource:   nudgeConfig,
					},
					{
						ContextKey: loader.ReleasePlanAdmissionsContextKey,
						Resource:   []releasev1alpha1.ReleasePlanAdmission{releasePlanAdmission},
					},
				})

				result, err := adapter.EnsureNudgePipelineRunsExist()
				Expect(err).NotTo(HaveOccurred())
				Expect(result.CancelRequest).To(BeFalse())

				Eventually(func(g Gomega) {
					nudgePLRList := &tektonv1.PipelineRunList{}
					g.Expect(k8sClient.List(ctx, nudgePLRList, client.InNamespace("default"),
						client.MatchingLabels{tektonconsts.NudgeTypeLabel: tektonconsts.NudgePipelineRunTypeValue})).To(Succeed())
					g.Expect(nudgePLRList.Items).To(HaveLen(1))

					nudgeConfigMap := &corev1.ConfigMap{}
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(&nudgePLRList.Items[0]), nudgeConfigMap)).To(Succeed())
					g.Expect(nudgeConfigMap.Data).To(HaveLen(1))

					var renovateConfig nudging.RenovateConfig
					for _, configData := range nudgeConfigMap.Data {
						g.Expect(json.Unmarshal([]byte(configData), &renovateConfig)).To(Succeed())
					}

					g.Expect(renovateConfig.RegistryAliases).To(HaveKey(distributionRepository))
					g.Expect(renovateConfig.CustomManagers).To(HaveLen(1))
					g.Expect(renovateConfig.CustomManagers[0].MatchStrings).To(ContainElement(
						regexp.QuoteMeta(distributionRepository) + `(:.*)?@(?<currentDigest>sha256:[a-f0-9]+)`))
				}, time.Second*5).Should(Succeed())
			})

			It("requeues when the ReleasePlanAdmission lookup fails", func() {
				pushPLR := makePushPLR()

				originalImage := hasComp.Spec.ContainerImage
				hasComp.Spec.ContainerImage = SampleImageWithoutDigest + ":latest"
				Expect(k8sClient.Update(ctx, hasComp)).To(Succeed())
				DeferCleanup(func() {
					hasComp.Spec.ContainerImage = originalImage
					_ = k8sClient.Update(ctx, hasComp)
				})

				nudgeConfig := nudgeConfigForTarget(nil)
				waitForCachedNudgeInputs()

				adapter = NewAdapter(ctx, pushPLR, hasComp.Name, &[]v1beta2.ComponentGroup{*hasCompGroup}, logger, loader.NewMockLoader(), k8sClient)
				adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
					{
						ContextKey: loader.NudgeConfigContextKey,
						Resource:   nudgeConfig,
					},
					{
						ContextKey: loader.ReleasePlanAdmissionsContextKey,
						Err:        fmt.Errorf("transient API error"),
					},
				})

				result, err := adapter.EnsureNudgePipelineRunsExist()
				Expect(err).To(HaveOccurred())
				Expect(result.RequeueRequest).To(BeTrue())
			})
		})

		Context("when checking NudgeConfig for stale Component references", func() {
			var nudgeConfig *konfluxv1beta2.NudgeConfig

			BeforeEach(func() {
				nudgeConfig = &konfluxv1beta2.NudgeConfig{
					ObjectMeta: metav1.ObjectMeta{
						Name:      konfluxv1beta2.NudgeConfigSingletonName,
						Namespace: "default",
					},
					Spec: konfluxv1beta2.NudgeConfigSpec{
						Nudges: []konfluxv1beta2.NudgeRelationship{
							{From: konfluxv1beta2.ComponentVersion{Component: "other-component"}, To: konfluxv1beta2.ComponentVersion{Component: "ghost-component"}, Mode: konfluxv1beta2.NudgeModeImmediate},
						},
					},
				}
				Expect(k8sClient.Create(ctx, nudgeConfig)).Should(Succeed())
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(nudgeConfig), nudgeConfig)).To(Succeed())
				}, time.Second*5).Should(Succeed())
			})

			AfterEach(func() {
				err := k8sClient.Delete(ctx, nudgeConfig)
				Expect(err == nil || k8serrors.IsNotFound(err)).To(BeTrue())
			})

			It("sets StaleReferences to True for orphaned references before continuing with no-matching-edges", func() {
				pushPLR := makePushPLR()
				adapter = NewAdapter(ctx, pushPLR, hasComp.Name, &[]konfluxv1beta2.ComponentGroup{*hasCompGroup}, logger, loader.NewMockLoader(), k8sClient)
				adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
					{
						ContextKey: loader.NudgeConfigContextKey,
						Resource:   nudgeConfig,
					},
					{
						ContextKey: loader.NamespaceComponentsContextKey,
						Resource: []applicationapiv1alpha1.Component{
							*hasComp,
						},
					},
				})

				result, err := adapter.EnsureNudgePipelineRunsExist()
				Expect(err).NotTo(HaveOccurred())
				Expect(result.CancelRequest).To(BeFalse())
				Expect(result.RequeueRequest).To(BeFalse())

				Eventually(func(g Gomega) {
					updated := &konfluxv1beta2.NudgeConfig{}
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(nudgeConfig), updated)).To(Succeed())
					cond := meta.FindStatusCondition(updated.Status.Conditions, helpers.StaleReferencesStatusCondition)
					g.Expect(cond).NotTo(BeNil())
					g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
					g.Expect(cond.Reason).To(Equal(helpers.StaleReferencesDetectedReason))
					g.Expect(cond.Message).To(ContainSubstring("missing 'from' component(s): other-component"))
					g.Expect(cond.Message).To(ContainSubstring("missing 'to' component(s): ghost-component"))
					g.Expect(updated.Status.MissingReferences).NotTo(BeNil())
					g.Expect(updated.Status.MissingReferences.From).To(Equal([]string{"other-component"}))
					g.Expect(updated.Status.MissingReferences.To).To(Equal([]string{"ghost-component"}))
				}, time.Second*5).Should(Succeed())

				Eventually(func(g Gomega) {
					updatedPLR := &tektonv1.PipelineRun{}
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(buildPipelineRun), updatedPLR)).To(Succeed())
					g.Expect(updatedPLR.Annotations[tektonconsts.NudgeProcessedAnnotation]).To(Equal("no-matching-edges"))
				}, time.Second*5).Should(Succeed())
			})

			It("continues processing when the stale-references status update fails", func() {
				pushPLR := makePushPLR()
				Expect(k8sClient.Delete(ctx, nudgeConfig)).Should(Succeed())
				Eventually(func() bool {
					err := k8sClient.Get(ctx, client.ObjectKeyFromObject(nudgeConfig), &konfluxv1beta2.NudgeConfig{})
					return k8serrors.IsNotFound(err)
				}, time.Second*5).Should(BeTrue())

				adapter = NewAdapter(ctx, pushPLR, hasComp.Name, &[]konfluxv1beta2.ComponentGroup{*hasCompGroup}, logger, loader.NewMockLoader(), k8sClient)
				adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
					{
						ContextKey: loader.NudgeConfigContextKey,
						Resource:   nudgeConfig,
					},
					{
						ContextKey: loader.NamespaceComponentsContextKey,
						Resource: []applicationapiv1alpha1.Component{
							*hasComp,
						},
					},
				})

				result, err := adapter.EnsureNudgePipelineRunsExist()
				Expect(err).NotTo(HaveOccurred())
				Expect(result.CancelRequest).To(BeFalse())
				Expect(result.RequeueRequest).To(BeFalse())

				Eventually(func(g Gomega) {
					updatedPLR := &tektonv1.PipelineRun{}
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(buildPipelineRun), updatedPLR)).To(Succeed())
					g.Expect(updatedPLR.Annotations[tektonconsts.NudgeProcessedAnnotation]).To(Equal("no-matching-edges"))
				}, time.Second*5).Should(Succeed())
			})
		})
	})

	When("updateNudgeConfigStatus is called", func() {
		var nudgeConfig *konfluxv1beta2.NudgeConfig

		BeforeEach(func() {
			nudgeConfig = &konfluxv1beta2.NudgeConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name:      konfluxv1beta2.NudgeConfigSingletonName,
					Namespace: "default",
				},
				Spec: konfluxv1beta2.NudgeConfigSpec{
					Nudges: []konfluxv1beta2.NudgeRelationship{
						{From: konfluxv1beta2.ComponentVersion{Component: hasComp.Name}, To: konfluxv1beta2.ComponentVersion{Component: hasComp2.Name}, Mode: konfluxv1beta2.NudgeModeImmediate},
					},
				},
			}
			Expect(k8sClient.Create(ctx, nudgeConfig)).Should(Succeed())
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(nudgeConfig), nudgeConfig)).To(Succeed())
			}, time.Second*5).Should(Succeed())

			adapter = NewAdapter(ctx, buildPipelineRun, hasComp.Name, &[]konfluxv1beta2.ComponentGroup{*hasCompGroup}, logger, loader.NewMockLoader(), k8sClient)
		})

		AfterEach(func() {
			err := k8sClient.Delete(ctx, nudgeConfig)
			Expect(err == nil || k8serrors.IsNotFound(err)).To(BeTrue())
		})

		It("sets the initial condition when NudgeConfig has no nudge relationships and no stale references status condition", func() {
			nudgeConfig.Spec.Nudges = nil
			Expect(adapter.updateNudgeConfigStatus(nudgeConfig, "default")).To(Succeed())

			Eventually(func(g Gomega) {
				updated := &konfluxv1beta2.NudgeConfig{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(nudgeConfig), updated)).To(Succeed())
				cond := meta.FindStatusCondition(updated.Status.Conditions, helpers.StaleReferencesStatusCondition)
				g.Expect(cond).NotTo(BeNil())
				g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(cond.Reason).To(Equal(helpers.NoStaleReferencesReason))
			}, time.Second*5).Should(Succeed())
		})

		It("returns nil when NudgeConfig has no nudge relationships and already has the stale references status condition", func() {
			nudgeConfig.Spec.Nudges = nil

			meta.SetStatusCondition(&nudgeConfig.Status.Conditions, metav1.Condition{
				Type:    helpers.StaleReferencesStatusCondition,
				Status:  metav1.ConditionFalse,
				Reason:  helpers.NoStaleReferencesReason,
				Message: "All Components referenced in the NudgeConfig are present, no stale references found.",
			})

			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
				{
					ContextKey: loader.NamespaceComponentsContextKey,
					Err:        fmt.Errorf("list components failed"),
				},
			})
			Expect(adapter.updateNudgeConfigStatus(nudgeConfig, "default")).To(Succeed())
		})

		It("sets the StaleReferences condition to ConditionTrue when orphaned references exist", func() {
			nudgeConfig.Spec.Nudges = []konfluxv1beta2.NudgeRelationship{
				{From: konfluxv1beta2.ComponentVersion{Component: hasComp.Name}, To: konfluxv1beta2.ComponentVersion{Component: "missing-component"}, Mode: konfluxv1beta2.NudgeModeImmediate},
			}
			Expect(k8sClient.Update(ctx, nudgeConfig)).Should(Succeed())
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(nudgeConfig), nudgeConfig)).To(Succeed())
				nudge := nudgeConfig.Spec.Nudges[0]
				g.Expect(nudge.To.String()).To(Equal("missing-component"))
			}, time.Second*5).Should(Succeed())

			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
				{
					ContextKey: loader.NamespaceComponentsContextKey,
					Resource: []applicationapiv1alpha1.Component{
						*hasComp,
					},
				},
			})
			Expect(adapter.updateNudgeConfigStatus(nudgeConfig, "default")).To(Succeed())

			Eventually(func(g Gomega) {
				updated := &konfluxv1beta2.NudgeConfig{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(nudgeConfig), updated)).To(Succeed())
				cond := meta.FindStatusCondition(updated.Status.Conditions, helpers.StaleReferencesStatusCondition)
				g.Expect(cond).NotTo(BeNil())
				g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
				g.Expect(cond.Reason).To(Equal(helpers.StaleReferencesDetectedReason))
				g.Expect(cond.Message).To(ContainSubstring("missing 'to' component(s): missing-component"))
				g.Expect(updated.Status.MissingReferences).NotTo(BeNil())
				g.Expect(updated.Status.MissingReferences.From).To(BeEmpty())
				g.Expect(updated.Status.MissingReferences.To).To(Equal([]string{"missing-component"}))
			}, time.Second*5).Should(Succeed())
		})

		It("sets the StaleReferences condition to ConditionFalse when all references are valid", func() {
			meta.SetStatusCondition(&nudgeConfig.Status.Conditions, metav1.Condition{
				Type:    helpers.StaleReferencesStatusCondition,
				Status:  metav1.ConditionTrue,
				Reason:  "StaleReferences",
				Message: "previously stale",
			})
			Expect(k8sClient.Status().Update(ctx, nudgeConfig)).Should(Succeed())
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(nudgeConfig), nudgeConfig)).To(Succeed())
				cond := meta.FindStatusCondition(nudgeConfig.Status.Conditions, helpers.StaleReferencesStatusCondition)
				g.Expect(cond).NotTo(BeNil())
				g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
			}, time.Second*5).Should(Succeed())

			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
				{
					ContextKey: loader.NamespaceComponentsContextKey,
					Resource: []applicationapiv1alpha1.Component{
						*hasComp,
						*hasComp2,
					},
				},
			})
			Expect(adapter.updateNudgeConfigStatus(nudgeConfig, "default")).To(Succeed())

			Eventually(func(g Gomega) {
				updated := &konfluxv1beta2.NudgeConfig{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(nudgeConfig), updated)).To(Succeed())
				cond := meta.FindStatusCondition(updated.Status.Conditions, helpers.StaleReferencesStatusCondition)
				g.Expect(cond).NotTo(BeNil())
				g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(cond.Reason).To(Equal(helpers.NoStaleReferencesReason))
				g.Expect(cond.Message).To(Equal("All Components referenced in the NudgeConfig are present, no stale references found."))
				g.Expect(updated.Status.MissingReferences).To(BeNil())
			}, time.Second*5).Should(Succeed())
		})

		It("returns an error when listing Components fails", func() {
			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
				{
					ContextKey: loader.NamespaceComponentsContextKey,
					Err:        fmt.Errorf("list components failed"),
				},
			})
			err := adapter.updateNudgeConfigStatus(nudgeConfig, "default")
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring(`failed to list Components in namespace "default"`))
		})

		It("persists BatchDefaultsSupported when listing Components fails", func() {
			nudgeConfig.Spec.BatchDefaults = &konfluxv1beta2.BatchDefaults{}
			Expect(k8sClient.Update(ctx, nudgeConfig)).Should(Succeed())

			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
				{
					ContextKey: loader.NamespaceComponentsContextKey,
					Err:        fmt.Errorf("list components failed"),
				},
			})
			err := adapter.updateNudgeConfigStatus(nudgeConfig, "default")
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring(`failed to list Components in namespace "default"`))

			Eventually(func(g Gomega) {
				updated := &konfluxv1beta2.NudgeConfig{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(nudgeConfig), updated)).To(Succeed())
				cond := meta.FindStatusCondition(updated.Status.Conditions, helpers.BatchDefaultsSupportedStatusCondition)
				g.Expect(cond).NotTo(BeNil())
				g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(cond.Reason).To(Equal(helpers.BatchDefaultsNotImplementedReason))
			}, time.Second*5).Should(Succeed())
		})

		It("returns an error when the status patch fails", func() {
			Expect(k8sClient.Delete(ctx, nudgeConfig)).Should(Succeed())
			Eventually(func() bool {
				err := k8sClient.Get(ctx, client.ObjectKeyFromObject(nudgeConfig), &konfluxv1beta2.NudgeConfig{})
				return k8serrors.IsNotFound(err)
			}, time.Second*5).Should(BeTrue())

			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
				{
					ContextKey: loader.NamespaceComponentsContextKey,
					Resource: []applicationapiv1alpha1.Component{
						*hasComp,
					},
				},
			})
			nudgeConfig.Spec.Nudges = []konfluxv1beta2.NudgeRelationship{
				{From: konfluxv1beta2.ComponentVersion{Component: hasComp.Name}, To: konfluxv1beta2.ComponentVersion{Component: "missing-component"}, Mode: konfluxv1beta2.NudgeModeImmediate},
			}
			err := adapter.updateNudgeConfigStatus(nudgeConfig, "default")
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("failed to patch nudge config status"))
		})

		It("sets BatchDefaultsSupported to False when spec.batchDefaults is configured", func() {
			nudgeConfig.Spec.BatchDefaults = &konfluxv1beta2.BatchDefaults{}
			Expect(k8sClient.Update(ctx, nudgeConfig)).Should(Succeed())

			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
				{
					ContextKey: loader.NamespaceComponentsContextKey,
					Resource: []applicationapiv1alpha1.Component{
						*hasComp,
						*hasComp2,
					},
				},
			})
			Expect(adapter.updateNudgeConfigStatus(nudgeConfig, "default")).To(Succeed())

			Eventually(func(g Gomega) {
				updated := &konfluxv1beta2.NudgeConfig{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(nudgeConfig), updated)).To(Succeed())
				cond := meta.FindStatusCondition(updated.Status.Conditions, helpers.BatchDefaultsSupportedStatusCondition)
				g.Expect(cond).NotTo(BeNil())
				g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(cond.Reason).To(Equal(helpers.BatchDefaultsNotImplementedReason))
			}, time.Second*5).Should(Succeed())
		})
	})

	When("RecordFailedBatchedNudgeBuilds is called", func() {
		makeFailedPushPLR := func() *tektonv1.PipelineRun {
			plr := buildPipelineRun.DeepCopy()
			plr.Labels["pipelinesascode.tekton.dev/event-type"] = "push"
			delete(plr.Labels, "pipelinesascode.tekton.dev/pull-request")
			delete(plr.Annotations, tektonconsts.NudgeProcessedAnnotation)
			return plr
		}

		It("skips when PipelineRun is not a push event", func() {
			adapter = NewAdapter(ctx, buildPipelineRun, hasComp.Name, &[]v1beta2.ComponentGroup{*hasCompGroup}, logger, loader.NewMockLoader(), k8sClient)
			result, err := adapter.RecordFailedBatchedNudgeBuilds()
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueRequest).To(BeFalse())
		})

		It("skips when the build PipelineRun has not finished", func() {
			pushPLR := makeFailedPushPLR()
			pushPLR.Status.SetCondition(&apis.Condition{Type: apis.ConditionSucceeded, Status: "Unknown"})
			adapter = NewAdapter(ctx, pushPLR, hasComp.Name, &[]v1beta2.ComponentGroup{*hasCompGroup}, logger, loader.NewMockLoader(), k8sClient)
			result, err := adapter.RecordFailedBatchedNudgeBuilds()
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueRequest).To(BeFalse())
		})

		It("skips when the build PipelineRun succeeded", func() {
			pushPLR := makeFailedPushPLR()
			adapter = NewAdapter(ctx, pushPLR, hasComp.Name, &[]v1beta2.ComponentGroup{*hasCompGroup}, logger, loader.NewMockLoader(), k8sClient)
			result, err := adapter.RecordFailedBatchedNudgeBuilds()
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueRequest).To(BeFalse())
		})

		It("requeues when NudgeConfig load fails with a transient error", func() {
			pushPLR := makeFailedPushPLR()
			pushPLR.Status = tektonv1.PipelineRunStatus{
				Status: v1.Status{
					Conditions: v1.Conditions{{Type: apis.ConditionSucceeded, Status: "False", Reason: "Failed"}},
				},
				PipelineRunStatusFields: tektonv1.PipelineRunStatusFields{
					CompletionTime: &metav1.Time{Time: time.Now()},
				},
			}
			adapter = NewAdapter(ctx, pushPLR, hasComp.Name, &[]v1beta2.ComponentGroup{*hasCompGroup}, logger, loader.NewMockLoader(), k8sClient)
			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
				{ContextKey: loader.NudgeConfigContextKey, Err: fmt.Errorf("transient API error")},
			})
			result, err := adapter.RecordFailedBatchedNudgeBuilds()
			Expect(err).To(HaveOccurred())
			Expect(result.RequeueRequest).To(BeTrue())
		})

		It("skips non-batched nudge targets without updating NudgeConfig status", func() {
			pushPLR := makeFailedPushPLR()
			pushPLR.Status = tektonv1.PipelineRunStatus{
				Status: v1.Status{
					Conditions: v1.Conditions{{Type: apis.ConditionSucceeded, Status: "False", Reason: "Failed"}},
				},
				PipelineRunStatusFields: tektonv1.PipelineRunStatusFields{
					CompletionTime: &metav1.Time{Time: time.Now()},
				},
			}

			nudgeConfig := &v1beta2.NudgeConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name:      v1beta2.NudgeConfigSingletonName,
					Namespace: "default",
				},
				Spec: v1beta2.NudgeConfigSpec{
					Nudges: []v1beta2.NudgeRelationship{
						{
							From: v1beta2.ComponentVersion{Component: hasComp.Name},
							To:   v1beta2.ComponentVersion{Component: hasComp2.Name},
							Mode: v1beta2.NudgeModeImmediate,
						},
					},
					TargetConfig: []v1beta2.TargetConfig{
						{Target: hasComp2.Name},
					},
				},
			}
			Expect(k8sClient.Create(ctx, nudgeConfig)).To(Succeed())
			defer func() {
				_ = k8sClient.Delete(ctx, nudgeConfig)
			}()
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(nudgeConfig), &v1beta2.NudgeConfig{})).To(Succeed())
			}, time.Second*5).Should(Succeed())

			adapter = NewAdapter(ctx, pushPLR, hasComp.Name, &[]v1beta2.ComponentGroup{*hasCompGroup}, logger, loader.NewMockLoader(), k8sClient)
			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
				{ContextKey: loader.NudgeConfigContextKey, Resource: nudgeConfig},
			})

			result, err := adapter.RecordFailedBatchedNudgeBuilds()
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueRequest).To(BeFalse())

			updatedNC := &v1beta2.NudgeConfig{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(nudgeConfig), updatedNC)).To(Succeed())
			Expect(updatedNC.Status.ActiveBatches).To(BeEmpty())
			Expect(meta.FindStatusCondition(updatedNC.Status.Conditions, v1beta2.NudgeConfigConditionBatchBlocked)).To(BeNil())
		})

		It("records failed builds against batched nudge targets", func() {
			pushPLR := makeFailedPushPLR()
			// Keep pushPLR's real server-backed name/resourceVersion (inherited from the
			// buildPipelineRun fixture) so the finalizer add/remove and annotation Patch
			// calls below operate against a real object, mirroring production behavior.
			pushPLR.Status = tektonv1.PipelineRunStatus{
				Status: v1.Status{
					Conditions: v1.Conditions{
						{
							Type:   apis.ConditionSucceeded,
							Status: "False",
							Reason: "Failed",
						},
					},
				},
				PipelineRunStatusFields: tektonv1.PipelineRunStatusFields{
					CompletionTime: &metav1.Time{Time: time.Now()},
				},
			}

			nudgeConfig := &v1beta2.NudgeConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name:      v1beta2.NudgeConfigSingletonName,
					Namespace: "default",
				},
				Spec: v1beta2.NudgeConfigSpec{
					Nudges: []v1beta2.NudgeRelationship{
						{From: konfluxv1beta2.ComponentVersion{Component: hasComp.Name}, To: konfluxv1beta2.ComponentVersion{Component: hasComp2.Name}, Mode: v1beta2.NudgeModeImmediate},
					},
					TargetConfig: []v1beta2.TargetConfig{
						{Target: hasComp2.Name, BatchPolicy: &v1beta2.BatchPolicy{}},
					},
				},
			}
			Expect(k8sClient.Create(ctx, nudgeConfig)).To(Succeed())
			defer func() {
				_ = k8sClient.Delete(ctx, nudgeConfig)
			}()
			// Wait for the cached client's informer to observe the Create before relying on
			// Get-after-Create calls below (both the direct nudging.* call and the adapter's
			// own NudgeConfig re-reads inside RecordBuildForBatchedNudge's retry loop).
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(nudgeConfig), &v1beta2.NudgeConfig{})).To(Succeed())
			}, time.Second*5).Should(Succeed())

			Expect(tekton.IsPLRCreatedByPACPushEvent(pushPLR)).To(BeTrue())
			Expect(helpers.HasPipelineRunFinished(pushPLR)).To(BeTrue())
			Expect(helpers.HasPipelineRunSucceeded(pushPLR)).To(BeFalse())

			adapter = NewAdapter(ctx, pushPLR, hasComp.Name, &[]v1beta2.ComponentGroup{*hasCompGroup}, logger, loader.NewMockLoader(), k8sClient)
			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
				{ContextKey: loader.NudgeConfigContextKey, Resource: nudgeConfig},
			})

			result, err := adapter.RecordFailedBatchedNudgeBuilds()
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueRequest).To(BeFalse())

			updatedNC := &v1beta2.NudgeConfig{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(nudgeConfig), updatedNC)).To(Succeed())
			Expect(updatedNC.Status.ActiveBatches).To(HaveLen(1))
			Expect(updatedNC.Status.ActiveBatches[0].Target).To(Equal(hasComp2.Name))
			Expect(updatedNC.Status.ActiveBatches[0].Failed).To(HaveLen(1))
			Expect(updatedNC.Status.ActiveBatches[0].Failed[0].BuildPipelineRun).To(Equal(pushPLR.Name))
			Expect(updatedNC.Status.ActiveBatches[0].Phase).To(Equal(v1beta2.BatchPhaseBlocked))
			// The NudgeConfig controller synchronizes the BatchBlocked condition from
			// ActiveBatches; this adapter only records the failed build.

			// Write ordering: the nudge finalizer must be removed only once the
			// NudgeConfig status write and the processed annotation write both succeeded.
			Eventually(func(g Gomega) {
				updatedPLR := &tektonv1.PipelineRun{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pushPLR), updatedPLR)).To(Succeed())
				g.Expect(controllerutil.ContainsFinalizer(updatedPLR, helpers.NudgePipelineRunFinalizer)).To(BeFalse())
				g.Expect(updatedPLR.Annotations[tektonconsts.NudgeProcessedAnnotation]).To(Equal(hasComp2.Name))
			}, time.Second*5).Should(Succeed())
		})

		It("removes the stale nudge finalizer when a failed PLR is already annotated as nudge-processed", func() {
			pushPLR := makeFailedPushPLR()
			pushPLR.Annotations[tektonconsts.NudgeProcessedAnnotation] = hasComp2.Name
			controllerutil.AddFinalizer(pushPLR, helpers.NudgePipelineRunFinalizer)
			Expect(k8sClient.Update(ctx, pushPLR)).To(Succeed())

			adapter = NewAdapter(ctx, pushPLR, hasComp.Name, &[]v1beta2.ComponentGroup{*hasCompGroup}, logger, loader.NewMockLoader(), k8sClient)
			result, err := adapter.RecordFailedBatchedNudgeBuilds()
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueRequest).To(BeFalse())

			Eventually(func(g Gomega) {
				updatedPLR := &tektonv1.PipelineRun{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pushPLR), updatedPLR)).To(Succeed())
				g.Expect(controllerutil.ContainsFinalizer(updatedPLR, helpers.NudgePipelineRunFinalizer)).To(BeFalse())
			}, time.Second*5).Should(Succeed())
		})

		It("removes the stale nudge finalizer when a failed batched PLR is deleting", func() {
			deletingPLR := makeFailedPushPLR()
			deletingPLR.Name = "pipelinerun-nudge-failed-deleting-nonexistent"
			deletingPLR.ResourceVersion = "1"
			now := metav1.Now()
			deletingPLR.DeletionTimestamp = &now
			controllerutil.AddFinalizer(deletingPLR, helpers.NudgePipelineRunFinalizer)
			deletingPLR.Status = tektonv1.PipelineRunStatus{
				Status: v1.Status{
					Conditions: v1.Conditions{{Type: apis.ConditionSucceeded, Status: "False", Reason: "Failed"}},
				},
				PipelineRunStatusFields: tektonv1.PipelineRunStatusFields{
					CompletionTime: &metav1.Time{Time: time.Now()},
				},
			}

			adapter = NewAdapter(ctx, deletingPLR, hasComp.Name, &[]v1beta2.ComponentGroup{*hasCompGroup}, logger, loader.NewMockLoader(), k8sClient)
			result, err := adapter.RecordFailedBatchedNudgeBuilds()
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueRequest).To(BeFalse())
			Expect(controllerutil.ContainsFinalizer(deletingPLR, helpers.NudgePipelineRunFinalizer)).To(BeFalse())
		})
	})

	When("additional nudge adapter coverage", func() {
		AfterEach(func() {
			stored := &tektonv1.PipelineRun{}
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(buildPipelineRun), stored); err == nil {
				stored.Finalizers = nil
				_ = k8sClient.Update(ctx, stored)
			}
		})

		makePushPLR := func() *tektonv1.PipelineRun {
			plr := buildPipelineRun.DeepCopy()
			plr.Labels["pipelinesascode.tekton.dev/event-type"] = "push"
			delete(plr.Labels, "pipelinesascode.tekton.dev/pull-request")
			delete(plr.Annotations, tektonconsts.NudgeProcessedAnnotation)
			return plr
		}

		batchedNudgeConfig := func() *v1beta2.NudgeConfig {
			return &v1beta2.NudgeConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name:      v1beta2.NudgeConfigSingletonName,
					Namespace: "default",
				},
				Spec: v1beta2.NudgeConfigSpec{
					Nudges: []v1beta2.NudgeRelationship{
						{From: konfluxv1beta2.ComponentVersion{Component: hasComp.Name}, To: konfluxv1beta2.ComponentVersion{Component: hasComp2.Name}, Mode: v1beta2.NudgeModeImmediate},
					},
					TargetConfig: []v1beta2.TargetConfig{
						{Target: hasComp2.Name, BatchPolicy: &v1beta2.BatchPolicy{}},
					},
				},
			}
		}

		It("finalizeNudgeProcessedBuildPipelineRun annotates and removes the nudge finalizer", func() {
			pushPLR := makePushPLR()
			controllerutil.AddFinalizer(pushPLR, helpers.NudgePipelineRunFinalizer)
			Expect(k8sClient.Update(ctx, pushPLR)).To(Succeed())

			adapter = NewAdapter(ctx, pushPLR, hasComp.Name, &[]v1beta2.ComponentGroup{*hasCompGroup}, logger, loader.NewMockLoader(), k8sClient)
			Expect(adapter.finalizeNudgeProcessedBuildPipelineRun(hasComp2.Name)).To(Succeed())

			Eventually(func(g Gomega) {
				updatedPLR := &tektonv1.PipelineRun{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pushPLR), updatedPLR)).To(Succeed())
				g.Expect(updatedPLR.Annotations[tektonconsts.NudgeProcessedAnnotation]).To(Equal(hasComp2.Name))
				g.Expect(controllerutil.ContainsFinalizer(updatedPLR, helpers.NudgePipelineRunFinalizer)).To(BeFalse())
			}, time.Second*5).Should(Succeed())
		})

		It("continues when finalize returns NotFound after batched recording", func() {
			pushPLR := makePushPLR()
			nudgeConfig := batchedNudgeConfig()
			Expect(k8sClient.Create(ctx, nudgeConfig)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, nudgeConfig) }()
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(nudgeConfig), &v1beta2.NudgeConfig{})).To(Succeed())
			}, time.Second*5).Should(Succeed())

			countingLoader := &countingPipelineRunLoader{
				ObjectLoader: loader.NewMockLoader(),
				failAfter:    2,
				failErr:      k8serrors.NewNotFound(tektonv1.Resource("pipelineruns"), pushPLR.Name),
			}
			adapter = NewAdapter(ctx, pushPLR, hasComp.Name, &[]v1beta2.ComponentGroup{*hasCompGroup}, logger, countingLoader, k8sClient)
			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
				{ContextKey: loader.NudgeConfigContextKey, Resource: nudgeConfig},
			})

			result, err := adapter.EnsureNudgePipelineRunsExist()
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueRequest).To(BeFalse())
		})

		It("requeues when finalize returns a transient error after batched recording", func() {
			pushPLR := makePushPLR()
			nudgeConfig := batchedNudgeConfig()
			Expect(k8sClient.Create(ctx, nudgeConfig)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, nudgeConfig) }()
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(nudgeConfig), &v1beta2.NudgeConfig{})).To(Succeed())
			}, time.Second*5).Should(Succeed())

			countingLoader := &countingPipelineRunLoader{
				ObjectLoader: loader.NewMockLoader(),
				failAfter:    2,
				failErr:      fmt.Errorf("apiserver unavailable"),
			}
			adapter = NewAdapter(ctx, pushPLR, hasComp.Name, &[]v1beta2.ComponentGroup{*hasCompGroup}, logger, countingLoader, k8sClient)
			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
				{ContextKey: loader.NudgeConfigContextKey, Resource: nudgeConfig},
			})

			result, err := adapter.EnsureNudgePipelineRunsExist()
			Expect(err).To(HaveOccurred())
			Expect(result.RequeueRequest).To(BeTrue())
		})

		It("finalizeNudgeProcessedBuildPipelineRun returns when the build PLR is deleting", func() {
			pushPLR := makePushPLR()
			now := metav1.Now()
			pushPLR.DeletionTimestamp = &now
			adapter = NewAdapter(ctx, pushPLR, hasComp.Name, &[]v1beta2.ComponentGroup{*hasCompGroup}, logger, loader.NewMockLoader(), k8sClient)
			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
				{ContextKey: loader.GetPipelineRunContextKey, Resource: pushPLR},
			})

			Expect(adapter.finalizeNudgeProcessedBuildPipelineRun(hasComp2.Name)).To(Succeed())
		})

		It("finalizeNudgeProcessedBuildPipelineRun surfaces Get errors", func() {
			pushPLR := makePushPLR()
			pushPLR.Name = "finalize-missing-plr"
			adapter = NewAdapter(ctx, pushPLR, hasComp.Name, &[]v1beta2.ComponentGroup{*hasCompGroup}, logger, loader.NewMockLoader(), k8sClient)

			err := adapter.finalizeNudgeProcessedBuildPipelineRun(hasComp2.Name)
			Expect(err).To(HaveOccurred())
			Expect(k8serrors.IsNotFound(err)).To(BeTrue())
		})

		It("requeueForActiveNudgeBatches continues when the NudgeConfig cannot be refreshed", func() {
			adapter = createAdapter()
			missing := &v1beta2.NudgeConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name:      v1beta2.NudgeConfigSingletonName,
					Namespace: "default",
				},
			}
			result, err := adapter.requeueForActiveNudgeBatches(missing)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueRequest).To(BeFalse())
		})

		It("annotates no-credentials and removes the nudge finalizer when git targets cannot be resolved", func() {
			pushPLR := makePushPLR()
			nudgeConfig := &v1beta2.NudgeConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name:      v1beta2.NudgeConfigSingletonName,
					Namespace: "default",
				},
				Spec: v1beta2.NudgeConfigSpec{
					Nudges: []v1beta2.NudgeRelationship{
						{From: konfluxv1beta2.ComponentVersion{Component: hasComp.Name}, To: konfluxv1beta2.ComponentVersion{Component: hasComp2.Name}, Mode: v1beta2.NudgeModeImmediate},
					},
				},
			}

			dockerSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "nudge-image-pull", Namespace: "default"},
				Type:       corev1.SecretTypeDockerConfigJson,
				Data: map[string][]byte{
					corev1.DockerConfigJsonKey: []byte(`{"auths":{"quay.io/redhat-appstudio":{"username":"user","password":"pass","auth":""}}}`),
				},
			}
			Expect(k8sClient.Create(ctx, dockerSecret)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, dockerSecret) }()

			saName := "nudge-no-credentials-sa"
			pushPLR.Spec.TaskRunTemplate.ServiceAccountName = saName
			Expect(k8sClient.Update(ctx, pushPLR)).To(Succeed())
			sa := &corev1.ServiceAccount{
				ObjectMeta: metav1.ObjectMeta{Name: saName, Namespace: "default"},
				Secrets:    []corev1.ObjectReference{{Name: dockerSecret.Name}},
			}
			Expect(k8sClient.Create(ctx, sa)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, sa) }()

			sourceComp := hasComp.DeepCopy()
			sourceComp.Spec.ContainerImage = SampleImageWithoutDigest
			Expect(k8sClient.Update(ctx, sourceComp)).To(Succeed())

			// The suite's client reads through the informer cache, which lags writes made through
			// it. EnsureNudgePipelineRunsExist reads the component, the service account and the
			// secret once, so a stale read would annotate credentials-error and stop for good;
			// wait until the cache serves the writes before reconciling.
			Eventually(func(g Gomega) {
				cachedComponent := &applicationapiv1alpha1.Component{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(sourceComp), cachedComponent)).To(Succeed())
				g.Expect(cachedComponent.Spec.ContainerImage).To(Equal(SampleImageWithoutDigest))
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(sa), &corev1.ServiceAccount{})).To(Succeed())
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(dockerSecret), &corev1.Secret{})).To(Succeed())
			}, time.Second*10).Should(Succeed())

			adapter = NewAdapter(ctx, pushPLR, hasComp.Name, &[]v1beta2.ComponentGroup{*hasCompGroup}, logger, loader.NewMockLoader(), k8sClient)
			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
				{ContextKey: loader.NudgeConfigContextKey, Resource: nudgeConfig},
			})

			result, err := adapter.EnsureNudgePipelineRunsExist()
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueRequest).To(BeFalse())

			Eventually(func(g Gomega) {
				updatedPLR := &tektonv1.PipelineRun{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(buildPipelineRun), updatedPLR)).To(Succeed())
				g.Expect(updatedPLR.Annotations[tektonconsts.NudgeProcessedAnnotation]).To(Equal("no-credentials"))
			}, time.Second*10).Should(Succeed())

			Eventually(func(g Gomega) {
				updatedPLR := &tektonv1.PipelineRun{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(buildPipelineRun), updatedPLR)).To(Succeed())
				g.Expect(controllerutil.ContainsFinalizer(updatedPLR, helpers.NudgePipelineRunFinalizer)).To(BeFalse())
			}, time.Second*10).Should(Succeed())
		})

		It("requeues when the nudge finalizer cannot be removed after recording a batched failure", func() {
			nudgeConfig := &v1beta2.NudgeConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name:      v1beta2.NudgeConfigSingletonName,
					Namespace: "default",
				},
				Spec: v1beta2.NudgeConfigSpec{
					Nudges: []v1beta2.NudgeRelationship{
						{From: konfluxv1beta2.ComponentVersion{Component: hasComp.Name}, To: konfluxv1beta2.ComponentVersion{Component: hasComp2.Name}, Mode: v1beta2.NudgeModeImmediate},
					},
					TargetConfig: []v1beta2.TargetConfig{
						{Target: hasComp2.Name, BatchPolicy: &v1beta2.BatchPolicy{}},
					},
				},
			}
			pushPLR := &tektonv1.PipelineRun{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "failed-batch-plr-fake-client",
					Namespace: "default",
					Labels: map[string]string{
						"pipelinesascode.tekton.dev/event-type": "push",
					},
				},
				Status: tektonv1.PipelineRunStatus{
					Status: v1.Status{
						Conditions: v1.Conditions{
							{
								Type:    apis.ConditionSucceeded,
								Status:  "False",
								Reason:  "Failed",
								Message: "task failed",
							},
						},
					},
					PipelineRunStatusFields: tektonv1.PipelineRunStatusFields{
						CompletionTime: &metav1.Time{Time: time.Now()},
					},
				},
			}

			var plrPatchCount int
			fc := fake.NewClientBuilder().
				WithScheme(clientsetscheme.Scheme).
				WithStatusSubresource(&v1beta2.NudgeConfig{}).
				WithObjects(nudgeConfig, pushPLR).
				WithInterceptorFuncs(interceptor.Funcs{
					Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
						if _, ok := obj.(*tektonv1.PipelineRun); ok {
							plrPatchCount++
							if plrPatchCount >= 3 {
								return fmt.Errorf("remove finalizer blocked")
							}
						}
						return cl.Patch(ctx, obj, patch, opts...)
					},
				}).Build()

			adapter = NewAdapter(ctx, pushPLR, hasComp.Name, &[]v1beta2.ComponentGroup{*hasCompGroup}, logger, loader.NewMockLoader(), fc)
			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
				{ContextKey: loader.NudgeConfigContextKey, Resource: nudgeConfig},
			})

			result, err := adapter.RecordFailedBatchedNudgeBuilds()
			Expect(err).To(HaveOccurred())
			Expect(result.RequeueRequest).To(BeTrue())
		})

	})

	createAdapter = func() *Adapter {
		adapter = NewAdapter(ctx, buildPipelineRun, hasComp.Name, &[]konfluxv1beta2.ComponentGroup{*hasCompGroup}, logger, loader.NewMockLoader(), k8sClient)
		return adapter
	}

	// [APPLICATION]
	createAdapterApplication = func() *Adapter {
		adapter = NewAdapterWithApplication(ctx, buildPipelineRun, hasComp, hasApp, logger, loader.NewMockLoader(), k8sClient)
		return adapter
	}
})

var _ = Describe("isBuildPLROlderThanLastBuild", func() {
	It("returns false when the PipelineRun has no start time", func() {
		pipelineRun := &tektonv1.PipelineRun{}
		component := &applicationapiv1alpha1.Component{
			ObjectMeta: metav1.ObjectMeta{
				Annotations: map[string]string{
					gitops.BuildPipelineLastBuiltTime: strconv.FormatInt(time.Now().Unix(), 10),
				},
			},
		}

		Expect(isBuildPLROlderThanLastBuild(pipelineRun, component)).To(BeFalse())
	})
})
