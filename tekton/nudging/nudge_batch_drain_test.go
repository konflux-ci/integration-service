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
	"errors"
	"time"

	konfluxv1beta2 "github.com/konflux-ci/integration-service/api/konflux/v1beta2"
	"github.com/konflux-ci/integration-service/api/v1beta2"
	tektonconsts "github.com/konflux-ci/integration-service/tekton/consts"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	tektonv1 "github.com/tektoncd/pipeline/pkg/apis/pipeline/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

var _ = Describe("removed batch policies", func() {
	var nc *v1beta2.NudgeConfig
	var scheme *runtime.Scheme
	BeforeEach(func() {
		scheme = runtime.NewScheme()
		Expect(konfluxv1beta2.AddToScheme(scheme)).To(Succeed())
		Expect(tektonv1.AddToScheme(scheme)).To(Succeed())
		now := metav1.Now()
		nc = &v1beta2.NudgeConfig{ObjectMeta: metav1.ObjectMeta{Name: "nudge-config", Namespace: "test"}, Status: v1beta2.NudgeConfigStatus{ActiveBatches: []v1beta2.ActiveBatch{{Target: "target", BatchID: "target-1", Phase: v1beta2.BatchPhaseAccumulating, CreatedAt: now, HardDeadline: metav1.NewTime(now.Add(time.Hour)), Accumulated: []v1beta2.AccumulatedEntry{{From: "source", BuildPipelineRun: "build", ImageDigest: "sha256:abc", CapturedAt: now}}}}}}
	})
	It("returns lookup and status errors without discarding captured work", func() {
		base := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(nc).WithObjects(nc)
		c := base.Build()
		missing := nc.DeepCopy()
		missing.Name = "missing"
		Expect(ProcessRemovedBatchPolicies(ctx, c, missing)).To(MatchError(ContainSubstring("loading NudgeConfig for policy drain")))
		broken := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(nc).WithObjects(nc).WithInterceptorFuncs(interceptor.Funcs{
			SubResourcePatch: func(context.Context, client.Client, string, client.Object, client.Patch, ...client.SubResourcePatchOption) error {
				return errors.New("status unavailable")
			},
		}).Build()
		Expect(ProcessRemovedBatchPolicies(ctx, broken, nc)).To(MatchError(ContainSubstring("persisting policy drain")))
		current := &v1beta2.NudgeConfig{}
		Expect(broken.Get(ctx, client.ObjectKeyFromObject(nc), current)).To(Succeed())
		Expect(current.Status.ActiveBatches[0].Phase).To(Equal(v1beta2.BatchPhaseAccumulating))
	})

	It("rejects stale validated and failed captures when the configuration changed", func() {
		nc.UID = "current"
		nc.Generation = 2
		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(nc).WithObjects(nc).Build()
		stale := nc.DeepCopy()
		stale.Generation = 1
		Expect(RecordValidatedSnapshotForBatchedNudge(ctx, c, stale, "target", "source", "snapshot", "sha256:abc")).To(MatchError(ContainSubstring("NudgeConfig changed")))
		Expect(RecordFailedBuildForBatchedNudge(ctx, c, stale, "target", "source", &tektonv1.PipelineRun{ObjectMeta: metav1.ObjectMeta{Name: "build"}}, "failed")).To(MatchError(ContainSubstring("NudgeConfig changed")))
	})

	It("keeps waiting work behind firing and failed batches", func() {
		running := nc.Status.ActiveBatches[0].DeepCopy()
		running.BatchID, running.Phase = "running", v1beta2.BatchPhaseFiring
		nc.Status.ActiveBatches = append([]v1beta2.ActiveBatch{*running}, nc.Status.ActiveBatches...)
		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(nc).WithObjects(nc).Build()
		Expect(ProcessRemovedBatchPolicies(ctx, c, nc)).To(Succeed())
		current := &v1beta2.NudgeConfig{}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(nc), current)).To(Succeed())
		Expect(current.Status.ActiveBatches[1].Phase).To(Equal(v1beta2.BatchPhaseAccumulating))
		current.Status.ActiveBatches[0].Phase = v1beta2.BatchPhaseFailed
		Expect(c.Status().Update(ctx, current)).To(Succeed())
		Expect(ProcessRemovedBatchPolicies(ctx, c, current)).To(Succeed())
		Expect(c.Get(ctx, client.ObjectKeyFromObject(nc), current)).To(Succeed())
		Expect(current.Status.ActiveBatches[1].Phase).To(Equal(v1beta2.BatchPhaseAccumulating))
		Expect(HasPolicyRemovalDrain(current, "target")).To(BeTrue())
		Expect(HasPolicyRemovalDrain(current, "another")).To(BeFalse())
		current.Spec.TargetConfig = []v1beta2.TargetConfig{{Target: "target", BatchPolicy: &v1beta2.BatchPolicy{}}}
		Expect(HasPolicyRemovalDrain(current, "target")).To(BeFalse())
	})
	It("retries a reservation conflict and keeps a replay from changing its payload", func() {
		count := 0
		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(nc).WithObjects(nc).WithInterceptorFuncs(interceptor.Funcs{
			SubResourcePatch: func(ctx context.Context, c client.Client, subresource string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
				count++
				if count == 1 {
					return apierrors.NewConflict(schema.GroupResource{Resource: "nudgeconfigs"}, obj.GetName(), errors.New("conflict"))
				}
				return c.SubResource(subresource).Patch(ctx, obj, patch, opts...)
			},
		}).Build()
		Expect(ProcessRemovedBatchPolicies(ctx, c, nc)).To(Succeed())
		Expect(count).To(Equal(2))
		current := &v1beta2.NudgeConfig{}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(nc), current)).To(Succeed())
		before := current.Status.ActiveBatches[0].DeepCopy()
		build := &tektonv1.PipelineRun{ObjectMeta: metav1.ObjectMeta{Name: "build", Namespace: "test"}}
		Expect(RecordBuildForBatchedNudge(ctx, c, current, "target", build, &NudgeBuildResult{SourceComponentName: "source", Digest: "sha256:abc", BuiltImageRepository: "different"})).To(Succeed())
		Expect(c.Get(ctx, client.ObjectKeyFromObject(nc), current)).To(Succeed())
		Expect(current.Status.ActiveBatches[0]).To(Equal(*before))
		Expect(RecordValidatedSnapshotForBatchedNudge(ctx, c, current, "target", "source", "build", "sha256:abc")).To(Succeed())
		Expect(c.Get(ctx, client.ObjectKeyFromObject(nc), current)).To(Succeed())
		Expect(current.Status.ActiveBatches[0]).To(Equal(*before))
	})
	It("continues draining other targets when one delivery lookup fails", func() {
		first := &nc.Status.ActiveBatches[0]
		first.Phase, first.DrainPending = v1beta2.BatchPhaseFiring, true
		first.NudgePipelineRun = BatchedNudgePipelineRunName(first.BatchID, 0)
		second := first.DeepCopy()
		second.Target, second.BatchID = "other", "other-1"
		second.NudgePipelineRun = BatchedNudgePipelineRunName(second.BatchID, 0)
		nc.Status.ActiveBatches = append(nc.Status.ActiveBatches, *second)
		delivery := &tektonv1.PipelineRun{ObjectMeta: metav1.ObjectMeta{Name: second.NudgePipelineRun, Namespace: "test", Labels: map[string]string{tektonconsts.NudgeTypeLabel: tektonconsts.NudgePipelineRunTypeValue}, Annotations: map[string]string{tektonconsts.NudgeBatchIDAnnotation: second.BatchID}}}
		base := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(nc).WithObjects(nc, delivery).Build()
		c := interceptor.NewClient(base, interceptor.Funcs{Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*tektonv1.PipelineRun); ok && key.Name == first.NudgePipelineRun {
				return apierrors.NewServiceUnavailable("lookup unavailable")
			}
			return cl.Get(ctx, key, obj, opts...)
		}})
		Expect(ProcessRemovedBatchPolicies(ctx, c, nc)).To(HaveOccurred())
		current := &v1beta2.NudgeConfig{}
		Expect(base.Get(ctx, client.ObjectKeyFromObject(nc), current)).To(Succeed())
		Expect(current.Status.ActiveBatches[0].DrainPending).To(BeTrue())
		Expect(current.Status.ActiveBatches[1].DrainPending).To(BeFalse())
	})

	It("does not capture a build after a conflicting policy removal", func() {
		nc.UID = "original"
		nc.Generation = 1
		nc.Spec.TargetConfig = []v1beta2.TargetConfig{{Target: "target", BatchPolicy: &v1beta2.BatchPolicy{}}}
		nc.Status.ActiveBatches = nil
		changed := false
		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(nc).WithObjects(nc).WithInterceptorFuncs(interceptor.Funcs{
			SubResourcePatch: func(ctx context.Context, c client.Client, subresource string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
				if !changed {
					changed = true
					latest := &v1beta2.NudgeConfig{}
					if err := c.Get(ctx, client.ObjectKeyFromObject(nc), latest); err != nil {
						return err
					}
					latest.Spec.TargetConfig = nil
					latest.Generation = 2
					if err := c.Update(ctx, latest); err != nil {
						return err
					}
					return apierrors.NewConflict(schema.GroupResource{Resource: "nudgeconfigs"}, obj.GetName(), errors.New("policy changed"))
				}
				return c.SubResource(subresource).Patch(ctx, obj, patch, opts...)
			},
		}).Build()
		build := &tektonv1.PipelineRun{ObjectMeta: metav1.ObjectMeta{Name: "build", Namespace: "test"}}
		err := RecordBuildForBatchedNudge(ctx, c, nc, "target", build, &NudgeBuildResult{SourceComponentName: "source", Digest: "sha256:abc"})
		Expect(err).To(MatchError(ContainSubstring("NudgeConfig changed")))
		current := &v1beta2.NudgeConfig{}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(nc), current)).To(Succeed())
		Expect(current.Status.ActiveBatches).To(BeEmpty())
	})

	It("preserves and adopts an already recorded delivery identity", func() {
		nc.Status.ActiveBatches[0].NudgePipelineRun = "existing-delivery"
		delivery := &tektonv1.PipelineRun{ObjectMeta: metav1.ObjectMeta{Name: "existing-delivery", Namespace: "test", Labels: map[string]string{tektonconsts.NudgeTypeLabel: tektonconsts.NudgePipelineRunTypeValue}, Annotations: map[string]string{tektonconsts.NudgeBatchIDAnnotation: "target-1"}}}
		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(nc).WithObjects(nc, delivery).Build()
		Expect(ProcessRemovedBatchPolicies(ctx, c, nc)).To(Succeed())
		current := &v1beta2.NudgeConfig{}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(nc), current)).To(Succeed())
		Expect(current.Status.ActiveBatches[0].NudgePipelineRun).To(Equal(delivery.Name))
		Expect(ProcessRemovedBatchPolicies(ctx, c, current)).To(Succeed())
		Expect(c.Get(ctx, client.ObjectKeyFromObject(nc), current)).To(Succeed())
		Expect(current.Status.ActiveBatches[0].DrainPending).To(BeFalse())
		Expect(current.Status.ActiveBatches[0].NudgePipelineRun).To(Equal(delivery.Name))
	})

	It("resumes a reserved delivery even if the policy is restored", func() {
		nc.Status.ActiveBatches[0].Phase = v1beta2.BatchPhaseFiring
		nc.Status.ActiveBatches[0].DrainPending = true
		nc.Status.ActiveBatches[0].NudgePipelineRun = BatchedNudgePipelineRunName("target-1", 0)
		nc.Spec.TargetConfig = []v1beta2.TargetConfig{{Target: "target", BatchPolicy: &v1beta2.BatchPolicy{}}}
		delivery := &tektonv1.PipelineRun{ObjectMeta: metav1.ObjectMeta{Name: nc.Status.ActiveBatches[0].NudgePipelineRun, Namespace: "test", Labels: map[string]string{tektonconsts.NudgeTypeLabel: tektonconsts.NudgePipelineRunTypeValue}, Annotations: map[string]string{tektonconsts.NudgeBatchIDAnnotation: "target-1"}}}
		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(nc).WithObjects(nc, delivery).Build()
		Expect(ProcessRemovedBatchPolicies(ctx, c, nc)).To(Succeed())
		current := &v1beta2.NudgeConfig{}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(nc), current)).To(Succeed())
		Expect(current.Status.ActiveBatches[0].DrainPending).To(BeFalse())
		Expect(current.Status.ActiveBatches[0].NudgePipelineRun).To(Equal(delivery.Name))
	})
	It("cleans up failed remnants that have no recoverable successful content", func() {
		nc.Status.ActiveBatches[0].Phase = v1beta2.BatchPhaseFailed
		nc.Status.ActiveBatches[0].Accumulated = nil
		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(nc).WithObjects(nc).Build()
		Expect(ProcessRemovedBatchPolicies(ctx, c, nc)).To(Succeed())
		current := &v1beta2.NudgeConfig{}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(nc), current)).To(Succeed())
		Expect(current.Status.ActiveBatches).To(BeEmpty())
	})

	It("removes completed batches but retains old failed work for recovery", func() {
		completed := nc.Status.ActiveBatches[0].DeepCopy()
		completed.BatchID, completed.Phase = "completed", v1beta2.BatchPhaseCompleted
		failed := nc.Status.ActiveBatches[0].DeepCopy()
		failed.BatchID, failed.Phase = "failed", v1beta2.BatchPhaseFailed
		failed.CreatedAt = metav1.NewTime(time.Now().Add(-48 * time.Hour))
		nc.Status.ActiveBatches = []v1beta2.ActiveBatch{*completed, *failed}
		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(nc).WithObjects(nc).Build()
		Expect(ProcessRemovedBatchPolicies(ctx, c, nc)).To(Succeed())
		Expect(PruneTerminalBatches(ctx, c, nc)).To(Succeed())
		current := &v1beta2.NudgeConfig{}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(nc), current)).To(Succeed())
		Expect(current.Status.ActiveBatches).To(HaveLen(1))
		Expect(current.Status.ActiveBatches[0].BatchID).To(Equal("failed"))
	})
})
