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
	"fmt"

	"github.com/konflux-ci/integration-service/api/v1beta2"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// ProcessRemovedBatchPolicies reserves and delivers captured work after a batch
// policy disappears. Reservation is persisted before creating a PipelineRun, so
// retries after a crash cannot change the selected payload or delivery identity.
// A blocked batch drains its eligible successes; failed source entries are not
// delivered. Empty batches are removed without creating a PipelineRun. Failed
// deliveries remain available for manual recovery.
func ProcessRemovedBatchPolicies(ctx context.Context, c client.Client, nc *v1beta2.NudgeConfig) error {
	return retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		latest := &v1beta2.NudgeConfig{}
		if err := c.Get(ctx, client.ObjectKeyFromObject(nc), latest); err != nil {
			return fmt.Errorf("loading NudgeConfig for policy drain: %w", err)
		}
		original := latest.DeepCopy()
		changed := false
		var deliveryErrors []error
		retained := make([]v1beta2.ActiveBatch, 0, len(latest.Status.ActiveBatches))
		// Reserve at most one delivery per target even if multiple slots exist.
		firing := make(map[string]bool)
		for _, batch := range latest.Status.ActiveBatches {
			if batch.Phase == v1beta2.BatchPhaseFiring || (batch.Phase == v1beta2.BatchPhaseFailed && !latest.Spec.IsTargetBatched(batch.Target)) {
				firing[batch.Target] = true
			}
		}
		for i := range latest.Status.ActiveBatches {
			batch := latest.Status.ActiveBatches[i]
			if batch.DrainPending && batch.Phase == v1beta2.BatchPhaseFiring {
				if err := fireBatch(ctx, c, latest, &batch); err != nil {
					// An error may follow a successful create. Keep the reservation
					// and retry the same identity rather than starting a new delivery.
					deliveryErrors = append(deliveryErrors, fmt.Errorf("creating drain delivery for batch %q: %w", batch.BatchID, err))
					retained = append(retained, batch)
					continue
				}
				batch.DrainPending = false
				changed = true
				retained = append(retained, batch)
				continue
			}
			if latest.Spec.IsTargetBatched(batch.Target) {
				retained = append(retained, batch)
				continue
			}
			switch batch.Phase {
			case v1beta2.BatchPhaseCompleted:
				changed = true
				continue
			case v1beta2.BatchPhaseFailed:
				if len(eligibleAccumulatedEntries(&batch)) == 0 {
					// There is no successful payload an operator could recover.
					changed = true
					continue
				}
			case v1beta2.BatchPhaseAccumulating, v1beta2.BatchPhaseBlocked:
				if firing[batch.Target] {
					break
				}
				if len(eligibleAccumulatedEntries(&batch)) == 0 {
					changed = true
					continue
				}
				batch.Phase = v1beta2.BatchPhaseFiring
				batch.DrainPending = true
				batch.FireAt = nil
				if batch.NudgePipelineRun == "" {
					batch.NudgePipelineRun = batchPipelineRunName(batch.BatchID, batch.RetryCount, batch.ManualRecoveryGeneration)
				}
				batch.Message = "policy removed; delivery reserved"
				firing[batch.Target] = true
				changed = true
			}
			retained = append(retained, batch)
		}
		if !changed {
			return errors.Join(deliveryErrors...)
		}
		latest.Status.ActiveBatches = retained
		ReconcileBatchBlockedCondition(latest, metav1.Now())
		if err := c.Status().Patch(ctx, latest, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{})); err != nil {
			return fmt.Errorf("persisting policy drain: %w", err)
		}
		return errors.Join(deliveryErrors...)
	})
}

// HasPolicyRemovalDrain reports whether a non-batched target still has captured
// work or an in-flight/failed delivery that must precede new immediate nudges.
func HasPolicyRemovalDrain(nc *v1beta2.NudgeConfig, target string) bool {
	if nc.Spec.IsTargetBatched(target) {
		return false
	}
	for _, batch := range nc.Status.ActiveBatches {
		if batch.Target == target {
			return true
		}
	}
	return false
}
