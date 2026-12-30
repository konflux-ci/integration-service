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

package v1beta2

import (
	"fmt"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// NudgeModeType defines when a nudge is triggered.
// +kubebuilder:validation:Enum=immediate;validated
type NudgeModeType string

const (
	// NudgeModeImmediate triggers the nudge as soon as the source component build succeeds.
	NudgeModeImmediate NudgeModeType = "immediate"

	// NudgeModeValidated triggers the nudge only after integration tests pass for the source component.
	NudgeModeValidated NudgeModeType = "validated"
)

// NudgeConfigSingletonName is the required name for the singleton NudgeConfig per namespace.
const NudgeConfigSingletonName = "nudge-config"

// NudgeConfigConditionForceFireRejected is set when spec.actions.forceFire could not be applied.
const NudgeConfigConditionForceFireRejected = "ForceFireRejected"

// NudgeConfigConditionForceFireIgnored is set when spec.actions.forceFire is ignored (e.g. batch already firing).
const NudgeConfigConditionForceFireIgnored = "ForceFireIgnored"

// NudgeConfigConditionOrphanedTargetConfig identifies target configuration without an incoming nudge.
const NudgeConfigConditionOrphanedTargetConfig = "OrphanedTargetConfig"

// NudgeConfigConditionBatchBlocked is set while any active batch is in Blocked phase (ADR 0072).
const NudgeConfigConditionBatchBlocked = "BatchBlocked"

// NudgeRelationship defines a single nudge from one component to another.
type NudgeRelationship struct {
	// From is the source component name that triggers the nudge when its build succeeds.
	// +required
	From ComponentVersion `json:"from"`

	// To is the target component name that receives the nudge.
	// +required
	To ComponentVersion `json:"to"`

	// Mode defines when the nudge is triggered.
	// "immediate" triggers on build success; "validated" triggers after integration tests pass.
	// +kubebuilder:default=immediate
	// +optional
	Mode NudgeModeType `json:"mode,omitempty"`

	// GatingGroup is reserved for Phase 2 group-based gating and is not enforced in Phase 1.
	// +kubebuilder:validation:MaxLength=63
	// +optional
	GatingGroup string `json:"gatingGroup,omitempty"`
}

// ComponentVersion combines the component name and version strings
type ComponentVersion struct {
	// Component is the name of the Component
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +required
	Component string `json:"component"`

	// TODO: make version required when we get rid of old application model
	// Version is the version of the Component
	// +kubebuilder:validation:MaxLength=253
	// +optional
	Version string `json:"version"`
}

// String returns the canonical string representation of the component version.
func (cv ComponentVersion) String() string {
	if cv.Version == "" {
		return cv.Component
	}
	return fmt.Sprintf("%s/%s", cv.Component, cv.Version)
}

// FailurePolicyType defines how a batch behaves when a member source build fails.
// Wire values use PascalCase to align with Kubernetes policy enums (for example admission webhook FailurePolicy).
// NudgeModeType in this API uses lowercase values and is unchanged for compatibility.
// +kubebuilder:validation:Enum=Block;ProceedWithPartial
type FailurePolicyType string

const (
	// FailurePolicyBlock keeps the batch blocked until the failed component rebuilds
	// successfully or the user force-fires the batch.
	FailurePolicyBlock FailurePolicyType = "Block"

	// FailurePolicyProceedWithPartial fires the batch with whatever succeeded when
	// the debounce timer or hard deadline expires.
	FailurePolicyProceedWithPartial FailurePolicyType = "ProceedWithPartial"
)

const (
	// DefaultBatchDebounceTimeout is applied when BatchDefaults.DebounceTimeout is unset.
	// CEL rules on BatchDefaults hardcode duration('30m') to match this value;
	// update those kubebuilder markers and regenerate the CRD if this constant changes.
	DefaultBatchDebounceTimeout = 30 * time.Minute

	// DefaultBatchMaxWaitTime is applied when BatchDefaults.MaxWaitTime is unset.
	// CEL rules on BatchDefaults hardcode duration('4h') to match this value;
	// update those kubebuilder markers and regenerate the CRD if this constant changes.
	DefaultBatchMaxWaitTime = 4 * time.Hour

	// DefaultBatchFailurePolicy is applied when BatchDefaults.FailurePolicy is unset.
	DefaultBatchFailurePolicy FailurePolicyType = FailurePolicyBlock
)

// BatchDefaults defines namespace-wide timing and failure behavior for batched nudges:
// when several source builds nudge the same target close together, integration-service
// can coalesce them into one target build after debounceTimeout or at maxWaitTime.
// This field is reserved; no controller yet applies these defaults.
// The validating webhook emits an admission warning when batchDefaults is set.
//
// kubebuilder CEL cannot reference Go constants; the duration('30m') and duration('4h')
// literals in the XValidation markers must stay aligned with DefaultBatchDebounceTimeout
// and DefaultBatchMaxWaitTime. TestBatchDefaultsCELLiteralsMatchRuntimeDefaults enforces
// that parity on nudgeconfig_types.go and the generated CRD (run via make test in PR CI).
// +kubebuilder:validation:XValidation:rule="!has(self.debounceTimeout) || !has(self.maxWaitTime) || duration(self.maxWaitTime) > duration(self.debounceTimeout)",message="maxWaitTime must exceed debounceTimeout"
// +kubebuilder:validation:XValidation:rule="!has(self.debounceTimeout) || has(self.maxWaitTime) || duration(self.debounceTimeout) < duration('4h')",message="debounceTimeout must be less than the 4h runtime default for maxWaitTime when maxWaitTime is omitted"
// +kubebuilder:validation:XValidation:rule="!has(self.maxWaitTime) || has(self.debounceTimeout) || duration(self.maxWaitTime) > duration('30m')",message="maxWaitTime must exceed the 30m runtime default for debounceTimeout when debounceTimeout is omitted"
type BatchDefaults struct {
	// DebounceTimeout is how long to wait after the last incoming build before firing the batch.
	// Range: 1m–24h. Runtime default when unset: 30m.
	// When MaxWaitTime is also specified, DebounceTimeout must be strictly less than MaxWaitTime.
	// When MaxWaitTime is omitted, DebounceTimeout must be strictly less than the 4h runtime default.
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:Format=duration
	// +kubebuilder:validation:XValidation:rule="duration(self) >= duration('1m') && duration(self) <= duration('24h')",message="debounceTimeout must be between 1m and 24h"
	// +optional
	DebounceTimeout *metav1.Duration `json:"debounceTimeout,omitempty"`

	// MaxWaitTime is the hard deadline from the first build event, regardless of debounce resets.
	// Range: 1m–24h. Runtime default when unset: 4h.
	// When both MaxWaitTime and DebounceTimeout are set, MaxWaitTime must exceed DebounceTimeout.
	// When DebounceTimeout is omitted, MaxWaitTime must exceed the 30m runtime default.
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:Format=duration
	// +kubebuilder:validation:XValidation:rule="duration(self) >= duration('1m') && duration(self) <= duration('24h')",message="maxWaitTime must be between 1m and 24h"
	// +optional
	MaxWaitTime *metav1.Duration `json:"maxWaitTime,omitempty"`

	// FailurePolicy controls whether a failed member build blocks the batch or allows a partial fire.
	// Runtime default when unset: Block.
	// +optional
	FailurePolicy *FailurePolicyType `json:"failurePolicy,omitempty"`
}

// BatchPolicy defines per-target batch timing and failure behavior overrides.
// Unset fields inherit from spec.batchDefaults, then runtime defaults. Reserved until batching is implemented.
//
// +kubebuilder:validation:XValidation:rule="!has(self.debounceTimeout) || !has(self.maxWaitTime) || duration(self.maxWaitTime) > duration(self.debounceTimeout)",message="maxWaitTime must exceed debounceTimeout"
// +kubebuilder:validation:XValidation:rule="!has(self.debounceTimeout) || has(self.maxWaitTime) || duration(self.debounceTimeout) < duration('4h')",message="debounceTimeout must be less than the 4h runtime default for maxWaitTime when maxWaitTime is omitted"
// +kubebuilder:validation:XValidation:rule="!has(self.maxWaitTime) || has(self.debounceTimeout) || duration(self.maxWaitTime) > duration('30m')",message="maxWaitTime must exceed the 30m runtime default for debounceTimeout when debounceTimeout is omitted"
type BatchPolicy struct {
	// DebounceTimeout is how long to wait after the last incoming build before firing the batch.
	// Range: 1m–24h. Inherits from batchDefaults or 30m runtime default when unset.
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:Format=duration
	// +kubebuilder:validation:XValidation:rule="duration(self) >= duration('1m') && duration(self) <= duration('24h')",message="debounceTimeout must be between 1m and 24h"
	// +optional
	DebounceTimeout *metav1.Duration `json:"debounceTimeout,omitempty"`

	// MaxWaitTime is the hard deadline from the first build event, regardless of debounce resets.
	// Range: 1m–24h. Inherits from batchDefaults or 4h runtime default when unset.
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:Format=duration
	// +kubebuilder:validation:XValidation:rule="duration(self) >= duration('1m') && duration(self) <= duration('24h')",message="maxWaitTime must be between 1m and 24h"
	// +optional
	MaxWaitTime *metav1.Duration `json:"maxWaitTime,omitempty"`

	// FailurePolicy controls whether a failed member build blocks the batch or allows a partial fire.
	// Inherits from batchDefaults or Block runtime default when unset.
	// +optional
	FailurePolicy *FailurePolicyType `json:"failurePolicy,omitempty"`
}

// TargetConfig declares per-target batch behavior. Presence of batchPolicy opts the target into batching.
type TargetConfig struct {
	// Target is the downstream component name that may receive batched nudges.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +required
	Target string `json:"target"`

	// BatchPolicy defines per-target batch timing and failure behavior overrides.
	// When omitted, the target is not batched. An empty object opts into batching with inherited defaults.
	// +optional
	BatchPolicy *BatchPolicy `json:"batchPolicy,omitempty"`
}

// IsBatched reports whether this target opts into batch nudging.
func (tc TargetConfig) IsBatched() bool {
	return tc.BatchPolicy != nil
}

// IsTargetBatched reports whether the given target component is configured for batch nudging.
func (spec NudgeConfigSpec) IsTargetBatched(target string) bool {
	tc := spec.ResolveTargetConfig(target)
	return tc != nil && tc.IsBatched()
}

// EffectiveBatchPolicy returns resolved timing and failure behavior for a batched target.
func (spec NudgeConfigSpec) EffectiveBatchPolicy(target string) (debounce time.Duration, maxWait time.Duration, failure FailurePolicyType) {
	debounce = DefaultBatchDebounceTimeout
	maxWait = DefaultBatchMaxWaitTime
	failure = DefaultBatchFailurePolicy

	if spec.BatchDefaults != nil {
		if spec.BatchDefaults.DebounceTimeout != nil {
			debounce = spec.BatchDefaults.DebounceTimeout.Duration
		}
		if spec.BatchDefaults.MaxWaitTime != nil {
			maxWait = spec.BatchDefaults.MaxWaitTime.Duration
		}
		if spec.BatchDefaults.FailurePolicy != nil {
			failure = *spec.BatchDefaults.FailurePolicy
		}
	}

	tc := spec.ResolveTargetConfig(target)
	if tc == nil || tc.BatchPolicy == nil {
		return debounce, maxWait, failure
	}
	policy := tc.BatchPolicy
	if policy.DebounceTimeout != nil {
		debounce = policy.DebounceTimeout.Duration
	}
	if policy.MaxWaitTime != nil {
		maxWait = policy.MaxWaitTime.Duration
	}
	if policy.FailurePolicy != nil {
		failure = *policy.FailurePolicy
	}
	return debounce, maxWait, failure
}

// ValidateUniqueTargetConfig returns an error when spec.targetConfig contains duplicate target names.
func (spec NudgeConfigSpec) ValidateUniqueTargetConfig() error {
	seen := make(map[string]struct{}, len(spec.TargetConfig))
	for _, tc := range spec.TargetConfig {
		if _, dup := seen[tc.Target]; dup {
			return fmt.Errorf("duplicate targetConfig target %q not allowed", tc.Target)
		}
		seen[tc.Target] = struct{}{}
	}
	return nil
}

const (
	minBatchTiming = time.Minute
	maxBatchTiming = 24 * time.Hour
)

// ValidateEffectiveBatchPolicies rejects batched targets whose resolved debounce/maxWait violate ADR 0072
// timing rules after inheriting spec.batchDefaults and runtime defaults.
func (spec NudgeConfigSpec) ValidateEffectiveBatchPolicies() error {
	for _, tc := range spec.TargetConfig {
		if !tc.IsBatched() {
			continue
		}
		debounce, maxWait, _ := spec.EffectiveBatchPolicy(tc.Target)
		if err := validateResolvedBatchTiming(tc.Target, debounce, maxWait); err != nil {
			return err
		}
	}
	return nil
}

// ValidateBatchConfig runs webhook-level batch configuration checks not expressible as per-field CEL
// (duplicate targets with named errors, resolved timing per batched target).
func (spec NudgeConfigSpec) ValidateBatchConfig() error {
	if err := spec.ValidateUniqueTargetConfig(); err != nil {
		return err
	}
	return spec.ValidateEffectiveBatchPolicies()
}

// validateResolvedBatchTiming checks that debounce and maxWait for a batched target (after
// batchDefaults and per-target overrides are applied) each lie in 1m–24h and that maxWait
// is strictly greater than debounce, per ADR 0072. Used by ValidateEffectiveBatchPolicies.
func validateResolvedBatchTiming(target string, debounce, maxWait time.Duration) error {
	if debounce < minBatchTiming || debounce > maxBatchTiming {
		return fmt.Errorf("targetConfig target %q: debounceTimeout must be between 1m and 24h (resolved %s)", target, debounce)
	}
	if maxWait < minBatchTiming || maxWait > maxBatchTiming {
		return fmt.Errorf("targetConfig target %q: maxWaitTime must be between 1m and 24h (resolved %s)", target, maxWait)
	}
	if maxWait <= debounce {
		return fmt.Errorf("targetConfig target %q: maxWaitTime must exceed debounceTimeout (resolved debounce %s, maxWait %s)", target, debounce, maxWait)
	}
	return nil
}

// ValidateUniqueNudges returns an error when spec.nudges contains duplicate (from, to) pairs.
// Duplicate detection is done in O(n) here rather than with a CEL exists_one rule, because the
// O(n^2) CEL expression exceeds the API server cost budget at the supported 4096-item limit.
func (spec NudgeConfigSpec) ValidateUniqueNudges() error {
	seen := make(map[string]struct{}, len(spec.Nudges))
	for _, n := range spec.Nudges {
		key := n.From.String() + "\x00" + n.To.String()
		if _, dup := seen[key]; dup {
			return fmt.Errorf("duplicate (from, to) pair not allowed: %q -> %q", n.From, n.To)
		}
		seen[key] = struct{}{}
	}
	return nil
}

// ResolveTargetConfig returns the TargetConfig entry for target, or nil when not configured.
// Duplicate target names are rejected by the validating webhook; at most one entry exists per target.
func (spec NudgeConfigSpec) ResolveTargetConfig(target string) *TargetConfig {
	for i := range spec.TargetConfig {
		if spec.TargetConfig[i].Target == target {
			return &spec.TargetConfig[i]
		}
	}
	return nil
}

// Actions holds one-shot operations processed by the NudgeConfig controller and cleared after reconcile.
// The pattern matches spec.actions on Component (ADR 0056).
type Actions struct {
	// ForceFire immediately fires a batched nudge for the given target, bypassing debounce timing.
	// +optional
	ForceFire *ForceFireAction `json:"forceFire,omitempty"`
}

// ForceFireAction requests an immediate batch fire for a target component.
type ForceFireAction struct {
	// Target is the downstream component whose active batch should be force-fired.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +required
	Target string `json:"target"`

	// IncludePartial includes successful members when some batch sources failed and FailurePolicy is Block.
	// Defaults to true when unset.
	// +kubebuilder:default=true
	// +optional
	IncludePartial *bool `json:"includePartial,omitempty"`
}

// NudgeConfigSpec defines the desired nudging relationships between components
// and optional namespace-wide batch defaults.
// +kubebuilder:validation:XValidation:rule="!has(self.nudges) || self.nudges.all(n, !(n.from.component == n.to.component && (!has(n.from.version) || !has(n.to.version) || n.from.version.size() == 0 || n.to.version.size() == 0 || n.from.version == n.to.version)))",message="self-nudge not allowed: from and to must be different"
type NudgeConfigSpec struct {
	// BatchDefaults sets default debounce, max wait, and failure policy for batched nudges
	// to shared targets in this namespace (see BatchDefaults). Reserved until batching is implemented.
	// +optional
	BatchDefaults *BatchDefaults `json:"batchDefaults,omitempty"`

	// Actions holds one-shot operations processed by the controller and then cleared from spec.
	// +optional
	Actions *Actions `json:"actions,omitempty"`

	// TargetConfig lists per-target batch policies. Targets without batchPolicy are not batched.
	// Controllers and operators must patch NudgeConfig spec with merge semantics so targetConfig
	// and actions are not dropped when updating other spec fields.
	// +kubebuilder:validation:MaxItems=360
	// +optional
	TargetConfig []TargetConfig `json:"targetConfig,omitempty"`

	// Nudges is the list of component nudge relationships.
	// +kubebuilder:validation:MaxItems=4096
	// +optional
	Nudges []NudgeRelationship `json:"nudges,omitempty"`
}

// BatchPhase defines the lifecycle phase of an active batch.
// +kubebuilder:validation:Enum=Accumulating;Blocked;Firing;Failed;Completed
type BatchPhase string

const (
	// BatchPhaseAccumulating is the phase when the batch is collecting build events within the batch window.
	BatchPhaseAccumulating BatchPhase = "Accumulating"

	// BatchPhaseBlocked is the phase when the batch cannot proceed due to a dependency or gate condition.
	BatchPhaseBlocked BatchPhase = "Blocked"

	// BatchPhaseFiring is the phase when the batch is actively creating the nudge pipeline run.
	BatchPhaseFiring BatchPhase = "Firing"

	// BatchPhaseFailed is the phase when the batch encountered an unrecoverable error.
	BatchPhaseFailed BatchPhase = "Failed"

	// BatchPhaseCompleted is the phase when the batch successfully created the nudge pipeline run.
	BatchPhaseCompleted BatchPhase = "Completed"
)

// AccumulatedEntry defines a build event that has been collected into a batch.
type AccumulatedEntry struct {
	// From is the source component name whose build was captured.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +required
	From string `json:"from"`

	// ImageDigest is the OCI image digest produced by the build pipeline run.
	// +kubebuilder:validation:MinLength=1
	// +required
	ImageDigest string `json:"imageDigest"`

	// BuildPipelineRun is the name of the build PipelineRun that produced this entry.
	// +kubebuilder:validation:MinLength=1
	// +required
	BuildPipelineRun string `json:"buildPipelineRun"`

	// BuiltImageRepository is the OCI repository (without tag) from the build at capture time.
	// Persisted so the batch can fire after the build PipelineRun is pruned.
	// +optional
	BuiltImageRepository string `json:"builtImageRepository,omitempty"`

	// BuiltImageTag is the image tag from the build at capture time.
	// +optional
	BuiltImageTag string `json:"builtImageTag,omitempty"`

	// NudgeFileMatches is the Renovate file-match pattern from the build at capture time.
	// +optional
	NudgeFileMatches string `json:"nudgeFileMatches,omitempty"`

	// GitRepoAtShaLink is the source git commit link from the build at capture time.
	// +optional
	GitRepoAtShaLink string `json:"gitRepoAtShaLink,omitempty"`

	// DistributionRepositories are the release repositories (for example registry.redhat.io/...)
	// that ReleasePlanAdmissions map to the source component at capture time.
	// Persisted so the batch can fire with the same Renovate match strings as an immediate nudge.
	// +optional
	DistributionRepositories []string `json:"distributionRepositories,omitempty"`

	// BuildPipelineRunUID is the Kubernetes UID of the build PipelineRun at capture time.
	// Used for deterministic batched nudge PipelineRun naming when the build PLR is gone.
	// +optional
	BuildPipelineRunUID string `json:"buildPipelineRunUID,omitempty"`

	// BuildServiceAccountName is the TaskRun service account from the build PipelineRun at capture time.
	// +optional
	BuildServiceAccountName string `json:"buildServiceAccountName,omitempty"`

	// CapturedAt is the timestamp when this entry was added to the batch.
	// +required
	CapturedAt metav1.Time `json:"capturedAt"`
}

// FailedEntry defines a build event that could not be accumulated into the batch.
type FailedEntry struct {
	// From is the source component name whose build failed to be accumulated.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +required
	From string `json:"from"`

	// BuildPipelineRun is the name of the build PipelineRun associated with the failure.
	// +kubebuilder:validation:MinLength=1
	// +required
	BuildPipelineRun string `json:"buildPipelineRun"`

	// Reason is a human-readable explanation of why this entry failed.
	// +kubebuilder:validation:MinLength=1
	// +required
	Reason string `json:"reason"`

	// CapturedAt is the timestamp when this failure was recorded.
	// +required
	CapturedAt metav1.Time `json:"capturedAt"`
}

// ActiveBatch defines the runtime state of a single nudge batch.
// All batch state is persisted here so it survives controller restarts.
type ActiveBatch struct {
	// Target is the component name that will receive the nudge when the batch fires.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +required
	Target string `json:"target"`

	// BatchID is a unique identifier for this batch instance.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +required
	BatchID string `json:"batchId"`

	// Phase is the current lifecycle phase of this batch.
	// +required
	Phase BatchPhase `json:"phase"`

	// CreatedAt is the timestamp when this batch was first created.
	// +required
	CreatedAt metav1.Time `json:"createdAt"`

	// CompletedAt is the timestamp when the nudge PipelineRun for this batch succeeded.
	// Completed batches are retained for 24 hours from this time for observability.
	// +optional
	CompletedAt *metav1.Time `json:"completedAt,omitempty"`

	// FireAt is the scheduled time when this batch will fire and create the nudge pipeline run.
	// Nil when the batch is in Blocked phase. Semantics aligned with ADR 72 (landing in parallel).
	// +optional
	FireAt *metav1.Time `json:"fireAt,omitempty"`

	// HardDeadline is the absolute deadline by which an accumulating batch must fire,
	// regardless of debounce timer resets. If passed while blocked, the batch fires
	// immediately once unblocked rather than being abandoned.
	// +required
	HardDeadline metav1.Time `json:"hardDeadline"`

	// Accumulated is the list of build events collected into this batch.
	// +kubebuilder:validation:MaxItems=360
	// +optional
	Accumulated []AccumulatedEntry `json:"accumulated,omitempty"`

	// Failed is the list of build events that could not be accumulated into this batch.
	// +kubebuilder:validation:MaxItems=360
	// +optional
	Failed []FailedEntry `json:"failed,omitempty"`

	// NudgePipelineRun is the name of the nudge PipelineRun created when this batch fired.
	// +optional
	NudgePipelineRun string `json:"nudgePipelineRun,omitempty"`

	// Message provides additional human-readable context about the current batch state.
	// +optional
	Message string `json:"message,omitempty"`

	// RetryCount is the number of times this batch has been retried after failure.
	// Persisted to survive controller restarts.
	// +optional
	RetryCount int32 `json:"retryCount,omitempty"`

	// ManualRecoveryGeneration identifies the current operator-requested delivery
	// generation. It is incremented when forceFire reopens an exhausted failed
	// batch, giving that recovery a stable PipelineRun identity and a fresh retry
	// budget across controller restarts.
	// +optional
	ManualRecoveryGeneration int32 `json:"manualRecoveryGeneration,omitempty"`

	// DrainPending records that policy-removal delivery was reserved before the
	// PipelineRun was created. It preserves the selected payload and identity
	// across API failures and controller restarts.
	// +optional
	DrainPending bool `json:"drainPending,omitempty"`

	// CreationRetryCount is the number of retryable failures before the batch nudge
	// PipelineRun was created. It is separate from RetryCount, which tracks completed
	// delivery attempts.
	// +optional
	CreationRetryCount int32 `json:"creationRetryCount,omitempty"`
}

// NudgeConfigStatus defines the observed state of NudgeConfig.
type NudgeConfigStatus struct {
	// Conditions represent the latest available observations of the NudgeConfig's state.
	// Known condition types:
	// - StaleReferences: True when spec.nudges reference missing Components (set by the build pipeline controller).
	// - BatchDefaultsSupported: False with reason NotImplemented when spec.batchDefaults is set but not yet applied.
	//   The validating webhook also warns on create/update when batchDefaults is present.
	// - BatchBlocked: True while any active batch is in Blocked phase under failurePolicy Block (ADR 0072).
	// - OrphanedTargetConfig: True when a target configuration has no incoming nudge.
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// LastValidationTime is the timestamp of the last successful validation of the nudge graph.
	// +optional
	LastValidationTime *metav1.Time `json:"lastValidationTime,omitempty"`

	// ActiveBatches tracks the runtime state of all in-progress nudge batches.
	// Batch lifecycle (including removal of terminal entries) is managed by the controller.
	// +listType=map
	// +listMapKey=batchId
	// +kubebuilder:validation:MaxItems=360
	// +optional
	ActiveBatches []ActiveBatch `json:"activeBatches,omitempty"`

	// MissingReferences lists the spec.nudges references whose Components no longer
	// exist in the namespace, as structured from/to lists so consumers do not have
	// to parse the StaleReferences condition message.
	// Entries are component names, or component/version when the reference is
	// version-scoped, deduplicated. The field is omitted when there are no stale
	// references: absence of the field means all references are valid.
	// Like the StaleReferences condition, it is refreshed by the build pipeline
	// controller when it reconciles a build PipelineRun in the namespace.
	// +optional
	MissingReferences *MissingReferences `json:"missingReferences,omitempty"`

	// ForceFireReceipt binds an in-flight forceFire action to its selected batch.
	// It is controller-owned status rather than a GitOps-owned annotation.
	// +optional
	ForceFireReceipt *ForceFireReceipt `json:"forceFireReceipt,omitempty"`
}

// ForceFireReceipt records the durable selection and terminal outcome of a forceFire action.
type ForceFireReceipt struct {
	Request     string `json:"request"`
	BatchID     string `json:"batchID,omitempty"`
	Disposition string `json:"disposition,omitempty"`
	Message     string `json:"message,omitempty"`
}

// MissingReferences holds the deduplicated missing 'from' and 'to' component
// references of a NudgeConfig.
type MissingReferences struct {
	// From lists the missing 'from' component references.
	// +listType=set
	// +kubebuilder:validation:MaxItems=4096
	// +optional
	From []string `json:"from,omitempty"`

	// To lists the missing 'to' component references.
	// +listType=set
	// +kubebuilder:validation:MaxItems=4096
	// +optional
	To []string `json:"to,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:resource:shortName=nc
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"
// +kubebuilder:storageversion
// +kubebuilder:validation:XValidation:rule="self.metadata.name == 'nudge-config'",message="NudgeConfig must be named 'nudge-config' (singleton per namespace)"

// NudgeConfig is a namespace-scoped singleton CRD that stores component nudging relationships.
// Exactly one NudgeConfig named "nudge-config" may exist per namespace.
// Structural and singleton rules are enforced by the API server via CEL expressions;
// graph-cycle and cross-resource Component-existence checks are enforced by a validating webhook.
type NudgeConfig struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   NudgeConfigSpec   `json:"spec,omitempty"`
	Status NudgeConfigStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// NudgeConfigList contains a list of NudgeConfigs.
type NudgeConfigList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []NudgeConfig `json:"items"`
}

func init() {
	SchemeBuilder.Register(&NudgeConfig{}, &NudgeConfigList{})
}
