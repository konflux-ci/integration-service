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

package nudging

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"time"

	ghapi "github.com/google/go-github/v45/github"
	applicationapiv1alpha1 "github.com/konflux-ci/application-api/api/v1alpha1"
	konfluxv1beta2 "github.com/konflux-ci/integration-service/api/konflux/v1beta2"
	"github.com/konflux-ci/integration-service/api/v1beta2"
	tektonconsts "github.com/konflux-ci/integration-service/tekton/consts"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	pacv1alpha1 "github.com/openshift-pipelines/pipelines-as-code/pkg/apis/pipelinesascode/v1alpha1"
	tektonv1 "github.com/tektoncd/pipeline/pkg/apis/pipeline/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"knative.dev/pkg/apis"
	v1 "knative.dev/pkg/apis/duck/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

var _ = Describe("Nudge batch firing integration", func() {
	const (
		namespace     = "test-ns"
		targetName    = "nudge-target"
		sourceName    = "nudge-source"
		batchID       = "fire-batch"
		sampleImage   = "quay.io/org/source:v1"
		sampleDigest  = "sha256:abc123"
		defaultSAName = tektonconsts.DefaultPipelineServiceAccount
	)

	var (
		savedNewClientFn    func(int64, []byte) (*ghapi.Client, error)
		savedSlugFn         func(context.Context, *ghapi.Client) (string, error)
		savedInstallationFn func(context.Context, *ghapi.Client, string) (*applicationInstallation, error)
		savedBotIDFn        func(context.Context, string, string) (int64, error)
		scheme              *runtime.Scheme
	)

	BeforeEach(func() {
		appIdentityCache.reset()
		savedNewClientFn = newGitHubAppClientFn
		savedSlugFn = getGitHubAppSlugFn
		savedInstallationFn = gitHubAppInstallationForRepo
		savedBotIDFn = getGitHubBotUserIDFn
		newGitHubAppClientFn = func(_ int64, _ []byte) (*ghapi.Client, error) {
			return nil, nil
		}
		getGitHubAppSlugFn = func(_ context.Context, _ *ghapi.Client) (string, error) {
			return "my-app", nil
		}
		defaultBranch := "main"
		repoID := int64(99999)
		fakeRepo := &ghapi.Repository{DefaultBranch: &defaultBranch, ID: &repoID}
		gitHubAppInstallationForRepo = func(_ context.Context, _ *ghapi.Client, _ string) (*applicationInstallation, error) {
			return &applicationInstallation{
				Token:        "ghs_test-token",
				ID:           12345,
				Repositories: []*ghapi.Repository{fakeRepo},
			}, nil
		}
		getGitHubBotUserIDFn = func(_ context.Context, _, _ string) (int64, error) {
			return int64(67890), nil
		}

		scheme = runtime.NewScheme()
		Expect(v1beta2.AddToScheme(scheme)).To(Succeed())
		Expect(konfluxv1beta2.AddToScheme(scheme)).To(Succeed())
		Expect(tektonv1.AddToScheme(scheme)).To(Succeed())
		Expect(applicationapiv1alpha1.AddToScheme(scheme)).To(Succeed())
		Expect(corev1.AddToScheme(scheme)).To(Succeed())
	})

	AfterEach(func() {
		newGitHubAppClientFn = savedNewClientFn
		getGitHubAppSlugFn = savedSlugFn
		gitHubAppInstallationForRepo = savedInstallationFn
		getGitHubBotUserIDFn = savedBotIDFn
		appIdentityCache.reset()
	})

	batchFireClient := func(nudgeConfig *v1beta2.NudgeConfig, extra ...client.Object) client.Client {
		dockerConfig := dockerConfigJSON{
			Auths: map[string]repositoryConfigAuth{
				"quay.io/org/source": {Username: "quay-user", Password: "quay-pass"},
			},
		}
		dockerConfigBytes, err := json.Marshal(dockerConfig)
		Expect(err).NotTo(HaveOccurred())

		objects := []client.Object{
			nudgeConfig,
			&corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      tektonconsts.PipelinesAsCodeGitHubAppSecretName,
					Namespace: "integration-service",
				},
				Data: map[string][]byte{
					tektonconsts.PipelinesAsCodeGithubAppIdKey:   []byte("12345"),
					tektonconsts.PipelinesAsCodeGithubPrivateKey: []byte("fake-key"),
				},
			},
			&corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "docker-secret", Namespace: namespace},
				Type:       corev1.SecretTypeDockerConfigJson,
				Data:       map[string][]byte{corev1.DockerConfigJsonKey: dockerConfigBytes},
			},
			&corev1.ServiceAccount{
				ObjectMeta: metav1.ObjectMeta{Name: defaultSAName, Namespace: namespace},
				Secrets:    []corev1.ObjectReference{{Name: "docker-secret"}},
			},
			&applicationapiv1alpha1.Component{
				ObjectMeta: metav1.ObjectMeta{Name: sourceName, Namespace: namespace},
				Spec: applicationapiv1alpha1.ComponentSpec{
					ContainerImage: sampleImage,
					Source: applicationapiv1alpha1.ComponentSource{
						ComponentSourceUnion: applicationapiv1alpha1.ComponentSourceUnion{
							GitSource: &applicationapiv1alpha1.GitSource{URL: "https://github.com/org/source-repo", Revision: "main"},
						},
					},
				},
			},
			&applicationapiv1alpha1.Component{
				ObjectMeta: metav1.ObjectMeta{Name: targetName, Namespace: namespace},
				Spec: applicationapiv1alpha1.ComponentSpec{
					Source: applicationapiv1alpha1.ComponentSource{
						ComponentSourceUnion: applicationapiv1alpha1.ComponentSourceUnion{
							GitSource: &applicationapiv1alpha1.GitSource{URL: "https://github.com/org/target-repo", Revision: "main"},
						},
					},
				},
			},
		}
		objects = append(objects, extra...)
		return fake.NewClientBuilder().
			WithScheme(scheme).
			WithStatusSubresource(&v1beta2.NudgeConfig{}, &tektonv1.PipelineRun{}).
			WithObjects(objects...).
			Build()
	}

	buildPLRWithResults := func(name string) *tektonv1.PipelineRun {
		return &tektonv1.PipelineRun{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
			Spec: tektonv1.PipelineRunSpec{
				TaskRunTemplate: tektonv1.PipelineTaskRunTemplate{ServiceAccountName: defaultSAName},
			},
			Status: tektonv1.PipelineRunStatus{
				PipelineRunStatusFields: tektonv1.PipelineRunStatusFields{
					Results: []tektonv1.PipelineRunResult{
						{Name: "IMAGE_DIGEST", Value: *tektonv1.NewStructuredValues(sampleDigest)},
						{Name: "IMAGE_URL", Value: *tektonv1.NewStructuredValues(sampleImage)},
					},
				},
				Status: v1.Status{
					Conditions: v1.Conditions{{
						Type:   apis.ConditionSucceeded,
						Status: "True",
					}},
				},
			},
		}
	}

	dueBatchNudgeConfig := func(plrName string) *v1beta2.NudgeConfig {
		now := metav1.Now()
		pastFire := metav1.NewTime(now.Add(-time.Minute))
		plannedPLR := BatchedNudgePipelineRunName(batchID, 0)
		return &v1beta2.NudgeConfig{
			ObjectMeta: metav1.ObjectMeta{
				Name:      v1beta2.NudgeConfigSingletonName,
				Namespace: namespace,
			},
			Spec: v1beta2.NudgeConfigSpec{
				TargetConfig: []v1beta2.TargetConfig{
					{Target: targetName, BatchPolicy: &v1beta2.BatchPolicy{}},
				},
			},
			Status: v1beta2.NudgeConfigStatus{
				ActiveBatches: []v1beta2.ActiveBatch{
					{
						Target:           targetName,
						BatchID:          batchID,
						Phase:            v1beta2.BatchPhaseAccumulating,
						CreatedAt:        now,
						FireAt:           &pastFire,
						HardDeadline:     metav1.NewTime(now.Add(time.Hour)),
						NudgePipelineRun: plannedPLR,
						Accumulated: []v1beta2.AccumulatedEntry{
							{
								From:                    sourceName,
								ImageDigest:             sampleDigest,
								BuildPipelineRun:        plrName,
								CapturedAt:              now,
								BuildServiceAccountName: defaultSAName,
							},
						},
					},
				},
			},
		}
	}

	It("drains captured work after policy removal and cleans up only after success", func() {
		buildPLR := buildPLRWithResults("drain-build")
		nc := dueBatchNudgeConfig(buildPLR.Name)
		nc.Spec.TargetConfig = nil
		future := metav1.NewTime(time.Now().Add(time.Hour))
		nc.Status.ActiveBatches[0].FireAt = &future
		c := batchFireClient(nc, buildPLR)
		Expect(ProcessRemovedBatchPolicies(ctx, c, nc)).To(Succeed())
		current := &v1beta2.NudgeConfig{}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(nc), current)).To(Succeed())
		Expect(current.Status.ActiveBatches).To(HaveLen(1))
		batch := current.Status.ActiveBatches[0]
		Expect(batch.Phase).To(Equal(v1beta2.BatchPhaseFiring))
		Expect(batch.DrainPending).To(BeTrue())
		delivery := &tektonv1.PipelineRun{}
		Expect(apierrors.IsNotFound(c.Get(ctx, types.NamespacedName{Name: batch.NudgePipelineRun, Namespace: namespace}, delivery))).To(BeTrue())
		// The regular firing tracker must not mistake a reserved-but-uncreated run for a lost run.
		Expect(ProcessFiringNudgeBatches(ctx, c, current)).To(Succeed())
		Expect(ProcessRemovedBatchPolicies(ctx, c, current)).To(Succeed())
		Expect(c.Get(ctx, client.ObjectKeyFromObject(nc), current)).To(Succeed())
		batch = current.Status.ActiveBatches[0]
		Expect(batch.DrainPending).To(BeFalse())
		Expect(c.Get(ctx, types.NamespacedName{Name: batch.NudgePipelineRun, Namespace: namespace}, delivery)).To(Succeed())
		Expect(ProcessRemovedBatchPolicies(ctx, c, current)).To(Succeed())
		Expect(c.Get(ctx, client.ObjectKeyFromObject(nc), current)).To(Succeed())
		Expect(current.Status.ActiveBatches).To(HaveLen(1))
		now := metav1.Now()
		delivery.Status.CompletionTime = &now
		delivery.Status.SetCondition(&apis.Condition{Type: apis.ConditionSucceeded, Status: "True"})
		Expect(c.Status().Update(ctx, delivery)).To(Succeed())
		Expect(ProcessFiringNudgeBatches(ctx, c, current)).To(Succeed())
		Expect(ProcessRemovedBatchPolicies(ctx, c, current)).To(Succeed())
		Expect(c.Get(ctx, client.ObjectKeyFromObject(nc), current)).To(Succeed())
		Expect(current.Status.ActiveBatches).To(BeEmpty())
	})

	It("drains only eligible successes from a blocked batch", func() {
		buildPLR := buildPLRWithResults("blocked-drain-build")
		nc := dueBatchNudgeConfig(buildPLR.Name)
		nc.Spec.TargetConfig[0].BatchPolicy = nil
		nc.Status.ActiveBatches[0].Phase = v1beta2.BatchPhaseBlocked
		nc.Status.ActiveBatches[0].Failed = []v1beta2.FailedEntry{{From: "failed-source", BuildPipelineRun: "failed-build", Reason: "failed", CapturedAt: metav1.Now()}}
		c := batchFireClient(nc, buildPLR)
		Expect(ProcessRemovedBatchPolicies(ctx, c, nc)).To(Succeed())
		Expect(ProcessRemovedBatchPolicies(ctx, c, nc)).To(Succeed())
		current := &v1beta2.NudgeConfig{}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(nc), current)).To(Succeed())
		delivery := &tektonv1.PipelineRun{}
		Expect(c.Get(ctx, types.NamespacedName{Name: current.Status.ActiveBatches[0].NudgePipelineRun, Namespace: namespace}, delivery)).To(Succeed())
		Expect(delivery.Annotations[tektonconsts.NudgingComponentsAnnotation]).To(ContainSubstring(sourceName))
		Expect(delivery.Annotations[tektonconsts.NudgingComponentsAnnotation]).NotTo(ContainSubstring("failed-source"))
	})

	It("does not create a delivery for an empty removed-policy batch", func() {
		nc := dueBatchNudgeConfig("build")
		nc.Spec.TargetConfig = nil
		nc.Status.ActiveBatches[0].Phase = v1beta2.BatchPhaseBlocked
		nc.Status.ActiveBatches[0].Accumulated = nil
		nc.Status.ActiveBatches[0].Failed = []v1beta2.FailedEntry{{From: "source", BuildPipelineRun: "failed-build", Reason: "failed", CapturedAt: metav1.Now()}}
		c := batchFireClient(nc)
		Expect(ProcessRemovedBatchPolicies(ctx, c, nc)).To(Succeed())
		current := &v1beta2.NudgeConfig{}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(nc), current)).To(Succeed())
		Expect(current.Status.ActiveBatches).To(BeEmpty())
		var runs tektonv1.PipelineRunList
		Expect(c.List(ctx, &runs, client.InNamespace(namespace))).To(Succeed())
		Expect(runs.Items).To(BeEmpty())
	})

	It("retains a reserved drain on transient errors and resumes with the same identity", func() {
		buildPLR := buildPLRWithResults("retry-drain-build")
		nc := dueBatchNudgeConfig(buildPLR.Name)
		nc.Spec.TargetConfig = nil
		base := batchFireClient(nc, buildPLR)
		Expect(ProcessRemovedBatchPolicies(ctx, base, nc)).To(Succeed())
		withWatch, ok := base.(client.WithWatch)
		Expect(ok).To(BeTrue())
		c := interceptor.NewClient(withWatch, interceptor.Funcs{Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*tektonv1.PipelineRun); ok {
				return apierrors.NewServiceUnavailable("injected outage")
			}
			return cl.Get(ctx, key, obj, opts...)
		}})
		Expect(ProcessRemovedBatchPolicies(ctx, c, nc)).To(HaveOccurred())
		current := &v1beta2.NudgeConfig{}
		Expect(base.Get(ctx, client.ObjectKeyFromObject(nc), current)).To(Succeed())
		Expect(current.Status.ActiveBatches[0].DrainPending).To(BeTrue())
		reservedName := current.Status.ActiveBatches[0].NudgePipelineRun
		Expect(ProcessRemovedBatchPolicies(ctx, base, current)).To(Succeed())
		Expect(base.Get(ctx, client.ObjectKeyFromObject(nc), current)).To(Succeed())
		Expect(current.Status.ActiveBatches[0].DrainPending).To(BeFalse())
		Expect(current.Status.ActiveBatches[0].NudgePipelineRun).To(Equal(reservedName))
		Expect(base.Get(ctx, types.NamespacedName{Name: reservedName, Namespace: namespace}, &tektonv1.PipelineRun{})).To(Succeed())
	})

	It("adopts a created drain after its status update fails", func() {
		buildPLR := buildPLRWithResults("drain-status-failure-build")
		nc := dueBatchNudgeConfig(buildPLR.Name)
		nc.Spec.TargetConfig = nil
		base := batchFireClient(nc, buildPLR)
		Expect(ProcessRemovedBatchPolicies(ctx, base, nc)).To(Succeed())
		withWatch, ok := base.(client.WithWatch)
		Expect(ok).To(BeTrue())
		c := interceptor.NewClient(withWatch, interceptor.Funcs{SubResourcePatch: func(ctx context.Context, cl client.Client, subresource string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
			if subresource == "status" {
				return apierrors.NewServiceUnavailable("injected status outage")
			}
			return cl.SubResource(subresource).Patch(ctx, obj, patch, opts...)
		}})
		Expect(ProcessRemovedBatchPolicies(ctx, c, nc)).To(HaveOccurred())
		current := &v1beta2.NudgeConfig{}
		Expect(base.Get(ctx, client.ObjectKeyFromObject(nc), current)).To(Succeed())
		Expect(current.Status.ActiveBatches[0].DrainPending).To(BeTrue())
		name := current.Status.ActiveBatches[0].NudgePipelineRun
		Expect(base.Get(ctx, types.NamespacedName{Name: name, Namespace: namespace}, &tektonv1.PipelineRun{})).To(Succeed())
		Expect(ProcessRemovedBatchPolicies(ctx, base, current)).To(Succeed())
		Expect(base.Get(ctx, client.ObjectKeyFromObject(nc), current)).To(Succeed())
		Expect(current.Status.ActiveBatches[0].DrainPending).To(BeFalse())
		Expect(current.Status.ActiveBatches[0].NudgePipelineRun).To(Equal(name))
		var runs tektonv1.PipelineRunList
		Expect(base.List(ctx, &runs, client.InNamespace(namespace), client.MatchingLabels{tektonconsts.NudgeTypeLabel: tektonconsts.NudgePipelineRunTypeValue})).To(Succeed())
		Expect(runs.Items).To(HaveLen(1))
	})

	It("fires a due batch and creates the batched nudge PipelineRun", func() {
		buildPLR := buildPLRWithResults("batch-build-plr")
		nudgeConfig := dueBatchNudgeConfig(buildPLR.Name)
		c := batchFireClient(nudgeConfig, buildPLR)

		err := ProcessDueNudgeBatches(ctx, c, nudgeConfig)
		Expect(err).NotTo(HaveOccurred())

		updated := &v1beta2.NudgeConfig{}
		Expect(c.Get(ctx, types.NamespacedName{Name: nudgeConfig.Name, Namespace: namespace}, updated)).To(Succeed())
		Expect(updated.Status.ActiveBatches[0].Phase).To(Equal(v1beta2.BatchPhaseFiring))
		Expect(updated.Status.ActiveBatches[0].NudgePipelineRun).To(Equal(BatchedNudgePipelineRunName(batchID, 0)))

		nudgePLR := &tektonv1.PipelineRun{}
		Expect(c.Get(ctx, types.NamespacedName{Name: updated.Status.ActiveBatches[0].NudgePipelineRun, Namespace: namespace}, nudgePLR)).To(Succeed())
		Expect(nudgePLR.Annotations[tektonconsts.NudgeBatchIDAnnotation]).To(Equal(batchID))
	})

	It("fires a partial batch with only sources that have no current failure", func() {
		buildPLR := buildPLRWithResults("partial-batch-build-plr")
		nudgeConfig := dueBatchNudgeConfig(buildPLR.Name)
		batch := &nudgeConfig.Status.ActiveBatches[0]
		batch.Accumulated = append(batch.Accumulated, v1beta2.AccumulatedEntry{
			From:                    "failed-source",
			ImageDigest:             "sha256:failed",
			BuildPipelineRun:        "failed-build-plr",
			CapturedAt:              metav1.Now(),
			BuildServiceAccountName: defaultSAName,
		})
		batch.Failed = []v1beta2.FailedEntry{{
			From:             "failed-source",
			BuildPipelineRun: "failed-build-plr",
			Reason:           "build failed",
			CapturedAt:       metav1.Now(),
		}}
		partialPolicy := v1beta2.FailurePolicyProceedWithPartial
		nudgeConfig.Spec.TargetConfig[0].BatchPolicy.FailurePolicy = &partialPolicy
		c := batchFireClient(nudgeConfig, buildPLR)

		err := ProcessDueNudgeBatches(ctx, c, nudgeConfig)
		Expect(err).NotTo(HaveOccurred())

		nudgePLR := &tektonv1.PipelineRun{}
		Expect(c.Get(ctx, types.NamespacedName{Name: BatchedNudgePipelineRunName(batchID, 0), Namespace: namespace}, nudgePLR)).To(Succeed())
		Expect(nudgePLR.Annotations[tektonconsts.NudgingComponentsAnnotation]).To(Equal(`["nudge-source"]`))
		Expect(nudgePLR.Annotations[tektonconsts.NudgingDigestsAnnotation]).To(Equal(`{"nudge-source":"sha256:abc123"}`))
	})

	It("reconciles when the planned nudge PipelineRun already exists", func() {
		buildPLR := buildPLRWithResults("batch-build-plr-existing")
		nudgeConfig := dueBatchNudgeConfig(buildPLR.Name)
		plannedName := BatchedNudgePipelineRunName(batchID, 0)
		existing := &tektonv1.PipelineRun{ObjectMeta: metav1.ObjectMeta{
			Name:        plannedName,
			Namespace:   namespace,
			Labels:      map[string]string{tektonconsts.NudgeTypeLabel: tektonconsts.NudgePipelineRunTypeValue},
			Annotations: map[string]string{tektonconsts.NudgeBatchIDAnnotation: batchID},
		}}
		c := batchFireClient(nudgeConfig, buildPLR, existing)

		err := ProcessDueNudgeBatches(ctx, c, nudgeConfig)
		Expect(err).NotTo(HaveOccurred())

		updated := &v1beta2.NudgeConfig{}
		Expect(c.Get(ctx, types.NamespacedName{Name: nudgeConfig.Name, Namespace: namespace}, updated)).To(Succeed())
		Expect(updated.Status.ActiveBatches[0].Phase).To(Equal(v1beta2.BatchPhaseFiring))
		Expect(updated.Status.ActiveBatches[0].Message).To(ContainSubstring("reconciled existing nudge PipelineRun with 1 eligible build"))
	})

	It("repairs a pending planned nudge PipelineRun's support objects instead of treating the batch as fired", func() {
		buildPLR := buildPLRWithResults("batch-build-plr-pending")
		nudgeConfig := dueBatchNudgeConfig(buildPLR.Name)
		plannedName := BatchedNudgePipelineRunName(batchID, 0)
		// The fake client assigns no UID, so give the pending PipelineRun one: the adopted
		// PipelineRun's UID is what the repair must put in the support objects' owner references.
		pending := &tektonv1.PipelineRun{
			ObjectMeta: metav1.ObjectMeta{Name: plannedName, Namespace: namespace, UID: "uid-batch-planned",
				Labels:      map[string]string{tektonconsts.NudgeTypeLabel: tektonconsts.NudgePipelineRunTypeValue},
				Annotations: map[string]string{tektonconsts.NudgeBatchIDAnnotation: batchID}},
			Spec: tektonv1.PipelineRunSpec{Status: tektonv1.PipelineRunSpecStatusPending},
		}
		c := batchFireClient(nudgeConfig, buildPLR, pending)

		Expect(ProcessDueNudgeBatches(ctx, c, nudgeConfig)).To(Succeed())

		repaired := &tektonv1.PipelineRun{}
		Expect(c.Get(ctx, types.NamespacedName{Name: plannedName, Namespace: namespace}, repaired)).To(Succeed())
		Expect(repaired.IsPending()).To(BeTrue(), "IS must leave spec.status alone: tekton-kueue starts the PipelineRun on admission")

		secret := &corev1.Secret{}
		Expect(c.Get(ctx, types.NamespacedName{Name: plannedName, Namespace: namespace}, secret)).To(Succeed())
		Expect(secret.OwnerReferences).To(HaveLen(1))
		Expect(secret.OwnerReferences[0].Kind).To(Equal("PipelineRun"))
		Expect(secret.OwnerReferences[0].Name).To(Equal(plannedName))
		Expect(secret.OwnerReferences[0].UID).To(Equal(types.UID("uid-batch-planned")))

		configMap := &corev1.ConfigMap{}
		Expect(c.Get(ctx, types.NamespacedName{Name: plannedName, Namespace: namespace}, configMap)).To(Succeed())
		Expect(configMap.OwnerReferences).To(HaveLen(1))
		Expect(configMap.OwnerReferences[0].UID).To(Equal(types.UID("uid-batch-planned")))

		updated := &v1beta2.NudgeConfig{}
		Expect(c.Get(ctx, types.NamespacedName{Name: nudgeConfig.Name, Namespace: namespace}, updated)).To(Succeed())
		Expect(updated.Status.ActiveBatches[0].Phase).To(Equal(v1beta2.BatchPhaseFiring))
		Expect(updated.Status.ActiveBatches[0].NudgePipelineRun).To(Equal(plannedName))
	})

	It("does not create support objects when the planned nudge PipelineRun is already running", func() {
		buildPLR := buildPLRWithResults("batch-build-plr-running")
		nudgeConfig := dueBatchNudgeConfig(buildPLR.Name)
		plannedName := BatchedNudgePipelineRunName(batchID, 0)
		running := &tektonv1.PipelineRun{ObjectMeta: metav1.ObjectMeta{Name: plannedName, Namespace: namespace, UID: "uid-batch-running",
			Labels:      map[string]string{tektonconsts.NudgeTypeLabel: tektonconsts.NudgePipelineRunTypeValue},
			Annotations: map[string]string{tektonconsts.NudgeBatchIDAnnotation: batchID}}}
		c := batchFireClient(nudgeConfig, buildPLR, running)

		Expect(ProcessDueNudgeBatches(ctx, c, nudgeConfig)).To(Succeed())

		Expect(c.Get(ctx, types.NamespacedName{Name: plannedName, Namespace: namespace}, &tektonv1.PipelineRun{})).To(Succeed())
		Expect(apierrors.IsNotFound(c.Get(ctx, types.NamespacedName{Name: plannedName, Namespace: namespace}, &corev1.Secret{}))).To(BeTrue(),
			"a running PipelineRun must not be rebuilt, so no Secret is created")
		Expect(apierrors.IsNotFound(c.Get(ctx, types.NamespacedName{Name: plannedName, Namespace: namespace}, &corev1.ConfigMap{}))).To(BeTrue(),
			"a running PipelineRun must not be rebuilt, so no ConfigMap is created")

		updated := &v1beta2.NudgeConfig{}
		Expect(c.Get(ctx, types.NamespacedName{Name: nudgeConfig.Name, Namespace: namespace}, updated)).To(Succeed())
		Expect(updated.Status.ActiveBatches[0].Phase).To(Equal(v1beta2.BatchPhaseFiring))
	})

	It("marks the batch failed when the planned nudge PipelineRun cannot be looked up", func() {
		buildPLR := buildPLRWithResults("batch-build-plr-lookup-error")
		nudgeConfig := dueBatchNudgeConfig(buildPLR.Name)
		plannedName := BatchedNudgePipelineRunName(batchID, 0)
		base := batchFireClient(nudgeConfig, buildPLR)

		withWatch, ok := base.(client.WithWatch)
		Expect(ok).To(BeTrue(), "the fake client must support watches for the interceptor wrapper")
		lookupErr := errors.New("etcd unavailable")
		c := interceptor.NewClient(withWatch, interceptor.Funcs{
			Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, isPipelineRun := obj.(*tektonv1.PipelineRun); isPipelineRun && key.Name == plannedName {
					return lookupErr
				}
				return cl.Get(ctx, key, obj, opts...)
			},
		})

		Expect(ProcessDueNudgeBatches(ctx, c, nudgeConfig)).To(Succeed())

		// A transient lookup failure must not be read as "not fired yet": the batch is failed with
		// the lookup error rather than rebuilt from a reference build that may already be pruned.
		updated := &v1beta2.NudgeConfig{}
		Expect(c.Get(ctx, types.NamespacedName{Name: nudgeConfig.Name, Namespace: namespace}, updated)).To(Succeed())
		Expect(updated.Status.ActiveBatches[0].Phase).To(Equal(v1beta2.BatchPhaseFailed))
		Expect(updated.Status.ActiveBatches[0].Message).To(ContainSubstring(lookupErr.Error()))
	})

	It("does not fall back to basic auth when GitHub App credentials fail temporarily", func() {
		getGitHubAppSlugFn = func(_ context.Context, _ *ghapi.Client) (string, error) {
			return "", &url.Error{Op: "Get", URL: "https://api.github.com/app", Err: errors.New("connection reset")}
		}
		buildPLR := buildPLRWithResults("batch-build-plr-github-transient")
		nudgeConfig := dueBatchNudgeConfig(buildPLR.Name)
		c := batchFireClient(nudgeConfig, buildPLR)

		Expect(ProcessDueNudgeBatches(ctx, c, nudgeConfig)).To(Succeed())

		updated := &v1beta2.NudgeConfig{}
		Expect(c.Get(ctx, types.NamespacedName{Name: nudgeConfig.Name, Namespace: namespace}, updated)).To(Succeed())
		Expect(updated.Status.ActiveBatches[0].Phase).To(Equal(v1beta2.BatchPhaseFailed))
		Expect(updated.Status.ActiveBatches[0].Message).To(ContainSubstring("resolving GitHub App credentials"))
		Expect(updated.Status.ActiveBatches[0].Message).NotTo(ContainSubstring("no credentials resolved"))
	})

	It("marks a batch completed when the nudge PipelineRun succeeds", func() {
		buildPLR := buildPLRWithResults("batch-build-plr-complete")
		nudgeConfig := dueBatchNudgeConfig(buildPLR.Name)
		c := batchFireClient(nudgeConfig, buildPLR)
		err := ProcessDueNudgeBatches(ctx, c, nudgeConfig)
		Expect(err).NotTo(HaveOccurred())

		updated := &v1beta2.NudgeConfig{}
		Expect(c.Get(ctx, types.NamespacedName{Name: nudgeConfig.Name, Namespace: namespace}, updated)).To(Succeed())
		nudgePLRName := updated.Status.ActiveBatches[0].NudgePipelineRun

		nudgePLR := &tektonv1.PipelineRun{}
		Expect(c.Get(ctx, types.NamespacedName{Name: nudgePLRName, Namespace: namespace}, nudgePLR)).To(Succeed())
		now := metav1.Now()
		nudgePLR.Status.CompletionTime = &now
		nudgePLR.Status.SetCondition(&apis.Condition{Type: apis.ConditionSucceeded, Status: "True"})
		Expect(c.Status().Update(ctx, nudgePLR)).To(Succeed())

		Expect(ProcessFiringNudgeBatches(ctx, c, nudgeConfig)).To(Succeed())
		Expect(c.Get(ctx, types.NamespacedName{Name: nudgeConfig.Name, Namespace: namespace}, updated)).To(Succeed())
		Expect(updated.Status.ActiveBatches[0].Phase).To(Equal(v1beta2.BatchPhaseCompleted))
		Expect(updated.Status.ActiveBatches[0].CompletedAt).NotTo(BeNil())
		Expect(updated.Status.ActiveBatches[0].CompletedAt.Time).To(Equal(nudgePLR.Status.CompletionTime.Time))
	})

	It("does not fire a batch that has no accumulated builds when the debounce timer is due", func() {
		now := metav1.Now()
		pastFire := metav1.NewTime(now.Add(-time.Minute))
		nudgeConfig := &v1beta2.NudgeConfig{
			ObjectMeta: metav1.ObjectMeta{Name: v1beta2.NudgeConfigSingletonName, Namespace: namespace},
			Spec:       v1beta2.NudgeConfigSpec{TargetConfig: []v1beta2.TargetConfig{{Target: targetName, BatchPolicy: &v1beta2.BatchPolicy{}}}},
			Status: v1beta2.NudgeConfigStatus{
				ActiveBatches: []v1beta2.ActiveBatch{{
					Target:       targetName,
					BatchID:      "empty-batch",
					Phase:        v1beta2.BatchPhaseAccumulating,
					FireAt:       &pastFire,
					HardDeadline: metav1.NewTime(now.Add(time.Hour)),
				}},
			},
		}
		c := batchFireClient(nudgeConfig)

		err := ProcessDueNudgeBatches(ctx, c, nudgeConfig)
		Expect(err).NotTo(HaveOccurred())

		updated := &v1beta2.NudgeConfig{}
		Expect(c.Get(ctx, types.NamespacedName{Name: nudgeConfig.Name, Namespace: namespace}, updated)).To(Succeed())
		Expect(updated.Status.ActiveBatches[0].Phase).To(Equal(v1beta2.BatchPhaseFailed))
		Expect(updated.Status.ActiveBatches[0].Message).To(ContainSubstring("no eligible successful builds"))
	})

	It("marks an all-failed partial batch as failed without creating a PipelineRun", func() {
		now := metav1.Now()
		pastFire := metav1.NewTime(now.Add(-time.Minute))
		partialPolicy := v1beta2.FailurePolicyProceedWithPartial
		nudgeConfig := &v1beta2.NudgeConfig{
			ObjectMeta: metav1.ObjectMeta{Name: v1beta2.NudgeConfigSingletonName, Namespace: namespace},
			Spec: v1beta2.NudgeConfigSpec{
				TargetConfig: []v1beta2.TargetConfig{{
					Target:      targetName,
					BatchPolicy: &v1beta2.BatchPolicy{FailurePolicy: &partialPolicy},
				}},
			},
			Status: v1beta2.NudgeConfigStatus{ActiveBatches: []v1beta2.ActiveBatch{{
				Target:       targetName,
				BatchID:      "all-failed-batch",
				Phase:        v1beta2.BatchPhaseAccumulating,
				FireAt:       &pastFire,
				HardDeadline: metav1.NewTime(now.Add(time.Hour)),
				Failed: []v1beta2.FailedEntry{{
					From:             sourceName,
					BuildPipelineRun: "failed-build-plr",
					Reason:           "build failed",
					CapturedAt:       now,
				}},
			}}},
		}
		c := batchFireClient(nudgeConfig)

		err := ProcessDueNudgeBatches(ctx, c, nudgeConfig)
		Expect(err).NotTo(HaveOccurred())

		updated := &v1beta2.NudgeConfig{}
		Expect(c.Get(ctx, types.NamespacedName{Name: nudgeConfig.Name, Namespace: namespace}, updated)).To(Succeed())
		Expect(updated.Status.ActiveBatches[0].Phase).To(Equal(v1beta2.BatchPhaseFailed))
		Expect(updated.Status.ActiveBatches[0].Message).To(ContainSubstring("no eligible successful builds"))
		nudgePLR := &tektonv1.PipelineRun{}
		Expect(c.Get(ctx, types.NamespacedName{Name: BatchedNudgePipelineRunName("all-failed-batch", 0), Namespace: namespace}, nudgePLR)).NotTo(Succeed())
	})

	It("marks a due batch as failed when every accumulated source has a current failure", func() {
		now := metav1.Now()
		pastDeadline := metav1.NewTime(now.Add(-time.Minute))
		nudgeConfig := &v1beta2.NudgeConfig{
			ObjectMeta: metav1.ObjectMeta{Name: v1beta2.NudgeConfigSingletonName, Namespace: namespace},
			Spec:       v1beta2.NudgeConfigSpec{TargetConfig: []v1beta2.TargetConfig{{Target: targetName, BatchPolicy: &v1beta2.BatchPolicy{}}}},
			Status: v1beta2.NudgeConfigStatus{ActiveBatches: []v1beta2.ActiveBatch{{
				Target:       targetName,
				BatchID:      "superseded-success-batch",
				Phase:        v1beta2.BatchPhaseAccumulating,
				HardDeadline: pastDeadline,
				Accumulated: []v1beta2.AccumulatedEntry{{
					From: sourceName, ImageDigest: sampleDigest, BuildPipelineRun: "previous-success", CapturedAt: now,
				}},
				Failed: []v1beta2.FailedEntry{{
					From: sourceName, BuildPipelineRun: "current-failure", Reason: "build failed", CapturedAt: now,
				}},
			}}},
		}
		c := batchFireClient(nudgeConfig)

		Expect(ProcessDueNudgeBatches(ctx, c, nudgeConfig)).To(Succeed())

		updated := &v1beta2.NudgeConfig{}
		Expect(c.Get(ctx, types.NamespacedName{Name: nudgeConfig.Name, Namespace: namespace}, updated)).To(Succeed())
		Expect(updated.Status.ActiveBatches[0].Phase).To(Equal(v1beta2.BatchPhaseFailed))
		Expect(updated.Status.ActiveBatches[0].Message).To(ContainSubstring("no eligible successful builds"))
		nudgePLR := &tektonv1.PipelineRun{}
		Expect(c.Get(ctx, types.NamespacedName{Name: BatchedNudgePipelineRunName("superseded-success-batch", 0), Namespace: namespace}, nudgePLR)).NotTo(Succeed())

		Expect(ProcessDueNudgeBatches(ctx, c, updated)).To(Succeed())
		Expect(c.Get(ctx, types.NamespacedName{Name: nudgeConfig.Name, Namespace: namespace}, updated)).To(Succeed())
		Expect(updated.Status.ActiveBatches[0].Phase).To(Equal(v1beta2.BatchPhaseFailed))
	})

	It("marks an all-failed partial batch as failed without creating a PipelineRun", func() {
		now := metav1.Now()
		pastFire := metav1.NewTime(now.Add(-time.Minute))
		partialPolicy := v1beta2.FailurePolicyProceedWithPartial
		nudgeConfig := &v1beta2.NudgeConfig{
			ObjectMeta: metav1.ObjectMeta{Name: v1beta2.NudgeConfigSingletonName, Namespace: namespace},
			Spec: v1beta2.NudgeConfigSpec{
				TargetConfig: []v1beta2.TargetConfig{{
					Target:      targetName,
					BatchPolicy: &v1beta2.BatchPolicy{FailurePolicy: &partialPolicy},
				}},
			},
			Status: v1beta2.NudgeConfigStatus{ActiveBatches: []v1beta2.ActiveBatch{{
				Target:       targetName,
				BatchID:      "all-failed-batch",
				Phase:        v1beta2.BatchPhaseAccumulating,
				FireAt:       &pastFire,
				HardDeadline: metav1.NewTime(now.Add(time.Hour)),
				Accumulated: []v1beta2.AccumulatedEntry{{
					From:                    sourceName,
					ImageDigest:             sampleDigest,
					BuildPipelineRun:        "failed-build-plr",
					CapturedAt:              now,
					BuildServiceAccountName: defaultSAName,
				}},
				Failed: []v1beta2.FailedEntry{{
					From:             sourceName,
					BuildPipelineRun: "failed-build-plr",
					Reason:           "build failed",
					CapturedAt:       now,
				}},
			}}},
		}
		c := batchFireClient(nudgeConfig)

		err := ProcessDueNudgeBatches(ctx, c, nudgeConfig)
		Expect(err).NotTo(HaveOccurred())

		updated := &v1beta2.NudgeConfig{}
		Expect(c.Get(ctx, types.NamespacedName{Name: nudgeConfig.Name, Namespace: namespace}, updated)).To(Succeed())
		Expect(updated.Status.ActiveBatches[0].Phase).To(Equal(v1beta2.BatchPhaseFailed))
		Expect(updated.Status.ActiveBatches[0].Message).To(ContainSubstring("no eligible successful builds"))
		nudgePLR := &tektonv1.PipelineRun{}
		Expect(c.Get(ctx, types.NamespacedName{Name: BatchedNudgePipelineRunName("all-failed-batch", 0), Namespace: namespace}, nudgePLR)).NotTo(Succeed())
	})

	It("force-fires an accumulating batch through spec.actions.forceFire", func() {
		buildPLR := buildPLRWithResults("force-fire-build-plr")
		now := metav1.Now()
		nudgeConfig := &v1beta2.NudgeConfig{
			ObjectMeta: metav1.ObjectMeta{
				Name:      v1beta2.NudgeConfigSingletonName,
				Namespace: namespace,
			},
			Spec: v1beta2.NudgeConfigSpec{
				TargetConfig: []v1beta2.TargetConfig{
					{Target: targetName, BatchPolicy: &v1beta2.BatchPolicy{}},
				},
				Actions: &v1beta2.Actions{
					ForceFire: &v1beta2.ForceFireAction{Target: targetName},
				},
			},
			Status: v1beta2.NudgeConfigStatus{
				ActiveBatches: []v1beta2.ActiveBatch{{
					Target:           targetName,
					BatchID:          "force-batch",
					Phase:            v1beta2.BatchPhaseAccumulating,
					CreatedAt:        now,
					HardDeadline:     metav1.NewTime(now.Add(time.Hour)),
					NudgePipelineRun: BatchedNudgePipelineRunName("force-batch", 0),
					Accumulated: []v1beta2.AccumulatedEntry{{
						From:                    sourceName,
						ImageDigest:             sampleDigest,
						BuildPipelineRun:        buildPLR.Name,
						CapturedAt:              now,
						BuildServiceAccountName: defaultSAName,
					}},
				}},
			},
		}
		c := batchFireClient(nudgeConfig, buildPLR)

		Expect(ProcessForceFireAction(ctx, c, nudgeConfig)).To(Succeed())

		updated := &v1beta2.NudgeConfig{}
		Expect(c.Get(ctx, types.NamespacedName{Name: nudgeConfig.Name, Namespace: namespace}, updated)).To(Succeed())
		Expect(updated.Status.ActiveBatches[0].Phase).To(Equal(v1beta2.BatchPhaseFiring))
	})

	It("force-fires a failed batch as a fresh manual delivery generation", func() {
		buildPLR := buildPLRWithResults("force-failed-build-plr")
		now := metav1.Now()
		batchID := "force-failed-batch"
		terminalName := BatchedNudgePipelineRunName(batchID, 3)
		terminal := &tektonv1.PipelineRun{ObjectMeta: metav1.ObjectMeta{
			Name: terminalName, Namespace: namespace,
			Labels:      map[string]string{tektonconsts.NudgeTypeLabel: tektonconsts.NudgePipelineRunTypeValue},
			Annotations: map[string]string{tektonconsts.NudgeBatchIDAnnotation: batchID},
		}}
		terminal.Status.MarkFailed(tektonv1.PipelineRunReasonFailed.String(), "failed")
		nudgeConfig := &v1beta2.NudgeConfig{
			ObjectMeta: metav1.ObjectMeta{Name: v1beta2.NudgeConfigSingletonName, Namespace: namespace},
			Spec:       v1beta2.NudgeConfigSpec{TargetConfig: []v1beta2.TargetConfig{{Target: targetName, BatchPolicy: &v1beta2.BatchPolicy{}}}, Actions: &v1beta2.Actions{ForceFire: &v1beta2.ForceFireAction{Target: targetName}}},
			Status: v1beta2.NudgeConfigStatus{ActiveBatches: []v1beta2.ActiveBatch{{
				Target: targetName, BatchID: batchID, Phase: v1beta2.BatchPhaseFailed, RetryCount: 3,
				CreatedAt: now, HardDeadline: metav1.NewTime(now.Add(time.Hour)), NudgePipelineRun: terminalName,
				Accumulated: []v1beta2.AccumulatedEntry{{From: sourceName, ImageDigest: sampleDigest, BuildPipelineRun: buildPLR.Name, CapturedAt: now, BuildServiceAccountName: defaultSAName}},
			}}},
		}
		c := batchFireClient(nudgeConfig, buildPLR, terminal)

		Expect(ProcessForceFireAction(ctx, c, nudgeConfig)).To(Succeed())
		updated := &v1beta2.NudgeConfig{}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(nudgeConfig), updated)).To(Succeed())
		Expect(updated.Status.ActiveBatches[0].RetryCount).To(Equal(int32(0)))
		Expect(updated.Status.ActiveBatches[0].ManualRecoveryGeneration).To(Equal(int32(1)))
		Expect(updated.Status.ActiveBatches[0].NudgePipelineRun).To(Equal(BatchedNudgePipelineRunNameForDelivery(batchID, 0, 1)))
		fresh := &tektonv1.PipelineRun{}
		Expect(c.Get(ctx, types.NamespacedName{Name: BatchedNudgePipelineRunNameForDelivery(batchID, 0, 1), Namespace: namespace}, fresh)).To(Succeed())

		// Replaying the still-persisted action simulates a controller restart before
		// the controller consumes it. It must reuse the selected delivery generation.
		Expect(ProcessForceFireAction(ctx, c, updated)).To(Succeed())
		replayed := &v1beta2.NudgeConfig{}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(nudgeConfig), replayed)).To(Succeed())
		Expect(replayed.Status.ActiveBatches[0].NudgePipelineRun).To(Equal(fresh.Name))
		nudgeRuns := &tektonv1.PipelineRunList{}
		Expect(c.List(ctx, nudgeRuns, client.InNamespace(namespace), client.MatchingLabels{tektonconsts.NudgeTypeLabel: tektonconsts.NudgePipelineRunTypeValue})).To(Succeed())
		Expect(nudgeRuns.Items).To(HaveLen(2))

		fresh.Status.MarkFailed(tektonv1.PipelineRunReasonFailed.String(), "failed")
		Expect(c.Status().Update(ctx, fresh)).To(Succeed())
		Expect(ProcessFiringNudgeBatches(ctx, c, replayed)).To(Succeed())
		afterRetry := &v1beta2.NudgeConfig{}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(nudgeConfig), afterRetry)).To(Succeed())
		Expect(afterRetry.Status.ActiveBatches[0].RetryCount).To(Equal(int32(1)))
		Expect(afterRetry.Status.ActiveBatches[0].NudgePipelineRun).To(Equal(BatchedNudgePipelineRunNameForDelivery(batchID, 1, 1)))
	})

	It("uses a different stable generation for each manual recovery", func() {
		buildPLR := buildPLRWithResults("second-force-failed-build-plr")
		now := metav1.Now()
		batchID := "second-force-failed-batch"
		previousName := BatchedNudgePipelineRunNameForDelivery(batchID, maxBatchNudgePLRRetries, 1)
		previous := &tektonv1.PipelineRun{ObjectMeta: metav1.ObjectMeta{
			Name: previousName, Namespace: namespace,
			Labels:      map[string]string{tektonconsts.NudgeTypeLabel: tektonconsts.NudgePipelineRunTypeValue},
			Annotations: map[string]string{tektonconsts.NudgeBatchIDAnnotation: batchID},
		}}
		previous.Status.MarkFailed(tektonv1.PipelineRunReasonFailed.String(), "failed")
		nudgeConfig := &v1beta2.NudgeConfig{
			ObjectMeta: metav1.ObjectMeta{Name: v1beta2.NudgeConfigSingletonName, Namespace: namespace},
			Spec:       v1beta2.NudgeConfigSpec{TargetConfig: []v1beta2.TargetConfig{{Target: targetName, BatchPolicy: &v1beta2.BatchPolicy{}}}, Actions: &v1beta2.Actions{ForceFire: &v1beta2.ForceFireAction{Target: targetName}}},
			Status: v1beta2.NudgeConfigStatus{ActiveBatches: []v1beta2.ActiveBatch{{
				Target: targetName, BatchID: batchID, Phase: v1beta2.BatchPhaseFailed, RetryCount: maxBatchNudgePLRRetries, ManualRecoveryGeneration: 1,
				CreatedAt: now, HardDeadline: metav1.NewTime(now.Add(time.Hour)), NudgePipelineRun: previousName,
				Accumulated: []v1beta2.AccumulatedEntry{{From: sourceName, ImageDigest: sampleDigest, BuildPipelineRun: buildPLR.Name, CapturedAt: now, BuildServiceAccountName: defaultSAName}},
			}}},
		}
		c := batchFireClient(nudgeConfig, buildPLR, previous)

		Expect(ProcessForceFireAction(ctx, c, nudgeConfig)).To(Succeed())
		updated := &v1beta2.NudgeConfig{}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(nudgeConfig), updated)).To(Succeed())
		batch := updated.Status.ActiveBatches[0]
		Expect(batch.ManualRecoveryGeneration).To(Equal(int32(2)))
		Expect(batch.RetryCount).To(Equal(int32(0)))
		Expect(batch.NudgePipelineRun).To(Equal(BatchedNudgePipelineRunNameForDelivery(batchID, 0, 2)))
	})

	It("fails an accepted force-fire action with no eligible successful sources", func() {
		now := metav1.Now()
		nudgeConfig := &v1beta2.NudgeConfig{
			ObjectMeta: metav1.ObjectMeta{Name: v1beta2.NudgeConfigSingletonName, Namespace: namespace},
			Spec: v1beta2.NudgeConfigSpec{Actions: &v1beta2.Actions{
				ForceFire: &v1beta2.ForceFireAction{Target: targetName},
			}},
			Status: v1beta2.NudgeConfigStatus{ActiveBatches: []v1beta2.ActiveBatch{{
				Target: targetName, BatchID: "force-empty-batch", Phase: v1beta2.BatchPhaseAccumulating,
				Accumulated: []v1beta2.AccumulatedEntry{{
					From: sourceName, ImageDigest: sampleDigest, BuildPipelineRun: "previous-success", CapturedAt: now,
				}},
				Failed: []v1beta2.FailedEntry{{
					From: sourceName, BuildPipelineRun: "current-failure", Reason: "build failed", CapturedAt: now,
				}},
			}}},
		}
		c := batchFireClient(nudgeConfig)

		Expect(ProcessForceFireAction(ctx, c, nudgeConfig)).To(Succeed())

		updated := &v1beta2.NudgeConfig{}
		Expect(c.Get(ctx, types.NamespacedName{Name: nudgeConfig.Name, Namespace: namespace}, updated)).To(Succeed())
		Expect(updated.Status.ActiveBatches[0].Phase).To(Equal(v1beta2.BatchPhaseFailed))
		Expect(updated.Status.ActiveBatches[0].Message).To(ContainSubstring("no eligible successful builds"))
		nudgePLR := &tektonv1.PipelineRun{}
		Expect(c.Get(ctx, types.NamespacedName{Name: BatchedNudgePipelineRunName("force-empty-batch", 0), Namespace: namespace}, nudgePLR)).NotTo(Succeed())
	})

	It("retries failed nudge PipelineRuns three times before failing the batch", func() {
		buildPLR := buildPLRWithResults("retry-build-plr")
		now := metav1.Now()
		plrName := BatchedNudgePipelineRunName("retry-batch", 0)
		failedPLR := &tektonv1.PipelineRun{
			ObjectMeta: metav1.ObjectMeta{Name: plrName, Namespace: namespace,
				Labels:      map[string]string{tektonconsts.NudgeTypeLabel: tektonconsts.NudgePipelineRunTypeValue},
				Annotations: map[string]string{tektonconsts.NudgeBatchIDAnnotation: "retry-batch"}},
			Status: tektonv1.PipelineRunStatus{
				PipelineRunStatusFields: tektonv1.PipelineRunStatusFields{CompletionTime: &now},
				Status: v1.Status{Conditions: v1.Conditions{{
					Type:   apis.ConditionSucceeded,
					Status: "False",
				}}},
			},
		}
		nudgeConfig := &v1beta2.NudgeConfig{
			ObjectMeta: metav1.ObjectMeta{Name: v1beta2.NudgeConfigSingletonName, Namespace: namespace},
			Spec: v1beta2.NudgeConfigSpec{
				TargetConfig: []v1beta2.TargetConfig{{Target: targetName, BatchPolicy: &v1beta2.BatchPolicy{}}},
			},
			Status: v1beta2.NudgeConfigStatus{
				ActiveBatches: []v1beta2.ActiveBatch{{
					Target:           targetName,
					BatchID:          "retry-batch",
					Phase:            v1beta2.BatchPhaseFiring,
					NudgePipelineRun: plrName,
					Accumulated: []v1beta2.AccumulatedEntry{{
						From:                    sourceName,
						ImageDigest:             sampleDigest,
						BuildPipelineRun:        buildPLR.Name,
						CapturedAt:              now,
						BuildServiceAccountName: defaultSAName,
					}},
				}},
			},
		}
		c := batchFireClient(nudgeConfig, buildPLR, failedPLR)

		Expect(ProcessFiringNudgeBatches(ctx, c, nudgeConfig)).To(Succeed())

		updated := &v1beta2.NudgeConfig{}
		Expect(c.Get(ctx, types.NamespacedName{Name: nudgeConfig.Name, Namespace: namespace}, updated)).To(Succeed())
		Expect(updated.Status.ActiveBatches[0].RetryCount).To(Equal(int32(1)))
		Expect(updated.Status.ActiveBatches[0].NudgePipelineRun).To(Equal(BatchedNudgePipelineRunName("retry-batch", 1)))

		for retryAttempt := int32(1); retryAttempt <= 3; retryAttempt++ {
			retryPLR := &tektonv1.PipelineRun{}
			Expect(c.Get(ctx, types.NamespacedName{
				Name:      BatchedNudgePipelineRunName("retry-batch", retryAttempt),
				Namespace: namespace,
			}, retryPLR)).To(Succeed())
			retryPLR.Status = tektonv1.PipelineRunStatus{
				PipelineRunStatusFields: tektonv1.PipelineRunStatusFields{CompletionTime: &now},
				Status: v1.Status{Conditions: v1.Conditions{{
					Type:   apis.ConditionSucceeded,
					Status: "False",
				}}},
			}
			Expect(c.Status().Update(ctx, retryPLR)).To(Succeed())

			Expect(ProcessFiringNudgeBatches(ctx, c, nudgeConfig)).To(Succeed())
			Expect(c.Get(ctx, types.NamespacedName{Name: nudgeConfig.Name, Namespace: namespace}, updated)).To(Succeed())

			if retryAttempt < 3 {
				Expect(updated.Status.ActiveBatches[0].Phase).To(Equal(v1beta2.BatchPhaseFiring))
				Expect(updated.Status.ActiveBatches[0].RetryCount).To(Equal(retryAttempt + 1))
				Expect(updated.Status.ActiveBatches[0].NudgePipelineRun).To(Equal(BatchedNudgePipelineRunName("retry-batch", retryAttempt+1)))
			} else {
				Expect(updated.Status.ActiveBatches[0].Phase).To(Equal(v1beta2.BatchPhaseFailed))
				Expect(updated.Status.ActiveBatches[0].RetryCount).To(Equal(int32(3)))
				Expect(updated.Status.ActiveBatches[0].Message).To(ContainSubstring("failed after 3 retries"))
			}
		}
	})

	It("completes a batch when its second retry succeeds", func() {
		now := metav1.Now()
		plrName := BatchedNudgePipelineRunName("retry-success", 2)
		succeededPLR := &tektonv1.PipelineRun{
			ObjectMeta: metav1.ObjectMeta{
				Name:      plrName,
				Namespace: namespace,
				Annotations: map[string]string{
					tektonconsts.NudgeBatchIDAnnotation: "retry-success",
				},
				Labels: map[string]string{tektonconsts.NudgeTypeLabel: tektonconsts.NudgePipelineRunTypeValue},
			},
			Status: tektonv1.PipelineRunStatus{
				PipelineRunStatusFields: tektonv1.PipelineRunStatusFields{CompletionTime: &now},
				Status: v1.Status{Conditions: v1.Conditions{{
					Type:   apis.ConditionSucceeded,
					Status: "True",
				}}},
			},
		}
		nudgeConfig := &v1beta2.NudgeConfig{
			ObjectMeta: metav1.ObjectMeta{Name: v1beta2.NudgeConfigSingletonName, Namespace: namespace},
			Status: v1beta2.NudgeConfigStatus{ActiveBatches: []v1beta2.ActiveBatch{{
				Target:           targetName,
				BatchID:          "retry-success",
				Phase:            v1beta2.BatchPhaseFiring,
				RetryCount:       2,
				NudgePipelineRun: plrName,
			}}},
		}
		c := batchFireClient(nudgeConfig, succeededPLR)

		Expect(ProcessFiringNudgeBatches(ctx, c, nudgeConfig)).To(Succeed())

		updated := &v1beta2.NudgeConfig{}
		Expect(c.Get(ctx, types.NamespacedName{Name: nudgeConfig.Name, Namespace: namespace}, updated)).To(Succeed())
		Expect(updated.Status.ActiveBatches[0].Phase).To(Equal(v1beta2.BatchPhaseCompleted))
		Expect(updated.Status.ActiveBatches[0].RetryCount).To(Equal(int32(2)))
	})

	It("retains a missing firing PipelineRun as an unknown outcome", func() {
		buildPLR := buildPLRWithResults("missing-plr-build")
		now := metav1.Now()
		batchID := "missing-plr-batch"
		nudgeConfig := &v1beta2.NudgeConfig{
			ObjectMeta: metav1.ObjectMeta{Name: v1beta2.NudgeConfigSingletonName, Namespace: namespace},
			Spec:       v1beta2.NudgeConfigSpec{TargetConfig: []v1beta2.TargetConfig{{Target: targetName, BatchPolicy: &v1beta2.BatchPolicy{}}}},
			Status: v1beta2.NudgeConfigStatus{ActiveBatches: []v1beta2.ActiveBatch{{
				Target: targetName, BatchID: batchID, Phase: v1beta2.BatchPhaseFiring,
				NudgePipelineRun: BatchedNudgePipelineRunName(batchID, 0),
				CreatedAt:        now, HardDeadline: metav1.NewTime(now.Add(time.Hour)),
				Accumulated: []v1beta2.AccumulatedEntry{{From: sourceName, ImageDigest: sampleDigest, BuildPipelineRun: buildPLR.Name, CapturedAt: now, BuildServiceAccountName: defaultSAName}},
			}}},
		}
		c := batchFireClient(nudgeConfig, buildPLR)

		Expect(ProcessFiringNudgeBatches(ctx, c, nudgeConfig)).To(Succeed())

		updated := &v1beta2.NudgeConfig{}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(nudgeConfig), updated)).To(Succeed())
		batch := updated.Status.ActiveBatches[0]
		Expect(batch.Phase).To(Equal(v1beta2.BatchPhaseFiring))
		Expect(batch.RetryCount).To(BeZero())
		Expect(batch.NudgePipelineRun).To(Equal(BatchedNudgePipelineRunName(batchID, 0)))
		Expect(batch.Message).To(ContainSubstring("outcome is unknown"))
	})

	It("fails a missing firing PipelineRun after the batch hard deadline", func() {
		buildPLR := buildPLRWithResults("expired-missing-plr-build")
		now := metav1.Now()
		batchID := "expired-missing-plr-batch"
		nudgeConfig := &v1beta2.NudgeConfig{
			ObjectMeta: metav1.ObjectMeta{Name: v1beta2.NudgeConfigSingletonName, Namespace: namespace},
			Status: v1beta2.NudgeConfigStatus{ActiveBatches: []v1beta2.ActiveBatch{{
				Target: targetName, BatchID: batchID, Phase: v1beta2.BatchPhaseFiring,
				NudgePipelineRun: BatchedNudgePipelineRunName(batchID, 0),
				CreatedAt:        metav1.NewTime(now.Add(-2 * time.Hour)),
				HardDeadline:     metav1.NewTime(now.Add(-time.Minute)),
				Accumulated:      []v1beta2.AccumulatedEntry{{From: sourceName, ImageDigest: sampleDigest, BuildPipelineRun: buildPLR.Name, CapturedAt: now, BuildServiceAccountName: defaultSAName}},
			}}},
		}
		c := batchFireClient(nudgeConfig, buildPLR)

		Expect(ProcessFiringNudgeBatches(ctx, c, nudgeConfig)).To(Succeed())

		updated := &v1beta2.NudgeConfig{}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(nudgeConfig), updated)).To(Succeed())
		batch := updated.Status.ActiveBatches[0]
		Expect(batch.Phase).To(Equal(v1beta2.BatchPhaseFailed))
		Expect(batch.RetryCount).To(BeZero())
		Expect(batch.Message).To(ContainSubstring("outcome remained unknown past the batch hard deadline"))
	})

	It("retains a missing firing PipelineRun as unknown without an authoritative reader", func() {
		buildPLR := buildPLRWithResults("missing-plr-no-reader-build")
		nudgeConfig := dueBatchNudgeConfig(buildPLR.Name)
		batch := &nudgeConfig.Status.ActiveBatches[0]
		batch.Phase = v1beta2.BatchPhaseFiring
		c := batchFireClient(nudgeConfig, buildPLR)

		Expect(ProcessFiringNudgeBatchesWithReader(ctx, c, nil, nudgeConfig)).To(Succeed())

		updated := &v1beta2.NudgeConfig{}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(nudgeConfig), updated)).To(Succeed())
		Expect(updated.Status.ActiveBatches[0].Phase).To(Equal(v1beta2.BatchPhaseFiring))
		Expect(updated.Status.ActiveBatches[0].Message).To(ContainSubstring("outcome is unknown"))
	})

	It("fails an all-failed batch with a deleted PipelineRun and continues processing later batches", func() {
		now := metav1.Now()
		completedName := BatchedNudgePipelineRunName("later-completed", 0)
		completedPLR := &tektonv1.PipelineRun{
			ObjectMeta: metav1.ObjectMeta{
				Name:        completedName,
				Namespace:   namespace,
				Annotations: map[string]string{tektonconsts.NudgeBatchIDAnnotation: "later-completed"},
				Labels:      map[string]string{tektonconsts.NudgeTypeLabel: tektonconsts.NudgePipelineRunTypeValue},
			},
			Status: tektonv1.PipelineRunStatus{
				PipelineRunStatusFields: tektonv1.PipelineRunStatusFields{CompletionTime: &now},
				Status:                  v1.Status{Conditions: v1.Conditions{{Type: apis.ConditionSucceeded, Status: "True"}}},
			},
		}
		nudgeConfig := &v1beta2.NudgeConfig{
			ObjectMeta: metav1.ObjectMeta{Name: v1beta2.NudgeConfigSingletonName, Namespace: namespace},
			Status: v1beta2.NudgeConfigStatus{ActiveBatches: []v1beta2.ActiveBatch{
				{
					Target: targetName, BatchID: "all-failed-deleted", Phase: v1beta2.BatchPhaseFiring,
					NudgePipelineRun: BatchedNudgePipelineRunName("all-failed-deleted", 0),
					Accumulated:      []v1beta2.AccumulatedEntry{{From: sourceName, ImageDigest: sampleDigest, BuildPipelineRun: "previous-success", CapturedAt: now}},
					Failed:           []v1beta2.FailedEntry{{From: sourceName, BuildPipelineRun: "current-failure", Reason: "build failed", CapturedAt: now}},
				},
				{Target: "later-target", BatchID: "later-completed", Phase: v1beta2.BatchPhaseFiring, NudgePipelineRun: completedName},
			}},
		}
		c := batchFireClient(nudgeConfig, completedPLR)

		Expect(ProcessFiringNudgeBatches(ctx, c, nudgeConfig)).To(Succeed())

		updated := &v1beta2.NudgeConfig{}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(nudgeConfig), updated)).To(Succeed())
		Expect(updated.Status.ActiveBatches[0].Phase).To(Equal(v1beta2.BatchPhaseFiring))
		Expect(updated.Status.ActiveBatches[0].Message).To(ContainSubstring("outcome is unknown"))
		Expect(updated.Status.ActiveBatches[0].RetryCount).To(BeZero())
		Expect(updated.Status.ActiveBatches[1].Phase).To(Equal(v1beta2.BatchPhaseCompleted))
	})

	It("retains a missing firing PipelineRun at the retry budget", func() {
		buildPLR := buildPLRWithResults("missing-plr-retry-limit-build")
		nudgeConfig := dueBatchNudgeConfig(buildPLR.Name)
		batch := &nudgeConfig.Status.ActiveBatches[0]
		batch.Phase = v1beta2.BatchPhaseFiring
		batch.RetryCount = maxBatchNudgePLRRetries

		c := batchFireClient(nudgeConfig, buildPLR)

		Expect(ProcessFiringNudgeBatches(ctx, c, nudgeConfig)).To(Succeed())

		updated := &v1beta2.NudgeConfig{}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(nudgeConfig), updated)).To(Succeed())
		batch = &updated.Status.ActiveBatches[0]
		Expect(batch.Phase).To(Equal(v1beta2.BatchPhaseFiring))
		Expect(batch.RetryCount).To(Equal(int32(maxBatchNudgePLRRetries)))
		Expect(batch.Message).To(ContainSubstring("outcome is unknown"))
	})

	It("returns a non-NotFound error while reading a firing PipelineRun", func() {
		buildPLR := buildPLRWithResults("firing-plr-read-error-build")
		nudgeConfig := dueBatchNudgeConfig(buildPLR.Name)
		batch := &nudgeConfig.Status.ActiveBatches[0]
		batch.Phase = v1beta2.BatchPhaseFiring
		base := batchFireClient(nudgeConfig, buildPLR)

		withWatch, ok := base.(client.WithWatch)
		Expect(ok).To(BeTrue(), "the fake client must support watches for the interceptor wrapper")
		readErr := errors.New("etcd unavailable")
		c := interceptor.NewClient(withWatch, interceptor.Funcs{
			Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, isPipelineRun := obj.(*tektonv1.PipelineRun); isPipelineRun && key.Name == batch.NudgePipelineRun {
					return readErr
				}
				return cl.Get(ctx, key, obj, opts...)
			},
		})

		Expect(ProcessFiringNudgeBatches(ctx, c, nudgeConfig)).To(MatchError(ContainSubstring("loading nudge PipelineRun")))
	})

	It("does not re-fire a missing PipelineRun", func() {
		buildPLR := buildPLRWithResults("missing-plr-refire-error-build")
		nudgeConfig := dueBatchNudgeConfig(buildPLR.Name)
		nudgeConfig.Status.ActiveBatches[0].Phase = v1beta2.BatchPhaseFiring
		base := batchFireClient(nudgeConfig, buildPLR)

		withWatch, ok := base.(client.WithWatch)
		Expect(ok).To(BeTrue(), "the fake client must support watches for the interceptor wrapper")
		componentErr := errors.New("component cache unavailable")
		c := interceptor.NewClient(withWatch, interceptor.Funcs{
			Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, isComponent := obj.(*applicationapiv1alpha1.Component); isComponent && key.Name == targetName {
					return componentErr
				}
				return cl.Get(ctx, key, obj, opts...)
			},
		})

		Expect(ProcessFiringNudgeBatches(ctx, c, nudgeConfig)).To(Succeed())
		updated := &v1beta2.NudgeConfig{}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(nudgeConfig), updated)).To(Succeed())
		Expect(updated.Status.ActiveBatches[0].Phase).To(Equal(v1beta2.BatchPhaseFiring))
		Expect(updated.Status.ActiveBatches[0].Message).To(ContainSubstring("outcome is unknown"))
	})

	It("returns an error when re-firing a failed PipelineRun fails", func() {
		buildPLR := buildPLRWithResults("failed-plr-refire-error-build")
		nudgeConfig := dueBatchNudgeConfig(buildPLR.Name)
		batch := &nudgeConfig.Status.ActiveBatches[0]
		batch.Phase = v1beta2.BatchPhaseFiring
		completedAt := metav1.Now()
		failedPLR := &tektonv1.PipelineRun{
			ObjectMeta: metav1.ObjectMeta{
				Name:        batch.NudgePipelineRun,
				Namespace:   namespace,
				Labels:      map[string]string{tektonconsts.NudgeTypeLabel: tektonconsts.NudgePipelineRunTypeValue},
				Annotations: map[string]string{tektonconsts.NudgeBatchIDAnnotation: batch.BatchID},
			},
			Status: tektonv1.PipelineRunStatus{
				PipelineRunStatusFields: tektonv1.PipelineRunStatusFields{CompletionTime: &completedAt},
				Status:                  v1.Status{Conditions: v1.Conditions{{Type: apis.ConditionSucceeded, Status: "False"}}},
			},
		}
		base := batchFireClient(nudgeConfig, buildPLR, failedPLR)

		withWatch, ok := base.(client.WithWatch)
		Expect(ok).To(BeTrue(), "the fake client must support watches for the interceptor wrapper")
		componentErr := errors.New("component cache unavailable")
		c := interceptor.NewClient(withWatch, interceptor.Funcs{
			Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, isComponent := obj.(*applicationapiv1alpha1.Component); isComponent && key.Name == targetName {
					return componentErr
				}
				return cl.Get(ctx, key, obj, opts...)
			},
		})

		Expect(ProcessFiringNudgeBatches(ctx, c, nudgeConfig)).To(Succeed())
		updated := &v1beta2.NudgeConfig{}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(nudgeConfig), updated)).To(Succeed())
		Expect(updated.Status.ActiveBatches[0].Phase).To(Equal(v1beta2.BatchPhaseFailed))
		Expect(updated.Status.ActiveBatches[0].RetryCount).To(Equal(int32(1)))
	})

	It("does not redirect a missing PipelineRun to a later retry", func() {
		buildPLR := buildPLRWithResults("adopt-retry-build")
		now := metav1.Now()
		batchID := "adopt-retry-batch"
		retryName := BatchedNudgePipelineRunName(batchID, 1)
		nudgeConfig := &v1beta2.NudgeConfig{
			ObjectMeta: metav1.ObjectMeta{Name: v1beta2.NudgeConfigSingletonName, Namespace: namespace},
			Spec:       v1beta2.NudgeConfigSpec{TargetConfig: []v1beta2.TargetConfig{{Target: targetName, BatchPolicy: &v1beta2.BatchPolicy{}}}},
			Status: v1beta2.NudgeConfigStatus{ActiveBatches: []v1beta2.ActiveBatch{{
				Target: targetName, BatchID: batchID, Phase: v1beta2.BatchPhaseFiring,
				NudgePipelineRun: BatchedNudgePipelineRunName(batchID, 0),
				CreatedAt:        now, HardDeadline: metav1.NewTime(now.Add(time.Hour)),
				Accumulated: []v1beta2.AccumulatedEntry{{From: sourceName, ImageDigest: sampleDigest, BuildPipelineRun: buildPLR.Name, CapturedAt: now, BuildServiceAccountName: defaultSAName}},
			}}},
		}
		retryPLR := &tektonv1.PipelineRun{ObjectMeta: metav1.ObjectMeta{Name: retryName, Namespace: namespace}}
		c := batchFireClient(nudgeConfig, buildPLR, retryPLR)

		Expect(ProcessFiringNudgeBatches(ctx, c, nudgeConfig)).To(Succeed())

		updated := &v1beta2.NudgeConfig{}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(nudgeConfig), updated)).To(Succeed())
		batch := updated.Status.ActiveBatches[0]
		Expect(batch.Phase).To(Equal(v1beta2.BatchPhaseFiring))
		Expect(batch.RetryCount).To(BeZero())
		Expect(batch.NudgePipelineRun).To(Equal(BatchedNudgePipelineRunName(batchID, 0)))
		Expect(batch.Message).To(ContainSubstring("outcome is unknown"))
	})
})

// ADR 0072 Phase 2 happy path: accumulate builds, fire aggregated Renovate PLR, complete on PLR success.
var _ = Describe("Nudge batch Phase 2 happy path (ADR 0072)", func() {
	const (
		happyNamespace = "happy-path-ns"
		happyTarget    = "nudge-target"
	)

	type buildFixture struct {
		sourceName string
		plrName    string
		digest     string
	}

	builds := []buildFixture{
		{sourceName: "nudge-source-a", plrName: "build-plr-a", digest: "sha256:aaa"},
		{sourceName: "nudge-source-b", plrName: "build-plr-b", digest: "sha256:bbb"},
		{sourceName: "nudge-source-c", plrName: "build-plr-c", digest: "sha256:ccc"},
	}

	happyPathScheme := func() *runtime.Scheme {
		s := runtime.NewScheme()
		Expect(v1beta2.AddToScheme(s)).To(Succeed())
		Expect(konfluxv1beta2.AddToScheme(s)).To(Succeed())
		Expect(tektonv1.AddToScheme(s)).To(Succeed())
		Expect(corev1.AddToScheme(s)).To(Succeed())
		Expect(applicationapiv1alpha1.AddToScheme(s)).To(Succeed())
		Expect(pacv1alpha1.AddToScheme(s)).To(Succeed())
		return s
	}

	happyPathClient := func(nc *v1beta2.NudgeConfig, buildPLRs ...*tektonv1.PipelineRun) client.Client {
		dockerConfigBytes, err := json.Marshal(dockerConfigJSON{
			Auths: map[string]repositoryConfigAuth{
				"quay.io/org/source": {Username: "quay-user", Password: "quay-pass"},
			},
		})
		Expect(err).NotTo(HaveOccurred())

		objects := []client.Object{
			nc,
			&corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "docker-secret", Namespace: happyNamespace},
				Type:       corev1.SecretTypeDockerConfigJson,
				Data:       map[string][]byte{corev1.DockerConfigJsonKey: dockerConfigBytes},
			},
			&corev1.ServiceAccount{
				ObjectMeta: metav1.ObjectMeta{Name: tektonconsts.DefaultPipelineServiceAccount, Namespace: happyNamespace},
				Secrets:    []corev1.ObjectReference{{Name: "docker-secret"}},
			},
			&corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "scm-github-secret", Namespace: happyNamespace},
				Type:       corev1.SecretTypeBasicAuth,
				Data: map[string][]byte{
					corev1.BasicAuthUsernameKey: []byte("bot-user"),
					corev1.BasicAuthPasswordKey: []byte("ghp_secret-token"),
				},
			},
			&pacv1alpha1.Repository{
				ObjectMeta: metav1.ObjectMeta{Name: "downstream-repo", Namespace: happyNamespace},
				Spec: pacv1alpha1.RepositorySpec{
					URL: "https://github.com/org/downstream",
					GitProvider: &pacv1alpha1.GitProvider{
						Secret: &pacv1alpha1.Secret{Name: "scm-github-secret"},
					},
				},
			},
			&applicationapiv1alpha1.Component{
				ObjectMeta: metav1.ObjectMeta{Name: happyTarget, Namespace: happyNamespace},
				Spec: applicationapiv1alpha1.ComponentSpec{
					Application:   "test-app",
					ComponentName: happyTarget,
					Source: applicationapiv1alpha1.ComponentSource{
						ComponentSourceUnion: applicationapiv1alpha1.ComponentSourceUnion{
							GitSource: &applicationapiv1alpha1.GitSource{
								URL:      "https://github.com/org/downstream",
								Revision: "main",
							},
						},
					},
				},
			},
		}

		for _, b := range builds {
			objects = append(objects, &applicationapiv1alpha1.Component{
				ObjectMeta: metav1.ObjectMeta{Name: b.sourceName, Namespace: happyNamespace},
				Spec: applicationapiv1alpha1.ComponentSpec{
					Application:    "test-app",
					ComponentName:  b.sourceName,
					ContainerImage: "quay.io/org/source:latest",
				},
			})
		}
		for _, plr := range buildPLRs {
			objects = append(objects, plr)
		}

		return fake.NewClientBuilder().
			WithScheme(happyPathScheme()).
			WithStatusSubresource(&v1beta2.NudgeConfig{}, &tektonv1.PipelineRun{}).
			WithObjects(objects...).
			Build()
	}

	newNudgeConfig := func() *v1beta2.NudgeConfig {
		debounce := metav1.Duration{Duration: time.Minute}
		maxWait := metav1.Duration{Duration: 2 * time.Hour}
		return &v1beta2.NudgeConfig{
			ObjectMeta: metav1.ObjectMeta{
				Name:      v1beta2.NudgeConfigSingletonName,
				Namespace: happyNamespace,
			},
			Spec: v1beta2.NudgeConfigSpec{
				BatchDefaults: &v1beta2.BatchDefaults{
					DebounceTimeout: &debounce,
					MaxWaitTime:     &maxWait,
				},
				TargetConfig: []v1beta2.TargetConfig{
					{Target: happyTarget, BatchPolicy: &v1beta2.BatchPolicy{}},
				},
			},
		}
	}

	buildPLRWithSA := func(name string) *tektonv1.PipelineRun {
		return &tektonv1.PipelineRun{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: happyNamespace},
			Spec: tektonv1.PipelineRunSpec{
				TaskRunTemplate: tektonv1.PipelineTaskRunTemplate{
					ServiceAccountName: tektonconsts.DefaultPipelineServiceAccount,
				},
			},
		}
	}

	buildResultFor := func(sourceName, digest string) *NudgeBuildResult {
		return &NudgeBuildResult{
			SourceComponentName:  sourceName,
			Digest:               digest,
			BuiltImageRepository: "quay.io/org/source",
			BuiltImageTag:        "latest",
			FileMatches:          tektonconsts.DefaultNudgeFiles,
		}
	}

	advanceDebounce := func(c client.Client, nc *v1beta2.NudgeConfig) {
		key := types.NamespacedName{Name: nc.Name, Namespace: nc.Namespace}
		Expect(retry.RetryOnConflict(retry.DefaultBackoff, func() error {
			latest := &v1beta2.NudgeConfig{}
			if err := c.Get(ctx, key, latest); err != nil {
				return err
			}
			if len(latest.Status.ActiveBatches) != 1 {
				return fmt.Errorf("expected one active batch, got %d", len(latest.Status.ActiveBatches))
			}
			original := latest.DeepCopy()
			past := metav1.NewTime(time.Now().Add(-time.Minute))
			latest.Status.ActiveBatches[0].FireAt = &past
			return c.Status().Patch(ctx, latest, client.MergeFrom(original))
		})).To(Succeed())
	}

	It("should run create → accumulate → debounce → PLR → success → Completed", func() {
		nc := newNudgeConfig()
		var plrs []*tektonv1.PipelineRun
		for _, b := range builds {
			plrs = append(plrs, buildPLRWithSA(b.plrName))
		}
		c := happyPathClient(nc, plrs...)

		for i, b := range builds {
			Expect(RecordBuildForBatchedNudge(ctx, c, nc, happyTarget, plrs[i], buildResultFor(b.sourceName, b.digest))).To(Succeed())
		}

		accumulating := &v1beta2.NudgeConfig{}
		Expect(c.Get(ctx, types.NamespacedName{Name: nc.Name, Namespace: happyNamespace}, accumulating)).To(Succeed())
		Expect(accumulating.Status.ActiveBatches).To(HaveLen(1))
		batch := accumulating.Status.ActiveBatches[0]
		Expect(batch.Phase).To(Equal(v1beta2.BatchPhaseAccumulating))
		Expect(batch.Accumulated).To(HaveLen(3))
		Expect(batch.FireAt).NotTo(BeNil())
		Expect(batch.BatchID).NotTo(BeEmpty())
		for i, entry := range batch.Accumulated {
			Expect(entry.From).To(Equal(builds[i].sourceName))
			Expect(entry.ImageDigest).To(Equal(builds[i].digest))
			Expect(entry.BuildPipelineRun).To(Equal(builds[i].plrName))
		}

		advanceDebounce(c, nc)

		err := ProcessDueNudgeBatches(ctx, c, nc)
		Expect(err).NotTo(HaveOccurred())

		firing := &v1beta2.NudgeConfig{}
		Expect(c.Get(ctx, types.NamespacedName{Name: nc.Name, Namespace: happyNamespace}, firing)).To(Succeed())
		Expect(firing.Status.ActiveBatches[0].Phase).To(Equal(v1beta2.BatchPhaseFiring))
		plrName := firing.Status.ActiveBatches[0].NudgePipelineRun
		Expect(plrName).To(Equal(BatchedNudgePipelineRunName(batch.BatchID, 0)))

		nudgePLR := &tektonv1.PipelineRun{}
		Expect(c.Get(ctx, types.NamespacedName{Name: plrName, Namespace: happyNamespace}, nudgePLR)).To(Succeed())
		Expect(nudgePLR.Annotations[tektonconsts.NudgeBatchIDAnnotation]).To(Equal(batch.BatchID))
		Expect(nudgePLR.Annotations[tektonconsts.NudgedComponentsAnnotation]).To(Equal(happyTarget))

		var digestMap map[string]string
		Expect(json.Unmarshal([]byte(nudgePLR.Annotations[tektonconsts.NudgingDigestsAnnotation]), &digestMap)).To(Succeed())
		for _, b := range builds {
			Expect(digestMap[b.sourceName]).To(Equal(b.digest))
		}

		nudgePLR.Status.MarkSucceeded(tektonv1.PipelineRunReasonCompleted.String(), "done")
		Expect(c.Status().Update(ctx, nudgePLR)).To(Succeed())

		Expect(ProcessFiringNudgeBatches(ctx, c, nc)).To(Succeed())

		completed := &v1beta2.NudgeConfig{}
		Expect(c.Get(ctx, types.NamespacedName{Name: nc.Name, Namespace: happyNamespace}, completed)).To(Succeed())
		Expect(completed.Status.ActiveBatches[0].Phase).To(Equal(v1beta2.BatchPhaseCompleted))
		Expect(completed.Status.ActiveBatches[0].NudgePipelineRun).To(Equal(plrName))
		Expect(completed.Status.ActiveBatches[0].Message).To(ContainSubstring("succeeded"))

		// Completed batches past the 24h TTL are pruned on the next pass.
		key := types.NamespacedName{Name: nc.Name, Namespace: happyNamespace}
		Expect(retry.RetryOnConflict(retry.DefaultBackoff, func() error {
			latest := &v1beta2.NudgeConfig{}
			if err := c.Get(ctx, key, latest); err != nil {
				return err
			}
			original := latest.DeepCopy()
			expired := metav1.NewTime(time.Now().Add(-25 * time.Hour))
			latest.Status.ActiveBatches[0].CompletedAt = &expired
			return c.Status().Patch(ctx, latest, client.MergeFrom(original))
		})).To(Succeed())
		Expect(PruneCompletedBatches(ctx, c, nc)).To(Succeed())

		pruned := &v1beta2.NudgeConfig{}
		Expect(c.Get(ctx, key, pruned)).To(Succeed())
		Expect(pruned.Status.ActiveBatches).To(BeEmpty())
	})
})
