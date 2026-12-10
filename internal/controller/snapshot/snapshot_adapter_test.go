/*
Copyright 2022 Red Hat Inc.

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

package snapshot

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"reflect"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/konflux-ci/integration-service/pkg/dag"
	"github.com/tonglil/buflogr"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.39.0"
	"go.uber.org/mock/gomock"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	. "github.com/onsi/gomega/gstruct"

	konfluxappapiv1alpha1 "github.com/konflux-ci/application-api/api/konflux/v1alpha1"
	applicationapiv1alpha1 "github.com/konflux-ci/application-api/api/v1alpha1"
	imagerepositoryv1alpha1 "github.com/konflux-ci/image-controller/api/v1alpha1"
	konfluxv1beta2 "github.com/konflux-ci/integration-service/api/konflux/v1beta2"
	"github.com/konflux-ci/integration-service/api/v1beta2"
	"github.com/konflux-ci/integration-service/loader"
	"github.com/konflux-ci/integration-service/pkg/keys"
	"github.com/konflux-ci/integration-service/pkg/tracing"
	"github.com/konflux-ci/integration-service/status"
	tekton "github.com/konflux-ci/integration-service/tekton"
	tektonconsts "github.com/konflux-ci/integration-service/tekton/consts"
	toolkit "github.com/konflux-ci/operator-toolkit/loader"
	"github.com/konflux-ci/operator-toolkit/metadata"
	releasev1alpha1 "github.com/konflux-ci/release-service/api/v1alpha1"
	releasemetadata "github.com/konflux-ci/release-service/metadata"
	tektonv1 "github.com/tektoncd/pipeline/pkg/apis/pipeline/v1"
	resolutionv1beta1 "github.com/tektoncd/pipeline/pkg/apis/resolution/v1beta1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"knative.dev/pkg/apis"
	v1 "knative.dev/pkg/apis/duck/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/konflux-ci/integration-service/gitops"
	"github.com/konflux-ci/integration-service/helpers"
	intgteststat "github.com/konflux-ci/integration-service/pkg/integrationteststatus"

	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
)

type capturingSpanExporter struct {
	mu    sync.Mutex
	spans []sdktrace.ReadOnlySpan
}

func (e *capturingSpanExporter) ExportSpans(_ context.Context, spans []sdktrace.ReadOnlySpan) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.spans = append(e.spans, spans...)
	return nil
}

func (e *capturingSpanExporter) Shutdown(_ context.Context) error { return nil }

func (e *capturingSpanExporter) GetSpans() []sdktrace.ReadOnlySpan {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]sdktrace.ReadOnlySpan, len(e.spans))
	copy(out, e.spans)
	return out
}

// the pipelinerun yaml gotten from git resolver is prepared for resolutionRequest unittest
const expectedPipelineYAML = `---
apiVersion: tekton.dev/v1
kind: PipelineRun
metadata:
  generateName: integration-pipelinerun-
spec:
  pipelineRef:
    resolver: git
    params:
      - name: url
        value: https://github.com/test/integration-examples.git
      - name: revision
        value: main
      - name: pathInRepo
        value: pipelines/integration_test_app.yaml`

type timeoutNetError struct{}

func (timeoutNetError) Error() string   { return "i/o timeout" }
func (timeoutNetError) Timeout() bool   { return true }
func (timeoutNetError) Temporary() bool { return true }

var _ net.Error = timeoutNetError{}

// wrappedErrno hides the errno text so earlier string checks do not match it.
type wrappedErrno struct {
	errno syscall.Errno
}

func (e wrappedErrno) Error() string { return "transport error" }
func (e wrappedErrno) Unwrap() error { return e.errno }

type failPipelineRunCreateClient struct {
	client.Client
	err      error
	failAt   int
	attempts int
}

func (c *failPipelineRunCreateClient) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	if _, ok := obj.(*tektonv1.PipelineRun); ok {
		c.attempts++
		if c.attempts == c.failAt {
			return c.err
		}
	}
	return c.Client.Create(ctx, obj, opts...)
}

func statusReasonError(reason metav1.StatusReason) error {
	return &errors.StatusError{ErrStatus: metav1.Status{Reason: reason}}
}

var _ = Describe("PipelineRun creation error classification", func() {
	DescribeTable("classifies PipelineRun creation errors",
		func(err error, retryable bool) {
			Expect(isRetryablePipelineRunCreationError(err)).To(Equal(retryable))
		},
		Entry("nil", nil, false),
		Entry("timeout", statusReasonError(metav1.StatusReasonTimeout), true),
		Entry("server timeout", statusReasonError(metav1.StatusReasonServerTimeout), true),
		Entry("conflict", statusReasonError(metav1.StatusReasonConflict), false),
		Entry("already exists", statusReasonError(metav1.StatusReasonAlreadyExists), true),
		Entry("too many requests", statusReasonError(metav1.StatusReasonTooManyRequests), true),
		Entry("service unavailable", statusReasonError(metav1.StatusReasonServiceUnavailable), true),
		Entry("internal server error", statusReasonError(metav1.StatusReasonInternalError), true),
		Entry("http 500 without a known reason", &errors.StatusError{ErrStatus: metav1.Status{Code: 500}}, true),
		Entry("wrapped internal server error", fmt.Errorf("failed to call client.Create: %w", statusReasonError(metav1.StatusReasonInternalError)), true),
		Entry("malformed server response", &errors.StatusError{ErrStatus: metav1.Status{
			Code:   502,
			Reason: metav1.StatusReasonBadRequest,
			Details: &metav1.StatusDetails{Causes: []metav1.StatusCause{{
				Type: metav1.CauseTypeUnexpectedServerResponse,
			}}},
		}}, true),
		Entry("wrapped service unavailable", fmt.Errorf("failed to call client.Create: %w", statusReasonError(metav1.StatusReasonServiceUnavailable)), true),
		Entry("deadline exceeded", context.DeadlineExceeded, true),
		Entry("network timeout", timeoutNetError{}, true),
		Entry("connection refused", syscall.ECONNREFUSED, true),
		Entry("EOF", io.EOF, true),
		Entry("unexpected EOF", io.ErrUnexpectedEOF, true),
		Entry("probable EOF", fmt.Errorf("http: can't write HTTP request on broken connection"), true),
		Entry("connection reset", wrappedErrno{errno: syscall.ECONNRESET}, true),
		Entry("http2 connection lost", fmt.Errorf("http2: client connection lost"), true),
		Entry("invalid resource", statusReasonError(metav1.StatusReasonInvalid), false),
		Entry("admission webhook denial", fmt.Errorf("admission webhook \"validation.webhook.pipeline.tekton.dev\" denied the request: validation failed"), false),
		Entry("resolver failure", fmt.Errorf("resolution for pipeline failed"), false),
	)
})

// withComponentServiceAccount returns a copy of scenario that opts in to its-pipeline-<component>.
func withComponentServiceAccount(scenario *v1beta2.IntegrationTestScenario) *v1beta2.IntegrationTestScenario {
	optedIn := scenario.DeepCopy()
	metav1.SetMetaDataAnnotation(&optedIn.ObjectMeta, tektonconsts.ComponentServiceAccountAnnotation, "true")
	return optedIn
}

var _ = Describe("Snapshot Adapter", Ordered, func() {
	var (
		adapter *Adapter
		logger  helpers.IntegrationLogger

		testReleasePlan                           *releasev1alpha1.ReleasePlan
		hasApp                                    *applicationapiv1alpha1.Application
		hasCompGroup                              *konfluxv1beta2.ComponentGroup
		hasCompGroup2                             *konfluxv1beta2.ComponentGroup
		hasComp                                   *applicationapiv1alpha1.Component
		hasCompMissingImageDigest                 *applicationapiv1alpha1.Component
		hasCompWithValidImage                     *applicationapiv1alpha1.Component
		hasCom1                                   *applicationapiv1alpha1.Component
		hasCom3                                   *applicationapiv1alpha1.Component
		hasSnapshot                               *applicationapiv1alpha1.Snapshot
		hasCGSnapshot                             *applicationapiv1alpha1.Snapshot
		hasSnapshotPR                             *applicationapiv1alpha1.Snapshot
		hasOldCompSnapshotPR                      *applicationapiv1alpha1.Snapshot
		hasNewCompSnapshotPR                      *applicationapiv1alpha1.Snapshot
		hasOldGroupSnapshot                       *applicationapiv1alpha1.Snapshot
		hasNewGroupSnapshot                       *applicationapiv1alpha1.Snapshot
		hasOldSnapshot                            *applicationapiv1alpha1.Snapshot
		hasNewerPushSnapshot                      *applicationapiv1alpha1.Snapshot
		hasCompWithNewerBuild                     *applicationapiv1alpha1.Component
		hasReleasePlan                            *releasev1alpha1.ReleasePlan
		hasOverRideSnapshot                       *applicationapiv1alpha1.Snapshot
		hasInvalidSnapshot                        *applicationapiv1alpha1.Snapshot
		hasInvalidOverrideSnapshot                *applicationapiv1alpha1.Snapshot
		hasComSnapshot1                           *applicationapiv1alpha1.Snapshot
		hasComSnapshot2                           *applicationapiv1alpha1.Snapshot
		hasComSnapshot3                           *applicationapiv1alpha1.Snapshot
		hasComSnapshot4                           *applicationapiv1alpha1.Snapshot
		integrationTestScenario                   *v1beta2.IntegrationTestScenario
		integrationTestScenario1                  *v1beta2.IntegrationTestScenario
		integrationTestScenarioForInvalidSnapshot *v1beta2.IntegrationTestScenario
		buildPipelineRun1                         *tektonv1.PipelineRun
		integrationPipelineRunOld                 *tektonv1.PipelineRun
	)
	const (
		SampleRepoLink               = "https://github.com/devfile-samples/devfile-sample-java-springboot-basic"
		sample_image                 = "quay.io/redhat-appstudio/sample-image"
		sample_revision              = "random-value"
		sample_commit                = "a2ba645d50e471d5f084b"
		sampleDigest                 = "sha256:841328df1b9f8c4087adbdcfec6cc99ac8308805dea83f6d415d6fb8d40227c1"
		customLabel                  = "custom.appstudio.openshift.io/custom-label"
		sourceRepoRef                = "db2c043b72b3f8d292ee0e38768d0a94859a308b"
		hasComSnapshot1Name          = "hascomsnapshot1-sample"
		hasComSnapshot2Name          = "hascomsnapshot2-sample"
		hasComSnapshot3Name          = "hascomsnapshot3-sample"
		hasComSnapshot4Name          = "hascomsnapshot4-sample"
		cgSnapshotName               = "componentgroup-snapshot-sample"
		prGroup                      = "feature1"
		prGroupSha                   = "feature1hash"
		plrstarttime           int64 = 1775992257000 // milliseconds (was 1775992257 seconds)
		ensurePLRSourceRepoRef       = "a2ba645d50e471d5f084b"
	)

	BeforeAll(func() {
		// TODO: some resources have Application and ComponentGroup fields set for simplicity.
		// remove the Application field when we remove support for the application model
		// Also remove hasApp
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
					LastPromotedImage:     sample_image,
					LastPromotedCommit:    sample_commit,
					LastPromotedBuildTime: &metav1.Time{Time: time.Now()},
				},
			},
		}
		Expect(k8sClient.Status().Update(ctx, hasCompGroup)).Should(Succeed())

		hasCompGroup2 = &konfluxv1beta2.ComponentGroup{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "component-group-sample-version",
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
						Name: "component-sample",
						ComponentVersion: konfluxv1beta2.ComponentVersionReference{
							Name:     "v2",
							Revision: "main",
						},
					},
				},
			},
		}
		Expect(k8sClient.Create(ctx, hasCompGroup2)).Should(Succeed())

		hasCompGroup2.Status = konfluxv1beta2.ComponentGroupStatus{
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
					LastPromotedImage:     sample_image,
					LastPromotedCommit:    sample_commit,
					LastPromotedBuildTime: &metav1.Time{Time: time.Now()},
				},
				konfluxv1beta2.ComponentState{
					Name:                  "component-sample",
					Version:               "v2",
					URL:                   SampleRepoLink,
					LastPromotedImage:     sample_image,
					LastPromotedCommit:    sample_commit,
					LastPromotedBuildTime: &metav1.Time{Time: time.Now()},
				},
			},
		}
		Expect(k8sClient.Status().Update(ctx, hasCompGroup2)).Should(Succeed())

		integrationTestScenario = &v1beta2.IntegrationTestScenario{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "example-pass",
				Namespace: "default",

				Labels: map[string]string{
					"test.appstudio.openshift.io/optional": "false",
				},

				Annotations: map[string]string{
					"test.appstudio.openshift.io/kind": "kind",
				},
			},
			Spec: v1beta2.IntegrationTestScenarioSpec{
				Application:    "application-sample",
				ComponentGroup: "component-group-sample",
				ResolverRef: v1beta2.ResolverRef{
					Resolver: "git",
					Params: []v1beta2.ResolverParameter{
						{
							Name:  "url",
							Value: "https://github.com/redhat-appstudio/integration-examples.git",
						},
						{
							Name:  "revision",
							Value: sourceRepoRef,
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
		helpers.SetScenarioIntegrationStatusAsValid(integrationTestScenario, "valid")

		integrationTestScenario1 = &v1beta2.IntegrationTestScenario{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "example-pass-1",
				Namespace: "default",

				Labels: map[string]string{
					"test.appstudio.openshift.io/optional": "false",
				},

				Annotations: map[string]string{
					"test.appstudio.openshift.io/kind": "kind",
				},
			},
			Spec: v1beta2.IntegrationTestScenarioSpec{
				Application: "application-sample",
				ResolverRef: v1beta2.ResolverRef{
					Resolver: "git",
					Params: []v1beta2.ResolverParameter{
						{
							Name:  "url",
							Value: "https://github.com/redhat-appstudio/integration-examples.git",
						},
						{
							Name:  "revision",
							Value: sourceRepoRef,
						},
						{
							Name:  "pathInRepo",
							Value: "pipelineruns/integration_pipelinerun_pass.yaml",
						},
					},
				},
			},
		}
		Expect(k8sClient.Create(ctx, integrationTestScenario1)).Should(Succeed())
		helpers.SetScenarioIntegrationStatusAsValid(integrationTestScenario1, "valid")

		testReleasePlan = &releasev1alpha1.ReleasePlan{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: "test-releaseplan-",
				Namespace:    "default",
				Labels: map[string]string{
					releasemetadata.AutoReleaseLabel: "true",
				},
			},
			Spec: releasev1alpha1.ReleasePlanSpec{
				Application: hasApp.Name,
				Target:      "default",
			},
		}
		Expect(k8sClient.Create(ctx, testReleasePlan)).Should(Succeed())

		hasComp = &applicationapiv1alpha1.Component{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "component-sample",
				Namespace: "default",
			},
			Spec: applicationapiv1alpha1.ComponentSpec{
				ComponentName:  "component-sample",
				Application:    "application-sample",
				ContainerImage: "",
				Source: applicationapiv1alpha1.ComponentSource{
					ComponentSourceUnion: applicationapiv1alpha1.ComponentSourceUnion{
						GitSource: &applicationapiv1alpha1.GitSource{
							URL:      SampleRepoLink,
							Revision: "revision",
						},
					},
				},
			},
			Status: applicationapiv1alpha1.ComponentStatus{
				LastBuiltCommit: "",
			},
		}
		Expect(k8sClient.Create(ctx, hasComp)).Should(Succeed())

		hasCompWithValidImage = &applicationapiv1alpha1.Component{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "component-sample-valid-image",
				Namespace: "default",
			},
			Spec: applicationapiv1alpha1.ComponentSpec{
				ComponentName:  "component-sample-valid-image",
				Application:    "application-sample",
				ContainerImage: sample_image + "@" + sampleDigest,
				Source: applicationapiv1alpha1.ComponentSource{
					ComponentSourceUnion: applicationapiv1alpha1.ComponentSourceUnion{
						GitSource: &applicationapiv1alpha1.GitSource{
							URL:      SampleRepoLink,
							Revision: "revision",
						},
					},
				},
			},
			Status: applicationapiv1alpha1.ComponentStatus{
				LastBuiltCommit: sourceRepoRef,
			},
		}
		Expect(k8sClient.Create(ctx, hasCompWithValidImage)).Should(Succeed())

		hasCom1 = &applicationapiv1alpha1.Component{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "component1-sample",
				Namespace: "default",
			},
			Spec: applicationapiv1alpha1.ComponentSpec{
				ComponentName:  "component1-sample",
				Application:    "application-sample",
				ContainerImage: sample_image + "@" + sampleDigest,
				Source: applicationapiv1alpha1.ComponentSource{
					ComponentSourceUnion: applicationapiv1alpha1.ComponentSourceUnion{
						GitSource: &applicationapiv1alpha1.GitSource{
							URL:      SampleRepoLink,
							Revision: "revision",
						},
					},
				},
			},
			Status: applicationapiv1alpha1.ComponentStatus{
				LastBuiltCommit: "",
			},
		}
		Expect(k8sClient.Create(ctx, hasCom1)).Should(Succeed())

		hasCom3 = &applicationapiv1alpha1.Component{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "component3-sample",
				Namespace: "default",
			},
			Spec: applicationapiv1alpha1.ComponentSpec{
				ComponentName:  "component3-sample",
				Application:    "application-sample",
				ContainerImage: sample_image + "@" + sampleDigest,
				Source: applicationapiv1alpha1.ComponentSource{
					ComponentSourceUnion: applicationapiv1alpha1.ComponentSourceUnion{
						GitSource: &applicationapiv1alpha1.GitSource{
							URL:      SampleRepoLink,
							Revision: "revision",
						},
					},
				},
			},
			Status: applicationapiv1alpha1.ComponentStatus{
				LastBuiltCommit: "",
			},
		}
		Expect(k8sClient.Create(ctx, hasCom3)).Should(Succeed())

		hasCompMissingImageDigest = &applicationapiv1alpha1.Component{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "component-sample-missing-image",
				Namespace: "default",
			},
			Spec: applicationapiv1alpha1.ComponentSpec{
				ComponentName: "component-sample-missing-image",
				Application:   "application-sample",
			},
		}
		Expect(k8sClient.Create(ctx, hasCompMissingImageDigest)).Should(Succeed())
	})

	BeforeEach(func() {
		hasSnapshot = &applicationapiv1alpha1.Snapshot{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "snapshot-sample",
				Namespace: "default",
				Labels: map[string]string{
					gitops.SnapshotTypeLabel:              "component",
					gitops.SnapshotComponentLabel:         "component-sample",
					"build.appstudio.redhat.com/pipeline": "enterprise-contract",
					gitops.PipelineAsCodeEventTypeLabel:   "push",
					customLabel:                           "custom-label",
				},
				Annotations: map[string]string{
					gitops.PipelineAsCodeInstallationIDAnnotation:   "123",
					"build.appstudio.redhat.com/commit_sha":         "6c65b2fcaea3e1a0a92476c8b5dc89e92a85f025",
					"appstudio.redhat.com/updateComponentOnSuccess": "false",
				},
			},
			Spec: applicationapiv1alpha1.SnapshotSpec{
				Application: hasApp.Name,
				Components: []applicationapiv1alpha1.SnapshotComponent{
					{
						Name:           "component-sample",
						ContainerImage: sample_image,
						Source: applicationapiv1alpha1.ComponentSource{
							ComponentSourceUnion: applicationapiv1alpha1.ComponentSourceUnion{
								GitSource: &applicationapiv1alpha1.GitSource{
									Revision: sample_revision,
								},
							},
						},
					},
				},
			},
		}
		Expect(k8sClient.Create(ctx, hasSnapshot)).Should(Succeed())

		hasCGSnapshot = &applicationapiv1alpha1.Snapshot{
			ObjectMeta: metav1.ObjectMeta{
				Name:      cgSnapshotName,
				Namespace: "default",
				Labels: map[string]string{
					gitops.SnapshotTypeLabel:              "component",
					gitops.SnapshotComponentLabel:         "component-sample",
					"build.appstudio.redhat.com/pipeline": "enterprise-contract",
					gitops.PipelineAsCodeEventTypeLabel:   "push",
					customLabel:                           "custom-label",
				},
				Annotations: map[string]string{
					gitops.PipelineAsCodeInstallationIDAnnotation:   "123",
					"build.appstudio.redhat.com/commit_sha":         "6c65b2fcaea3e1a0a92476c8b5dc89e92a85f025",
					"appstudio.redhat.com/updateComponentOnSuccess": "false",
				},
			},
			Spec: applicationapiv1alpha1.SnapshotSpec{
				ComponentGroup: hasCompGroup.Name,
				Components: []applicationapiv1alpha1.SnapshotComponent{
					{
						Name:           "component-sample",
						ContainerImage: sample_image,
						Source: applicationapiv1alpha1.ComponentSource{
							ComponentSourceUnion: applicationapiv1alpha1.ComponentSourceUnion{
								GitSource: &applicationapiv1alpha1.GitSource{
									Revision: sample_revision,
								},
							},
						},
					},
				},
			},
		}
		Expect(k8sClient.Create(ctx, hasCGSnapshot)).Should(Succeed())

		hasSnapshotPR = &applicationapiv1alpha1.Snapshot{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "snapshotpr-sample",
				Namespace: "default",
				Labels: map[string]string{
					gitops.SnapshotTypeLabel:                   "component",
					gitops.SnapshotComponentLabel:              "component-sample",
					gitops.PipelineAsCodeEventTypeLabel:        "pull_request",
					gitops.PipelineAsCodePullRequestAnnotation: "1",
				},
				Annotations: map[string]string{
					gitops.PipelineAsCodeInstallationIDAnnotation: "123",
				},
			},
			Spec: applicationapiv1alpha1.SnapshotSpec{
				Application:    hasApp.Name,
				ComponentGroup: hasCompGroup.Name,
				Components: []applicationapiv1alpha1.SnapshotComponent{
					{
						Name:           "component-sample",
						ContainerImage: sample_image,
						Source: applicationapiv1alpha1.ComponentSource{
							ComponentSourceUnion: applicationapiv1alpha1.ComponentSourceUnion{},
						},
					},
				},
			},
		}
		Expect(k8sClient.Create(ctx, hasSnapshotPR)).Should(Succeed())

		hasOldCompSnapshotPR = &applicationapiv1alpha1.Snapshot{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "snapshotoldcomppr-sample",
				Namespace: "default",
				Labels: map[string]string{
					gitops.SnapshotTypeLabel:                   gitops.SnapshotComponentType,
					gitops.SnapshotComponentLabel:              "component-sample",
					gitops.PipelineAsCodeEventTypeLabel:        "pull_request",
					gitops.PipelineAsCodePullRequestAnnotation: "2",
				},
				Annotations: map[string]string{
					gitops.BuildPipelineRunStartTime:              strconv.FormatInt(plrstarttime, 10),
					gitops.PipelineAsCodeInstallationIDAnnotation: "123",
					gitops.PRGroupAnnotation:                      prGroup,
					gitops.PipelineAsCodeRepoURLAnnotation:        "repo-url",
					gitops.IntegrationWorkflowAnnotation:          gitops.IntegrationWorkflowPullRequestValue,
				},
			},
			Spec: applicationapiv1alpha1.SnapshotSpec{
				Application:    hasApp.Name,
				ComponentGroup: hasCompGroup.Name,
			},
		}
		Expect(k8sClient.Create(ctx, hasOldCompSnapshotPR)).Should(Succeed())

		hasNewCompSnapshotPR = &applicationapiv1alpha1.Snapshot{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "snapshotnewcomppr-sample",
				Namespace: "default",
				Labels: map[string]string{
					gitops.SnapshotTypeLabel:                   gitops.SnapshotComponentType,
					gitops.SnapshotComponentLabel:              "component-sample",
					gitops.PipelineAsCodeEventTypeLabel:        gitops.PipelineAsCodePullRequestType,
					gitops.PRGroupHashLabel:                    prGroupSha,
					gitops.PipelineAsCodePullRequestAnnotation: "2",
				},
				Annotations: map[string]string{
					gitops.BuildPipelineRunStartTime:              strconv.FormatInt(plrstarttime+100000, 10), // +100 seconds = +100000 milliseconds
					gitops.PipelineAsCodeInstallationIDAnnotation: "123",
					gitops.PRGroupAnnotation:                      prGroup,
					gitops.PipelineAsCodeRepoURLAnnotation:        "repo-url",
					gitops.IntegrationWorkflowAnnotation:          gitops.IntegrationWorkflowPullRequestValue,
				},
			},
			Spec: applicationapiv1alpha1.SnapshotSpec{
				Application: hasApp.Name,
				Components: []applicationapiv1alpha1.SnapshotComponent{
					{
						Name:           "component-sample",
						ContainerImage: sample_image,
						Source: applicationapiv1alpha1.ComponentSource{
							ComponentSourceUnion: applicationapiv1alpha1.ComponentSourceUnion{
								GitSource: &applicationapiv1alpha1.GitSource{
									Revision: sample_revision,
								},
							},
						},
					},
				},
			},
		}

		hasOldGroupSnapshot = &applicationapiv1alpha1.Snapshot{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "snapshotoldgroup-sample",
				Namespace: "default",
				Labels: map[string]string{
					gitops.SnapshotTypeLabel:            gitops.SnapshotGroupType,
					gitops.PipelineAsCodeEventTypeLabel: "pull_request",
					gitops.PRGroupHashLabel:             prGroupSha,
				},
				Annotations: map[string]string{
					gitops.PRGroupAnnotation: prGroup,
				},
			},
			Spec: applicationapiv1alpha1.SnapshotSpec{
				Application: hasApp.Name,
			},
		}
		Expect(k8sClient.Create(ctx, hasOldGroupSnapshot)).Should(Succeed())

		hasNewGroupSnapshot = &applicationapiv1alpha1.Snapshot{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "snapshotnewgroup-sample",
				Namespace: "default",
				Labels: map[string]string{
					gitops.SnapshotTypeLabel:            gitops.SnapshotGroupType,
					gitops.PipelineAsCodeEventTypeLabel: "pull_request",
					gitops.PRGroupHashLabel:             prGroupSha,
				},
				Annotations: map[string]string{
					gitops.PRGroupAnnotation: prGroup,
				},
			},
			Spec: applicationapiv1alpha1.SnapshotSpec{
				Application: hasApp.Name,
			},
		}
		Expect(k8sClient.Create(ctx, hasNewGroupSnapshot)).Should(Succeed())

		// Create component with newer build time
		hasCompWithNewerBuild = &applicationapiv1alpha1.Component{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-component-older",
				Namespace: "default",
				Annotations: map[string]string{
					gitops.BuildPipelineLastBuiltTime: "1703123456", // NEWER timestamp
				},
			},
			Spec: applicationapiv1alpha1.ComponentSpec{
				ComponentName:  "test-component-older",
				Application:    hasApp.Name,
				ContainerImage: sample_image + "@" + sampleDigest,
				Source: applicationapiv1alpha1.ComponentSource{
					ComponentSourceUnion: applicationapiv1alpha1.ComponentSourceUnion{
						GitSource: &applicationapiv1alpha1.GitSource{
							URL:      SampleRepoLink,
							Revision: sourceRepoRef,
						},
					},
				},
			},
		}
		Expect(k8sClient.Create(ctx, hasCompWithNewerBuild)).Should(Succeed())

		// Create release plan with auto-release enabled
		hasReleasePlan = &releasev1alpha1.ReleasePlan{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-releaseplan-older",
				Namespace: "default",
				Labels: map[string]string{
					releasemetadata.AutoReleaseLabel: "true",
				},
			},
			Spec: releasev1alpha1.ReleasePlanSpec{
				Application: hasApp.Name,
				Target:      "default",
			},
		}
		Expect(k8sClient.Create(ctx, hasReleasePlan)).Should(Succeed())

		// Create base old snapshot (will be customized in each test)
		hasOldSnapshot = &applicationapiv1alpha1.Snapshot{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "older-snapshot-test",
				Namespace: "default",
				Labels: map[string]string{
					gitops.SnapshotComponentLabel:       "test-component-older",
					gitops.PipelineAsCodeEventTypeLabel: gitops.PipelineAsCodePushType, // "push"
					// SnapshotTypeLabel will be set in each test
				},
				Annotations: map[string]string{
					gitops.BuildPipelineRunStartTime: "1703123000000", // OLDER timestamp (milliseconds)
				},
			},
			Spec: applicationapiv1alpha1.SnapshotSpec{
				Application:    hasApp.Name,
				ComponentGroup: hasCompGroup.Name,
				Components: []applicationapiv1alpha1.SnapshotComponent{
					{
						Name:           "test-component-older",
						ContainerImage: sample_image + "@" + sampleDigest,
					},
				},
			},
		}

		hasNewerPushSnapshot = &applicationapiv1alpha1.Snapshot{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "newer-push-snapshot-test",
				Namespace: "default",
				Labels: map[string]string{
					gitops.SnapshotComponentLabel:       "test-component-older",
					gitops.PipelineAsCodeEventTypeLabel: gitops.PipelineAsCodePushType,
					gitops.SnapshotTypeLabel:            gitops.SnapshotComponentType,
				},
				Annotations: map[string]string{
					gitops.BuildPipelineRunStartTime: "1703124000000",
				},
			},
			Spec: applicationapiv1alpha1.SnapshotSpec{
				Application:    hasApp.Name,
				ComponentGroup: hasCompGroup.Name,
				Components: []applicationapiv1alpha1.SnapshotComponent{
					{
						Name:           "test-component-older",
						ContainerImage: sample_image + "@" + sampleDigest,
					},
				},
			},
		}

		hasOverRideSnapshot = &applicationapiv1alpha1.Snapshot{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "snapshotpr-sample-override",
				Namespace: "default",
				Labels: map[string]string{
					gitops.SnapshotTypeLabel: gitops.SnapshotOverrideType,
				},
			},
			Spec: applicationapiv1alpha1.SnapshotSpec{
				Application:    hasApp.Name,
				ComponentGroup: hasCompGroup.Name,
				Components: []applicationapiv1alpha1.SnapshotComponent{
					{
						Name:           hasComp.Name,
						ContainerImage: sample_image + "@" + sampleDigest,
						Source: applicationapiv1alpha1.ComponentSource{
							ComponentSourceUnion: applicationapiv1alpha1.ComponentSourceUnion{
								GitSource: &applicationapiv1alpha1.GitSource{
									URL:      SampleRepoLink,
									Revision: sample_revision,
								},
							},
						},
					},
				},
			},
		}
		Expect(k8sClient.Create(ctx, hasOverRideSnapshot)).Should(Succeed())

		hasInvalidOverrideSnapshot = &applicationapiv1alpha1.Snapshot{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "snapshotpr-sample-override-invalid",
				Namespace: "default",
				Labels: map[string]string{
					gitops.SnapshotTypeLabel: gitops.SnapshotOverrideType,
				},
			},
			Spec: applicationapiv1alpha1.SnapshotSpec{
				Application:    hasApp.Name,
				ComponentGroup: hasCompGroup.Name,
				Components: []applicationapiv1alpha1.SnapshotComponent{
					{
						Name:           hasComp.Name,
						ContainerImage: sample_image + "@" + sampleDigest,
						Source: applicationapiv1alpha1.ComponentSource{
							ComponentSourceUnion: applicationapiv1alpha1.ComponentSourceUnion{
								GitSource: &applicationapiv1alpha1.GitSource{
									Revision: sample_revision,
								},
							},
						},
					},
					{
						Name:           hasCompMissingImageDigest.Name,
						ContainerImage: sample_image,
						Source: applicationapiv1alpha1.ComponentSource{
							ComponentSourceUnion: applicationapiv1alpha1.ComponentSourceUnion{
								GitSource: &applicationapiv1alpha1.GitSource{
									URL:      SampleRepoLink,
									Revision: sample_revision,
								},
							},
						},
					},
				},
			},
		}
		Expect(k8sClient.Create(ctx, hasInvalidOverrideSnapshot)).Should(Succeed())

		Eventually(func() error {
			err := k8sClient.Get(ctx, types.NamespacedName{
				Name:      hasSnapshot.Name,
				Namespace: "default",
			}, hasSnapshot)
			return err
		}, time.Second*10).ShouldNot(HaveOccurred())

		hasComSnapshot1 = &applicationapiv1alpha1.Snapshot{
			ObjectMeta: metav1.ObjectMeta{
				Name:      hasComSnapshot1Name,
				Namespace: "default",
				Labels: map[string]string{
					gitops.SnapshotTypeLabel:                         gitops.SnapshotComponentType,
					gitops.SnapshotComponentLabel:                    hasCom1.Name,
					gitops.PipelineAsCodeEventTypeLabel:              gitops.PipelineAsCodePullRequestType,
					gitops.PRGroupHashLabel:                          prGroupSha,
					"pac.test.appstudio.openshift.io/url-org":        "testorg",
					"pac.test.appstudio.openshift.io/url-repository": "testrepo",
					gitops.PipelineAsCodeSHALabel:                    "sha",
					gitops.PipelineAsCodePullRequestAnnotation:       "1",
					gitops.ApplicationNameLabel:                      hasApp.Name,
					gitops.ComponentGroupNameLabel:                   hasCompGroup.Name,
				},
				Annotations: map[string]string{
					"test.appstudio.openshift.io/pr-last-update":  "2023-08-26T17:57:50+02:00",
					gitops.BuildPipelineRunStartTime:              strconv.FormatInt(plrstarttime, 10),
					gitops.PRGroupAnnotation:                      prGroup,
					gitops.PipelineAsCodeGitProviderAnnotation:    "github",
					gitops.PipelineAsCodePullRequestAnnotation:    "1",
					gitops.PipelineAsCodeInstallationIDAnnotation: "123",
				},
			},
			Spec: applicationapiv1alpha1.SnapshotSpec{
				ComponentGroup: hasCompGroup.Name,
				Components: []applicationapiv1alpha1.SnapshotComponent{
					{
						Name:           "component1",
						ContainerImage: sample_image + "@" + sampleDigest,
					},
					{
						Name:           hasComp.Name,
						ContainerImage: sample_image + "@" + sampleDigest,
					},
				},
			},
		}
		Expect(k8sClient.Create(ctx, hasComSnapshot1)).Should(Succeed())

		Eventually(func() error {
			err := k8sClient.Get(ctx, types.NamespacedName{
				Name:      hasComSnapshot1.Name,
				Namespace: "default",
			}, hasComSnapshot1)
			return err
		}, time.Second*10).ShouldNot(HaveOccurred())

		hasComSnapshot2 = &applicationapiv1alpha1.Snapshot{
			ObjectMeta: metav1.ObjectMeta{
				Name:      hasComSnapshot2Name,
				Namespace: "default",
				Labels: map[string]string{
					gitops.SnapshotTypeLabel:                         gitops.SnapshotComponentType,
					gitops.SnapshotComponentLabel:                    hasCom1.Name,
					gitops.PipelineAsCodeEventTypeLabel:              gitops.PipelineAsCodePullRequestType,
					gitops.PRGroupHashLabel:                          prGroupSha,
					"pac.test.appstudio.openshift.io/url-org":        "testorg",
					"pac.test.appstudio.openshift.io/url-repository": "testrepo",
					gitops.PipelineAsCodeSHALabel:                    "sha",
					gitops.PipelineAsCodePullRequestAnnotation:       "1",
					gitops.ComponentGroupNameLabel:                   hasCompGroup.Name,
					gitops.SnapshotComponentVersionLabel:             "v1",
				},
				Annotations: map[string]string{
					"test.appstudio.openshift.io/pr-last-update":  "2023-08-26T17:57:50+02:00",
					gitops.BuildPipelineRunStartTime:              strconv.FormatInt(plrstarttime+100000, 10), // +100 seconds = +100000 milliseconds
					gitops.PRGroupAnnotation:                      prGroup,
					gitops.PipelineAsCodeGitProviderAnnotation:    "github",
					gitops.PipelineAsCodeInstallationIDAnnotation: "123",
				},
			},
			Spec: applicationapiv1alpha1.SnapshotSpec{
				ComponentGroup: hasCompGroup.Name,
				Components: []applicationapiv1alpha1.SnapshotComponent{
					{
						Name:           hasCom1.Name,
						ContainerImage: sample_image + "@" + sampleDigest,
					},
					{
						Name:           hasComp.Name,
						ContainerImage: sample_image + "@" + sampleDigest,
					},
				},
			},
		}

		hasComSnapshot3 = &applicationapiv1alpha1.Snapshot{
			ObjectMeta: metav1.ObjectMeta{
				Name:      hasComSnapshot3Name,
				Namespace: "default",
				Labels: map[string]string{
					gitops.SnapshotTypeLabel:                         gitops.SnapshotComponentType,
					gitops.SnapshotComponentLabel:                    hasCom3.Name,
					gitops.PipelineAsCodeEventTypeLabel:              gitops.PipelineAsCodePullRequestType,
					gitops.PRGroupHashLabel:                          prGroupSha,
					"pac.test.appstudio.openshift.io/url-org":        "testorg",
					"pac.test.appstudio.openshift.io/url-repository": "testrepo",
					gitops.PipelineAsCodeSHALabel:                    "sha",
					gitops.PipelineAsCodePullRequestAnnotation:       "1",
					gitops.ComponentGroupNameLabel:                   hasCompGroup.Name,
				},
				Annotations: map[string]string{
					"test.appstudio.openshift.io/pr-last-update":  "2023-08-26T17:57:50+02:00",
					gitops.BuildPipelineRunStartTime:              strconv.FormatInt(plrstarttime+200000, 10), // +200 seconds = +200000 milliseconds
					gitops.PRGroupAnnotation:                      prGroup,
					gitops.PipelineAsCodeGitProviderAnnotation:    "github",
					gitops.PipelineAsCodePullRequestAnnotation:    "1",
					gitops.PipelineAsCodeInstallationIDAnnotation: "123",
				},
			},
			Spec: applicationapiv1alpha1.SnapshotSpec{
				ComponentGroup: hasCompGroup.Name,
				Components: []applicationapiv1alpha1.SnapshotComponent{
					{
						Name:           hasCom3.Name,
						ContainerImage: sample_image + "@" + sampleDigest,
					},
					{
						Name:           hasComp.Name,
						ContainerImage: sample_image + "@" + sampleDigest,
					},
				},
			},
		}

		hasComSnapshot4 = &applicationapiv1alpha1.Snapshot{
			ObjectMeta: metav1.ObjectMeta{
				Name:      hasComSnapshot4Name,
				Namespace: "default",
				Labels: map[string]string{
					gitops.SnapshotTypeLabel:                         gitops.SnapshotComponentType,
					gitops.SnapshotComponentLabel:                    hasComp.Name,
					gitops.PipelineAsCodeEventTypeLabel:              gitops.PipelineAsCodePullRequestType,
					gitops.PRGroupHashLabel:                          prGroupSha,
					"pac.test.appstudio.openshift.io/url-org":        "testorg",
					"pac.test.appstudio.openshift.io/url-repository": "testrepo",
					gitops.PipelineAsCodeSHALabel:                    "sha",
					gitops.PipelineAsCodePullRequestAnnotation:       "1",
					gitops.ComponentGroupNameLabel:                   hasCompGroup2.Name,
				},
				Annotations: map[string]string{
					"test.appstudio.openshift.io/pr-last-update":  "2023-08-26T17:57:50+02:00",
					gitops.BuildPipelineRunStartTime:              strconv.FormatInt(plrstarttime+200000, 10), // +200 seconds = +200000 milliseconds
					gitops.PRGroupAnnotation:                      prGroup,
					gitops.PipelineAsCodeGitProviderAnnotation:    "github",
					gitops.PipelineAsCodePullRequestAnnotation:    "1",
					gitops.PipelineAsCodeInstallationIDAnnotation: "123",
				},
			},
			Spec: applicationapiv1alpha1.SnapshotSpec{
				ComponentGroup: hasCompGroup2.Name,
				Components: []applicationapiv1alpha1.SnapshotComponent{
					{
						Name:           hasComp.Name,
						ContainerImage: sample_image + "@" + sampleDigest,
					},
					{
						Name:           hasComp.Name,
						ContainerImage: sample_image + "@" + sampleDigest,
					},
				},
			},
		}

		buildPipelineRun1 = &tektonv1.PipelineRun{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "pipelinerun-build-running1",
				Namespace: "default",
				Labels: map[string]string{
					"pipelines.appstudio.openshift.io/type":    "build",
					"pipelines.openshift.io/used-by":           "build-cloud",
					"pipelines.openshift.io/runtime":           "nodejs",
					"pipelines.openshift.io/strategy":          "s2i",
					"appstudio.openshift.io/component":         "component1-sample",
					"pipelinesascode.tekton.dev/event-type":    "pull_request",
					"build.appstudio.redhat.com/target_branch": "main",
					"test.appstudio.openshift.io/pr-group-sha": prGroupSha,
				},
				Annotations: map[string]string{
					"appstudio.redhat.com/updateComponentOnSuccess": "false",
					"pipelinesascode.tekton.dev/on-target-branch":   "[main,master]",
					"build.appstudio.openshift.io/repo":             "https://github.com/devfile-samples/devfile-sample-go-basic?rev=c713067b0e65fb3de50d1f7c457eb51c2ab0dbb0",
					"test.appstudio.openshift.io/pr-group":          prGroup,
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
							StringVal: sample_image + "@" + sampleDigest,
						},
					},
				},
			},
		}
		Expect(k8sClient.Create(ctx, buildPipelineRun1)).Should(Succeed())

		integrationPipelineRunOld = &tektonv1.PipelineRun{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "pipelinerun-integration-old-running1",
				Namespace: "default",
				Labels: map[string]string{
					"pipelines.appstudio.openshift.io/type":    "test",
					"appstudio.openshift.io/snapshot":          hasOldCompSnapshotPR.Name,
					"pipelinesascode.tekton.dev/event-type":    "pull_request",
					"build.appstudio.redhat.com/target_branch": "main",
					"test.appstudio.openshift.io/pr-group-sha": prGroupSha,
				},
				Annotations: map[string]string{
					"appstudio.redhat.com/updateComponentOnSuccess": "false",
					"pipelinesascode.tekton.dev/on-target-branch":   "[main,master]",
					"build.appstudio.openshift.io/repo":             "https://github.com/devfile-samples/devfile-sample-go-basic?rev=c713067b0e65fb3de50d1f7c457eb51c2ab0dbb0",
					"test.appstudio.openshift.io/pr-group":          prGroup,
				},
			},
		}
		Expect(k8sClient.Create(ctx, integrationPipelineRunOld)).Should(Succeed())
	})

	AfterEach(func() {
		err := k8sClient.Delete(ctx, hasSnapshotPR)
		Expect(err == nil || errors.IsNotFound(err)).To(BeTrue())
		err = k8sClient.Delete(ctx, hasOldCompSnapshotPR)
		Expect(err == nil || errors.IsNotFound(err)).To(BeTrue())
		err = k8sClient.Delete(ctx, hasNewCompSnapshotPR)
		Expect(err == nil || errors.IsNotFound(err)).To(BeTrue())
		err = k8sClient.Delete(ctx, hasOldGroupSnapshot)
		Expect(err == nil || errors.IsNotFound(err)).To(BeTrue())
		err = k8sClient.Delete(ctx, hasNewGroupSnapshot)
		Expect(err == nil || errors.IsNotFound(err)).To(BeTrue())
		err = k8sClient.Delete(ctx, hasSnapshot)
		Expect(err == nil || errors.IsNotFound(err)).To(BeTrue())
		err = k8sClient.Delete(ctx, hasCGSnapshot)
		Expect(err == nil || errors.IsNotFound(err)).To(BeTrue())
		err = k8sClient.Delete(ctx, hasOverRideSnapshot)
		Expect(err == nil || errors.IsNotFound(err)).To(BeTrue())
		err = k8sClient.Delete(ctx, hasOldSnapshot)
		Expect(err == nil || errors.IsNotFound(err)).To(BeTrue())
		err = k8sClient.Delete(ctx, hasNewerPushSnapshot)
		Expect(err == nil || errors.IsNotFound(err)).To(BeTrue())
		err = k8sClient.Delete(ctx, hasCompWithNewerBuild)
		Expect(err == nil || errors.IsNotFound(err)).To(BeTrue())
		err = k8sClient.Delete(ctx, hasReleasePlan)
		Expect(err == nil || errors.IsNotFound(err)).To(BeTrue())
		err = k8sClient.Delete(ctx, hasInvalidOverrideSnapshot)
		Expect(err == nil || errors.IsNotFound(err)).To(BeTrue())
		err = k8sClient.Delete(ctx, hasComSnapshot1)
		Expect(err == nil || errors.IsNotFound(err)).To(BeTrue())
		err = k8sClient.Delete(ctx, hasComSnapshot2)
		Expect(err == nil || errors.IsNotFound(err)).To(BeTrue())
		err = k8sClient.Delete(ctx, hasComSnapshot3)
		Expect(err == nil || errors.IsNotFound(err)).To(BeTrue())
		err = k8sClient.Delete(ctx, hasComSnapshot4)
		Expect(err == nil || errors.IsNotFound(err)).To(BeTrue())
		err = k8sClient.Delete(ctx, buildPipelineRun1)
		Expect(err == nil || errors.IsNotFound(err)).To(BeTrue())
		err = k8sClient.Delete(ctx, integrationPipelineRunOld)
		Expect(err == nil || errors.IsNotFound(err)).To(BeTrue())
	})

	AfterAll(func() {
		err := k8sClient.Delete(ctx, hasApp)
		Expect(err == nil || errors.IsNotFound(err)).To(BeTrue())
		err = k8sClient.Delete(ctx, hasComp)
		Expect(err == nil || errors.IsNotFound(err)).To(BeTrue())
		err = k8sClient.Delete(ctx, hasCompMissingImageDigest)
		Expect(err == nil || errors.IsNotFound(err)).To(BeTrue())
		err = k8sClient.Delete(ctx, hasCompWithValidImage)
		Expect(err == nil || errors.IsNotFound(err)).To(BeTrue())
		err = k8sClient.Delete(ctx, integrationTestScenario)
		Expect(err == nil || errors.IsNotFound(err)).To(BeTrue())
		err = k8sClient.Delete(ctx, testReleasePlan)
		Expect(err == nil || errors.IsNotFound(err)).To(BeTrue())
		err = k8sClient.Delete(ctx, hasCom1)
		Expect(err == nil || errors.IsNotFound(err)).To(BeTrue())
		err = k8sClient.Delete(ctx, hasCom3)
		Expect(err == nil || errors.IsNotFound(err)).To(BeTrue())
	})

	When("adapter is created for Snapshot hasSnapshot", func() {
		var buf bytes.Buffer

		It("can create a new Adapter instance [APPLICATION]", func() {
			Expect(reflect.TypeOf(NewAdapterWithApplication(ctx, hasSnapshot, hasApp, logger, loader.NewMockLoader(), k8sClient))).To(Equal(reflect.TypeOf(&Adapter{})))
		})

		It("can create a new Adapter instance", func() {
			Expect(reflect.TypeOf(NewAdapter(ctx, hasCGSnapshot, hasCompGroup, logger, loader.NewMockLoader(), k8sClient))).To(Equal(reflect.TypeOf(&Adapter{})))
		})

		It("ensures the integrationTestPipelines are created", func() {
			log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}
			adapter = NewAdapter(ctx, hasCGSnapshot, hasCompGroup, log, loader.NewMockLoader(), k8sClient)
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
					Resource:   hasCGSnapshot,
				},
				{
					ContextKey: loader.SnapshotComponentsContextKey,
					Resource:   []applicationapiv1alpha1.Component{*hasComp},
				},
				{
					ContextKey: loader.AllIntegrationTestScenariosForComponentGroupContextKey,
					Resource:   []v1beta2.IntegrationTestScenario{*integrationTestScenario},
				},
				{
					ContextKey: loader.RequiredIntegrationTestScenariosForSnapshotContextKey,
					Resource:   []v1beta2.IntegrationTestScenario{*integrationTestScenario},
				},
			})

			result, err := adapter.EnsureIntegrationPipelineRunsExist()
			Expect(result.CancelRequest).To(BeFalse())
			Expect(result.RequeueRequest).To(BeFalse())
			Expect(err).ToNot(HaveOccurred())

			requiredIntegrationTestScenarios, err := adapter.loader.GetRequiredIntegrationTestScenariosForSnapshot(adapter.context, k8sClient, hasCompGroup, hasCGSnapshot)
			Expect(err).ToNot(HaveOccurred())
			Expect(requiredIntegrationTestScenarios).NotTo(BeNil())
			expectedLogEntry := "Creating new pipelinerun for integrationTestscenario integrationTestScenario.Name example-pass"
			Expect(buf.String()).Should(ContainSubstring(expectedLogEntry))
			expectedLogEntry = "Snapshot integration status marked as In Progress. Snapshot starts being tested by the integrationPipelineRun"
			Expect(buf.String()).Should(ContainSubstring(expectedLogEntry))

			// Snapshot must have InProgress tests
			statuses, err := gitops.NewSnapshotIntegrationTestStatusesFromSnapshot(hasCGSnapshot)
			Expect(err).ToNot(HaveOccurred())
			detail, ok := statuses.GetScenarioStatus(integrationTestScenario.Name)
			Expect(ok).To(BeTrue())
			Expect(detail.Status).To(Equal(intgteststat.IntegrationTestStatusInProgress))

			integrationPipelineRuns := []tektonv1.PipelineRun{}
			Eventually(func() error {
				integrationPipelineRuns, err = adapter.loader.GetAllIntegrationPipelineRunsForSnapshot(adapter.context, k8sClient, hasCGSnapshot)
				if err != nil {
					return err
				}

				if expected, got := 1, len(integrationPipelineRuns); expected != got {
					return fmt.Errorf("found %d PipelineRuns, expected: %d", got, expected)
				}
				return nil
			}, time.Second*10).Should(Succeed())

			Expect(integrationPipelineRuns).To(HaveLen(1))
			Expect(k8sClient.Delete(adapter.context, &integrationPipelineRuns[0])).Should(Succeed())

			// It will not re-trigger integration pipelineRuns
			result, err = adapter.EnsureIntegrationPipelineRunsExist()
			Expect(result.CancelRequest).To(BeFalse())
			Expect(result.RequeueRequest).To(BeFalse())
			Expect(err).ToNot(HaveOccurred())

			Eventually(func() error {
				integrationPipelineRuns, err = adapter.loader.GetAllIntegrationPipelineRunsForSnapshot(adapter.context, k8sClient, hasCGSnapshot)
				if err != nil {
					return err
				}

				if expected, got := 1, len(integrationPipelineRuns); expected != got {
					return fmt.Errorf("found %d PipelineRuns, expected: %d", got, expected)
				}
				return nil
			}, time.Second*10).Should(Succeed())
		})

		It("ensures global Component Image will not be updated in the PR context", func() {
			adapter.snapshot = hasSnapshotPR

			Eventually(func() bool {
				result, err := adapter.EnsureGlobalCandidateImageUpdated()
				return !result.CancelRequest && err == nil
			}, time.Second*10).Should(BeTrue())

			Expect(hasComp.Status.LastBuiltCommit).To(Equal(""))
		})

		It("ensures Release created successfully", func() {
			log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}

			err := gitops.MarkSnapshotIntegrationStatusAsFinished(ctx, k8sClient, hasCGSnapshot, "Snapshot integration status condition is finished since all testing pipelines completed")
			Expect(err).ToNot(HaveOccurred())
			err = gitops.MarkSnapshotAsPassed(ctx, k8sClient, hasCGSnapshot, "test passed")
			Expect(err).To(Succeed())
			Expect(gitops.HaveAppStudioTestsFinished(hasCGSnapshot)).To(BeTrue())
			Expect(gitops.HaveAppStudioTestsSucceeded(hasCGSnapshot)).To(BeTrue())
			adapter = NewAdapter(ctx, hasCGSnapshot, hasCompGroup, log, loader.NewMockLoader(), k8sClient)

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
					Resource:   hasCGSnapshot,
				},
				{
					ContextKey: loader.AutoReleasePlansContextKey,
					Resource:   []releasev1alpha1.ReleasePlan{*testReleasePlan},
				},
				{
					ContextKey: loader.ReleaseContextKey,
					Resource:   &releasev1alpha1.Release{},
				},
			})

			Eventually(func() bool {
				result, err := adapter.EnsureAllReleasesExist()
				return !result.CancelRequest && err == nil
			}, time.Second*10).Should(BeTrue())

			Eventually(func() bool {
				err := k8sClient.Get(ctx, types.NamespacedName{
					Name:      hasCGSnapshot.Name,
					Namespace: "default",
				}, hasCGSnapshot)
				return err == nil && gitops.IsSnapshotMarkedAsAutoReleased(hasCGSnapshot)
			}, time.Second*10).Should(BeTrue())

			// Check if the adapter function detects that it already released the snapshot
			result, err := adapter.EnsureAllReleasesExist()
			Expect(err).ShouldNot(HaveOccurred())
			Expect(result.CancelRequest).To(BeFalse())

			expectedLogEntry := "The Snapshot was previously auto-released, skipping auto-release."
			Expect(buf.String()).Should(ContainSubstring(expectedLogEntry))

			condition := meta.FindStatusCondition(hasCGSnapshot.Status.Conditions, gitops.SnapshotAutoReleasedCondition)
			Expect(condition.Message).To(Equal("The Snapshot was auto-released"))
		})

		It("no action when EnsureAllReleasesExist function runs when AppStudio Tests failed and the snapshot is invalid", func() {
			log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}

			// Set the snapshot up for failure by setting its status as failed and invalid
			// as well as marking it as PaC pull request event type
			err := gitops.MarkSnapshotAsFailed(ctx, k8sClient, hasCGSnapshot, "test failed")
			Expect(err).ShouldNot(HaveOccurred())
			gitops.SetSnapshotIntegrationStatusAsInvalid(hasCGSnapshot, "snapshot invalid")
			hasCGSnapshot.Labels[gitops.PipelineAsCodeEventTypeLabel] = gitops.PipelineAsCodePullRequestType
			hasCGSnapshot.Labels[gitops.PipelineAsCodePullRequestAnnotation] = "1"
			hasCGSnapshot.Labels[gitops.AutoReleaseLabel] = "false"
			Expect(gitops.HaveAppStudioTestsSucceeded(hasCGSnapshot)).To(BeFalse())
			Expect(gitops.IsSnapshotValid(hasCGSnapshot)).To(BeFalse())

			adapter = NewAdapter(ctx, hasCGSnapshot, hasCompGroup, log, loader.NewMockLoader(), k8sClient)
			Eventually(func() bool {
				result, err := adapter.EnsureAllReleasesExist()
				return !result.CancelRequest && err == nil
			}, time.Second*10).Should(BeTrue())

			expectedLogEntry := "The Snapshot won't be released"
			Expect(buf.String()).Should(ContainSubstring(expectedLogEntry))
			expectedLogEntry = "the Snapshot hasn't passed all required integration tests"
			Expect(buf.String()).Should(ContainSubstring(expectedLogEntry))
			expectedLogEntry = "the Snapshot is invalid"
			Expect(buf.String()).Should(ContainSubstring(expectedLogEntry))
			expectedLogEntry = "the Snapshot was created for a PaC pull request event"
			Expect(buf.String()).Should(ContainSubstring(expectedLogEntry))
			expectedLogEntry = fmt.Sprintf("the Snapshot '%s' label is 'false'", gitops.AutoReleaseLabel)
			Expect(buf.String()).Should(ContainSubstring(expectedLogEntry))
		})

		It("ensures build, PaC, test, and custom labels/annotations are propagated from snapshot to Integration test PLR", func() {
			adapter = NewAdapter(ctx, hasCGSnapshot, hasCompGroup, logger, loader.NewMockLoader(), k8sClient)
			pipelineRun, err := adapter.createIntegrationPipelineRun(integrationTestScenario)
			Expect(err).ToNot(HaveOccurred())
			Expect(pipelineRun).ToNot(BeNil())

			// build annotations and labels prefixed with `build.appstudio` are copied
			annotation, found := pipelineRun.GetAnnotations()["build.appstudio.redhat.com/commit_sha"]
			Expect(found).To(BeTrue())
			Expect(annotation).To(Equal("6c65b2fcaea3e1a0a92476c8b5dc89e92a85f025"))

			label, found := pipelineRun.GetLabels()["build.appstudio.redhat.com/pipeline"]
			Expect(found).To(BeTrue())
			Expect(label).To(Equal("enterprise-contract"))

			// Pac labels prefixed with 'pac.test.appstudio.openshift.io' are copied
			_, found = hasCGSnapshot.GetLabels()[gitops.PipelineAsCodeEventTypeLabel]
			Expect(found).To(BeTrue())
			label, found = pipelineRun.GetLabels()[gitops.PipelineAsCodeEventTypeLabel]
			Expect(found).To(BeTrue())
			Expect(label).To(Equal(hasCGSnapshot.GetLabels()[gitops.PipelineAsCodeEventTypeLabel]))

			// test labels prefixed with 'test.appstudio.openshift.io' are copied
			_, found = hasCGSnapshot.GetLabels()[gitops.SnapshotTypeLabel]
			Expect(found).To(BeTrue())
			label, found = pipelineRun.GetLabels()[gitops.SnapshotTypeLabel]
			Expect(found).To(BeTrue())
			Expect(label).To(Equal(hasCGSnapshot.GetLabels()[gitops.SnapshotTypeLabel]))

			// custom labels prefixed with 'custom.appstudio.openshift.io' are copied
			_, found = hasCGSnapshot.GetLabels()[customLabel]
			Expect(found).To(BeTrue())
			label, found = pipelineRun.GetLabels()[customLabel]
			Expect(found).To(BeTrue())
			Expect(label).To(Equal(hasCGSnapshot.GetLabels()[customLabel]))

		})

		It("ensures other labels/annotations are NOT propagated from snapshot to Integration test PLR", func() {
			pipelineRun, err := adapter.createIntegrationPipelineRun(integrationTestScenario)
			Expect(err).ToNot(HaveOccurred())
			Expect(pipelineRun).ToNot(BeNil())

			// build annotations non-prefixed with 'build.appstudio' are not copied
			_, found := hasCGSnapshot.GetAnnotations()["appstudio.redhat.com/updateComponentOnSuccess"]
			Expect(found).To(BeTrue())
			_, found = pipelineRun.GetAnnotations()["appstudio.redhat.com/updateComponentOnSuccess"]
			Expect(found).To(BeFalse())
		})

		It("keeps the shared runner when the scenario does not opt in to the component service account", func() {
			adapter = NewAdapter(ctx, hasCGSnapshot, hasCompGroup, logger, loader.NewMockLoader(), k8sClient)
			pipelineRun, err := adapter.createIntegrationPipelineRun(integrationTestScenario)
			Expect(err).ToNot(HaveOccurred())
			Expect(pipelineRun).ToNot(BeNil())

			Expect(pipelineRun.Spec.TaskRunTemplate.ServiceAccountName).To(Equal(tektonconsts.DefaultIntegrationPipelineServiceAccount))
			Expect(pipelineRun.Annotations).NotTo(HaveKey(tektonconsts.ServiceAccountFallbackAnnotation))
			Expect(pipelineRun.Annotations).NotTo(HaveKey(tektonconsts.ComponentServiceAccountAnnotation))
		})

		It("ensures the Integration test PLR falls back to the shared runner when no push secret can be linked", func() {
			serviceAccountName := tektonconsts.DefaultIntegrationPipelineServiceAccount
			adapter = NewAdapter(ctx, hasCGSnapshot, hasCompGroup, logger, loader.NewMockLoader(), k8sClient)

			pipelineRun, err := adapter.createIntegrationPipelineRun(withComponentServiceAccount(integrationTestScenario))
			Expect(err).ToNot(HaveOccurred())
			Expect(pipelineRun).ToNot(BeNil())

			Expect(pipelineRun.Spec.TaskRunTemplate.ServiceAccountName).To(Equal(serviceAccountName))
			Expect(pipelineRun.Annotations).To(HaveKeyWithValue(tektonconsts.ServiceAccountFallbackAnnotation, tektonconsts.ServiceAccountFallbackNoPushSecret))
			Expect(pipelineRun.Annotations).To(HaveKeyWithValue(tektonconsts.ComponentServiceAccountAnnotation, "true"))
		})

		Context("When the component's push secret is linked before the PipelineRun is created", func() {
			const (
				componentName  = "component-sample"
				accountName    = "its-pipeline-component-sample"
				pushSecretName = "imagerepository-for-app-component-sample-image-push"
			)

			var (
				buf bytes.Buffer
				log helpers.IntegrationLogger
			)

			// listContext returns a context in which the loader answers the list of the component's
			// ImageRepositories with imageRepositories or, when it is set, with listErr.
			listContext := func(imageRepositories []imagerepositoryv1alpha1.ImageRepository, listErr error) context.Context {
				return toolkit.GetMockedContext(ctx, []toolkit.MockData{
					{ContextKey: loader.ImageRepositoriesContextKey, Resource: imageRepositories, Err: listErr},
				})
			}

			// newLinkAdapter returns an adapter on a fake client that holds objs. Its loader answers the list
			// of the component's ImageRepositories as listContext says.
			newLinkAdapter := func(snapshot *applicationapiv1alpha1.Snapshot, imageRepositories []imagerepositoryv1alpha1.ImageRepository, listErr error, objs ...client.Object) *Adapter {
				scheme := runtime.NewScheme()
				Expect(corev1.AddToScheme(scheme)).To(Succeed())
				Expect(applicationapiv1alpha1.AddToScheme(scheme)).To(Succeed())
				Expect(tektonv1.AddToScheme(scheme)).To(Succeed())
				Expect(resolutionv1beta1.AddToScheme(scheme)).To(Succeed())
				fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
				return NewAdapter(listContext(imageRepositories, listErr), snapshot.DeepCopy(), hasCompGroup, log, loader.NewMockLoader(), fakeClient)
			}

			account := func() *corev1.ServiceAccount {
				return &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: accountName, Namespace: "default"}}
			}

			// imageRepositories is what the loader finds for a provisioned component: one ImageRepository
			// whose status names the push secret.
			imageRepositories := func() []imagerepositoryv1alpha1.ImageRepository {
				ir := imagerepositoryv1alpha1.ImageRepository{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "imagerepository-for-app-component-sample",
						Namespace: "default",
						Labels:    map[string]string{tektonconsts.ImageRepositoryComponentLabel: componentName},
					},
				}
				ir.Status.Credentials.PushSecretName = pushSecretName
				return []imagerepositoryv1alpha1.ImageRepository{ir}
			}

			linkedSecrets := func(linkAdapter *Adapter) []corev1.ObjectReference {
				sa := &corev1.ServiceAccount{}
				Expect(linkAdapter.client.Get(ctx, types.NamespacedName{Name: accountName, Namespace: "default"}, sa)).To(Succeed())
				return sa.Secrets
			}

			BeforeEach(func() {
				buf.Reset()
				log = helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}
			})

			Context("When the imagePullSecrets of the PipelineRun are set", func() {
				const runnerName = tektonconsts.DefaultIntegrationPipelineServiceAccount

				// pulling is a ServiceAccount whose imagePullSecrets list has pullSecretNames.
				pulling := func(name string, pullSecretNames ...string) *corev1.ServiceAccount {
					sa := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"}}
					for _, pullSecretName := range pullSecretNames {
						sa.ImagePullSecrets = append(sa.ImagePullSecrets, corev1.LocalObjectReference{Name: pullSecretName})
					}
					return sa
				}
				// runAs is a PipelineRun that runs as name, with one task for each of taskAccountNames.
				runAs := func(name string, taskAccountNames ...string) *tekton.IntegrationPipelineRun {
					pipelineRun := &tekton.IntegrationPipelineRun{}
					pipelineRun.Spec.TaskRunTemplate.ServiceAccountName = name
					for _, taskAccountName := range taskAccountNames {
						pipelineRun.Spec.TaskRunSpecs = append(pipelineRun.Spec.TaskRunSpecs, tektonv1.PipelineTaskRunSpec{ServiceAccountName: taskAccountName})
					}
					return pipelineRun
				}
				refs := func(names ...string) []corev1.LocalObjectReference {
					return pulling("", names...).ImagePullSecrets
				}

				It("should name the pull secrets of the shared runner and the account, and those of another account for its task", func() {
					linkAdapter := newLinkAdapter(hasCGSnapshot, imageRepositories(), nil, pulling(runnerName, "runner-pull", "", "shared", "runner-pull"),
						pulling(accountName, "shared", "account-pull"), pulling("other-account", "other-pull"))

					pipelineRun := runAs(accountName, "other-account", "missing-account", runnerName)
					Expect(linkAdapter.addImagePullSecrets(pipelineRun, accountName)).To(Succeed())
					Expect(pipelineRun.Spec.TaskRunTemplate.PodTemplate.ImagePullSecrets).To(Equal(refs("runner-pull", "shared", "account-pull")))
					Expect(pipelineRun.Spec.TaskRunSpecs[0].PodTemplate.ImagePullSecrets).To(Equal(refs("other-pull")))
					Expect(pipelineRun.Spec.TaskRunSpecs[1].PodTemplate).To(BeNil())
					Expect(pipelineRun.Spec.TaskRunSpecs[2].PodTemplate.ImagePullSecrets).To(Equal(refs("runner-pull", "shared")))

					// Through the creation of a PipelineRun, and nothing is written to the account's imagePullSecrets.
					created, err := linkAdapter.createIntegrationPipelineRun(withComponentServiceAccount(integrationTestScenario))
					Expect(err).NotTo(HaveOccurred())
					Expect(created.Spec.TaskRunTemplate.PodTemplate.ImagePullSecrets).To(Equal(refs("runner-pull", "shared", "account-pull")))
					sa := &corev1.ServiceAccount{}
					Expect(linkAdapter.client.Get(ctx, types.NamespacedName{Name: accountName, Namespace: "default"}, sa)).To(Succeed())
					Expect(sa.ImagePullSecrets).To(Equal(refs("shared", "account-pull")))

					// The link step is done for this pass, so a failing read is the one for the imagePullSecrets.
					linkAdapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
						{ContextKey: loader.ServiceAccountContextKey, Err: errors.NewServiceUnavailable("the API server is busy")},
					})
					_, err = linkAdapter.createIntegrationPipelineRun(withComponentServiceAccount(integrationTestScenario))
					Expect(isRetryablePipelineRunCreationError(err)).To(BeTrue())
				})

				It("should set nothing when the PipelineRun does not run as the account, has its own list, or the shared runner lists none", func() {
					linkAdapter := newLinkAdapter(hasCGSnapshot, nil, nil, pulling(runnerName, "runner-pull"), pulling(accountName), pulling("other-account", "other-pull"))

					onRunner := runAs(runnerName)
					Expect(linkAdapter.addImagePullSecrets(onRunner, runnerName)).To(Succeed())
					Expect(onRunner.Spec.TaskRunTemplate.PodTemplate).To(BeNil())

					onThirdAccount := runAs("my-own-account")
					Expect(linkAdapter.addImagePullSecrets(onThirdAccount, accountName)).To(Succeed())
					Expect(onThirdAccount.Spec.TaskRunTemplate.PodTemplate).To(BeNil())

					withOwnList := runAs(accountName, "other-account").WithImagePullSecrets(accountName, []string{"own"})
					Expect(linkAdapter.addImagePullSecrets(withOwnList, accountName)).To(Succeed())
					Expect(withOwnList.Spec.TaskRunTemplate.PodTemplate.ImagePullSecrets).To(Equal(refs("own")))
					Expect(withOwnList.Spec.TaskRunSpecs[0].PodTemplate).To(BeNil())

					linkAdapter = newLinkAdapter(hasCGSnapshot, nil, nil, pulling(runnerName), pulling(accountName, "account-pull"))
					runnerListsNone := runAs(accountName)
					Expect(linkAdapter.addImagePullSecrets(runnerListsNone, accountName)).To(Succeed())
					Expect(runnerListsNone.Spec.TaskRunTemplate.PodTemplate).To(BeNil())
				})

				It("should set nothing and log a failure to read an account that is not retryable", func() {
					linkAdapter := newLinkAdapter(hasCGSnapshot, nil, nil, pulling(runnerName, "runner-pull"))
					linkAdapter.client = interceptor.NewClient(linkAdapter.client.(client.WithWatch), interceptor.Funcs{
						Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
							if key.Name == accountName {
								return fmt.Errorf("the account cannot be decoded")
							}
							return c.Get(ctx, key, obj, opts...)
						},
					})

					pipelineRun := runAs(accountName)
					Expect(linkAdapter.addImagePullSecrets(pipelineRun, accountName)).To(Succeed())
					Expect(pipelineRun.Spec.TaskRunTemplate.PodTemplate).To(BeNil())
					Expect(buf.String()).To(ContainSubstring("Failed to read a ServiceAccount, the PipelineRun gets no imagePullSecrets"))
				})
			})

			It("links the push secret once per pass and reports no fallback", func() {
				linkAdapter := newLinkAdapter(hasCGSnapshot, imageRepositories(), nil, account())

				reason, err := linkAdapter.linkComponentPushSecret(componentName)
				Expect(err).NotTo(HaveOccurred())
				Expect(reason).To(BeEmpty())

				// A second list in the same pass would fail this call.
				linkAdapter.context = listContext(nil, errors.NewServiceUnavailable("the API server is busy"))
				reason, err = linkAdapter.linkComponentPushSecret(componentName)
				Expect(err).NotTo(HaveOccurred())
				Expect(reason).To(BeEmpty())

				Expect(linkedSecrets(linkAdapter)).To(Equal([]corev1.ObjectReference{
					{Name: pushSecretName}, {Name: tektonconsts.DefaultIntegrationPipelineImagePullSecretName},
				}))
			})

			It("reports no-push-secret when the Component has no push secret", func() {
				linkAdapter := newLinkAdapter(hasCGSnapshot, nil, nil, account())

				reason, err := linkAdapter.linkComponentPushSecret(componentName)
				Expect(err).NotTo(HaveOccurred())
				Expect(reason).To(Equal(tektonconsts.ServiceAccountFallbackNoPushSecret))
				Expect(linkedSecrets(linkAdapter)).To(BeEmpty())
				Expect(buf.String()).To(ContainSubstring("Found no push secret to link"))
			})

			It("reports no-push-secret when the cluster does not serve the ImageRepository kind", func() {
				noKind := &meta.NoKindMatchError{GroupKind: imagerepositoryv1alpha1.GroupVersion.WithKind("ImageRepository").GroupKind()}
				linkAdapter := newLinkAdapter(hasCGSnapshot, nil, noKind, account())

				reason, err := linkAdapter.linkComponentPushSecret(componentName)
				Expect(err).NotTo(HaveOccurred())
				Expect(reason).To(Equal(tektonconsts.ServiceAccountFallbackNoPushSecret))
				Expect(buf.String()).To(ContainSubstring("Found no push secret to link"))
			})

			It("reports no-push-secret and logs the error when the link fails for good", func() {
				forbidden := errors.NewForbidden(corev1.Resource("imagerepositories"), "", nil)
				linkAdapter := newLinkAdapter(hasCGSnapshot, nil, forbidden, account())

				reason, err := linkAdapter.linkComponentPushSecret(componentName)
				Expect(err).NotTo(HaveOccurred())
				Expect(reason).To(Equal(tektonconsts.ServiceAccountFallbackNoPushSecret))
				Expect(buf.String()).To(ContainSubstring("Failed to link the component's push secret"))
			})

			It("returns a retryable failure and tries again on the next call", func() {
				linkAdapter := newLinkAdapter(hasCGSnapshot, nil, errors.NewServiceUnavailable("the API server is busy"), account())

				_, err := linkAdapter.linkComponentPushSecret(componentName)
				Expect(isRetryablePipelineRunCreationError(err)).To(BeTrue())
				Expect(linkAdapter.pushSecretLinkChecked).To(BeFalse())

				// The pass did not record an outcome, so this call lists again and fails again.
				_, err = linkAdapter.linkComponentPushSecret(componentName)
				Expect(isRetryablePipelineRunCreationError(err)).To(BeTrue())
			})

			It("adds the component image params for an opted-in scenario or a definition that names the account", func() {
				linkAdapter := newLinkAdapter(hasCGSnapshot, nil, nil)

				Expect(linkAdapter.shouldAddComponentImageParams(integrationTestScenario, "")).To(BeFalse())
				Expect(linkAdapter.shouldAddComponentImageParams(integrationTestScenario, "my-own-account")).To(BeFalse())
				Expect(linkAdapter.shouldAddComponentImageParams(withComponentServiceAccount(integrationTestScenario), "")).To(BeTrue())
				Expect(linkAdapter.shouldAddComponentImageParams(withComponentServiceAccount(integrationTestScenario), "my-own-account")).To(BeTrue())
				Expect(linkAdapter.shouldAddComponentImageParams(integrationTestScenario, accountName)).To(BeTrue())
			})

			It("lists nothing when the PipelineRun definition names another account", func() {
				// A list in this pass would fail the call. Opting in does not override the named account.
				linkAdapter := newLinkAdapter(hasCGSnapshot, nil, errors.NewServiceUnavailable("the API server is busy"), account())

				_, reason, err := linkAdapter.selectPipelineServiceAccount(withComponentServiceAccount(integrationTestScenario), "my-own-account")
				Expect(err).NotTo(HaveOccurred())
				Expect(reason).To(BeEmpty())
				Expect(linkAdapter.pushSecretLinkChecked).To(BeFalse())
			})

			It("keeps the shared runner and links nothing when the scenario does not opt in", func() {
				// A list in this pass would fail the call.
				linkAdapter := newLinkAdapter(hasCGSnapshot, nil, errors.NewServiceUnavailable("the API server is busy"), account())
				disabled := integrationTestScenario.DeepCopy()
				metav1.SetMetaDataAnnotation(&disabled.ObjectMeta, tektonconsts.ComponentServiceAccountAnnotation, "false")

				for _, scenario := range []*v1beta2.IntegrationTestScenario{integrationTestScenario, disabled} {
					serviceAccountName, reason, err := linkAdapter.selectPipelineServiceAccount(scenario, "")
					Expect(err).NotTo(HaveOccurred())
					Expect(serviceAccountName).To(Equal(tektonconsts.DefaultIntegrationPipelineServiceAccount))
					Expect(reason).To(BeEmpty())
					Expect(linkAdapter.pushSecretLinkChecked).To(BeFalse())
				}
			})

			It("keeps its-pipeline-<component> named in the PipelineRun definition when nothing is linked or the account is missing", func() {
				for found, linkAdapter := range map[string]*Adapter{
					tektonconsts.ServiceAccountFallbackNoPushSecret:   newLinkAdapter(hasCGSnapshot, nil, nil, account()),
					tektonconsts.ServiceAccountFallbackAccountMissing: newLinkAdapter(hasCGSnapshot, imageRepositories(), nil),
				} {
					// Naming the account in the definition opts the run in without the annotation.
					serviceAccountName, reason, err := linkAdapter.selectPipelineServiceAccount(integrationTestScenario, accountName)
					Expect(err).NotTo(HaveOccurred())
					Expect(serviceAccountName).To(Equal(accountName), found)
					Expect(reason).To(BeEmpty(), found)
					Expect(linkAdapter.serviceAccountFallbackReason).To(Equal(found))
				}
			})

			It("uses the runner for a Snapshot that is not a component Snapshot or has no component label", func() {
				groupSnapshot := hasCGSnapshot.DeepCopy()
				groupSnapshot.Labels[gitops.SnapshotTypeLabel] = gitops.SnapshotGroupType
				unlabelledSnapshot := hasCGSnapshot.DeepCopy()
				delete(unlabelledSnapshot.Labels, gitops.SnapshotComponentLabel)

				for _, snapshot := range []*applicationapiv1alpha1.Snapshot{groupSnapshot, unlabelledSnapshot} {
					// A list for either Snapshot would fail the call. The annotation does not apply.
					linkAdapter := newLinkAdapter(snapshot, nil, errors.NewServiceUnavailable("the API server is busy"), account())

					serviceAccountName, reason, err := linkAdapter.selectPipelineServiceAccount(withComponentServiceAccount(integrationTestScenario), "")
					Expect(err).NotTo(HaveOccurred())
					Expect(serviceAccountName).To(Equal(tektonconsts.DefaultIntegrationPipelineServiceAccount))
					Expect(reason).To(BeEmpty())
				}
			})

			It("selects its-pipeline-<component> for a new-style component Snapshot", func() {
				newStyleSnapshot := hasCGSnapshot.DeepCopy()
				newStyleSnapshot.Labels = map[string]string{
					keys.Test("type").New:     gitops.SnapshotComponentType,
					keys.BuildComponent().New: componentName,
				}
				linkAdapter := newLinkAdapter(newStyleSnapshot, imageRepositories(), nil, account())
				scenario := integrationTestScenario.DeepCopy()
				metav1.SetMetaDataAnnotation(&scenario.ObjectMeta, keys.Test("component-service-account").New, "true")

				serviceAccountName, reason, err := linkAdapter.selectPipelineServiceAccount(scenario, "")
				Expect(err).NotTo(HaveOccurred())
				Expect(serviceAccountName).To(Equal(accountName))
				Expect(reason).To(BeEmpty())
			})

			It("runs a component Snapshot's PipelineRun as its-pipeline-<component> with the component image params", func() {
				snapshot := hasCGSnapshot.DeepCopy()
				snapshot.Spec.Components[0].ContainerImage = sample_image + "@" + sampleDigest
				linkAdapter := newLinkAdapter(snapshot, imageRepositories(), nil, account())

				pipelineRun, err := linkAdapter.createIntegrationPipelineRun(withComponentServiceAccount(integrationTestScenario))
				Expect(err).NotTo(HaveOccurred())
				Expect(pipelineRun.Spec.TaskRunTemplate.ServiceAccountName).To(Equal(accountName))
				Expect(pipelineRun.Annotations).NotTo(HaveKey(tektonconsts.ServiceAccountFallbackAnnotation))
				Expect(pipelineRun.Annotations).To(HaveKeyWithValue(tektonconsts.ComponentServiceAccountAnnotation, "true"))
				Expect(linkedSecrets(linkAdapter)).To(ContainElement(corev1.ObjectReference{Name: pushSecretName}))
				Expect(pipelineRun.Spec.Params).To(ContainElements(
					tektonv1.Param{Name: tektonconsts.ComponentImageUrlParamName, Value: tektonv1.ParamValue{Type: tektonv1.ParamTypeString, StringVal: sample_image}},
					tektonv1.Param{Name: tektonconsts.ComponentImageDigestParamName, Value: tektonv1.ParamValue{Type: tektonv1.ParamTypeString, StringVal: sampleDigest}},
				))
			})

			It("runs a component Snapshot's PipelineRun as the shared runner when the scenario does not opt in", func() {
				snapshot := hasCGSnapshot.DeepCopy()
				snapshot.Spec.Components[0].ContainerImage = sample_image + "@" + sampleDigest
				// A list in this pass would fail the call.
				linkAdapter := newLinkAdapter(snapshot, nil, errors.NewServiceUnavailable("the API server is busy"), account())

				pipelineRun, err := linkAdapter.createIntegrationPipelineRun(integrationTestScenario)
				Expect(err).NotTo(HaveOccurred())
				Expect(pipelineRun.Spec.TaskRunTemplate.ServiceAccountName).To(Equal(tektonconsts.DefaultIntegrationPipelineServiceAccount))
				Expect(pipelineRun.Annotations).NotTo(HaveKey(tektonconsts.ServiceAccountFallbackAnnotation))
				Expect(pipelineRun.Spec.Params).NotTo(ContainElement(HaveField("Name", tektonconsts.ComponentImageUrlParamName)))
				Expect(pipelineRun.Spec.Params).NotTo(ContainElement(HaveField("Name", tektonconsts.ComponentImageDigestParamName)))
				Expect(linkAdapter.pushSecretLinkChecked).To(BeFalse())
				Expect(linkedSecrets(linkAdapter)).To(BeEmpty())
			})

			It("falls back to the runner with the reason in an annotation when the account cannot be used", func() {
				linkAdapter := newLinkAdapter(hasCGSnapshot, imageRepositories(), nil)

				pipelineRun, err := linkAdapter.createIntegrationPipelineRun(withComponentServiceAccount(integrationTestScenario))
				Expect(err).NotTo(HaveOccurred())
				Expect(pipelineRun.Spec.TaskRunTemplate.ServiceAccountName).To(Equal(tektonconsts.DefaultIntegrationPipelineServiceAccount))
				Expect(pipelineRun.Annotations).To(HaveKeyWithValue(tektonconsts.ServiceAccountFallbackAnnotation, tektonconsts.ServiceAccountFallbackAccountMissing))
			})

			It("creates no PipelineRun on a retryable failure", func() {
				linkAdapter := newLinkAdapter(hasCGSnapshot, nil, errors.NewServiceUnavailable("the API server is busy"), account())

				pipelineRun, err := linkAdapter.createIntegrationPipelineRun(withComponentServiceAccount(integrationTestScenario))
				Expect(isRetryablePipelineRunCreationError(err)).To(BeTrue())
				Expect(pipelineRun).To(BeNil())

				pipelineRuns := &tektonv1.PipelineRunList{}
				Expect(linkAdapter.client.List(ctx, pipelineRuns)).To(Succeed())
				Expect(pipelineRuns.Items).To(BeEmpty())
			})

			It("lists the ImageRepositories once for two scenarios and gives both runs the same account", func() {
				linkAdapter := newLinkAdapter(hasCGSnapshot, nil, nil, account())
				firstScenario := withComponentServiceAccount(integrationTestScenario)
				secondScenario := withComponentServiceAccount(integrationTestScenario)
				secondScenario.Name = "example-pass-2"

				firstRun, err := linkAdapter.createIntegrationPipelineRun(firstScenario)
				Expect(err).NotTo(HaveOccurred())

				// A second list in the same pass would fail this create.
				linkAdapter.context = listContext(nil, errors.NewServiceUnavailable("the API server is busy"))
				secondRun, err := linkAdapter.createIntegrationPipelineRun(secondScenario)
				Expect(err).NotTo(HaveOccurred())

				for _, pipelineRun := range []*tektonv1.PipelineRun{firstRun, secondRun} {
					Expect(pipelineRun.Spec.TaskRunTemplate.ServiceAccountName).To(Equal(tektonconsts.DefaultIntegrationPipelineServiceAccount))
					Expect(pipelineRun.Annotations).To(HaveKeyWithValue(tektonconsts.ServiceAccountFallbackAnnotation, tektonconsts.ServiceAccountFallbackNoPushSecret))
				}
			})

			It("links only for a scenario that opts in and leaves the other run on the shared runner", func() {
				snapshot := hasCGSnapshot.DeepCopy()
				snapshot.Spec.Components[0].ContainerImage = sample_image + "@" + sampleDigest
				// A list for the scenario that does not opt in would fail the call.
				linkAdapter := newLinkAdapter(snapshot, nil, errors.NewServiceUnavailable("the API server is busy"), account())

				plainRun, err := linkAdapter.createIntegrationPipelineRun(integrationTestScenario)
				Expect(err).NotTo(HaveOccurred())
				Expect(plainRun.Spec.TaskRunTemplate.ServiceAccountName).To(Equal(tektonconsts.DefaultIntegrationPipelineServiceAccount))
				Expect(plainRun.Annotations).NotTo(HaveKey(tektonconsts.ServiceAccountFallbackAnnotation))
				Expect(plainRun.Spec.Params).NotTo(ContainElement(HaveField("Name", tektonconsts.ComponentImageUrlParamName)))
				Expect(linkAdapter.pushSecretLinkChecked).To(BeFalse())

				linkAdapter.context = listContext(imageRepositories(), nil)
				optedRun, err := linkAdapter.createIntegrationPipelineRun(withComponentServiceAccount(integrationTestScenario))
				Expect(err).NotTo(HaveOccurred())
				Expect(optedRun.Spec.TaskRunTemplate.ServiceAccountName).To(Equal(accountName))
				Expect(optedRun.Annotations).NotTo(HaveKey(tektonconsts.ServiceAccountFallbackAnnotation))
				Expect(optedRun.Spec.Params).To(ContainElements(
					tektonv1.Param{Name: tektonconsts.ComponentImageUrlParamName, Value: tektonv1.ParamValue{Type: tektonv1.ParamTypeString, StringVal: sample_image}},
					tektonv1.Param{Name: tektonconsts.ComponentImageDigestParamName, Value: tektonv1.ParamValue{Type: tektonv1.ParamTypeString, StringVal: sampleDigest}},
				))
				Expect(linkedSecrets(linkAdapter)).To(ContainElement(corev1.ObjectReference{Name: pushSecretName}))
			})

			Context("When the secrets of the shared runner account are copied", func() {
				It("should link the push secret and log no failure when the namespace has no shared runner account", func() {
					linkAdapter := newLinkAdapter(hasCGSnapshot, imageRepositories(), nil, account())

					reason, err := linkAdapter.linkComponentPushSecret(componentName)
					Expect(err).NotTo(HaveOccurred())
					Expect(reason).To(BeEmpty())
					Expect(linkedSecrets(linkAdapter)).To(Equal([]corev1.ObjectReference{
						{Name: pushSecretName}, {Name: tektonconsts.DefaultIntegrationPipelineImagePullSecretName},
					}))
					Expect(buf.String()).NotTo(ContainSubstring("Failed to read the shared integration pipeline ServiceAccount"))
				})

				It("should return a retryable failure to read the shared runner, link nothing and copy its secrets on the next call", func() {
					runnerName := tektonconsts.DefaultIntegrationPipelineServiceAccount
					runner := &corev1.ServiceAccount{
						ObjectMeta: metav1.ObjectMeta{Name: runnerName, Namespace: "default"},
						Secrets:    []corev1.ObjectReference{{Name: runnerName + "-dockercfg-x7k2p"}, {Name: "user-login"}},
					}
					linkAdapter := newLinkAdapter(hasCGSnapshot, imageRepositories(), nil, account(), runner)

					// The list stays mocked next to the failing read: the fake client does not know the
					// ImageRepository kind.
					linkAdapter.context = toolkit.GetMockedContext(listContext(imageRepositories(), nil), []toolkit.MockData{
						{ContextKey: loader.ServiceAccountContextKey, Err: errors.NewServiceUnavailable("the API server is busy")},
					})
					_, err := linkAdapter.linkComponentPushSecret(componentName)
					Expect(isRetryablePipelineRunCreationError(err)).To(BeTrue())
					Expect(linkedSecrets(linkAdapter)).To(BeEmpty())
					Expect(linkAdapter.pushSecretLinkChecked).To(BeFalse())

					// A context without the ServiceAccount entry reads the runner from the fake client.
					linkAdapter.context = listContext(imageRepositories(), nil)
					reason, err := linkAdapter.linkComponentPushSecret(componentName)
					Expect(err).NotTo(HaveOccurred())
					Expect(reason).To(BeEmpty())
					Expect(linkedSecrets(linkAdapter)).To(Equal([]corev1.ObjectReference{
						{Name: pushSecretName}, {Name: tektonconsts.DefaultIntegrationPipelineImagePullSecretName}, {Name: "user-login"},
					}))
				})

				It("should log a failure to read the shared runner that is not retryable and still link the push secret", func() {
					linkAdapter := newLinkAdapter(hasCGSnapshot, imageRepositories(), nil, account())
					linkAdapter.context = toolkit.GetMockedContext(listContext(imageRepositories(), nil), []toolkit.MockData{
						{ContextKey: loader.ServiceAccountContextKey, Err: fmt.Errorf("the runner cannot be decoded")},
					})

					reason, err := linkAdapter.linkComponentPushSecret(componentName)
					Expect(err).NotTo(HaveOccurred())
					Expect(reason).To(BeEmpty())
					Expect(linkedSecrets(linkAdapter)).To(Equal([]corev1.ObjectReference{
						{Name: pushSecretName}, {Name: tektonconsts.DefaultIntegrationPipelineImagePullSecretName},
					}))
					Expect(buf.String()).To(ContainSubstring("Failed to read the shared integration pipeline ServiceAccount"))
				})
			})
		})

		When("snapshot is created", func() {
			It("ensures global Component Image and lastPromotedImage updated when override snapshot is created", func() {
				// ensure last promoted image is empty string
				hasComp.Status.LastPromotedImage = ""
				var buf bytes.Buffer
				log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}
				adapter = NewAdapter(ctx, hasOverRideSnapshot, hasCompGroup, log, loader.NewMockLoader(), k8sClient)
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
						Resource:   hasOverRideSnapshot,
					},
				})
				result, err := adapter.EnsureGlobalCandidateImageUpdated()
				Expect(err).ShouldNot(HaveOccurred())
				Expect(result.CancelRequest).To(BeFalse())

				Eventually(func() bool {
					err := k8sClient.Get(ctx, types.NamespacedName{
						Name:      hasOverRideSnapshot.Name,
						Namespace: "default",
					}, hasOverRideSnapshot)
					return err == nil && gitops.IsSnapshotMarkedAsAddedToGlobalCandidateList(hasOverRideSnapshot)
				}, time.Second*10).Should(BeTrue())

				// Check if the adapter function detects that it already promoted the snapshot component
				result, err = adapter.EnsureGlobalCandidateImageUpdated()
				Expect(err).ShouldNot(HaveOccurred())
				Expect(result.CancelRequest).To(BeFalse())

				expectedLogEntry := "The Snapshot's component was previously added to the global candidate list, skipping adding it."
				Expect(buf.String()).Should(ContainSubstring(expectedLogEntry))
			})

			It("ensures global Component Image updated when AppStudio Tests succeeded for override snapshot", func() {
				var buf bytes.Buffer
				log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}
				adapter.logger = log
				adapter.snapshot = hasOverRideSnapshot

				// don't update Global Candidate List for a snapshot if it is not override snapshot
				hasOverRideSnapshot.Labels[gitops.SnapshotTypeLabel] = ""

				result, err := adapter.EnsureGlobalCandidateImageUpdated()
				Expect(err).ShouldNot(HaveOccurred())
				Expect(result.CancelRequest).To(BeFalse())
				Expect(result.RequeueRequest).To(BeFalse())
				expectedLogEntry := "The Snapshot was not override type, will not update the global candidate list"
				Expect(buf.String()).Should(ContainSubstring(expectedLogEntry))

				// update Glocal Candidate List for the component in a override snapshot
				hasOverRideSnapshot.Labels[gitops.SnapshotTypeLabel] = gitops.SnapshotOverrideType
				adapter.snapshot = hasOverRideSnapshot
				result, err = adapter.EnsureGlobalCandidateImageUpdated()
				Expect(err).ShouldNot(HaveOccurred())
				Expect(result.CancelRequest).To(BeFalse())
			})

			It("Doesn't update Global candidate list for the component included in an override snapshot but doesn't exist [APPLICATION]", func() {
				var buf bytes.Buffer
				log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}
				hasOverRideSnapshot.Spec.Components = []applicationapiv1alpha1.SnapshotComponent{
					{
						Name: "nonexisting-component",
					},
					{
						Name:           hasCompMissingImageDigest.Name,
						ContainerImage: sample_image,
						Source: applicationapiv1alpha1.ComponentSource{
							ComponentSourceUnion: applicationapiv1alpha1.ComponentSourceUnion{
								GitSource: &applicationapiv1alpha1.GitSource{
									URL:      SampleRepoLink,
									Revision: sample_revision,
								},
							},
						},
					},
				}
				adapter = NewAdapterWithApplication(ctx, hasOverRideSnapshot, hasApp, log, loader.NewMockLoader(), k8sClient)
				result, err := adapter.EnsureGlobalCandidateImageUpdated()
				Expect(err).ShouldNot(HaveOccurred())
				Expect(result.CancelRequest).To(BeFalse())
				Expect(result.RequeueRequest).To(BeFalse())
				// don't update Global Candidate List for the component included in a override snapshot but doesn't existw
				expectedLogEntry := "Failed to get component from application, won't update global candidate list for this component"
				Expect(buf.String()).Should(ContainSubstring(expectedLogEntry))
				expectedLogEntry = "containerImage cannot be updated to component Global Candidate List due to invalid digest in containerImage"
				Expect(buf.String()).Should(ContainSubstring(expectedLogEntry))
			})
		})

		When("pull request updates repo with integration test", func() {

			const (
				sourceRepoUrl = "https://github.com/test/integration-examples"             // is without .git suffix
				targetRepoUrl = "https://github.com/redhat-appstudio/integration-examples" // is without .git suffix
			)

			It("pullrequest source repo reference and URL should be used for pipelinerun resourcekind", func() {
				resolutionRequest := resolutionv1beta1.ResolutionRequest{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "sample-resolutionrequest",
						Namespace: "default",
					},
					Spec: resolutionv1beta1.ResolutionRequestSpec{
						Params: []tektonv1.Param{
							{
								Name: "url",
								Value: tektonv1.ParamValue{
									Type:      tektonv1.ParamTypeString,
									StringVal: sourceRepoUrl,
								},
							},
							{
								Name: "pathInRepo",
								Value: tektonv1.ParamValue{
									Type:      tektonv1.ParamTypeString,
									StringVal: "pipelineruns/integration_pipelinerun_pass.yaml",
								},
							},
							{
								Name: "revision",
								Value: tektonv1.ParamValue{
									Type:      tektonv1.ParamTypeString,
									StringVal: sourceRepoRef,
								},
							},
						},
					},
					Status: resolutionv1beta1.ResolutionRequestStatus{
						ResolutionRequestStatusFields: resolutionv1beta1.ResolutionRequestStatusFields{
							Data: tekton.GenerateCleanData(expectedPipelineYAML),
						},
						Status: v1.Status{
							Conditions: []apis.Condition{
								{
									Type:   apis.ConditionSucceeded,
									Status: corev1.ConditionTrue,
								},
							},
						},
					},
				}
				hasSnapshotPR.Annotations[gitops.PipelineAsCodeRepoURLAnnotation] = targetRepoUrl
				hasSnapshotPR.Annotations[gitops.PipelineAsCodeTargetBranchAnnotation] = "main"
				hasSnapshotPR.Annotations[gitops.PipelineAsCodeGitSourceURLAnnotation] = sourceRepoUrl
				hasSnapshotPR.Annotations[gitops.PipelineAsCodeSHAAnnotation] = "main"

				integrationTestScenarioWithTrailingSlash := integrationTestScenario.DeepCopy()
				integrationTestScenarioWithTrailingSlash.Spec.ResolverRef = v1beta2.ResolverRef{
					Resolver: "git",
					Params: []v1beta2.ResolverParameter{
						{
							Name:  "url",
							Value: targetRepoUrl + "/",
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
					ResourceKind: tektonconsts.ResourceKindPipelineRun,
				}
				var buf bytes.Buffer
				log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}
				adapter = NewAdapter(ctx, hasSnapshotPR, hasCompGroup, log, loader.NewMockLoader(), k8sClient)
				adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
					{
						ContextKey: loader.ResolutionRequestContextKey,
						Resource:   resolutionRequest,
					},
				})

				pipelineRun, err := adapter.createIntegrationPipelineRun(integrationTestScenarioWithTrailingSlash)
				Expect(err).ToNot(HaveOccurred())
				Expect(pipelineRun).ToNot(BeNil())
				Expect(buf.String()).Should(ContainSubstring("using the integration test pipeline/pipelinerun from the pr of snapshot integrationTestScneario.Name example-pass snapshot.Name snapshotpr-sample resourceKind pipelinerun"))

				expectedPipelinerun, err := tekton.ConvertStringToPipelinerun(expectedPipelineYAML)
				Expect(err).ToNot(HaveOccurred())

				foundUrl := false
				foundRevision := false

				for _, param := range pipelineRun.Spec.PipelineRef.Params {
					for _, expectedParam := range expectedPipelinerun.Spec.PipelineRef.Params {
						if param.Name == "url" && expectedParam.Name == "url" {
							foundUrl = true
							Expect(param.Value.StringVal).To(Equal(expectedParam.Value.StringVal)) // must have .git suffix
						}
						if param.Name == "revision" && expectedParam.Name == "revision" {
							foundRevision = true
							Expect(param.Value.StringVal).To(Equal(expectedParam.Value.StringVal))
						}
					}
				}
				Expect(foundUrl).To(BeTrue())
				Expect(foundRevision).To(BeTrue())
			})

			It("pullrequest source repo reference and URL should be used for pipeline resourcekind", func() {
				hasSnapshotPR.Annotations[gitops.PipelineAsCodeGitSourceURLAnnotation] = sourceRepoUrl
				hasSnapshotPR.Annotations[gitops.PipelineAsCodeSHAAnnotation] = sourceRepoRef
				hasSnapshotPR.Annotations[gitops.PipelineAsCodeRepoURLAnnotation] = targetRepoUrl
				hasSnapshotPR.Annotations[gitops.PipelineAsCodeTargetBranchAnnotation] = "main"
				integrationTestScenarioWithTrailingSlash := integrationTestScenario.DeepCopy()
				integrationTestScenarioWithTrailingSlash.Spec.ResolverRef = v1beta2.ResolverRef{
					Resolver: "git",
					Params: []v1beta2.ResolverParameter{
						{
							Name:  "url",
							Value: targetRepoUrl + "/",
						},
						{
							Name:  "revision",
							Value: "main",
						},
						{
							Name:  "pathInRepo",
							Value: "pipelines/integration_pipeline_pass.yaml",
						},
					},
					ResourceKind: tektonconsts.ResourceKindPipeline,
				}
				var buf bytes.Buffer
				log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}
				adapter.logger = log
				adapter.snapshot = hasSnapshotPR
				pipelineRun, err := adapter.createIntegrationPipelineRun(integrationTestScenarioWithTrailingSlash)
				Expect(buf.String()).Should(ContainSubstring("using the integration test pipeline/pipelinerun from the pr of snapshot integrationTestScneario.Name example-pass snapshot.Name snapshotpr-sample resourceKind pipeline"))
				Expect(err).ToNot(HaveOccurred())
				Expect(pipelineRun).ToNot(BeNil())

				foundUrl := false
				foundRevision := false

				for _, param := range pipelineRun.Spec.PipelineRef.Params {
					if param.Name == tektonconsts.TektonResolverGitParamURL {
						foundUrl = true
						Expect(param.Value.StringVal).To(Equal(sourceRepoUrl + ".git")) // must have .git suffix
					}
					if param.Name == tektonconsts.TektonResolverGitParamRevision {
						foundRevision = true
						Expect(param.Value.StringVal).To(Equal(sourceRepoRef))
					}

				}
				Expect(foundUrl).To(BeTrue())
				Expect(foundRevision).To(BeTrue())
			})

		})

		It("Ensure error is logged when experiencing error when fetching required ITS", func() {
			var buf bytes.Buffer
			log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}
			adapter = NewAdapter(ctx, hasCGSnapshot, hasCompGroup, log, loader.NewMockLoader(), k8sClient)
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
					Resource:   hasCGSnapshot,
				},
				{
					ContextKey: loader.AllIntegrationTestScenariosForComponentGroupContextKey,
					Resource:   nil,
				},
				{
					ContextKey: loader.RequiredIntegrationTestScenariosForSnapshotContextKey,
					Err:        fmt.Errorf("not found"),
				},
			})
			result, err := adapter.EnsureIntegrationPipelineRunsExist()
			Expect(buf.String()).Should(ContainSubstring("Failed to get all required IntegrationTestScenarios"))
			Expect(result.CancelRequest).To(BeTrue())
			Expect(result.RequeueRequest).To(BeFalse())
			Expect(err).ToNot(HaveOccurred())
		})

		It("requeues when listing IntegrationTestScenarios fails", func() {
			var buf bytes.Buffer
			log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}
			adapter = NewAdapter(ctx, hasCGSnapshot, hasCompGroup, log, loader.NewMockLoader(), k8sClient)
			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
				{
					ContextKey: loader.ComponentGroupContextKey,
					Resource:   hasCompGroup,
				},
				{
					ContextKey: loader.SnapshotContextKey,
					Resource:   hasCGSnapshot,
				},
				{
					ContextKey: loader.AllIntegrationTestScenariosForComponentGroupContextKey,
					Err:        fmt.Errorf("transient list failure"),
				},
			})
			result, err := adapter.EnsureIntegrationPipelineRunsExist()
			Expect(err).To(HaveOccurred())
			Expect(err).To(MatchError(ContainSubstring("transient list failure")))
			Expect(result.CancelRequest).To(BeFalse())
			Expect(result.RequeueRequest).To(BeTrue())
			Expect(buf.String()).Should(ContainSubstring("Failed to get integration test scenarios for the following component group"))
			Expect(buf.String()).ShouldNot(ContainSubstring("Snapshot marked as successful. No required IntegrationTestScenarios found, skipped testing"))
		})

		It("requeues when listing IntegrationTestScenarios fails [APPLICATION]", func() {
			var buf bytes.Buffer
			log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}
			adapter = NewAdapterWithApplication(ctx, hasSnapshot, hasApp, log, loader.NewMockLoader(), k8sClient)
			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
				{
					ContextKey: loader.ApplicationContextKey,
					Resource:   hasApp,
				},
				{
					ContextKey: loader.SnapshotContextKey,
					Resource:   hasSnapshot,
				},
				{
					ContextKey: loader.AllIntegrationTestScenariosContextKey,
					Err:        fmt.Errorf("transient list failure"),
				},
			})
			result, err := adapter.EnsureIntegrationPipelineRunsExist()
			Expect(err).To(HaveOccurred())
			Expect(err).To(MatchError(ContainSubstring("transient list failure")))
			Expect(result.CancelRequest).To(BeFalse())
			Expect(result.RequeueRequest).To(BeTrue())
			Expect(buf.String()).Should(ContainSubstring("Failed to get integration test scenarios for the following application"))
			Expect(buf.String()).ShouldNot(ContainSubstring("Snapshot marked as successful. No required IntegrationTestScenarios found, skipped testing"))
		})

		It("Mark snapshot as pass when required ITS is not found", func() {
			var buf bytes.Buffer
			log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}
			adapter = NewAdapter(ctx, hasCGSnapshot, hasCompGroup, log, loader.NewMockLoader(), k8sClient)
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
					Resource:   hasCGSnapshot,
				},
				{
					ContextKey: loader.AllIntegrationTestScenariosForComponentGroupContextKey,
					Resource:   []v1beta2.IntegrationTestScenario{},
				},
				{
					ContextKey: loader.RequiredIntegrationTestScenariosForSnapshotContextKey,
					Resource:   nil,
				},
			})
			result, err := adapter.EnsureIntegrationPipelineRunsExist()
			Expect(buf.String()).Should(ContainSubstring("Snapshot marked as successful. No required IntegrationTestScenarios found, skipped testing"))
			Expect(buf.String()).ShouldNot(ContainSubstring("Creating new pipelinerun for integrationTestscenario"))
			Expect(result.CancelRequest).To(BeFalse())
			Expect(result.RequeueRequest).To(BeFalse())
			Expect(err).ToNot(HaveOccurred())
		})

		It("Skip integration test for passed Snapshot", func() {
			err := gitops.MarkSnapshotAsPassed(ctx, k8sClient, hasCGSnapshot, "test pass")
			Expect(err).To(Succeed())
			Expect(gitops.HaveAppStudioTestsSucceeded(hasCGSnapshot)).To(BeTrue())
			var buf bytes.Buffer
			log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}
			adapter = NewAdapter(ctx, hasCGSnapshot, hasCompGroup, log, loader.NewMockLoader(), k8sClient)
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
					Resource:   hasCGSnapshot,
				},
			})
			result, err := adapter.EnsureIntegrationPipelineRunsExist()
			Expect(buf.String()).Should(ContainSubstring("The Snapshot has finished testing."))
			Expect(result.CancelRequest).To(BeFalse())
			Expect(result.RequeueRequest).To(BeFalse())
			Expect(err).ToNot(HaveOccurred())
		})
	})

	When("Snapshot is Invalid by way of oversized name", func() {

		BeforeEach(func() {
			hasInvalidSnapshot = &applicationapiv1alpha1.Snapshot{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "this-name-is-too-long-it-has-64-characters-and-we-allow-max-63ch",
					Namespace: "default",
					Labels: map[string]string{
						gitops.SnapshotTypeLabel:              "component",
						gitops.SnapshotComponentLabel:         "component-sample",
						"build.appstudio.redhat.com/pipeline": "enterprise-contract",
						gitops.PipelineAsCodeEventTypeLabel:   "push",
					},
					Annotations: map[string]string{
						gitops.PipelineAsCodeInstallationIDAnnotation:   "123",
						"build.appstudio.redhat.com/commit_sha":         "6c65b2fcaea3e1a0a92476c8b5dc89e92a85f025",
						"appstudio.redhat.com/updateComponentOnSuccess": "false",
					},
				},
				Spec: applicationapiv1alpha1.SnapshotSpec{
					Application:    hasApp.Name,
					ComponentGroup: hasCompGroup.Name,
					Components: []applicationapiv1alpha1.SnapshotComponent{
						{
							Name:           "component-sample",
							ContainerImage: sample_image,
							Source: applicationapiv1alpha1.ComponentSource{
								ComponentSourceUnion: applicationapiv1alpha1.ComponentSourceUnion{
									GitSource: &applicationapiv1alpha1.GitSource{
										Revision: sample_revision,
									},
								},
							},
						},
					},
				},
			}
			Expect(k8sClient.Create(ctx, hasInvalidSnapshot)).Should(Succeed())

			integrationTestScenarioForInvalidSnapshot = &v1beta2.IntegrationTestScenario{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "invald-snapshot-its",
					Namespace: "default",

					Labels: map[string]string{
						"test.appstudio.openshift.io/optional": "false",
					},
				},
				Spec: v1beta2.IntegrationTestScenarioSpec{
					ComponentGroup: hasCompGroup.Name,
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
			Expect(k8sClient.Create(ctx, integrationTestScenarioForInvalidSnapshot)).Should(Succeed())
			helpers.SetScenarioIntegrationStatusAsValid(integrationTestScenarioForInvalidSnapshot, "valid")

			Eventually(func() error {
				err := k8sClient.Get(ctx, types.NamespacedName{
					Name:      hasInvalidSnapshot.Name,
					Namespace: "default",
				}, hasInvalidSnapshot)
				return err
			}, time.Second*10).ShouldNot(HaveOccurred())
		})

		AfterEach(func() {
			err := k8sClient.Delete(ctx, hasInvalidSnapshot)
			Expect(err == nil || errors.IsNotFound(err)).To(BeTrue())
			err = k8sClient.Delete(ctx, integrationTestScenarioForInvalidSnapshot)
			Expect(err == nil || errors.IsNotFound(err)).To(BeTrue())
		})

		It("will stop reconciliation", func() {
			var buf bytes.Buffer

			log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}
			adapter = NewAdapter(ctx, hasInvalidSnapshot, hasCompGroup, log, loader.NewMockLoader(), k8sClient)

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
					Resource:   hasInvalidSnapshot,
				},
				{
					ContextKey: loader.SnapshotComponentsContextKey,
					Resource:   []applicationapiv1alpha1.Component{*hasComp},
				},
				{
					ContextKey: loader.AllIntegrationTestScenariosForComponentGroupContextKey,
					Resource:   []v1beta2.IntegrationTestScenario{*integrationTestScenarioForInvalidSnapshot},
				},
				{
					ContextKey: loader.RequiredIntegrationTestScenariosForSnapshotContextKey,
					Resource:   []v1beta2.IntegrationTestScenario{*integrationTestScenarioForInvalidSnapshot},
				},
			})

			result, err := adapter.EnsureIntegrationPipelineRunsExist()
			Expect(result.CancelRequest).To(BeFalse())
			Expect(err).ToNot(HaveOccurred())

			expectedLogEntry := "Failed to create pipelineRun for snapshot and scenario"
			Expect(buf.String()).Should(ContainSubstring(expectedLogEntry))
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{
					Name:      hasInvalidSnapshot.Name,
					Namespace: hasInvalidSnapshot.Namespace,
				}, hasInvalidSnapshot)).To(Succeed())
				statuses, statusErr := gitops.NewSnapshotIntegrationTestStatusesFromSnapshot(hasInvalidSnapshot)
				g.Expect(statusErr).NotTo(HaveOccurred())
				detail, ok := statuses.GetScenarioStatus(integrationTestScenarioForInvalidSnapshot.Name)
				g.Expect(ok).To(BeTrue())
				g.Expect(detail.Status).To(Equal(intgteststat.IntegrationTestStatusTestInvalid))
			}, time.Second*10).Should(Succeed())
		})
	})

	When("When EnsureAllReleasesExist experiences error", func() {
		var buf bytes.Buffer
		log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}

		BeforeAll(func() {
			err := gitops.MarkSnapshotAsPassed(ctx, k8sClient, hasCGSnapshot, "test passed")
			Expect(err).To(Succeed())
			Expect(gitops.HaveAppStudioTestsSucceeded(hasCGSnapshot)).To(BeTrue())
		})

		It("Cancel request when GetAutoReleasePlansForApplication returns an error", func() {
			adapter = NewAdapter(ctx, hasCGSnapshot, hasCompGroup, log, loader.NewMockLoader(), k8sClient)
			// Mock the context with error for AutoReleasePlansContextKey
			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
				{
					ContextKey: loader.AutoReleasePlansContextKey,
					Err:        fmt.Errorf("Failed to get all ReleasePlans"),
				},
			})

			result, err := adapter.EnsureAllReleasesExist()
			Expect(result.CancelRequest).To(BeFalse())
			Expect(result.RequeueRequest).To(BeTrue())
			Expect(err).To(HaveOccurred())
			Expect(buf.String()).Should(ContainSubstring("Snapshot integration status marked as Invalid. Failed to get all ReleasePlans"))
		})

		It("Returns RequeueWithError if the snapshot is less than three hours old", func() {
			adapter = NewAdapter(ctx, hasCGSnapshot, hasCompGroup, log, loader.NewMockLoader(), k8sClient)
			testErr := fmt.Errorf("something went wrong with the release")

			result, err := adapter.RequeueIfYoungerThanThreshold(testErr)
			Expect(err).To(HaveOccurred())
			Expect(err).To(Equal(testErr))
			Expect(result).NotTo(BeNil())
			Expect(result.RequeueRequest).To(BeTrue())
		})

		It("Returns ContinueProcessing if the snapshot is greater than or equal to three hours old", func() {
			// Set snapshot creation time to 3 hours ago
			// time.Sub takes a time.Time and returns a time.Duration.  Time.Add takes a time.Duration
			// and returns a time.Time.  Why?  Who knows.  We want the latter, so we add -3 hours here
			hasCGSnapshot.CreationTimestamp = metav1.NewTime(time.Now().Add(-1 * SnapshotRetryTimeout))

			adapter = NewAdapter(ctx, hasCGSnapshot, hasCompGroup, log, loader.NewMockLoader(), k8sClient)
			testErr := fmt.Errorf("something went wrong with the release")

			result, err := adapter.RequeueIfYoungerThanThreshold(testErr)
			Expect(err).NotTo(HaveOccurred())
			Expect(result).NotTo(BeNil())
			Expect(result.RequeueRequest).To(BeFalse())
		})
	})

	When("there are no ReleasePlans available", func() {
		var buf bytes.Buffer

		BeforeAll(func() {
			err := gitops.MarkSnapshotAsPassed(ctx, k8sClient, hasCGSnapshot, "test passed")
			Expect(err).To(Succeed())
			Expect(gitops.HaveAppStudioTestsSucceeded(hasCGSnapshot)).To(BeTrue())
		})

		It("ensures that the AutoRelease condition of Snapshot mentions the absence of ReleasePlan", func() {
			log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}

			adapter = NewAdapter(ctx, hasCGSnapshot, hasCompGroup, log, loader.NewMockLoader(), k8sClient)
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
					Resource:   hasCGSnapshot,
				},
				{
					ContextKey: loader.AutoReleasePlansContextKey,
					Resource:   []releasev1alpha1.ReleasePlan{},
				},
			})

			result, err := adapter.EnsureAllReleasesExist()
			Expect(result.CancelRequest).To(BeFalse())
			Expect(result.RequeueRequest).To(BeFalse())
			Expect(err).ToNot(HaveOccurred())

			Expect(hasCGSnapshot.Status.Conditions).NotTo(BeNil())
			Expect(gitops.IsSnapshotStatusConditionSet(hasCGSnapshot, gitops.SnapshotAutoReleasedCondition,
				metav1.ConditionTrue, gitops.SnapshotAutoReleasedCondition)).To(BeTrue())

			// Verify that the message field of "AutoRelease" condition mentions the absence of ReleasePlans
			condition := meta.FindStatusCondition(hasCGSnapshot.Status.Conditions, gitops.SnapshotAutoReleasedCondition)
			Expect(condition.Message).To(Equal("Skipping auto-release of the Snapshot because no ReleasePlans have the 'auto-release' label set to 'true'"))
		})
	})

	When("snapshot is older than last build", func() {
		var buf bytes.Buffer

		BeforeEach(func() {
			hasOldSnapshot.Labels[gitops.SnapshotTypeLabel] = gitops.SnapshotComponentType
			Expect(k8sClient.Create(ctx, hasOldSnapshot)).Should(Succeed())
			Expect(k8sClient.Create(ctx, hasNewerPushSnapshot)).Should(Succeed())

			err := gitops.MarkSnapshotAsPassed(ctx, k8sClient, hasOldSnapshot, "test passed")
			Expect(err).To(Succeed())
			Expect(gitops.HaveAppStudioTestsSucceeded(hasOldSnapshot)).To(BeTrue())
			err = gitops.MarkSnapshotIntegrationStatusAsFinished(ctx, k8sClient, hasOldSnapshot, "Snapshot integration status condition is finished since all testing pipelines completed")
			Expect(err).To(Succeed())
		})

		It("ensures that regular snapshot is marked with correct auto-release message", func() {
			log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}

			// WAIT for snapshot status to be properly updated, eventually helps stop test flakiness
			Eventually(func() bool {
				err := k8sClient.Get(ctx, types.NamespacedName{
					Name:      hasOldSnapshot.Name,
					Namespace: hasOldSnapshot.Namespace,
				}, hasOldSnapshot)
				if err != nil {
					return false
				}
				return gitops.HaveAppStudioTestsFinished(hasOldSnapshot) &&
					gitops.HaveAppStudioTestsSucceeded(hasOldSnapshot)
			}, time.Second*10).Should(BeTrue())

			//Set up mocked context
			adapter = NewAdapter(ctx, hasOldSnapshot, hasCompGroup, log, loader.NewMockLoader(), k8sClient)
			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
				{
					ContextKey: loader.ComponentGroupContextKey,
					Resource:   hasCompGroup,
				},
				{
					ContextKey: loader.GetPushComponentSnapshotsForComponentContextKey,
					Resource:   []applicationapiv1alpha1.Snapshot{*hasNewerPushSnapshot},
				},
				{
					ContextKey: loader.SnapshotContextKey,
					Resource:   hasOldSnapshot,
				},
				{
					ContextKey: loader.AutoReleasePlansContextKey,
					Resource:   []releasev1alpha1.ReleasePlan{*hasReleasePlan},
				},
			})

			// Execute function under test
			result, err := adapter.EnsureAllReleasesExist()

			// Verify execution results
			Expect(result.CancelRequest).To(BeFalse())
			Expect(result.RequeueRequest).To(BeFalse())
			Expect(err).ToNot(HaveOccurred())

			// WAIT for snapshot to be marked as auto-released, eventually helps stop test flakiness
			Eventually(func() bool {
				err := k8sClient.Get(ctx, types.NamespacedName{
					Name:      hasOldSnapshot.Name,
					Namespace: hasOldSnapshot.Namespace,
				}, hasOldSnapshot)
				if err != nil {
					return false
				}
				return gitops.IsSnapshotMarkedAsAutoReleased(hasOldSnapshot)
			}, time.Second*10).Should(BeTrue())

			// Verify the message contains "Released in newer Snapshot"
			condition := meta.FindStatusCondition(hasOldSnapshot.Status.Conditions, gitops.SnapshotAutoReleasedCondition)
			Expect(condition).ToNot(BeNil())
			Expect(condition.Message).To(Equal("Released in newer Snapshot"))
		})

		It("ensures that superseded snapshots with the IgnoreSupersessionAnnotation are released", func() {
			log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}

			// WAIT for snapshot status to be properly updated, eventually helps stop test flakiness
			Eventually(func() bool {
				err := k8sClient.Get(ctx, types.NamespacedName{
					Name:      hasOldSnapshot.Name,
					Namespace: hasOldSnapshot.Namespace,
				}, hasOldSnapshot)
				if err != nil {
					return false
				}
				return gitops.HaveAppStudioTestsFinished(hasOldSnapshot) &&
					gitops.HaveAppStudioTestsSucceeded(hasOldSnapshot)
			}, time.Second*10).Should(BeTrue())

			metav1.SetMetaDataAnnotation(&hasOldSnapshot.ObjectMeta, gitops.IgnoreSupersessionAnnotation, "true")

			//Set up mocked context
			adapter = NewAdapter(ctx, hasOldSnapshot, hasCompGroup, log, loader.NewMockLoader(), k8sClient)
			//Verify that the annotation exists
			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
				{
					ContextKey: loader.ComponentGroupContextKey,
					Resource:   hasCompGroup,
				},
				{
					ContextKey: loader.GetPushComponentSnapshotsForComponentContextKey,
					Resource:   []applicationapiv1alpha1.Snapshot{*hasNewerPushSnapshot},
				},
				{
					ContextKey: loader.SnapshotContextKey,
					Resource:   hasOldSnapshot,
				},
				{
					ContextKey: loader.AutoReleasePlansContextKey,
					Resource:   []releasev1alpha1.ReleasePlan{*hasReleasePlan},
				},
				{
					ContextKey: loader.ReleaseContextKey,
					Resource:   &releasev1alpha1.Release{},
				},
			})

			// Execute function under test
			result, err := adapter.EnsureAllReleasesExist()

			// Verify execution results
			Expect(result.CancelRequest).To(BeFalse())
			Expect(result.RequeueRequest).To(BeFalse())
			Expect(err).ToNot(HaveOccurred())

			// WAIT for snapshot to be marked as auto-released, eventually helps stop test flakiness
			Eventually(func() bool {
				err := k8sClient.Get(ctx, types.NamespacedName{
					Name:      hasOldSnapshot.Name,
					Namespace: hasOldSnapshot.Namespace,
				}, hasOldSnapshot)
				if err != nil {
					return false
				}
				return gitops.IsSnapshotMarkedAsAutoReleased(hasOldSnapshot)
			}, time.Second*10).Should(BeTrue())

			// Verify the message does not contain "Released in newer Snapshot"
			condition := meta.FindStatusCondition(hasOldSnapshot.Status.Conditions, gitops.SnapshotAutoReleasedCondition)
			Expect(condition).ToNot(BeNil())
			Expect(condition.Message).NotTo(Equal("Released in newer Snapshot"))
		})

		It("ensures that override snapshot is marked with correct auto-release message", func() {
			log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}

			// update snapshot type label to override type
			Eventually(func() error {
				err := k8sClient.Get(ctx, types.NamespacedName{
					Name:      hasOldSnapshot.Name,
					Namespace: hasOldSnapshot.Namespace,
				}, hasOldSnapshot)
				if err != nil {
					return err
				}
				hasOldSnapshot.Labels[gitops.SnapshotTypeLabel] = gitops.SnapshotOverrideType
				return k8sClient.Update(ctx, hasOldSnapshot)
			}, time.Second*10).Should(Succeed())

			// WAIT for snapshot status to be properly updated, eventually helps stop test flakiness
			Eventually(func() bool {
				err := k8sClient.Get(ctx, types.NamespacedName{
					Name:      hasOldSnapshot.Name,
					Namespace: hasOldSnapshot.Namespace,
				}, hasOldSnapshot)
				if err != nil {
					return false
				}
				return gitops.HaveAppStudioTestsFinished(hasOldSnapshot) &&
					gitops.HaveAppStudioTestsSucceeded(hasOldSnapshot)
			}, time.Second*10).Should(BeTrue())

			//Set up mocked context
			adapter = NewAdapter(ctx, hasOldSnapshot, hasCompGroup, log, loader.NewMockLoader(), k8sClient)
			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
				{
					ContextKey: loader.ComponentGroupContextKey,
					Resource:   hasCompGroup,
				},
				{
					ContextKey: loader.GetPushComponentSnapshotsForComponentContextKey,
					Resource:   []applicationapiv1alpha1.Snapshot{*hasNewerPushSnapshot},
				},
				{
					ContextKey: loader.SnapshotContextKey,
					Resource:   hasOldSnapshot,
				},
				{
					ContextKey: loader.AutoReleasePlansContextKey,
					Resource:   []releasev1alpha1.ReleasePlan{*hasReleasePlan},
				},
			})

			// Execute function under test
			result, err := adapter.EnsureAllReleasesExist()

			// Verify execution results
			Expect(result.CancelRequest).To(BeFalse())
			Expect(result.RequeueRequest).To(BeFalse())
			Expect(err).ToNot(HaveOccurred())

			// WAIT for snapshot to be marked as auto-released, eventually helps stop test flakiness
			Eventually(func() bool {
				err := k8sClient.Get(ctx, types.NamespacedName{
					Name:      hasOldSnapshot.Name,
					Namespace: hasOldSnapshot.Namespace,
				}, hasOldSnapshot)
				if err != nil {
					return false
				}
				return gitops.IsSnapshotMarkedAsAutoReleased(hasOldSnapshot)
			}, time.Second*10).Should(BeTrue())

			// Verify the message contains "Released in newer Snapshot"
			condition := meta.FindStatusCondition(hasOldSnapshot.Status.Conditions, gitops.SnapshotAutoReleasedCondition)
			Expect(condition).ToNot(BeNil())
			Expect(condition.Message).To(Equal("Released in newer Snapshot"))
		})

		It("ensures snapshot is NOT superseded when no newer push snapshots exist for the same component", func() {
			log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}

			Eventually(func() bool {
				err := k8sClient.Get(ctx, types.NamespacedName{
					Name:      hasOldSnapshot.Name,
					Namespace: hasOldSnapshot.Namespace,
				}, hasOldSnapshot)
				if err != nil {
					return false
				}
				return gitops.HaveAppStudioTestsFinished(hasOldSnapshot) &&
					gitops.HaveAppStudioTestsSucceeded(hasOldSnapshot)
			}, time.Second*10).Should(BeTrue())

			adapter = NewAdapter(ctx, hasOldSnapshot, hasCompGroup, log, loader.NewMockLoader(), k8sClient)
			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
				{
					ContextKey: loader.ComponentGroupContextKey,
					Resource:   hasCompGroup,
				},
				{
					ContextKey: loader.GetPushComponentSnapshotsForComponentContextKey,
					Resource:   []applicationapiv1alpha1.Snapshot{},
				},
				{
					ContextKey: loader.SnapshotContextKey,
					Resource:   hasOldSnapshot,
				},
				{
					ContextKey: loader.AutoReleasePlansContextKey,
					Resource:   []releasev1alpha1.ReleasePlan{*hasReleasePlan},
				},
				{
					ContextKey: loader.ReleaseContextKey,
					Resource:   &releasev1alpha1.Release{},
				},
			})

			result, err := adapter.EnsureAllReleasesExist()

			Expect(result.CancelRequest).To(BeFalse())
			Expect(result.RequeueRequest).To(BeFalse())
			Expect(err).ToNot(HaveOccurred())

			Eventually(func() bool {
				err := k8sClient.Get(ctx, types.NamespacedName{
					Name:      hasOldSnapshot.Name,
					Namespace: hasOldSnapshot.Namespace,
				}, hasOldSnapshot)
				if err != nil {
					return false
				}
				return gitops.IsSnapshotMarkedAsAutoReleased(hasOldSnapshot)
			}, time.Second*10).Should(BeTrue())

			condition := meta.FindStatusCondition(hasOldSnapshot.Status.Conditions, gitops.SnapshotAutoReleasedCondition)
			Expect(condition).ToNot(BeNil())
			Expect(condition.Message).To(Equal("The Snapshot was auto-released"))
		})

		It("ensures snapshot is NOT superseded when sibling has an older timestamp", func() {
			log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}

			Eventually(func() bool {
				err := k8sClient.Get(ctx, types.NamespacedName{
					Name:      hasOldSnapshot.Name,
					Namespace: hasOldSnapshot.Namespace,
				}, hasOldSnapshot)
				if err != nil {
					return false
				}
				return gitops.HaveAppStudioTestsFinished(hasOldSnapshot) &&
					gitops.HaveAppStudioTestsSucceeded(hasOldSnapshot)
			}, time.Second*10).Should(BeTrue())

			olderSibling := applicationapiv1alpha1.Snapshot{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "older-sibling-snap",
					Namespace: "default",
					Labels: map[string]string{
						gitops.SnapshotComponentLabel:       "test-component-older",
						gitops.PipelineAsCodeEventTypeLabel: gitops.PipelineAsCodePushType,
						gitops.SnapshotTypeLabel:            gitops.SnapshotComponentType,
					},
					Annotations: map[string]string{
						gitops.BuildPipelineRunStartTime: "1703122000000",
					},
				},
			}

			adapter = NewAdapter(ctx, hasOldSnapshot, hasCompGroup, log, loader.NewMockLoader(), k8sClient)
			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
				{
					ContextKey: loader.ComponentGroupContextKey,
					Resource:   hasCompGroup,
				},
				{
					ContextKey: loader.GetPushComponentSnapshotsForComponentContextKey,
					Resource:   []applicationapiv1alpha1.Snapshot{olderSibling},
				},
				{
					ContextKey: loader.SnapshotContextKey,
					Resource:   hasOldSnapshot,
				},
				{
					ContextKey: loader.AutoReleasePlansContextKey,
					Resource:   []releasev1alpha1.ReleasePlan{*hasReleasePlan},
				},
				{
					ContextKey: loader.ReleaseContextKey,
					Resource:   &releasev1alpha1.Release{},
				},
			})

			result, err := adapter.EnsureAllReleasesExist()
			Expect(result.CancelRequest).To(BeFalse())
			Expect(err).ToNot(HaveOccurred())

			Eventually(func() bool {
				err := k8sClient.Get(ctx, types.NamespacedName{
					Name:      hasOldSnapshot.Name,
					Namespace: hasOldSnapshot.Namespace,
				}, hasOldSnapshot)
				if err != nil {
					return false
				}
				return gitops.IsSnapshotMarkedAsAutoReleased(hasOldSnapshot)
			}, time.Second*10).Should(BeTrue())

			condition := meta.FindStatusCondition(hasOldSnapshot.Status.Conditions, gitops.SnapshotAutoReleasedCondition)
			Expect(condition).ToNot(BeNil())
			Expect(condition.Message).To(Equal("The Snapshot was auto-released"))
		})

		It("normalizes seconds to milliseconds: sibling in seconds that is genuinely newer supersedes", func() {
			log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}

			Eventually(func() bool {
				err := k8sClient.Get(ctx, types.NamespacedName{
					Name:      hasOldSnapshot.Name,
					Namespace: hasOldSnapshot.Namespace,
				}, hasOldSnapshot)
				if err != nil {
					return false
				}
				return gitops.HaveAppStudioTestsFinished(hasOldSnapshot) &&
					gitops.HaveAppStudioTestsSucceeded(hasOldSnapshot)
			}, time.Second*10).Should(BeTrue())

			// hasOldSnapshot has "1703123000000" (ms) = Unix second 1703123000.
			// Sibling in SECONDS: 1703124000 → normalizes to 1703124000000 > 1703123000000.
			newerSiblingInSeconds := applicationapiv1alpha1.Snapshot{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "newer-sibling-seconds",
					Namespace: "default",
					Labels: map[string]string{
						gitops.SnapshotComponentLabel:       "test-component-older",
						gitops.PipelineAsCodeEventTypeLabel: gitops.PipelineAsCodePushType,
						gitops.SnapshotTypeLabel:            gitops.SnapshotComponentType,
					},
					Annotations: map[string]string{
						gitops.BuildPipelineRunStartTime: "1703124000",
					},
				},
			}

			adapter = NewAdapter(ctx, hasOldSnapshot, hasCompGroup, log, loader.NewMockLoader(), k8sClient)
			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
				{
					ContextKey: loader.ComponentGroupContextKey,
					Resource:   hasCompGroup,
				},
				{
					ContextKey: loader.GetPushComponentSnapshotsForComponentContextKey,
					Resource:   []applicationapiv1alpha1.Snapshot{newerSiblingInSeconds},
				},
				{
					ContextKey: loader.SnapshotContextKey,
					Resource:   hasOldSnapshot,
				},
				{
					ContextKey: loader.AutoReleasePlansContextKey,
					Resource:   []releasev1alpha1.ReleasePlan{*hasReleasePlan},
				},
			})

			result, err := adapter.EnsureAllReleasesExist()
			Expect(result.CancelRequest).To(BeFalse())
			Expect(err).ToNot(HaveOccurred())

			Eventually(func() bool {
				err := k8sClient.Get(ctx, types.NamespacedName{
					Name:      hasOldSnapshot.Name,
					Namespace: hasOldSnapshot.Namespace,
				}, hasOldSnapshot)
				if err != nil {
					return false
				}
				return gitops.IsSnapshotMarkedAsAutoReleased(hasOldSnapshot)
			}, time.Second*10).Should(BeTrue())

			condition := meta.FindStatusCondition(hasOldSnapshot.Status.Conditions, gitops.SnapshotAutoReleasedCondition)
			Expect(condition).ToNot(BeNil())
			Expect(condition.Message).To(Equal("Released in newer Snapshot"))
		})

		It("does not supersede itself when the candidate appears in the sibling list", func() {
			log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}

			Eventually(func() bool {
				err := k8sClient.Get(ctx, types.NamespacedName{
					Name:      hasOldSnapshot.Name,
					Namespace: hasOldSnapshot.Namespace,
				}, hasOldSnapshot)
				if err != nil {
					return false
				}
				return gitops.HaveAppStudioTestsFinished(hasOldSnapshot) &&
					gitops.HaveAppStudioTestsSucceeded(hasOldSnapshot)
			}, time.Second*10).Should(BeTrue())

			olderSibling := applicationapiv1alpha1.Snapshot{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "older-sibling-for-self-skip",
					Namespace: "default",
					Labels: map[string]string{
						gitops.SnapshotComponentLabel:       "test-component-older",
						gitops.PipelineAsCodeEventTypeLabel: gitops.PipelineAsCodePushType,
						gitops.SnapshotTypeLabel:            gitops.SnapshotComponentType,
					},
					Annotations: map[string]string{
						gitops.BuildPipelineRunStartTime: "1703122000000",
					},
				},
			}

			selfCopy := *hasOldSnapshot
			adapter = NewAdapter(ctx, hasOldSnapshot, hasCompGroup, log, loader.NewMockLoader(), k8sClient)
			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
				{
					ContextKey: loader.ComponentGroupContextKey,
					Resource:   hasCompGroup,
				},
				{
					ContextKey: loader.GetPushComponentSnapshotsForComponentContextKey,
					Resource:   []applicationapiv1alpha1.Snapshot{selfCopy, olderSibling},
				},
				{
					ContextKey: loader.SnapshotContextKey,
					Resource:   hasOldSnapshot,
				},
				{
					ContextKey: loader.AutoReleasePlansContextKey,
					Resource:   []releasev1alpha1.ReleasePlan{*hasReleasePlan},
				},
				{
					ContextKey: loader.ReleaseContextKey,
					Resource:   &releasev1alpha1.Release{},
				},
			})

			result, err := adapter.EnsureAllReleasesExist()
			Expect(result.CancelRequest).To(BeFalse())
			Expect(err).ToNot(HaveOccurred())

			Eventually(func() bool {
				err := k8sClient.Get(ctx, types.NamespacedName{
					Name:      hasOldSnapshot.Name,
					Namespace: hasOldSnapshot.Namespace,
				}, hasOldSnapshot)
				if err != nil {
					return false
				}
				return gitops.IsSnapshotMarkedAsAutoReleased(hasOldSnapshot)
			}, time.Second*10).Should(BeTrue())

			condition := meta.FindStatusCondition(hasOldSnapshot.Status.Conditions, gitops.SnapshotAutoReleasedCondition)
			Expect(condition).ToNot(BeNil())
			Expect(condition.Message).To(Equal("The Snapshot was auto-released"))
		})

		It("emits a waitDuration span carrying cicd.pipeline.result=skip when the supersede path is taken", func() {
			log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}

			exporter := &capturingSpanExporter{}
			provider := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
			prev := otel.GetTracerProvider()
			otel.SetTracerProvider(provider)
			otel.SetTextMapPropagator(propagation.TraceContext{})
			defer otel.SetTracerProvider(prev)
			defer func() { _ = provider.Shutdown(ctx) }()

			Eventually(func() bool {
				err := k8sClient.Get(ctx, types.NamespacedName{
					Name:      hasOldSnapshot.Name,
					Namespace: hasOldSnapshot.Namespace,
				}, hasOldSnapshot)
				if err != nil {
					return false
				}
				return gitops.HaveAppStudioTestsFinished(hasOldSnapshot) &&
					gitops.HaveAppStudioTestsSucceeded(hasOldSnapshot)
			}, time.Second*10).Should(BeTrue())

			Eventually(func() error {
				err := k8sClient.Get(ctx, types.NamespacedName{
					Name:      hasOldSnapshot.Name,
					Namespace: hasOldSnapshot.Namespace,
				}, hasOldSnapshot)
				if err != nil {
					return err
				}
				metav1.SetMetaDataAnnotation(&hasOldSnapshot.ObjectMeta, tracing.SpanContextAnnotation,
					`{"traceparent":"00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"}`)
				return k8sClient.Update(ctx, hasOldSnapshot)
			}, time.Second*10).Should(Succeed())

			newerSibling := applicationapiv1alpha1.Snapshot{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "newer-sibling-for-trace",
					Namespace: "default",
					Labels: map[string]string{
						gitops.SnapshotComponentLabel:       "test-component-older",
						gitops.PipelineAsCodeEventTypeLabel: gitops.PipelineAsCodePushType,
						gitops.SnapshotTypeLabel:            gitops.SnapshotComponentType,
					},
					Annotations: map[string]string{
						gitops.BuildPipelineRunStartTime: "1703124000000",
					},
				},
			}

			adapter = NewAdapter(ctx, hasOldSnapshot, hasCompGroup, log, loader.NewMockLoader(), k8sClient)
			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
				{ContextKey: loader.ComponentGroupContextKey, Resource: hasCompGroup},
				{ContextKey: loader.GetPushComponentSnapshotsForComponentContextKey, Resource: []applicationapiv1alpha1.Snapshot{newerSibling}},
				{ContextKey: loader.SnapshotContextKey, Resource: hasOldSnapshot},
				{ContextKey: loader.AutoReleasePlansContextKey, Resource: []releasev1alpha1.ReleasePlan{*hasReleasePlan}},
			})

			result, err := adapter.EnsureAllReleasesExist()
			Expect(result.CancelRequest).To(BeFalse())
			Expect(err).ToNot(HaveOccurred())

			Eventually(func() bool {
				err := k8sClient.Get(ctx, types.NamespacedName{
					Name:      hasOldSnapshot.Name,
					Namespace: hasOldSnapshot.Namespace,
				}, hasOldSnapshot)
				if err != nil {
					return false
				}
				return gitops.IsSnapshotMarkedAsAutoReleased(hasOldSnapshot)
			}, time.Second*10).Should(BeTrue())

			var skipSpan sdktrace.ReadOnlySpan
			for _, s := range exporter.GetSpans() {
				if s.Name() == tracing.SpanWaitDuration {
					skipSpan = s
					break
				}
			}
			Expect(skipSpan).ToNot(BeNil())
			Expect(skipSpan.Parent().TraceID().String()).To(Equal("4bf92f3577b34da6a3ce929d0e0e4736"))

			var resultVal, messageVal, namespaceVal, snapshotVal string
			for _, attr := range skipSpan.Attributes() {
				switch string(attr.Key) {
				case string(semconv.CICDPipelineResultKey):
					resultVal = attr.Value.AsString()
				case string(tracing.DeliveryResultMessageKey):
					messageVal = attr.Value.AsString()
				case string(tracing.NamespaceKey):
					namespaceVal = attr.Value.AsString()
				case string(tracing.SnapshotKey):
					snapshotVal = attr.Value.AsString()
				}
			}
			Expect(resultVal).To(Equal(semconv.CICDPipelineResultSkip.Value.AsString()))
			Expect(messageVal).To(Equal("Released in newer Snapshot"))
			Expect(namespaceVal).To(Equal(hasOldSnapshot.Namespace))
			Expect(snapshotVal).To(Equal(hasOldSnapshot.Name))
		})
	})

	Describe("EnsureRerunPipelineRunsExist [APPLICATION]", func() {

		When("manual re-run of scenario using static env is trigerred", func() {
			BeforeEach(func() {
				var (
					buf bytes.Buffer
				)

				// add rerun label
				// we cannot update it into k8s DB via patch, it would trigger reconciliation in background
				// and test wouldn't test anything
				hasSnapshot.Labels[gitops.SnapshotIntegrationTestRun] = integrationTestScenario.Name

				log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}
				adapter = NewAdapterWithApplication(ctx, hasSnapshot, hasApp, log, loader.NewMockLoader(), k8sClient)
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
						ContextKey: loader.SnapshotComponentsContextKey,
						Resource:   []applicationapiv1alpha1.Component{*hasComp},
					},
					{
						ContextKey: loader.GetScenarioContextKey,
						Resource:   integrationTestScenario,
					},
				})
			})

			It("creates integration test in static environemnt", func() {
				statuses, err := gitops.NewSnapshotIntegrationTestStatusesFromSnapshot(hasSnapshot)
				Expect(err).To(Succeed())
				_, ok := statuses.GetScenarioStatus(integrationTestScenario.Name)
				Expect(ok).To(BeFalse()) // no scenario test yet

				result, err := adapter.EnsureRerunPipelineRunsExist()
				Expect(err).To(Succeed())
				Expect(result.CancelRequest).To(BeFalse())

				statuses, err = gitops.NewSnapshotIntegrationTestStatusesFromSnapshot(hasSnapshot)
				Expect(err).To(Succeed())
				detail, ok := statuses.GetScenarioStatus(integrationTestScenario.Name)
				Expect(ok).To(BeTrue()) // test restarted has a status now
				Expect(detail).ToNot(BeNil())
				Expect(detail.TestPipelineRunName).ToNot(BeEmpty()) // must set PLR name to prevent creation of duplicated PLR

				m := MatchKeys(IgnoreExtras, Keys{
					gitops.SnapshotIntegrationTestRun: Equal(integrationTestScenario.Name),
				})
				Expect(hasSnapshot.GetLabels()).ShouldNot(m, "shouln't have re-run label after re-running scenario")

			})
		})

		When("test for scenario is alreday in-progress", func() {

			const (
				fakePLRName string = "pipelinerun-test"
				fakeDetails string = "Lorem ipsum sit dolor mit amet"
			)
			var (
				buf bytes.Buffer
			)

			BeforeEach(func() {
				// mock that test for scenario is already in progress by setting it in annotation
				statuses, err := intgteststat.NewSnapshotIntegrationTestStatuses("")
				Expect(err).To(Succeed())
				statuses.UpdateTestStatusIfChanged(integrationTestScenario.Name, intgteststat.IntegrationTestStatusInProgress, fakeDetails)
				Expect(statuses.UpdateTestPipelineRunName(integrationTestScenario.Name, fakePLRName)).To(Succeed())
				Expect(gitops.WriteIntegrationTestStatusesIntoSnapshot(ctx, hasSnapshot, statuses, k8sClient)).Should(Succeed())

				// add rerun label
				// we cannot update it into k8s DB via patch, it would trigger reconciliation in background
				// and test wouldn't test anything
				hasSnapshot.Labels[gitops.SnapshotIntegrationTestRun] = integrationTestScenario.Name

				log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}
				adapter = NewAdapterWithApplication(ctx, hasSnapshot, hasApp, log, loader.NewMockLoader(), k8sClient)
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
						ContextKey: loader.SnapshotComponentsContextKey,
						Resource:   []applicationapiv1alpha1.Component{*hasComp},
					},
					{
						ContextKey: loader.GetScenarioContextKey,
						Resource:   integrationTestScenario,
					},
				})
			})

			It("doesn't create new test", func() {
				result, err := adapter.EnsureRerunPipelineRunsExist()
				Expect(err).To(Succeed())
				Expect(result.CancelRequest).To(BeFalse())

				// make sure that test details hasn't changed
				statuses, err := gitops.NewSnapshotIntegrationTestStatusesFromSnapshot(hasSnapshot)
				Expect(err).To(Succeed())
				detail, ok := statuses.GetScenarioStatus(integrationTestScenario.Name)
				Expect(ok).To(BeTrue())
				Expect(detail.Status).Should(Equal(intgteststat.IntegrationTestStatusInProgress))
				Expect(detail.Details).Should(Equal(fakeDetails))
				Expect(detail.TestPipelineRunName).Should(Equal(fakePLRName))

				m := MatchKeys(IgnoreExtras, Keys{
					gitops.SnapshotIntegrationTestRun: Equal(integrationTestScenario.Name),
				})
				Expect(hasSnapshot.GetLabels()).ShouldNot(m, "shouln't have re-run label after re-running scenario")

			})
		})

		When("the run label has the value 'all'", func() {
			var (
				buf bytes.Buffer
			)

			const (
				fakePLRName string = "pipelinerun-test"
				fakeDetails string = "Lorem ipsum sit dolor mit amet"
			)

			BeforeEach(func() {
				err := gitops.MarkSnapshotAsPassed(ctx, k8sClient, hasSnapshot, "test passed")
				Expect(err).To(Succeed())
				Expect(gitops.HaveAppStudioTestsSucceeded(hasSnapshot)).To(BeTrue())

				// mock that test for scenario is already in progress by setting it in annotation
				statuses, err := intgteststat.NewSnapshotIntegrationTestStatuses("")
				Expect(err).To(Succeed())
				statuses.UpdateTestStatusIfChanged(integrationTestScenario.Name, intgteststat.IntegrationTestStatusInProgress, fakeDetails)
				Expect(statuses.UpdateTestPipelineRunName(integrationTestScenario.Name, fakePLRName)).To(Succeed())
				Expect(gitops.WriteIntegrationTestStatusesIntoSnapshot(ctx, hasSnapshot, statuses, k8sClient)).Should(Succeed())

				// add rerun label
				// we cannot update it into k8s DB via patch, it would trigger reconciliation in background
				// and test wouldn't test anything
				hasSnapshot.Labels[gitops.SnapshotIntegrationTestRun] = "all"

				log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}
				adapter = NewAdapterWithApplication(ctx, hasSnapshot, hasApp, log, loader.NewMockLoader(), k8sClient)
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
						ContextKey: loader.SnapshotComponentsContextKey,
						Resource:   []applicationapiv1alpha1.Component{*hasComp},
					},
					{
						ContextKey: loader.AllIntegrationTestScenariosForSnapshotContextKey,
						Resource:   []v1beta2.IntegrationTestScenario{*integrationTestScenario, *integrationTestScenario1},
					},
				})
			})

			It("creates Integration PLR for the new ITS and skips for the one that's already InProgress", func() {
				statuses, err := gitops.NewSnapshotIntegrationTestStatusesFromSnapshot(hasSnapshot)
				Expect(err).To(Succeed())
				_, ok := statuses.GetScenarioStatus(integrationTestScenario1.Name)
				Expect(ok).To(BeFalse()) // no entry for 'integrationTestScenario1' yet, because it wasn't run before

				result, err := adapter.EnsureRerunPipelineRunsExist()
				Expect(err).To(Succeed())
				Expect(result.CancelRequest).To(BeFalse())

				Expect(buf.String()).Should(ContainSubstring(fmt.Sprintf("Skipping re-run for IntegrationTestScenario since it's in 'InProgress' or 'Pending' state Scenario %s", integrationTestScenario.Name)))

				statuses, err = gitops.NewSnapshotIntegrationTestStatusesFromSnapshot(hasSnapshot)
				Expect(err).To(Succeed())
				detail, ok := statuses.GetScenarioStatus(integrationTestScenario1.Name)
				Expect(ok).To(BeTrue()) // 'integrationTestScenario1' has a status now
				Expect(detail).ToNot(BeNil())
				Expect(detail.TestPipelineRunName).ToNot(BeEmpty())

				m := MatchKeys(IgnoreExtras, Keys{
					gitops.SnapshotIntegrationTestRun: Equal("all"),
				})
				Expect(hasSnapshot.GetLabels()).ShouldNot(m, "shouln't have 'run' label after running scenario")

				// We reset Snapshot's status since we created a new Intg PLR for the ITS
				Expect(hasSnapshot.Status.Conditions).NotTo(BeNil())
				Expect(gitops.IsSnapshotStatusConditionSet(hasSnapshot, gitops.AppStudioTestSucceededCondition,
					metav1.ConditionUnknown, "InProgress")).To(BeTrue())

				// Verify that the message field of "AppStudioIntegrationStatusCondition" condition mentions the re-run initiation
				condition := meta.FindStatusCondition(hasSnapshot.Status.Conditions, gitops.AppStudioIntegrationStatusCondition)
				Expect(condition.Message).To(Equal("Integration test re-run initiated for Snapshot"))
			})
		})

		When("the run label has the value 'all' but with a component-type context on an ITS", func() {
			var (
				buf bytes.Buffer
			)

			const (
				fakePLRName string = "pipelinerun-test"
				fakeDetails string = "Lorem ipsum sit dolor mit amet"
			)

			BeforeEach(func() {
				err := gitops.MarkSnapshotAsPassed(ctx, k8sClient, hasSnapshot, "test passed")
				Expect(err).To(Succeed())
				Expect(gitops.HaveAppStudioTestsSucceeded(hasSnapshot)).To(BeTrue())

				// Setting the context of 'integrationTestScenario1' to NOT match the current Component
				integrationTestScenario1.Spec.Contexts = append(integrationTestScenario1.Spec.Contexts, v1beta2.TestContext{Name: "component_my-comp", Description: "Single component testing for 'my-comp' specifically"})
				Expect(k8sClient.Update(ctx, integrationTestScenario1)).Should(Succeed())

				// mock that test for scenario is already in progress by setting it in annotation
				statuses, err := intgteststat.NewSnapshotIntegrationTestStatuses("")
				Expect(err).To(Succeed())
				statuses.UpdateTestStatusIfChanged(integrationTestScenario.Name, intgteststat.IntegrationTestStatusInProgress, fakeDetails)
				Expect(statuses.UpdateTestPipelineRunName(integrationTestScenario.Name, fakePLRName)).To(Succeed())
				Expect(gitops.WriteIntegrationTestStatusesIntoSnapshot(ctx, hasSnapshot, statuses, k8sClient)).Should(Succeed())

				// add rerun label
				// we cannot update it into k8s DB via patch, it would trigger reconciliation in background
				// and test wouldn't test anything
				hasSnapshot.Labels[gitops.SnapshotIntegrationTestRun] = "all"

				log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}
				adapter = NewAdapterWithApplication(ctx, hasSnapshot, hasApp, log, loader.NewMockLoader(), k8sClient)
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
						ContextKey: loader.SnapshotComponentsContextKey,
						Resource:   []applicationapiv1alpha1.Component{*hasComp},
					},
					{
						ContextKey: loader.AllIntegrationTestScenariosForSnapshotContextKey,
						Resource:   []v1beta2.IntegrationTestScenario{*integrationTestScenario},
					},
				})
			})

			It("does not create Integration PLR for the new ITS since its context doesn't match with the Snapshot", func() {
				statuses, err := gitops.NewSnapshotIntegrationTestStatusesFromSnapshot(hasSnapshot)
				Expect(err).To(Succeed())
				_, ok := statuses.GetScenarioStatus(integrationTestScenario1.Name)
				Expect(ok).To(BeFalse()) // no entry for 'integrationTestScenario1' yet, because it wasn't run before

				result, err := adapter.EnsureRerunPipelineRunsExist()
				Expect(err).To(Succeed())
				Expect(result.CancelRequest).To(BeFalse())

				Expect(buf.String()).Should(ContainSubstring(fmt.Sprintf("Skipping re-run for IntegrationTestScenario since it's in 'InProgress' or 'Pending' state Scenario %s", integrationTestScenario.Name)))
				Expect(buf.String()).Should(ContainSubstring("1 out of 1 requested IntegrationTestScenario(s) are either in 'InProgress' or 'Pending' state, skipping their re-runs Label all"))

				statuses, err = gitops.NewSnapshotIntegrationTestStatusesFromSnapshot(hasSnapshot)
				Expect(err).To(Succeed())
				_, ok = statuses.GetScenarioStatus(integrationTestScenario1.Name)
				Expect(ok).To(BeFalse()) // 'integrationTestScenario1' does NOT has a status because it's context doesn't match with the 'hasSnapshot'

				m := MatchKeys(IgnoreExtras, Keys{
					gitops.SnapshotIntegrationTestRun: Equal("all"),
				})
				Expect(hasSnapshot.GetLabels()).ShouldNot(m, "shouln't have 'run' label after running scenario")

				// Snapshot status is True because no new Integration PLRS were created
				Expect(hasSnapshot.Status.Conditions).NotTo(BeNil())
				Expect(gitops.IsSnapshotStatusConditionSet(hasSnapshot, gitops.AppStudioTestSucceededCondition,
					metav1.ConditionTrue, "Passed")).To(BeTrue()) // Because we didn't reset Snapshot's status since 1 ITS has mismatching context, other one is "InProgress"
			})
		})

		When("the run label has the name of an ITS with a component-type context", func() {
			var (
				buf bytes.Buffer
			)

			BeforeEach(func() {
				err := gitops.MarkSnapshotAsPassed(ctx, k8sClient, hasSnapshot, "test passed")
				Expect(err).To(Succeed())
				Expect(gitops.HaveAppStudioTestsSucceeded(hasSnapshot)).To(BeTrue())

				// Setting the context of 'integrationTestScenario1' to NOT match the current Component
				integrationTestScenario1.Spec.Contexts = append(integrationTestScenario1.Spec.Contexts, v1beta2.TestContext{Name: "component_my-comp", Description: "Single component testing for 'my-comp' specifically"})
				Expect(k8sClient.Update(ctx, integrationTestScenario1)).Should(Succeed())

				// add rerun label
				// we cannot update it into k8s DB via patch, it would trigger reconciliation in background
				// and test wouldn't test anything
				hasSnapshot.Labels[gitops.SnapshotIntegrationTestRun] = integrationTestScenario1.Name

				log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}
				adapter = NewAdapterWithApplication(ctx, hasSnapshot, hasApp, log, loader.NewMockLoader(), k8sClient)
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
						ContextKey: loader.SnapshotComponentsContextKey,
						Resource:   []applicationapiv1alpha1.Component{*hasComp},
					},
				})
			})

			It("does creates Integration PLR for the new ITS even though its context doesn't match with the Snapshot", func() {
				statuses, err := gitops.NewSnapshotIntegrationTestStatusesFromSnapshot(hasSnapshot)
				Expect(err).To(Succeed())
				_, ok := statuses.GetScenarioStatus(integrationTestScenario1.Name)
				Expect(ok).To(BeFalse()) // no entry for 'integrationTestScenario1' yet, because it wasn't run before

				result, err := adapter.EnsureRerunPipelineRunsExist()
				Expect(err).To(Succeed())
				Expect(result.CancelRequest).To(BeFalse())

				statuses, err = gitops.NewSnapshotIntegrationTestStatusesFromSnapshot(hasSnapshot)
				Expect(err).To(Succeed())
				detail, ok := statuses.GetScenarioStatus(integrationTestScenario1.Name)
				// 'integrationTestScenario1' does have a status because the run was requested specifically with the ITS name.
				// When users explicitly request run of a specific ITS, then we ignore the context of that ITS and process it.
				Expect(ok).To(BeTrue())
				Expect(detail).ToNot(BeNil())
				Expect(detail.TestPipelineRunName).ToNot(BeEmpty())

				m := MatchKeys(IgnoreExtras, Keys{
					gitops.SnapshotIntegrationTestRun: Equal(integrationTestScenario1.Name),
				})
				Expect(hasSnapshot.GetLabels()).ShouldNot(m, "shouln't have 'run' label after running scenario")

				// We reset Snapshot's status since we created a new Intg PLR for the ITS
				Expect(hasSnapshot.Status.Conditions).NotTo(BeNil())
				Expect(gitops.IsSnapshotStatusConditionSet(hasSnapshot, gitops.AppStudioTestSucceededCondition,
					metav1.ConditionUnknown, "InProgress")).To(BeTrue())

				// Verify that the message field of "AppStudioIntegrationStatusCondition" condition mentions the re-run initiation
				condition := meta.FindStatusCondition(hasSnapshot.Status.Conditions, gitops.AppStudioIntegrationStatusCondition)
				Expect(condition.Message).To(Equal("Integration test re-run initiated for Snapshot"))
			})
		})

		When("the run label has the name of an ITS that was already executed before", func() {
			var (
				buf bytes.Buffer
			)

			const (
				fakePLRName string = "pipelinerun-test"
				fakeDetails string = "Lorem ipsum sit dolor mit amet"
			)

			BeforeEach(func() {
				err := gitops.MarkSnapshotAsPassed(ctx, k8sClient, hasSnapshot, "test passed")
				Expect(err).To(Succeed())
				Expect(gitops.HaveAppStudioTestsSucceeded(hasSnapshot)).To(BeTrue())

				// mock that test for scenario is already in progress by setting it in annotation
				statuses, err := intgteststat.NewSnapshotIntegrationTestStatuses("")
				Expect(err).To(Succeed())
				statuses.UpdateTestStatusIfChanged(integrationTestScenario.Name, intgteststat.IntegrationTestStatusTestPassed, fakeDetails)
				Expect(statuses.UpdateTestPipelineRunName(integrationTestScenario.Name, fakePLRName)).To(Succeed())
				Expect(gitops.WriteIntegrationTestStatusesIntoSnapshot(ctx, hasSnapshot, statuses, k8sClient)).Should(Succeed())

				// add rerun label
				// we cannot update it into k8s DB via patch, it would trigger reconciliation in background
				// and test wouldn't test anything
				hasSnapshot.Labels[gitops.SnapshotIntegrationTestRun] = integrationTestScenario.Name

				log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}
				adapter = NewAdapterWithApplication(ctx, hasSnapshot, hasApp, log, loader.NewMockLoader(), k8sClient)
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
						ContextKey: loader.SnapshotComponentsContextKey,
						Resource:   []applicationapiv1alpha1.Component{*hasComp},
					},
				})
			})

			It("does create a new Integration PLR for the ITS which was already executed before", func() {
				statuses, err := gitops.NewSnapshotIntegrationTestStatusesFromSnapshot(hasSnapshot)
				Expect(err).To(Succeed())
				detail, ok := statuses.GetScenarioStatus(integrationTestScenario.Name)
				Expect(ok).To(BeTrue()) // Entry exists for 'integrationTestScenario' because it was run before
				Expect(detail).ToNot(BeNil())
				Expect(detail.TestPipelineRunName).To(Equal(fakePLRName))

				result, err := adapter.EnsureRerunPipelineRunsExist()
				Expect(err).To(Succeed())
				Expect(result.CancelRequest).To(BeFalse())

				Expect(buf.String()).Should(ContainSubstring(fmt.Sprintf("Creating new pipelinerun for integrationTestscenario integrationTestScenario.Name %s", integrationTestScenario.Name)))

				statuses, err = gitops.NewSnapshotIntegrationTestStatusesFromSnapshot(hasSnapshot)
				Expect(err).To(Succeed())
				detail, ok = statuses.GetScenarioStatus(integrationTestScenario.Name)
				Expect(ok).To(BeTrue())
				Expect(detail).ToNot(BeNil())
				// The name of the PLR is updated to match the latest one
				Expect(detail.TestPipelineRunName).ToNot(Equal(fakePLRName))

				m := MatchKeys(IgnoreExtras, Keys{
					gitops.SnapshotIntegrationTestRun: Equal(integrationTestScenario.Name),
				})
				Expect(hasSnapshot.GetLabels()).ShouldNot(m, "shouln't have 'run' label after running scenario")

				// We reset Snapshot's status since we created a new Intg PLR for the ITS
				Expect(hasSnapshot.Status.Conditions).NotTo(BeNil())
				Expect(gitops.IsSnapshotStatusConditionSet(hasSnapshot, gitops.AppStudioTestSucceededCondition,
					metav1.ConditionUnknown, "InProgress")).To(BeTrue())
			})
		})
	})

	Describe("EnsureRerunPipelineRunsExist", func() {

		When("manual re-run of scenario using static env is trigerred", func() {
			BeforeEach(func() {
				var (
					buf bytes.Buffer
				)

				// add rerun label
				// we cannot update it into k8s DB via patch, it would trigger reconciliation in background
				// and test wouldn't test anything
				hasSnapshot.Labels[gitops.SnapshotIntegrationTestRun] = integrationTestScenario.Name

				log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}
				adapter = NewAdapter(ctx, hasSnapshot, hasCompGroup, log, loader.NewMockLoader(), k8sClient)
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
						Resource:   hasCGSnapshot,
					},
					{
						ContextKey: loader.SnapshotComponentsContextKey,
						Resource:   []applicationapiv1alpha1.Component{*hasComp},
					},
					{
						ContextKey: loader.GetScenarioContextKey,
						Resource:   integrationTestScenario,
					},
				})
			})

			It("creates integration test in static environemnt", func() {
				statuses, err := gitops.NewSnapshotIntegrationTestStatusesFromSnapshot(hasSnapshot)
				Expect(err).To(Succeed())
				_, ok := statuses.GetScenarioStatus(integrationTestScenario.Name)
				Expect(ok).To(BeFalse()) // no scenario test yet

				result, err := adapter.EnsureRerunPipelineRunsExist()
				Expect(err).To(Succeed())
				Expect(result.CancelRequest).To(BeFalse())

				statuses, err = gitops.NewSnapshotIntegrationTestStatusesFromSnapshot(hasSnapshot)
				Expect(err).To(Succeed())
				detail, ok := statuses.GetScenarioStatus(integrationTestScenario.Name)
				Expect(ok).To(BeTrue()) // test restarted has a status now
				Expect(detail).ToNot(BeNil())
				Expect(detail.TestPipelineRunName).ToNot(BeEmpty()) // must set PLR name to prevent creation of duplicated PLR

				m := MatchKeys(IgnoreExtras, Keys{
					gitops.SnapshotIntegrationTestRun: Equal(integrationTestScenario.Name),
				})
				Expect(hasSnapshot.GetLabels()).ShouldNot(m, "shouln't have re-run label after re-running scenario")

			})
		})

		When("test for scenario is alreday in-progress", func() {

			const (
				fakePLRName string = "pipelinerun-test"
				fakeDetails string = "Lorem ipsum sit dolor mit amet"
			)
			var (
				buf bytes.Buffer
			)

			BeforeEach(func() {
				// mock that test for scenario is already in progress by setting it in annotation
				statuses, err := intgteststat.NewSnapshotIntegrationTestStatuses("")
				Expect(err).To(Succeed())
				statuses.UpdateTestStatusIfChanged(integrationTestScenario.Name, intgteststat.IntegrationTestStatusInProgress, fakeDetails)
				Expect(statuses.UpdateTestPipelineRunName(integrationTestScenario.Name, fakePLRName)).To(Succeed())
				Expect(gitops.WriteIntegrationTestStatusesIntoSnapshot(ctx, hasSnapshot, statuses, k8sClient)).Should(Succeed())

				// add rerun label
				// we cannot update it into k8s DB via patch, it would trigger reconciliation in background
				// and test wouldn't test anything
				hasCGSnapshot.Labels[gitops.SnapshotIntegrationTestRun] = integrationTestScenario.Name

				log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}
				adapter = NewAdapter(ctx, hasCGSnapshot, hasCompGroup, log, loader.NewMockLoader(), k8sClient)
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
						Resource:   hasCGSnapshot,
					},
					{
						ContextKey: loader.SnapshotComponentsContextKey,
						Resource:   []applicationapiv1alpha1.Component{*hasComp},
					},
					{
						ContextKey: loader.GetScenarioContextKey,
						Resource:   integrationTestScenario,
					},
				})
			})

			It("doesn't create new test", func() {
				result, err := adapter.EnsureRerunPipelineRunsExist()
				Expect(err).To(Succeed())
				Expect(result.CancelRequest).To(BeFalse())

				// make sure that test details hasn't changed
				statuses, err := gitops.NewSnapshotIntegrationTestStatusesFromSnapshot(hasSnapshot)
				Expect(err).To(Succeed())
				detail, ok := statuses.GetScenarioStatus(integrationTestScenario.Name)
				Expect(ok).To(BeTrue())
				Expect(detail.Status).Should(Equal(intgteststat.IntegrationTestStatusInProgress))
				Expect(detail.Details).Should(Equal(fakeDetails))
				Expect(detail.TestPipelineRunName).Should(Equal(fakePLRName))

				m := MatchKeys(IgnoreExtras, Keys{
					gitops.SnapshotIntegrationTestRun: Equal(integrationTestScenario.Name),
				})
				Expect(hasSnapshot.GetLabels()).ShouldNot(m, "shouln't have re-run label after re-running scenario")

			})
		})

		When("the run label has the value 'all'", func() {
			var (
				buf bytes.Buffer
			)

			const (
				fakePLRName string = "pipelinerun-test"
				fakeDetails string = "Lorem ipsum sit dolor mit amet"
			)

			BeforeEach(func() {
				err := gitops.MarkSnapshotAsPassed(ctx, k8sClient, hasCGSnapshot, "test passed")
				Expect(err).To(Succeed())
				Expect(gitops.HaveAppStudioTestsSucceeded(hasCGSnapshot)).To(BeTrue())

				// mock that test for scenario is already in progress by setting it in annotation
				statuses, err := intgteststat.NewSnapshotIntegrationTestStatuses("")
				Expect(err).To(Succeed())
				statuses.UpdateTestStatusIfChanged(integrationTestScenario.Name, intgteststat.IntegrationTestStatusInProgress, fakeDetails)
				Expect(statuses.UpdateTestPipelineRunName(integrationTestScenario.Name, fakePLRName)).To(Succeed())
				Expect(gitops.WriteIntegrationTestStatusesIntoSnapshot(ctx, hasCGSnapshot, statuses, k8sClient)).Should(Succeed())

				// add rerun label
				// we cannot update it into k8s DB via patch, it would trigger reconciliation in background
				// and test wouldn't test anything
				hasCGSnapshot.Labels[gitops.SnapshotIntegrationTestRun] = "all"

				log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}
				adapter = NewAdapter(ctx, hasCGSnapshot, hasCompGroup, log, loader.NewMockLoader(), k8sClient)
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
						Resource:   hasCGSnapshot,
					},
					{
						ContextKey: loader.SnapshotComponentsContextKey,
						Resource:   []applicationapiv1alpha1.Component{*hasComp},
					},
					{
						ContextKey: loader.AllIntegrationTestScenariosForSnapshotContextKey,
						Resource:   []v1beta2.IntegrationTestScenario{*integrationTestScenario, *integrationTestScenario1},
					},
				})
			})

			It("creates Integration PLR for the new ITS and skips for the one that's already InProgress", func() {
				statuses, err := gitops.NewSnapshotIntegrationTestStatusesFromSnapshot(hasCGSnapshot)
				Expect(err).To(Succeed())
				_, ok := statuses.GetScenarioStatus(integrationTestScenario1.Name)
				Expect(ok).To(BeFalse()) // no entry for 'integrationTestScenario1' yet, because it wasn't run before

				result, err := adapter.EnsureRerunPipelineRunsExist()
				Expect(err).To(Succeed())
				Expect(result.CancelRequest).To(BeFalse())

				Expect(buf.String()).Should(ContainSubstring(fmt.Sprintf("Skipping re-run for IntegrationTestScenario since it's in 'InProgress' or 'Pending' state Scenario %s", integrationTestScenario.Name)))

				statuses, err = gitops.NewSnapshotIntegrationTestStatusesFromSnapshot(hasCGSnapshot)
				Expect(err).To(Succeed())
				detail, ok := statuses.GetScenarioStatus(integrationTestScenario1.Name)
				Expect(ok).To(BeTrue()) // 'integrationTestScenario1' has a status now
				Expect(detail).ToNot(BeNil())
				Expect(detail.TestPipelineRunName).ToNot(BeEmpty())

				m := MatchKeys(IgnoreExtras, Keys{
					gitops.SnapshotIntegrationTestRun: Equal("all"),
				})
				Expect(hasCGSnapshot.GetLabels()).ShouldNot(m, "shouln't have 'run' label after running scenario")

				// We reset Snapshot's status since we created a new Intg PLR for the ITS
				Expect(hasCGSnapshot.Status.Conditions).NotTo(BeNil())
				Expect(gitops.IsSnapshotStatusConditionSet(hasCGSnapshot, gitops.AppStudioTestSucceededCondition,
					metav1.ConditionUnknown, "InProgress")).To(BeTrue())

				// Verify that the message field of "AppStudioIntegrationStatusCondition" condition mentions the re-run initiation
				condition := meta.FindStatusCondition(hasCGSnapshot.Status.Conditions, gitops.AppStudioIntegrationStatusCondition)
				Expect(condition.Message).To(Equal("Integration test re-run initiated for Snapshot"))
			})
		})

		When("the run label has the value 'all' but with a component-type context on an ITS", func() {
			var (
				buf bytes.Buffer
			)

			const (
				fakePLRName string = "pipelinerun-test"
				fakeDetails string = "Lorem ipsum sit dolor mit amet"
			)

			BeforeEach(func() {
				err := gitops.MarkSnapshotAsPassed(ctx, k8sClient, hasCGSnapshot, "test passed")
				Expect(err).To(Succeed())
				Expect(gitops.HaveAppStudioTestsSucceeded(hasCGSnapshot)).To(BeTrue())

				// Setting the context of 'integrationTestScenario1' to NOT match the current Component
				integrationTestScenario1.Spec.Contexts = append(integrationTestScenario1.Spec.Contexts, v1beta2.TestContext{Name: "component_my-comp", Description: "Single component testing for 'my-comp' specifically"})
				Expect(k8sClient.Update(ctx, integrationTestScenario1)).Should(Succeed())

				// mock that test for scenario is already in progress by setting it in annotation
				statuses, err := intgteststat.NewSnapshotIntegrationTestStatuses("")
				Expect(err).To(Succeed())
				statuses.UpdateTestStatusIfChanged(integrationTestScenario.Name, intgteststat.IntegrationTestStatusInProgress, fakeDetails)
				Expect(statuses.UpdateTestPipelineRunName(integrationTestScenario.Name, fakePLRName)).To(Succeed())
				Expect(gitops.WriteIntegrationTestStatusesIntoSnapshot(ctx, hasCGSnapshot, statuses, k8sClient)).Should(Succeed())

				// add rerun label
				// we cannot update it into k8s DB via patch, it would trigger reconciliation in background
				// and test wouldn't test anything
				hasCGSnapshot.Labels[gitops.SnapshotIntegrationTestRun] = "all"

				log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}
				adapter = NewAdapter(ctx, hasCGSnapshot, hasCompGroup, log, loader.NewMockLoader(), k8sClient)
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
						Resource:   hasCGSnapshot,
					},
					{
						ContextKey: loader.SnapshotComponentsContextKey,
						Resource:   []applicationapiv1alpha1.Component{*hasComp},
					},
					{
						ContextKey: loader.AllIntegrationTestScenariosForSnapshotContextKey,
						Resource:   []v1beta2.IntegrationTestScenario{*integrationTestScenario},
					},
				})
			})

			It("does not create Integration PLR for the new ITS since its context doesn't match with the Snapshot", func() {
				statuses, err := gitops.NewSnapshotIntegrationTestStatusesFromSnapshot(hasCGSnapshot)
				Expect(err).To(Succeed())
				_, ok := statuses.GetScenarioStatus(integrationTestScenario1.Name)
				Expect(ok).To(BeFalse()) // no entry for 'integrationTestScenario1' yet, because it wasn't run before

				result, err := adapter.EnsureRerunPipelineRunsExist()
				Expect(err).To(Succeed())
				Expect(result.CancelRequest).To(BeFalse())

				Expect(buf.String()).Should(ContainSubstring(fmt.Sprintf("Skipping re-run for IntegrationTestScenario since it's in 'InProgress' or 'Pending' state Scenario %s", integrationTestScenario.Name)))
				Expect(buf.String()).Should(ContainSubstring("1 out of 1 requested IntegrationTestScenario(s) are either in 'InProgress' or 'Pending' state, skipping their re-runs Label all"))

				statuses, err = gitops.NewSnapshotIntegrationTestStatusesFromSnapshot(hasCGSnapshot)
				Expect(err).To(Succeed())
				_, ok = statuses.GetScenarioStatus(integrationTestScenario1.Name)
				Expect(ok).To(BeFalse()) // 'integrationTestScenario1' does NOT has a status because it's context doesn't match with the 'hasCGSnapshot'

				m := MatchKeys(IgnoreExtras, Keys{
					gitops.SnapshotIntegrationTestRun: Equal("all"),
				})
				Expect(hasCGSnapshot.GetLabels()).ShouldNot(m, "shouln't have 'run' label after running scenario")

				// Snapshot status is True because no new Integration PLRS were created
				Expect(hasCGSnapshot.Status.Conditions).NotTo(BeNil())
				Expect(gitops.IsSnapshotStatusConditionSet(hasCGSnapshot, gitops.AppStudioTestSucceededCondition,
					metav1.ConditionTrue, "Passed")).To(BeTrue()) // Because we didn't reset Snapshot's status since 1 ITS has mismatching context, other one is "InProgress"
			})
		})

		When("the run label has the name of an ITS with a component-type context", func() {
			var (
				buf bytes.Buffer
			)

			BeforeEach(func() {
				err := gitops.MarkSnapshotAsPassed(ctx, k8sClient, hasCGSnapshot, "test passed")
				Expect(err).To(Succeed())
				Expect(gitops.HaveAppStudioTestsSucceeded(hasCGSnapshot)).To(BeTrue())

				// Setting the context of 'integrationTestScenario1' to NOT match the current Component
				integrationTestScenario1.Spec.Contexts = append(integrationTestScenario1.Spec.Contexts, v1beta2.TestContext{Name: "component_my-comp", Description: "Single component testing for 'my-comp' specifically"})
				Expect(k8sClient.Update(ctx, integrationTestScenario1)).Should(Succeed())

				// add rerun label
				// we cannot update it into k8s DB via patch, it would trigger reconciliation in background
				// and test wouldn't test anything
				hasCGSnapshot.Labels[gitops.SnapshotIntegrationTestRun] = integrationTestScenario1.Name

				log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}
				adapter = NewAdapter(ctx, hasCGSnapshot, hasCompGroup, log, loader.NewMockLoader(), k8sClient)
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
						Resource:   hasCGSnapshot,
					},
					{
						ContextKey: loader.SnapshotComponentsContextKey,
						Resource:   []applicationapiv1alpha1.Component{*hasComp},
					},
				})
			})

			It("does creates Integration PLR for the new ITS even though its context doesn't match with the Snapshot", func() {
				statuses, err := gitops.NewSnapshotIntegrationTestStatusesFromSnapshot(hasCGSnapshot)
				Expect(err).To(Succeed())
				_, ok := statuses.GetScenarioStatus(integrationTestScenario1.Name)
				Expect(ok).To(BeFalse()) // no entry for 'integrationTestScenario1' yet, because it wasn't run before

				result, err := adapter.EnsureRerunPipelineRunsExist()
				Expect(err).To(Succeed())
				Expect(result.CancelRequest).To(BeFalse())

				statuses, err = gitops.NewSnapshotIntegrationTestStatusesFromSnapshot(hasCGSnapshot)
				Expect(err).To(Succeed())
				detail, ok := statuses.GetScenarioStatus(integrationTestScenario1.Name)
				// 'integrationTestScenario1' does have a status because the run was requested specifically with the ITS name.
				// When users explicitly request run of a specific ITS, then we ignore the context of that ITS and process it.
				Expect(ok).To(BeTrue())
				Expect(detail).ToNot(BeNil())
				Expect(detail.TestPipelineRunName).ToNot(BeEmpty())

				m := MatchKeys(IgnoreExtras, Keys{
					gitops.SnapshotIntegrationTestRun: Equal(integrationTestScenario1.Name),
				})
				Expect(hasCGSnapshot.GetLabels()).ShouldNot(m, "shouln't have 'run' label after running scenario")

				// We reset Snapshot's status since we created a new Intg PLR for the ITS
				Expect(hasCGSnapshot.Status.Conditions).NotTo(BeNil())
				Expect(gitops.IsSnapshotStatusConditionSet(hasCGSnapshot, gitops.AppStudioTestSucceededCondition,
					metav1.ConditionUnknown, "InProgress")).To(BeTrue())

				// Verify that the message field of "AppStudioIntegrationStatusCondition" condition mentions the re-run initiation
				condition := meta.FindStatusCondition(hasCGSnapshot.Status.Conditions, gitops.AppStudioIntegrationStatusCondition)
				Expect(condition.Message).To(Equal("Integration test re-run initiated for Snapshot"))
			})
		})

		When("the run label has the name of an ITS that was already executed before", func() {
			var (
				buf bytes.Buffer
			)

			const (
				fakePLRName string = "pipelinerun-test"
				fakeDetails string = "Lorem ipsum sit dolor mit amet"
			)

			BeforeEach(func() {
				err := gitops.MarkSnapshotAsPassed(ctx, k8sClient, hasCGSnapshot, "test passed")
				Expect(err).To(Succeed())
				Expect(gitops.HaveAppStudioTestsSucceeded(hasCGSnapshot)).To(BeTrue())

				// mock that test for scenario is already in progress by setting it in annotation
				statuses, err := intgteststat.NewSnapshotIntegrationTestStatuses("")
				Expect(err).To(Succeed())
				statuses.UpdateTestStatusIfChanged(integrationTestScenario.Name, intgteststat.IntegrationTestStatusTestPassed, fakeDetails)
				Expect(statuses.UpdateTestPipelineRunName(integrationTestScenario.Name, fakePLRName)).To(Succeed())
				Expect(gitops.WriteIntegrationTestStatusesIntoSnapshot(ctx, hasCGSnapshot, statuses, k8sClient)).Should(Succeed())

				// add rerun label
				// we cannot update it into k8s DB via patch, it would trigger reconciliation in background
				// and test wouldn't test anything
				hasCGSnapshot.Labels[gitops.SnapshotIntegrationTestRun] = integrationTestScenario.Name

				log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}
				adapter = NewAdapter(ctx, hasCGSnapshot, hasCompGroup, log, loader.NewMockLoader(), k8sClient)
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
						Resource:   hasCGSnapshot,
					},
					{
						ContextKey: loader.SnapshotComponentsContextKey,
						Resource:   []applicationapiv1alpha1.Component{*hasComp},
					},
				})
			})

			It("does create a new Integration PLR for the ITS which was already executed before", func() {
				statuses, err := gitops.NewSnapshotIntegrationTestStatusesFromSnapshot(hasCGSnapshot)
				Expect(err).To(Succeed())
				detail, ok := statuses.GetScenarioStatus(integrationTestScenario.Name)
				Expect(ok).To(BeTrue()) // Entry exists for 'integrationTestScenario' because it was run before
				Expect(detail).ToNot(BeNil())
				Expect(detail.TestPipelineRunName).To(Equal(fakePLRName))

				result, err := adapter.EnsureRerunPipelineRunsExist()
				Expect(err).To(Succeed())
				Expect(result.CancelRequest).To(BeFalse())

				Expect(buf.String()).Should(ContainSubstring(fmt.Sprintf("Creating new pipelinerun for integrationTestscenario integrationTestScenario.Name %s", integrationTestScenario.Name)))

				statuses, err = gitops.NewSnapshotIntegrationTestStatusesFromSnapshot(hasCGSnapshot)
				Expect(err).To(Succeed())
				detail, ok = statuses.GetScenarioStatus(integrationTestScenario.Name)
				Expect(ok).To(BeTrue())
				Expect(detail).ToNot(BeNil())
				// The name of the PLR is updated to match the latest one
				Expect(detail.TestPipelineRunName).ToNot(Equal(fakePLRName))

				m := MatchKeys(IgnoreExtras, Keys{
					gitops.SnapshotIntegrationTestRun: Equal(integrationTestScenario.Name),
				})
				Expect(hasCGSnapshot.GetLabels()).ShouldNot(m, "shouln't have 'run' label after running scenario")

				// We reset Snapshot's status since we created a new Intg PLR for the ITS
				Expect(hasCGSnapshot.Status.Conditions).NotTo(BeNil())
				Expect(gitops.IsSnapshotStatusConditionSet(hasCGSnapshot, gitops.AppStudioTestSucceededCondition,
					metav1.ConditionUnknown, "InProgress")).To(BeTrue())
			})
		})
	})

	When("Adapter is created for override snapshot [APPLICATION]", func() {
		var buf bytes.Buffer

		It("ensures override snapshot with invalid snapshotComponent is marked as invalid", func() {
			log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}
			Expect(gitops.IsSnapshotValid(hasInvalidOverrideSnapshot)).To(BeTrue())
			Expect(controllerutil.HasControllerReference(hasInvalidOverrideSnapshot)).To(BeFalse())
			adapter = NewAdapterWithApplication(ctx, hasInvalidOverrideSnapshot, hasApp, log, loader.NewMockLoader(), k8sClient)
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
					Resource:   hasInvalidOverrideSnapshot,
				},
				{
					ContextKey: loader.SnapshotComponentsContextKey,
					Resource:   []applicationapiv1alpha1.Component{*hasComp, *hasCompMissingImageDigest},
				},
			})

			result, err := adapter.EnsureOverrideSnapshotValid()
			Expect(result.CancelRequest).To(BeFalse())
			Expect(result.RequeueRequest).To(BeFalse())
			Expect(buf.String()).Should(ContainSubstring("Snapshot has been marked as invalid"))
			Expect(err).ToNot(HaveOccurred())

			result, err = adapter.EnsureOverrideSnapshotValid()
			Expect(buf.String()).Should(ContainSubstring("The override snapshot has been marked as invalid, skipping"))
			Expect(err).ToNot(HaveOccurred())
			Expect(result.CancelRequest).To(BeFalse())
			Expect(result.RequeueRequest).To(BeFalse())
		})
	})

	When("Adapter is created for override snapshot", func() {
		var buf bytes.Buffer

		It("ensures override snapshot with invalid snapshotComponent is marked as invalid", func() {
			log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}
			Expect(gitops.IsSnapshotValid(hasInvalidOverrideSnapshot)).To(BeTrue())
			Expect(controllerutil.HasControllerReference(hasInvalidOverrideSnapshot)).To(BeFalse())
			adapter = NewAdapter(ctx, hasInvalidOverrideSnapshot, hasCompGroup, log, loader.NewMockLoader(), k8sClient)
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
					Resource:   hasInvalidOverrideSnapshot,
				},
				{
					ContextKey: loader.SnapshotComponentsContextKey,
					Resource:   []applicationapiv1alpha1.Component{*hasComp, *hasCompMissingImageDigest},
				},
			})

			result, err := adapter.EnsureOverrideSnapshotValid()
			Expect(result.CancelRequest).To(BeFalse())
			Expect(result.RequeueRequest).To(BeFalse())
			Expect(buf.String()).Should(ContainSubstring("Snapshot has been marked as invalid"))
			Expect(err).ToNot(HaveOccurred())

			result, err = adapter.EnsureOverrideSnapshotValid()
			Expect(buf.String()).Should(ContainSubstring("The override snapshot has been marked as invalid, skipping"))
			Expect(err).ToNot(HaveOccurred())
			Expect(result.CancelRequest).To(BeFalse())
			Expect(result.RequeueRequest).To(BeFalse())
		})
	})

	// TODO: Remove after the Application model is deprecated
	When("Adapter is created for component snapshot with pr group [APPLICATION]", func() {
		BeforeEach(func() {
			hasComSnapshot1.Spec.Application = hasApp.Name
			hasComSnapshot1.Spec.ComponentGroup = ""
			hasComSnapshot1.Labels[gitops.ApplicationNameLabel] = hasApp.Name
			hasComSnapshot2.Spec.Application = hasApp.Name
			hasComSnapshot2.Spec.ComponentGroup = ""
			hasComSnapshot2.Labels[gitops.ApplicationNameLabel] = hasApp.Name
			hasComSnapshot3.Spec.Application = hasApp.Name
			hasComSnapshot3.Spec.ComponentGroup = ""
			hasComSnapshot3.Labels[gitops.ApplicationNameLabel] = hasApp.Name
		})
		It("Calling EnsureGroupSnapshotExist when there is running build PLR belonging to the same pr group sha", func() {
			buildPipelineRun1.Status = tektonv1.PipelineRunStatus{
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
			Expect(k8sClient.Status().Update(ctx, buildPipelineRun1)).Should(Succeed())

			var buf bytes.Buffer
			log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}
			adapter = NewAdapterWithApplication(ctx, hasComSnapshot1, hasApp, log, loader.NewMockLoader(), k8sClient)
			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
				{
					ContextKey: loader.ApplicationContextKey,
					Resource:   hasApp,
				},
				{
					ContextKey: loader.SnapshotContextKey,
					Resource:   hasComSnapshot1,
				},
				{
					ContextKey: loader.GetBuildPLRContextKey,
					Resource:   []tektonv1.PipelineRun{*buildPipelineRun1},
				},
			})

			result, err := adapter.EnsureGroupSnapshotExist()
			Expect(result.CancelRequest).To(BeFalse())
			Expect(result.RequeueRequest).To(BeFalse())
			Expect(buf.String()).Should(ContainSubstring("is still running, won't create group snapshot"))
			Expect(err).ToNot(HaveOccurred())
			Expect(metadata.HasAnnotation(hasComSnapshot1, gitops.PRGroupCreationAnnotation)).To(BeTrue())
		})

		It("Calling EnsureGroupSnapshotExist when there is failed build PLR belonging to the same pr group sha", func() {
			buildPipelineRun1.Status = tektonv1.PipelineRunStatus{
				PipelineRunStatusFields: tektonv1.PipelineRunStatusFields{
					Results: []tektonv1.PipelineRunResult{},
				},
				Status: v1.Status{
					Conditions: v1.Conditions{
						apis.Condition{
							Reason: "failed",
							Status: "False",
							Type:   apis.ConditionSucceeded,
						},
					},
				},
			}
			Expect(k8sClient.Status().Update(ctx, buildPipelineRun1)).Should(Succeed())

			var buf bytes.Buffer
			log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}
			adapter = NewAdapterWithApplication(ctx, hasComSnapshot1, hasApp, log, loader.NewMockLoader(), k8sClient)
			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
				{
					ContextKey: loader.ApplicationContextKey,
					Resource:   hasApp,
				},
				{
					ContextKey: loader.SnapshotContextKey,
					Resource:   hasComSnapshot1,
				},
				{
					ContextKey: loader.GetBuildPLRContextKey,
					Resource:   []tektonv1.PipelineRun{*buildPipelineRun1},
				},
			})

			result, err := adapter.EnsureGroupSnapshotExist()
			Expect(result.CancelRequest).To(BeFalse())
			Expect(result.RequeueRequest).To(BeFalse())
			Expect(buf.String()).Should(ContainSubstring("failed, won't create group snapshot"))
			Expect(err).ToNot(HaveOccurred())
			Expect(metadata.HasAnnotation(hasComSnapshot1, gitops.PRGroupCreationAnnotation)).To(BeTrue())
		})

		It("Calling en when there is successful build PLR belonging to the same pr group sha but component snapshot is not created", func() {
			buildPipelineRun1.Status = tektonv1.PipelineRunStatus{
				PipelineRunStatusFields: tektonv1.PipelineRunStatusFields{
					Results: []tektonv1.PipelineRunResult{},
				},
				Status: v1.Status{
					Conditions: v1.Conditions{
						apis.Condition{
							Reason: "succeeded",
							Status: "True",
							Type:   apis.ConditionSucceeded,
						},
					},
				},
			}
			Expect(k8sClient.Status().Update(ctx, buildPipelineRun1)).Should(Succeed())

			var buf bytes.Buffer
			log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}
			adapter = NewAdapterWithApplication(ctx, hasComSnapshot1, hasApp, log, loader.NewMockLoader(), k8sClient)
			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
				{
					ContextKey: loader.ApplicationContextKey,
					Resource:   hasApp,
				},
				{
					ContextKey: loader.SnapshotContextKey,
					Resource:   hasComSnapshot1,
				},
				{
					ContextKey: loader.GetBuildPLRContextKey,
					Resource:   []tektonv1.PipelineRun{*buildPipelineRun1},
				},
			})

			result, err := adapter.EnsureGroupSnapshotExist()
			Expect(result.CancelRequest).To(BeFalse())
			Expect(result.RequeueRequest).To(BeFalse())
			Expect(buf.String()).Should(ContainSubstring("has succeeded but component snapshot has not been created now"))
			Expect(err).ToNot(HaveOccurred())
		})

		It("stops processing when the Snapshot repository cannot be resolved", func() {
			var buf bytes.Buffer
			log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}
			adapter = NewAdapterWithApplication(ctx, hasComSnapshot1, hasApp, log, loader.NewMockLoader(), k8sClient)
			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
				{
					ContextKey: loader.ApplicationContextKey,
					Resource:   hasApp,
				},
				{
					ContextKey: loader.SnapshotContextKey,
					Resource:   hasComSnapshot1,
				},
				{
					ContextKey: loader.GetBuildPLRContextKey,
					Resource:   []tektonv1.PipelineRun{},
				},
				{
					ContextKey: loader.GetPRSnapshotsKey,
					Resource:   []applicationapiv1alpha1.Snapshot{*hasComSnapshot1, *hasComSnapshot3},
				},
				{
					ContextKey: loader.ApplicationComponentsContextKey,
					Resource:   []applicationapiv1alpha1.Component{*hasCom1, *hasCom3},
				},
			})

			// create 3 snapshots here because we need to get snapshot twice so that we can't use the mocked snapshot
			Expect(k8sClient.Create(adapter.context, hasComSnapshot2)).Should(Succeed())
			Eventually(func() error {
				err := k8sClient.Get(adapter.context, types.NamespacedName{
					Name:      hasComSnapshot2.Name,
					Namespace: "default",
				}, hasComSnapshot2)
				return err
			}, time.Second*10).ShouldNot(HaveOccurred())
			Expect(k8sClient.Create(adapter.context, hasComSnapshot3)).Should(Succeed())
			Eventually(func() error {
				err := k8sClient.Get(adapter.context, types.NamespacedName{
					Name:      hasComSnapshot3.Name,
					Namespace: "default",
				}, hasComSnapshot3)
				return err
			}, time.Second*10).ShouldNot(HaveOccurred())

			result, err := adapter.EnsureGroupSnapshotExist()
			Expect(result.CancelRequest).To(BeFalse())
			Expect(result.RequeueRequest).To(BeFalse())
			Expect(buf.String()).Should(ContainSubstring("failed to resolve Snapshot repository"))
			Expect(err).ToNot(HaveOccurred())
		})

		It("Stop processing when there is only one component affected for pr group", func() {
			var buf bytes.Buffer
			log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}
			adapter = NewAdapterWithApplication(ctx, hasComSnapshot1, hasApp, log, loader.NewMockLoader(), k8sClient)
			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
				{
					ContextKey: loader.ApplicationContextKey,
					Resource:   hasApp,
				},
				{
					ContextKey: loader.SnapshotContextKey,
					Resource:   hasComSnapshot1,
				},
				{
					ContextKey: loader.GetBuildPLRContextKey,
					Resource:   []tektonv1.PipelineRun{},
				},
				{
					ContextKey: loader.ApplicationComponentsContextKey,
					Resource:   []applicationapiv1alpha1.Component{*hasCom1, *hasCom3},
				},
			})

			result, err := adapter.EnsureGroupSnapshotExist()
			Expect(result.CancelRequest).To(BeFalse())
			Expect(result.RequeueRequest).To(BeFalse())
			Expect(buf.String()).Should(ContainSubstring("The number 1 of components affected by this PR group feature1 is less than 2, skipping group snapshot creation"))
			Expect(err).ToNot(HaveOccurred())
		})

		It("should create group snapshot when always-create-group-snapshots is set on Application with single PR component", func() {
			var buf bytes.Buffer
			log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}

			ctrl := gomock.NewController(GinkgoT())
			mockStatus := status.NewMockStatusInterface(ctrl)
			mockStatus.EXPECT().FindSnapshotWithOpenedPR(gomock.Any(), gomock.Any(), gomock.Any()).Return(hasComSnapshot1, 0, nil)
			mockStatus.EXPECT().IsPRMRInSnapshotOpened(gomock.Any(), gomock.Any()).AnyTimes()

			appWithAnnotation := hasApp.DeepCopy()
			if appWithAnnotation.Annotations == nil {
				appWithAnnotation.Annotations = map[string]string{}
			}
			appWithAnnotation.Annotations[helpers.AlwaysCreateGroupSnapshotAnnotationName] = "true"

			sampleTuple := loader.Tuple{ComponentName: hasCom1.Name, ComponentVersion: ""}
			adapter = NewAdapterWithApplication(ctx, hasComSnapshot1, appWithAnnotation, log, loader.NewMockLoader(), k8sClient)
			adapter.status = mockStatus
			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
				{
					ContextKey: loader.ApplicationContextKey,
					Resource:   appWithAnnotation,
				},
				{
					ContextKey: loader.SnapshotContextKey,
					Resource:   hasComSnapshot1,
				},
				{
					ContextKey: loader.GetBuildPLRContextKey,
					Resource:   []tektonv1.PipelineRun{},
				},
				{
					ContextKey: loader.GetComponentsFromSnapshotForPRGroupKey,
					Resource:   []loader.Tuple{sampleTuple},
				},
				{
					ContextKey: loader.ApplicationComponentsContextKey,
					Resource:   []applicationapiv1alpha1.Component{*hasCom1},
				},
			})

			groupSnapshotsBefore := &applicationapiv1alpha1.SnapshotList{}
			Expect(k8sClient.List(adapter.context, groupSnapshotsBefore, client.InNamespace("default"), client.MatchingLabels{
				gitops.SnapshotTypeLabel: gitops.SnapshotGroupType,
				gitops.PRGroupHashLabel:  prGroupSha,
			})).Should(Succeed())
			groupSnapshotCountBefore := len(groupSnapshotsBefore.Items)

			result, err := adapter.EnsureGroupSnapshotExist()
			Expect(result.CancelRequest).To(BeFalse())
			Expect(result.RequeueRequest).To(BeFalse())
			Expect(err).ToNot(HaveOccurred())
			Expect(buf.String()).ShouldNot(ContainSubstring("less than 2, skipping group snapshot creation"))
			Eventually(func() int {
				groupSnapshots := &applicationapiv1alpha1.SnapshotList{}
				err := k8sClient.List(adapter.context, groupSnapshots, client.InNamespace("default"), client.MatchingLabels{
					gitops.SnapshotTypeLabel: gitops.SnapshotGroupType,
					gitops.PRGroupHashLabel:  prGroupSha,
				})
				if err != nil {
					return 0
				}
				return len(groupSnapshots.Items)
			}, time.Second*10).Should(Equal(groupSnapshotCountBefore + 1))

			Eventually(func() bool {
				err := k8sClient.Get(adapter.context, types.NamespacedName{
					Name:      hasComSnapshot1.Name,
					Namespace: "default",
				}, hasComSnapshot1)
				return err == nil && gitops.HasPRGroupProcessed(hasComSnapshot1)
			}, time.Second*10).Should(BeTrue())

			buf.Reset()
			result, err = adapter.EnsureGroupSnapshotExist()
			Expect(result.CancelRequest).To(BeFalse())
			Expect(result.RequeueRequest).To(BeFalse())
			Expect(err).ToNot(HaveOccurred())
			Expect(buf.String()).Should(ContainSubstring("The PR group info has been processed for this component snapshot"))

			groupSnapshots := &applicationapiv1alpha1.SnapshotList{}
			Expect(k8sClient.List(adapter.context, groupSnapshots, client.InNamespace("default"), client.MatchingLabels{
				gitops.SnapshotTypeLabel: gitops.SnapshotGroupType,
				gitops.PRGroupHashLabel:  prGroupSha,
			})).Should(Succeed())
			Expect(groupSnapshots.Items).To(HaveLen(groupSnapshotCountBefore + 1))
		})

		It("should not create group snapshot when always-create-group-snapshots is set on Application but no valid PR component snapshot exists", func() {
			var buf bytes.Buffer
			log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}

			ctrl := gomock.NewController(GinkgoT())
			mockStatus := status.NewMockStatusInterface(ctrl)
			mockStatus.EXPECT().FindSnapshotWithOpenedPR(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, 0, nil)
			mockStatus.EXPECT().IsPRMRInSnapshotOpened(gomock.Any(), gomock.Any()).AnyTimes()

			appWithAnnotation := hasApp.DeepCopy()
			if appWithAnnotation.Annotations == nil {
				appWithAnnotation.Annotations = map[string]string{}
			}
			appWithAnnotation.Annotations[helpers.AlwaysCreateGroupSnapshotAnnotationName] = "true"

			sampleTuple := loader.Tuple{ComponentName: hasCom1.Name, ComponentVersion: ""}
			adapter = NewAdapterWithApplication(ctx, hasComSnapshot1, appWithAnnotation, log, loader.NewMockLoader(), k8sClient)
			adapter.status = mockStatus
			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
				{
					ContextKey: loader.ApplicationContextKey,
					Resource:   appWithAnnotation,
				},
				{
					ContextKey: loader.SnapshotContextKey,
					Resource:   hasComSnapshot1,
				},
				{
					ContextKey: loader.GetBuildPLRContextKey,
					Resource:   []tektonv1.PipelineRun{},
				},
				{
					ContextKey: loader.GetComponentsFromSnapshotForPRGroupKey,
					Resource:   []loader.Tuple{sampleTuple},
				},
				{
					ContextKey: loader.ApplicationComponentsContextKey,
					Resource:   []applicationapiv1alpha1.Component{*hasCom1},
				},
			})

			groupSnapshotsBefore := &applicationapiv1alpha1.SnapshotList{}
			Expect(k8sClient.List(adapter.context, groupSnapshotsBefore, client.InNamespace("default"), client.MatchingLabels{
				gitops.SnapshotTypeLabel: gitops.SnapshotGroupType,
			})).Should(Succeed())
			groupSnapshotCountBefore := len(groupSnapshotsBefore.Items)

			result, err := adapter.EnsureGroupSnapshotExist()
			Expect(result.CancelRequest).To(BeFalse())
			Expect(result.RequeueRequest).To(BeFalse())
			Expect(err).ToNot(HaveOccurred())
			Expect(buf.String()).ShouldNot(ContainSubstring("PR/MR in snapshot is opened"))

			groupSnapshotsAfter := &applicationapiv1alpha1.SnapshotList{}
			Expect(k8sClient.List(adapter.context, groupSnapshotsAfter, client.InNamespace("default"), client.MatchingLabels{
				gitops.SnapshotTypeLabel: gitops.SnapshotGroupType,
			})).Should(Succeed())
			Expect(groupSnapshotsAfter.Items).To(HaveLen(groupSnapshotCountBefore))
		})

		It("Ensure group snapshot can be created", func() {
			var buf bytes.Buffer
			log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}

			ctrl := gomock.NewController(GinkgoT())
			mockStatus := status.NewMockStatusInterface(ctrl)
			mockStatus.EXPECT().FindSnapshotWithOpenedPR(gomock.Any(), gomock.Any(), gomock.Any()).Return(hasComSnapshot2, 0, nil)
			mockStatus.EXPECT().FindSnapshotWithOpenedPR(gomock.Any(), gomock.Any(), gomock.Any()).Return(hasComSnapshot3, 0, nil)
			// mockStatus.EXPECT().IsPRMRInSnapshotOpened(gomock.Any(), gomock.Any()).Return(true, nil)
			mockStatus.EXPECT().IsPRMRInSnapshotOpened(gomock.Any(), gomock.Any()).AnyTimes()

			adapter = NewAdapterWithApplication(ctx, hasComSnapshot1, hasApp, log, loader.NewMockLoader(), k8sClient)

			adapter.status = mockStatus
			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
				{
					ContextKey: loader.ApplicationContextKey,
					Resource:   hasApp,
				},
				{
					ContextKey: loader.SnapshotContextKey,
					Resource:   hasComSnapshot1,
				},
				{
					ContextKey: loader.GetBuildPLRContextKey,
					Resource:   []tektonv1.PipelineRun{},
				},
				{
					ContextKey: loader.ApplicationComponentsContextKey,
					Resource:   []applicationapiv1alpha1.Component{*hasComp, *hasCom1, *hasCom3, *hasCompMissingImageDigest, *hasCompWithValidImage},
				},
			})

			// create 3 snapshots here because we need to get snapshot twice so that we can't use the mocked snapshot
			Expect(k8sClient.Create(adapter.context, hasComSnapshot2)).Should(Succeed())
			Eventually(func() error {
				err := k8sClient.Get(adapter.context, types.NamespacedName{
					Name:      hasComSnapshot2.Name,
					Namespace: "default",
				}, hasComSnapshot2)
				return err
			}, time.Second*10).ShouldNot(HaveOccurred())
			Expect(k8sClient.Create(adapter.context, hasComSnapshot3)).Should(Succeed())
			Eventually(func() error {
				err := k8sClient.Get(adapter.context, types.NamespacedName{
					Name:      hasComSnapshot3.Name,
					Namespace: "default",
				}, hasComSnapshot3)
				return err
			}, time.Second*10).ShouldNot(HaveOccurred())

			result, err := adapter.EnsureGroupSnapshotExist()
			Expect(result.CancelRequest).To(BeFalse())
			Expect(result.RequeueRequest).To(BeFalse())
			Expect(buf.String()).Should(ContainSubstring("component cannot be added to snapshot for application due to missing containerImage"))
			Expect(err).NotTo(HaveOccurred())
			Eventually(func() bool {
				_ = k8sClient.Get(adapter.context, types.NamespacedName{
					Name:      hasComSnapshot2.Name,
					Namespace: "default",
				}, hasComSnapshot2)
				return metadata.HasAnnotation(hasComSnapshot2, gitops.PRGroupCreationAnnotation) &&
					Expect(hasComSnapshot2.Annotations[gitops.PRGroupCreationAnnotation]).Should(ContainSubstring("is created for pr group"))
			}, time.Second*10).Should(BeTrue())
			Eventually(func() bool {
				_ = k8sClient.Get(adapter.context, types.NamespacedName{
					Name:      hasComSnapshot3.Name,
					Namespace: "default",
				}, hasComSnapshot3)
				return metadata.HasAnnotation(hasComSnapshot3, gitops.PRGroupCreationAnnotation) &&
					Expect(hasComSnapshot3.Annotations[gitops.PRGroupCreationAnnotation]).Should(ContainSubstring("is created for pr group"))
			}, time.Second*10).Should(BeTrue())
		})
	})

	When("Adapter is created for component snapshot with pr group", func() {
		BeforeAll(func() {
			hasCompGroup.Spec.Components = []konfluxv1beta2.ComponentReference{
				konfluxv1beta2.ComponentReference{
					Name: hasComp.Name,
					ComponentVersion: konfluxv1beta2.ComponentVersionReference{
						Name:     "v1",
						Revision: "main",
					},
				},
				konfluxv1beta2.ComponentReference{
					Name: hasCom1.Name,
					ComponentVersion: konfluxv1beta2.ComponentVersionReference{
						Name:     "v1",
						Revision: "main",
					},
				},
				konfluxv1beta2.ComponentReference{
					Name: hasCom3.Name,
					ComponentVersion: konfluxv1beta2.ComponentVersionReference{
						Name:     "v1",
						Revision: "main",
					},
				},
			}
			Expect(k8sClient.Update(ctx, hasCompGroup)).Should(Succeed())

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
						Name:                  hasComp.Name,
						Version:               "v1",
						URL:                   SampleRepoLink,
						LastPromotedImage:     "",
						LastPromotedCommit:    "",
						LastPromotedBuildTime: &metav1.Time{Time: time.Now()},
					},
					konfluxv1beta2.ComponentState{
						Name:                  hasCom1.Name,
						Version:               "v1",
						URL:                   SampleRepoLink,
						LastPromotedImage:     fmt.Sprintf("%s@%s", sample_image, sampleDigest),
						LastPromotedCommit:    sample_commit,
						LastPromotedBuildTime: &metav1.Time{Time: time.Now()},
					},
					konfluxv1beta2.ComponentState{
						Name:                  hasCom3.Name,
						Version:               "v1",
						URL:                   SampleRepoLink,
						LastPromotedImage:     fmt.Sprintf("%s@%s", sample_image, sampleDigest),
						LastPromotedCommit:    sample_commit,
						LastPromotedBuildTime: &metav1.Time{Time: time.Now()},
					},
				},
			}
			Expect(k8sClient.Status().Update(ctx, hasCompGroup)).Should(Succeed())
		})

		It("ensures component snapshot will not be processed if it is not from pull/merge request", func() {
			var buf bytes.Buffer
			log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}
			hasComSnapshot1.Labels[gitops.PipelineAsCodeEventTypeLabel] = gitops.PipelineAsCodePushType
			adapter = NewAdapter(ctx, hasComSnapshot1, hasCompGroup, log, loader.NewMockLoader(), k8sClient)
			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
				{
					ContextKey: loader.ComponentGroupContextKey,
					Resource:   hasCompGroup,
				},
				{
					ContextKey: loader.SnapshotContextKey,
					Resource:   hasComSnapshot1,
				},
			})

			result, err := adapter.EnsureGroupSnapshotExist()
			Expect(result.CancelRequest).To(BeFalse())
			Expect(result.RequeueRequest).To(BeFalse())
			Expect(buf.String()).Should(ContainSubstring("The snapshot is not created by PAC pull request"))
			Expect(err).ToNot(HaveOccurred())
		})

		It("ensures component snapshot will not be processed if it has been processed", func() {
			var buf bytes.Buffer
			log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}
			hasComSnapshot1.Annotations[gitops.PRGroupCreationAnnotation] = "processed"
			adapter = NewAdapter(ctx, hasComSnapshot1, hasCompGroup, log, loader.NewMockLoader(), k8sClient)
			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
				{
					ContextKey: loader.ComponentGroupsContextKey,
					Resource:   hasCompGroup,
				},
				{
					ContextKey: loader.SnapshotContextKey,
					Resource:   hasComSnapshot1,
				},
			})

			result, err := adapter.EnsureGroupSnapshotExist()
			Expect(result.CancelRequest).To(BeFalse())
			Expect(result.RequeueRequest).To(BeFalse())
			Expect(buf.String()).Should(ContainSubstring("The PR group info has been processed for this component snapshot"))
			Expect(err).ToNot(HaveOccurred())
		})

		It("ensures component snapshot will not be processed if it has no pr group label/annotation", func() {
			var buf bytes.Buffer
			log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}
			Expect(metadata.DeleteLabel(hasComSnapshot1, gitops.PRGroupHashLabel)).ShouldNot(HaveOccurred())
			Expect(metadata.HasLabel(hasComSnapshot1, gitops.PRGroupHashLabel)).To(BeFalse())
			adapter = NewAdapter(ctx, hasComSnapshot1, hasCompGroup, log, loader.NewMockLoader(), k8sClient)
			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
				{
					ContextKey: loader.ComponentGroupsContextKey,
					Resource:   hasCompGroup,
				},
				{
					ContextKey: loader.SnapshotContextKey,
					Resource:   hasComSnapshot1,
				},
			})

			result, err := adapter.EnsureGroupSnapshotExist()
			Expect(result.CancelRequest).To(BeFalse())
			Expect(result.RequeueRequest).To(BeFalse())
			Expect(buf.String()).Should(ContainSubstring("Failed to get PR group label/annotation from snapshot"))
			Expect(err).ToNot(HaveOccurred())
			Expect(metadata.HasAnnotation(hasComSnapshot1, gitops.PRGroupCreationAnnotation)).To(BeTrue())
		})

		It("Calling EnsureGroupSnapshotExist when there is running build PLR belonging to the same pr group sha", func() {
			buildPipelineRun1.Status = tektonv1.PipelineRunStatus{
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
			Expect(k8sClient.Status().Update(ctx, buildPipelineRun1)).Should(Succeed())

			var buf bytes.Buffer
			log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}
			adapter = NewAdapter(ctx, hasComSnapshot1, hasCompGroup, log, loader.NewMockLoader(), k8sClient)
			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
				{
					ContextKey: loader.ComponentGroupsContextKey,
					Resource:   hasCompGroup,
				},
				{
					ContextKey: loader.SnapshotContextKey,
					Resource:   hasComSnapshot1,
				},
				{
					ContextKey: loader.GetBuildPLRContextKey,
					Resource:   []tektonv1.PipelineRun{*buildPipelineRun1},
				},
			})

			result, err := adapter.EnsureGroupSnapshotExist()
			Expect(result.CancelRequest).To(BeFalse())
			Expect(result.RequeueRequest).To(BeFalse())
			Expect(buf.String()).Should(ContainSubstring("is still running, won't create group snapshot"))
			Expect(err).ToNot(HaveOccurred())
			Expect(metadata.HasAnnotation(hasComSnapshot1, gitops.PRGroupCreationAnnotation)).To(BeTrue())
		})

		It("Calling EnsureGroupSnapshotExist when there is failed build PLR belonging to the same pr group sha", func() {
			buildPipelineRun1.Status = tektonv1.PipelineRunStatus{
				PipelineRunStatusFields: tektonv1.PipelineRunStatusFields{
					Results: []tektonv1.PipelineRunResult{},
				},
				Status: v1.Status{
					Conditions: v1.Conditions{
						apis.Condition{
							Reason: "failed",
							Status: "False",
							Type:   apis.ConditionSucceeded,
						},
					},
				},
			}
			Expect(k8sClient.Status().Update(ctx, buildPipelineRun1)).Should(Succeed())

			var buf bytes.Buffer
			log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}
			adapter = NewAdapter(ctx, hasComSnapshot1, hasCompGroup, log, loader.NewMockLoader(), k8sClient)
			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
				{
					ContextKey: loader.ComponentGroupsContextKey,
					Resource:   hasCompGroup,
				},
				{
					ContextKey: loader.SnapshotContextKey,
					Resource:   hasComSnapshot1,
				},
				{
					ContextKey: loader.GetBuildPLRContextKey,
					Resource:   []tektonv1.PipelineRun{*buildPipelineRun1},
				},
			})

			result, err := adapter.EnsureGroupSnapshotExist()
			Expect(result.CancelRequest).To(BeFalse())
			Expect(result.RequeueRequest).To(BeFalse())
			Expect(buf.String()).Should(ContainSubstring("failed, won't create group snapshot"))
			Expect(err).ToNot(HaveOccurred())
			Expect(metadata.HasAnnotation(hasComSnapshot1, gitops.PRGroupCreationAnnotation)).To(BeTrue())
		})

		It("Calling en when there is successful build PLR belonging to the same pr group sha but component snapshot is not created", func() {
			buildPipelineRun1.Status = tektonv1.PipelineRunStatus{
				PipelineRunStatusFields: tektonv1.PipelineRunStatusFields{
					Results: []tektonv1.PipelineRunResult{},
				},
				Status: v1.Status{
					Conditions: v1.Conditions{
						apis.Condition{
							Reason: "succeeded",
							Status: "True",
							Type:   apis.ConditionSucceeded,
						},
					},
				},
			}
			Expect(k8sClient.Status().Update(ctx, buildPipelineRun1)).Should(Succeed())

			var buf bytes.Buffer
			log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}
			adapter = NewAdapter(ctx, hasComSnapshot1, hasCompGroup, log, loader.NewMockLoader(), k8sClient)
			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
				{
					ContextKey: loader.ComponentGroupsContextKey,
					Resource:   hasCompGroup,
				},
				{
					ContextKey: loader.SnapshotContextKey,
					Resource:   hasComSnapshot1,
				},
				{
					ContextKey: loader.GetBuildPLRContextKey,
					Resource:   []tektonv1.PipelineRun{*buildPipelineRun1},
				},
			})

			result, err := adapter.EnsureGroupSnapshotExist()
			Expect(result.CancelRequest).To(BeFalse())
			Expect(result.RequeueRequest).To(BeFalse())
			Expect(buf.String()).Should(ContainSubstring("has succeeded but component snapshot has not been created now"))
			Expect(err).ToNot(HaveOccurred())
		})

		It("stops processing when the Snapshot repository cannot be resolved", func() {
			var buf bytes.Buffer
			log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}
			adapter = NewAdapter(ctx, hasComSnapshot1, hasCompGroup, log, loader.NewMockLoader(), k8sClient)
			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
				{
					ContextKey: loader.ComponentGroupsContextKey,
					Resource:   hasCompGroup,
				},
				{
					ContextKey: loader.SnapshotContextKey,
					Resource:   hasComSnapshot1,
				},
				{
					ContextKey: loader.GetBuildPLRContextKey,
					Resource:   []tektonv1.PipelineRun{},
				},
				{
					ContextKey: loader.GetPRSnapshotsKey,
					Resource:   []applicationapiv1alpha1.Snapshot{*hasComSnapshot1, *hasComSnapshot3},
				},
			})

			// create 3 snapshots here because we need to get snapshot twice so that we can't use the mocked snapshot
			Expect(k8sClient.Create(adapter.context, hasComSnapshot2)).Should(Succeed())
			Eventually(func() error {
				err := k8sClient.Get(adapter.context, types.NamespacedName{
					Name:      hasComSnapshot2.Name,
					Namespace: "default",
				}, hasComSnapshot2)
				return err
			}, time.Second*10).ShouldNot(HaveOccurred())
			Expect(k8sClient.Create(adapter.context, hasComSnapshot3)).Should(Succeed())
			Eventually(func() error {
				err := k8sClient.Get(adapter.context, types.NamespacedName{
					Name:      hasComSnapshot3.Name,
					Namespace: "default",
				}, hasComSnapshot3)
				return err
			}, time.Second*10).ShouldNot(HaveOccurred())

			result, err := adapter.EnsureGroupSnapshotExist()
			Expect(result.CancelRequest).To(BeFalse())
			Expect(result.RequeueRequest).To(BeFalse())
			Expect(buf.String()).Should(ContainSubstring("failed to resolve Snapshot repository"))
			Expect(err).ToNot(HaveOccurred())
		})

		It("Stop processing when there is only one component affected for pr group", func() {
			var buf bytes.Buffer
			log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}
			adapter = NewAdapter(ctx, hasComSnapshot1, hasCompGroup, log, loader.NewMockLoader(), k8sClient)
			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
				{
					ContextKey: loader.ComponentGroupsContextKey,
					Resource:   hasCompGroup,
				},
				{
					ContextKey: loader.SnapshotContextKey,
					Resource:   hasComSnapshot1,
				},
				{
					ContextKey: loader.GetBuildPLRContextKey,
					Resource:   []tektonv1.PipelineRun{},
				},
			})

			result, err := adapter.EnsureGroupSnapshotExist()
			Expect(result.CancelRequest).To(BeFalse())
			Expect(result.RequeueRequest).To(BeFalse())
			Expect(buf.String()).Should(ContainSubstring("The number 1 of components affected by this PR group feature1 is less than 2, skipping group snapshot creation"))
			Expect(err).ToNot(HaveOccurred())
		})

		It("should create group snapshot when always-create-group-snapshots is set on ComponentGroup with single PR component", func() {
			var buf bytes.Buffer
			log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}

			ctrl := gomock.NewController(GinkgoT())
			mockStatus := status.NewMockStatusInterface(ctrl)
			mockStatus.EXPECT().FindSnapshotWithOpenedPR(gomock.Any(), gomock.Any(), gomock.Any()).Return(hasComSnapshot1, 0, nil)
			mockStatus.EXPECT().IsPRMRInSnapshotOpened(gomock.Any(), gomock.Any()).AnyTimes()

			compGroupWithAnnotation := hasCompGroup.DeepCopy()
			if compGroupWithAnnotation.Annotations == nil {
				compGroupWithAnnotation.Annotations = map[string]string{}
			}
			compGroupWithAnnotation.Annotations[helpers.AlwaysCreateGroupSnapshotAnnotationName] = "true"
			compGroupWithAnnotation.Spec.Components = []konfluxv1beta2.ComponentReference{
				{
					Name: hasCom1.Name,
					ComponentVersion: konfluxv1beta2.ComponentVersionReference{
						Name:     "v1",
						Revision: "main",
					},
				},
			}

			sampleTuple := loader.Tuple{ComponentName: hasCom1.Name, ComponentVersion: "v1"}
			adapter = NewAdapter(ctx, hasComSnapshot1, compGroupWithAnnotation, log, loader.NewMockLoader(), k8sClient)
			adapter.status = mockStatus
			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
				{
					ContextKey: loader.ComponentGroupsContextKey,
					Resource:   compGroupWithAnnotation,
				},
				{
					ContextKey: loader.SnapshotContextKey,
					Resource:   hasComSnapshot1,
				},
				{
					ContextKey: loader.GetBuildPLRContextKey,
					Resource:   []tektonv1.PipelineRun{},
				},
				{
					ContextKey: loader.GetComponentsFromSnapshotForPRGroupKey,
					Resource:   []loader.Tuple{sampleTuple},
				},
			})

			groupSnapshotsBefore := &applicationapiv1alpha1.SnapshotList{}
			Expect(k8sClient.List(adapter.context, groupSnapshotsBefore, client.InNamespace("default"), client.MatchingLabels{
				gitops.SnapshotTypeLabel: gitops.SnapshotGroupType,
				gitops.PRGroupHashLabel:  prGroupSha,
			})).Should(Succeed())
			groupSnapshotCountBefore := len(groupSnapshotsBefore.Items)

			result, err := adapter.EnsureGroupSnapshotExist()
			Expect(result.CancelRequest).To(BeFalse())
			Expect(result.RequeueRequest).To(BeFalse())
			Expect(err).ToNot(HaveOccurred())
			Expect(buf.String()).ShouldNot(ContainSubstring("less than 2, skipping group snapshot creation"))
			Eventually(func() int {
				groupSnapshots := &applicationapiv1alpha1.SnapshotList{}
				err := k8sClient.List(adapter.context, groupSnapshots, client.InNamespace("default"), client.MatchingLabels{
					gitops.SnapshotTypeLabel: gitops.SnapshotGroupType,
					gitops.PRGroupHashLabel:  prGroupSha,
				})
				if err != nil {
					return 0
				}
				return len(groupSnapshots.Items)
			}, time.Second*10).Should(Equal(groupSnapshotCountBefore + 1))

			Eventually(func() bool {
				err := k8sClient.Get(adapter.context, types.NamespacedName{
					Name:      hasComSnapshot1.Name,
					Namespace: "default",
				}, hasComSnapshot1)
				return err == nil && gitops.HasPRGroupProcessed(hasComSnapshot1)
			}, time.Second*10).Should(BeTrue())

			buf.Reset()
			result, err = adapter.EnsureGroupSnapshotExist()
			Expect(result.CancelRequest).To(BeFalse())
			Expect(result.RequeueRequest).To(BeFalse())
			Expect(err).ToNot(HaveOccurred())
			Expect(buf.String()).Should(ContainSubstring("The PR group info has been processed for this component snapshot"))

			groupSnapshots := &applicationapiv1alpha1.SnapshotList{}
			Expect(k8sClient.List(adapter.context, groupSnapshots, client.InNamespace("default"), client.MatchingLabels{
				gitops.SnapshotTypeLabel: gitops.SnapshotGroupType,
				gitops.PRGroupHashLabel:  prGroupSha,
			})).Should(Succeed())
			Expect(groupSnapshots.Items).To(HaveLen(groupSnapshotCountBefore + 1))
		})

		It("should not create group snapshot when always-create-group-snapshots is set on ComponentGroup but no valid PR component snapshot exists", func() {
			var buf bytes.Buffer
			log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}

			ctrl := gomock.NewController(GinkgoT())
			mockStatus := status.NewMockStatusInterface(ctrl)
			mockStatus.EXPECT().FindSnapshotWithOpenedPR(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, 0, nil)
			mockStatus.EXPECT().IsPRMRInSnapshotOpened(gomock.Any(), gomock.Any()).AnyTimes()

			compGroupWithAnnotation := hasCompGroup.DeepCopy()
			if compGroupWithAnnotation.Annotations == nil {
				compGroupWithAnnotation.Annotations = map[string]string{}
			}
			compGroupWithAnnotation.Annotations[helpers.AlwaysCreateGroupSnapshotAnnotationName] = "true"
			compGroupWithAnnotation.Spec.Components = []konfluxv1beta2.ComponentReference{
				{
					Name: hasCom1.Name,
					ComponentVersion: konfluxv1beta2.ComponentVersionReference{
						Name:     "v1",
						Revision: "main",
					},
				},
			}

			sampleTuple := loader.Tuple{ComponentName: hasCom1.Name, ComponentVersion: "v1"}
			adapter = NewAdapter(ctx, hasComSnapshot1, compGroupWithAnnotation, log, loader.NewMockLoader(), k8sClient)
			adapter.status = mockStatus
			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
				{
					ContextKey: loader.ComponentGroupsContextKey,
					Resource:   compGroupWithAnnotation,
				},
				{
					ContextKey: loader.SnapshotContextKey,
					Resource:   hasComSnapshot1,
				},
				{
					ContextKey: loader.GetBuildPLRContextKey,
					Resource:   []tektonv1.PipelineRun{},
				},
				{
					ContextKey: loader.GetComponentsFromSnapshotForPRGroupKey,
					Resource:   []loader.Tuple{sampleTuple},
				},
			})

			groupSnapshotsBefore := &applicationapiv1alpha1.SnapshotList{}
			Expect(k8sClient.List(adapter.context, groupSnapshotsBefore, client.InNamespace("default"), client.MatchingLabels{
				gitops.SnapshotTypeLabel: gitops.SnapshotGroupType,
			})).Should(Succeed())
			groupSnapshotCountBefore := len(groupSnapshotsBefore.Items)

			result, err := adapter.EnsureGroupSnapshotExist()
			Expect(result.CancelRequest).To(BeFalse())
			Expect(result.RequeueRequest).To(BeFalse())
			Expect(err).ToNot(HaveOccurred())
			Expect(buf.String()).ShouldNot(ContainSubstring("PR/MR in snapshot is opened"))

			groupSnapshotsAfter := &applicationapiv1alpha1.SnapshotList{}
			Expect(k8sClient.List(adapter.context, groupSnapshotsAfter, client.InNamespace("default"), client.MatchingLabels{
				gitops.SnapshotTypeLabel: gitops.SnapshotGroupType,
			})).Should(Succeed())
			Expect(groupSnapshotsAfter.Items).To(HaveLen(groupSnapshotCountBefore))
		})

		It("Ensure group snapshot can be created", func() {
			var buf bytes.Buffer
			log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}

			ctrl := gomock.NewController(GinkgoT())
			mockStatus := status.NewMockStatusInterface(ctrl)
			mockStatus.EXPECT().FindSnapshotWithOpenedPR(gomock.Any(), gomock.Any(), gomock.Any()).Return(hasComSnapshot2, 0, nil)
			mockStatus.EXPECT().FindSnapshotWithOpenedPR(gomock.Any(), gomock.Any(), gomock.Any()).Return(hasComSnapshot3, 0, nil)
			// mockStatus.EXPECT().IsPRMRInSnapshotOpened(gomock.Any(), gomock.Any()).Return(true, nil)
			mockStatus.EXPECT().IsPRMRInSnapshotOpened(gomock.Any(), gomock.Any()).AnyTimes()

			tmpHasCompGroup := hasCompGroup.DeepCopy()
			tmpHasCompGroup.Spec = konfluxv1beta2.ComponentGroupSpec{
				Components: []konfluxv1beta2.ComponentReference{
					{
						Name: hasComp.Name,
						ComponentVersion: konfluxv1beta2.ComponentVersionReference{
							Name:     "v1",
							Revision: "main",
						},
					},
					{
						Name: hasCom1.Name,
						ComponentVersion: konfluxv1beta2.ComponentVersionReference{
							Name:     "v1",
							Revision: "main",
						},
					},
					{
						Name: hasCom3.Name,
						ComponentVersion: konfluxv1beta2.ComponentVersionReference{
							Name:     "v1",
							Revision: "main",
						},
					},
					{
						Name: hasCompMissingImageDigest.Name,
						ComponentVersion: konfluxv1beta2.ComponentVersionReference{
							Name:     "v1",
							Revision: "main",
						},
					},
					{
						Name: hasCompWithValidImage.Name,
						ComponentVersion: konfluxv1beta2.ComponentVersionReference{
							Name:     "v1",
							Revision: "main",
						},
					},
				},
			}
			tmpHasCompGroup.Status = konfluxv1beta2.ComponentGroupStatus{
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
					{
						Name:                  hasComp.Name,
						Version:               "v1",
						URL:                   SampleRepoLink,
						LastPromotedImage:     sample_image,
						LastPromotedCommit:    sample_commit,
						LastPromotedBuildTime: &metav1.Time{Time: time.Now()},
					},
					{
						Name:                  hasCom1.Name,
						Version:               "v1",
						URL:                   SampleRepoLink,
						LastPromotedImage:     sample_image,
						LastPromotedCommit:    sample_commit,
						LastPromotedBuildTime: &metav1.Time{Time: time.Now()},
					},
					{
						Name:                  hasCom3.Name,
						Version:               "v1",
						URL:                   SampleRepoLink,
						LastPromotedImage:     sample_image,
						LastPromotedCommit:    sample_commit,
						LastPromotedBuildTime: &metav1.Time{Time: time.Now()},
					},
					{
						Name:                  hasCompMissingImageDigest.Name,
						Version:               "v1",
						URL:                   SampleRepoLink,
						LastPromotedCommit:    sample_commit,
						LastPromotedBuildTime: &metav1.Time{Time: time.Now()},
					},
					{
						Name:                  hasCompWithValidImage.Name,
						Version:               "v1",
						URL:                   SampleRepoLink,
						LastPromotedImage:     sample_image,
						LastPromotedCommit:    sample_commit,
						LastPromotedBuildTime: &metav1.Time{Time: time.Now()},
					},
				},
			}

			adapter = NewAdapter(ctx, hasComSnapshot1, tmpHasCompGroup, log, loader.NewMockLoader(), k8sClient)

			adapter.status = mockStatus
			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
				{
					ContextKey: loader.ComponentGroupsContextKey,
					Resource:   hasCompGroup,
				},
				{
					ContextKey: loader.SnapshotContextKey,
					Resource:   hasComSnapshot1,
				},
				{
					ContextKey: loader.GetBuildPLRContextKey,
					Resource:   []tektonv1.PipelineRun{},
				},
			})

			// create 3 snapshots here because we need to get snapshot twice so that we can't use the mocked snapshot
			Expect(k8sClient.Create(adapter.context, hasComSnapshot2)).Should(Succeed())
			Eventually(func() error {
				err := k8sClient.Get(adapter.context, types.NamespacedName{
					Name:      hasComSnapshot2.Name,
					Namespace: "default",
				}, hasComSnapshot2)
				return err
			}, time.Second*10).ShouldNot(HaveOccurred())
			Expect(k8sClient.Create(adapter.context, hasComSnapshot3)).Should(Succeed())
			Eventually(func() error {
				err := k8sClient.Get(adapter.context, types.NamespacedName{
					Name:      hasComSnapshot3.Name,
					Namespace: "default",
				}, hasComSnapshot3)
				return err
			}, time.Second*10).ShouldNot(HaveOccurred())

			result, err := adapter.EnsureGroupSnapshotExist()
			Expect(result.CancelRequest).To(BeFalse())
			Expect(result.RequeueRequest).To(BeFalse())
			Expect(buf.String()).Should(ContainSubstring("component cannot be added to snapshot for application due to missing containerImage"))
			Expect(err).NotTo(HaveOccurred())
			Eventually(func() bool {
				_ = k8sClient.Get(adapter.context, types.NamespacedName{
					Name:      hasComSnapshot2.Name,
					Namespace: "default",
				}, hasComSnapshot2)
				return metadata.HasAnnotation(hasComSnapshot2, gitops.PRGroupCreationAnnotation) &&
					Expect(hasComSnapshot2.Annotations[gitops.PRGroupCreationAnnotation]).Should(ContainSubstring("is created for pr group"))
			}, time.Second*10).Should(BeTrue())
			Eventually(func() bool {
				_ = k8sClient.Get(adapter.context, types.NamespacedName{
					Name:      hasComSnapshot3.Name,
					Namespace: "default",
				}, hasComSnapshot3)
				return metadata.HasAnnotation(hasComSnapshot3, gitops.PRGroupCreationAnnotation) &&
					Expect(hasComSnapshot3.Annotations[gitops.PRGroupCreationAnnotation]).Should(ContainSubstring("is created for pr group"))
			}, time.Second*10).Should(BeTrue())
		})
	})

	When("old integration pipelinerun gets cancelled because newer pipelinerun gets triggered [APPLICATION]", func() {

		It("ensures that old component snapshot together with integration pipelinerun has been canceled", func() {
			integrationPipelineRunOld.Status = tektonv1.PipelineRunStatus{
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
			Expect(k8sClient.Status().Update(ctx, integrationPipelineRunOld)).Should(Succeed())
			var buf bytes.Buffer
			log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}

			adapter = NewAdapterWithApplication(ctx, hasOldCompSnapshotPR, hasApp, log, loader.NewMockLoader(), k8sClient)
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
					Resource:   hasOldCompSnapshotPR,
				},
				{
					ContextKey: loader.SnapshotComponentsContextKey,
					Resource:   []applicationapiv1alpha1.Component{*hasComp},
				},
				{
					ContextKey: loader.AllIntegrationTestScenariosContextKey,
					Resource:   []v1beta2.IntegrationTestScenario{*integrationTestScenario},
				},
				{
					ContextKey: loader.RequiredIntegrationTestScenariosForSnapshotContextKey,
					Resource:   []v1beta2.IntegrationTestScenario{*integrationTestScenario},
				},
			})
			//create new group snapshot
			Expect(k8sClient.Create(adapter.context, hasNewCompSnapshotPR)).Should(Succeed())
			Eventually(func() error {
				err := k8sClient.Get(adapter.context, types.NamespacedName{
					Name:      hasNewCompSnapshotPR.Name,
					Namespace: "default",
				}, hasNewCompSnapshotPR)
				return err
			}, time.Second*10).ShouldNot(HaveOccurred())
			result, err := adapter.EnsureIntegrationPipelineRunsExist()
			Expect(result.CancelRequest).To(BeFalse())
			Expect(result.RequeueRequest).To(BeFalse())
			foundStatusCondition := meta.FindStatusCondition(hasOldCompSnapshotPR.Status.Conditions, gitops.AppStudioIntegrationStatusCondition)
			Expect(foundStatusCondition.Reason).To(Equal(gitops.AppStudioIntegrationStatusCanceled))
			Expect(err).ToNot(HaveOccurred())
			// Checking for .spec.status cancelledRunFinally
			loader := loader.NewLoader()
			plrspecstatus := tektonv1.PipelineRunSpec{
				Status: tektonv1.PipelineRunSpecStatusCancelledRunFinally,
			}
			pipelineRuns, err := loader.GetAllPipelineRunsForSnapshotAndScenario(ctx, k8sClient, hasOldCompSnapshotPR, integrationTestScenario)
			for _, plr := range *pipelineRuns {
				Expect(plr.Spec.Status).To(Equal(plrspecstatus.Status))
			}
			Expect(err).ToNot(HaveOccurred())

		})

	})

	When("old integration pipelinerun gets cancelled because newer pipelinerun gets triggered", func() {

		It("ensures that old component snapshot together with integration pipelinerun has been canceled", func() {
			integrationPipelineRunOld.Status = tektonv1.PipelineRunStatus{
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
			Expect(k8sClient.Status().Update(ctx, integrationPipelineRunOld)).Should(Succeed())
			var buf bytes.Buffer
			log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}

			adapter = NewAdapter(ctx, hasOldCompSnapshotPR, hasCompGroup, log, loader.NewMockLoader(), k8sClient)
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
					Resource:   hasOldCompSnapshotPR,
				},
				{
					ContextKey: loader.SnapshotComponentsContextKey,
					Resource:   []applicationapiv1alpha1.Component{*hasComp},
				},
				{
					ContextKey: loader.AllIntegrationTestScenariosForComponentGroupContextKey,
					Resource:   []v1beta2.IntegrationTestScenario{*integrationTestScenario},
				},
				{
					ContextKey: loader.RequiredIntegrationTestScenariosForSnapshotContextKey,
					Resource:   []v1beta2.IntegrationTestScenario{*integrationTestScenario},
				},
			})
			//create new group snapshot
			Expect(k8sClient.Create(adapter.context, hasNewCompSnapshotPR)).Should(Succeed())
			Eventually(func() error {
				err := k8sClient.Get(adapter.context, types.NamespacedName{
					Name:      hasNewCompSnapshotPR.Name,
					Namespace: "default",
				}, hasNewCompSnapshotPR)
				return err
			}, time.Second*10).ShouldNot(HaveOccurred())
			result, err := adapter.EnsureIntegrationPipelineRunsExist()
			Expect(result.CancelRequest).To(BeFalse())
			Expect(result.RequeueRequest).To(BeFalse())
			foundStatusCondition := meta.FindStatusCondition(hasOldCompSnapshotPR.Status.Conditions, gitops.AppStudioIntegrationStatusCondition)
			Expect(foundStatusCondition).NotTo(BeNil())
			Expect(foundStatusCondition.Reason).To(Equal(gitops.AppStudioIntegrationStatusCanceled))
			Expect(err).ToNot(HaveOccurred())
			// Checking for .spec.status cancelledRunFinally
			loader := loader.NewLoader()
			plrspecstatus := tektonv1.PipelineRunSpec{
				Status: tektonv1.PipelineRunSpecStatusCancelledRunFinally,
			}
			pipelineRuns, err := loader.GetAllPipelineRunsForSnapshotAndScenario(ctx, k8sClient, hasOldCompSnapshotPR, integrationTestScenario)
			for _, plr := range *pipelineRuns {
				Expect(plr.Spec.Status).To(Equal(plrspecstatus.Status))
			}
			Expect(err).ToNot(HaveOccurred())

		})

	})

	// NOTE: Do this in group snapshot ticket
	When("old integration pipelinerun gets cancelled because newer pipelinerun gets triggered for group snapshot", func() {
		It("ensures that old group snapshot together with integration pipelinerun can be canceled", func() {
			integrationPipelineRunOld.Labels["appstudio.openshift.io/snapshot"] = integrationPipelineRunOld.Name
			hasOldGroupSnapshot.CreationTimestamp = metav1.NewTime(time.Now())
			hasNewGroupSnapshot.CreationTimestamp = metav1.NewTime(time.Now().Add(time.Hour * 1))
			Expect(k8sClient.Update(ctx, integrationPipelineRunOld)).Should(Succeed())
			integrationPipelineRunOld.Status = tektonv1.PipelineRunStatus{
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
			Expect(k8sClient.Status().Update(ctx, integrationPipelineRunOld)).Should(Succeed())
			var buf bytes.Buffer
			log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}

			adapter = NewAdapterWithApplication(ctx, hasNewGroupSnapshot, hasApp, log, loader.NewMockLoader(), k8sClient)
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
					ContextKey: loader.GetGroupSnapshotsKey,
					Resource:   []applicationapiv1alpha1.Snapshot{*hasOldGroupSnapshot, *hasNewGroupSnapshot},
				},
				{
					ContextKey: loader.AllIntegrationTestScenariosContextKey,
					Resource:   []v1beta2.IntegrationTestScenario{*integrationTestScenario},
				},
				{
					ContextKey: loader.RequiredIntegrationTestScenariosForSnapshotContextKey,
					Resource:   []v1beta2.IntegrationTestScenario{*integrationTestScenario},
				},
			})
			result, err := adapter.EnsureIntegrationPipelineRunsExist()
			Expect(result.CancelRequest).To(BeFalse())
			Expect(result.RequeueRequest).To(BeFalse())
			Expect(err).Should(Succeed())
			Expect(buf.String()).Should(ContainSubstring("integration test pipelineruns have been cancelled"))
			Expect(buf.String()).Should(ContainSubstring("older snapshot snapshotoldgroup-sample and its integration pipelinerun have been marked as cancelled"))
			result, err = adapter.EnsureIntegrationPipelineRunsExist()
			Expect(result.CancelRequest).To(BeFalse())
			Expect(result.RequeueRequest).To(BeFalse())
			Expect(err).Should(Succeed())
			Expect(buf.String()).Should(ContainSubstring("Snapshot has been marked as cancelled previously, skipping marking it"))
		})
	})

	Context("When testing shouldUpdateIntegrationGitResolver", func() {
		It("should return true for PR snapshots with PipelineRun ResourceKind", func() {
			snapshotPR := &applicationapiv1alpha1.Snapshot{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "snapshot-pr",
					Namespace: "default",
					Labels: map[string]string{
						gitops.PipelineAsCodePullRequestAnnotation: "1",
						gitops.PipelineAsCodeEventTypeLabel:        "pull_request",
					},
				},
			}

			integrationTestScenario := &v1beta2.IntegrationTestScenario{
				Spec: v1beta2.IntegrationTestScenarioSpec{
					ResolverRef: v1beta2.ResolverRef{
						ResourceKind: tektonconsts.ResourceKindPipelineRun,
					},
				},
			}

			result := shouldUpdateIntegrationGitResolver(integrationTestScenario, snapshotPR)
			Expect(result).To(BeTrue())
		})

		It("should return false for push event snapshots", func() {
			snapshotPush := &applicationapiv1alpha1.Snapshot{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "snapshot-push",
					Namespace: "default",
					Labels: map[string]string{
						gitops.PipelineAsCodeEventTypeLabel: "push",
					},
				},
			}

			integrationTestScenario := &v1beta2.IntegrationTestScenario{
				Spec: v1beta2.IntegrationTestScenarioSpec{
					ResolverRef: v1beta2.ResolverRef{
						ResourceKind: tektonconsts.ResourceKindPipelineRun,
					},
				},
			}

			result := shouldUpdateIntegrationGitResolver(integrationTestScenario, snapshotPush)
			Expect(result).To(BeFalse())
		})

		It("should return false for snapshots with Pipeline ResourceKind instead of PipelineRun", func() {
			snapshotPR := &applicationapiv1alpha1.Snapshot{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "snapshot-pr",
					Namespace: "default",
					Labels: map[string]string{
						gitops.PipelineAsCodePullRequestAnnotation: "1",
						gitops.PipelineAsCodeEventTypeLabel:        "pull_request",
					},
				},
			}

			integrationTestScenario := &v1beta2.IntegrationTestScenario{
				Spec: v1beta2.IntegrationTestScenarioSpec{
					ResolverRef: v1beta2.ResolverRef{
						ResourceKind: tektonconsts.ResourceKindPipeline,
					},
				},
			}

			result := shouldUpdateIntegrationGitResolver(integrationTestScenario, snapshotPR)
			Expect(result).To(BeFalse())
		})

		It("should return false for snapshots without PR labels", func() {
			snapshotRegular := &applicationapiv1alpha1.Snapshot{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "snapshot-regular",
					Namespace: "default",
				},
			}

			integrationTestScenario := &v1beta2.IntegrationTestScenario{
				Spec: v1beta2.IntegrationTestScenarioSpec{
					ResolverRef: v1beta2.ResolverRef{
						ResourceKind: tektonconsts.ResourceKindPipelineRun,
					},
				},
			}

			result := shouldUpdateIntegrationGitResolver(integrationTestScenario, snapshotRegular)
			Expect(result).To(BeFalse())
		})
	})

	Context("When testing createIntegrationPipelineRun with pipeline resolver updates", func() {
		const (
			testSourceRepoUrl = "https://github.com/someuser/integration-examples" // is without .git suffix
			testTargetRepoUrl = "https://github.com/test/integration-examples"     // is without .git suffix
		)

		It("should call WithUpdatedPipelineGitResolver for PR snapshots with PipelineRun ResourceKind", func() {
			hasSnapshotPR.Annotations = map[string]string{
				gitops.PipelineAsCodeRepoURLAnnotation:      testTargetRepoUrl,
				gitops.PipelineAsCodeTargetBranchAnnotation: "main",
				gitops.PipelineAsCodeGitSourceURLAnnotation: testSourceRepoUrl,
				gitops.PipelineAsCodeSHAAnnotation:          sourceRepoRef,
			}
			hasSnapshotPR.Labels = map[string]string{
				gitops.PipelineAsCodePullRequestAnnotation: "1",
				gitops.PipelineAsCodeEventTypeLabel:        "pull_request",
			}

			integrationTestScenarioPR := integrationTestScenario.DeepCopy()
			integrationTestScenarioPR.Spec.ResolverRef = v1beta2.ResolverRef{
				Resolver:     "git",
				ResourceKind: tektonconsts.ResourceKindPipelineRun,
				Params: []v1beta2.ResolverParameter{
					{
						Name:  "url",
						Value: testTargetRepoUrl,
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
			}

			resolutionRequest := resolutionv1beta1.ResolutionRequest{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "sample-resolutionrequest",
					Namespace: "default",
				},
				Spec: resolutionv1beta1.ResolutionRequestSpec{
					Params: []tektonv1.Param{
						{
							Name: "url",
							Value: tektonv1.ParamValue{
								Type:      tektonv1.ParamTypeString,
								StringVal: testTargetRepoUrl,
							},
						},
						{
							Name: "pathInRepo",
							Value: tektonv1.ParamValue{
								Type:      tektonv1.ParamTypeString,
								StringVal: "pipelineruns/integration_pipelinerun_pass.yaml",
							},
						},
						{
							Name: "revision",
							Value: tektonv1.ParamValue{
								Type:      tektonv1.ParamTypeString,
								StringVal: "main",
							},
						},
					},
				},
				Status: resolutionv1beta1.ResolutionRequestStatus{
					ResolutionRequestStatusFields: resolutionv1beta1.ResolutionRequestStatusFields{
						Data: tekton.GenerateCleanData(expectedPipelineYAML),
					},
					Status: v1.Status{
						Conditions: []apis.Condition{
							{
								Type:   apis.ConditionSucceeded,
								Status: corev1.ConditionTrue,
							},
						},
					},
				},
			}

			var buf bytes.Buffer
			log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}
			adapter.logger = log
			adapter.snapshot = hasSnapshotPR
			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
				{
					ContextKey: loader.ResolutionRequestContextKey,
					Resource:   resolutionRequest,
				},
			})

			pipelineRun, err := adapter.createIntegrationPipelineRun(integrationTestScenarioPR)
			Expect(err).ToNot(HaveOccurred())
			Expect(pipelineRun).ToNot(BeNil())

			// Verify that the log message indicates both task and pipeline resolver updates
			Expect(buf.String()).Should(ContainSubstring("use the integration test task/taskrun from the code in the pr of snapshot"))

			// Verify that pipeline resolver params are updated (not just task resolvers)
			// The pipeline ref should have the source repo URL and SHA
			foundSourceUrl := false
			foundSourceRevision := false

			for _, param := range pipelineRun.Spec.PipelineRef.Params {
				if param.Name == tektonconsts.TektonResolverGitParamURL {
					foundSourceUrl = true
					Expect(helpers.UrlToGitUrl(param.Value.StringVal)).To(Equal(helpers.UrlToGitUrl(testSourceRepoUrl + ".git")))
				}
				if param.Name == tektonconsts.TektonResolverGitParamRevision {
					foundSourceRevision = true
					Expect(param.Value.StringVal).To(Equal(sourceRepoRef))
				}
			}

			Expect(foundSourceUrl).To(BeTrue(), "Pipeline resolver URL should be updated to source repo")
			Expect(foundSourceRevision).To(BeTrue(), "Pipeline resolver revision should be updated to source SHA")
		})

		It("should NOT call WithUpdatedPipelineGitResolver for push event snapshots", func() {
			hasSnapshotPush := hasSnapshot.DeepCopy()
			hasSnapshotPush.Labels = map[string]string{
				gitops.PipelineAsCodeEventTypeLabel: "push",
			}

			integrationTestScenarioPR := integrationTestScenario.DeepCopy()
			integrationTestScenarioPR.Spec.ResolverRef = v1beta2.ResolverRef{
				Resolver:     "git",
				ResourceKind: tektonconsts.ResourceKindPipelineRun,
				Params: []v1beta2.ResolverParameter{
					{
						Name:  "url",
						Value: testTargetRepoUrl,
					},
					{
						Name:  "revision",
						Value: "main",
					},
				},
			}

			var buf bytes.Buffer
			log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}
			adapter.logger = log
			adapter.snapshot = hasSnapshotPush

			pipelineRun, err := adapter.createIntegrationPipelineRun(integrationTestScenarioPR)
			Expect(err).ToNot(HaveOccurred())
			Expect(pipelineRun).ToNot(BeNil())

			// Verify that the log message does NOT indicate resolver updates
			Expect(buf.String()).ShouldNot(ContainSubstring("use the integration test task/taskrun from the code in the pr of snapshot"))
		})

		It("should NOT call WithUpdatedPipelineGitResolver for Pipeline ResourceKind scenarios", func() {
			hasSnapshotPR.Annotations = map[string]string{
				gitops.PipelineAsCodeRepoURLAnnotation:      testTargetRepoUrl,
				gitops.PipelineAsCodeTargetBranchAnnotation: "main",
			}
			hasSnapshotPR.Labels = map[string]string{
				gitops.PipelineAsCodePullRequestAnnotation: "1",
				gitops.PipelineAsCodeEventTypeLabel:        "pull_request",
			}

			integrationTestScenarioPipeline := integrationTestScenario.DeepCopy()
			integrationTestScenarioPipeline.Spec.ResolverRef = v1beta2.ResolverRef{
				Resolver:     "git",
				ResourceKind: tektonconsts.ResourceKindPipeline, // Not PipelineRun
				Params: []v1beta2.ResolverParameter{
					{
						Name:  "url",
						Value: testTargetRepoUrl,
					},
					{
						Name:  "revision",
						Value: "main",
					},
				},
			}

			var buf bytes.Buffer
			log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}
			adapter.logger = log
			adapter.snapshot = hasSnapshotPR

			pipelineRun, err := adapter.createIntegrationPipelineRun(integrationTestScenarioPipeline)
			Expect(err).ToNot(HaveOccurred())
			Expect(pipelineRun).ToNot(BeNil())

			// Verify that the log message does NOT indicate resolver updates
			Expect(buf.String()).ShouldNot(ContainSubstring("use the integration test task/taskrun from the code in the pr of snapshot"))
		})
	})

	When("Adapter is created for EnsureParentSnapshotsExist", func() {
		var parentCompGroup *konfluxv1beta2.ComponentGroup

		BeforeEach(func() {
			parentCompGroup = &konfluxv1beta2.ComponentGroup{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "parent-component-group-sample",
					Namespace: "default",
				},
				Spec: konfluxv1beta2.ComponentGroupSpec{
					Components: []konfluxv1beta2.ComponentReference{
						{
							Name: "component-sample",
							ComponentVersion: konfluxv1beta2.ComponentVersionReference{
								Name: "v1",
							},
						},
					},
				},
			}
			Expect(k8sClient.Create(ctx, parentCompGroup)).Should(Succeed())
			parentCompGroup.Status = konfluxv1beta2.ComponentGroupStatus{
				GlobalCandidateList: []konfluxv1beta2.ComponentState{
					{
						Name:              "component-sample",
						Version:           "v1",
						URL:               SampleRepoLink,
						LastPromotedImage: sample_image + "@" + sampleDigest,
					},
				},
			}
			Expect(k8sClient.Status().Update(ctx, parentCompGroup)).Should(Succeed())
		})

		AfterEach(func() {
			err := k8sClient.Delete(ctx, parentCompGroup)
			Expect(err == nil || errors.IsNotFound(err)).To(BeTrue())
		})

		It("skips when componentGroup is nil (application model)", func() {
			adapter = NewAdapterWithApplication(ctx, hasCGSnapshot, hasApp, logger, loader.NewMockLoader(), k8sClient)
			result, err := adapter.EnsureParentSnapshotsExist()
			Expect(err).ToNot(HaveOccurred())
			Expect(result.CancelRequest).To(BeFalse())
			Expect(result.RequeueRequest).To(BeFalse())
		})

		It("skips when parent snapshots have already been created", func() {
			meta.SetStatusCondition(&hasCGSnapshot.Status.Conditions, metav1.Condition{
				Type:    gitops.ParentSnapshotsCreatedCondition,
				Status:  metav1.ConditionTrue,
				Reason:  "SnapshotsCreated",
				Message: "All parent snapshots have been created",
			})
			adapter = NewAdapter(ctx, hasCGSnapshot, hasCompGroup, logger, loader.NewMockLoader(), k8sClient)
			result, err := adapter.EnsureParentSnapshotsExist()
			Expect(err).ToNot(HaveOccurred())
			Expect(result.CancelRequest).To(BeFalse())
			Expect(result.RequeueRequest).To(BeFalse())
		})

		It("marks as created and continues when no parent component groups exist", func() {
			adapter = NewAdapter(ctx, hasCGSnapshot, hasCompGroup, logger, loader.NewMockLoader(), k8sClient)
			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
				{
					ContextKey: loader.ComponentGroupsContextKey,
					Resource:   []konfluxv1beta2.ComponentGroup{},
				},
			})

			result, err := adapter.EnsureParentSnapshotsExist()
			Expect(err).ToNot(HaveOccurred())
			Expect(result.CancelRequest).To(BeFalse())
			Expect(result.RequeueRequest).To(BeFalse())

			// Use Eventually to handle the deferred status patch racing with the Get.
			Eventually(func() bool {
				err := k8sClient.Get(ctx, types.NamespacedName{
					Name: hasCGSnapshot.Name, Namespace: hasCGSnapshot.Namespace,
				}, hasCGSnapshot)
				return err == nil && gitops.ParentSnapshotsCreated(hasCGSnapshot)
			}, time.Second*10).Should(BeTrue())
		})

		It("creates a parent snapshot for each parent component group and marks as created", func() {
			adapter = NewAdapter(ctx, hasCGSnapshot, hasCompGroup, logger, loader.NewMockLoader(), k8sClient)
			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
				{
					ContextKey: loader.ComponentGroupsContextKey,
					Resource:   []konfluxv1beta2.ComponentGroup{*parentCompGroup},
				},
				{
					ContextKey: loader.NestedComponentGroupsContextKey,
					Resource:   []konfluxv1beta2.ComponentGroup{},
				},
			})

			result, err := adapter.EnsureParentSnapshotsExist()
			Expect(err).ToNot(HaveOccurred())
			Expect(result.CancelRequest).To(BeFalse())
			Expect(result.RequeueRequest).To(BeFalse())

			// The child snapshot should be marked as having parent snapshots created.
			// Use Eventually to handle the deferred status patch racing with the Get.
			Eventually(func() bool {
				err := k8sClient.Get(ctx, types.NamespacedName{
					Name: hasCGSnapshot.Name, Namespace: hasCGSnapshot.Namespace,
				}, hasCGSnapshot)
				if err != nil {
					return false
				}
				return gitops.ParentSnapshotsCreated(hasCGSnapshot) &&
					hasCGSnapshot.Status.ParentSnapshots != nil &&
					hasCGSnapshot.Status.ParentSnapshots[parentCompGroup.Name].Created
			}, time.Second*10).Should(BeTrue())
		})

		It("requeuees with error when the loader fails to get parent component groups", func() {
			adapter = NewAdapter(ctx, hasCGSnapshot, hasCompGroup, logger, loader.NewMockLoader(), k8sClient)
			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
				{
					ContextKey: loader.ComponentGroupsContextKey,
					Err:        fmt.Errorf("simulated loader error"),
				},
			})

			result, err := adapter.EnsureParentSnapshotsExist()
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("simulated loader error"))
			Expect(result.RequeueRequest).To(BeTrue())
			Expect(result.CancelRequest).To(BeFalse())
		})

		It("requeuees with error when PrepareParentSnapshot fails due to all-invalid GCL components", func() {
			allInvalidParentCG := &konfluxv1beta2.ComponentGroup{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "all-invalid-parent-cg-sample",
					Namespace: "default",
				},
				Spec: konfluxv1beta2.ComponentGroupSpec{
					Components: []konfluxv1beta2.ComponentReference{
						{
							Name:             "component-sample",
							ComponentVersion: konfluxv1beta2.ComponentVersionReference{Name: "v1"},
						},
					},
				},
			}
			Expect(k8sClient.Create(ctx, allInvalidParentCG)).Should(Succeed())
			DeferCleanup(func() {
				err := k8sClient.Delete(ctx, allInvalidParentCG)
				Expect(err == nil || errors.IsNotFound(err)).To(BeTrue())
			})
			allInvalidParentCG.Status = konfluxv1beta2.ComponentGroupStatus{
				GlobalCandidateList: []konfluxv1beta2.ComponentState{
					// empty LastPromotedImage → fails ValidateImageDigest → all invalid → MissingValidComponentError
					{Name: "component-sample", Version: "v1"},
				},
			}
			Expect(k8sClient.Status().Update(ctx, allInvalidParentCG)).Should(Succeed())

			adapter = NewAdapter(ctx, hasCGSnapshot, hasCompGroup, logger, loader.NewMockLoader(), k8sClient)
			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
				{
					ContextKey: loader.ComponentGroupsContextKey,
					Resource:   []konfluxv1beta2.ComponentGroup{*allInvalidParentCG},
				},
				{
					ContextKey: loader.NestedComponentGroupsContextKey,
					Resource:   []konfluxv1beta2.ComponentGroup{},
				},
			})

			result, err := adapter.EnsureParentSnapshotsExist()
			Expect(err).To(HaveOccurred())
			Expect(result.RequeueRequest).To(BeTrue())
			Expect(result.CancelRequest).To(BeFalse())
		})

		It("re-reads the latest snapshot and retries when the deferred status patch conflicts", func() {
			// Use a fake client (which implements WithWatch, unlike the envtest client) so the status
			// patch can be intercepted. It holds the child snapshot so getLatestSnapshot() can re-read it.
			scheme := runtime.NewScheme()
			Expect(applicationapiv1alpha1.AddToScheme(scheme)).To(Succeed())
			Expect(konfluxappapiv1alpha1.AddToScheme(scheme)).To(Succeed())
			stored := hasCGSnapshot.DeepCopy()
			baseClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(stored).
				WithStatusSubresource(&applicationapiv1alpha1.Snapshot{}).
				Build()

			// Induce a single conflict on the first status patch so the deferred RetryOnConflict loop
			// exercises getLatestSnapshot(), re-bases 'before', and retries the patch successfully.
			conflicts := 0
			conflictClient := interceptor.NewClient(baseClient, interceptor.Funcs{
				SubResourcePatch: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
					if subResourceName == "status" && conflicts == 0 {
						conflicts++
						return errors.NewConflict(
							schema.GroupResource{Group: "appstudio.redhat.com", Resource: "snapshots"},
							hasCGSnapshot.Name,
							fmt.Errorf("induced conflict"),
						)
					}
					return c.Status().Patch(ctx, obj, patch, opts...)
				},
			})

			adapter = NewAdapter(ctx, stored.DeepCopy(), hasCompGroup, logger, loader.NewMockLoader(), conflictClient)
			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
				{
					ContextKey: loader.ComponentGroupsContextKey,
					Resource:   []konfluxv1beta2.ComponentGroup{},
				},
			})

			result, err := adapter.EnsureParentSnapshotsExist()
			Expect(err).ToNot(HaveOccurred())
			Expect(result.CancelRequest).To(BeFalse())
			Expect(result.RequeueRequest).To(BeFalse())

			// The deferred patch should have hit exactly one conflict and then persisted the status.
			Eventually(func() bool {
				return conflicts == 1
			}, time.Second*10).Should(BeTrue())
			Eventually(func() bool {
				latest := &applicationapiv1alpha1.Snapshot{}
				err := baseClient.Get(ctx, types.NamespacedName{
					Name: hasCGSnapshot.Name, Namespace: hasCGSnapshot.Namespace,
				}, latest)
				return err == nil && gitops.ParentSnapshotsCreated(latest)
			}, time.Second*10).Should(BeTrue())
		})

		It("stops the retry loop when re-reading the latest snapshot fails after a conflict", func() {
			scheme := runtime.NewScheme()
			Expect(applicationapiv1alpha1.AddToScheme(scheme)).To(Succeed())
			Expect(konfluxappapiv1alpha1.AddToScheme(scheme)).To(Succeed())
			stored := hasCGSnapshot.DeepCopy()
			baseClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(stored).
				WithStatusSubresource(&applicationapiv1alpha1.Snapshot{}).
				Build()

			// Induce a conflict on the status patch and then fail the re-read, so getLatestSnapshot()
			// returns an error and the deferred RetryOnConflict loop exits via 'return fetchErr'.
			conflicts := 0
			conflictClient := interceptor.NewClient(baseClient, interceptor.Funcs{
				SubResourcePatch: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
					if subResourceName == "status" {
						conflicts++
						return errors.NewConflict(
							schema.GroupResource{Group: "appstudio.redhat.com", Resource: "snapshots"},
							hasCGSnapshot.Name,
							fmt.Errorf("induced conflict"),
						)
					}
					return c.Status().Patch(ctx, obj, patch, opts...)
				},
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*applicationapiv1alpha1.Snapshot); ok {
						return fmt.Errorf("induced re-read failure")
					}
					return c.Get(ctx, key, obj, opts...)
				},
			})

			adapter = NewAdapter(ctx, stored.DeepCopy(), hasCompGroup, logger, loader.NewMockLoader(), conflictClient)
			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
				{
					ContextKey: loader.ComponentGroupsContextKey,
					Resource:   []konfluxv1beta2.ComponentGroup{},
				},
			})

			// The deferred patch failure is only logged, so EnsureParentSnapshotsExist still succeeds.
			result, err := adapter.EnsureParentSnapshotsExist()
			Expect(err).ToNot(HaveOccurred())
			Expect(result.CancelRequest).To(BeFalse())
			Expect(result.RequeueRequest).To(BeFalse())

			// Exactly one patch attempt happened: the conflict triggered a re-read that failed, so
			// RetryOnConflict exited without retrying.
			Eventually(func() int {
				return conflicts
			}, time.Second*10).Should(Equal(1))
		})
	})
})

var _ = Describe("Dependent scenarios snapshot adapter scheduling", Ordered, func() {
	const (
		sampleRepoLink                     = "https://github.com/devfile-samples/devfile-sample-java-springboot-basic"
		sampleImage                        = "quay.io/redhat-appstudio/sample-image"
		samplePRGroup                      = "feature1"
		samplePLRStartTime           int64 = 1775992257000
		sampleEnsurePLRSourceRepoRef       = "a2ba645d50e471d5f084b"
	)
	var (
		sampleLogger         helpers.IntegrationLogger
		sampleAdapter        *Adapter
		sampleComponent      *applicationapiv1alpha1.Component
		sampleComponentGroup *konfluxv1beta2.ComponentGroup
		sampleSnapshot       *applicationapiv1alpha1.Snapshot
		scenarioRoot         *v1beta2.IntegrationTestScenario
		scenarioDependent    *v1beta2.IntegrationTestScenario
	)

	createSampleScenario := func(name string) *v1beta2.IntegrationTestScenario {
		scenario := &v1beta2.IntegrationTestScenario{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: "default",
				Labels: map[string]string{
					"test.appstudio.openshift.io/optional": "false",
				},
			},
			Spec: v1beta2.IntegrationTestScenarioSpec{
				ComponentGroup: sampleComponentGroup.Name,
				ResolverRef: v1beta2.ResolverRef{
					Resolver: "git",
					Params: []v1beta2.ResolverParameter{
						{Name: "url", Value: "https://github.com/redhat-appstudio/integration-examples.git"},
						{Name: "revision", Value: sampleEnsurePLRSourceRepoRef},
						{Name: "pathInRepo", Value: "pipelineruns/integration_pipelinerun_pass.yaml"},
					},
				},
			},
		}
		Expect(k8sClient.Create(ctx, scenario)).To(Succeed())
		helpers.SetScenarioIntegrationStatusAsValid(scenario, "valid")
		return scenario
	}

	newSampleAdapter := func(snapshot *applicationapiv1alpha1.Snapshot, buf *bytes.Buffer) *Adapter {
		log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(buf)}
		Expect(k8sClient.Get(ctx, types.NamespacedName{
			Name:      sampleComponentGroup.Name,
			Namespace: sampleComponentGroup.Namespace,
		}, sampleComponentGroup)).To(Succeed())
		sampleAdapter = NewAdapter(ctx, snapshot, sampleComponentGroup, log, loader.NewMockLoader(), k8sClient)
		sampleAdapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
			{
				ContextKey: loader.ComponentGroupContextKey,
				Resource:   sampleComponentGroup,
			},
			{
				ContextKey: loader.ComponentContextKey,
				Resource:   sampleComponent,
			},
			{
				ContextKey: loader.SnapshotContextKey,
				Resource:   snapshot,
			},
			{
				ContextKey: loader.SnapshotComponentsContextKey,
				Resource:   []applicationapiv1alpha1.Component{*sampleComponent},
			},
		})
		return sampleAdapter
	}

	refreshSampleSnapshot := func() {
		Expect(k8sClient.Get(ctx, types.NamespacedName{
			Name:      sampleSnapshot.Name,
			Namespace: sampleSnapshot.Namespace,
		}, sampleSnapshot)).To(Succeed())
	}

	countSampleIntegrationPLRs := func(snapshot *applicationapiv1alpha1.Snapshot) int {
		plrLoader := loader.NewLoader()
		pipelineRuns, err := plrLoader.GetAllIntegrationPipelineRunsForSnapshot(ctx, k8sClient, snapshot)
		Expect(err).NotTo(HaveOccurred())
		return len(pipelineRuns)
	}

	persistSampleRerunLabel := func(value string) {
		refreshSampleSnapshot()
		patch := client.MergeFrom(sampleSnapshot.DeepCopy())
		if sampleSnapshot.Labels == nil {
			sampleSnapshot.Labels = map[string]string{}
		}
		sampleSnapshot.Labels[gitops.SnapshotIntegrationTestRun] = value
		Expect(k8sClient.Patch(ctx, sampleSnapshot, patch)).To(Succeed())
	}

	withSampleScenarios := func(adapter *Adapter, scenarios []v1beta2.IntegrationTestScenario) {
		adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
			{ContextKey: loader.ComponentGroupContextKey, Resource: sampleComponentGroup},
			{ContextKey: loader.ComponentContextKey, Resource: sampleComponent},
			{ContextKey: loader.SnapshotContextKey, Resource: sampleSnapshot},
			{ContextKey: loader.SnapshotComponentsContextKey, Resource: []applicationapiv1alpha1.Component{*sampleComponent}},
			{ContextKey: loader.AllIntegrationTestScenariosForSnapshotContextKey, Resource: scenarios},
		})
	}

	initTestStatuses := func(
		scenarios []v1beta2.IntegrationTestScenario,
		testGraph map[string][]konfluxv1beta2.TestGraphNode,
	) *intgteststat.SnapshotIntegrationTestStatuses {
		statuses, err := intgteststat.NewSnapshotIntegrationTestStatuses("")
		Expect(err).NotTo(HaveOccurred())
		runAfterMap := map[string][]string{}
		if testGraph != nil {
			scenarioPtrs := make([]v1beta2.IntegrationTestScenario, len(scenarios))
			copy(scenarioPtrs, scenarios)
			runAfterMap = dag.GetRunAfterMapForTestGraphNodes(testGraph, &scenarioPtrs)
		}
		scenarioPtrs := make([]v1beta2.IntegrationTestScenario, len(scenarios))
		copy(scenarioPtrs, scenarios)
		statuses.InitStatuses(&scenarioPtrs, runAfterMap)
		return statuses
	}

	BeforeAll(func() {
		sampleLogger = helpers.IntegrationLogger{Logger: buflogr.New()}

		sampleComponent = &applicationapiv1alpha1.Component{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "sample-component",
				Namespace: "default",
			},
			Spec: applicationapiv1alpha1.ComponentSpec{
				ComponentName: "sample-component",
				Application:   "application-sample",
				Source: applicationapiv1alpha1.ComponentSource{
					ComponentSourceUnion: applicationapiv1alpha1.ComponentSourceUnion{
						GitSource: &applicationapiv1alpha1.GitSource{
							URL:      sampleRepoLink,
							Revision: "revision",
						},
					},
				},
			},
		}
		Expect(k8sClient.Create(ctx, sampleComponent)).To(Succeed())

		sampleComponentGroup = &konfluxv1beta2.ComponentGroup{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "sample-component-group",
				Namespace: "default",
			},
			Spec: konfluxv1beta2.ComponentGroupSpec{
				Components: []konfluxv1beta2.ComponentReference{
					{
						Name: "sample-component",
						ComponentVersion: konfluxv1beta2.ComponentVersionReference{
							Name:     "v1",
							Revision: "main",
						},
					},
				},
			},
		}
		Expect(k8sClient.Create(ctx, sampleComponentGroup)).To(Succeed())

		sampleSnapshot = &applicationapiv1alpha1.Snapshot{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "sample-snapshot",
				Namespace: "default",
				Labels: map[string]string{
					gitops.SnapshotTypeLabel:            gitops.SnapshotComponentType,
					gitops.SnapshotComponentLabel:       "sample-component",
					gitops.PipelineAsCodeEventTypeLabel: "push",
				},
			},
			Spec: applicationapiv1alpha1.SnapshotSpec{
				ComponentGroup: sampleComponentGroup.Name,
				Components: []applicationapiv1alpha1.SnapshotComponent{
					{
						Name:           "sample-component",
						ContainerImage: sampleImage,
					},
				},
			},
		}
		Expect(k8sClient.Create(ctx, sampleSnapshot)).To(Succeed())

		scenarioRoot = createSampleScenario("sample-scenario-root")
		scenarioDependent = createSampleScenario("sample-scenario-dependent")
	})

	AfterAll(func() {
		for _, obj := range []client.Object{
			sampleSnapshot, scenarioRoot, scenarioDependent, sampleComponentGroup, sampleComponent,
		} {
			_ = k8sClient.Delete(ctx, obj)
		}
		plrLoader := loader.NewLoader()
		pipelineRuns, err := plrLoader.GetAllIntegrationPipelineRunsForSnapshot(ctx, k8sClient, sampleSnapshot)
		if err == nil {
			for _, pipelineRun := range pipelineRuns {
				_ = k8sClient.Delete(ctx, &pipelineRun)
			}
		}
	})

	BeforeEach(func() {
		refreshSampleSnapshot()
		if _, ok := sampleSnapshot.Labels[gitops.SnapshotIntegrationTestRun]; ok {
			patch := client.MergeFrom(sampleSnapshot.DeepCopy())
			delete(sampleSnapshot.Labels, gitops.SnapshotIntegrationTestRun)
			Expect(k8sClient.Patch(ctx, sampleSnapshot, patch)).To(Succeed())
		}
		plrLoader := loader.NewLoader()
		pipelineRuns, err := plrLoader.GetAllIntegrationPipelineRunsForSnapshot(ctx, k8sClient, sampleSnapshot)
		Expect(err).NotTo(HaveOccurred())
		for i := range pipelineRuns {
			plr := &pipelineRuns[i]
			if len(plr.Finalizers) > 0 {
				plr.Finalizers = nil
				Expect(k8sClient.Update(ctx, plr)).To(Succeed())
			}
			Expect(k8sClient.Delete(ctx, plr)).To(Succeed())
		}
		Eventually(func(g Gomega) {
			remaining, err := plrLoader.GetAllIntegrationPipelineRunsForSnapshot(ctx, k8sClient, sampleSnapshot)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(remaining).To(BeEmpty())
		}, time.Second*10).Should(Succeed())
		if sampleSnapshot.GetAnnotations() != nil {
			patch := client.MergeFrom(sampleSnapshot.DeepCopy())
			delete(sampleSnapshot.Annotations, gitops.SnapshotTestsStatusAnnotation)
			Expect(k8sClient.Patch(ctx, sampleSnapshot, patch)).To(Succeed())
			Eventually(func(g Gomega) {
				refreshSampleSnapshot()
				_, hasStatus := sampleSnapshot.GetAnnotations()[gitops.SnapshotTestsStatusAnnotation]
				g.Expect(hasStatus).To(BeFalse())
			}, time.Second*10).Should(Succeed())
		}
	})

	Describe("scheduling helper methods", func() {
		var (
			helperAdapter *Adapter
			testGraph     map[string][]konfluxv1beta2.TestGraphNode
		)

		BeforeEach(func() {
			testGraph = map[string][]konfluxv1beta2.TestGraphNode{
				"scenario-b": {
					{Name: "scenario-a", FailFast: false},
				},
				"scenario-c": {
					{Name: "scenario-a", FailFast: true},
				},
			}
			helperAdapter = NewAdapter(ctx, sampleSnapshot, &konfluxv1beta2.ComponentGroup{
				ObjectMeta: metav1.ObjectMeta{Name: "helpers-cg", Namespace: "default"},
				Spec: konfluxv1beta2.ComponentGroupSpec{
					TestGraph: testGraph,
				},
			}, sampleLogger, loader.NewMockLoader(), k8sClient)
		})

		Describe("isScenarioPendingWithoutPLR", func() {
			It("returns true when the scenario is unknown", func() {
				statuses, _ := intgteststat.NewSnapshotIntegrationTestStatuses("")
				Expect(helperAdapter.isScenarioPendingWithoutPLR("missing", statuses)).To(BeTrue())
			})

			It("returns true for pending scenarios without a pipelineRun name", func() {
				statuses := initTestStatuses(
					[]v1beta2.IntegrationTestScenario{{ObjectMeta: metav1.ObjectMeta{Name: "scenario-a"}}},
					nil,
				)
				Expect(helperAdapter.isScenarioPendingWithoutPLR("scenario-a", statuses)).To(BeTrue())
			})

			It("returns false when a pipelineRun name is already registered", func() {
				statuses := initTestStatuses(
					[]v1beta2.IntegrationTestScenario{{ObjectMeta: metav1.ObjectMeta{Name: "scenario-a"}}},
					nil,
				)
				Expect(statuses.UpdateTestPipelineRunName("scenario-a", "existing-plr")).To(Succeed())
				Expect(helperAdapter.isScenarioPendingWithoutPLR("scenario-a", statuses)).To(BeFalse())
			})
		})

		Describe("areRunAfterRequirementsSatisfiedForScenario", func() {
			It("treats empty runAfter as satisfied for known scenarios", func() {
				statuses := initTestStatuses(
					[]v1beta2.IntegrationTestScenario{{ObjectMeta: metav1.ObjectMeta{Name: "scenario-a"}}},
					nil,
				)
				Expect(helperAdapter.areRunAfterRequirementsSatisfiedForScenario("scenario-a", statuses)).To(BeTrue())
			})

			It("returns false when a parent is still running", func() {
				statuses := initTestStatuses(
					[]v1beta2.IntegrationTestScenario{
						{ObjectMeta: metav1.ObjectMeta{Name: "scenario-a"}},
						{ObjectMeta: metav1.ObjectMeta{Name: "scenario-b"}},
					},
					testGraph,
				)
				Expect(helperAdapter.areRunAfterRequirementsSatisfiedForScenario("scenario-b", statuses)).To(BeFalse())
			})

			It("returns true when a non-fail-fast parent has failed", func() {
				statuses := initTestStatuses(
					[]v1beta2.IntegrationTestScenario{
						{ObjectMeta: metav1.ObjectMeta{Name: "scenario-a"}},
						{ObjectMeta: metav1.ObjectMeta{Name: "scenario-b"}},
					},
					testGraph,
				)
				statuses.UpdateTestStatusIfChanged("scenario-a", intgteststat.IntegrationTestStatusTestFail, "failed")
				Expect(helperAdapter.areRunAfterRequirementsSatisfiedForScenario("scenario-b", statuses)).To(BeTrue())
			})

			It("returns false when a fail-fast parent has failed", func() {
				statuses := initTestStatuses(
					[]v1beta2.IntegrationTestScenario{
						{ObjectMeta: metav1.ObjectMeta{Name: "scenario-a"}},
						{ObjectMeta: metav1.ObjectMeta{Name: "scenario-c"}},
					},
					testGraph,
				)
				statuses.UpdateTestStatusIfChanged("scenario-a", intgteststat.IntegrationTestStatusTestFail, "failed")
				Expect(helperAdapter.areRunAfterRequirementsSatisfiedForScenario("scenario-c", statuses)).To(BeFalse())
			})
		})

		Describe("findScenariosReadyToRunWithoutPLR", func() {
			It("returns only root scenarios while parents are still pending", func() {
				scenarios := []v1beta2.IntegrationTestScenario{
					{ObjectMeta: metav1.ObjectMeta{Name: scenarioRoot.Name}},
					{ObjectMeta: metav1.ObjectMeta{Name: scenarioDependent.Name}},
				}
				statuses := initTestStatuses(scenarios, map[string][]konfluxv1beta2.TestGraphNode{
					scenarioDependent.Name: {{Name: scenarioRoot.Name, FailFast: false}},
				})
				adapterWithGraph := NewAdapter(ctx, sampleSnapshot, &konfluxv1beta2.ComponentGroup{
					Spec: konfluxv1beta2.ComponentGroupSpec{TestGraph: map[string][]konfluxv1beta2.TestGraphNode{
						scenarioDependent.Name: {{Name: scenarioRoot.Name, FailFast: false}},
					}},
				}, sampleLogger, loader.NewMockLoader(), k8sClient)

				ready := adapterWithGraph.findScenariosReadyToRunWithoutPLR(&scenarios, statuses)
				Expect(ready).To(HaveLen(1))
				Expect(ready[0].Name).To(Equal(scenarioRoot.Name))
			})

			It("returns dependents once every parent has passed", func() {
				scenarios := []v1beta2.IntegrationTestScenario{
					{ObjectMeta: metav1.ObjectMeta{Name: scenarioRoot.Name}},
					{ObjectMeta: metav1.ObjectMeta{Name: scenarioDependent.Name}},
				}
				statuses := initTestStatuses(scenarios, map[string][]konfluxv1beta2.TestGraphNode{
					scenarioDependent.Name: {{Name: scenarioRoot.Name, FailFast: false}},
				})
				statuses.UpdateTestStatusIfChanged(
					scenarioRoot.Name, intgteststat.IntegrationTestStatusTestPassed, "passed",
				)
				Expect(statuses.UpdateTestPipelineRunName(scenarioRoot.Name, "sample-root-plr")).To(Succeed())

				adapterWithGraph := NewAdapter(ctx, sampleSnapshot, &konfluxv1beta2.ComponentGroup{
					Spec: konfluxv1beta2.ComponentGroupSpec{TestGraph: map[string][]konfluxv1beta2.TestGraphNode{
						scenarioDependent.Name: {{Name: scenarioRoot.Name, FailFast: false}},
					}},
				}, sampleLogger, loader.NewMockLoader(), k8sClient)

				ready := adapterWithGraph.findScenariosReadyToRunWithoutPLR(&scenarios, statuses)
				Expect(ready).To(HaveLen(1))
				Expect(ready[0].Name).To(Equal(scenarioDependent.Name))
			})
		})

		Describe("cascadeFailFastFromFailedScenarios", func() {
			It("marks fail-fast dependents as failed without starting them", func() {
				statuses := initTestStatuses(
					[]v1beta2.IntegrationTestScenario{
						{ObjectMeta: metav1.ObjectMeta{Name: scenarioRoot.Name}},
						{ObjectMeta: metav1.ObjectMeta{Name: scenarioDependent.Name}},
					},
					map[string][]konfluxv1beta2.TestGraphNode{
						scenarioDependent.Name: {{Name: scenarioRoot.Name, FailFast: true}},
					},
				)
				statuses.UpdateTestStatusIfChanged(
					scenarioRoot.Name, intgteststat.IntegrationTestStatusTestFail, "failed",
				)
				adapterWithGraph := NewAdapter(ctx, sampleSnapshot, &konfluxv1beta2.ComponentGroup{
					Spec: konfluxv1beta2.ComponentGroupSpec{TestGraph: map[string][]konfluxv1beta2.TestGraphNode{
						scenarioDependent.Name: {{Name: scenarioRoot.Name, FailFast: true}},
					}},
				}, sampleLogger, loader.NewMockLoader(), k8sClient)

				adapterWithGraph.cascadeFailFastFromFailedScenarios(statuses)

				dependentDetail, ok := statuses.GetScenarioStatus(scenarioDependent.Name)
				Expect(ok).To(BeTrue())
				Expect(dependentDetail.Status).To(Equal(intgteststat.IntegrationTestStatusTestFail))
				Expect(dependentDetail.Details).To(Equal(
					fmt.Sprintf("Cancelled on account of required %s failing", scenarioRoot.Name),
				))
			})
		})
	})

	Describe("isSnapshotSupersededInPRGroup", func() {
		It("returns false for push snapshots", func() {
			adapter := newSampleAdapter(sampleSnapshot, &bytes.Buffer{})
			superseded, err := adapter.isSnapshotSupersededInPRGroup()
			Expect(err).NotTo(HaveOccurred())
			Expect(superseded).To(BeFalse())
		})

		It("returns true when the adapter snapshot is not the newest in the PR group", func() {
			oldPRSnapshot := &applicationapiv1alpha1.Snapshot{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "sample-old-pr-snapshot",
					Namespace: "default",
					Labels: map[string]string{
						gitops.SnapshotTypeLabel:                   gitops.SnapshotComponentType,
						gitops.SnapshotComponentLabel:              "sample-component",
						gitops.PipelineAsCodeEventTypeLabel:        gitops.PipelineAsCodePullRequestType,
						gitops.PipelineAsCodePullRequestAnnotation: "99",
					},
					Annotations: map[string]string{
						gitops.BuildPipelineRunStartTime: strconv.FormatInt(samplePLRStartTime, 10),
					},
				},
			}
			newPRSnapshot := applicationapiv1alpha1.Snapshot{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "sample-new-pr-snapshot",
					Namespace: "default",
					Labels: map[string]string{
						gitops.SnapshotTypeLabel:                   gitops.SnapshotComponentType,
						gitops.SnapshotComponentLabel:              "sample-component",
						gitops.PipelineAsCodeEventTypeLabel:        gitops.PipelineAsCodePullRequestType,
						gitops.PipelineAsCodePullRequestAnnotation: "99",
					},
					Annotations: map[string]string{
						gitops.BuildPipelineRunStartTime: strconv.FormatInt(samplePLRStartTime+100000, 10),
					},
				},
			}

			adapter := NewAdapter(ctx, oldPRSnapshot, sampleComponentGroup, sampleLogger, loader.NewMockLoader(), k8sClient)
			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{{
				ContextKey: loader.AllSnapshotsForGivenPRContextKey,
				Resource:   []applicationapiv1alpha1.Snapshot{newPRSnapshot, *oldPRSnapshot},
			}})

			superseded, err := adapter.isSnapshotSupersededInPRGroup()
			Expect(err).NotTo(HaveOccurred())
			Expect(superseded).To(BeTrue())
		})
	})

	Describe("filterPipelineRunsForComponentGroup", func() {
		newBuildPipelineRun := func(name, component, version string) tektonv1.PipelineRun {
			labels := map[string]string{}
			if component != "" {
				labels[keys.BuildComponent().New] = component
			}
			if version != "" {
				labels[tektonconsts.PipelineRunComponentVersionLabel] = version
			}
			return tektonv1.PipelineRun{
				ObjectMeta: metav1.ObjectMeta{
					Name:      name,
					Namespace: "default",
					Labels:    labels,
				},
			}
		}

		componentGroup := &konfluxv1beta2.ComponentGroup{
			Spec: konfluxv1beta2.ComponentGroupSpec{
				Components: []konfluxv1beta2.ComponentReference{
					{
						Name:             "sample-component",
						ComponentVersion: konfluxv1beta2.ComponentVersionReference{Name: "v1"},
					},
				},
			},
		}

		It("keeps PipelineRuns whose component version matches the ComponentGroup", func() {
			pipelineRuns := []tektonv1.PipelineRun{
				newBuildPipelineRun("matching-version", "sample-component", "v1"),
			}
			adapter := &Adapter{}
			filtered := adapter.filterPipelineRunsForComponentGroup(&pipelineRuns, componentGroup)
			Expect(*filtered).To(HaveLen(1))
			Expect((*filtered)[0].Name).To(Equal("matching-version"))
		})

		It("keeps PipelineRuns whose component belongs to the ComponentGroup even when the version differs", func() {
			pipelineRuns := []tektonv1.PipelineRun{
				newBuildPipelineRun("mismatched-version", "sample-component", "v2"),
			}
			adapter := &Adapter{}
			filtered := adapter.filterPipelineRunsForComponentGroup(&pipelineRuns, componentGroup)
			Expect(*filtered).To(HaveLen(1))
			Expect((*filtered)[0].Name).To(Equal("mismatched-version"))
		})

		It("drops PipelineRuns whose component is not in the ComponentGroup", func() {
			pipelineRuns := []tektonv1.PipelineRun{
				newBuildPipelineRun("other-component", "other-component", "v1"),
			}
			adapter := &Adapter{}
			filtered := adapter.filterPipelineRunsForComponentGroup(&pipelineRuns, componentGroup)
			Expect(*filtered).To(BeEmpty())
		})

		It("drops PipelineRuns without a build component label", func() {
			pipelineRuns := []tektonv1.PipelineRun{
				newBuildPipelineRun("no-component-label", "", "v1"),
			}
			adapter := &Adapter{}
			filtered := adapter.filterPipelineRunsForComponentGroup(&pipelineRuns, componentGroup)
			Expect(*filtered).To(BeEmpty())
		})

		It("returns an empty slice when there are no PipelineRuns to filter", func() {
			pipelineRuns := []tektonv1.PipelineRun{}
			adapter := &Adapter{}
			filtered := adapter.filterPipelineRunsForComponentGroup(&pipelineRuns, componentGroup)
			Expect(*filtered).To(BeEmpty())
		})
	})

	Describe("ensureMissingIntegrationPipelineRunsExist", func() {
		It("returns no error when integration test scenarios is nil", func() {
			adapter := newSampleAdapter(sampleSnapshot, &bytes.Buffer{})
			Expect(adapter.createEligibleIntegrationPipelineRuns(nil)).NotTo(HaveOccurred())
		})

		It("returns no error when integration test scenarios is empty", func() {
			adapter := newSampleAdapter(sampleSnapshot, &bytes.Buffer{})
			scenarios := []v1beta2.IntegrationTestScenario{}
			Expect(adapter.createEligibleIntegrationPipelineRuns(&scenarios)).NotTo(HaveOccurred())
		})

		When("no testGraph is defined", func() {
			It("creates a pipelineRun for a pending scenario", func() {
				var buf bytes.Buffer
				adapter := newSampleAdapter(sampleSnapshot, &buf)
				scenarios := []v1beta2.IntegrationTestScenario{*scenarioRoot}

				Expect(adapter.createEligibleIntegrationPipelineRuns(&scenarios)).NotTo(HaveOccurred())
				Expect(buf.String()).To(ContainSubstring("Creating new pipelinerun for integrationTestscenario"))

				Eventually(func(g Gomega) {
					refreshSampleSnapshot()
					statuses, err := gitops.NewSnapshotIntegrationTestStatusesFromSnapshot(sampleSnapshot)
					g.Expect(err).NotTo(HaveOccurred())
					detail, ok := statuses.GetScenarioStatus(scenarioRoot.Name)
					g.Expect(ok).To(BeTrue())
					g.Expect(detail.Status).To(Equal(intgteststat.IntegrationTestStatusInProgress))
					g.Expect(detail.TestPipelineRunName).NotTo(BeEmpty())
				}).Should(Succeed())
			})

			It("retries PipelineRun creation after a transient API error", func() {
				adapter := newSampleAdapter(sampleSnapshot, &bytes.Buffer{})
				failingClient := &failPipelineRunCreateClient{
					Client: k8sClient,
					err:    statusReasonError(metav1.StatusReasonServiceUnavailable),
					failAt: 1,
				}
				adapter.client = failingClient
				scenarios := []v1beta2.IntegrationTestScenario{*scenarioRoot}

				Expect(adapter.createEligibleIntegrationPipelineRuns(&scenarios)).To(HaveOccurred())
				Expect(failingClient.attempts).To(Equal(1))
				Eventually(func(g Gomega) {
					refreshSampleSnapshot()
					statuses, err := gitops.NewSnapshotIntegrationTestStatusesFromSnapshot(sampleSnapshot)
					g.Expect(err).NotTo(HaveOccurred())
					detail, ok := statuses.GetScenarioStatus(scenarioRoot.Name)
					g.Expect(ok).To(BeTrue())
					g.Expect(detail.Status).To(Equal(intgteststat.IntegrationTestStatusPending))
					g.Expect(countSampleIntegrationPLRs(sampleSnapshot)).To(Equal(0))
				}, time.Second*10).Should(Succeed())

				Expect(adapter.createEligibleIntegrationPipelineRuns(&scenarios)).NotTo(HaveOccurred())
				Expect(failingClient.attempts).To(Equal(2))
				Eventually(func(g Gomega) {
					refreshSampleSnapshot()
					statuses, err := gitops.NewSnapshotIntegrationTestStatusesFromSnapshot(sampleSnapshot)
					g.Expect(err).NotTo(HaveOccurred())
					detail, ok := statuses.GetScenarioStatus(scenarioRoot.Name)
					g.Expect(ok).To(BeTrue())
					g.Expect(detail.Status).To(Equal(intgteststat.IntegrationTestStatusInProgress))
					g.Expect(countSampleIntegrationPLRs(sampleSnapshot)).To(Equal(1))
				}, time.Second*10).Should(Succeed())
			})

			It("marks a non-retryable PipelineRun creation error TestInvalid", func() {
				adapter := newSampleAdapter(sampleSnapshot, &bytes.Buffer{})
				failingClient := &failPipelineRunCreateClient{
					Client: k8sClient,
					err:    fmt.Errorf("resolution for pipeline failed"),
					failAt: 1,
				}
				adapter.client = failingClient
				scenarios := []v1beta2.IntegrationTestScenario{*scenarioRoot}

				Expect(adapter.createEligibleIntegrationPipelineRuns(&scenarios)).NotTo(HaveOccurred())
				Expect(failingClient.attempts).To(Equal(1))
				Eventually(func(g Gomega) {
					refreshSampleSnapshot()
					statuses, err := gitops.NewSnapshotIntegrationTestStatusesFromSnapshot(sampleSnapshot)
					g.Expect(err).NotTo(HaveOccurred())
					detail, ok := statuses.GetScenarioStatus(scenarioRoot.Name)
					g.Expect(ok).To(BeTrue())
					g.Expect(detail.Status).To(Equal(intgteststat.IntegrationTestStatusTestInvalid))
					g.Expect(countSampleIntegrationPLRs(sampleSnapshot)).To(Equal(0))
				}, time.Second*10).Should(Succeed())

				Expect(adapter.createEligibleIntegrationPipelineRuns(&scenarios)).NotTo(HaveOccurred())
				Expect(failingClient.attempts).To(Equal(1))
			})

			It("retries a rerun after a transient PipelineRun creation error", func() {
				scenarios := []v1beta2.IntegrationTestScenario{*scenarioRoot}
				statuses := initTestStatuses(scenarios, nil)
				statuses.UpdateTestStatusIfChanged(scenarioRoot.Name, intgteststat.IntegrationTestStatusTestPassed, "passed")
				Expect(gitops.WriteIntegrationTestStatusesIntoSnapshot(ctx, sampleSnapshot, statuses, k8sClient)).To(Succeed())
				persistSampleRerunLabel(scenarioRoot.Name)

				adapter := newSampleAdapter(sampleSnapshot, &bytes.Buffer{})
				failingClient := &failPipelineRunCreateClient{
					Client: k8sClient,
					err:    statusReasonError(metav1.StatusReasonServerTimeout),
					failAt: 1,
				}
				adapter.client = failingClient

				result, err := adapter.EnsureRerunPipelineRunsExist()
				Expect(result.RequeueRequest).To(BeTrue())
				Expect(err).To(HaveOccurred())
				Expect(failingClient.attempts).To(Equal(1))
				Eventually(func(g Gomega) {
					refreshSampleSnapshot()
					_, hasRerunLabel := gitops.GetIntegrationTestRunLabelValue(sampleSnapshot)
					g.Expect(hasRerunLabel).To(BeTrue())
					statuses, err = gitops.NewSnapshotIntegrationTestStatusesFromSnapshot(sampleSnapshot)
					g.Expect(err).NotTo(HaveOccurred())
					detail, ok := statuses.GetScenarioStatus(scenarioRoot.Name)
					g.Expect(ok).To(BeTrue())
					g.Expect(detail.Status).To(Equal(intgteststat.IntegrationTestStatusTestPassed))
				}, time.Second*10).Should(Succeed())

				result, err = adapter.EnsureRerunPipelineRunsExist()
				Expect(result.RequeueRequest).To(BeFalse())
				Expect(err).NotTo(HaveOccurred())
				Expect(failingClient.attempts).To(Equal(2))
				Eventually(func(g Gomega) {
					refreshSampleSnapshot()
					_, hasRerunLabel := gitops.GetIntegrationTestRunLabelValue(sampleSnapshot)
					g.Expect(hasRerunLabel).To(BeFalse())
					statuses, err = gitops.NewSnapshotIntegrationTestStatusesFromSnapshot(sampleSnapshot)
					g.Expect(err).NotTo(HaveOccurred())
					detail, ok := statuses.GetScenarioStatus(scenarioRoot.Name)
					g.Expect(ok).To(BeTrue())
					g.Expect(detail.Status).To(Equal(intgteststat.IntegrationTestStatusInProgress))
					g.Expect(detail.TestPipelineRunName).NotTo(BeEmpty())
				}, time.Second*10).Should(Succeed())
			})

			It("does not duplicate earlier reruns after a later transient creation error", func() {
				scenarios := []v1beta2.IntegrationTestScenario{*scenarioRoot, *scenarioDependent}
				statuses := initTestStatuses(scenarios, nil)
				for _, scenario := range scenarios {
					statuses.UpdateTestStatusIfChanged(scenario.Name, intgteststat.IntegrationTestStatusTestPassed, "passed")
				}
				Expect(gitops.WriteIntegrationTestStatusesIntoSnapshot(ctx, sampleSnapshot, statuses, k8sClient)).To(Succeed())
				persistSampleRerunLabel("all")

				adapter := newSampleAdapter(sampleSnapshot, &bytes.Buffer{})
				withSampleScenarios(adapter, scenarios)
				failingClient := &failPipelineRunCreateClient{
					Client: k8sClient,
					err:    statusReasonError(metav1.StatusReasonTooManyRequests),
					failAt: 2,
				}
				adapter.client = failingClient

				result, err := adapter.EnsureRerunPipelineRunsExist()
				Expect(result.RequeueRequest).To(BeTrue())
				Expect(err).To(HaveOccurred())
				Expect(failingClient.attempts).To(Equal(2))
				Expect(countSampleIntegrationPLRs(sampleSnapshot)).To(Equal(1))

				var rootPipelineRunName string
				Eventually(func(g Gomega) {
					refreshSampleSnapshot()
					statuses, err = gitops.NewSnapshotIntegrationTestStatusesFromSnapshot(sampleSnapshot)
					g.Expect(err).NotTo(HaveOccurred())
					rootStatus, ok := statuses.GetScenarioStatus(scenarioRoot.Name)
					g.Expect(ok).To(BeTrue())
					g.Expect(rootStatus.TestPipelineRunName).NotTo(BeEmpty())
					g.Expect(rootStatus.Status).To(Equal(intgteststat.IntegrationTestStatusInProgress))
					rootPipelineRunName = rootStatus.TestPipelineRunName
					dependentStatus, ok := statuses.GetScenarioStatus(scenarioDependent.Name)
					g.Expect(ok).To(BeTrue())
					g.Expect(dependentStatus.Status).To(Equal(intgteststat.IntegrationTestStatusTestPassed))
					_, hasRerunLabel := gitops.GetIntegrationTestRunLabelValue(sampleSnapshot)
					g.Expect(hasRerunLabel).To(BeTrue())
				}, time.Second*10).Should(Succeed())

				result, err = adapter.EnsureRerunPipelineRunsExist()
				Expect(result.RequeueRequest).To(BeFalse())
				Expect(err).NotTo(HaveOccurred())
				Expect(failingClient.attempts).To(Equal(3))
				Expect(countSampleIntegrationPLRs(sampleSnapshot)).To(Equal(2))
				Eventually(func(g Gomega) {
					refreshSampleSnapshot()
					_, hasRerunLabel := gitops.GetIntegrationTestRunLabelValue(sampleSnapshot)
					g.Expect(hasRerunLabel).To(BeFalse())
					statuses, err = gitops.NewSnapshotIntegrationTestStatusesFromSnapshot(sampleSnapshot)
					g.Expect(err).NotTo(HaveOccurred())
					rootStatus, ok := statuses.GetScenarioStatus(scenarioRoot.Name)
					g.Expect(ok).To(BeTrue())
					g.Expect(rootStatus.TestPipelineRunName).To(Equal(rootPipelineRunName))
					dependentStatus, ok := statuses.GetScenarioStatus(scenarioDependent.Name)
					g.Expect(ok).To(BeTrue())
					g.Expect(dependentStatus.Status).To(Equal(intgteststat.IntegrationTestStatusInProgress))
					g.Expect(dependentStatus.TestPipelineRunName).NotTo(BeEmpty())
				}, time.Second*10).Should(Succeed())
			})

			It("marks a non-retryable rerun failure terminal without retrying it", func() {
				scenarios := []v1beta2.IntegrationTestScenario{*scenarioRoot, *scenarioDependent}
				statuses := initTestStatuses(scenarios, nil)
				for _, scenario := range scenarios {
					statuses.UpdateTestStatusIfChanged(scenario.Name, intgteststat.IntegrationTestStatusTestPassed, "passed")
				}
				Expect(gitops.WriteIntegrationTestStatusesIntoSnapshot(ctx, sampleSnapshot, statuses, k8sClient)).To(Succeed())
				persistSampleRerunLabel("all")

				adapter := newSampleAdapter(sampleSnapshot, &bytes.Buffer{})
				withSampleScenarios(adapter, scenarios)
				failingClient := &failPipelineRunCreateClient{
					Client: k8sClient,
					err:    fmt.Errorf("admission webhook \"validation.webhook.pipeline.tekton.dev\" denied the request: validation failed"),
					failAt: 2,
				}
				adapter.client = failingClient

				result, err := adapter.EnsureRerunPipelineRunsExist()
				Expect(result.RequeueRequest).To(BeFalse())
				Expect(result.CancelRequest).To(BeFalse())
				Expect(err).NotTo(HaveOccurred())
				Expect(failingClient.attempts).To(Equal(2))
				Expect(countSampleIntegrationPLRs(sampleSnapshot)).To(Equal(1))

				Eventually(func(g Gomega) {
					refreshSampleSnapshot()
					statuses, err = gitops.NewSnapshotIntegrationTestStatusesFromSnapshot(sampleSnapshot)
					g.Expect(err).NotTo(HaveOccurred())
					rootStatus, ok := statuses.GetScenarioStatus(scenarioRoot.Name)
					g.Expect(ok).To(BeTrue())
					g.Expect(rootStatus.Status).To(Equal(intgteststat.IntegrationTestStatusInProgress))
					dependentStatus, ok := statuses.GetScenarioStatus(scenarioDependent.Name)
					g.Expect(ok).To(BeTrue())
					g.Expect(dependentStatus.Status).To(Equal(intgteststat.IntegrationTestStatusTestInvalid))
					_, hasRerunLabel := gitops.GetIntegrationTestRunLabelValue(sampleSnapshot)
					g.Expect(hasRerunLabel).To(BeFalse())
				}, time.Second*10).Should(Succeed())

				result, err = adapter.EnsureRerunPipelineRunsExist()
				Expect(result.RequeueRequest).To(BeFalse())
				Expect(err).NotTo(HaveOccurred())
				Expect(failingClient.attempts).To(Equal(2))
				Expect(countSampleIntegrationPLRs(sampleSnapshot)).To(Equal(1))
			})

			Context("When an orphaned PipelineRun exists without annotation", func() {
				var (
					buf           bytes.Buffer
					scenarios     []v1beta2.IntegrationTestScenario
					newestPLR     *tektonv1.PipelineRun
					olderPLR      *tektonv1.PipelineRun
					newestPLRName string
				)

				BeforeEach(func() {
					buf = bytes.Buffer{}
					adapter := newSampleAdapter(sampleSnapshot, &buf)
					scenarios = []v1beta2.IntegrationTestScenario{*scenarioRoot}

					Expect(adapter.createEligibleIntegrationPipelineRuns(&scenarios)).NotTo(HaveOccurred())

					Eventually(func(g Gomega) {
						g.Expect(countSampleIntegrationPLRs(sampleSnapshot)).To(Equal(1))
						refreshSampleSnapshot()
						statuses, err := gitops.NewSnapshotIntegrationTestStatusesFromSnapshot(sampleSnapshot)
						g.Expect(err).NotTo(HaveOccurred())
						detail, ok := statuses.GetScenarioStatus(scenarioRoot.Name)
						g.Expect(ok).To(BeTrue())
						g.Expect(detail.TestPipelineRunName).NotTo(BeEmpty())
						newestPLRName = detail.TestPipelineRunName
					}, time.Second*10).Should(Succeed())

					newestPLR = &tektonv1.PipelineRun{}
					Expect(k8sClient.Get(ctx, types.NamespacedName{
						Name:      newestPLRName,
						Namespace: sampleSnapshot.Namespace,
					}, newestPLR)).To(Succeed())

					// Older PipelineRun for the same snapshot+scenario (e.g. prior run before a re-run).
					olderPLR = newestPLR.DeepCopy()
					olderPLR.Name = newestPLRName + "-older"
					olderPLR.ResourceVersion = ""
					olderPLR.UID = ""
					olderPLR.CreationTimestamp = metav1.NewTime(newestPLR.CreationTimestamp.Add(-time.Hour))
					Expect(k8sClient.Create(ctx, olderPLR)).To(Succeed())

					// Simulate crash between PipelineRun creation and annotation persistence.
					refreshSampleSnapshot()
					patch := client.MergeFrom(sampleSnapshot.DeepCopy())
					delete(sampleSnapshot.Annotations, gitops.SnapshotTestsStatusAnnotation)
					Expect(k8sClient.Patch(ctx, sampleSnapshot, patch)).To(Succeed())
					Eventually(func(g Gomega) {
						refreshSampleSnapshot()
						_, hasStatus := sampleSnapshot.GetAnnotations()[gitops.SnapshotTestsStatusAnnotation]
						g.Expect(hasStatus).To(BeFalse())
					}, time.Second*10).Should(Succeed())

					// CreationTimestamp is immutable in the API server, so set ages on the mocked list.
					olderPLR.CreationTimestamp = metav1.NewTime(newestPLR.CreationTimestamp.Add(-time.Hour))
				})

				adoptOrphanedPLRs := func() {
					buf.Reset()
					log := helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}
					adapter := NewAdapter(ctx, sampleSnapshot, sampleComponentGroup, log, loader.NewMockLoader(), k8sClient)
					adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{
						{
							ContextKey: loader.ComponentGroupContextKey,
							Resource:   sampleComponentGroup,
						},
						{
							ContextKey: loader.ComponentContextKey,
							Resource:   sampleComponent,
						},
						{
							ContextKey: loader.SnapshotContextKey,
							Resource:   sampleSnapshot,
						},
						{
							ContextKey: loader.SnapshotComponentsContextKey,
							Resource:   []applicationapiv1alpha1.Component{*sampleComponent},
						},
						{
							ContextKey: loader.PipelineRunsContextKey,
							Resource:   []tektonv1.PipelineRun{*olderPLR, *newestPLR},
						},
					})
					Expect(adapter.createEligibleIntegrationPipelineRuns(&scenarios)).NotTo(HaveOccurred())
					Expect(buf.String()).NotTo(ContainSubstring("Creating new pipelinerun for integrationTestscenario"))
					Expect(buf.String()).To(ContainSubstring("Found existing integrationPipelineRun in cluster missing from Snapshot status annotation"))
				}

				It("should adopt the newest unfinished PipelineRun as InProgress", func() {
					adoptOrphanedPLRs()

					Eventually(func(g Gomega) {
						g.Expect(countSampleIntegrationPLRs(sampleSnapshot)).To(Equal(2))
						refreshSampleSnapshot()
						statuses, err := gitops.NewSnapshotIntegrationTestStatusesFromSnapshot(sampleSnapshot)
						g.Expect(err).NotTo(HaveOccurred())
						detail, ok := statuses.GetScenarioStatus(scenarioRoot.Name)
						g.Expect(ok).To(BeTrue())
						g.Expect(detail.Status).To(Equal(intgteststat.IntegrationTestStatusInProgress))
						g.Expect(detail.TestPipelineRunName).To(Equal(newestPLRName))
					}, time.Second*10).Should(Succeed())
				})

				It("should adopt a finished successful PipelineRun as TestPassed", func() {
					newestPLR.Status.SetCondition(&apis.Condition{
						Type:   apis.ConditionSucceeded,
						Status: corev1.ConditionTrue,
						Reason: "Succeeded",
					})

					adoptOrphanedPLRs()

					Eventually(func(g Gomega) {
						g.Expect(countSampleIntegrationPLRs(sampleSnapshot)).To(Equal(2))
						refreshSampleSnapshot()
						statuses, err := gitops.NewSnapshotIntegrationTestStatusesFromSnapshot(sampleSnapshot)
						g.Expect(err).NotTo(HaveOccurred())
						detail, ok := statuses.GetScenarioStatus(scenarioRoot.Name)
						g.Expect(ok).To(BeTrue())
						g.Expect(detail.Status).To(Equal(intgteststat.IntegrationTestStatusTestPassed))
						g.Expect(detail.TestPipelineRunName).To(Equal(newestPLRName))
					}, time.Second*10).Should(Succeed())
				})

				It("should adopt a finished failed PipelineRun as TestFail", func() {
					newestPLR.Status.SetCondition(&apis.Condition{
						Type:   apis.ConditionSucceeded,
						Status: corev1.ConditionFalse,
						Reason: "Failed",
					})

					adoptOrphanedPLRs()

					Eventually(func(g Gomega) {
						g.Expect(countSampleIntegrationPLRs(sampleSnapshot)).To(Equal(2))
						refreshSampleSnapshot()
						statuses, err := gitops.NewSnapshotIntegrationTestStatusesFromSnapshot(sampleSnapshot)
						g.Expect(err).NotTo(HaveOccurred())
						detail, ok := statuses.GetScenarioStatus(scenarioRoot.Name)
						g.Expect(ok).To(BeTrue())
						g.Expect(detail.Status).To(Equal(intgteststat.IntegrationTestStatusTestFail))
						g.Expect(detail.TestPipelineRunName).To(Equal(newestPLRName))
					}, time.Second*10).Should(Succeed())
				})
			})
		})

		It("skips pipelineRun creation for superseded PR snapshots", func() {
			oldPRSnapshot := &applicationapiv1alpha1.Snapshot{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "sample-superseded-pr-snapshot",
					Namespace: "default",
					Labels: map[string]string{
						gitops.SnapshotTypeLabel:                   gitops.SnapshotComponentType,
						gitops.SnapshotComponentLabel:              "sample-component",
						gitops.PipelineAsCodeEventTypeLabel:        gitops.PipelineAsCodePullRequestType,
						gitops.PipelineAsCodePullRequestAnnotation: "100",
					},
					Annotations: map[string]string{
						gitops.BuildPipelineRunStartTime:     strconv.FormatInt(samplePLRStartTime, 10),
						gitops.PRGroupAnnotation:             samplePRGroup,
						gitops.IntegrationWorkflowAnnotation: gitops.IntegrationWorkflowPullRequestValue,
					},
				},
				Spec: applicationapiv1alpha1.SnapshotSpec{
					ComponentGroup: sampleComponentGroup.Name,
					Components: []applicationapiv1alpha1.SnapshotComponent{
						{Name: "sample-component", ContainerImage: sampleImage},
					},
				},
			}
			newPRSnapshot := &applicationapiv1alpha1.Snapshot{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "sample-newer-pr-snapshot",
					Namespace: "default",
					Labels: map[string]string{
						gitops.SnapshotTypeLabel:                   gitops.SnapshotComponentType,
						gitops.SnapshotComponentLabel:              "sample-component",
						gitops.PipelineAsCodeEventTypeLabel:        gitops.PipelineAsCodePullRequestType,
						gitops.PipelineAsCodePullRequestAnnotation: "100",
					},
					Annotations: map[string]string{
						gitops.BuildPipelineRunStartTime:     strconv.FormatInt(samplePLRStartTime+100000, 10),
						gitops.PRGroupAnnotation:             samplePRGroup,
						gitops.IntegrationWorkflowAnnotation: gitops.IntegrationWorkflowPullRequestValue,
					},
				},
				Spec: applicationapiv1alpha1.SnapshotSpec{
					ComponentGroup: sampleComponentGroup.Name,
					Components: []applicationapiv1alpha1.SnapshotComponent{
						{Name: "sample-component", ContainerImage: sampleImage},
					},
				},
			}
			Expect(k8sClient.Create(ctx, oldPRSnapshot)).To(Succeed())
			Expect(k8sClient.Create(ctx, newPRSnapshot)).To(Succeed())
			DeferCleanup(func() {
				_ = k8sClient.Delete(ctx, oldPRSnapshot)
				_ = k8sClient.Delete(ctx, newPRSnapshot)
			})

			var buf bytes.Buffer
			adapter := NewAdapter(ctx, oldPRSnapshot, sampleComponentGroup, helpers.IntegrationLogger{Logger: buflogr.NewWithBuffer(&buf)}, loader.NewMockLoader(), k8sClient)
			adapter.context = toolkit.GetMockedContext(ctx, []toolkit.MockData{{
				ContextKey: loader.AllSnapshotsForGivenPRContextKey,
				Resource:   []applicationapiv1alpha1.Snapshot{*newPRSnapshot, *oldPRSnapshot},
			}})
			scenarios := []v1beta2.IntegrationTestScenario{*scenarioRoot}

			Expect(adapter.createEligibleIntegrationPipelineRuns(&scenarios)).NotTo(HaveOccurred())
			Expect(buf.String()).NotTo(ContainSubstring("Creating new pipelinerun for integrationTestscenario"))
			Expect(countSampleIntegrationPLRs(oldPRSnapshot)).To(Equal(0))

			statuses, err := gitops.NewSnapshotIntegrationTestStatusesFromSnapshot(oldPRSnapshot)
			Expect(err).NotTo(HaveOccurred())
			detail, ok := statuses.GetScenarioStatus(scenarioRoot.Name)
			Expect(ok).To(BeTrue())
			Expect(detail.Status).To(Equal(intgteststat.IntegrationTestStatusPending))
		})
	})
})

var _ = Describe("getLatestSnapshot", func() {
	// newScheme returns a scheme with both the appstudio.redhat.com and konflux-ci.dev Snapshot
	// kinds registered so a fake client can serve either apiGroup.
	newScheme := func() *runtime.Scheme {
		scheme := runtime.NewScheme()
		Expect(applicationapiv1alpha1.AddToScheme(scheme)).To(Succeed())
		Expect(konfluxappapiv1alpha1.AddToScheme(scheme)).To(Succeed())
		return scheme
	}

	It("re-reads a canonical (appstudio.redhat.com) Snapshot", func() {
		stored := &applicationapiv1alpha1.Snapshot{
			ObjectMeta: metav1.ObjectMeta{Name: "canonical-snapshot", Namespace: "default"},
			Spec:       applicationapiv1alpha1.SnapshotSpec{Application: "test-app"},
		}
		fakeClient := fake.NewClientBuilder().WithScheme(newScheme()).WithObjects(stored).Build()

		adapter := &Adapter{
			snapshot: stored.DeepCopy(),
			client:   fakeClient,
			context:  ctx,
		}

		latest, err := adapter.getLatestSnapshot()
		Expect(err).NotTo(HaveOccurred())
		Expect(latest.Name).To(Equal("canonical-snapshot"))
		Expect(latest.Spec.Application).To(Equal("test-app"))
	})

	It("re-reads a konflux-ci.dev Snapshot and converts it back to canonical", func() {
		storedKonflux := &konfluxappapiv1alpha1.Snapshot{
			ObjectMeta: metav1.ObjectMeta{Name: "konflux-snapshot", Namespace: "default"},
			Spec:       konfluxappapiv1alpha1.SnapshotSpec{Application: "konflux-app"},
		}
		fakeClient := fake.NewClientBuilder().WithScheme(newScheme()).WithObjects(storedKonflux).Build()

		// The in-memory snapshot is tagged as originating from the konflux-ci.dev apiGroup so
		// getLatestSnapshot routes the Get to the konflux Snapshot kind.
		taggedSnapshot := &applicationapiv1alpha1.Snapshot{
			TypeMeta:   metav1.TypeMeta{APIVersion: "konflux-ci.dev/v1alpha1", Kind: "Snapshot"},
			ObjectMeta: metav1.ObjectMeta{Name: "konflux-snapshot", Namespace: "default"},
		}

		adapter := &Adapter{
			snapshot: taggedSnapshot,
			client:   fakeClient,
			context:  ctx,
		}

		latest, err := adapter.getLatestSnapshot()
		Expect(err).NotTo(HaveOccurred())
		Expect(latest.Name).To(Equal("konflux-snapshot"))
		Expect(latest.Spec.Application).To(Equal("konflux-app"))
		Expect(latest.APIVersion).To(Equal("konflux-ci.dev/v1alpha1"))
	})

	It("returns an error when the canonical Snapshot does not exist", func() {
		fakeClient := fake.NewClientBuilder().WithScheme(newScheme()).Build()
		adapter := &Adapter{
			snapshot: &applicationapiv1alpha1.Snapshot{
				ObjectMeta: metav1.ObjectMeta{Name: "missing", Namespace: "default"},
			},
			client:  fakeClient,
			context: ctx,
		}
		_, err := adapter.getLatestSnapshot()
		Expect(err).To(HaveOccurred())
		Expect(errors.IsNotFound(err)).To(BeTrue())
	})

	It("returns an error when the konflux-ci.dev Snapshot does not exist", func() {
		fakeClient := fake.NewClientBuilder().WithScheme(newScheme()).Build()
		adapter := &Adapter{
			snapshot: &applicationapiv1alpha1.Snapshot{
				TypeMeta:   metav1.TypeMeta{APIVersion: "konflux-ci.dev/v1alpha1", Kind: "Snapshot"},
				ObjectMeta: metav1.ObjectMeta{Name: "missing", Namespace: "default"},
			},
			client:  fakeClient,
			context: ctx,
		}
		_, err := adapter.getLatestSnapshot()
		Expect(err).To(HaveOccurred())
		Expect(errors.IsNotFound(err)).To(BeTrue())
	})
})
