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
	"strings"
	"testing"
	"time"

	"github.com/konflux-ci/integration-service/api/v1beta2"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestBatchHasAccumulatedCapture(t *testing.T) {
	batch := v1beta2.ActiveBatch{Accumulated: []v1beta2.AccumulatedEntry{{
		From: "source", BuildPipelineRun: "build", ImageDigest: "sha256:one",
	}}}

	if batchHasAccumulatedCapture(batch, "other", "build", "sha256:one") {
		t.Fatal("unexpected match for another source")
	}
	if batchHasAccumulatedCapture(batch, "source", "other", "sha256:one") {
		t.Fatal("unexpected match for another PipelineRun")
	}
	if batchHasAccumulatedCapture(batch, "source", "build", "sha256:two") {
		t.Fatal("unexpected match for another digest")
	}
	if !batchHasAccumulatedCapture(batch, "source", "build", "") {
		t.Fatal("expected empty digest to match the captured build")
	}
	if !batchHasAccumulatedCapture(batch, "source", "build", "sha256:one") {
		t.Fatal("expected captured build to match")
	}
}

func TestMaybeFireDueBatchAfterCaptureGuards(t *testing.T) {
	now := time.Now()
	past := metav1.NewTime(now.Add(-time.Minute))
	entry := v1beta2.AccumulatedEntry{From: "source", BuildPipelineRun: "build"}

	t.Run("does not fire a blocked-policy batch with failures", func(t *testing.T) {
		batch := &v1beta2.ActiveBatch{
			Target: "target", Phase: v1beta2.BatchPhaseAccumulating, FireAt: &past,
			Accumulated: []v1beta2.AccumulatedEntry{entry}, Failed: []v1beta2.FailedEntry{{From: "failed"}},
		}
		maybeFireDueBatchAfterCapture(context.Background(), fake.NewClientBuilder().Build(), &v1beta2.NudgeConfig{}, batch, v1beta2.FailurePolicyBlock, now)
		if batch.Phase != v1beta2.BatchPhaseAccumulating {
			t.Fatalf("phase = %s, want Accumulating", batch.Phase)
		}
	})

	t.Run("does not fire while another batch for the target is firing", func(t *testing.T) {
		batch := &v1beta2.ActiveBatch{
			Target: "target", Phase: v1beta2.BatchPhaseAccumulating, FireAt: &past,
			Accumulated: []v1beta2.AccumulatedEntry{entry},
		}
		nc := &v1beta2.NudgeConfig{Status: v1beta2.NudgeConfigStatus{ActiveBatches: []v1beta2.ActiveBatch{{
			Target: "target", Phase: v1beta2.BatchPhaseFiring,
		}}}}
		maybeFireDueBatchAfterCapture(context.Background(), fake.NewClientBuilder().Build(), nc, batch, v1beta2.FailurePolicyProceedWithPartial, now)
		if batch.Phase != v1beta2.BatchPhaseAccumulating {
			t.Fatalf("phase = %s, want Accumulating", batch.Phase)
		}
	})
}

func TestEmptyBatchesCannotFireOrRetry(t *testing.T) {
	batch := &v1beta2.ActiveBatch{BatchID: "empty"}
	nc := &v1beta2.NudgeConfig{}
	c := fake.NewClientBuilder().Build()

	if err := fireBatch(context.Background(), c, nc, batch); err == nil || !strings.Contains(err.Error(), "cannot fire empty batch") {
		t.Fatalf("fireBatch error = %v, want empty-batch error", err)
	}
	if err := retryFiringBatch(context.Background(), c, nc, batch); err == nil || !strings.Contains(err.Error(), "cannot retry empty batch") {
		t.Fatalf("retryFiringBatch error = %v, want empty-batch error", err)
	}
}

func TestReconcilePipelineRunOutcomeUnknownCondition(t *testing.T) {
	nudgeConfig := &v1beta2.NudgeConfig{}
	now := metav1.Now()

	if !reconcilePipelineRunOutcomeUnknownCondition(nudgeConfig, []string{"nudge-a", "nudge-b"}, now) {
		t.Fatal("expected condition to be added")
	}
	condition := meta.FindStatusCondition(nudgeConfig.Status.Conditions, v1beta2.NudgeConfigConditionPipelineRunOutcomeUnknown)
	if condition == nil || condition.Status != metav1.ConditionTrue || condition.Reason != "PipelineRunMissing" {
		t.Fatalf("unexpected unknown-outcome condition: %+v", condition)
	}

	if reconcilePipelineRunOutcomeUnknownCondition(nudgeConfig, []string{"nudge-a", "nudge-b"}, now) {
		t.Fatal("expected unchanged condition to avoid a status patch")
	}
	if !reconcilePipelineRunOutcomeUnknownCondition(nudgeConfig, nil, now) {
		t.Fatal("expected condition to be removed when no outcomes are unknown")
	}
	if meta.FindStatusCondition(nudgeConfig.Status.Conditions, v1beta2.NudgeConfigConditionPipelineRunOutcomeUnknown) != nil {
		t.Fatal("unknown-outcome condition was not removed")
	}
}
