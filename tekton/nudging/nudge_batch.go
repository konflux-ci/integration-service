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
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"time"

	applicationapiv1alpha1 "github.com/konflux-ci/application-api/api/v1alpha1"
	"github.com/konflux-ci/integration-service/api/v1beta2"
	h "github.com/konflux-ci/integration-service/helpers"
	"github.com/konflux-ci/integration-service/loader"
	tektonconsts "github.com/konflux-ci/integration-service/tekton/consts"
	tektonv1 "github.com/tektoncd/pipeline/pkg/apis/pipeline/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logger "sigs.k8s.io/controller-runtime/pkg/log"
)

const (
	maxBatchNudgePLRRetries      = 3
	maxBatchNudgeCreationRetries = 3
	batchCreationRetryDelay      = 5 * time.Second
	// completedBatchTTL is how long a Completed batch is retained after completion for observability.
	completedBatchTTL = 24 * time.Hour
)

// RecordBuildForBatchedNudge records a successful source build against the target's open batch
// window (ADR-0072). When no batch exists yet, it creates one with fireAt=now+debounce and
// hardDeadline=now+maxWait. When a batch is already Accumulating (or Blocked and this build clears
// failures), it appends to accumulated or replaces the entry for the same source component,
// removes the source from failed, keeps Blocked while other failures remain, returns to
// Accumulating when the last failure is cleared, resets fireAt to now+debounce without moving
// hardDeadline or createdAt, and fires immediately when hardDeadline has already elapsed.
func RecordBuildForBatchedNudge(
	ctx context.Context,
	c client.Client,
	nudgeConfig *v1beta2.NudgeConfig,
	targetName string,
	buildPLR *tektonv1.PipelineRun,
	buildResult *NudgeBuildResult,
) error {
	if buildResult == nil {
		return fmt.Errorf("build result is required for batched nudge target %q", targetName)
	}
	return recordBuildPLRForBatchedNudge(ctx, c, nudgeConfig, targetName, buildPLR, buildResult)
}

// RecordFailedBuildForBatchedNudge records a failed source build for a batched nudge target.
func RecordFailedBuildForBatchedNudge(
	ctx context.Context,
	c client.Client,
	nudgeConfig *v1beta2.NudgeConfig,
	targetName string,
	sourceComponentName string,
	buildPLR *tektonv1.PipelineRun,
	reason string,
) error {
	if reason == "" {
		reason = "build pipeline failed"
	}
	sourceRef := ""
	if buildPLR != nil {
		sourceRef = buildPLR.Name
	}
	return recordFailureForBatchedNudge(ctx, c, nudgeConfig, targetName, sourceComponentName, sourceRef, reason)
}

// ForceFireDisposition describes the durable outcome of a one-shot request.
type ForceFireDisposition string

const (
	ForceFireNone       ForceFireDisposition = "None"
	ForceFireApplied    ForceFireDisposition = "Applied"
	ForceFireRejected   ForceFireDisposition = "Rejected"
	ForceFireIgnored    ForceFireDisposition = "Ignored"
	ForceFireSuperseded ForceFireDisposition = "Superseded"
)

// ForceFireResult separates terminal action outcomes from operational errors. The caller
// may consume Applied, Rejected and Ignored requests after persisting their conditions.
// A non-nil error means retain the request and retry; it must never become a rejection.
type ForceFireResult struct {
	Disposition ForceFireDisposition `json:"disposition,omitempty"`
	Message     string               `json:"message,omitempty"`
}

// forceFireReceipt binds an observed request to one batch before creating any objects.
// It survives uncertain API responses and a failed action clear, even if the batch
// completes and a subsequent batch starts accepting builds before the retry.
func receiptResult(receipt *v1beta2.ForceFireReceipt) ForceFireResult {
	return ForceFireResult{Disposition: ForceFireDisposition(receipt.Disposition), Message: receipt.Message}
}

func setReceiptResult(receipt *v1beta2.ForceFireReceipt, result ForceFireResult) {
	receipt.Disposition = string(result.Disposition)
	receipt.Message = result.Message
}

func sameForceFireRequest(observed, latest *v1beta2.NudgeConfig) bool {
	return observed.UID == latest.UID &&
		reflect.DeepEqual(observed.Spec.Actions, latest.Spec.Actions)
}

// ProcessForceFireAction retains the original error-based API for existing callers.
// Controllers should use ProcessForceFireActionResult to distinguish rejected requests
// from API failures and must only consume terminal outcomes.
func ProcessForceFireAction(ctx context.Context, c client.Client, nudgeConfig *v1beta2.NudgeConfig) error {
	result, err := ProcessForceFireActionResult(ctx, c, nudgeConfig)
	if err != nil {
		return err
	}
	switch result.Disposition {
	case ForceFireRejected:
		return fmt.Errorf("%s", result.Message)
	case ForceFireIgnored:
		return fmt.Errorf("%w: %s", ErrForceFireIgnored, result.Message)
	default:
		return nil
	}
}

// ProcessForceFireActionResult processes the captured request only while its generation
// and action still match. A durable receipt keeps retries on the originally selected
// batch. includePartial defaults to true, using the same batch and PLR machinery as
// scheduled firing. API failures leave the action and batch available for recovery.
func ProcessForceFireActionResult(ctx context.Context, c client.Client, nudgeConfig *v1beta2.NudgeConfig) (ForceFireResult, error) {
	result := ForceFireResult{Disposition: ForceFireNone}
	if nudgeConfig.Spec.Actions == nil || nudgeConfig.Spec.Actions.ForceFire == nil {
		return result, nil
	}
	action := nudgeConfig.Spec.Actions.ForceFire
	includePartial := action.IncludePartial == nil || *action.IncludePartial
	actionJSON, err := json.Marshal(action)
	if err != nil {
		return result, fmt.Errorf("encoding forceFire action: %w", err)
	}
	request := fmt.Sprintf("%x", sha256.Sum256(actionJSON))
	err = retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		// A conflict may follow a successful PLR create. Reset the result and refetch
		// the receipt instead of selecting a different batch or losing the request.
		result = ForceFireResult{Disposition: ForceFireNone}
		latest := &v1beta2.NudgeConfig{}
		if err := c.Get(ctx, client.ObjectKeyFromObject(nudgeConfig), latest); err != nil {
			return err
		}
		if !sameForceFireRequest(nudgeConfig, latest) {
			result.Disposition = ForceFireSuperseded
			return nil
		}
		receipt := latest.Status.ForceFireReceipt
		if receipt == nil || receipt.Request != request {
			receipt = &v1beta2.ForceFireReceipt{Request: request}
			switch {
			case isBatchFiringForTarget(latest.Status.ActiveBatches, action.Target):
				setReceiptResult(receipt, ForceFireResult{Disposition: ForceFireIgnored, Message: fmt.Sprintf("batch for target %q is already firing", action.Target)})
			default:
				_, batch := findForceFireBatch(latest.Status.ActiveBatches, action.Target, includePartial)
				if batch == nil {
					if isBatchCompletedForTarget(latest.Status.ActiveBatches, action.Target) {
						setReceiptResult(receipt, ForceFireResult{Disposition: ForceFireIgnored, Message: fmt.Sprintf("batch for target %q is already completed", action.Target)})
					} else {
						setReceiptResult(receipt, ForceFireResult{Disposition: ForceFireRejected, Message: fmt.Sprintf("no force-fireable batch for target %q", action.Target)})
					}
				} else if err := validateForceFireBatch(batch, includePartial); err != nil {
					setReceiptResult(receipt, ForceFireResult{Disposition: ForceFireRejected, Message: err.Error()})
				} else {
					receipt.BatchID = batch.BatchID
				}
			}
			original := latest.DeepCopy()
			latest.Status.ForceFireReceipt = receipt
			if err := c.Status().Patch(ctx, latest, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{})); err != nil {
				return err
			}
		}
		if receipt.Disposition != "" {
			result = receiptResult(receipt)
			return nil
		}
		result.Disposition = ForceFireApplied
		for i := range latest.Status.ActiveBatches {
			batch := &latest.Status.ActiveBatches[i]
			if batch.BatchID != receipt.BatchID || batch.Target != action.Target {
				continue
			}
			if batch.Phase == v1beta2.BatchPhaseFiring {
				// The request already claimed this batch and its delivery is in progress.
				// Keep the terminal outcome as Applied so a retry consumes the same action.
				result = ForceFireResult{Disposition: ForceFireApplied}
				return nil
			}
			if batch.Phase == v1beta2.BatchPhaseCompleted {
				original := latest.DeepCopy()
				setReceiptResult(receipt, ForceFireResult{Disposition: ForceFireIgnored, Message: fmt.Sprintf("batch for target %q is already completed", action.Target)})
				latest.Status.ForceFireReceipt = receipt
				if err := c.Status().Patch(ctx, latest, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{})); err != nil {
					return err
				}
				result = receiptResult(receipt)
				return nil
			}
			if batch.Phase == v1beta2.BatchPhaseFailed {
				// A force-fire is an explicit new delivery attempt. Do not adopt the
				// terminal PipelineRun recorded by the failed attempt. Persist a new
				// generation before creating anything so a restarted reconcile adopts
				// this recovery's deterministic PipelineRun name and gets a fresh
				// normal retry budget.
				batch.ManualRecoveryGeneration++
				batch.RetryCount = 0
				batch.CreationRetryCount = 0
				batch.NudgePipelineRun = ""
			}
			// Revalidate failures added since the claim rather than overriding the
			// explicit includePartial=false choice during recovery.
			if err := validateForceFireBatch(batch, includePartial); err != nil {
				original := latest.DeepCopy()
				setReceiptResult(receipt, ForceFireResult{Disposition: ForceFireRejected, Message: err.Error()})
				latest.Status.ForceFireReceipt = receipt
				if err := c.Status().Patch(ctx, latest, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{})); err != nil {
					return err
				}
				result = receiptResult(receipt)
				return nil
			}
			original := latest.DeepCopy()
			if len(eligibleAccumulatedEntries(batch)) == 0 {
				failEmptyEligibleBatch(batch)
			} else if err := fireBatch(ctx, c, latest, batch); err != nil {
				// Creation may have succeeded despite an error response. Keep the
				// persisted batch intact; fireBatch adopts its deterministic PLR on retry.
				return err
			}
			ReconcileBatchBlockedCondition(latest, metav1.Now())
			return c.Status().Patch(ctx, latest, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{}))
		}
		// A removed batch has already completed/expired. Never redirect its old
		// request to the next batch for the same target; persist why it was not
		// delivered so the one-shot action remains observable to its caller.
		original := latest.DeepCopy()
		setReceiptResult(receipt, ForceFireResult{Disposition: ForceFireIgnored, Message: fmt.Sprintf("batch for target %q completed and expired before delivery", action.Target)})
		latest.Status.ForceFireReceipt = receipt
		if err := c.Status().Patch(ctx, latest, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{})); err != nil {
			return err
		}
		result = receiptResult(receipt)
		return nil
	})
	if err != nil {
		return ForceFireResult{}, err
	}
	return result, nil
}

// SetForceFireRejectedCondition records why a forceFire action could not be applied.
func SetForceFireRejectedCondition(ctx context.Context, c client.Client, nudgeConfig *v1beta2.NudgeConfig, message string) error {
	return retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		latest := &v1beta2.NudgeConfig{}
		if err := c.Get(ctx, types.NamespacedName{Name: nudgeConfig.Name, Namespace: nudgeConfig.Namespace}, latest); err != nil {
			return err
		}
		original := latest.DeepCopy()
		now := metav1.Now()
		setNudgeConfigCondition(latest, v1beta2.NudgeConfigConditionForceFireRejected, metav1.ConditionTrue, "Rejected", message, now)
		return c.Status().Patch(ctx, latest, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{}))
	})
}

// SetForceFireIgnoredCondition records why a forceFire action was ignored.
func SetForceFireIgnoredCondition(ctx context.Context, c client.Client, nudgeConfig *v1beta2.NudgeConfig, message string) error {
	return retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		latest := &v1beta2.NudgeConfig{}
		if err := c.Get(ctx, types.NamespacedName{Name: nudgeConfig.Name, Namespace: nudgeConfig.Namespace}, latest); err != nil {
			return err
		}
		original := latest.DeepCopy()
		now := metav1.Now()
		setNudgeConfigCondition(latest, v1beta2.NudgeConfigConditionForceFireIgnored, metav1.ConditionTrue, "Ignored", message, now)
		return c.Status().Patch(ctx, latest, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{}))
	})
}

// ClearForceFireIgnoredCondition removes the transient ForceFireIgnored condition.
func ClearForceFireIgnoredCondition(ctx context.Context, c client.Client, nudgeConfig *v1beta2.NudgeConfig) error {
	return retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		latest := &v1beta2.NudgeConfig{}
		if err := c.Get(ctx, types.NamespacedName{Name: nudgeConfig.Name, Namespace: nudgeConfig.Namespace}, latest); err != nil {
			return err
		}
		original := latest.DeepCopy()
		if !clearNudgeConfigCondition(latest, v1beta2.NudgeConfigConditionForceFireIgnored) {
			return nil
		}
		return c.Status().Patch(ctx, latest, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{}))
	})
}

// ClearForceFireRejectedCondition removes the transient ForceFireRejected condition.
func ClearForceFireRejectedCondition(ctx context.Context, c client.Client, nudgeConfig *v1beta2.NudgeConfig) error {
	return retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		latest := &v1beta2.NudgeConfig{}
		if err := c.Get(ctx, types.NamespacedName{Name: nudgeConfig.Name, Namespace: nudgeConfig.Namespace}, latest); err != nil {
			return err
		}
		original := latest.DeepCopy()
		if !clearNudgeConfigCondition(latest, v1beta2.NudgeConfigConditionForceFireRejected) {
			return nil
		}
		return c.Status().Patch(ctx, latest, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{}))
	})
}

// ClearNudgeConfigActions consumes only the captured request. A newer generation or
// replacement action is retained, including across optimistic-lock retries.
func ClearNudgeConfigActions(ctx context.Context, c client.Client, nudgeConfig *v1beta2.NudgeConfig) error {
	return retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		latest := &v1beta2.NudgeConfig{}
		if err := c.Get(ctx, types.NamespacedName{Name: nudgeConfig.Name, Namespace: nudgeConfig.Namespace}, latest); err != nil {
			return err
		}
		if latest.Spec.Actions == nil || !sameForceFireRequest(nudgeConfig, latest) {
			return nil
		}
		original := latest.DeepCopy()
		latest.Spec.Actions = nil
		return c.Patch(ctx, latest, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{}))
	})
}

// ClearForceFireReceipt removes a consumed action's controller-owned receipt. It only
// clears after spec.actions is absent, so an operational failure cannot lose recovery state.
func ClearForceFireReceipt(ctx context.Context, c client.Client, nudgeConfig *v1beta2.NudgeConfig) error {
	return retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		latest := &v1beta2.NudgeConfig{}
		if err := c.Get(ctx, types.NamespacedName{Name: nudgeConfig.Name, Namespace: nudgeConfig.Namespace}, latest); err != nil {
			return err
		}
		if latest.Spec.Actions != nil || latest.Status.ForceFireReceipt == nil {
			return nil
		}
		original := latest.DeepCopy()
		latest.Status.ForceFireReceipt = nil
		return c.Status().Patch(ctx, latest, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{}))
	})
}

// ProcessDueNudgeBatches fires batches whose debounce timer or hard deadline has elapsed.
func ProcessDueNudgeBatches(ctx context.Context, c client.Client, nudgeConfig *v1beta2.NudgeConfig) error {
	return retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		latest := &v1beta2.NudgeConfig{}
		if err := c.Get(ctx, types.NamespacedName{Name: nudgeConfig.Name, Namespace: nudgeConfig.Namespace}, latest); err != nil {
			return err
		}
		original := latest.DeepCopy()
		now := time.Now()
		changed := false

		for i := range latest.Status.ActiveBatches {
			batch := &latest.Status.ActiveBatches[i]
			if batch.Phase != v1beta2.BatchPhaseAccumulating || !latest.Spec.IsTargetBatched(batch.Target) {
				// Removed-policy work must use the durable drain reservation.
				continue
			}
			if !batchTimerExpired(batch, now) {
				continue
			}
			if len(eligibleAccumulatedEntries(batch)) == 0 {
				failEmptyEligibleBatch(batch)
				changed = true
				continue
			}
			if isBatchFiringForTarget(latest.Status.ActiveBatches, batch.Target) {
				continue
			}
			if err := fireBatch(ctx, c, latest, batch); err != nil {
				if isRetryableBatchDeliveryError(err) && batch.CreationRetryCount < maxBatchNudgeCreationRetries {
					// fireBatch transitions the batch to Firing before it creates the
					// PipelineRun. No PipelineRun was recorded on a create error, so keep
					// this batch due for a later creation attempt.
					batch.Phase = v1beta2.BatchPhaseAccumulating
					batch.CreationRetryCount++
					retryAt := metav1.NewTime(time.Now().Add(batchCreationRetryDelay))
					batch.FireAt = &retryAt
					batch.Message = fmt.Sprintf("retryable nudge PipelineRun creation failure (%d/%d): %s", batch.CreationRetryCount, maxBatchNudgeCreationRetries, err)
					changed = true
					continue
				}
				batch.Phase = v1beta2.BatchPhaseFailed
				batch.Message = err.Error()
				changed = true
				continue
			}
			batch.CreationRetryCount = 0
			changed = true
		}

		if !changed {
			return nil
		}
		return c.Status().Patch(ctx, latest, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{}))
	})
}

// ProcessFiringNudgeBatches advances batches in Firing phase based on nudge PipelineRun completion.
func ProcessFiringNudgeBatches(ctx context.Context, c client.Client, nudgeConfig *v1beta2.NudgeConfig) error {
	return ProcessFiringNudgeBatchesWithReader(ctx, c, c, nudgeConfig)
}

// ProcessFiringNudgeBatchesWithReader confirms a cache miss through reader before
// treating a tracked PipelineRun outcome as unknown. A true absence is deliberately
// not retried: KFLUXSE-597 requires unknown outcomes not to consume a retry. The
// unknown outcome is retained only until the batch hard deadline, then becomes Failed
// so an operator can recover it with forceFire instead of polling indefinitely.
func ProcessFiringNudgeBatchesWithReader(ctx context.Context, c client.Client, reader client.Reader, nudgeConfig *v1beta2.NudgeConfig) error {
	return retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		latest := &v1beta2.NudgeConfig{}
		if err := c.Get(ctx, types.NamespacedName{Name: nudgeConfig.Name, Namespace: nudgeConfig.Namespace}, latest); err != nil {
			return err
		}
		original := latest.DeepCopy()
		changed := false

		for i := range latest.Status.ActiveBatches {
			batch := &latest.Status.ActiveBatches[i]
			if batch.Phase != v1beta2.BatchPhaseFiring || batch.NudgePipelineRun == "" || batch.DrainPending {
				continue
			}
			plr := &tektonv1.PipelineRun{}
			if err := c.Get(ctx, types.NamespacedName{Name: batch.NudgePipelineRun, Namespace: nudgeConfig.Namespace}, plr); err != nil {
				if !apierrors.IsNotFound(err) {
					return fmt.Errorf("loading nudge PipelineRun %q for batch %q: %w", batch.NudgePipelineRun, batch.BatchID, err)
				}
				if reader != nil {
					plr = &tektonv1.PipelineRun{}
					if err := reader.Get(ctx, types.NamespacedName{Name: batch.NudgePipelineRun, Namespace: nudgeConfig.Namespace}, plr); err == nil {
						// Continue below with the authoritative object.
					} else if !apierrors.IsNotFound(err) {
						return fmt.Errorf("confirming nudge PipelineRun %q for batch %q: %w", batch.NudgePipelineRun, batch.BatchID, err)
					} else {
						markUnknownPipelineRunOutcome(batch)
						changed = true
						continue
					}
				} else {
					markUnknownPipelineRunOutcome(batch)
					changed = true
					continue
				}
			}
			if err := validateBatchedNudgePipelineRun(plr, batch.BatchID); err != nil {
				batch.Phase = v1beta2.BatchPhaseFailed
				batch.Message = fmt.Sprintf("nudge PipelineRun %q does not match batch %q: %s",
					batch.NudgePipelineRun, batch.BatchID, err)
				changed = true
				continue
			}
			if plr.Status.CompletionTime == nil {
				continue
			}
			if plrBatchID := plr.Annotations[tektonconsts.NudgeBatchIDAnnotation]; plrBatchID != "" && plrBatchID != batch.BatchID {
				batch.Phase = v1beta2.BatchPhaseFailed
				batch.Message = fmt.Sprintf("nudge PipelineRun %q batch-id %q does not match batch %q",
					batch.NudgePipelineRun, plrBatchID, batch.BatchID)
				changed = true
				continue
			}
			if h.HasPipelineRunSucceeded(plr) {
				batch.Phase = v1beta2.BatchPhaseCompleted
				completionTime := *plr.Status.CompletionTime
				batch.CompletedAt = &completionTime
				batch.Message = fmt.Sprintf("nudge PipelineRun %s succeeded", batch.NudgePipelineRun)
				changed = true
				continue
			}
			if batch.RetryCount >= maxBatchNudgePLRRetries {
				batch.Phase = v1beta2.BatchPhaseFailed
				batch.Message = fmt.Sprintf("nudge PipelineRun %s failed after %d retries", batch.NudgePipelineRun, maxBatchNudgePLRRetries)
				changed = true
				continue
			}
			if len(eligibleAccumulatedEntries(batch)) == 0 {
				failEmptyEligibleBatch(batch)
				changed = true
				continue
			}
			previousRetryCount := batch.RetryCount
			batch.RetryCount++
			if err := retryFiringBatch(ctx, c, latest, batch); err != nil {
				if isRetryableBatchDeliveryError(err) {
					batch.RetryCount = previousRetryCount
					return err
				}
				batch.Phase = v1beta2.BatchPhaseFailed
				batch.Message = err.Error()
			}
			changed = true
		}

		if !changed {
			return nil
		}
		return c.Status().Patch(ctx, latest, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{}))
	})
}

func markUnknownPipelineRunOutcome(batch *v1beta2.ActiveBatch) {
	if !batch.HardDeadline.IsZero() && !time.Now().Before(batch.HardDeadline.Time) {
		batch.Phase = v1beta2.BatchPhaseFailed
		batch.Message = fmt.Sprintf("nudge PipelineRun %s outcome remained unknown past the batch hard deadline", batch.NudgePipelineRun)
		return
	}
	batch.Message = fmt.Sprintf("nudge PipelineRun %s outcome is unknown", batch.NudgePipelineRun)
}

func isRetryableBatchDeliveryError(err error) bool {
	return apierrors.IsConflict(err) || apierrors.IsTooManyRequests(err) ||
		apierrors.IsServerTimeout(err) || apierrors.IsTimeout(err) ||
		apierrors.IsServiceUnavailable(err) || apierrors.IsInternalError(err)
}

// FilterExpiredTerminalBatches returns the subset of batches that should be retained,
// dropping terminal entries whose retention period has exceeded the 24 h TTL.
// Completed batches are retained from completion; legacy Completed batches and Failed
// batches use CreatedAt as a backstop. Exported for unit testing; production callers use
// PruneTerminalBatches.
func FilterExpiredTerminalBatches(batches []v1beta2.ActiveBatch, now time.Time) []v1beta2.ActiveBatch {
	result := make([]v1beta2.ActiveBatch, 0, len(batches))
	for _, b := range batches {
		if !isTerminalBatch(b.Phase) {
			result = append(result, b)
			continue
		}

		terminalAt := b.CreatedAt.Time
		if b.Phase == v1beta2.BatchPhaseCompleted && b.CompletedAt != nil {
			terminalAt = b.CompletedAt.Time
		}
		if now.Sub(terminalAt) > completedBatchTTL {
			continue
		}
		result = append(result, b)
	}
	return result
}

func isTerminalBatch(phase v1beta2.BatchPhase) bool {
	return phase == v1beta2.BatchPhaseCompleted || phase == v1beta2.BatchPhaseFailed
}

// PruneTerminalBatches removes terminal batches that have exceeded the retention TTL (24 h).
// It is called on every reconcile to prevent NudgeConfig status from growing indefinitely.
func PruneTerminalBatches(ctx context.Context, c client.Client, nudgeConfig *v1beta2.NudgeConfig) error {
	return retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		latest := &v1beta2.NudgeConfig{}
		if err := c.Get(ctx, types.NamespacedName{Name: nudgeConfig.Name, Namespace: nudgeConfig.Namespace}, latest); err != nil {
			return err
		}
		original := latest.DeepCopy()
		now := time.Now()
		filtered := make([]v1beta2.ActiveBatch, 0, len(latest.Status.ActiveBatches))
		for _, batch := range latest.Status.ActiveBatches {
			// A failed drain retains the captured content until an operator can
			// investigate or recover it, even after the usual terminal TTL.
			if batch.Phase == v1beta2.BatchPhaseFailed && !latest.Spec.IsTargetBatched(batch.Target) {
				filtered = append(filtered, batch)
				continue
			}
			filtered = append(filtered, FilterExpiredTerminalBatches([]v1beta2.ActiveBatch{batch}, now)...)
		}
		if len(filtered) == len(latest.Status.ActiveBatches) {
			return nil
		}
		latest.Status.ActiveBatches = filtered
		return c.Status().Patch(ctx, latest, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{}))
	})
}

// PruneCompletedBatches is retained for callers while terminal-batch pruning is rolled out.
func PruneCompletedBatches(ctx context.Context, c client.Client, nudgeConfig *v1beta2.NudgeConfig) error {
	return PruneTerminalBatches(ctx, c, nudgeConfig)
}

// HasFiringNudgeBatches reports whether any batch is waiting on a nudge PipelineRun.
func HasFiringNudgeBatches(batches []v1beta2.ActiveBatch) bool {
	for i := range batches {
		if batches[i].Phase == v1beta2.BatchPhaseFiring {
			return true
		}
	}
	return false
}

// BatchShouldFire reports whether an accumulating batch is due to fire at now.
func BatchShouldFire(batch *v1beta2.ActiveBatch, now time.Time) bool {
	if len(batch.Accumulated) == 0 && len(batch.Failed) == 0 {
		return false
	}
	return batchTimerExpired(batch, now)
}

func batchTimerExpired(batch *v1beta2.ActiveBatch, now time.Time) bool {
	if !batch.HardDeadline.IsZero() && !now.Before(batch.HardDeadline.Time) {
		return true
	}
	if batch.FireAt != nil && !now.Before(batch.FireAt.Time) {
		return true
	}
	return false
}

// BatchAllowsScheduledFire reports whether a due batch may fire on the debounce/deadline schedule.
func BatchAllowsScheduledFire(batch *v1beta2.ActiveBatch, failurePolicy v1beta2.FailurePolicyType) bool {
	if len(batch.Failed) == 0 {
		return true
	}
	if failurePolicy == v1beta2.FailurePolicyProceedWithPartial {
		return len(batch.Accumulated) > 0
	}
	return false
}

// nextWakeForBatch returns the time until the earliest of fireAt and hardDeadline
// for a single accumulating batch. The result is non-positive when a timer has
// already elapsed, meaning the batch is due now.
//
// Callers must only invoke this when at least one timer is set (FireAt non-nil
// or HardDeadline non-zero). With neither timer set, the zero return is
// indistinguishable from "due now" and must not be treated as a wake signal.
func nextWakeForBatch(batch *v1beta2.ActiveBatch, now time.Time) time.Duration {
	var earliest time.Duration
	var set bool
	if batch.FireAt != nil {
		earliest, set = batch.FireAt.Sub(now), true
	}
	if !batch.HardDeadline.IsZero() {
		if d := batch.HardDeadline.Sub(now); !set || d < earliest {
			earliest = d
		}
	}
	return earliest
}

// NextBatchWakeDuration returns the time until the next batch should be checked.
// It uses the earlier of fireAt and hardDeadline so a batch whose debounce keeps
// sliding forward still wakes when the hard deadline is reached.
// Empty Accumulating batches with a timer set are still scheduled so
// ProcessDueNudgeBatches can mark them Failed when the timer expires.
// Terminal batches are scheduled at their retention expiry for status cleanup.
func NextBatchWakeDuration(batches []v1beta2.ActiveBatch) time.Duration {
	now := time.Now()
	var next time.Duration
	for i := range batches {
		if batches[i].Phase == v1beta2.BatchPhaseFiring {
			return time.Nanosecond
		}
	}
	for i := range batches {
		batch := &batches[i]
		if isTerminalBatch(batch.Phase) {
			terminalAt := batch.CreatedAt.Time
			if batch.Phase == v1beta2.BatchPhaseCompleted && batch.CompletedAt != nil {
				terminalAt = batch.CompletedAt.Time
			}
			if terminalAt.IsZero() {
				continue
			}
			wait := terminalAt.Add(completedBatchTTL).Sub(now)
			if wait <= 0 {
				// A terminal batch can expire between pruning and this calculation.
				// Request an immediate reconcile so cleanup is not left waiting for
				// an unrelated watch event.
				return time.Nanosecond
			}
			if next == 0 || wait < next {
				next = wait
			}
			continue
		}
		if batch.Phase != v1beta2.BatchPhaseAccumulating {
			continue
		}
		if batch.FireAt == nil && batch.HardDeadline.IsZero() {
			continue
		}
		wait := nextWakeForBatch(batch, now)
		if wait <= 0 {
			return 0
		}
		if next == 0 || wait < next {
			next = wait
		}
	}
	return next
}

// findAccumulatingBatch returns the index and batch in Accumulating phase for target, or (-1, nil) if none exists.
func findAccumulatingBatch(batches []v1beta2.ActiveBatch, target string) (int, *v1beta2.ActiveBatch) {
	for i := range batches {
		if batches[i].Target == target && batches[i].Phase == v1beta2.BatchPhaseAccumulating {
			return i, &batches[i]
		}
	}
	return -1, nil
}

// findForceFireBatch locates the batch that should respond to spec.actions.forceFire for target.
// Whether partial/failed batches may fire is decided by validateForceFireBatch, not here.
func findForceFireBatch(batches []v1beta2.ActiveBatch, target string, includePartial bool) (int, *v1beta2.ActiveBatch) {
	_ = includePartial
	idx, batch := findAccumulatingBatch(batches, target)
	if batch != nil {
		return idx, batch
	}
	for i := range batches {
		if batches[i].Target != target {
			continue
		}
		switch batches[i].Phase {
		case v1beta2.BatchPhaseBlocked, v1beta2.BatchPhaseFailed:
			return i, &batches[i]
		}
	}
	return -1, nil
}

// firingReplayMatch, when set, lets idempotent success replays attach to a Firing batch for the
// same target instead of opening a new window (capture may have moved the batch to Firing inline).
func findOrCreateAcceptingBatch(
	batches []v1beta2.ActiveBatch,
	target string,
	now metav1.Time,
	maxWait time.Duration,
	firingReplayMatch func(v1beta2.ActiveBatch) bool,
) (int, *v1beta2.ActiveBatch, []v1beta2.ActiveBatch) {
	for i := range batches {
		if batches[i].Target == target &&
			(batches[i].Phase == v1beta2.BatchPhaseAccumulating || batches[i].Phase == v1beta2.BatchPhaseBlocked) {
			return i, &batches[i], batches
		}
	}
	if firingReplayMatch != nil {
		for i := range batches {
			if batches[i].Target == target &&
				batches[i].Phase == v1beta2.BatchPhaseFiring &&
				firingReplayMatch(batches[i]) {
				return i, &batches[i], batches
			}
		}
	}

	// No open batch found — remove any stale terminal batch for this target before creating a new one.
	filtered := batches[:0:len(batches)]
	for _, b := range batches {
		if b.Target == target && isTerminalBatch(b.Phase) {
			continue
		}
		filtered = append(filtered, b)
	}
	batches = filtered

	batchID := newBatchID(target, now)
	newBatch := v1beta2.ActiveBatch{
		Target:           target,
		BatchID:          batchID,
		Phase:            v1beta2.BatchPhaseAccumulating,
		CreatedAt:        now,
		HardDeadline:     metav1.NewTime(now.Add(maxWait)),
		NudgePipelineRun: BatchedNudgePipelineRunName(batchID, 0),
		Accumulated:      []v1beta2.AccumulatedEntry{},
	}
	batches = append(batches, newBatch)
	return len(batches) - 1, &batches[len(batches)-1], batches
}

func isBatchFiringForTarget(batches []v1beta2.ActiveBatch, target string) bool {
	return hasBatchInPhase(batches, target, v1beta2.BatchPhaseFiring)
}

// isBatchCompletedForTarget reports whether the retained batch for target has
// already finished. A forceFire action must not reopen a completed delivery.
func isBatchCompletedForTarget(batches []v1beta2.ActiveBatch, target string) bool {
	return hasBatchInPhase(batches, target, v1beta2.BatchPhaseCompleted)
}

func hasBatchInPhase(batches []v1beta2.ActiveBatch, target string, phase v1beta2.BatchPhase) bool {
	for i := range batches {
		if batches[i].Target == target && batches[i].Phase == phase {
			return true
		}
	}
	return false
}

// newBatchID returns batchId as <target>_<createdAt-epoch-nanoseconds> per ADR-0072.
func newBatchID(target string, createdAt metav1.Time) string {
	return fmt.Sprintf("%s_%d", target, createdAt.UnixNano())
}

func upsertAccumulatedEntry(batch *v1beta2.ActiveBatch, entry v1beta2.AccumulatedEntry) {
	for i := range batch.Accumulated {
		if batch.Accumulated[i].From == entry.From {
			batch.Accumulated[i] = entry
			return
		}
	}
	batch.Accumulated = append(batch.Accumulated, entry)
}

func removeAccumulatedComponent(batch *v1beta2.ActiveBatch, from string) {
	filtered := make([]v1beta2.AccumulatedEntry, 0, len(batch.Accumulated))
	for _, entry := range batch.Accumulated {
		if entry.From != from {
			filtered = append(filtered, entry)
		}
	}
	batch.Accumulated = filtered
}

func upsertFailedEntry(batch *v1beta2.ActiveBatch, entry v1beta2.FailedEntry) {
	for i := range batch.Failed {
		if batch.Failed[i].From == entry.From {
			batch.Failed[i] = entry
			return
		}
	}
	batch.Failed = append(batch.Failed, entry)
}

func removeFailedComponent(batch *v1beta2.ActiveBatch, from string) {
	filtered := make([]v1beta2.FailedEntry, 0, len(batch.Failed))
	for _, entry := range batch.Failed {
		if entry.From != from {
			filtered = append(filtered, entry)
		}
	}
	batch.Failed = filtered
}

func scheduleBatchFire(batch *v1beta2.ActiveBatch, now metav1.Time, debounce time.Duration) {
	if batch.Phase == v1beta2.BatchPhaseBlocked {
		return
	}
	if !now.Time.Before(batch.HardDeadline.Time) {
		batch.FireAt = &metav1.Time{Time: now.Time}
		return
	}
	fireAt := metav1.NewTime(now.Add(debounce))
	batch.FireAt = &fireAt
}

func validateForceFireBatch(batch *v1beta2.ActiveBatch, includePartial bool) error {
	if includePartial || len(batch.Failed) == 0 {
		return nil
	}
	return fmt.Errorf("forceFire rejected: includePartial=false but failed components remain: %s", strings.Join(failedComponentNames(batch), ", "))
}

func failedComponentNames(batch *v1beta2.ActiveBatch) []string {
	names := make([]string, 0, len(batch.Failed))
	for _, entry := range batch.Failed {
		names = append(names, entry.From)
	}
	return names
}

func accumulatedEntryFromBuild(buildPLR *tektonv1.PipelineRun, buildResult *NudgeBuildResult, capturedAt metav1.Time) v1beta2.AccumulatedEntry {
	return v1beta2.AccumulatedEntry{
		From:                     buildResult.SourceComponentName,
		ImageDigest:              buildResult.Digest,
		BuildPipelineRun:         buildPLR.Name,
		BuiltImageRepository:     buildResult.BuiltImageRepository,
		BuiltImageTag:            buildResult.BuiltImageTag,
		NudgeFileMatches:         buildResult.FileMatches,
		GitRepoAtShaLink:         buildResult.GitRepoAtShaLink,
		DistributionRepositories: buildResult.DistributionRepositories,
		BuildPipelineRunUID:      string(buildPLR.UID),
		BuildServiceAccountName:  buildPLR.Spec.TaskRunTemplate.ServiceAccountName,
		CapturedAt:               capturedAt,
	}
}

// finishSuccessfulSourceCapture clears the source from failed, returns the batch to Accumulating
// when unblocked, resets debounce, and fires immediately when the batch is already due (ADR-0072).
func finishSuccessfulSourceCapture(
	ctx context.Context,
	c client.Client,
	nc *v1beta2.NudgeConfig,
	batch *v1beta2.ActiveBatch,
	sourceComponent, targetName string,
	now metav1.Time,
) {
	debounce, _, failurePolicy := nc.Spec.EffectiveBatchPolicy(targetName)
	removeFailedComponent(batch, sourceComponent)
	if batch.Phase == v1beta2.BatchPhaseFiring {
		return
	}
	if batch.Phase == v1beta2.BatchPhaseBlocked && len(batch.Failed) == 0 {
		batch.Phase = v1beta2.BatchPhaseAccumulating
	}
	scheduleBatchFire(batch, now, debounce)
	maybeFireDueBatchAfterCapture(ctx, c, nc, batch, failurePolicy, now.Time)
}

func batchHasAccumulatedCapture(batch v1beta2.ActiveBatch, sourceComponent, sourceRef, digest string) bool {
	for _, entry := range batch.Accumulated {
		if entry.From != sourceComponent || entry.BuildPipelineRun != sourceRef {
			continue
		}
		if digest != "" && entry.ImageDigest != digest {
			continue
		}
		return true
	}
	return false
}

// maybeFireDueBatchAfterCapture fires a due batch during capture so repairs after hardDeadline
// do not wait for the next reconcile wake (ADR-0072). Mirrors the guards in ProcessDueNudgeBatches.
func maybeFireDueBatchAfterCapture(
	ctx context.Context,
	c client.Client,
	nc *v1beta2.NudgeConfig,
	batch *v1beta2.ActiveBatch,
	failurePolicy v1beta2.FailurePolicyType,
	now time.Time,
) {
	if batch.Phase != v1beta2.BatchPhaseAccumulating || !nc.Spec.IsTargetBatched(batch.Target) || len(eligibleAccumulatedEntries(batch)) == 0 {
		return
	}
	if !BatchAllowsScheduledFire(batch, failurePolicy) {
		return
	}
	if !batchTimerExpired(batch, now) {
		return
	}
	if isBatchFiringForTarget(nc.Status.ActiveBatches, batch.Target) {
		return
	}
	if err := fireBatch(ctx, c, nc, batch); err != nil {
		// Repair already unblocked the batch and scheduled fireAt; leave it due so
		// ProcessDueNudgeBatches can retry rather than marking the batch failed.
		logger.FromContext(ctx).Error(err, "failed to fire batch after successful repair",
			"batchId", batch.BatchID, "target", batch.Target)
	}
}

func recordBuildPLRForBatchedNudge(
	ctx context.Context,
	c client.Client,
	nudgeConfig *v1beta2.NudgeConfig,
	targetName string,
	buildPLR *tektonv1.PipelineRun,
	buildResult *NudgeBuildResult,
) error {
	return retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		latest := &v1beta2.NudgeConfig{}
		if err := c.Get(ctx, types.NamespacedName{Name: nudgeConfig.Name, Namespace: nudgeConfig.Namespace}, latest); err != nil {
			return err
		}
		// A policy change during a conflict retry must be reclassified by the
		// caller, not recorded against the stale batching decision.
		if nudgeConfig.UID != "" && (nudgeConfig.UID != latest.UID || nudgeConfig.Generation != latest.Generation) {
			return fmt.Errorf("NudgeConfig changed while recording batch for target %q", targetName)
		}
		original := latest.DeepCopy()

		now := metav1.Now()
		_, maxWait, _ := latest.Spec.EffectiveBatchPolicy(targetName)
		firingReplayMatch := func(batch v1beta2.ActiveBatch) bool {
			return batchHasAccumulatedCapture(batch, buildResult.SourceComponentName, buildPLR.Name, buildResult.Digest)
		}
		batchIdx, _, batches := findOrCreateAcceptingBatch(latest.Status.ActiveBatches, targetName, now, maxWait, firingReplayMatch)
		latest.Status.ActiveBatches = batches
		batch := &latest.Status.ActiveBatches[batchIdx]
		if batch.Phase == v1beta2.BatchPhaseFiring && batch.DrainPending {
			// An idempotent capture replay must not alter a reserved drain payload.
			return nil
		}

		upsertAccumulatedEntry(batch, accumulatedEntryFromBuild(buildPLR, buildResult, now))
		finishSuccessfulSourceCapture(ctx, c, latest, batch, buildResult.SourceComponentName, targetName, now)

		latest.Status.ActiveBatches[batchIdx] = *batch
		ReconcileBatchBlockedCondition(latest, now)
		return c.Status().Patch(ctx, latest, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{}))
	})
}

func recordSuccessForBatchedNudge(
	ctx context.Context,
	c client.Client,
	nudgeConfig *v1beta2.NudgeConfig,
	targetName, sourceComponent, sourceRef, digest, serviceAccountName string,
) error {
	return retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		latest := &v1beta2.NudgeConfig{}
		if err := c.Get(ctx, types.NamespacedName{Name: nudgeConfig.Name, Namespace: nudgeConfig.Namespace}, latest); err != nil {
			return err
		}
		// A policy change during a conflict retry must be reclassified by the
		// caller, not recorded against the stale batching decision.
		if nudgeConfig.UID != "" && (nudgeConfig.UID != latest.UID || nudgeConfig.Generation != latest.Generation) {
			return fmt.Errorf("NudgeConfig changed while recording batch for target %q", targetName)
		}
		original := latest.DeepCopy()

		now := metav1.Now()
		_, maxWait, _ := latest.Spec.EffectiveBatchPolicy(targetName)
		firingReplayMatch := func(batch v1beta2.ActiveBatch) bool {
			return batchHasAccumulatedCapture(batch, sourceComponent, sourceRef, digest)
		}
		batchIdx, _, batches := findOrCreateAcceptingBatch(latest.Status.ActiveBatches, targetName, now, maxWait, firingReplayMatch)
		latest.Status.ActiveBatches = batches
		batch := &latest.Status.ActiveBatches[batchIdx]
		if batch.Phase == v1beta2.BatchPhaseFiring && batch.DrainPending {
			return nil
		}

		for _, entry := range batch.Accumulated {
			if entry.From == sourceComponent &&
				entry.ImageDigest == digest &&
				entry.BuildPipelineRun == sourceRef {
				finishSuccessfulSourceCapture(ctx, c, latest, batch, sourceComponent, targetName, now)
				latest.Status.ActiveBatches[batchIdx] = *batch
				ReconcileBatchBlockedCondition(latest, now)
				return c.Status().Patch(ctx, latest, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{}))
			}
		}

		upsertAccumulatedEntry(batch, v1beta2.AccumulatedEntry{
			From:                    sourceComponent,
			ImageDigest:             digest,
			BuildPipelineRun:        sourceRef,
			CapturedAt:              now,
			BuildServiceAccountName: serviceAccountName,
		})
		finishSuccessfulSourceCapture(ctx, c, latest, batch, sourceComponent, targetName, now)

		latest.Status.ActiveBatches[batchIdx] = *batch
		ReconcileBatchBlockedCondition(latest, now)
		return c.Status().Patch(ctx, latest, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{}))
	})
}

func recordFailureForBatchedNudge(
	ctx context.Context,
	c client.Client,
	nudgeConfig *v1beta2.NudgeConfig,
	targetName, sourceComponent, sourceRef, reason string,
) error {
	return retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		latest := &v1beta2.NudgeConfig{}
		if err := c.Get(ctx, types.NamespacedName{Name: nudgeConfig.Name, Namespace: nudgeConfig.Namespace}, latest); err != nil {
			return err
		}
		// A policy change during a conflict retry must be reclassified by the
		// caller, not recorded against the stale batching decision.
		if nudgeConfig.UID != "" && (nudgeConfig.UID != latest.UID || nudgeConfig.Generation != latest.Generation) {
			return fmt.Errorf("NudgeConfig changed while recording batch for target %q", targetName)
		}
		original := latest.DeepCopy()

		now := metav1.Now()
		debounce, maxWait, failurePolicy := latest.Spec.EffectiveBatchPolicy(targetName)
		batchIdx, _, batches := findOrCreateAcceptingBatch(latest.Status.ActiveBatches, targetName, now, maxWait, nil)
		latest.Status.ActiveBatches = batches
		batch := &latest.Status.ActiveBatches[batchIdx]

		for _, entry := range batch.Failed {
			if entry.From == sourceComponent &&
				entry.BuildPipelineRun == sourceRef &&
				entry.Reason == reason {
				return nil
			}
		}

		removeAccumulatedComponent(batch, sourceComponent)
		upsertFailedEntry(batch, v1beta2.FailedEntry{
			From:             sourceComponent,
			BuildPipelineRun: sourceRef,
			Reason:           reason,
			CapturedAt:       now,
		})

		if failurePolicy == v1beta2.FailurePolicyBlock {
			batch.Phase = v1beta2.BatchPhaseBlocked
			batch.FireAt = nil
		} else {
			scheduleBatchFire(batch, now, debounce)
		}

		latest.Status.ActiveBatches[batchIdx] = *batch
		ReconcileBatchBlockedCondition(latest, now)
		return c.Status().Patch(ctx, latest, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{}))
	})
}

// fireBatch creates or reconciles the batched Renovate PipelineRun for batch and sets batch to Firing (or Completed if the PLR already exists).
func fireBatch(ctx context.Context, c client.Client, nudgeConfig *v1beta2.NudgeConfig, batch *v1beta2.ActiveBatch) error {
	eligible := eligibleAccumulatedEntries(batch)
	if len(eligible) == 0 {
		return fmt.Errorf("cannot fire empty batch %q", batch.BatchID)
	}
	payloadBatch := *batch
	payloadBatch.Accumulated = eligible

	plannedName := batch.NudgePipelineRun
	if plannedName == "" {
		plannedName = batchPipelineRunName(batch.BatchID, batch.RetryCount, batch.ManualRecoveryGeneration)
	}
	existingPLR := &tektonv1.PipelineRun{}
	// Retry everything but NotFound: the PipelineRun is read through the informer cache, and
	// treating a transient lookup failure as "not fired yet" would rebuild the Renovate payload
	// from a reference build PipelineRun that may already be pruned.
	getErr := retry.OnError(retry.DefaultBackoff, func(err error) bool { return !apierrors.IsNotFound(err) }, func() error {
		return c.Get(ctx, types.NamespacedName{Name: plannedName, Namespace: nudgeConfig.Namespace}, existingPLR)
	})
	if getErr == nil && !existingPLR.IsPending() {
		if err := validateBatchedNudgePipelineRun(existingPLR, batch.BatchID); err != nil {
			return fmt.Errorf("refusing to adopt batched nudge PipelineRun %q: %w", plannedName, err)
		}
		batch.NudgePipelineRun = plannedName
		batch.Phase = v1beta2.BatchPhaseFiring
		batch.Message = fmt.Sprintf("reconciled existing nudge PipelineRun with %d eligible build(s)", len(eligible))
		return nil
	}
	if getErr != nil && !apierrors.IsNotFound(getErr) {
		return fmt.Errorf("looking up batched nudge PipelineRun %q: %w", plannedName, getErr)
	}
	if getErr == nil {
		// A pending PipelineRun is one tekton-kueue still holds in its queue, or one an earlier fire
		// created but did not finish creating its support objects for (STONEINTG-1907). Fall
		// through to CreateBatchedNudgePipelineRun, which adopts it and creates whatever support
		// object is missing under the same deterministic name; it does not start the PipelineRun,
		// which tekton-kueue does on admission.
		logger.FromContext(ctx).Info("repairing pending batched nudge PipelineRun", "name", plannedName, "batchId", batch.BatchID)
	}

	referencePLR, target, renovateEntries, err := buildBatchedRenovatePayload(ctx, c, nudgeConfig, &payloadBatch)
	if err != nil {
		return err
	}

	plrName, err := CreateBatchedNudgePipelineRunForDelivery(ctx, c, referencePLR, target, renovateEntries, batch.BatchID, batch.RetryCount, batch.ManualRecoveryGeneration)
	if err != nil {
		return err
	}

	batch.NudgePipelineRun = plrName
	batch.Phase = v1beta2.BatchPhaseFiring
	batch.Message = fmt.Sprintf("fired with %d eligible build(s)", len(eligible))
	return nil
}

func retryFiringBatch(ctx context.Context, c client.Client, nudgeConfig *v1beta2.NudgeConfig, batch *v1beta2.ActiveBatch) error {
	eligible := eligibleAccumulatedEntries(batch)
	if len(eligible) == 0 {
		return fmt.Errorf("cannot retry empty batch %q", batch.BatchID)
	}
	payloadBatch := *batch
	payloadBatch.Accumulated = eligible
	referencePLR, target, renovateEntries, err := buildBatchedRenovatePayload(ctx, c, nudgeConfig, &payloadBatch)
	if err != nil {
		return err
	}
	plrName, err := CreateBatchedNudgePipelineRunForDelivery(ctx, c, referencePLR, target, renovateEntries, batch.BatchID, batch.RetryCount, batch.ManualRecoveryGeneration)
	if err != nil {
		return err
	}
	batch.NudgePipelineRun = plrName
	batch.Message = fmt.Sprintf("retry %d for batch with %d eligible build(s)", batch.RetryCount, len(eligible))
	return nil
}

// eligibleAccumulatedEntries returns successful observations whose source does not have a current failure.
// A newer failure supersedes a previously recorded success for the same source until that source repairs.
func eligibleAccumulatedEntries(batch *v1beta2.ActiveBatch) []v1beta2.AccumulatedEntry {
	failedSources := make(map[string]struct{}, len(batch.Failed))
	for _, failed := range batch.Failed {
		failedSources[failed.From] = struct{}{}
	}
	eligible := make([]v1beta2.AccumulatedEntry, 0, len(batch.Accumulated))
	entryIndex := make(map[string]int, len(batch.Accumulated))
	for _, accumulated := range batch.Accumulated {
		if _, failed := failedSources[accumulated.From]; !failed {
			if index, found := entryIndex[accumulated.From]; found {
				if !accumulated.CapturedAt.Time.Before(eligible[index].CapturedAt.Time) {
					eligible[index] = accumulated
				}
				continue
			}
			entryIndex[accumulated.From] = len(eligible)
			eligible = append(eligible, accumulated)
		}
	}
	return eligible
}

func failEmptyEligibleBatch(batch *v1beta2.ActiveBatch) {
	batch.Phase = v1beta2.BatchPhaseFailed
	batch.Message = "no eligible successful builds to nudge"
}

func referenceBuildPLRForBatch(
	ctx context.Context,
	c client.Client,
	namespace string,
	batch *v1beta2.ActiveBatch,
) (*tektonv1.PipelineRun, error) {
	for _, entry := range batch.Accumulated {
		buildPLR := &tektonv1.PipelineRun{}
		err := c.Get(ctx, types.NamespacedName{Name: entry.BuildPipelineRun, Namespace: namespace}, buildPLR)
		if err == nil {
			return buildPLR, nil
		}
		if !apierrors.IsNotFound(err) {
			return nil, fmt.Errorf("loading reference build PipelineRun %q: %w", entry.BuildPipelineRun, err)
		}
	}
	saName := tektonconsts.DefaultPipelineServiceAccount
	for _, entry := range batch.Accumulated {
		if entry.BuildServiceAccountName != "" {
			saName = entry.BuildServiceAccountName
			break
		}
	}
	return &tektonv1.PipelineRun{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace},
		Spec: tektonv1.PipelineRunSpec{
			TaskRunTemplate: tektonv1.PipelineTaskRunTemplate{
				ServiceAccountName: saName,
			},
		},
	}, nil
}

func buildBatchedRenovatePayload(
	ctx context.Context,
	c client.Client,
	nudgeConfig *v1beta2.NudgeConfig,
	batch *v1beta2.ActiveBatch,
) (*tektonv1.PipelineRun, NudgeTarget, []BatchedRenovateEntry, error) {
	referencePLR, err := referenceBuildPLRForBatch(ctx, c, nudgeConfig.Namespace, batch)
	if err != nil {
		return nil, NudgeTarget{}, nil, err
	}
	targetComponent := &applicationapiv1alpha1.Component{}
	if err := c.Get(ctx, types.NamespacedName{Name: batch.Target, Namespace: nudgeConfig.Namespace}, targetComponent); err != nil {
		return nil, NudgeTarget{}, nil, fmt.Errorf("loading target component %q: %w", batch.Target, err)
	}

	var renovateEntries []BatchedRenovateEntry
	objectLoader := loader.NewLoader()
	for _, accumulated := range batch.Accumulated {
		sourceComponent := &applicationapiv1alpha1.Component{}
		if err := c.Get(ctx, types.NamespacedName{Name: accumulated.From, Namespace: nudgeConfig.Namespace}, sourceComponent); err != nil {
			return nil, NudgeTarget{}, nil, fmt.Errorf("loading source component %q: %w", accumulated.From, err)
		}
		buildResult, err := buildResultForAccumulatedEntry(ctx, c, nudgeConfig.Namespace, accumulated, sourceComponent, referencePLR)
		if err != nil {
			return nil, NudgeTarget{}, nil, err
		}
		renovateEntries = append(renovateEntries, BatchedRenovateEntry{BuildResult: buildResult})
	}

	saName := referencePLR.Spec.TaskRunTemplate.ServiceAccountName
	if saName == "" {
		saName = tektonconsts.DefaultPipelineServiceAccount
	}
	firstSource := &applicationapiv1alpha1.Component{}
	if err := c.Get(ctx, types.NamespacedName{Name: batch.Accumulated[0].From, Namespace: nudgeConfig.Namespace}, firstSource); err != nil {
		return nil, NudgeTarget{}, nil, fmt.Errorf("loading source component %q: %w", batch.Accumulated[0].From, err)
	}
	imageRepoHost, imageRepoUser, imageRepoPwd, err := GetImageRegistryCredentials(ctx, c, objectLoader, firstSource, saName)
	if err != nil {
		return nil, NudgeTarget{}, nil, err
	}

	targets, err := GetNudgeTargetsGithubApp(ctx, c, objectLoader, []applicationapiv1alpha1.Component{*targetComponent}, imageRepoHost, imageRepoUser, imageRepoPwd)
	if err != nil {
		// Temporary GitHub App failure: fail the batch with the error instead of nudging the
		// target with a different author. Unlike the immediate flow, the batched flow has no
		// credential retry window yet, so the batch ends up Failed and visible in its status.
		return nil, NudgeTarget{}, nil, fmt.Errorf("resolving GitHub App credentials for batched nudge target %q: %w", batch.Target, err)
	}
	if len(targets) == 0 {
		targets = GetNudgeTargetsBasicAuth(ctx, c, objectLoader, []applicationapiv1alpha1.Component{*targetComponent}, imageRepoHost, imageRepoUser, imageRepoPwd)
	}
	if len(targets) == 0 {
		return nil, NudgeTarget{}, nil, fmt.Errorf("no credentials resolved for batched nudge target %q", batch.Target)
	}
	registryCredentials := make([]RegistryCredential, 0, len(batch.Accumulated))
	seenHosts := make(map[string]struct{})
	for _, accumulated := range batch.Accumulated {
		sourceComponent := &applicationapiv1alpha1.Component{}
		if err := c.Get(ctx, types.NamespacedName{Name: accumulated.From, Namespace: nudgeConfig.Namespace}, sourceComponent); err != nil {
			return nil, NudgeTarget{}, nil, fmt.Errorf("loading source component %q: %w", accumulated.From, err)
		}
		host, username, password, err := GetImageRegistryCredentials(ctx, c, objectLoader, sourceComponent, saName)
		if err != nil {
			return nil, NudgeTarget{}, nil, err
		}
		if _, seen := seenHosts[host]; !seen {
			registryCredentials = append(registryCredentials, RegistryCredential{Host: host, Username: username, Password: password})
			seenHosts[host] = struct{}{}
		}
	}
	targets[0].RegistryCredentials = registryCredentials
	return referencePLR, targets[0], renovateEntries, nil
}

func resolveReferenceBuildPLR(
	ctx context.Context,
	c client.Client,
	namespace string,
	accumulated []v1beta2.AccumulatedEntry,
) (*tektonv1.PipelineRun, error) {
	for _, entry := range accumulated {
		if entry.BuildPipelineRun == "" {
			continue
		}
		plr := &tektonv1.PipelineRun{}
		err := c.Get(ctx, types.NamespacedName{Name: entry.BuildPipelineRun, Namespace: namespace}, plr)
		if err == nil {
			return plr, nil
		}
		if !apierrors.IsNotFound(err) {
			return nil, fmt.Errorf("loading reference build PipelineRun %q: %w", entry.BuildPipelineRun, err)
		}
	}
	return &tektonv1.PipelineRun{ObjectMeta: metav1.ObjectMeta{Namespace: namespace}}, nil
}

func setNudgeConfigCondition(nc *v1beta2.NudgeConfig, conditionType string, status metav1.ConditionStatus, reason, message string, now metav1.Time) {
	meta.SetStatusCondition(&nc.Status.Conditions, metav1.Condition{
		Type:               conditionType,
		Status:             status,
		Reason:             reason,
		Message:            message,
		LastTransitionTime: now,
	})
}

func clearNudgeConfigCondition(nc *v1beta2.NudgeConfig, conditionType string) bool {
	filtered := make([]metav1.Condition, 0, len(nc.Status.Conditions))
	removed := false
	for _, cond := range nc.Status.Conditions {
		if cond.Type == conditionType {
			removed = true
			continue
		}
		filtered = append(filtered, cond)
	}
	nc.Status.Conditions = filtered
	return removed
}
