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

package nudgeconfig

import (
	"context"
	"errors"
	"fmt"
	"time"

	konfluxv1beta2 "github.com/konflux-ci/integration-service/api/konflux/v1beta2"
	"github.com/konflux-ci/integration-service/api/v1beta2"
	tektonconsts "github.com/konflux-ci/integration-service/tekton/consts"
	nudging "github.com/konflux-ci/integration-service/tekton/nudging"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	tektonv1 "github.com/tektoncd/pipeline/pkg/apis/pipeline/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
)

var _ = Describe("NudgeConfig reconciler", func() {
	var (
		scheme     *runtime.Scheme
		reconciler *Reconciler
	)

	BeforeEach(func() {
		scheme = runtime.NewScheme()
		Expect(v1beta2.AddToScheme(scheme)).To(Succeed())
		Expect(konfluxv1beta2.AddToScheme(scheme)).To(Succeed())
		Expect(tektonv1.AddToScheme(scheme)).To(Succeed())
		reconciler = &Reconciler{
			Log: logf.Log,
		}
	})

	newClient := func(objects ...client.Object) client.Client {
		// These tests exercise normal configured batches. Explicitly opt their
		// targets into batching so they are not interpreted as policy removals.
		for _, obj := range objects {
			if nc, ok := obj.(*v1beta2.NudgeConfig); ok {
				for _, batch := range nc.Status.ActiveBatches {
					if !nc.Spec.IsTargetBatched(batch.Target) {
						nc.Spec.TargetConfig = append(nc.Spec.TargetConfig, v1beta2.TargetConfig{Target: batch.Target, BatchPolicy: &v1beta2.BatchPolicy{}})
					}
				}
			}
		}
		builder := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&v1beta2.NudgeConfig{})
		if len(objects) > 0 {
			builder = builder.WithObjects(objects...)
		}
		return builder.Build()
	}

	It("reserves a removed-policy batch before handling a simultaneous force-fire", func() {
		now := metav1.Now()
		nc := &v1beta2.NudgeConfig{
			ObjectMeta: metav1.ObjectMeta{Name: v1beta2.NudgeConfigSingletonName, Namespace: "default"},
			Spec:       v1beta2.NudgeConfigSpec{Actions: &v1beta2.Actions{ForceFire: &v1beta2.ForceFireAction{Target: "bundle"}}},
			Status:     v1beta2.NudgeConfigStatus{ActiveBatches: []v1beta2.ActiveBatch{{Target: "bundle", BatchID: "drain", Phase: v1beta2.BatchPhaseBlocked, CreatedAt: now, HardDeadline: metav1.NewTime(now.Add(time.Hour)), Accumulated: []v1beta2.AccumulatedEntry{{From: "source", BuildPipelineRun: "build", ImageDigest: "sha256:abc", CapturedAt: now}}}}},
		}
		reconciler.Client = fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(nc).WithObjects(nc).Build()
		result, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(nc)})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(Equal(minBatchRequeue))
		current := &v1beta2.NudgeConfig{}
		Expect(reconciler.Client.Get(ctx, client.ObjectKeyFromObject(nc), current)).To(Succeed())
		Expect(current.Status.ActiveBatches[0].Phase).To(Equal(v1beta2.BatchPhaseFiring))
		Expect(current.Status.ActiveBatches[0].DrainPending).To(BeTrue())
		Expect(current.Spec.Actions.ForceFire).NotTo(BeNil())
	})

	Context("When the NudgeConfig does not exist", func() {
		It("should complete without error", func() {
			reconciler.Client = newClient()
			result, err := reconciler.Reconcile(ctx, ctrl.Request{
				NamespacedName: types.NamespacedName{Name: v1beta2.NudgeConfigSingletonName, Namespace: "missing-ns"},
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(BeZero())
		})
	})

	Context("When an accumulating batch is not yet due", func() {
		It("should requeue after the minimum batch interval", func() {
			now := metav1.Now()
			futureFire := metav1.NewTime(now.Add(30 * time.Minute))
			nudgeConfig := &v1beta2.NudgeConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name:      v1beta2.NudgeConfigSingletonName,
					Namespace: "default",
				},
				Spec: v1beta2.NudgeConfigSpec{},
				Status: v1beta2.NudgeConfigStatus{
					ActiveBatches: []v1beta2.ActiveBatch{
						{
							Target:       "bundle",
							BatchID:      "batch-1",
							Phase:        v1beta2.BatchPhaseAccumulating,
							CreatedAt:    now,
							FireAt:       &futureFire,
							HardDeadline: metav1.NewTime(now.Add(time.Hour)),
							Accumulated: []v1beta2.AccumulatedEntry{
								{From: "a", ImageDigest: "sha256:1", BuildPipelineRun: "plr-1", CapturedAt: now},
							},
						},
					},
				},
			}
			reconciler.Client = newClient(nudgeConfig)

			result, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(nudgeConfig)})
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(BeNumerically(">=", minBatchRequeue))
		})

		It("should requeue near hardDeadline when it precedes fireAt", func() {
			now := metav1.Now()
			laterFire := metav1.NewTime(now.Add(2 * time.Hour))
			soonerDeadline := metav1.NewTime(now.Add(10 * time.Minute))
			nudgeConfig := &v1beta2.NudgeConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name:      v1beta2.NudgeConfigSingletonName,
					Namespace: "default",
				},
				Spec: v1beta2.NudgeConfigSpec{},
				Status: v1beta2.NudgeConfigStatus{
					ActiveBatches: []v1beta2.ActiveBatch{
						{
							Target:       "bundle",
							BatchID:      "deadline-first",
							Phase:        v1beta2.BatchPhaseAccumulating,
							CreatedAt:    now,
							FireAt:       &laterFire,
							HardDeadline: soonerDeadline,
							Accumulated: []v1beta2.AccumulatedEntry{
								{From: "a", ImageDigest: "sha256:1", BuildPipelineRun: "plr-1", CapturedAt: now},
							},
						},
					},
				},
			}
			reconciler.Client = newClient(nudgeConfig)

			result, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(nudgeConfig)})
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(BeNumerically(">=", minBatchRequeue))
			Expect(result.RequeueAfter).To(BeNumerically("<", 15*time.Minute))
		})
	})

	Context("When active batches are blocked", func() {
		It("should backfill the BatchBlocked condition during reconcile", func() {
			now := metav1.Now()
			nudgeConfig := &v1beta2.NudgeConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name:      v1beta2.NudgeConfigSingletonName,
					Namespace: "default",
				},
				Spec: v1beta2.NudgeConfigSpec{},
				Status: v1beta2.NudgeConfigStatus{
					ActiveBatches: []v1beta2.ActiveBatch{{
						Target:    "bundle",
						BatchID:   "blocked-batch",
						Phase:     v1beta2.BatchPhaseBlocked,
						CreatedAt: now,
						Failed: []v1beta2.FailedEntry{{
							From:             "operand",
							BuildPipelineRun: "plr-fail",
							Reason:           "failed",
							CapturedAt:       now,
						}},
					}},
				},
			}
			reconciler.Client = newClient(nudgeConfig)

			_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(nudgeConfig)})
			Expect(err).NotTo(HaveOccurred())

			updated := &v1beta2.NudgeConfig{}
			Expect(reconciler.Client.Get(ctx, client.ObjectKeyFromObject(nudgeConfig), updated)).To(Succeed())
			cond := meta.FindStatusCondition(updated.Status.Conditions, v1beta2.NudgeConfigConditionBatchBlocked)
			Expect(cond).NotTo(BeNil())
			Expect(cond.Status).To(Equal(metav1.ConditionTrue))
			Expect(cond.Message).To(ContainSubstring("bundle"))
			Expect(cond.Message).To(ContainSubstring("operand"))
		})

		It("should return an error when syncing the BatchBlocked condition fails", func() {
			now := metav1.Now()
			nudgeConfig := &v1beta2.NudgeConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name:      v1beta2.NudgeConfigSingletonName,
					Namespace: "default",
				},
				Status: v1beta2.NudgeConfigStatus{
					ActiveBatches: []v1beta2.ActiveBatch{{
						Target:    "bundle",
						BatchID:   "blocked-batch",
						Phase:     v1beta2.BatchPhaseBlocked,
						CreatedAt: now,
						Failed: []v1beta2.FailedEntry{{
							From:   "operand",
							Reason: "build failed",
						}},
					}},
				},
			}
			reconciler.Client = fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&v1beta2.NudgeConfig{}).
				WithObjects(nudgeConfig).
				WithInterceptorFuncs(interceptor.Funcs{
					SubResourcePatch: func(context.Context, client.Client, string, client.Object, client.Patch, ...client.SubResourcePatchOption) error {
						return fmt.Errorf("status patch unavailable")
					},
				}).Build()

			_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(nudgeConfig)})
			Expect(err).To(MatchError(ContainSubstring("status patch unavailable")))
		})
	})

	Context("When there are no pending batches or actions", func() {
		It("should complete without requeue", func() {
			nudgeConfig := &v1beta2.NudgeConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name:      v1beta2.NudgeConfigSingletonName,
					Namespace: "default",
				},
				Spec: v1beta2.NudgeConfigSpec{},
			}
			reconciler.Client = newClient(nudgeConfig)

			result, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(nudgeConfig)})
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(BeZero())
		})
	})

	Context("When a Firing batch is active", func() {
		It("should requeue at the minimum batch interval", func() {
			// A Firing batch with a still-running PLR keeps the controller in the
			// minBatchRequeue loop via HasFiringNudgeBatches → NextBatchWakeDuration.
			now := metav1.Now()
			nudgePLRName := "nudge-batch-firing-active"
			runningPLR := &tektonv1.PipelineRun{
				// CompletionTime is nil — the PLR is still running.
				ObjectMeta: metav1.ObjectMeta{Name: nudgePLRName, Namespace: "default", Labels: map[string]string{tektonconsts.NudgeTypeLabel: tektonconsts.NudgePipelineRunTypeValue}, Annotations: map[string]string{tektonconsts.NudgeBatchIDAnnotation: "batch-firing"}},
			}
			nudgeConfig := &v1beta2.NudgeConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name:      v1beta2.NudgeConfigSingletonName,
					Namespace: "default",
				},
				Spec: v1beta2.NudgeConfigSpec{},
				Status: v1beta2.NudgeConfigStatus{
					ActiveBatches: []v1beta2.ActiveBatch{
						{
							Target:           "bundle",
							BatchID:          "batch-firing",
							Phase:            v1beta2.BatchPhaseFiring,
							CreatedAt:        now,
							HardDeadline:     metav1.NewTime(now.Add(time.Hour)),
							NudgePipelineRun: nudgePLRName,
							Accumulated: []v1beta2.AccumulatedEntry{
								{From: "src", ImageDigest: "sha256:1", BuildPipelineRun: "build-plr", CapturedAt: now},
							},
						},
					},
				},
			}
			reconciler.Client = newClient(nudgeConfig, runningPLR)

			result, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(nudgeConfig)})
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(minBatchRequeue))
		})
	})

	It("clears stale forceFire feedback when no action is present", func() {
		nudgeConfig := &v1beta2.NudgeConfig{
			ObjectMeta: metav1.ObjectMeta{Name: v1beta2.NudgeConfigSingletonName, Namespace: "default"},
			Status: v1beta2.NudgeConfigStatus{Conditions: []metav1.Condition{
				{Type: v1beta2.NudgeConfigConditionForceFireRejected, Status: metav1.ConditionTrue},
				{Type: v1beta2.NudgeConfigConditionForceFireIgnored, Status: metav1.ConditionTrue},
			}},
		}
		reconciler.Client = newClient(nudgeConfig)
		_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(nudgeConfig)})
		Expect(err).NotTo(HaveOccurred())
		updated := &v1beta2.NudgeConfig{}
		Expect(reconciler.Client.Get(ctx, client.ObjectKeyFromObject(nudgeConfig), updated)).To(Succeed())
		Expect(meta.FindStatusCondition(updated.Status.Conditions, v1beta2.NudgeConfigConditionForceFireRejected)).To(BeNil())
		Expect(meta.FindStatusCondition(updated.Status.Conditions, v1beta2.NudgeConfigConditionForceFireIgnored)).To(BeNil())
	})

	It("returns receipt and orphan-condition read errors to trigger a retry", func() {
		for _, failureAt := range []int{2, 3} {
			nc := &v1beta2.NudgeConfig{ObjectMeta: metav1.ObjectMeta{Name: v1beta2.NudgeConfigSingletonName, Namespace: "default"}}
			reads := 0
			reconciler.Client = fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(nc).WithObjects(nc).WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					reads++
					if reads == failureAt {
						return errors.New("injected read failure")
					}
					return c.Get(ctx, key, obj, opts...)
				},
			}).Build()
			_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(nc)})
			Expect(err).To(MatchError(ContainSubstring("injected read failure")))
		}
	})

	It("clears a consumed forceFire receipt after the action was already removed", func() {
		nc := &v1beta2.NudgeConfig{ObjectMeta: metav1.ObjectMeta{Name: v1beta2.NudgeConfigSingletonName, Namespace: "default"}, Status: v1beta2.NudgeConfigStatus{ForceFireReceipt: &v1beta2.ForceFireReceipt{Request: "consumed", Disposition: string(nudging.ForceFireIgnored)}}}
		reconciler.Client = newClient(nc)
		_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(nc)})
		Expect(err).NotTo(HaveOccurred())
		current := &v1beta2.NudgeConfig{}
		Expect(reconciler.Client.Get(ctx, client.ObjectKeyFromObject(nc), current)).To(Succeed())
		Expect(current.Status.ForceFireReceipt).To(BeNil())
	})

	It("returns a rejected feedback persistence error without consuming the action", func() {
		partial := false
		nc := &v1beta2.NudgeConfig{
			ObjectMeta: metav1.ObjectMeta{Name: v1beta2.NudgeConfigSingletonName, Namespace: "default"},
			Spec:       v1beta2.NudgeConfigSpec{TargetConfig: []v1beta2.TargetConfig{{Target: "target", BatchPolicy: &v1beta2.BatchPolicy{}}}, Actions: &v1beta2.Actions{ForceFire: &v1beta2.ForceFireAction{Target: "target", IncludePartial: &partial}}},
			Status:     v1beta2.NudgeConfigStatus{ActiveBatches: []v1beta2.ActiveBatch{{Target: "target", BatchID: "blocked", Phase: v1beta2.BatchPhaseBlocked, Failed: []v1beta2.FailedEntry{{From: "source"}}}}},
		}
		base := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&v1beta2.NudgeConfig{}).WithObjects(nc)
		patches := 0
		reconciler.Client = base.WithInterceptorFuncs(interceptor.Funcs{SubResourcePatch: func(ctx context.Context, c client.Client, resource string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
			patches++
			if patches == 2 {
				return errors.New("feedback unavailable")
			}
			return c.SubResource(resource).Patch(ctx, obj, patch, opts...)
		}}).Build()
		_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(nc)})
		Expect(err).To(MatchError(ContainSubstring("feedback unavailable")))
	})

	It("returns an ignored feedback persistence error without consuming the action", func() {
		nc := &v1beta2.NudgeConfig{ObjectMeta: metav1.ObjectMeta{Name: v1beta2.NudgeConfigSingletonName, Namespace: "default"}, Spec: v1beta2.NudgeConfigSpec{Actions: &v1beta2.Actions{ForceFire: &v1beta2.ForceFireAction{Target: "target"}}}, Status: v1beta2.NudgeConfigStatus{ActiveBatches: []v1beta2.ActiveBatch{{Target: "target", Phase: v1beta2.BatchPhaseFiring}}}}
		base := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&v1beta2.NudgeConfig{}).WithObjects(nc)
		patches := 0
		reconciler.Client = base.WithInterceptorFuncs(interceptor.Funcs{SubResourcePatch: func(ctx context.Context, c client.Client, resource string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
			patches++
			if patches == 2 {
				return errors.New("feedback unavailable")
			}
			return c.SubResource(resource).Patch(ctx, obj, patch, opts...)
		}}).Build()
		_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(nc)})
		Expect(err).To(MatchError(ContainSubstring("feedback unavailable")))
	})

	It("returns an action clear failure after recording ignored feedback", func() {
		nc := &v1beta2.NudgeConfig{ObjectMeta: metav1.ObjectMeta{Name: v1beta2.NudgeConfigSingletonName, Namespace: "default"}, Spec: v1beta2.NudgeConfigSpec{Actions: &v1beta2.Actions{ForceFire: &v1beta2.ForceFireAction{Target: "missing"}}}}
		base := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&v1beta2.NudgeConfig{}).WithObjects(nc)
		reconciler.Client = base.WithInterceptorFuncs(interceptor.Funcs{Patch: func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
			return errors.New("action clear unavailable")
		}}).Build()
		_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(nc)})
		Expect(err).To(MatchError(ContainSubstring("action clear unavailable")))
	})

	It("returns stale feedback cleanup errors", func() {
		for _, condition := range []string{v1beta2.NudgeConfigConditionForceFireRejected, v1beta2.NudgeConfigConditionForceFireIgnored} {
			nc := &v1beta2.NudgeConfig{ObjectMeta: metav1.ObjectMeta{Name: v1beta2.NudgeConfigSingletonName, Namespace: "default"}, Status: v1beta2.NudgeConfigStatus{Conditions: []metav1.Condition{{Type: condition, Status: metav1.ConditionTrue}}}}
			base := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&v1beta2.NudgeConfig{}).WithObjects(nc)
			reconciler.Client = base.WithInterceptorFuncs(interceptor.Funcs{SubResourcePatch: func(context.Context, client.Client, string, client.Object, client.Patch, ...client.SubResourcePatchOption) error {
				return errors.New("cleanup unavailable")
			}}).Build()
			_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(nc)})
			Expect(err).To(MatchError(ContainSubstring("cleanup unavailable")))
		}
	})

	Context("When forceFire succeeds", func() {
		It("should requeue a forceFire action superseded while it is being read", func() {
			nudgeConfig := &v1beta2.NudgeConfig{
				ObjectMeta: metav1.ObjectMeta{Name: v1beta2.NudgeConfigSingletonName, Namespace: "default", UID: "original"},
				Spec: v1beta2.NudgeConfigSpec{Actions: &v1beta2.Actions{
					ForceFire: &v1beta2.ForceFireAction{Target: "bundle"},
				}},
			}
			getCount := 0
			base := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&v1beta2.NudgeConfig{}).WithObjects(nudgeConfig)
			reconciler.Client = base.WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if err := c.Get(ctx, key, obj, opts...); err != nil {
						return err
					}
					if _, ok := obj.(*v1beta2.NudgeConfig); ok {
						getCount++
						if getCount == 3 {
							obj.(*v1beta2.NudgeConfig).UID = "replacement"
						}
					}
					return nil
				},
			}).Build()

			result, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(nudgeConfig)})
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(minBatchRequeue))
		})

		It("should retain a rejected action when recording feedback fails", func() {
			nudgeConfig := &v1beta2.NudgeConfig{
				ObjectMeta: metav1.ObjectMeta{Name: v1beta2.NudgeConfigSingletonName, Namespace: "default"},
				Spec: v1beta2.NudgeConfigSpec{Actions: &v1beta2.Actions{
					ForceFire: &v1beta2.ForceFireAction{Target: "missing-target"},
				}},
			}
			base := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&v1beta2.NudgeConfig{}).WithObjects(nudgeConfig)
			reconciler.Client = base.WithInterceptorFuncs(interceptor.Funcs{
				SubResourcePatch: func(context.Context, client.Client, string, client.Object, client.Patch, ...client.SubResourcePatchOption) error {
					return errors.New("status unavailable")
				},
			}).Build()

			_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(nudgeConfig)})
			Expect(err).To(MatchError(ContainSubstring("status unavailable")))
			updated := &v1beta2.NudgeConfig{}
			Expect(reconciler.Client.Get(ctx, client.ObjectKeyFromObject(nudgeConfig), updated)).To(Succeed())
			Expect(updated.Spec.Actions.ForceFire).NotTo(BeNil())
		})

		It("should not supersede an action after an unrelated generation change", func() {
			nudgeConfig := &v1beta2.NudgeConfig{
				ObjectMeta: metav1.ObjectMeta{Name: v1beta2.NudgeConfigSingletonName, Namespace: "default"},
				Spec: v1beta2.NudgeConfigSpec{Actions: &v1beta2.Actions{
					ForceFire: &v1beta2.ForceFireAction{Target: "bundle"},
				}},
			}
			getCount := 0
			base := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&v1beta2.NudgeConfig{}).WithObjects(nudgeConfig)
			reconciler.Client = base.WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					getCount++
					if err := c.Get(ctx, key, obj, opts...); err != nil {
						return err
					}
					if getCount == 2 {
						obj.(*v1beta2.NudgeConfig).Generation++
					}
					return nil
				},
			}).Build()

			result, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(nudgeConfig)})
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(BeZero())
		})

		It("should fire a strict forceFire action when observed sources have no failures", func() {
			now := metav1.Now()
			includePartial := false
			buildPLR := &tektonv1.PipelineRun{
				ObjectMeta: metav1.ObjectMeta{Name: "force-fire-build", Namespace: "default", UID: types.UID("force-fire-uid")},
			}
			target := "bundle"
			plrName := nudging.BatchedNudgePipelineRunName("force-fire-batch", 0)
			nudgeConfig := &v1beta2.NudgeConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name:      v1beta2.NudgeConfigSingletonName,
					Namespace: "default",
				},
				Spec: v1beta2.NudgeConfigSpec{
					Actions: &v1beta2.Actions{
						ForceFire: &v1beta2.ForceFireAction{Target: target, IncludePartial: &includePartial},
					},
				},
				Status: v1beta2.NudgeConfigStatus{
					ActiveBatches: []v1beta2.ActiveBatch{
						{
							Target:       target,
							BatchID:      "force-fire-batch",
							Phase:        v1beta2.BatchPhaseAccumulating,
							CreatedAt:    now,
							HardDeadline: metav1.NewTime(now.Add(time.Hour)),
							Accumulated: []v1beta2.AccumulatedEntry{
								{From: "source", ImageDigest: "sha256:abc", BuildPipelineRun: buildPLR.Name, CapturedAt: now},
							},
						},
					},
				},
			}
			existingPLR := &tektonv1.PipelineRun{ObjectMeta: metav1.ObjectMeta{Name: plrName, Namespace: "default", Labels: map[string]string{tektonconsts.NudgeTypeLabel: tektonconsts.NudgePipelineRunTypeValue}, Annotations: map[string]string{tektonconsts.NudgeBatchIDAnnotation: "force-fire-batch"}}}
			reconciler.Client = newClient(nudgeConfig, buildPLR, existingPLR)

			result, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(nudgeConfig)})
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(BeNumerically(">=", minBatchRequeue))

			updated := &v1beta2.NudgeConfig{}
			Expect(reconciler.Client.Get(ctx, client.ObjectKeyFromObject(nudgeConfig), updated)).To(Succeed())
			Expect(updated.Spec.Actions).To(BeNil())
			Expect(updated.Status.ActiveBatches[0].Phase).To(Equal(v1beta2.BatchPhaseFiring))
		})

		It("should return an error when clearing the processed forceFire receipt fails", func() {
			now := metav1.Now()
			buildPLR := &tektonv1.PipelineRun{ObjectMeta: metav1.ObjectMeta{Name: "receipt-cleanup-build", Namespace: "default"}}
			batchID := "receipt-cleanup"
			nudgeConfig := &v1beta2.NudgeConfig{
				ObjectMeta: metav1.ObjectMeta{Name: v1beta2.NudgeConfigSingletonName, Namespace: "default"},
				Spec:       v1beta2.NudgeConfigSpec{TargetConfig: []v1beta2.TargetConfig{{Target: "bundle", BatchPolicy: &v1beta2.BatchPolicy{}}}, Actions: &v1beta2.Actions{ForceFire: &v1beta2.ForceFireAction{Target: "bundle"}}},
				Status: v1beta2.NudgeConfigStatus{ActiveBatches: []v1beta2.ActiveBatch{{
					Target: "bundle", BatchID: batchID, Phase: v1beta2.BatchPhaseAccumulating, CreatedAt: now,
					HardDeadline: metav1.NewTime(now.Add(time.Hour)),
					Accumulated:  []v1beta2.AccumulatedEntry{{From: "source", ImageDigest: "sha256:abc", BuildPipelineRun: buildPLR.Name, CapturedAt: now}},
				}}},
			}
			plrName := nudging.BatchedNudgePipelineRunName(batchID, 0)
			existingPLR := &tektonv1.PipelineRun{ObjectMeta: metav1.ObjectMeta{
				Name: plrName, Namespace: "default", Labels: map[string]string{tektonconsts.NudgeTypeLabel: tektonconsts.NudgePipelineRunTypeValue}, Annotations: map[string]string{tektonconsts.NudgeBatchIDAnnotation: batchID},
			}}
			statusPatches := 0
			base := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&v1beta2.NudgeConfig{}).WithObjects(nudgeConfig, buildPLR, existingPLR)
			reconciler.Client = base.WithInterceptorFuncs(interceptor.Funcs{
				SubResourcePatch: func(ctx context.Context, c client.Client, subresource string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
					if subresource == "status" {
						statusPatches++
						if statusPatches == 2 {
							return errors.New("receipt cleanup unavailable")
						}
					}
					return c.SubResource(subresource).Patch(ctx, obj, patch, opts...)
				},
			}).Build()

			_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(nudgeConfig)})
			Expect(err).To(MatchError(ContainSubstring("receipt cleanup unavailable")))
		})
	})

	Context("When a forceFire action cannot be satisfied", func() {
		It("should consume an empty eligible forceFire action without rejecting it", func() {
			now := metav1.Now()
			target := "bundle"
			nudgeConfig := &v1beta2.NudgeConfig{
				ObjectMeta: metav1.ObjectMeta{Name: v1beta2.NudgeConfigSingletonName, Namespace: "default"},
				Spec: v1beta2.NudgeConfigSpec{Actions: &v1beta2.Actions{
					ForceFire: &v1beta2.ForceFireAction{Target: target},
				}},
				Status: v1beta2.NudgeConfigStatus{ActiveBatches: []v1beta2.ActiveBatch{{
					Target: target, BatchID: "empty-eligible", Phase: v1beta2.BatchPhaseAccumulating,
					Accumulated: []v1beta2.AccumulatedEntry{{
						From: "source", ImageDigest: "sha256:old", BuildPipelineRun: "previous-success", CapturedAt: now,
					}},
					Failed: []v1beta2.FailedEntry{{
						From: "source", BuildPipelineRun: "current-failure", Reason: "build failed", CapturedAt: now,
					}},
				}}},
			}
			reconciler.Client = newClient(nudgeConfig)

			_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(nudgeConfig)})
			Expect(err).NotTo(HaveOccurred())

			updated := &v1beta2.NudgeConfig{}
			Expect(reconciler.Client.Get(ctx, client.ObjectKeyFromObject(nudgeConfig), updated)).To(Succeed())
			Expect(updated.Spec.Actions).To(BeNil())
			Expect(updated.Status.ActiveBatches).To(BeEmpty())
			Expect(meta.FindStatusCondition(updated.Status.Conditions, v1beta2.NudgeConfigConditionForceFireRejected)).To(BeNil())
		})

		It("should clear the action and record ForceFireIgnored", func() {
			nudgeConfig := &v1beta2.NudgeConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name:      v1beta2.NudgeConfigSingletonName,
					Namespace: "default",
				},
				Spec: v1beta2.NudgeConfigSpec{
					Actions: &v1beta2.Actions{
						ForceFire: &v1beta2.ForceFireAction{Target: "missing-target"},
					},
				},
				Status: v1beta2.NudgeConfigStatus{Conditions: []metav1.Condition{{
					Type: v1beta2.NudgeConfigConditionForceFireRejected, Status: metav1.ConditionTrue,
					Reason: "Rejected", Message: "feedback from the previous request",
				}}},
			}
			reconciler.Client = newClient(nudgeConfig)

			result, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(nudgeConfig)})
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(BeZero())

			updated := &v1beta2.NudgeConfig{}
			Expect(reconciler.Client.Get(ctx, client.ObjectKeyFromObject(nudgeConfig), updated)).To(Succeed())
			Expect(updated.Spec.Actions).To(BeNil())
			cond := meta.FindStatusCondition(updated.Status.Conditions, v1beta2.NudgeConfigConditionForceFireIgnored)
			Expect(cond).NotTo(BeNil())
			Expect(cond.Status).To(Equal(metav1.ConditionTrue))
			priorFeedback := meta.FindStatusCondition(updated.Status.Conditions, v1beta2.NudgeConfigConditionForceFireRejected)
			Expect(priorFeedback).NotTo(BeNil())
			Expect(priorFeedback.Message).To(Equal("feedback from the previous request"))
		})

		It("should reject a strict forceFire action without changing a blocked batch", func() {
			now := metav1.Now()
			includePartial := false
			nudgeConfig := &v1beta2.NudgeConfig{
				ObjectMeta: metav1.ObjectMeta{Name: v1beta2.NudgeConfigSingletonName, Namespace: "default"},
				Spec: v1beta2.NudgeConfigSpec{Actions: &v1beta2.Actions{
					ForceFire: &v1beta2.ForceFireAction{Target: "bundle", IncludePartial: &includePartial},
				}},
				Status: v1beta2.NudgeConfigStatus{
					Conditions: []metav1.Condition{
						{Type: "Valid", Status: metav1.ConditionTrue, Reason: "Validated"},
						{Type: "OrphanedTargetConfig", Status: metav1.ConditionTrue, Reason: "Warning"},
					},
					ActiveBatches: []v1beta2.ActiveBatch{{
						Target: "bundle", BatchID: "strict-blocked", Phase: v1beta2.BatchPhaseBlocked,
						CreatedAt: now, HardDeadline: metav1.NewTime(now.Add(time.Hour)),
						Accumulated: []v1beta2.AccumulatedEntry{{From: "successful", ImageDigest: "sha256:abc", BuildPipelineRun: "build-success", CapturedAt: now}},
						Failed:      []v1beta2.FailedEntry{{From: "failed", BuildPipelineRun: "build-failed", Reason: "build failed", CapturedAt: now}},
					}},
				},
			}
			reconciler.Client = newClient(nudgeConfig)

			_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(nudgeConfig)})
			Expect(err).NotTo(HaveOccurred())

			updated := &v1beta2.NudgeConfig{}
			Expect(reconciler.Client.Get(ctx, client.ObjectKeyFromObject(nudgeConfig), updated)).To(Succeed())
			Expect(updated.Spec.Actions).To(BeNil())
			Expect(updated.Status.ActiveBatches).To(HaveLen(1))
			batch := updated.Status.ActiveBatches[0]
			Expect(batch.Phase).To(Equal(v1beta2.BatchPhaseBlocked))
			Expect(batch.Accumulated).To(HaveLen(1))
			Expect(batch.Failed).To(HaveLen(1))
			Expect(batch.HardDeadline.Time).To(Equal(now.Add(time.Hour).Truncate(time.Second)))
			rejected := meta.FindStatusCondition(updated.Status.Conditions, v1beta2.NudgeConfigConditionForceFireRejected)
			Expect(rejected).NotTo(BeNil())
			Expect(rejected.Message).To(ContainSubstring("failed"))
			Expect(meta.FindStatusCondition(updated.Status.Conditions, "Valid")).NotTo(BeNil())
			Expect(meta.FindStatusCondition(updated.Status.Conditions, "OrphanedTargetConfig")).NotTo(BeNil())
			Expect(meta.FindStatusCondition(updated.Status.Conditions, v1beta2.NudgeConfigConditionBatchBlocked)).NotTo(BeNil())
			var pipelineRuns tektonv1.PipelineRunList
			Expect(reconciler.Client.List(ctx, &pipelineRuns)).To(Succeed())
			Expect(pipelineRuns.Items).To(BeEmpty())
		})

		It("should clear the action and record ForceFireIgnored when the target batch is already firing", func() {
			now := metav1.Now()
			target := "bundle"
			nudgeConfig := &v1beta2.NudgeConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name:      v1beta2.NudgeConfigSingletonName,
					Namespace: "default",
				},
				Spec: v1beta2.NudgeConfigSpec{
					Actions: &v1beta2.Actions{
						ForceFire: &v1beta2.ForceFireAction{Target: target},
					},
				},
				Status: v1beta2.NudgeConfigStatus{
					ActiveBatches: []v1beta2.ActiveBatch{{
						Target:           target,
						BatchID:          "already-firing",
						Phase:            v1beta2.BatchPhaseFiring,
						CreatedAt:        now,
						NudgePipelineRun: "nudge-batch-already-firing",
					}},
				},
			}
			reconciler.Client = newClient(nudgeConfig, &tektonv1.PipelineRun{
				ObjectMeta: metav1.ObjectMeta{Name: "nudge-batch-already-firing", Namespace: "default", Labels: map[string]string{tektonconsts.NudgeTypeLabel: tektonconsts.NudgePipelineRunTypeValue}, Annotations: map[string]string{tektonconsts.NudgeBatchIDAnnotation: "already-firing"}},
			})

			result, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(nudgeConfig)})
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(BeNumerically(">=", minBatchRequeue))

			updated := &v1beta2.NudgeConfig{}
			Expect(reconciler.Client.Get(ctx, client.ObjectKeyFromObject(nudgeConfig), updated)).To(Succeed())
			Expect(updated.Spec.Actions).To(BeNil())
			cond := meta.FindStatusCondition(updated.Status.Conditions, v1beta2.NudgeConfigConditionForceFireIgnored)
			Expect(cond).NotTo(BeNil())
			Expect(cond.Status).To(Equal(metav1.ConditionTrue))
			Expect(cond.Message).To(ContainSubstring("already firing"))
		})

		It("should clear the action and record ForceFireIgnored when the target batch is completed", func() {
			now := metav1.Now()
			target := "bundle"
			nudgeConfig := &v1beta2.NudgeConfig{
				ObjectMeta: metav1.ObjectMeta{Name: v1beta2.NudgeConfigSingletonName, Namespace: "default"},
				Spec: v1beta2.NudgeConfigSpec{Actions: &v1beta2.Actions{
					ForceFire: &v1beta2.ForceFireAction{Target: target},
				}},
				Status: v1beta2.NudgeConfigStatus{ActiveBatches: []v1beta2.ActiveBatch{{
					Target: target, BatchID: "already-completed", Phase: v1beta2.BatchPhaseCompleted,
					CreatedAt: now, CompletedAt: &now,
				}}},
			}
			reconciler.Client = newClient(nudgeConfig)

			_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(nudgeConfig)})
			Expect(err).NotTo(HaveOccurred())

			updated := &v1beta2.NudgeConfig{}
			Expect(reconciler.Client.Get(ctx, client.ObjectKeyFromObject(nudgeConfig), updated)).To(Succeed())
			Expect(updated.Spec.Actions).To(BeNil())
			Expect(updated.Status.ActiveBatches[0].Phase).To(Equal(v1beta2.BatchPhaseCompleted))
			cond := meta.FindStatusCondition(updated.Status.Conditions, v1beta2.NudgeConfigConditionForceFireIgnored)
			Expect(cond).NotTo(BeNil())
			Expect(cond.Message).To(ContainSubstring("already completed"))
		})
		It("should fire an accumulating batch when an older batch for the target is completed", func() {
			now := metav1.Now()
			target := "bundle"
			buildPLR := &tektonv1.PipelineRun{ObjectMeta: metav1.ObjectMeta{Name: "new-batch-build", Namespace: "default"}}
			nudgeConfig := &v1beta2.NudgeConfig{
				ObjectMeta: metav1.ObjectMeta{Name: v1beta2.NudgeConfigSingletonName, Namespace: "default"},
				Spec: v1beta2.NudgeConfigSpec{Actions: &v1beta2.Actions{
					ForceFire: &v1beta2.ForceFireAction{Target: target},
				}},
				Status: v1beta2.NudgeConfigStatus{ActiveBatches: []v1beta2.ActiveBatch{
					{Target: target, BatchID: "old-completed", Phase: v1beta2.BatchPhaseCompleted, CreatedAt: now, CompletedAt: &now},
					{
						Target: target, BatchID: "new-accumulating", Phase: v1beta2.BatchPhaseAccumulating,
						CreatedAt: now, HardDeadline: metav1.NewTime(now.Add(time.Hour)),
						Accumulated: []v1beta2.AccumulatedEntry{{From: "source", ImageDigest: "sha256:abc", BuildPipelineRun: buildPLR.Name, CapturedAt: now}},
					},
				}},
			}
			plrName := nudging.BatchedNudgePipelineRunName("new-accumulating", 0)
			existingPLR := &tektonv1.PipelineRun{ObjectMeta: metav1.ObjectMeta{Name: plrName, Namespace: "default", Labels: map[string]string{tektonconsts.NudgeTypeLabel: tektonconsts.NudgePipelineRunTypeValue}, Annotations: map[string]string{tektonconsts.NudgeBatchIDAnnotation: "new-accumulating"}}}
			reconciler.Client = newClient(nudgeConfig, buildPLR, existingPLR)

			_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(nudgeConfig)})
			Expect(err).NotTo(HaveOccurred())

			updated := &v1beta2.NudgeConfig{}
			Expect(reconciler.Client.Get(ctx, client.ObjectKeyFromObject(nudgeConfig), updated)).To(Succeed())
			Expect(updated.Spec.Actions).To(BeNil())
			Expect(updated.Status.ActiveBatches[0].Phase).To(Equal(v1beta2.BatchPhaseCompleted))
			Expect(updated.Status.ActiveBatches[1].Phase).To(Equal(v1beta2.BatchPhaseFiring))
		})
	})

	Context("When forceFire is applied after a prior rejection", func() {
		It("should still fire the batch and clear spec.actions", func() {
			now := metav1.Now()
			target := "bundle"
			buildPLR := &tektonv1.PipelineRun{
				ObjectMeta: metav1.ObjectMeta{Name: "force-fire-retry-build", Namespace: "default"},
			}
			plrName := nudging.BatchedNudgePipelineRunName("force-fire-retry-batch", 0)
			nudgeConfig := &v1beta2.NudgeConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name:      v1beta2.NudgeConfigSingletonName,
					Namespace: "default",
				},
				Spec: v1beta2.NudgeConfigSpec{
					Actions: &v1beta2.Actions{
						ForceFire: &v1beta2.ForceFireAction{Target: target},
					},
				},
				Status: v1beta2.NudgeConfigStatus{
					Conditions: []metav1.Condition{{
						Type:   v1beta2.NudgeConfigConditionForceFireRejected,
						Status: metav1.ConditionTrue,
						Reason: "Rejected",
					}},
					ActiveBatches: []v1beta2.ActiveBatch{{
						Target:       target,
						BatchID:      "force-fire-retry-batch",
						Phase:        v1beta2.BatchPhaseAccumulating,
						CreatedAt:    now,
						HardDeadline: metav1.NewTime(now.Add(time.Hour)),
						Accumulated: []v1beta2.AccumulatedEntry{
							{From: "source", ImageDigest: "sha256:abc", BuildPipelineRun: buildPLR.Name, CapturedAt: now},
						},
					}},
				},
			}
			existingPLR := &tektonv1.PipelineRun{ObjectMeta: metav1.ObjectMeta{Name: plrName, Namespace: "default", Labels: map[string]string{tektonconsts.NudgeTypeLabel: tektonconsts.NudgePipelineRunTypeValue}, Annotations: map[string]string{tektonconsts.NudgeBatchIDAnnotation: "force-fire-retry-batch"}}}
			reconciler.Client = newClient(nudgeConfig, buildPLR, existingPLR)

			_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(nudgeConfig)})
			Expect(err).NotTo(HaveOccurred())

			updated := &v1beta2.NudgeConfig{}
			Expect(reconciler.Client.Get(ctx, client.ObjectKeyFromObject(nudgeConfig), updated)).To(Succeed())
			Expect(updated.Spec.Actions).To(BeNil())
			Expect(updated.Status.ActiveBatches[0].Phase).To(Equal(v1beta2.BatchPhaseFiring))
		})
	})

	Context("When a completed batch exceeds the retention TTL", func() {
		It("should prune the batch during reconcile", func() {
			now := time.Now()
			old := metav1.NewTime(now.Add(-25 * time.Hour))
			nudgeConfig := &v1beta2.NudgeConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name:      v1beta2.NudgeConfigSingletonName,
					Namespace: "default",
				},
				Spec: v1beta2.NudgeConfigSpec{},
				Status: v1beta2.NudgeConfigStatus{
					ActiveBatches: []v1beta2.ActiveBatch{{
						Target:    "bundle",
						BatchID:   "expired-completed",
						Phase:     v1beta2.BatchPhaseCompleted,
						CreatedAt: old,
					}},
				},
			}
			reconciler.Client = newClient(nudgeConfig)

			result, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(nudgeConfig)})
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(BeZero())

			updated := &v1beta2.NudgeConfig{}
			Expect(reconciler.Client.Get(ctx, client.ObjectKeyFromObject(nudgeConfig), updated)).To(Succeed())
			Expect(updated.Status.ActiveBatches).To(BeEmpty())
		})
	})

	Context("When a Firing batch's nudge PipelineRun has completed successfully", func() {
		It("should mark the batch Completed and requeue at its retention expiry", func() {
			now := metav1.Now()
			batchID := "firing-complete-batch"
			plrName := nudging.BatchedNudgePipelineRunName(batchID, 0)
			nudgePLR := &tektonv1.PipelineRun{
				ObjectMeta: metav1.ObjectMeta{
					Name:      plrName,
					Namespace: "default",
					Annotations: map[string]string{
						tektonconsts.NudgeBatchIDAnnotation: batchID,
					},
					Labels: map[string]string{tektonconsts.NudgeTypeLabel: tektonconsts.NudgePipelineRunTypeValue},
				},
			}
			nudgePLR.Status.MarkSucceeded(tektonv1.PipelineRunReasonCompleted.String(), "done")
			nudgeConfig := &v1beta2.NudgeConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name:      v1beta2.NudgeConfigSingletonName,
					Namespace: "default",
				},
				Spec: v1beta2.NudgeConfigSpec{},
				Status: v1beta2.NudgeConfigStatus{
					ActiveBatches: []v1beta2.ActiveBatch{{
						Target:           "bundle",
						BatchID:          batchID,
						Phase:            v1beta2.BatchPhaseFiring,
						CreatedAt:        now,
						NudgePipelineRun: plrName,
					}},
				},
			}
			reconciler.Client = newClient(nudgeConfig, nudgePLR)

			result, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(nudgeConfig)})
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(BeNumerically(">", 23*time.Hour))
			Expect(result.RequeueAfter).To(BeNumerically("<=", 24*time.Hour))

			updated := &v1beta2.NudgeConfig{}
			Expect(reconciler.Client.Get(ctx, client.ObjectKeyFromObject(nudgeConfig), updated)).To(Succeed())
			Expect(updated.Status.ActiveBatches[0].Phase).To(Equal(v1beta2.BatchPhaseCompleted))
		})
	})

	Context("When pruning completed batches during reconcile", func() {
		It("should drop Completed batches older than the retention TTL", func() {
			old := metav1.NewTime(time.Now().Add(-25 * time.Hour))
			nudgeConfig := &v1beta2.NudgeConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name:      v1beta2.NudgeConfigSingletonName,
					Namespace: "default",
				},
				Status: v1beta2.NudgeConfigStatus{
					ActiveBatches: []v1beta2.ActiveBatch{{
						Target:       "bundle",
						BatchID:      "old-done",
						Phase:        v1beta2.BatchPhaseCompleted,
						CreatedAt:    old,
						HardDeadline: metav1.NewTime(old.Add(4 * time.Hour)),
					}},
				},
			}
			reconciler.Client = newClient(nudgeConfig)

			result, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(nudgeConfig)})
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(BeZero())

			updated := &v1beta2.NudgeConfig{}
			Expect(reconciler.Client.Get(ctx, client.ObjectKeyFromObject(nudgeConfig), updated)).To(Succeed())
			Expect(updated.Status.ActiveBatches).To(BeEmpty())
		})

		It("should requeue for cleanup when a completed batch is retained", func() {
			completedAt := metav1.NewTime(time.Now().Add(-23 * time.Hour))
			nudgeConfig := &v1beta2.NudgeConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name:      v1beta2.NudgeConfigSingletonName,
					Namespace: "default",
				},
				Status: v1beta2.NudgeConfigStatus{
					ActiveBatches: []v1beta2.ActiveBatch{{
						Target:       "bundle",
						BatchID:      "recent-done",
						Phase:        v1beta2.BatchPhaseCompleted,
						CreatedAt:    metav1.NewTime(time.Now().Add(-48 * time.Hour)),
						CompletedAt:  &completedAt,
						HardDeadline: metav1.NewTime(time.Now().Add(-44 * time.Hour)),
					}},
				},
			}
			reconciler.Client = newClient(nudgeConfig)

			result, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(nudgeConfig)})
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(BeNumerically(">", 0))
			Expect(result.RequeueAfter).To(BeNumerically("<", 2*time.Hour))
		})

		It("should return an error when pruning cannot patch status", func() {
			old := metav1.NewTime(time.Now().Add(-25 * time.Hour))
			nudgeConfig := &v1beta2.NudgeConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name:      v1beta2.NudgeConfigSingletonName,
					Namespace: "default",
				},
				Status: v1beta2.NudgeConfigStatus{
					ActiveBatches: []v1beta2.ActiveBatch{{
						Target:       "bundle",
						BatchID:      "old-done",
						Phase:        v1beta2.BatchPhaseCompleted,
						CreatedAt:    old,
						HardDeadline: metav1.NewTime(old.Add(4 * time.Hour)),
					}},
				},
			}
			reconciler.Client = fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&v1beta2.NudgeConfig{}).
				WithObjects(nudgeConfig).
				WithInterceptorFuncs(interceptor.Funcs{
					SubResourcePatch: func(ctx context.Context, cl client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
						return fmt.Errorf("status patch unavailable")
					},
				}).Build()

			_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(nudgeConfig)})
			Expect(err).To(MatchError(ContainSubstring("status patch unavailable")))
		})
	})

	Context("When a batch is waiting on a nudge PipelineRun", func() {
		It("should return an authoritative PipelineRun read error", func() {
			nudgeConfig := &v1beta2.NudgeConfig{
				ObjectMeta: metav1.ObjectMeta{Name: v1beta2.NudgeConfigSingletonName, Namespace: "default"},
				Status: v1beta2.NudgeConfigStatus{ActiveBatches: []v1beta2.ActiveBatch{{
					Target: "bundle", BatchID: "missing", Phase: v1beta2.BatchPhaseFiring, NudgePipelineRun: "nudge-batch-missing",
				}}},
			}
			reconciler.Client = newClient(nudgeConfig)
			reconciler.APIReader = fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
				Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
					return errors.New("authoritative reader unavailable")
				},
			}).Build()

			_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(nudgeConfig)})
			Expect(err).To(MatchError(ContainSubstring("confirming nudge PipelineRun")))
		})

		It("should requeue on the minimum batch interval", func() {
			now := metav1.Now()
			nudgeConfig := &v1beta2.NudgeConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name:      v1beta2.NudgeConfigSingletonName,
					Namespace: "default",
				},
				Spec: v1beta2.NudgeConfigSpec{},
				Status: v1beta2.NudgeConfigStatus{
					ActiveBatches: []v1beta2.ActiveBatch{{
						Target:           "bundle",
						BatchID:          "firing-batch",
						Phase:            v1beta2.BatchPhaseFiring,
						CreatedAt:        now,
						NudgePipelineRun: "nudge-batch-firing-batch",
					}},
				},
			}
			reconciler.Client = newClient(nudgeConfig, &tektonv1.PipelineRun{
				ObjectMeta: metav1.ObjectMeta{Name: "nudge-batch-firing-batch", Namespace: "default", Labels: map[string]string{tektonconsts.NudgeTypeLabel: tektonconsts.NudgePipelineRunTypeValue}, Annotations: map[string]string{tektonconsts.NudgeBatchIDAnnotation: "firing-batch"}},
			})

			result, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(nudgeConfig)})
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(minBatchRequeue))
		})
	})
})

var _ = Describe("nudgeBatchStatusChanged predicate", func() {
	var predicate nudgeBatchStatusChanged

	BeforeEach(func() {
		predicate = nudgeBatchStatusChanged{}
	})

	It("should react to active batch status changes", func() {
		oldNC := &v1beta2.NudgeConfig{Status: v1beta2.NudgeConfigStatus{}}
		newNC := &v1beta2.NudgeConfig{
			Status: v1beta2.NudgeConfigStatus{
				ActiveBatches: []v1beta2.ActiveBatch{{BatchID: "b1", Target: "t", Phase: v1beta2.BatchPhaseAccumulating}},
			},
		}
		Expect(predicate.Update(event.UpdateEvent{ObjectOld: oldNC, ObjectNew: newNC})).To(BeTrue())
	})

	It("should react when spec.actions is added", func() {
		oldNC := &v1beta2.NudgeConfig{Spec: v1beta2.NudgeConfigSpec{}}
		newNC := &v1beta2.NudgeConfig{
			Spec: v1beta2.NudgeConfigSpec{
				Actions: &v1beta2.Actions{ForceFire: &v1beta2.ForceFireAction{Target: "t"}},
			},
		}
		Expect(predicate.Update(event.UpdateEvent{ObjectOld: oldNC, ObjectNew: newNC})).To(BeTrue())
	})

	It("should react when spec.actions.forceFire target changes", func() {
		oldNC := &v1beta2.NudgeConfig{
			Spec: v1beta2.NudgeConfigSpec{
				Actions: &v1beta2.Actions{ForceFire: &v1beta2.ForceFireAction{Target: "a"}},
			},
		}
		newNC := oldNC.DeepCopy()
		newNC.Spec.Actions.ForceFire.Target = "b"
		Expect(predicate.Update(event.UpdateEvent{ObjectOld: oldNC, ObjectNew: newNC})).To(BeTrue())
	})

	It("should react when spec.actions is removed", func() {
		oldNC := &v1beta2.NudgeConfig{
			Spec: v1beta2.NudgeConfigSpec{
				Actions: &v1beta2.Actions{ForceFire: &v1beta2.ForceFireAction{Target: "t"}},
			},
		}
		newNC := oldNC.DeepCopy()
		newNC.Spec.Actions = nil
		Expect(predicate.Update(event.UpdateEvent{ObjectOld: oldNC, ObjectNew: newNC})).To(BeTrue())
	})

	It("should allow create events", func() {
		Expect(predicate.Create(event.CreateEvent{})).To(BeTrue())
	})

	It("should ignore delete events", func() {
		Expect(predicate.Delete(event.DeleteEvent{})).To(BeFalse())
	})

	It("should allow generic events", func() {
		Expect(predicate.Generic(event.GenericEvent{})).To(BeTrue())
	})

	It("should allow updates when either object is nil", func() {
		nc := &v1beta2.NudgeConfig{}
		Expect(predicate.Update(event.UpdateEvent{ObjectNew: nc})).To(BeTrue())
		Expect(predicate.Update(event.UpdateEvent{ObjectOld: nc})).To(BeTrue())
	})

	It("should ignore unrelated spec updates", func() {
		oldNC := &v1beta2.NudgeConfig{
			Spec: v1beta2.NudgeConfigSpec{
				Nudges: []v1beta2.NudgeRelationship{{From: konfluxv1beta2.ComponentVersion{Component: "a"}, To: konfluxv1beta2.ComponentVersion{Component: "b"}}},
			},
		}
		newNC := oldNC.DeepCopy()
		newNC.Spec.Nudges[0].To = konfluxv1beta2.ComponentVersion{Component: "c"}
		Expect(predicate.Update(event.UpdateEvent{ObjectOld: oldNC, ObjectNew: newNC})).To(BeFalse())
	})
})
