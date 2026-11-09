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

package nudging_test

import (
	"strings"
	"time"

	"github.com/konflux-ci/integration-service/api/v1beta2"
	nudging "github.com/konflux-ci/integration-service/tekton/nudging"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

var _ = Describe("FilterExpiredTerminalBatches", func() {
	It("removes a completed batch whose CompletedAt exceeds the 24h TTL", func() {
		now := time.Now()
		createdAt := metav1.NewTime(now.Add(-48 * time.Hour))
		completedAt := metav1.NewTime(now.Add(-25 * time.Hour))
		batches := []v1beta2.ActiveBatch{
			{BatchID: "old-done", Phase: v1beta2.BatchPhaseCompleted, CreatedAt: createdAt, CompletedAt: &completedAt},
			{BatchID: "active", Phase: v1beta2.BatchPhaseAccumulating, CreatedAt: metav1.NewTime(now)},
		}
		result := nudging.FilterExpiredTerminalBatches(batches, now)
		Expect(result).To(HaveLen(1))
		Expect(result[0].BatchID).To(Equal("active"))
	})

	It("keeps a completed batch that is still within the 24h TTL", func() {
		now := time.Now()
		createdAt := metav1.NewTime(now.Add(-48 * time.Hour))
		completedAt := metav1.NewTime(now.Add(-23 * time.Hour))
		batches := []v1beta2.ActiveBatch{
			{BatchID: "recent-done", Phase: v1beta2.BatchPhaseCompleted, CreatedAt: createdAt, CompletedAt: &completedAt},
		}
		result := nudging.FilterExpiredTerminalBatches(batches, now)
		Expect(result).To(HaveLen(1))
	})

	It("uses CreatedAt for completed batches persisted before CompletedAt was added", func() {
		now := time.Now()
		old := metav1.NewTime(now.Add(-25 * time.Hour))
		batches := []v1beta2.ActiveBatch{{BatchID: "legacy-done", Phase: v1beta2.BatchPhaseCompleted, CreatedAt: old}}

		Expect(nudging.FilterExpiredTerminalBatches(batches, now)).To(BeEmpty())
	})

	It("removes a failed batch whose CreatedAt exceeds the 24h TTL", func() {
		now := time.Now()
		old := metav1.NewTime(now.Add(-48 * time.Hour))
		batches := []v1beta2.ActiveBatch{
			{BatchID: "old-failed", Phase: v1beta2.BatchPhaseFailed, CreatedAt: old},
			{BatchID: "old-blocked", Phase: v1beta2.BatchPhaseBlocked, CreatedAt: old},
		}
		result := nudging.FilterExpiredTerminalBatches(batches, now)
		Expect(result).To(HaveLen(1))
		Expect(result[0].BatchID).To(Equal("old-blocked"))
	})
})

var _ = Describe("HasFiringNudgeBatches", func() {
	It("returns true when at least one batch is in the Firing phase", func() {
		batches := []v1beta2.ActiveBatch{
			{Target: "a", Phase: v1beta2.BatchPhaseAccumulating},
			{Target: "b", Phase: v1beta2.BatchPhaseFiring},
		}
		Expect(nudging.HasFiringNudgeBatches(batches)).To(BeTrue())
	})

	It("returns false when no batch is in the Firing phase", func() {
		batches := []v1beta2.ActiveBatch{
			{Target: "a", Phase: v1beta2.BatchPhaseAccumulating},
			{Target: "b", Phase: v1beta2.BatchPhaseCompleted},
		}
		Expect(nudging.HasFiringNudgeBatches(batches)).To(BeFalse())
	})
})

var _ = Describe("batchShouldFire", func() {
	It("fires when FireAt has elapsed", func() {
		now := time.Now()
		fireAt := metav1.NewTime(now.Add(-time.Minute))
		deadline := metav1.NewTime(now.Add(time.Hour))

		batch := &v1beta2.ActiveBatch{
			FireAt:       &fireAt,
			HardDeadline: deadline,
			Accumulated: []v1beta2.AccumulatedEntry{
				{From: "a", ImageDigest: "sha256:abc", BuildPipelineRun: "plr-1", CapturedAt: metav1.Now()},
			},
		}
		Expect(nudging.BatchShouldFire(batch, now)).To(BeTrue())
	})

	It("does not fire when there are no accumulated builds", func() {
		now := time.Now()
		fireAt := metav1.NewTime(now.Add(-time.Minute))
		batch := &v1beta2.ActiveBatch{
			FireAt:       &fireAt,
			HardDeadline: metav1.NewTime(now.Add(time.Hour)),
		}
		Expect(nudging.BatchShouldFire(batch, now)).To(BeFalse())
	})

	It("fires a failed-only batch when its timer has elapsed", func() {
		now := time.Now()
		fireAt := metav1.NewTime(now.Add(-time.Minute))
		batch := &v1beta2.ActiveBatch{
			FireAt:       &fireAt,
			HardDeadline: metav1.NewTime(now.Add(time.Hour)),
			Failed: []v1beta2.FailedEntry{{
				From:             "a",
				BuildPipelineRun: "plr-1",
				Reason:           "failed",
				CapturedAt:       metav1.Now(),
			}},
		}
		Expect(nudging.BatchShouldFire(batch, now)).To(BeTrue())
	})

	It("does not fire when debounce and deadline are still in the future", func() {
		now := time.Now()
		future := metav1.NewTime(now.Add(time.Hour))
		batch := &v1beta2.ActiveBatch{
			FireAt:       &future,
			HardDeadline: future,
			Accumulated: []v1beta2.AccumulatedEntry{
				{From: "a", ImageDigest: "sha256:abc", BuildPipelineRun: "plr-1", CapturedAt: metav1.Now()},
			},
		}
		Expect(nudging.BatchShouldFire(batch, now)).To(BeFalse())
	})

	It("fires when hard deadline has elapsed even if FireAt is in the future", func() {
		now := time.Now()
		futureFire := metav1.NewTime(now.Add(time.Hour))
		batch := &v1beta2.ActiveBatch{
			FireAt:       &futureFire,
			HardDeadline: metav1.NewTime(now.Add(-time.Minute)),
			Accumulated: []v1beta2.AccumulatedEntry{
				{From: "a", ImageDigest: "sha256:abc", BuildPipelineRun: "plr-1", CapturedAt: metav1.Now()},
			},
		}
		Expect(nudging.BatchShouldFire(batch, now)).To(BeTrue())
	})
})

var _ = Describe("batchAllowsScheduledFire", func() {
	It("allows fire when there are no failed members", func() {
		batch := &v1beta2.ActiveBatch{
			Accumulated: []v1beta2.AccumulatedEntry{{From: "a"}},
		}
		Expect(nudging.BatchAllowsScheduledFire(batch, v1beta2.FailurePolicyBlock)).To(BeTrue())
	})

	It("blocks scheduled fire when failure policy is Block and failures exist", func() {
		batch := &v1beta2.ActiveBatch{
			Accumulated: []v1beta2.AccumulatedEntry{{From: "a"}},
			Failed:      []v1beta2.FailedEntry{{From: "b", BuildPipelineRun: "plr", Reason: "fail", CapturedAt: metav1.Now()}},
		}
		Expect(nudging.BatchAllowsScheduledFire(batch, v1beta2.FailurePolicyBlock)).To(BeFalse())
	})

	It("allows partial scheduled fire when failure policy is ProceedWithPartial", func() {
		batch := &v1beta2.ActiveBatch{
			Accumulated: []v1beta2.AccumulatedEntry{{From: "a"}},
			Failed:      []v1beta2.FailedEntry{{From: "b", BuildPipelineRun: "plr", Reason: "fail", CapturedAt: metav1.Now()}},
		}
		Expect(nudging.BatchAllowsScheduledFire(batch, v1beta2.FailurePolicyProceedWithPartial)).To(BeTrue())
	})
})

var _ = Describe("HasFiringNudgeBatches", func() {
	It("reports firing batches", func() {
		Expect(nudging.HasFiringNudgeBatches([]v1beta2.ActiveBatch{
			{Phase: v1beta2.BatchPhaseAccumulating},
		})).To(BeFalse())
		Expect(nudging.HasFiringNudgeBatches([]v1beta2.ActiveBatch{
			{Phase: v1beta2.BatchPhaseFiring},
		})).To(BeTrue())
	})
})

var _ = Describe("nextBatchWakeDuration", func() {
	It("should return zero when a batch is already due", func() {
		now := time.Now()
		past := metav1.NewTime(now.Add(-time.Minute))
		batches := []v1beta2.ActiveBatch{
			{
				Phase:       v1beta2.BatchPhaseAccumulating,
				FireAt:      &past,
				Accumulated: []v1beta2.AccumulatedEntry{{From: "a"}},
			},
		}
		Expect(nudging.NextBatchWakeDuration(batches)).To(Equal(time.Duration(0)))
	})

	It("should return immediately when a batch is in Firing phase", func() {
		batches := []v1beta2.ActiveBatch{
			{Phase: v1beta2.BatchPhaseFiring},
		}
		Expect(nudging.NextBatchWakeDuration(batches)).To(Equal(time.Nanosecond))
	})

	It("requests an immediate wake when a terminal batch is past its retention TTL", func() {
		batches := []v1beta2.ActiveBatch{
			{
				Phase:     v1beta2.BatchPhaseFailed,
				CreatedAt: metav1.NewTime(time.Now().Add(-25 * time.Hour)),
			},
		}

		Expect(nudging.NextBatchWakeDuration(batches)).To(Equal(time.Nanosecond))
	})
	It("should return the shortest positive wait among accumulating batches", func() {
		now := time.Now()
		soon := metav1.NewTime(now.Add(2 * time.Minute))
		later := metav1.NewTime(now.Add(10 * time.Minute))
		batches := []v1beta2.ActiveBatch{
			{Phase: v1beta2.BatchPhaseAccumulating, FireAt: &later, Accumulated: []v1beta2.AccumulatedEntry{{From: "a"}}},
			{Phase: v1beta2.BatchPhaseAccumulating, FireAt: &soon, Accumulated: []v1beta2.AccumulatedEntry{{From: "b"}}},
			{Phase: v1beta2.BatchPhaseCompleted, FireAt: &soon},
		}
		wake := nudging.NextBatchWakeDuration(batches)
		Expect(wake).To(BeNumerically(">", 0))
		Expect(wake).To(BeNumerically("<", 3*time.Minute))
	})

	It("should wake when a completed batch reaches its retention expiry", func() {
		now := time.Now()
		completedAt := metav1.NewTime(now.Add(-23 * time.Hour))
		batches := []v1beta2.ActiveBatch{{
			Phase:       v1beta2.BatchPhaseCompleted,
			CompletedAt: &completedAt,
		}}

		wake := nudging.NextBatchWakeDuration(batches)
		Expect(wake).To(BeNumerically(">", 0))
		Expect(wake).To(BeNumerically("<", 2*time.Hour))
	})

	It("should schedule a wake for a failed-only accumulating batch", func() {
		now := time.Now()
		soon := metav1.NewTime(now.Add(2 * time.Minute))
		batches := []v1beta2.ActiveBatch{{
			Phase:  v1beta2.BatchPhaseAccumulating,
			FireAt: &soon,
			Failed: []v1beta2.FailedEntry{{
				From:             "a",
				BuildPipelineRun: "plr-1",
				Reason:           "failed",
				CapturedAt:       metav1.Now(),
			}},
		}}
		wake := nudging.NextBatchWakeDuration(batches)
		Expect(wake).To(BeNumerically(">", 0))
		Expect(wake).To(BeNumerically("<", 3*time.Minute))
	})

	It("should wake at hardDeadline when it is earlier than fireAt", func() {
		now := time.Now()
		laterFire := metav1.NewTime(now.Add(2 * time.Hour))
		soonDeadline := metav1.NewTime(now.Add(10 * time.Minute))
		batches := []v1beta2.ActiveBatch{
			{
				Phase:        v1beta2.BatchPhaseAccumulating,
				FireAt:       &laterFire,
				HardDeadline: soonDeadline,
				Accumulated:  []v1beta2.AccumulatedEntry{{From: "a"}},
			},
		}
		wake := nudging.NextBatchWakeDuration(batches)
		Expect(wake).To(BeNumerically(">", 0))
		Expect(wake).To(BeNumerically("<", 15*time.Minute))
	})

	It("should wake at fireAt when it is earlier than hardDeadline", func() {
		now := time.Now()
		soonFire := metav1.NewTime(now.Add(10 * time.Minute))
		laterDeadline := metav1.NewTime(now.Add(2 * time.Hour))
		batches := []v1beta2.ActiveBatch{
			{
				Phase:        v1beta2.BatchPhaseAccumulating,
				FireAt:       &soonFire,
				HardDeadline: laterDeadline,
				Accumulated:  []v1beta2.AccumulatedEntry{{From: "a"}},
			},
		}
		wake := nudging.NextBatchWakeDuration(batches)
		Expect(wake).To(BeNumerically(">", 0))
		Expect(wake).To(BeNumerically("<", 15*time.Minute))
	})

	It("should wake at hardDeadline when FireAt is unset", func() {
		now := time.Now()
		deadline := metav1.NewTime(now.Add(10 * time.Minute))
		batches := []v1beta2.ActiveBatch{
			{
				Phase:        v1beta2.BatchPhaseAccumulating,
				HardDeadline: deadline,
				Accumulated:  []v1beta2.AccumulatedEntry{{From: "a"}},
			},
		}
		wake := nudging.NextBatchWakeDuration(batches)
		Expect(wake).To(BeNumerically(">", 0))
		Expect(wake).To(BeNumerically("<", 15*time.Minute))
	})

	It("should wake for an empty accumulating batch when FireAt has elapsed", func() {
		now := time.Now()
		past := metav1.NewTime(now.Add(-time.Minute))
		batches := []v1beta2.ActiveBatch{
			{
				Phase:        v1beta2.BatchPhaseAccumulating,
				FireAt:       &past,
				HardDeadline: metav1.NewTime(now.Add(time.Hour)),
			},
		}
		Expect(nudging.NextBatchWakeDuration(batches)).To(Equal(time.Duration(0)))
	})
})

var _ = Describe("reconcileBatchBlockedCondition", func() {
	now := metav1.Now()

	It("clears the condition when no batches are blocked", func() {
		nc := &v1beta2.NudgeConfig{
			Status: v1beta2.NudgeConfigStatus{
				Conditions: []metav1.Condition{{
					Type:   v1beta2.NudgeConfigConditionBatchBlocked,
					Status: metav1.ConditionTrue,
				}},
				ActiveBatches: []v1beta2.ActiveBatch{
					{Phase: v1beta2.BatchPhaseAccumulating, Target: "t"},
				},
			},
		}
		nudging.ReconcileBatchBlockedCondition(nc, now)
		Expect(meta.FindStatusCondition(nc.Status.Conditions, v1beta2.NudgeConfigConditionBatchBlocked)).To(BeNil())
	})

	It("sets the condition with failed contributors for one blocked target", func() {
		nc := &v1beta2.NudgeConfig{
			Status: v1beta2.NudgeConfigStatus{
				ActiveBatches: []v1beta2.ActiveBatch{{
					Target: "target-a",
					Phase:  v1beta2.BatchPhaseBlocked,
					Failed: []v1beta2.FailedEntry{{From: "source-b"}, {From: "source-a"}},
				}},
			},
		}
		nudging.ReconcileBatchBlockedCondition(nc, now)
		cond := meta.FindStatusCondition(nc.Status.Conditions, v1beta2.NudgeConfigConditionBatchBlocked)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Status).To(Equal(metav1.ConditionTrue))
		Expect(cond.Message).To(Equal(`target "target-a" blocked: failed source(s) source-a, source-b`))
	})

	It("ignores blocked batches that have no failed sources", func() {
		nc := &v1beta2.NudgeConfig{
			Status: v1beta2.NudgeConfigStatus{
				ActiveBatches: []v1beta2.ActiveBatch{{
					Target: "target-a",
					Phase:  v1beta2.BatchPhaseBlocked,
				}},
			},
		}
		nudging.ReconcileBatchBlockedCondition(nc, now)
		Expect(meta.FindStatusCondition(nc.Status.Conditions, v1beta2.NudgeConfigConditionBatchBlocked)).To(BeNil())
	})

	It("aggregates blocked targets without overwriting each other", func() {
		nc := &v1beta2.NudgeConfig{
			Status: v1beta2.NudgeConfigStatus{
				ActiveBatches: []v1beta2.ActiveBatch{
					{
						Target: "target-z",
						Phase:  v1beta2.BatchPhaseBlocked,
						Failed: []v1beta2.FailedEntry{{From: "z-fail"}},
					},
					{
						Target: "target-a",
						Phase:  v1beta2.BatchPhaseBlocked,
						Failed: []v1beta2.FailedEntry{{From: "a-fail"}},
					},
				},
			},
		}
		nudging.ReconcileBatchBlockedCondition(nc, now)
		cond := meta.FindStatusCondition(nc.Status.Conditions, v1beta2.NudgeConfigConditionBatchBlocked)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Message).To(ContainSubstring(`target "target-a" blocked: failed source(s) a-fail`))
		Expect(cond.Message).To(ContainSubstring(`target "target-z" blocked: failed source(s) z-fail`))
	})

	It("truncates an oversized message while preserving the status location", func() {
		const targetCount = 1000
		batches := make([]v1beta2.ActiveBatch, targetCount)
		for i := range batches {
			batches[i] = v1beta2.ActiveBatch{
				Target: strings.Repeat("target", 10),
				Phase:  v1beta2.BatchPhaseBlocked,
				Failed: []v1beta2.FailedEntry{{From: strings.Repeat("source", 10)}},
			}
		}
		nc := &v1beta2.NudgeConfig{Status: v1beta2.NudgeConfigStatus{ActiveBatches: batches}}

		nudging.ReconcileBatchBlockedCondition(nc, now)

		cond := meta.FindStatusCondition(nc.Status.Conditions, v1beta2.NudgeConfigConditionBatchBlocked)
		Expect(cond).NotTo(BeNil())
		Expect(len(cond.Message)).To(BeNumerically("<=", 32768))
		Expect(cond.Message).To(HaveSuffix(" (truncated; see status.activeBatches)"))
	})
})

var _ = Describe("nextBatchWakeDuration blocked batches", func() {
	It("ignores blocked batches when computing the next wake", func() {
		now := time.Now()
		pastDeadline := metav1.NewTime(now.Add(-time.Minute))
		batches := []v1beta2.ActiveBatch{{
			Phase:        v1beta2.BatchPhaseBlocked,
			HardDeadline: pastDeadline,
			Failed:       []v1beta2.FailedEntry{{From: "broken"}},
		}}
		Expect(nudging.NextBatchWakeDuration(batches)).To(Equal(time.Duration(0)))
	})
})
