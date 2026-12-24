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
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	knativeapis "knative.dev/pkg/apis"
	knativev1 "knative.dev/pkg/apis/duck/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

var _ = Describe("Nudge batch client operations", func() {
	const (
		namespace = "test-ns"
		target    = "nudge-target"
		source    = "nudge-source"
	)

	var (
		scheme      *runtime.Scheme
		nudgeConfig *v1beta2.NudgeConfig
		buildPLR    *tektonv1.PipelineRun
		buildResult *NudgeBuildResult
	)

	BeforeEach(func() {
		scheme = runtime.NewScheme()
		Expect(v1beta2.AddToScheme(scheme)).To(Succeed())
		Expect(konfluxv1beta2.AddToScheme(scheme)).To(Succeed())
		Expect(tektonv1.AddToScheme(scheme)).To(Succeed())

		nudgeConfig = &v1beta2.NudgeConfig{
			ObjectMeta: metav1.ObjectMeta{
				Name:      v1beta2.NudgeConfigSingletonName,
				Namespace: namespace,
			},
			Spec: v1beta2.NudgeConfigSpec{
				TargetConfig: []v1beta2.TargetConfig{
					{Target: target, BatchPolicy: &v1beta2.BatchPolicy{}},
				},
			},
		}
		buildPLR = &tektonv1.PipelineRun{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "nudge-batch-build-plr",
				Namespace: namespace,
			},
		}
		buildResult = &NudgeBuildResult{
			SourceComponentName:      source,
			Digest:                   "sha256:abc",
			BuiltImageRepository:     "registry.example/ns/source",
			BuiltImageTag:            "latest",
			DistributionRepositories: []string{"registry.redhat.io/rhel10/example"},
		}
	})

	newClient := func(objects ...client.Object) client.Client {
		builder := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&v1beta2.NudgeConfig{})
		if len(objects) > 0 {
			builder = builder.WithObjects(objects...)
		}
		return builder.Build()
	}

	Context("When recording builds for batched targets", func() {
		It("should require a build result", func() {
			c := newClient(nudgeConfig)
			err := RecordBuildForBatchedNudge(ctx, c, nudgeConfig, target, buildPLR, nil)
			Expect(err).To(MatchError(ContainSubstring("build result is required")))
		})

		It("should create an accumulating batch on the NudgeConfig status", func() {
			c := newClient(nudgeConfig, buildPLR)
			Expect(RecordBuildForBatchedNudge(ctx, c, nudgeConfig, target, buildPLR, buildResult)).To(Succeed())

			updated := &v1beta2.NudgeConfig{}
			Expect(c.Get(ctx, types.NamespacedName{Name: nudgeConfig.Name, Namespace: namespace}, updated)).To(Succeed())
			// Old Completed batch replaced by new Accumulating batch.
			Expect(updated.Status.ActiveBatches).To(HaveLen(1))
			Expect(updated.Status.ActiveBatches[0].Target).To(Equal(target))
			Expect(updated.Status.ActiveBatches[0].Phase).To(Equal(v1beta2.BatchPhaseAccumulating))
			batch := updated.Status.ActiveBatches[0]
			Expect(batch.NudgePipelineRun).To(Equal(BatchedNudgePipelineRunName(batch.BatchID, 0)))
			Expect(batch.BatchID).To(MatchRegexp(`^` + target + `_\d+$`))
			Expect(batch.Accumulated).To(HaveLen(1))
			entry := batch.Accumulated[0]
			Expect(entry.BuildPipelineRun).To(Equal(buildPLR.Name))
			Expect(entry.BuiltImageRepository).To(Equal(buildResult.BuiltImageRepository))
			Expect(entry.DistributionRepositories).To(Equal(buildResult.DistributionRepositories))
			Expect(entry.BuildPipelineRunUID).To(Equal(string(buildPLR.UID)))
			Expect(entry.BuildServiceAccountName).To(Equal(buildPLR.Spec.TaskRunTemplate.ServiceAccountName))
		})

		It("should be idempotent when the same build PipelineRun is recorded twice", func() {
			c := newClient(nudgeConfig, buildPLR)
			Expect(RecordBuildForBatchedNudge(ctx, c, nudgeConfig, target, buildPLR, buildResult)).To(Succeed())
			Expect(RecordBuildForBatchedNudge(ctx, c, nudgeConfig, target, buildPLR, buildResult)).To(Succeed())

			updated := &v1beta2.NudgeConfig{}
			Expect(c.Get(ctx, types.NamespacedName{Name: nudgeConfig.Name, Namespace: namespace}, updated)).To(Succeed())
			Expect(updated.Status.ActiveBatches[0].Accumulated).To(HaveLen(1))
		})

		It("keeps a firing batch payload unchanged when a newer build arrives", func() {
			now := metav1.Now()
			nudgeConfig.Status.ActiveBatches = []v1beta2.ActiveBatch{{
				Target:           target,
				BatchID:          "retry-payload",
				Phase:            v1beta2.BatchPhaseFiring,
				NudgePipelineRun: BatchedNudgePipelineRunName("retry-payload", 0),
				Accumulated: []v1beta2.AccumulatedEntry{{
					From:             source,
					ImageDigest:      buildResult.Digest,
					BuildPipelineRun: buildPLR.Name,
					CapturedAt:       now,
				}},
			}}
			newerBuild := buildPLR.DeepCopy()
			newerBuild.Name = "nudge-batch-newer-build"
			newerResult := &NudgeBuildResult{SourceComponentName: "newer-source", Digest: "sha256:newer"}
			c := newClient(nudgeConfig, buildPLR, newerBuild)

			Expect(RecordBuildForBatchedNudge(ctx, c, nudgeConfig, target, newerBuild, newerResult)).To(Succeed())

			updated := &v1beta2.NudgeConfig{}
			Expect(c.Get(ctx, types.NamespacedName{Name: nudgeConfig.Name, Namespace: namespace}, updated)).To(Succeed())
			Expect(updated.Status.ActiveBatches).To(HaveLen(2))
			Expect(updated.Status.ActiveBatches[0].Phase).To(Equal(v1beta2.BatchPhaseFiring))
			Expect(updated.Status.ActiveBatches[0].Accumulated).To(HaveLen(1))
			original := updated.Status.ActiveBatches[0].Accumulated[0]
			Expect(original.From).To(Equal(source))
			Expect(original.ImageDigest).To(Equal(buildResult.Digest))
			Expect(original.BuildPipelineRun).To(Equal(buildPLR.Name))
			Expect(updated.Status.ActiveBatches[1].Phase).To(Equal(v1beta2.BatchPhaseAccumulating))
			Expect(updated.Status.ActiveBatches[1].Accumulated).To(HaveLen(1))
			Expect(updated.Status.ActiveBatches[1].Accumulated[0].From).To(Equal("newer-source"))
		})

		It("should append a second source build to the same accumulating batch", func() {
			otherSource := "other-nudge-source"
			otherPLR := &tektonv1.PipelineRun{
				ObjectMeta: metav1.ObjectMeta{Name: "other-batch-build-plr", Namespace: namespace},
			}
			otherResult := &NudgeBuildResult{
				SourceComponentName: otherSource,
				Digest:              "sha256:def",
			}

			c := newClient(nudgeConfig, buildPLR, otherPLR)
			Expect(RecordBuildForBatchedNudge(ctx, c, nudgeConfig, target, buildPLR, buildResult)).To(Succeed())
			Expect(RecordBuildForBatchedNudge(ctx, c, nudgeConfig, target, otherPLR, otherResult)).To(Succeed())

			updated := &v1beta2.NudgeConfig{}
			Expect(c.Get(ctx, types.NamespacedName{Name: nudgeConfig.Name, Namespace: namespace}, updated)).To(Succeed())
			Expect(updated.Status.ActiveBatches).To(HaveLen(1))
			batch := updated.Status.ActiveBatches[0]
			Expect(batch.Accumulated).To(HaveLen(2))
			Expect(batch.Accumulated[0].From).To(Equal(source))
			Expect(batch.Accumulated[1].From).To(Equal(otherSource))
		})

		It("should reset fireAt on each new build without changing hardDeadline or batch identity", func() {
			debounce := metav1.Duration{Duration: 10 * time.Minute}
			maxWait := metav1.Duration{Duration: 2 * time.Hour}
			nudgeConfig.Spec.BatchDefaults = &v1beta2.BatchDefaults{
				DebounceTimeout: &debounce,
				MaxWaitTime:     &maxWait,
			}

			secondPLR := &tektonv1.PipelineRun{
				ObjectMeta: metav1.ObjectMeta{Name: "debounce-reset-build-plr", Namespace: namespace},
			}
			secondResult := &NudgeBuildResult{
				SourceComponentName: "second-source",
				Digest:              "sha256:second",
			}

			c := newClient(nudgeConfig, buildPLR, secondPLR)
			Expect(RecordBuildForBatchedNudge(ctx, c, nudgeConfig, target, buildPLR, buildResult)).To(Succeed())

			afterFirst := &v1beta2.NudgeConfig{}
			Expect(c.Get(ctx, types.NamespacedName{Name: nudgeConfig.Name, Namespace: namespace}, afterFirst)).To(Succeed())
			firstBatch := afterFirst.Status.ActiveBatches[0]
			firstFireAt := firstBatch.FireAt.Time
			firstHardDeadline := firstBatch.HardDeadline.Time
			firstBatchID := firstBatch.BatchID
			firstCreatedAt := firstBatch.CreatedAt.Time

			time.Sleep(1100 * time.Millisecond)

			Expect(RecordBuildForBatchedNudge(ctx, c, nudgeConfig, target, secondPLR, secondResult)).To(Succeed())

			afterSecond := &v1beta2.NudgeConfig{}
			Expect(c.Get(ctx, types.NamespacedName{Name: nudgeConfig.Name, Namespace: namespace}, afterSecond)).To(Succeed())
			secondBatch := afterSecond.Status.ActiveBatches[0]
			Expect(secondBatch.BatchID).To(Equal(firstBatchID))
			Expect(secondBatch.CreatedAt.Time).To(Equal(firstCreatedAt))
			Expect(secondBatch.HardDeadline.Time).To(Equal(firstHardDeadline))
			Expect(secondBatch.FireAt.Time).To(BeTemporally(">", firstFireAt))
		})

		It("should resume accumulating when a previously failed source build succeeds", func() {
			c := newClient(nudgeConfig, buildPLR)
			Expect(RecordFailedBuildForBatchedNudge(ctx, c, nudgeConfig, target, source, buildPLR, "task failed")).To(Succeed())
			Expect(SyncBatchBlockedCondition(ctx, c, nudgeConfig)).To(Succeed())

			updated := &v1beta2.NudgeConfig{}
			Expect(c.Get(ctx, types.NamespacedName{Name: nudgeConfig.Name, Namespace: namespace}, updated)).To(Succeed())
			Expect(updated.Status.ActiveBatches[0].Phase).To(Equal(v1beta2.BatchPhaseBlocked))

			Expect(RecordBuildForBatchedNudge(ctx, c, nudgeConfig, target, buildPLR, buildResult)).To(Succeed())
			Expect(SyncBatchBlockedCondition(ctx, c, nudgeConfig)).To(Succeed())

			Expect(c.Get(ctx, types.NamespacedName{Name: nudgeConfig.Name, Namespace: namespace}, updated)).To(Succeed())
			Expect(updated.Status.ActiveBatches[0].Phase).To(Equal(v1beta2.BatchPhaseAccumulating))
			Expect(updated.Status.ActiveBatches[0].Failed).To(BeEmpty())
			Expect(updated.Status.ActiveBatches[0].Accumulated).To(HaveLen(1))
		})

		It("should replace the accumulated entry when the same source component rebuilds", func() {
			retryPLR := &tektonv1.PipelineRun{
				ObjectMeta: metav1.ObjectMeta{Name: "nudge-batch-build-retry", Namespace: namespace},
			}
			c := newClient(nudgeConfig, buildPLR, retryPLR)
			Expect(RecordBuildForBatchedNudge(ctx, c, nudgeConfig, target, buildPLR, buildResult)).To(Succeed())

			updatedDigest := &NudgeBuildResult{
				SourceComponentName: source,
				Digest:              "sha256:def",
			}
			Expect(RecordBuildForBatchedNudge(ctx, c, nudgeConfig, target, retryPLR, updatedDigest)).To(Succeed())

			updated := &v1beta2.NudgeConfig{}
			Expect(c.Get(ctx, types.NamespacedName{Name: nudgeConfig.Name, Namespace: namespace}, updated)).To(Succeed())
			Expect(updated.Status.ActiveBatches[0].Accumulated).To(HaveLen(1))
			Expect(updated.Status.ActiveBatches[0].Accumulated[0].ImageDigest).To(Equal("sha256:def"))
			Expect(updated.Status.ActiveBatches[0].Accumulated[0].BuildPipelineRun).To(Equal(retryPLR.Name))
		})

		It("should block the batch when a source build fails under Block policy", func() {
			c := newClient(nudgeConfig, buildPLR)
			Expect(RecordFailedBuildForBatchedNudge(ctx, c, nudgeConfig, target, source, buildPLR, "task failed")).To(Succeed())
			Expect(SyncBatchBlockedCondition(ctx, c, nudgeConfig)).To(Succeed())

			updated := &v1beta2.NudgeConfig{}
			Expect(c.Get(ctx, types.NamespacedName{Name: nudgeConfig.Name, Namespace: namespace}, updated)).To(Succeed())
			Expect(updated.Status.ActiveBatches[0].Phase).To(Equal(v1beta2.BatchPhaseBlocked))
			Expect(updated.Status.ActiveBatches[0].Failed).To(HaveLen(1))
			Expect(updated.Status.ActiveBatches[0].FireAt).To(BeNil())
		})

		It("should schedule a partial batch when the first source build fails", func() {
			defaultPolicy := v1beta2.FailurePolicyBlock
			targetPolicy := v1beta2.FailurePolicyProceedWithPartial
			nudgeConfig.Spec.BatchDefaults = &v1beta2.BatchDefaults{FailurePolicy: &defaultPolicy}
			nudgeConfig.Spec.TargetConfig[0].BatchPolicy.FailurePolicy = &targetPolicy
			c := newClient(nudgeConfig, buildPLR)

			Expect(RecordFailedBuildForBatchedNudge(ctx, c, nudgeConfig, target, source, buildPLR, "task failed")).To(Succeed())

			updated := &v1beta2.NudgeConfig{}
			Expect(c.Get(ctx, types.NamespacedName{Name: nudgeConfig.Name, Namespace: namespace}, updated)).To(Succeed())
			batch := updated.Status.ActiveBatches[0]
			Expect(batch.Phase).To(Equal(v1beta2.BatchPhaseAccumulating))
			Expect(batch.Accumulated).To(BeEmpty())
			Expect(batch.Failed).To(HaveLen(1))
			Expect(batch.FireAt).NotTo(BeNil())
			Expect(batch.HardDeadline.Time).To(BeTemporally(">", batch.CreatedAt.Time))
		})

		It("should exclude a failed source and restore it after a successful repair", func() {
			partialPolicy := v1beta2.FailurePolicyProceedWithPartial
			nudgeConfig.Spec.TargetConfig[0].BatchPolicy.FailurePolicy = &partialPolicy
			c := newClient(nudgeConfig, buildPLR)

			Expect(RecordBuildForBatchedNudge(ctx, c, nudgeConfig, target, buildPLR, buildResult)).To(Succeed())
			Expect(RecordFailedBuildForBatchedNudge(ctx, c, nudgeConfig, target, source, buildPLR, "task failed")).To(Succeed())

			updated := &v1beta2.NudgeConfig{}
			Expect(c.Get(ctx, types.NamespacedName{Name: nudgeConfig.Name, Namespace: namespace}, updated)).To(Succeed())
			Expect(updated.Status.ActiveBatches[0].Phase).To(Equal(v1beta2.BatchPhaseAccumulating))
			Expect(updated.Status.ActiveBatches[0].Accumulated).To(BeEmpty())
			Expect(updated.Status.ActiveBatches[0].Failed).To(HaveLen(1))

			Expect(RecordBuildForBatchedNudge(ctx, c, nudgeConfig, target, buildPLR, buildResult)).To(Succeed())
			Expect(c.Get(ctx, types.NamespacedName{Name: nudgeConfig.Name, Namespace: namespace}, updated)).To(Succeed())
			Expect(updated.Status.ActiveBatches[0].Accumulated).To(HaveLen(1))
			Expect(updated.Status.ActiveBatches[0].Failed).To(BeEmpty())
		})

		It("should default the failure reason when none is provided", func() {
			c := newClient(nudgeConfig, buildPLR)
			Expect(RecordFailedBuildForBatchedNudge(ctx, c, nudgeConfig, target, source, buildPLR, "")).To(Succeed())

			updated := &v1beta2.NudgeConfig{}
			Expect(c.Get(ctx, types.NamespacedName{Name: nudgeConfig.Name, Namespace: namespace}, updated)).To(Succeed())
			Expect(updated.Status.ActiveBatches[0].Failed[0].Reason).To(Equal("build pipeline failed"))
		})

		It("should no-op when the same failed build is recorded again", func() {
			c := newClient(nudgeConfig, buildPLR)
			reason := "task failed"
			Expect(RecordFailedBuildForBatchedNudge(ctx, c, nudgeConfig, target, source, buildPLR, reason)).To(Succeed())
			Expect(RecordFailedBuildForBatchedNudge(ctx, c, nudgeConfig, target, source, buildPLR, reason)).To(Succeed())

			updated := &v1beta2.NudgeConfig{}
			Expect(c.Get(ctx, types.NamespacedName{Name: nudgeConfig.Name, Namespace: namespace}, updated)).To(Succeed())
			Expect(updated.Status.ActiveBatches[0].Failed).To(HaveLen(1))
			Expect(updated.Status.ActiveBatches[0].Failed[0].BuildPipelineRun).To(Equal(buildPLR.Name))
			Expect(updated.Status.ActiveBatches[0].Failed[0].Reason).To(Equal(reason))
		})

		It("should create a blocked batch when failure is the first event", func() {
			c := newClient(nudgeConfig, buildPLR)
			Expect(RecordFailedBuildForBatchedNudge(ctx, c, nudgeConfig, target, source, buildPLR, "task failed")).To(Succeed())
			Expect(SyncBatchBlockedCondition(ctx, c, nudgeConfig)).To(Succeed())

			updated := &v1beta2.NudgeConfig{}
			Expect(c.Get(ctx, types.NamespacedName{Name: nudgeConfig.Name, Namespace: namespace}, updated)).To(Succeed())
			batch := updated.Status.ActiveBatches[0]
			Expect(batch.Phase).To(Equal(v1beta2.BatchPhaseBlocked))
			Expect(batch.BatchID).NotTo(BeEmpty())
			Expect(batch.HardDeadline.Time).NotTo(BeZero())
			Expect(batch.CreatedAt.Time).NotTo(BeZero())
			Expect(batch.Failed[0].From).To(Equal(source))
			Expect(batch.Failed[0].BuildPipelineRun).To(Equal(buildPLR.Name))
			Expect(batch.Failed[0].Reason).To(Equal("task failed"))
			Expect(batch.Failed[0].CapturedAt.Time).NotTo(BeZero())
			Expect(batch.FireAt).To(BeNil())
			Expect(batch.Accumulated).To(BeEmpty())

			Expect(SyncBatchBlockedCondition(ctx, c, updated)).To(Succeed())
			Expect(c.Get(ctx, types.NamespacedName{Name: nudgeConfig.Name, Namespace: namespace}, updated)).To(Succeed())
			cond := meta.FindStatusCondition(updated.Status.Conditions, v1beta2.NudgeConfigConditionBatchBlocked)
			Expect(cond).NotTo(BeNil())
			Expect(cond.Status).To(Equal(metav1.ConditionTrue))
			Expect(cond.Message).To(ContainSubstring(target))
			Expect(cond.Message).To(ContainSubstring(source))
		})

		It("should capture successes and failures from different sources while blocked", func() {
			otherSource := "other-operand"
			otherPLR := &tektonv1.PipelineRun{
				ObjectMeta: metav1.ObjectMeta{Name: "other-build-plr", Namespace: namespace},
			}
			c := newClient(nudgeConfig, buildPLR, otherPLR)
			Expect(RecordFailedBuildForBatchedNudge(ctx, c, nudgeConfig, target, source, buildPLR, "task failed")).To(Succeed())
			Expect(RecordBuildForBatchedNudge(ctx, c, nudgeConfig, target, otherPLR, &NudgeBuildResult{
				SourceComponentName: otherSource,
				Digest:              "sha256:other",
			})).To(Succeed())

			updated := &v1beta2.NudgeConfig{}
			Expect(c.Get(ctx, types.NamespacedName{Name: nudgeConfig.Name, Namespace: namespace}, updated)).To(Succeed())
			batch := updated.Status.ActiveBatches[0]
			Expect(batch.Phase).To(Equal(v1beta2.BatchPhaseBlocked))
			Expect(batch.Failed).To(HaveLen(1))
			Expect(batch.Accumulated).To(HaveLen(1))
			Expect(batch.Accumulated[0].From).To(Equal(otherSource))
		})

		It("should stay blocked when only one of two failed sources is repaired", func() {
			sourceB := "operand-b"
			plrB := &tektonv1.PipelineRun{
				ObjectMeta: metav1.ObjectMeta{Name: "operand-b-build-plr", Namespace: namespace},
			}
			c := newClient(nudgeConfig, buildPLR, plrB)
			Expect(RecordFailedBuildForBatchedNudge(ctx, c, nudgeConfig, target, source, buildPLR, "fail a")).To(Succeed())
			Expect(RecordFailedBuildForBatchedNudge(ctx, c, nudgeConfig, target, sourceB, plrB, "fail b")).To(Succeed())
			Expect(RecordBuildForBatchedNudge(ctx, c, nudgeConfig, target, buildPLR, buildResult)).To(Succeed())
			Expect(SyncBatchBlockedCondition(ctx, c, nudgeConfig)).To(Succeed())

			updated := &v1beta2.NudgeConfig{}
			Expect(c.Get(ctx, types.NamespacedName{Name: nudgeConfig.Name, Namespace: namespace}, updated)).To(Succeed())
			batch := updated.Status.ActiveBatches[0]
			Expect(batch.Phase).To(Equal(v1beta2.BatchPhaseBlocked))
			Expect(batch.Failed).To(HaveLen(1))
			Expect(batch.Failed[0].From).To(Equal(sourceB))
			Expect(batch.FireAt).To(BeNil())
			Expect(SyncBatchBlockedCondition(ctx, c, updated)).To(Succeed())
			Expect(c.Get(ctx, types.NamespacedName{Name: nudgeConfig.Name, Namespace: namespace}, updated)).To(Succeed())
			cond := meta.FindStatusCondition(updated.Status.Conditions, v1beta2.NudgeConfigConditionBatchBlocked)
			Expect(cond).NotTo(BeNil())
			Expect(cond.Message).To(ContainSubstring(sourceB))
		})

		It("should restart debounce and preserve batch identity when the final failure is repaired before hardDeadline", func() {
			debounce := metav1.Duration{Duration: 10 * time.Minute}
			maxWait := metav1.Duration{Duration: 2 * time.Hour}
			nudgeConfig.Spec.BatchDefaults = &v1beta2.BatchDefaults{
				DebounceTimeout: &debounce,
				MaxWaitTime:     &maxWait,
			}
			c := newClient(nudgeConfig, buildPLR)
			Expect(RecordBuildForBatchedNudge(ctx, c, nudgeConfig, target, buildPLR, buildResult)).To(Succeed())
			Expect(RecordFailedBuildForBatchedNudge(ctx, c, nudgeConfig, target, source, buildPLR, "regressed")).To(Succeed())

			blocked := &v1beta2.NudgeConfig{}
			Expect(c.Get(ctx, types.NamespacedName{Name: nudgeConfig.Name, Namespace: namespace}, blocked)).To(Succeed())
			batchID := blocked.Status.ActiveBatches[0].BatchID
			createdAt := blocked.Status.ActiveBatches[0].CreatedAt.Time
			hardDeadline := blocked.Status.ActiveBatches[0].HardDeadline.Time

			beforeRepair := time.Now()
			Expect(RecordBuildForBatchedNudge(ctx, c, nudgeConfig, target, buildPLR, buildResult)).To(Succeed())

			updated := &v1beta2.NudgeConfig{}
			Expect(c.Get(ctx, types.NamespacedName{Name: nudgeConfig.Name, Namespace: namespace}, updated)).To(Succeed())
			batch := updated.Status.ActiveBatches[0]
			Expect(batch.Phase).To(Equal(v1beta2.BatchPhaseAccumulating))
			Expect(batch.BatchID).To(Equal(batchID))
			Expect(batch.CreatedAt.Time).To(Equal(createdAt))
			Expect(batch.HardDeadline.Time).To(Equal(hardDeadline))
			Expect(batch.FireAt).NotTo(BeNil())
			Expect(batch.FireAt.Time).To(BeTemporally("~", beforeRepair.Add(debounce.Duration), 2*time.Second))
			Expect(meta.FindStatusCondition(updated.Status.Conditions, v1beta2.NudgeConfigConditionBatchBlocked)).To(BeNil())
		})

		It("should schedule immediate firing when the final failure is repaired after hardDeadline", func() {
			c := newClient(nudgeConfig, buildPLR)
			Expect(RecordBuildForBatchedNudge(ctx, c, nudgeConfig, target, buildPLR, buildResult)).To(Succeed())
			Expect(RecordFailedBuildForBatchedNudge(ctx, c, nudgeConfig, target, source, buildPLR, "regressed")).To(Succeed())

			now := metav1.Now()
			pastDeadline := metav1.NewTime(now.Add(-time.Minute))
			nc := &v1beta2.NudgeConfig{}
			Expect(c.Get(ctx, types.NamespacedName{Name: nudgeConfig.Name, Namespace: namespace}, nc)).To(Succeed())
			nc.Status.ActiveBatches[0].HardDeadline = pastDeadline
			Expect(c.Status().Update(ctx, nc)).To(Succeed())

			beforeRepair := time.Now()
			Expect(RecordBuildForBatchedNudge(ctx, c, nudgeConfig, target, buildPLR, buildResult)).To(Succeed())

			updated := &v1beta2.NudgeConfig{}
			Expect(c.Get(ctx, types.NamespacedName{Name: nudgeConfig.Name, Namespace: namespace}, updated)).To(Succeed())
			batch := updated.Status.ActiveBatches[0]
			Expect(batch.Phase).To(Or(Equal(v1beta2.BatchPhaseAccumulating), Equal(v1beta2.BatchPhaseFiring)))
			Expect(batch.FireAt).NotTo(BeNil())
			Expect(batch.FireAt.Time).To(BeTemporally("<=", beforeRepair.Add(time.Second)))
			Expect(BatchShouldFire(&batch, time.Now())).To(BeTrue())
			Expect(NextBatchWakeDuration(updated.Status.ActiveBatches)).To(Equal(time.Duration(0)))
		})

		It("should keep BatchBlocked for another target when one target is fully repaired", func() {
			const (
				otherTarget = "nudge-target-b"
				otherSource = "nudge-source-b"
			)
			otherPLR := &tektonv1.PipelineRun{
				ObjectMeta: metav1.ObjectMeta{Name: "operand-b-build-plr", Namespace: namespace},
			}
			nudgeConfig.Spec.TargetConfig = append(nudgeConfig.Spec.TargetConfig, v1beta2.TargetConfig{
				Target:      otherTarget,
				BatchPolicy: &v1beta2.BatchPolicy{},
			})
			c := newClient(nudgeConfig, buildPLR, otherPLR)
			Expect(RecordFailedBuildForBatchedNudge(ctx, c, nudgeConfig, otherTarget, otherSource, otherPLR, "fail b")).To(Succeed())
			Expect(RecordFailedBuildForBatchedNudge(ctx, c, nudgeConfig, target, source, buildPLR, "fail a")).To(Succeed())
			Expect(RecordBuildForBatchedNudge(ctx, c, nudgeConfig, target, buildPLR, buildResult)).To(Succeed())
			Expect(SyncBatchBlockedCondition(ctx, c, nudgeConfig)).To(Succeed())

			updated := &v1beta2.NudgeConfig{}
			Expect(c.Get(ctx, types.NamespacedName{Name: nudgeConfig.Name, Namespace: namespace}, updated)).To(Succeed())
			Expect(updated.Status.ActiveBatches).To(HaveLen(2))
			for _, batch := range updated.Status.ActiveBatches {
				switch batch.Target {
				case target:
					Expect(batch.Phase).To(Equal(v1beta2.BatchPhaseAccumulating))
					Expect(batch.Failed).To(BeEmpty())
				case otherTarget:
					Expect(batch.Phase).To(Equal(v1beta2.BatchPhaseBlocked))
					Expect(batch.Failed).To(HaveLen(1))
				default:
					Fail(fmt.Sprintf("unexpected batch target %q", batch.Target))
				}
			}
			Expect(SyncBatchBlockedCondition(ctx, c, updated)).To(Succeed())
			Expect(c.Get(ctx, types.NamespacedName{Name: nudgeConfig.Name, Namespace: namespace}, updated)).To(Succeed())
			cond := meta.FindStatusCondition(updated.Status.Conditions, v1beta2.NudgeConfigConditionBatchBlocked)
			Expect(cond).NotTo(BeNil())
			Expect(cond.Message).To(ContainSubstring(otherTarget))
			Expect(cond.Message).NotTo(ContainSubstring(fmt.Sprintf(`target %q blocked`, target)))
		})

		It("should not fire when hardDeadline elapses while the batch is blocked", func() {
			now := metav1.Now()
			pastDeadline := metav1.NewTime(now.Add(-time.Minute))
			nudgeConfig.Status.ActiveBatches = []v1beta2.ActiveBatch{
				{
					Target:       target,
					BatchID:      "blocked-deadline",
					Phase:        v1beta2.BatchPhaseBlocked,
					CreatedAt:    now,
					HardDeadline: pastDeadline,
					Failed: []v1beta2.FailedEntry{
						{From: source, BuildPipelineRun: buildPLR.Name, Reason: "fail", CapturedAt: now},
					},
					Accumulated: []v1beta2.AccumulatedEntry{
						{From: "other", ImageDigest: "sha256:x", BuildPipelineRun: "plr-other", CapturedAt: now},
					},
				},
			}
			c := newClient(nudgeConfig, buildPLR)

			Expect(ProcessDueNudgeBatches(ctx, c, nudgeConfig)).To(Succeed())

			updated := &v1beta2.NudgeConfig{}
			Expect(c.Get(ctx, types.NamespacedName{Name: nudgeConfig.Name, Namespace: namespace}, updated)).To(Succeed())
			Expect(updated.Status.ActiveBatches[0].Phase).To(Equal(v1beta2.BatchPhaseBlocked))
			Expect(updated.Status.ActiveBatches[0].NudgePipelineRun).To(BeEmpty())
		})

		It("should backfill the BatchBlocked condition when status batches are already blocked", func() {
			now := metav1.Now()
			nudgeConfig.Status.ActiveBatches = []v1beta2.ActiveBatch{{
				Target: target,
				Phase:  v1beta2.BatchPhaseBlocked,
				Failed: []v1beta2.FailedEntry{{From: source, BuildPipelineRun: buildPLR.Name, Reason: "fail", CapturedAt: now}},
			}}
			c := newClient(nudgeConfig, buildPLR)
			Expect(SyncBatchBlockedCondition(ctx, c, nudgeConfig)).To(Succeed())

			updated := &v1beta2.NudgeConfig{}
			Expect(c.Get(ctx, types.NamespacedName{Name: nudgeConfig.Name, Namespace: namespace}, updated)).To(Succeed())
			Expect(SyncBatchBlockedCondition(ctx, c, updated)).To(Succeed())
			Expect(c.Get(ctx, types.NamespacedName{Name: nudgeConfig.Name, Namespace: namespace}, updated)).To(Succeed())
			cond := meta.FindStatusCondition(updated.Status.Conditions, v1beta2.NudgeConfigConditionBatchBlocked)
			Expect(cond).NotTo(BeNil())
			Expect(cond.Status).To(Equal(metav1.ConditionTrue))
		})

		It("should not patch status when the BatchBlocked condition is already current", func() {
			now := metav1.Now()
			nudgeConfig.Status.ActiveBatches = []v1beta2.ActiveBatch{{
				Target: target,
				Phase:  v1beta2.BatchPhaseBlocked,
				Failed: []v1beta2.FailedEntry{{From: source, BuildPipelineRun: buildPLR.Name, Reason: "fail", CapturedAt: now}},
			}}
			ReconcileBatchBlockedCondition(nudgeConfig, now)
			statusPatches := 0
			c := fake.NewClientBuilder().
				WithScheme(scheme).
				WithStatusSubresource(&v1beta2.NudgeConfig{}).
				WithObjects(nudgeConfig, buildPLR).
				WithInterceptorFuncs(interceptor.Funcs{
					SubResourcePatch: func(ctx context.Context, cl client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
						if subResourceName == "status" {
							statusPatches++
						}
						return cl.SubResource(subResourceName).Patch(ctx, obj, patch, opts...)
					},
				}).
				Build()
			Expect(SyncBatchBlockedCondition(ctx, c, nudgeConfig)).To(Succeed())
			Expect(statusPatches).To(BeZero())
		})

		It("should list both blocked targets on the BatchBlocked condition", func() {
			targetTwo := "nudge-target-two"
			nudgeConfig.Spec.TargetConfig = append(nudgeConfig.Spec.TargetConfig, v1beta2.TargetConfig{
				Target:      targetTwo,
				BatchPolicy: &v1beta2.BatchPolicy{},
			})
			plrTwo := &tektonv1.PipelineRun{
				ObjectMeta: metav1.ObjectMeta{Name: "plr-target-two", Namespace: namespace},
			}
			c := newClient(nudgeConfig, buildPLR, plrTwo)
			Expect(RecordFailedBuildForBatchedNudge(ctx, c, nudgeConfig, target, source, buildPLR, "fail-a")).To(Succeed())
			Expect(RecordFailedBuildForBatchedNudge(ctx, c, nudgeConfig, targetTwo, "operand-two", plrTwo, "fail-b")).To(Succeed())
			Expect(SyncBatchBlockedCondition(ctx, c, nudgeConfig)).To(Succeed())

			updated := &v1beta2.NudgeConfig{}
			Expect(c.Get(ctx, types.NamespacedName{Name: nudgeConfig.Name, Namespace: namespace}, updated)).To(Succeed())
			Expect(updated.Status.ActiveBatches).To(HaveLen(2))
			Expect(SyncBatchBlockedCondition(ctx, c, updated)).To(Succeed())
			Expect(c.Get(ctx, types.NamespacedName{Name: nudgeConfig.Name, Namespace: namespace}, updated)).To(Succeed())
			cond := meta.FindStatusCondition(updated.Status.Conditions, v1beta2.NudgeConfigConditionBatchBlocked)
			Expect(cond).NotTo(BeNil())
			Expect(cond.Message).To(ContainSubstring(target))
			Expect(cond.Message).To(ContainSubstring(targetTwo))
		})
	})

	Context("When handling force-fire conditions and no-op actions", func() {
		It("should no-op ProcessForceFireAction when spec.actions is nil", func() {
			c := newClient(nudgeConfig)
			Expect(ProcessForceFireAction(ctx, c, nudgeConfig)).To(Succeed())
		})

		It("should return ErrForceFireIgnored when the target batch is already firing", func() {
			now := metav1.Now()
			nudgeConfig.Status.ActiveBatches = []v1beta2.ActiveBatch{{
				Target:           target,
				BatchID:          "firing",
				Phase:            v1beta2.BatchPhaseFiring,
				CreatedAt:        now,
				NudgePipelineRun: "nudge-batch-firing",
			}}
			c := newClient(nudgeConfig)
			nudgeConfig.Spec.Actions = &v1beta2.Actions{
				ForceFire: &v1beta2.ForceFireAction{Target: target},
			}
			err := ProcessForceFireAction(ctx, c, nudgeConfig)
			Expect(errors.Is(err, ErrForceFireIgnored)).To(BeTrue())
		})

		It("should record force-fire rejected conditions", func() {
			c := newClient(nudgeConfig)
			Expect(SetForceFireRejectedCondition(ctx, c, nudgeConfig, "rejected")).To(Succeed())

			updated := &v1beta2.NudgeConfig{}
			Expect(c.Get(ctx, types.NamespacedName{Name: nudgeConfig.Name, Namespace: namespace}, updated)).To(Succeed())
			Expect(updated.Status.Conditions).To(ContainElement(And(
				HaveField("Type", v1beta2.NudgeConfigConditionForceFireRejected),
				HaveField("Status", metav1.ConditionTrue),
				HaveField("Message", "rejected"),
			)))
		})

		It("should no-op when clearing absent force-fire conditions", func() {
			c := newClient(nudgeConfig)
			Expect(ClearForceFireRejectedCondition(ctx, c, nudgeConfig)).To(Succeed())
			Expect(ClearForceFireIgnoredCondition(ctx, c, nudgeConfig)).To(Succeed())
		})

		It("should record force-fire ignored conditions", func() {
			c := newClient(nudgeConfig)
			Expect(SetForceFireIgnoredCondition(ctx, c, nudgeConfig, "ignored")).To(Succeed())

			updated := &v1beta2.NudgeConfig{}
			Expect(c.Get(ctx, types.NamespacedName{Name: nudgeConfig.Name, Namespace: namespace}, updated)).To(Succeed())
			Expect(updated.Status.Conditions).To(ContainElement(And(
				HaveField("Type", v1beta2.NudgeConfigConditionForceFireIgnored),
				HaveField("Status", metav1.ConditionTrue),
				HaveField("Message", "ignored"),
			)))
		})

		It("should clear force-fire ignored conditions after they were set", func() {
			c := newClient(nudgeConfig)
			Expect(SetForceFireIgnoredCondition(ctx, c, nudgeConfig, "ignored")).To(Succeed())
			Expect(ClearForceFireIgnoredCondition(ctx, c, nudgeConfig)).To(Succeed())
		})

		It("should clear force-fire rejected conditions after they were set", func() {
			c := newClient(nudgeConfig)
			Expect(SetForceFireRejectedCondition(ctx, c, nudgeConfig, "rejected")).To(Succeed())
			Expect(ClearForceFireRejectedCondition(ctx, c, nudgeConfig)).To(Succeed())
		})
	})

	Context("When clearing one-shot actions", func() {
		It("should remove spec.actions from the NudgeConfig", func() {
			nudgeConfig.Spec.Actions = &v1beta2.Actions{
				ForceFire: &v1beta2.ForceFireAction{Target: target},
			}
			c := newClient(nudgeConfig)
			Expect(ClearNudgeConfigActions(ctx, c, nudgeConfig)).To(Succeed())

			updated := &v1beta2.NudgeConfig{}
			Expect(c.Get(ctx, types.NamespacedName{Name: nudgeConfig.Name, Namespace: namespace}, updated)).To(Succeed())
			Expect(updated.Spec.Actions).To(BeNil())
		})
	})

	Context("When force-firing a batch", func() {
		It("should fail forceFire when the batch has no eligible successful builds", func() {
			now := metav1.Now()
			nudgeConfig.Status.ActiveBatches = []v1beta2.ActiveBatch{{
				Target:       target,
				BatchID:      "empty-force",
				Phase:        v1beta2.BatchPhaseAccumulating,
				CreatedAt:    now,
				HardDeadline: metav1.NewTime(now.Add(time.Hour)),
			}}
			c := newClient(nudgeConfig)
			nudgeConfig.Spec.Actions = &v1beta2.Actions{
				ForceFire: &v1beta2.ForceFireAction{Target: target},
			}
			Expect(ProcessForceFireAction(ctx, c, nudgeConfig)).To(Succeed())

			updated := &v1beta2.NudgeConfig{}
			Expect(c.Get(ctx, types.NamespacedName{Name: nudgeConfig.Name, Namespace: namespace}, updated)).To(Succeed())
			Expect(updated.Status.ActiveBatches[0].Phase).To(Equal(v1beta2.BatchPhaseFailed))
			Expect(updated.Status.ActiveBatches[0].Message).To(ContainSubstring("no eligible successful builds"))
		})

		It("should return an error when no batch exists for the target", func() {
			c := newClient(nudgeConfig)
			nudgeConfig.Spec.Actions = &v1beta2.Actions{
				ForceFire: &v1beta2.ForceFireAction{Target: target},
			}
			Expect(ProcessForceFireAction(ctx, c, nudgeConfig)).To(MatchError(ContainSubstring("no force-fireable batch")))
		})

		It("should reject forceFire on a blocked batch when includePartial is false", func() {
			now := metav1.Now()
			includePartial := false
			nudgeConfig.Status.ActiveBatches = []v1beta2.ActiveBatch{
				{
					Target:       target,
					BatchID:      "blocked-batch",
					Phase:        v1beta2.BatchPhaseBlocked,
					CreatedAt:    now,
					HardDeadline: metav1.NewTime(now.Add(time.Hour)),
					Accumulated: []v1beta2.AccumulatedEntry{
						{From: source, ImageDigest: "sha256:abc", BuildPipelineRun: buildPLR.Name, CapturedAt: now},
					},
					Failed: []v1beta2.FailedEntry{
						{From: "other-operand", BuildPipelineRun: "plr-fail", Reason: "failed", CapturedAt: now},
					},
				},
			}
			c := newClient(nudgeConfig, buildPLR)
			nudgeConfig.Spec.Actions = &v1beta2.Actions{
				ForceFire: &v1beta2.ForceFireAction{Target: target, IncludePartial: &includePartial},
			}
			err := ProcessForceFireAction(ctx, c, nudgeConfig)
			Expect(err).To(MatchError(ContainSubstring("includePartial=false")))
			Expect(err).NotTo(MatchError(ContainSubstring("no force-fireable batch")))
		})

		It("should reject forceFire when includePartial is false and failures remain", func() {
			now := metav1.Now()
			includePartial := false
			nudgeConfig.Status.ActiveBatches = []v1beta2.ActiveBatch{
				{
					Target:       target,
					BatchID:      "partial-batch",
					Phase:        v1beta2.BatchPhaseAccumulating,
					CreatedAt:    now,
					HardDeadline: metav1.NewTime(now.Add(time.Hour)),
					Accumulated: []v1beta2.AccumulatedEntry{
						{From: source, ImageDigest: "sha256:abc", BuildPipelineRun: buildPLR.Name, CapturedAt: now},
					},
					Failed: []v1beta2.FailedEntry{
						{From: "other-operand", BuildPipelineRun: "plr-fail", Reason: "failed", CapturedAt: now},
					},
				},
			}
			c := newClient(nudgeConfig, buildPLR)
			nudgeConfig.Spec.Actions = &v1beta2.Actions{
				ForceFire: &v1beta2.ForceFireAction{Target: target, IncludePartial: &includePartial},
			}
			err := ProcessForceFireAction(ctx, c, nudgeConfig)
			Expect(err).To(MatchError(ContainSubstring("includePartial=false")))
		})

		It("should select a failed batch for retry", func() {
			now := metav1.Now()
			nudgeConfig.Status.ActiveBatches = []v1beta2.ActiveBatch{
				{
					Target:       target,
					BatchID:      "failed-batch",
					Phase:        v1beta2.BatchPhaseFailed,
					CreatedAt:    now,
					HardDeadline: metav1.NewTime(now.Add(time.Hour)),
					Accumulated: []v1beta2.AccumulatedEntry{
						{From: source, ImageDigest: "sha256:abc", BuildPipelineRun: buildPLR.Name, CapturedAt: now},
					},
				},
			}
			c := newClient(nudgeConfig, buildPLR)
			nudgeConfig.Spec.Actions = &v1beta2.Actions{
				ForceFire: &v1beta2.ForceFireAction{Target: target},
			}
			err := ProcessForceFireAction(ctx, c, nudgeConfig)
			Expect(err).NotTo(MatchError(ContainSubstring("no force-fireable batch")))
		})

		It("should select a blocked batch when includePartial defaults to true", func() {
			now := metav1.Now()
			nudgeConfig.Status.ActiveBatches = []v1beta2.ActiveBatch{
				{
					Target:       target,
					BatchID:      "blocked-batch",
					Phase:        v1beta2.BatchPhaseBlocked,
					CreatedAt:    now,
					HardDeadline: metav1.NewTime(now.Add(time.Hour)),
					Accumulated: []v1beta2.AccumulatedEntry{
						{From: source, ImageDigest: "sha256:abc", BuildPipelineRun: buildPLR.Name, CapturedAt: now},
					},
				},
			}
			c := newClient(nudgeConfig, buildPLR)
			nudgeConfig.Spec.Actions = &v1beta2.Actions{
				ForceFire: &v1beta2.ForceFireAction{Target: target},
			}
			err := ProcessForceFireAction(ctx, c, nudgeConfig)
			Expect(err).NotTo(MatchError(ContainSubstring("no force-fireable batch")))
		})
	})

	Context("When resolving reference build PipelineRuns for firing", func() {
		It("should use another accumulated entry when the first build PLR was pruned", func() {
			livePLR := &tektonv1.PipelineRun{
				ObjectMeta: metav1.ObjectMeta{Name: "live-build-plr", Namespace: namespace},
			}
			c := newClient(livePLR)
			plr, err := resolveReferenceBuildPLR(ctx, c, namespace, []v1beta2.AccumulatedEntry{
				{From: "gone", BuildPipelineRun: "pruned-build-plr"},
				{From: source, BuildPipelineRun: livePLR.Name},
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(plr.Name).To(Equal(livePLR.Name))
		})

		It("should skip accumulated entries with no build PipelineRun name", func() {
			livePLR := &tektonv1.PipelineRun{
				ObjectMeta: metav1.ObjectMeta{Name: "live-build-plr", Namespace: namespace},
			}
			c := newClient(livePLR)
			plr, err := resolveReferenceBuildPLR(ctx, c, namespace, []v1beta2.AccumulatedEntry{
				{From: source, BuildPipelineRun: ""},
				{From: source, BuildPipelineRun: livePLR.Name},
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(plr.Name).To(Equal(livePLR.Name))
		})

		It("should return an empty reference when every build PLR is missing", func() {
			c := newClient()
			plr, err := resolveReferenceBuildPLR(ctx, c, namespace, []v1beta2.AccumulatedEntry{
				{From: source, BuildPipelineRun: "pruned-build-plr"},
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(plr.Name).To(BeEmpty())
			Expect(plr.Namespace).To(Equal(namespace))
		})

		It("should surface unexpected errors while loading a reference build PLR", func() {
			c := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*tektonv1.PipelineRun); ok && key.Name == "bad-build-plr" {
						return fmt.Errorf("apiserver unavailable")
					}
					return cl.Get(ctx, key, obj, opts...)
				},
			}).Build()

			_, err := resolveReferenceBuildPLR(ctx, c, namespace, []v1beta2.AccumulatedEntry{
				{From: source, BuildPipelineRun: "bad-build-plr"},
			})
			Expect(err).To(MatchError(ContainSubstring(`loading reference build PipelineRun "bad-build-plr"`)))
		})
	})

	Context("When processing due batches", func() {
		It("should fire a batch when fireAt has elapsed with no failures (via idempotent PLR path)", func() {
			const batchID = "due-success-idempotent"
			plrName := BatchedNudgePipelineRunName(batchID, 0)
			existingPLR := &tektonv1.PipelineRun{ObjectMeta: metav1.ObjectMeta{
				Name:        plrName,
				Namespace:   namespace,
				Labels:      map[string]string{tektonconsts.NudgeTypeLabel: tektonconsts.NudgePipelineRunTypeValue},
				Annotations: map[string]string{tektonconsts.NudgeBatchIDAnnotation: batchID},
			}}
			now := metav1.Now()
			pastFire := metav1.NewTime(now.Add(-time.Minute))
			nudgeConfig.Status.ActiveBatches = []v1beta2.ActiveBatch{
				{
					Target:       target,
					BatchID:      batchID,
					Phase:        v1beta2.BatchPhaseAccumulating,
					CreatedAt:    now,
					FireAt:       &pastFire,
					HardDeadline: metav1.NewTime(now.Add(time.Hour)),
					Accumulated: []v1beta2.AccumulatedEntry{
						{From: source, ImageDigest: "sha256:abc", BuildPipelineRun: buildPLR.Name, CapturedAt: now},
					},
				},
			}
			c := newClient(nudgeConfig, buildPLR, existingPLR)

			err := ProcessDueNudgeBatches(ctx, c, nudgeConfig)
			Expect(err).NotTo(HaveOccurred())

			updated := &v1beta2.NudgeConfig{}
			Expect(c.Get(ctx, types.NamespacedName{Name: nudgeConfig.Name, Namespace: namespace}, updated)).To(Succeed())
			// Existing PLR path keeps the batch in Firing until ProcessFiringNudgeBatches completes it.
			Expect(updated.Status.ActiveBatches[0].Phase).To(Equal(v1beta2.BatchPhaseFiring))
			Expect(updated.Status.ActiveBatches[0].NudgePipelineRun).To(Equal(plrName))
		})

		It("should mark a due batch as failed when firing cannot complete", func() {
			now := metav1.Now()
			pastFire := metav1.NewTime(now.Add(-time.Minute))
			nudgeConfig.Status.ActiveBatches = []v1beta2.ActiveBatch{
				{
					Target:       target,
					BatchID:      "due-batch",
					Phase:        v1beta2.BatchPhaseAccumulating,
					CreatedAt:    now,
					FireAt:       &pastFire,
					HardDeadline: metav1.NewTime(now.Add(time.Hour)),
					Accumulated: []v1beta2.AccumulatedEntry{
						{From: source, ImageDigest: "sha256:abc", BuildPipelineRun: buildPLR.Name, CapturedAt: now},
					},
				},
			}
			c := newClient(nudgeConfig, buildPLR)

			err := ProcessDueNudgeBatches(ctx, c, nudgeConfig)
			Expect(err).NotTo(HaveOccurred())

			updated := &v1beta2.NudgeConfig{}
			Expect(c.Get(ctx, types.NamespacedName{Name: nudgeConfig.Name, Namespace: namespace}, updated)).To(Succeed())
			Expect(updated.Status.ActiveBatches).To(HaveLen(1))
			Expect(updated.Status.ActiveBatches[0].Phase).To(Equal(v1beta2.BatchPhaseFailed))
			Expect(updated.Status.ActiveBatches[0].Message).NotTo(BeEmpty())
		})

		It("should fire a batch when hardDeadline has elapsed even if fireAt is in the future", func() {
			now := metav1.Now()
			futureFire := metav1.NewTime(now.Add(time.Hour))
			pastDeadline := metav1.NewTime(now.Add(-time.Minute))
			plrName := BatchedNudgePipelineRunName("hard-deadline-due", 0)
			existingPLR := &tektonv1.PipelineRun{ObjectMeta: metav1.ObjectMeta{
				Name:        plrName,
				Namespace:   namespace,
				Labels:      map[string]string{tektonconsts.NudgeTypeLabel: tektonconsts.NudgePipelineRunTypeValue},
				Annotations: map[string]string{tektonconsts.NudgeBatchIDAnnotation: "hard-deadline-due"},
			}}
			nudgeConfig.Status.ActiveBatches = []v1beta2.ActiveBatch{
				{
					Target:       target,
					BatchID:      "hard-deadline-due",
					Phase:        v1beta2.BatchPhaseAccumulating,
					CreatedAt:    now,
					FireAt:       &futureFire,
					HardDeadline: pastDeadline,
					Accumulated: []v1beta2.AccumulatedEntry{
						{From: source, ImageDigest: "sha256:abc", BuildPipelineRun: buildPLR.Name, CapturedAt: now},
					},
				},
			}
			c := newClient(nudgeConfig, buildPLR, existingPLR)

			err := ProcessDueNudgeBatches(ctx, c, nudgeConfig)
			Expect(err).NotTo(HaveOccurred())

			updated := &v1beta2.NudgeConfig{}
			Expect(c.Get(ctx, types.NamespacedName{Name: nudgeConfig.Name, Namespace: namespace}, updated)).To(Succeed())
			Expect(updated.Status.ActiveBatches[0].Phase).To(Equal(v1beta2.BatchPhaseFiring))
			Expect(updated.Status.ActiveBatches[0].NudgePipelineRun).To(Equal(plrName))
		})

	})

	Context("When firing batches end-to-end", func() {
		const batchID = "nudge-target_1700000000"

		batchedFireScheme := func() *runtime.Scheme {
			s := runtime.NewScheme()
			Expect(v1beta2.AddToScheme(s)).To(Succeed())
			Expect(konfluxv1beta2.AddToScheme(s)).To(Succeed())
			Expect(tektonv1.AddToScheme(s)).To(Succeed())
			Expect(corev1.AddToScheme(s)).To(Succeed())
			Expect(applicationapiv1alpha1.AddToScheme(s)).To(Succeed())
			Expect(pacv1alpha1.AddToScheme(s)).To(Succeed())
			return s
		}

		batchedFireClient := func(nc *v1beta2.NudgeConfig, build *tektonv1.PipelineRun, funcs ...interceptor.Funcs) client.Client {
			dockerConfigBytes, err := json.Marshal(dockerConfigJSON{
				Auths: map[string]repositoryConfigAuth{
					"quay.io/org/source": {Username: "quay-user", Password: "quay-pass"},
				},
			})
			Expect(err).NotTo(HaveOccurred())
			dockerSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "docker-secret", Namespace: namespace},
				Type:       corev1.SecretTypeDockerConfigJson,
				Data:       map[string][]byte{corev1.DockerConfigJsonKey: dockerConfigBytes},
			}
			sa := &corev1.ServiceAccount{
				ObjectMeta: metav1.ObjectMeta{Name: tektonconsts.DefaultPipelineServiceAccount, Namespace: namespace},
				Secrets:    []corev1.ObjectReference{{Name: "docker-secret"}},
			}
			scmSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "scm-github-secret", Namespace: namespace},
				Type:       corev1.SecretTypeBasicAuth,
				Data: map[string][]byte{
					corev1.BasicAuthUsernameKey: []byte("bot-user"),
					corev1.BasicAuthPasswordKey: []byte("ghp_secret-token"),
				},
			}
			repo := &pacv1alpha1.Repository{
				ObjectMeta: metav1.ObjectMeta{Name: "downstream-repo", Namespace: namespace},
				Spec: pacv1alpha1.RepositorySpec{
					URL: "https://github.com/org/downstream",
					GitProvider: &pacv1alpha1.GitProvider{
						Secret: &pacv1alpha1.Secret{Name: "scm-github-secret"},
					},
				},
			}
			targetComp := &applicationapiv1alpha1.Component{
				ObjectMeta: metav1.ObjectMeta{Name: target, Namespace: namespace},
				Spec: applicationapiv1alpha1.ComponentSpec{
					Application:   "test-app",
					ComponentName: target,
					Source: applicationapiv1alpha1.ComponentSource{
						ComponentSourceUnion: applicationapiv1alpha1.ComponentSourceUnion{
							GitSource: &applicationapiv1alpha1.GitSource{
								URL:      "https://github.com/org/downstream",
								Revision: "main",
							},
						},
					},
				},
			}
			sourceComp := &applicationapiv1alpha1.Component{
				ObjectMeta: metav1.ObjectMeta{Name: source, Namespace: namespace},
				Spec: applicationapiv1alpha1.ComponentSpec{
					Application:    "test-app",
					ComponentName:  source,
					ContainerImage: "quay.io/org/source:latest",
				},
			}
			builder := fake.NewClientBuilder().
				WithScheme(batchedFireScheme()).
				WithStatusSubresource(&v1beta2.NudgeConfig{}).
				WithObjects(nc, build, sa, dockerSecret, scmSecret, repo, targetComp, sourceComp)
			for _, f := range funcs {
				builder = builder.WithInterceptorFuncs(f)
			}
			return builder.Build()
		}

		accumulatedEntry := func(now metav1.Time) v1beta2.AccumulatedEntry {
			return v1beta2.AccumulatedEntry{
				From:                 source,
				ImageDigest:          buildResult.Digest,
				BuildPipelineRun:     buildPLR.Name,
				BuiltImageRepository: buildResult.BuiltImageRepository,
				BuiltImageTag:        buildResult.BuiltImageTag,
				NudgeFileMatches:     ".*.yaml",
				GitRepoAtShaLink:     "https://github.com/org/source/commit/abc",
				CapturedAt:           now,
			}
		}

		It("should fire immediately when the last blocked failure is repaired after hardDeadline", func() {
			now := metav1.Now()
			pastDeadline := metav1.NewTime(now.Add(-time.Minute))
			nc := nudgeConfig.DeepCopy()
			nc.Status.ActiveBatches = []v1beta2.ActiveBatch{
				{
					Target:       target,
					BatchID:      batchID,
					Phase:        v1beta2.BatchPhaseBlocked,
					CreatedAt:    now,
					HardDeadline: pastDeadline,
					Failed: []v1beta2.FailedEntry{
						{From: source, BuildPipelineRun: buildPLR.Name, Reason: "regressed", CapturedAt: now},
					},
				},
			}
			plr := buildPLR.DeepCopy()
			plr.Spec.TaskRunTemplate.ServiceAccountName = tektonconsts.DefaultPipelineServiceAccount
			c := batchedFireClient(nc, plr)

			Expect(RecordBuildForBatchedNudge(ctx, c, nc, target, plr, buildResult)).To(Succeed())

			updated := &v1beta2.NudgeConfig{}
			Expect(c.Get(ctx, types.NamespacedName{Name: nc.Name, Namespace: namespace}, updated)).To(Succeed())
			Expect(updated.Status.ActiveBatches[0].Phase).To(Equal(v1beta2.BatchPhaseFiring))
			Expect(updated.Status.ActiveBatches[0].Failed).To(BeEmpty())
			plrName := BatchedNudgePipelineRunName(batchID, 0)
			Expect(updated.Status.ActiveBatches[0].NudgePipelineRun).To(Equal(plrName))
		})

		It("should leave a due repaired batch accumulating when its PipelineRun creation fails", func() {
			now := metav1.Now()
			pastDeadline := metav1.NewTime(now.Add(-time.Minute))
			nc := nudgeConfig.DeepCopy()
			nc.Status.ActiveBatches = []v1beta2.ActiveBatch{{
				Target:       target,
				BatchID:      batchID,
				Phase:        v1beta2.BatchPhaseBlocked,
				CreatedAt:    now,
				HardDeadline: pastDeadline,
				Failed: []v1beta2.FailedEntry{{
					From: source, BuildPipelineRun: buildPLR.Name, Reason: "regressed", CapturedAt: now,
				}},
			}}
			plr := buildPLR.DeepCopy()
			plr.Spec.TaskRunTemplate.ServiceAccountName = tektonconsts.DefaultPipelineServiceAccount
			base := batchedFireClient(nc, plr)
			withWatch, ok := base.(client.WithWatch)
			Expect(ok).To(BeTrue(), "the fake client must support watches for the interceptor wrapper")
			createAttempts := 0
			c := interceptor.NewClient(withWatch, interceptor.Funcs{
				Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					if _, isPipelineRun := obj.(*tektonv1.PipelineRun); isPipelineRun {
						createAttempts++
						if createAttempts == 1 {
							return errors.New("service account not found")
						}
					}
					return cl.Create(ctx, obj, opts...)
				},
			})

			Expect(RecordBuildForBatchedNudge(ctx, c, nc, target, plr, buildResult)).To(Succeed())

			updated := &v1beta2.NudgeConfig{}
			Expect(c.Get(ctx, types.NamespacedName{Name: nc.Name, Namespace: namespace}, updated)).To(Succeed())
			batch := updated.Status.ActiveBatches[0]
			Expect(batch.Phase).To(Equal(v1beta2.BatchPhaseAccumulating))
			Expect(batch.FireAt).NotTo(BeNil())
			Expect(batch.FireAt.Time).To(BeTemporally("<=", time.Now()))
			Expect(batch.NudgePipelineRun).To(BeEmpty())

			Expect(ProcessDueNudgeBatches(ctx, c, updated)).To(Succeed())
			Expect(c.Get(ctx, types.NamespacedName{Name: nc.Name, Namespace: namespace}, updated)).To(Succeed())
			Expect(updated.Status.ActiveBatches[0].Phase).To(Equal(v1beta2.BatchPhaseFiring))
			Expect(updated.Status.ActiveBatches[0].NudgePipelineRun).To(Equal(BatchedNudgePipelineRunName(batchID, 0)))
			Expect(createAttempts).To(Equal(2))
		})

		It("should not open a second batch when replaying capture after post-deadline repair fired", func() {
			now := metav1.Now()
			pastDeadline := metav1.NewTime(now.Add(-time.Minute))
			nc := nudgeConfig.DeepCopy()
			nc.Status.ActiveBatches = []v1beta2.ActiveBatch{
				{
					Target:       target,
					BatchID:      batchID,
					Phase:        v1beta2.BatchPhaseBlocked,
					CreatedAt:    now,
					HardDeadline: pastDeadline,
					Failed: []v1beta2.FailedEntry{
						{From: source, BuildPipelineRun: buildPLR.Name, Reason: "regressed", CapturedAt: now},
					},
				},
			}
			plr := buildPLR.DeepCopy()
			plr.Spec.TaskRunTemplate.ServiceAccountName = tektonconsts.DefaultPipelineServiceAccount
			c := batchedFireClient(nc, plr)

			Expect(RecordBuildForBatchedNudge(ctx, c, nc, target, plr, buildResult)).To(Succeed())
			Expect(RecordBuildForBatchedNudge(ctx, c, nc, target, plr, buildResult)).To(Succeed())

			updated := &v1beta2.NudgeConfig{}
			Expect(c.Get(ctx, types.NamespacedName{Name: nc.Name, Namespace: namespace}, updated)).To(Succeed())
			Expect(updated.Status.ActiveBatches).To(HaveLen(1))
			Expect(updated.Status.ActiveBatches[0].BatchID).To(Equal(batchID))
			Expect(updated.Status.ActiveBatches[0].Phase).To(Equal(v1beta2.BatchPhaseFiring))

			plrName := BatchedNudgePipelineRunName(batchID, 0)
			created := &tektonv1.PipelineRun{}
			Expect(c.Get(ctx, types.NamespacedName{Name: plrName, Namespace: namespace}, created)).To(Succeed())
		})

		It("should create the aggregated nudge PipelineRun when a due batch fires", func() {
			now := metav1.Now()
			pastFire := metav1.NewTime(now.Add(-time.Minute))
			nc := nudgeConfig.DeepCopy()
			nc.Status.ActiveBatches = []v1beta2.ActiveBatch{
				{
					Target:       target,
					BatchID:      batchID,
					Phase:        v1beta2.BatchPhaseAccumulating,
					CreatedAt:    now,
					FireAt:       &pastFire,
					HardDeadline: metav1.NewTime(now.Add(time.Hour)),
					Accumulated:  []v1beta2.AccumulatedEntry{accumulatedEntry(now)},
				},
			}
			plr := buildPLR.DeepCopy()
			plr.Spec.TaskRunTemplate.ServiceAccountName = tektonconsts.DefaultPipelineServiceAccount
			c := batchedFireClient(nc, plr)

			err := ProcessDueNudgeBatches(ctx, c, nc)
			Expect(err).NotTo(HaveOccurred())

			updated := &v1beta2.NudgeConfig{}
			Expect(c.Get(ctx, types.NamespacedName{Name: nc.Name, Namespace: namespace}, updated)).To(Succeed())
			Expect(updated.Status.ActiveBatches[0].Phase).To(Equal(v1beta2.BatchPhaseFiring))
			plrName := BatchedNudgePipelineRunName(batchID, 0)
			Expect(updated.Status.ActiveBatches[0].NudgePipelineRun).To(Equal(plrName))

			created := &tektonv1.PipelineRun{}
			Expect(c.Get(ctx, types.NamespacedName{Name: plrName, Namespace: namespace}, created)).To(Succeed())
			Expect(created.Annotations[tektonconsts.NudgeBatchIDAnnotation]).To(Equal(batchID))
			Expect(created.Annotations).NotTo(HaveKey(tektonconsts.NudgingComponentAnnotation))
		})

		It("should retain a due batch for bounded retries when PipelineRun creation is transiently unavailable", func() {
			now := metav1.Now()
			pastFire := metav1.NewTime(now.Add(-time.Minute))
			nc := nudgeConfig.DeepCopy()
			nc.Status.ActiveBatches = []v1beta2.ActiveBatch{{
				Target:       target,
				BatchID:      batchID,
				Phase:        v1beta2.BatchPhaseAccumulating,
				CreatedAt:    now,
				FireAt:       &pastFire,
				HardDeadline: metav1.NewTime(now.Add(time.Hour)),
				Accumulated:  []v1beta2.AccumulatedEntry{accumulatedEntry(now)},
			}}
			plr := buildPLR.DeepCopy()
			plr.Spec.TaskRunTemplate.ServiceAccountName = tektonconsts.DefaultPipelineServiceAccount
			c := batchedFireClient(nc, plr, interceptor.Funcs{
				Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					if _, ok := obj.(*tektonv1.PipelineRun); ok {
						return apierrors.NewTooManyRequests("pipeline API is temporarily unavailable", 0)
					}
					return cl.Create(ctx, obj, opts...)
				},
			})

			Expect(ProcessDueNudgeBatches(ctx, c, nc)).To(Succeed())

			updated := &v1beta2.NudgeConfig{}
			Expect(c.Get(ctx, types.NamespacedName{Name: nc.Name, Namespace: namespace}, updated)).To(Succeed())
			batch := updated.Status.ActiveBatches[0]
			Expect(batch.Phase).To(Equal(v1beta2.BatchPhaseAccumulating))
			Expect(batch.CreationRetryCount).To(Equal(int32(1)))
			Expect(batch.RetryCount).To(BeZero())
			Expect(batch.Message).To(ContainSubstring("retryable nudge PipelineRun creation failure (1/3)"))
		})

		It("should fail a due batch after the creation retry cap", func() {
			now := metav1.Now()
			pastFire := metav1.NewTime(now.Add(-time.Minute))
			nc := nudgeConfig.DeepCopy()
			nc.Status.ActiveBatches = []v1beta2.ActiveBatch{{
				Target:             target,
				BatchID:            batchID,
				Phase:              v1beta2.BatchPhaseAccumulating,
				CreationRetryCount: maxBatchNudgeCreationRetries,
				CreatedAt:          now,
				FireAt:             &pastFire,
				HardDeadline:       metav1.NewTime(now.Add(time.Hour)),
				Accumulated:        []v1beta2.AccumulatedEntry{accumulatedEntry(now)},
			}}
			plr := buildPLR.DeepCopy()
			plr.Spec.TaskRunTemplate.ServiceAccountName = tektonconsts.DefaultPipelineServiceAccount
			c := batchedFireClient(nc, plr, interceptor.Funcs{
				Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					if _, ok := obj.(*tektonv1.PipelineRun); ok {
						return apierrors.NewTooManyRequests("pipeline API is temporarily unavailable", 0)
					}
					return cl.Create(ctx, obj, opts...)
				},
			})

			Expect(ProcessDueNudgeBatches(ctx, c, nc)).To(Succeed())

			updated := &v1beta2.NudgeConfig{}
			Expect(c.Get(ctx, types.NamespacedName{Name: nc.Name, Namespace: namespace}, updated)).To(Succeed())
			batch := updated.Status.ActiveBatches[0]
			Expect(batch.Phase).To(Equal(v1beta2.BatchPhaseFailed))
			Expect(batch.CreationRetryCount).To(Equal(int32(maxBatchNudgeCreationRetries)))
			Expect(batch.RetryCount).To(BeZero())
		})

		It("should preserve a delivery retry when the retry PipelineRun cannot be created", func() {
			now := metav1.Now()
			failedName := BatchedNudgePipelineRunName(batchID, 0)
			retryName := BatchedNudgePipelineRunName(batchID, 1)
			failedPLR := &tektonv1.PipelineRun{ObjectMeta: metav1.ObjectMeta{
				Name:        failedName,
				Namespace:   namespace,
				Labels:      map[string]string{tektonconsts.NudgeTypeLabel: tektonconsts.NudgePipelineRunTypeValue},
				Annotations: map[string]string{tektonconsts.NudgeBatchIDAnnotation: batchID},
			}}
			failedPLR.Status.MarkFailed(tektonv1.PipelineRunReasonFailed.String(), "failed")
			nc := nudgeConfig.DeepCopy()
			nc.Status.ActiveBatches = []v1beta2.ActiveBatch{{
				Target:           target,
				BatchID:          batchID,
				Phase:            v1beta2.BatchPhaseFiring,
				CreatedAt:        now,
				HardDeadline:     metav1.NewTime(now.Add(time.Hour)),
				NudgePipelineRun: failedName,
				Accumulated:      []v1beta2.AccumulatedEntry{accumulatedEntry(now)},
			}}
			plr := buildPLR.DeepCopy()
			plr.Spec.TaskRunTemplate.ServiceAccountName = tektonconsts.DefaultPipelineServiceAccount
			c := batchedFireClient(nc, plr, interceptor.Funcs{
				Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					if pipelineRun, ok := obj.(*tektonv1.PipelineRun); ok && pipelineRun.Name == retryName {
						return apierrors.NewTooManyRequests("pipeline API is temporarily unavailable", 0)
					}
					return cl.Create(ctx, obj, opts...)
				},
			})
			Expect(c.Create(ctx, failedPLR)).To(Succeed())

			Expect(ProcessFiringNudgeBatches(ctx, c, nc)).To(MatchError(ContainSubstring("pipeline API is temporarily unavailable")))

			updated := &v1beta2.NudgeConfig{}
			Expect(c.Get(ctx, types.NamespacedName{Name: nc.Name, Namespace: namespace}, updated)).To(Succeed())
			batch := updated.Status.ActiveBatches[0]
			Expect(batch.Phase).To(Equal(v1beta2.BatchPhaseFiring))
			Expect(batch.RetryCount).To(BeZero())
		})

		It("should preserve a delivery retry when retry PipelineRun creation has a network error", func() {
			now := metav1.Now()
			failedName := BatchedNudgePipelineRunName(batchID, 0)
			retryName := BatchedNudgePipelineRunName(batchID, 1)
			failedPLR := &tektonv1.PipelineRun{ObjectMeta: metav1.ObjectMeta{
				Name:        failedName,
				Namespace:   namespace,
				Labels:      map[string]string{tektonconsts.NudgeTypeLabel: tektonconsts.NudgePipelineRunTypeValue},
				Annotations: map[string]string{tektonconsts.NudgeBatchIDAnnotation: batchID},
			}}
			failedPLR.Status.MarkFailed(tektonv1.PipelineRunReasonFailed.String(), "failed")
			nc := nudgeConfig.DeepCopy()
			nc.Status.ActiveBatches = []v1beta2.ActiveBatch{{
				Target:           target,
				BatchID:          batchID,
				Phase:            v1beta2.BatchPhaseFiring,
				CreatedAt:        now,
				HardDeadline:     metav1.NewTime(now.Add(time.Hour)),
				NudgePipelineRun: failedName,
				Accumulated:      []v1beta2.AccumulatedEntry{accumulatedEntry(now)},
			}}
			plr := buildPLR.DeepCopy()
			plr.Spec.TaskRunTemplate.ServiceAccountName = tektonconsts.DefaultPipelineServiceAccount
			c := batchedFireClient(nc, plr, interceptor.Funcs{
				Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					if pipelineRun, ok := obj.(*tektonv1.PipelineRun); ok && pipelineRun.Name == retryName {
						return &url.Error{Op: "POST", URL: "https://api.example.test/pipelineruns", Err: errors.New("connection reset")}
					}
					return cl.Create(ctx, obj, opts...)
				},
			})
			Expect(c.Create(ctx, failedPLR)).To(Succeed())

			Expect(ProcessFiringNudgeBatches(ctx, c, nc)).To(MatchError(ContainSubstring("connection reset")))

			updated := &v1beta2.NudgeConfig{}
			Expect(c.Get(ctx, types.NamespacedName{Name: nc.Name, Namespace: namespace}, updated)).To(Succeed())
			batch := updated.Status.ActiveBatches[0]
			Expect(batch.Phase).To(Equal(v1beta2.BatchPhaseFiring))
			Expect(batch.RetryCount).To(BeZero())
		})

		It("should persist earlier completed batches when a later retry is temporarily unavailable", func() {
			now := metav1.Now()
			completedBatchID := "completed-before-retry-error"
			retryBatchID := "retry-error-after-completion"
			completedPLRName := BatchedNudgePipelineRunName(completedBatchID, 0)
			failedPLRName := BatchedNudgePipelineRunName(retryBatchID, 0)
			retryPLRName := BatchedNudgePipelineRunName(retryBatchID, 1)

			completedPLR := &tektonv1.PipelineRun{ObjectMeta: metav1.ObjectMeta{
				Name:        completedPLRName,
				Namespace:   namespace,
				Labels:      map[string]string{tektonconsts.NudgeTypeLabel: tektonconsts.NudgePipelineRunTypeValue},
				Annotations: map[string]string{tektonconsts.NudgeBatchIDAnnotation: completedBatchID},
			}}
			completedPLR.Status.MarkSucceeded(tektonv1.PipelineRunReasonCompleted.String(), "done")
			failedPLR := &tektonv1.PipelineRun{ObjectMeta: metav1.ObjectMeta{
				Name:        failedPLRName,
				Namespace:   namespace,
				Labels:      map[string]string{tektonconsts.NudgeTypeLabel: tektonconsts.NudgePipelineRunTypeValue},
				Annotations: map[string]string{tektonconsts.NudgeBatchIDAnnotation: retryBatchID},
			}}
			failedPLR.Status.MarkFailed(tektonv1.PipelineRunReasonFailed.String(), "failed")

			nc := nudgeConfig.DeepCopy()
			nc.Status.ActiveBatches = []v1beta2.ActiveBatch{
				{
					Target:           target,
					BatchID:          completedBatchID,
					Phase:            v1beta2.BatchPhaseFiring,
					CreatedAt:        now,
					HardDeadline:     metav1.NewTime(now.Add(time.Hour)),
					NudgePipelineRun: completedPLRName,
					Accumulated:      []v1beta2.AccumulatedEntry{accumulatedEntry(now)},
				},
				{
					Target:           target,
					BatchID:          retryBatchID,
					Phase:            v1beta2.BatchPhaseFiring,
					CreatedAt:        now,
					HardDeadline:     metav1.NewTime(now.Add(time.Hour)),
					NudgePipelineRun: failedPLRName,
					Accumulated:      []v1beta2.AccumulatedEntry{accumulatedEntry(now)},
				},
			}
			plr := buildPLR.DeepCopy()
			plr.Spec.TaskRunTemplate.ServiceAccountName = tektonconsts.DefaultPipelineServiceAccount
			c := batchedFireClient(nc, plr, interceptor.Funcs{
				Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					if pipelineRun, ok := obj.(*tektonv1.PipelineRun); ok && pipelineRun.Name == retryPLRName {
						return apierrors.NewTooManyRequests("pipeline API is temporarily unavailable", 0)
					}
					return cl.Create(ctx, obj, opts...)
				},
			})
			Expect(c.Create(ctx, completedPLR)).To(Succeed())
			Expect(c.Create(ctx, failedPLR)).To(Succeed())

			Expect(ProcessFiringNudgeBatches(ctx, c, nc)).To(MatchError(ContainSubstring("pipeline API is temporarily unavailable")))

			updated := &v1beta2.NudgeConfig{}
			Expect(c.Get(ctx, types.NamespacedName{Name: nc.Name, Namespace: namespace}, updated)).To(Succeed())
			Expect(updated.Status.ActiveBatches[0].Phase).To(Equal(v1beta2.BatchPhaseCompleted))
			Expect(updated.Status.ActiveBatches[1].Phase).To(Equal(v1beta2.BatchPhaseFiring))
			Expect(updated.Status.ActiveBatches[1].RetryCount).To(BeZero())
		})

		It("should move a Firing batch to Completed after the nudge PipelineRun succeeds", func() {
			now := metav1.Now()
			pastFire := metav1.NewTime(now.Add(-time.Minute))
			plrName := BatchedNudgePipelineRunName(batchID, 0)
			existingPLR := &tektonv1.PipelineRun{ObjectMeta: metav1.ObjectMeta{
				Name:        plrName,
				Namespace:   namespace,
				Labels:      map[string]string{tektonconsts.NudgeTypeLabel: tektonconsts.NudgePipelineRunTypeValue},
				Annotations: map[string]string{tektonconsts.NudgeBatchIDAnnotation: batchID},
			}}
			existingPLR.Status.MarkSucceeded(tektonv1.PipelineRunReasonCompleted.String(), "done")
			nc := nudgeConfig.DeepCopy()
			nc.Status.ActiveBatches = []v1beta2.ActiveBatch{
				{
					Target:           target,
					BatchID:          batchID,
					Phase:            v1beta2.BatchPhaseAccumulating,
					CreatedAt:        now,
					FireAt:           &pastFire,
					HardDeadline:     metav1.NewTime(now.Add(time.Hour)),
					Accumulated:      []v1beta2.AccumulatedEntry{accumulatedEntry(now)},
					NudgePipelineRun: "",
				},
			}
			c := batchedFireClient(nc, buildPLR)
			Expect(c.Create(ctx, existingPLR)).To(Succeed())

			err := ProcessDueNudgeBatches(ctx, c, nc)
			Expect(err).NotTo(HaveOccurred())

			Expect(ProcessFiringNudgeBatches(ctx, c, nc)).To(Succeed())

			updated := &v1beta2.NudgeConfig{}
			Expect(c.Get(ctx, types.NamespacedName{Name: nc.Name, Namespace: namespace}, updated)).To(Succeed())
			Expect(updated.Status.ActiveBatches[0].Phase).To(Equal(v1beta2.BatchPhaseCompleted))
			Expect(updated.Status.ActiveBatches[0].NudgePipelineRun).To(Equal(plrName))
		})
	})

	Context("When processing firing batches", func() {
		const (
			batchID      = "firing-batch-id"
			nudgePLRName = "nudge-batch-firing-batch-id"
		)

		firingBatch := func() *v1beta2.NudgeConfig {
			nc := nudgeConfig.DeepCopy()
			nc.Status.ActiveBatches = []v1beta2.ActiveBatch{{
				Target:           target,
				BatchID:          batchID,
				Phase:            v1beta2.BatchPhaseFiring,
				NudgePipelineRun: nudgePLRName,
				Accumulated: []v1beta2.AccumulatedEntry{
					{From: source, ImageDigest: "sha256:abc", BuildPipelineRun: buildPLR.Name, CapturedAt: metav1.Now()},
				},
			}}
			return nc
		}

		It("should transition the batch to Completed when the nudge PipelineRun succeeds", func() {
			nc := firingBatch()
			nudgePLR := &tektonv1.PipelineRun{
				ObjectMeta: metav1.ObjectMeta{
					Name:      nudgePLRName,
					Namespace: namespace,
					Annotations: map[string]string{
						tektonconsts.NudgeBatchIDAnnotation: batchID,
					},
					Labels: map[string]string{
						tektonconsts.NudgeTypeLabel: tektonconsts.NudgePipelineRunTypeValue,
					},
				},
			}
			nudgePLR.Status.MarkSucceeded(tektonv1.PipelineRunReasonCompleted.String(), "done")
			c := newClient(nc, nudgePLR)

			Expect(ProcessFiringNudgeBatches(ctx, c, nc)).To(Succeed())

			updated := &v1beta2.NudgeConfig{}
			Expect(c.Get(ctx, types.NamespacedName{Name: nc.Name, Namespace: namespace}, updated)).To(Succeed())
			Expect(updated.Status.ActiveBatches[0].Phase).To(Equal(v1beta2.BatchPhaseCompleted))
			Expect(updated.Status.ActiveBatches[0].Message).To(ContainSubstring("succeeded"))
		})

		It("should leave the batch in Firing while the nudge PipelineRun is still running", func() {
			nc := firingBatch()
			nudgePLR := &tektonv1.PipelineRun{ObjectMeta: metav1.ObjectMeta{
				Name:        nudgePLRName,
				Namespace:   namespace,
				Labels:      map[string]string{tektonconsts.NudgeTypeLabel: tektonconsts.NudgePipelineRunTypeValue},
				Annotations: map[string]string{tektonconsts.NudgeBatchIDAnnotation: batchID},
			}}
			nudgePLR.Status.MarkRunning(tektonv1.PipelineRunReasonRunning.String(), "in progress")
			c := newClient(nc, nudgePLR)

			Expect(ProcessFiringNudgeBatches(ctx, c, nc)).To(Succeed())

			updated := &v1beta2.NudgeConfig{}
			Expect(c.Get(ctx, types.NamespacedName{Name: nc.Name, Namespace: namespace}, updated)).To(Succeed())
			Expect(updated.Status.ActiveBatches[0].Phase).To(Equal(v1beta2.BatchPhaseFiring))
		})

		It("should accept a matching nudge PipelineRun identity", func() {
			nc := firingBatch()
			nudgePLR := &tektonv1.PipelineRun{ObjectMeta: metav1.ObjectMeta{
				Name:        nudgePLRName,
				Namespace:   namespace,
				Labels:      map[string]string{tektonconsts.NudgeTypeLabel: tektonconsts.NudgePipelineRunTypeValue},
				Annotations: map[string]string{tektonconsts.NudgeBatchIDAnnotation: batchID},
			}}
			c := newClient(nc, nudgePLR)

			Expect(ProcessFiringNudgeBatches(ctx, c, nc)).To(Succeed())

			updated := &v1beta2.NudgeConfig{}
			Expect(c.Get(ctx, types.NamespacedName{Name: nc.Name, Namespace: namespace}, updated)).To(Succeed())
			Expect(updated.Status.ActiveBatches[0].Phase).To(Equal(v1beta2.BatchPhaseFiring))
		})

		It("should use the API reader when the cache misses a firing PipelineRun", func() {
			nc := firingBatch()
			nudgePLR := &tektonv1.PipelineRun{ObjectMeta: metav1.ObjectMeta{
				Name:        nudgePLRName,
				Namespace:   namespace,
				Labels:      map[string]string{tektonconsts.NudgeTypeLabel: tektonconsts.NudgePipelineRunTypeValue},
				Annotations: map[string]string{tektonconsts.NudgeBatchIDAnnotation: batchID},
			}}
			nudgePLR.Status.MarkSucceeded(tektonv1.PipelineRunReasonCompleted.String(), "done")
			cache := newClient(nc)
			apiReader := newClient(nudgePLR)

			Expect(ProcessFiringNudgeBatchesWithReader(ctx, cache, apiReader, nc)).To(Succeed())

			updated := &v1beta2.NudgeConfig{}
			Expect(cache.Get(ctx, types.NamespacedName{Name: nc.Name, Namespace: namespace}, updated)).To(Succeed())
			Expect(updated.Status.ActiveBatches[0].Phase).To(Equal(v1beta2.BatchPhaseCompleted))
			Expect(updated.Status.ActiveBatches[0].RetryCount).To(BeZero())
		})

		It("should return an error when the API reader cannot confirm a cache miss", func() {
			nc := firingBatch()
			cache := newClient(nc)
			apiReader := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*tektonv1.PipelineRun); ok {
						return apierrors.NewServiceUnavailable("pipeline API is temporarily unavailable")
					}
					return cl.Get(ctx, key, obj, opts...)
				},
			}).Build()

			Expect(ProcessFiringNudgeBatchesWithReader(ctx, cache, apiReader, nc)).To(MatchError(ContainSubstring("confirming nudge PipelineRun")))
		})

		It("should fail the batch when the nudge PipelineRun has no batch identity", func() {
			nc := firingBatch()
			nudgePLR := &tektonv1.PipelineRun{
				ObjectMeta: metav1.ObjectMeta{Name: nudgePLRName, Namespace: namespace},
			}
			nudgePLR.Status.MarkSucceeded(tektonv1.PipelineRunReasonCompleted.String(), "done")
			c := newClient(nc, nudgePLR)

			Expect(ProcessFiringNudgeBatches(ctx, c, nc)).To(Succeed())

			updated := &v1beta2.NudgeConfig{}
			Expect(c.Get(ctx, types.NamespacedName{Name: nc.Name, Namespace: namespace}, updated)).To(Succeed())
			Expect(updated.Status.ActiveBatches[0].Phase).To(Equal(v1beta2.BatchPhaseFailed))
			Expect(updated.Status.ActiveBatches[0].Message).To(ContainSubstring("expected label"))
		})

		It("should fail the batch when the nudge PipelineRun batch-id annotation disagrees on success", func() {
			nc := firingBatch()
			nudgePLR := &tektonv1.PipelineRun{
				ObjectMeta: metav1.ObjectMeta{
					Name:      nudgePLRName,
					Namespace: namespace,
					Annotations: map[string]string{
						tektonconsts.NudgeBatchIDAnnotation: "other-batch",
					},
					Labels: map[string]string{
						tektonconsts.NudgeTypeLabel: tektonconsts.NudgePipelineRunTypeValue,
					},
				},
			}
			nudgePLR.Status.MarkSucceeded(tektonv1.PipelineRunReasonCompleted.String(), "done")
			c := newClient(nc, nudgePLR)

			Expect(ProcessFiringNudgeBatches(ctx, c, nc)).To(Succeed())

			updated := &v1beta2.NudgeConfig{}
			Expect(c.Get(ctx, types.NamespacedName{Name: nc.Name, Namespace: namespace}, updated)).To(Succeed())
			Expect(updated.Status.ActiveBatches[0].Phase).To(Equal(v1beta2.BatchPhaseFailed))
			Expect(updated.Status.ActiveBatches[0].Message).To(ContainSubstring("batch-id"))
		})

		It("should fail the batch when a failed nudge PipelineRun batch-id annotation disagrees", func() {
			nc := firingBatch()
			nudgePLR := &tektonv1.PipelineRun{
				ObjectMeta: metav1.ObjectMeta{
					Name:      nudgePLRName,
					Namespace: namespace,
					Annotations: map[string]string{
						tektonconsts.NudgeBatchIDAnnotation: "other-batch",
					},
					Labels: map[string]string{
						tektonconsts.NudgeTypeLabel: tektonconsts.NudgePipelineRunTypeValue,
					},
				},
			}
			nudgePLR.Status.MarkFailed(tektonv1.PipelineRunReasonFailed.String(), "failed")
			c := newClient(nc, nudgePLR)

			Expect(ProcessFiringNudgeBatches(ctx, c, nc)).To(Succeed())

			updated := &v1beta2.NudgeConfig{}
			Expect(c.Get(ctx, types.NamespacedName{Name: nc.Name, Namespace: namespace}, updated)).To(Succeed())
			Expect(updated.Status.ActiveBatches[0].Phase).To(Equal(v1beta2.BatchPhaseFailed))
			Expect(updated.Status.ActiveBatches[0].Message).To(ContainSubstring("batch-id"))
			Expect(updated.Status.ActiveBatches[0].RetryCount).To(BeZero())
		})
	})

	Context("On controller restart", func() {
		It("should fire an accumulating batch whose fireAt has already elapsed", func() {
			// AC1: Accumulating + past fireAt → fires immediately.
			const batchID = "restart-due"
			plrName := BatchedNudgePipelineRunName(batchID, 0)
			existingPLR := &tektonv1.PipelineRun{ObjectMeta: metav1.ObjectMeta{
				Name:        plrName,
				Namespace:   namespace,
				Labels:      map[string]string{tektonconsts.NudgeTypeLabel: tektonconsts.NudgePipelineRunTypeValue},
				Annotations: map[string]string{tektonconsts.NudgeBatchIDAnnotation: batchID},
			}}
			now := metav1.Now()
			pastFire := metav1.NewTime(now.Add(-5 * time.Minute))
			nudgeConfig.Status.ActiveBatches = []v1beta2.ActiveBatch{
				{
					Target:       target,
					BatchID:      batchID,
					Phase:        v1beta2.BatchPhaseAccumulating,
					CreatedAt:    metav1.NewTime(now.Add(-30 * time.Minute)),
					FireAt:       &pastFire,
					HardDeadline: metav1.NewTime(now.Add(time.Hour)),
					Accumulated: []v1beta2.AccumulatedEntry{
						{From: source, ImageDigest: "sha256:abc", BuildPipelineRun: buildPLR.Name, CapturedAt: now},
					},
				},
			}
			c := newClient(nudgeConfig, buildPLR, existingPLR)

			err := ProcessDueNudgeBatches(ctx, c, nudgeConfig)
			Expect(err).NotTo(HaveOccurred())

			updated := &v1beta2.NudgeConfig{}
			Expect(c.Get(ctx, types.NamespacedName{Name: nudgeConfig.Name, Namespace: namespace}, updated)).To(Succeed())
			// Existing PLR path moves the batch to Firing; completion is handled by ProcessFiringNudgeBatches.
			Expect(updated.Status.ActiveBatches[0].Phase).To(Equal(v1beta2.BatchPhaseFiring))
			Expect(updated.Status.ActiveBatches[0].NudgePipelineRun).To(Equal(plrName))
		})

		It("should requeue with remaining time for an accumulating batch with a future fireAt", func() {
			// AC2: Accumulating + future fireAt → non-zero wake via NextBatchWakeDuration.
			now := metav1.Now()
			futureFire := metav1.NewTime(now.Add(20 * time.Minute))
			nudgeConfig.Status.ActiveBatches = []v1beta2.ActiveBatch{
				{
					Target:       target,
					BatchID:      "restart-future",
					Phase:        v1beta2.BatchPhaseAccumulating,
					CreatedAt:    metav1.NewTime(now.Add(-10 * time.Minute)),
					FireAt:       &futureFire,
					HardDeadline: metav1.NewTime(now.Add(time.Hour)),
					Accumulated: []v1beta2.AccumulatedEntry{
						{From: source, ImageDigest: "sha256:abc", BuildPipelineRun: buildPLR.Name, CapturedAt: now},
					},
				},
			}
			c := newClient(nudgeConfig, buildPLR)

			err := ProcessDueNudgeBatches(ctx, c, nudgeConfig)
			Expect(err).NotTo(HaveOccurred())
			wake := NextBatchWakeDuration(nudgeConfig.Status.ActiveBatches)
			Expect(wake).To(BeNumerically(">", 0))
			Expect(wake).To(BeNumerically("<", 25*time.Minute))

			updated := &v1beta2.NudgeConfig{}
			Expect(c.Get(ctx, types.NamespacedName{Name: nudgeConfig.Name, Namespace: namespace}, updated)).To(Succeed())
			Expect(updated.Status.ActiveBatches[0].Phase).To(Equal(v1beta2.BatchPhaseAccumulating))
		})

		It("should advance a firing batch to Completed when its PLR has succeeded", func() {
			// AC3: Firing + PLR exists and succeeded → transitions to Completed.
			now := metav1.Now()
			completionTime := metav1.NewTime(now.Add(-time.Minute))
			nudgePLRName := "nudge-batch-restart-firing"
			firingPLR := &tektonv1.PipelineRun{
				ObjectMeta: metav1.ObjectMeta{Name: nudgePLRName, Namespace: namespace,
					Labels:      map[string]string{tektonconsts.NudgeTypeLabel: tektonconsts.NudgePipelineRunTypeValue},
					Annotations: map[string]string{tektonconsts.NudgeBatchIDAnnotation: "restart-firing"}},
				Status: tektonv1.PipelineRunStatus{
					PipelineRunStatusFields: tektonv1.PipelineRunStatusFields{
						CompletionTime: &completionTime,
					},
					Status: knativev1.Status{
						Conditions: knativev1.Conditions{
							{
								Type:   knativeapis.ConditionSucceeded,
								Status: corev1.ConditionTrue,
							},
						},
					},
				},
			}
			nudgeConfig.Status.ActiveBatches = []v1beta2.ActiveBatch{
				{
					Target:           target,
					BatchID:          "restart-firing",
					Phase:            v1beta2.BatchPhaseFiring,
					CreatedAt:        metav1.NewTime(now.Add(-30 * time.Minute)),
					HardDeadline:     metav1.NewTime(now.Add(time.Hour)),
					NudgePipelineRun: nudgePLRName,
					Accumulated: []v1beta2.AccumulatedEntry{
						{From: source, ImageDigest: "sha256:abc", BuildPipelineRun: buildPLR.Name, CapturedAt: now},
					},
				},
			}
			c := newClient(nudgeConfig, buildPLR, firingPLR)

			Expect(ProcessFiringNudgeBatches(ctx, c, nudgeConfig)).To(Succeed())

			updated := &v1beta2.NudgeConfig{}
			Expect(c.Get(ctx, types.NamespacedName{Name: nudgeConfig.Name, Namespace: namespace}, updated)).To(Succeed())
			Expect(updated.Status.ActiveBatches[0].Phase).To(Equal(v1beta2.BatchPhaseCompleted))
			Expect(updated.Status.ActiveBatches[0].NudgePipelineRun).To(Equal(nudgePLRName))
		})

		It("should retain a firing batch whose PipelineRun outcome is unknown", func() {
			// AC4: a missing PipelineRun is an unknown outcome and consumes no retry.
			now := metav1.Now()
			nudgeConfig.Status.ActiveBatches = []v1beta2.ActiveBatch{
				{
					Target:           target,
					BatchID:          "restart-lost-plr",
					Phase:            v1beta2.BatchPhaseFiring,
					CreatedAt:        metav1.NewTime(now.Add(-30 * time.Minute)),
					HardDeadline:     metav1.NewTime(now.Add(time.Hour)),
					NudgePipelineRun: "nudge-batch-restart-lost-plr", // not created in the fake client
					Accumulated: []v1beta2.AccumulatedEntry{
						{From: source, ImageDigest: "sha256:abc", BuildPipelineRun: buildPLR.Name, CapturedAt: now},
					},
				},
			}
			c := newClient(nudgeConfig, buildPLR)

			Expect(ProcessFiringNudgeBatches(ctx, c, nudgeConfig)).To(Succeed())

			updated := &v1beta2.NudgeConfig{}
			Expect(c.Get(ctx, types.NamespacedName{Name: nudgeConfig.Name, Namespace: namespace}, updated)).To(Succeed())
			Expect(updated.Status.ActiveBatches[0].Phase).To(Equal(v1beta2.BatchPhaseFiring))
			Expect(updated.Status.ActiveBatches[0].RetryCount).To(BeZero())
			Expect(updated.Status.ActiveBatches[0].Message).To(ContainSubstring("outcome is unknown"))
		})

		It("should retain a missing PipelineRun at the delivery retry cap", func() {
			now := metav1.Now()
			nudgeConfig.Status.ActiveBatches = []v1beta2.ActiveBatch{
				{
					Target:           target,
					BatchID:          "restart-lost-capped",
					Phase:            v1beta2.BatchPhaseFiring,
					RetryCount:       3, // == maxBatchNudgePLRRetries
					CreatedAt:        metav1.NewTime(now.Add(-30 * time.Minute)),
					HardDeadline:     metav1.NewTime(now.Add(time.Hour)),
					NudgePipelineRun: "nudge-batch-restart-lost-capped",
					Accumulated: []v1beta2.AccumulatedEntry{
						{From: source, ImageDigest: "sha256:abc", BuildPipelineRun: buildPLR.Name, CapturedAt: now},
					},
				},
			}
			c := newClient(nudgeConfig, buildPLR)

			Expect(ProcessFiringNudgeBatches(ctx, c, nudgeConfig)).To(Succeed())

			updated := &v1beta2.NudgeConfig{}
			Expect(c.Get(ctx, types.NamespacedName{Name: nudgeConfig.Name, Namespace: namespace}, updated)).To(Succeed())
			Expect(updated.Status.ActiveBatches[0].Phase).To(Equal(v1beta2.BatchPhaseFiring))
			Expect(updated.Status.ActiveBatches[0].RetryCount).To(Equal(int32(3)))
			Expect(updated.Status.ActiveBatches[0].Message).To(ContainSubstring("outcome is unknown"))
		})

		It("should return an error when loading the nudge PipelineRun fails transiently", func() {
			now := metav1.Now()
			nudgePLRName := "nudge-batch-transient-get"
			nudgeConfig.Status.ActiveBatches = []v1beta2.ActiveBatch{
				{
					Target:           target,
					BatchID:          "restart-transient",
					Phase:            v1beta2.BatchPhaseFiring,
					CreatedAt:        metav1.NewTime(now.Add(-30 * time.Minute)),
					HardDeadline:     metav1.NewTime(now.Add(time.Hour)),
					NudgePipelineRun: nudgePLRName,
					Accumulated: []v1beta2.AccumulatedEntry{
						{From: source, ImageDigest: "sha256:abc", BuildPipelineRun: buildPLR.Name, CapturedAt: now},
					},
				},
			}
			c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&v1beta2.NudgeConfig{}).
				WithObjects(nudgeConfig, buildPLR).
				WithInterceptorFuncs(interceptor.Funcs{
					Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
						if _, ok := obj.(*tektonv1.PipelineRun); ok && key.Name == nudgePLRName {
							return fmt.Errorf("apiserver unavailable")
						}
						return cl.Get(ctx, key, obj, opts...)
					},
				}).Build()

			err := ProcessFiringNudgeBatches(ctx, c, nudgeConfig)
			Expect(err).To(MatchError(ContainSubstring(`loading nudge PipelineRun "nudge-batch-transient-get"`)))
		})

		It("should permanently fail a batch when the PLR has failed and retryCount reaches the cap", func() {
			// PLR completed with failure and retryCount == maxBatchNudgePLRRetries (3).
			// The max-retry path must mark the batch as Failed without attempting retryFiringBatch.
			now := metav1.Now()
			completionTime := metav1.NewTime(now.Add(-time.Minute))
			nudgePLRName := "nudge-batch-capped"
			failedPLR := &tektonv1.PipelineRun{
				ObjectMeta: metav1.ObjectMeta{Name: nudgePLRName, Namespace: namespace,
					Labels:      map[string]string{tektonconsts.NudgeTypeLabel: tektonconsts.NudgePipelineRunTypeValue},
					Annotations: map[string]string{tektonconsts.NudgeBatchIDAnnotation: "capped"}},
				Status: tektonv1.PipelineRunStatus{
					PipelineRunStatusFields: tektonv1.PipelineRunStatusFields{
						CompletionTime: &completionTime,
					},
					Status: knativev1.Status{
						Conditions: knativev1.Conditions{
							{
								Type:   knativeapis.ConditionSucceeded,
								Status: corev1.ConditionFalse,
							},
						},
					},
				},
			}
			nudgeConfig.Status.ActiveBatches = []v1beta2.ActiveBatch{
				{
					Target:           target,
					BatchID:          "capped",
					Phase:            v1beta2.BatchPhaseFiring,
					RetryCount:       3, // == maxBatchNudgePLRRetries
					CreatedAt:        metav1.NewTime(now.Add(-30 * time.Minute)),
					HardDeadline:     metav1.NewTime(now.Add(time.Hour)),
					NudgePipelineRun: nudgePLRName,
					Accumulated: []v1beta2.AccumulatedEntry{
						{From: source, ImageDigest: "sha256:abc", BuildPipelineRun: buildPLR.Name, CapturedAt: now},
					},
				},
			}
			c := newClient(nudgeConfig, buildPLR, failedPLR)

			Expect(ProcessFiringNudgeBatches(ctx, c, nudgeConfig)).To(Succeed())

			updated := &v1beta2.NudgeConfig{}
			Expect(c.Get(ctx, types.NamespacedName{Name: nudgeConfig.Name, Namespace: namespace}, updated)).To(Succeed())
			Expect(updated.Status.ActiveBatches[0].Phase).To(Equal(v1beta2.BatchPhaseFailed))
			Expect(updated.Status.ActiveBatches[0].Message).To(ContainSubstring("failed after 3 retries"))
		})

		It("should retry then fail when the PLR has failed and retryCount is below the cap", func() {
			// PLR completed with failure and retryCount=0 < maxBatchNudgePLRRetries.
			// retryFiringBatch is called but fails (target Component missing) — batch is Failed.
			now := metav1.Now()
			completionTime := metav1.NewTime(now.Add(-time.Minute))
			nudgePLRName := "nudge-batch-retry-fail"
			failedPLR := &tektonv1.PipelineRun{
				ObjectMeta: metav1.ObjectMeta{Name: nudgePLRName, Namespace: namespace,
					Labels:      map[string]string{tektonconsts.NudgeTypeLabel: tektonconsts.NudgePipelineRunTypeValue},
					Annotations: map[string]string{tektonconsts.NudgeBatchIDAnnotation: "retry-fail"}},
				Status: tektonv1.PipelineRunStatus{
					PipelineRunStatusFields: tektonv1.PipelineRunStatusFields{
						CompletionTime: &completionTime,
					},
					Status: knativev1.Status{
						Conditions: knativev1.Conditions{
							{
								Type:   knativeapis.ConditionSucceeded,
								Status: corev1.ConditionFalse,
							},
						},
					},
				},
			}
			nudgeConfig.Status.ActiveBatches = []v1beta2.ActiveBatch{
				{
					Target:           target,
					BatchID:          "retry-fail",
					Phase:            v1beta2.BatchPhaseFiring,
					RetryCount:       0,
					CreatedAt:        metav1.NewTime(now.Add(-30 * time.Minute)),
					HardDeadline:     metav1.NewTime(now.Add(time.Hour)),
					NudgePipelineRun: nudgePLRName,
					Accumulated: []v1beta2.AccumulatedEntry{
						{From: source, ImageDigest: "sha256:abc", BuildPipelineRun: buildPLR.Name, CapturedAt: now},
					},
				},
			}
			// Build PLR exists but target Component does not — retryFiringBatch will fail.
			c := newClient(nudgeConfig, buildPLR, failedPLR)

			Expect(ProcessFiringNudgeBatches(ctx, c, nudgeConfig)).To(Succeed())

			updated := &v1beta2.NudgeConfig{}
			Expect(c.Get(ctx, types.NamespacedName{Name: nudgeConfig.Name, Namespace: namespace}, updated)).To(Succeed())
			Expect(updated.Status.ActiveBatches[0].Phase).To(Equal(v1beta2.BatchPhaseFailed))
			Expect(updated.Status.ActiveBatches[0].RetryCount).To(Equal(int32(1)))
		})
	})

	Context("When pruning completed batches", func() {
		It("should remove a completed batch older than 24h", func() {
			old := metav1.NewTime(time.Now().Add(-25 * time.Hour))
			nudgeConfig.Status.ActiveBatches = []v1beta2.ActiveBatch{
				{
					Target:       target,
					BatchID:      "old-done",
					Phase:        v1beta2.BatchPhaseCompleted,
					CreatedAt:    old,
					HardDeadline: metav1.NewTime(old.Add(4 * time.Hour)),
				},
			}
			c := newClient(nudgeConfig)

			Expect(PruneCompletedBatches(ctx, c, nudgeConfig)).To(Succeed())

			updated := &v1beta2.NudgeConfig{}
			Expect(c.Get(ctx, types.NamespacedName{Name: nudgeConfig.Name, Namespace: namespace}, updated)).To(Succeed())
			Expect(updated.Status.ActiveBatches).To(BeEmpty())
		})

		It("should keep a completed batch still within the 24h TTL", func() {
			recent := metav1.NewTime(time.Now().Add(-1 * time.Hour))
			nudgeConfig.Status.ActiveBatches = []v1beta2.ActiveBatch{
				{
					Target:       target,
					BatchID:      "recent-done",
					Phase:        v1beta2.BatchPhaseCompleted,
					CreatedAt:    recent,
					HardDeadline: metav1.NewTime(recent.Add(4 * time.Hour)),
				},
			}
			c := newClient(nudgeConfig)

			Expect(PruneCompletedBatches(ctx, c, nudgeConfig)).To(Succeed())

			updated := &v1beta2.NudgeConfig{}
			Expect(c.Get(ctx, types.NamespacedName{Name: nudgeConfig.Name, Namespace: namespace}, updated)).To(Succeed())
			Expect(updated.Status.ActiveBatches).To(HaveLen(1))
		})

		It("should remove the completed batch for a target when a new build is recorded", func() {
			old := metav1.NewTime(time.Now().Add(-2 * time.Hour))
			nudgeConfig.Status.ActiveBatches = []v1beta2.ActiveBatch{
				{
					Target:       target,
					BatchID:      "prev-done",
					Phase:        v1beta2.BatchPhaseCompleted,
					CreatedAt:    old,
					HardDeadline: metav1.NewTime(old.Add(4 * time.Hour)),
				},
			}
			c := newClient(nudgeConfig, buildPLR)

			Expect(RecordBuildForBatchedNudge(ctx, c, nudgeConfig, target, buildPLR, buildResult)).To(Succeed())

			updated := &v1beta2.NudgeConfig{}
			Expect(c.Get(ctx, types.NamespacedName{Name: nudgeConfig.Name, Namespace: namespace}, updated)).To(Succeed())
			Expect(updated.Status.ActiveBatches).To(HaveLen(1))
			Expect(updated.Status.ActiveBatches[0].Phase).To(Equal(v1beta2.BatchPhaseAccumulating))
			Expect(updated.Status.ActiveBatches[0].BatchID).NotTo(Equal("prev-done"))
		})
	})
})

var _ = Describe("newBatchID", func() {
	It("includes nanosecond precision to avoid reusing a completed batch identity", func() {
		createdAt := metav1.NewTime(time.Unix(1_700_000_000, 100))

		Expect(newBatchID("nudge-target", createdAt)).To(Equal("nudge-target_1700000000000000100"))
	})
})

var _ = Describe("batchHasAccumulatedCapture", func() {
	It("matches only the requested source, PipelineRun, and digest", func() {
		batch := v1beta2.ActiveBatch{Accumulated: []v1beta2.AccumulatedEntry{
			{From: "other-source", BuildPipelineRun: "build-1", ImageDigest: "sha256:first"},
			{From: "source", BuildPipelineRun: "build-1", ImageDigest: "sha256:stale"},
			{From: "source", BuildPipelineRun: "build-1", ImageDigest: "sha256:current"},
		}}

		Expect(batchHasAccumulatedCapture(batch, "source", "build-1", "sha256:current")).To(BeTrue())
		Expect(batchHasAccumulatedCapture(batch, "source", "build-1", "sha256:missing")).To(BeFalse())
	})
})

var _ = Describe("buildResultFromComponentDigest", func() {
	It("returns a NudgeBuildResult populated from component image and digest", func() {
		comp := &applicationapiv1alpha1.Component{
			Spec: applicationapiv1alpha1.ComponentSpec{
				ComponentName:  "my-source",
				ContainerImage: "registry.example/ns/my-source",
			},
		}
		comp.Name = "my-source"

		result, err := buildResultFromComponentDigest(comp, "sha256:deadbeef", nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.BuiltImageRepository).To(Equal("registry.example/ns/my-source"))
		Expect(result.BuiltImageTag).To(BeEmpty())
		Expect(result.Digest).To(Equal("sha256:deadbeef"))
		Expect(result.SourceComponentName).To(Equal("my-source"))
		Expect(result.FileMatches).To(Equal(tektonconsts.DefaultNudgeFiles))
		Expect(result.GitRepoAtShaLink).To(BeEmpty())
	})

	It("returns an error when the component has no container image", func() {
		comp := &applicationapiv1alpha1.Component{}
		comp.Name = "empty-component"

		_, err := buildResultFromComponentDigest(comp, "sha256:abc", nil)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("no container image"))
	})

	It("parses the image tag from a container image URL", func() {
		comp := &applicationapiv1alpha1.Component{
			Spec: applicationapiv1alpha1.ComponentSpec{
				ContainerImage: "registry.example/ns/my-source:v1.2.3",
			},
		}
		comp.Name = "my-source"

		result, err := buildResultFromComponentDigest(comp, "sha256:abc", nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.BuiltImageRepository).To(Equal("registry.example/ns/my-source"))
		Expect(result.BuiltImageTag).To(Equal("v1.2.3"))
	})

	Context("When pruning completed batches", func() {
		const (
			namespace = "test-ns"
			target    = "nudge-target"
			source    = "nudge-source"
		)

		var (
			scheme      *runtime.Scheme
			nudgeConfig *v1beta2.NudgeConfig
			buildPLR    *tektonv1.PipelineRun
			buildResult *NudgeBuildResult
			newClient   func(objects ...client.Object) client.Client
		)

		BeforeEach(func() {
			scheme = runtime.NewScheme()
			Expect(v1beta2.AddToScheme(scheme)).To(Succeed())
			Expect(konfluxv1beta2.AddToScheme(scheme)).To(Succeed())
			Expect(tektonv1.AddToScheme(scheme)).To(Succeed())

			nudgeConfig = &v1beta2.NudgeConfig{
				ObjectMeta: metav1.ObjectMeta{Name: v1beta2.NudgeConfigSingletonName, Namespace: namespace},
				Spec:       v1beta2.NudgeConfigSpec{TargetConfig: []v1beta2.TargetConfig{{Target: target, BatchPolicy: &v1beta2.BatchPolicy{}}}},
			}
			buildPLR = &tektonv1.PipelineRun{ObjectMeta: metav1.ObjectMeta{Name: "nudge-batch-build-plr", Namespace: namespace}}
			buildResult = &NudgeBuildResult{SourceComponentName: source, Digest: "sha256:abc", BuiltImageRepository: "registry.example/ns/source", BuiltImageTag: "latest"}
			newClient = func(objects ...client.Object) client.Client {
				builder := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&v1beta2.NudgeConfig{})
				if len(objects) > 0 {
					builder = builder.WithObjects(objects...)
				}
				return builder.Build()
			}
		})

		It("should remove a terminal batch older than 24h", func() {
			old := metav1.NewTime(time.Now().Add(-25 * time.Hour))
			nudgeConfig.Status.ActiveBatches = []v1beta2.ActiveBatch{
				{
					Target:       target,
					BatchID:      "old-done",
					Phase:        v1beta2.BatchPhaseCompleted,
					CreatedAt:    old,
					HardDeadline: metav1.NewTime(old.Add(4 * time.Hour)),
				},
			}
			c := newClient(nudgeConfig)

			Expect(PruneCompletedBatches(ctx, c, nudgeConfig)).To(Succeed())

			updated := &v1beta2.NudgeConfig{}
			Expect(c.Get(ctx, types.NamespacedName{Name: nudgeConfig.Name, Namespace: namespace}, updated)).To(Succeed())
			Expect(updated.Status.ActiveBatches).To(BeEmpty())
		})

		It("should remove a failed batch older than 24h", func() {
			old := metav1.NewTime(time.Now().Add(-25 * time.Hour))
			nudgeConfig.Status.ActiveBatches = []v1beta2.ActiveBatch{{
				Target:       target,
				BatchID:      "old-failed",
				Phase:        v1beta2.BatchPhaseFailed,
				CreatedAt:    old,
				HardDeadline: metav1.NewTime(old.Add(4 * time.Hour)),
			}}
			c := newClient(nudgeConfig)

			Expect(PruneTerminalBatches(ctx, c, nudgeConfig)).To(Succeed())

			updated := &v1beta2.NudgeConfig{}
			Expect(c.Get(ctx, types.NamespacedName{Name: nudgeConfig.Name, Namespace: namespace}, updated)).To(Succeed())
			Expect(updated.Status.ActiveBatches).To(BeEmpty())
		})

		It("should keep a completed batch still within the 24h TTL", func() {
			recent := metav1.NewTime(time.Now().Add(-1 * time.Hour))
			nudgeConfig.Status.ActiveBatches = []v1beta2.ActiveBatch{
				{
					Target:       target,
					BatchID:      "recent-done",
					Phase:        v1beta2.BatchPhaseCompleted,
					CreatedAt:    recent,
					HardDeadline: metav1.NewTime(recent.Add(4 * time.Hour)),
				},
			}
			c := newClient(nudgeConfig)

			Expect(PruneCompletedBatches(ctx, c, nudgeConfig)).To(Succeed())

			updated := &v1beta2.NudgeConfig{}
			Expect(c.Get(ctx, types.NamespacedName{Name: nudgeConfig.Name, Namespace: namespace}, updated)).To(Succeed())
			Expect(updated.Status.ActiveBatches).To(HaveLen(1))
		})

		It("should surface Get errors while pruning completed batches", func() {
			c := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					return fmt.Errorf("apiserver unavailable")
				},
			}).Build()

			err := PruneCompletedBatches(ctx, c, nudgeConfig)
			Expect(err).To(MatchError(ContainSubstring("apiserver unavailable")))
		})

		It("should remove the completed batch for a target when a new build is recorded", func() {
			old := metav1.NewTime(time.Now().Add(-2 * time.Hour))
			otherTarget := "other-nudge-target"
			nudgeConfig.Status.ActiveBatches = []v1beta2.ActiveBatch{
				{
					Target:       target,
					BatchID:      "prev-done",
					Phase:        v1beta2.BatchPhaseCompleted,
					CreatedAt:    old,
					HardDeadline: metav1.NewTime(old.Add(4 * time.Hour)),
				},
				// Unrelated batch must be retained while the Completed entry for `target` is dropped.
				{
					Target:       otherTarget,
					BatchID:      "other-firing",
					Phase:        v1beta2.BatchPhaseFiring,
					CreatedAt:    old,
					HardDeadline: metav1.NewTime(old.Add(4 * time.Hour)),
				},
			}
			c := newClient(nudgeConfig, buildPLR)

			Expect(RecordBuildForBatchedNudge(ctx, c, nudgeConfig, target, buildPLR, buildResult)).To(Succeed())

			updated := &v1beta2.NudgeConfig{}
			Expect(c.Get(ctx, types.NamespacedName{Name: nudgeConfig.Name, Namespace: namespace}, updated)).To(Succeed())
			// Old Completed batch replaced by new Accumulating batch; other target kept.
			Expect(updated.Status.ActiveBatches).To(HaveLen(2))
			var sawAccumulating, sawOther bool
			for _, b := range updated.Status.ActiveBatches {
				switch {
				case b.Target == target && b.Phase == v1beta2.BatchPhaseAccumulating:
					Expect(b.BatchID).NotTo(Equal("prev-done"))
					sawAccumulating = true
				case b.Target == otherTarget && b.BatchID == "other-firing":
					sawOther = true
				}
			}
			Expect(sawAccumulating).To(BeTrue())
			Expect(sawOther).To(BeTrue())
		})

		It("should remove the failed batch for a target when a new build is recorded", func() {
			old := metav1.NewTime(time.Now().Add(-2 * time.Hour))
			nudgeConfig.Status.ActiveBatches = []v1beta2.ActiveBatch{{
				Target:       target,
				BatchID:      "prev-failed",
				Phase:        v1beta2.BatchPhaseFailed,
				CreatedAt:    old,
				HardDeadline: metav1.NewTime(old.Add(4 * time.Hour)),
			}}
			c := newClient(nudgeConfig, buildPLR)

			Expect(RecordBuildForBatchedNudge(ctx, c, nudgeConfig, target, buildPLR, buildResult)).To(Succeed())

			updated := &v1beta2.NudgeConfig{}
			Expect(c.Get(ctx, types.NamespacedName{Name: nudgeConfig.Name, Namespace: namespace}, updated)).To(Succeed())
			Expect(updated.Status.ActiveBatches).To(HaveLen(1))
			Expect(updated.Status.ActiveBatches[0].Phase).To(Equal(v1beta2.BatchPhaseAccumulating))
			Expect(updated.Status.ActiveBatches[0].BatchID).NotTo(Equal("prev-failed"))
		})
	})
})
