package integration

import (
	"context"
	"errors"
	"testing"

	appstudioApi "github.com/konflux-ci/application-api/api/v1alpha1"
	"github.com/konflux-ci/integration-service/gitops"
	tektonconsts "github.com/konflux-ci/integration-service/tekton/consts"
	tektonv1 "github.com/tektoncd/pipeline/pkg/apis/pipeline/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"knative.dev/pkg/apis"
	duckv1 "knative.dev/pkg/apis/duck/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestIsIntegrationPipelinerunCancelled(t *testing.T) {
	const (
		namespace    = "test-ns"
		snapshotName = "test-snapshot"
		scenarioName = "test-scenario"
	)

	scheme := runtime.NewScheme()
	if err := tektonv1.AddToScheme(scheme); err != nil {
		t.Fatalf("failed to register tekton scheme: %v", err)
	}

	snapshot := &appstudioApi.Snapshot{
		ObjectMeta: metav1.ObjectMeta{
			Name:      snapshotName,
			Namespace: namespace,
		},
	}

	makePipelineRun := func(specStatus tektonv1.PipelineRunSpecStatus, condStatus corev1.ConditionStatus, reason string) *tektonv1.PipelineRun {
		return &tektonv1.PipelineRun{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-plr",
				Namespace: namespace,
				Labels: map[string]string{
					tektonconsts.PipelineRunTypeLabel: tektonconsts.PipelineRunTestType,
					gitops.SnapshotTestScenarioLabel:  scenarioName,
					gitops.SnapshotLabel:              snapshotName,
				},
			},
			Spec: tektonv1.PipelineRunSpec{
				Status: specStatus,
			},
			Status: tektonv1.PipelineRunStatus{
				Status: duckv1.Status{
					Conditions: duckv1.Conditions{
						{
							Type:   apis.ConditionSucceeded,
							Status: condStatus,
							Reason: reason,
						},
					},
				},
			},
		}
	}

	tests := []struct {
		name    string
		objects []client.Object
		listErr error
		want    bool
		wantErr bool
	}{
		{
			name:    "non-cancelled running pipelinerun returns false",
			objects: []client.Object{makePipelineRun("", corev1.ConditionUnknown, "Running")},
			want:    false,
		},
		{
			name:    "cancellation request on running pipelinerun returns true",
			objects: []client.Object{makePipelineRun(tektonv1.PipelineRunSpecStatusCancelledRunFinally, corev1.ConditionUnknown, "Running")},
			want:    true,
		},
		{
			name:    "terminal cancelled outcome returns true",
			objects: []client.Object{makePipelineRun("", corev1.ConditionFalse, "Cancelled")},
			want:    true,
		},
		{
			name:    "terminal succeeded outcome returns true",
			objects: []client.Object{makePipelineRun("", corev1.ConditionTrue, "Succeeded")},
			want:    true,
		},
		{
			name:    "never-created pipelinerun returns true",
			objects: nil,
			want:    true,
		},
		{
			name:    "API list error returns false and error",
			listErr: errors.New("apiserver unavailable"),
			want:    false,
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			builder := fake.NewClientBuilder().WithScheme(scheme).WithObjects(tt.objects...)
			if tt.listErr != nil {
				builder = builder.WithInterceptorFuncs(interceptor.Funcs{
					List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
						return tt.listErr
					},
				})
			}

			ctrl := &IntegrationController{
				kubeClient: builder.Build(),
			}

			got, err := ctrl.IsIntegrationPipelinerunCancelled(scenarioName, snapshot)
			if (err != nil) != tt.wantErr {
				t.Fatalf("IsIntegrationPipelinerunCancelled() error = %v, wantErr %v", err, tt.wantErr)
			}
			if got != tt.want {
				t.Errorf("IsIntegrationPipelinerunCancelled() = %v, want %v", got, tt.want)
			}
		})
	}
}
