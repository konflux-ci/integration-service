# NudgeConfig batch failure handling

This document describes how a batched nudge handles source-build failures. It
is intentionally self-contained so that maintainers do not need access to Jira
to understand the behavior.

## Data flow

For each batched target, a successful build or validated Snapshot is recorded
in `NudgeConfig.status.activeBatches[].accumulated`. A failed source result is
recorded in `failed`. The NudgeConfig controller wakes at the earlier of the
debounce time and hard deadline. When eligible contributors remain, it creates
one aggregated Renovate PipelineRun and records the batch as `Firing`.

```mermaid
flowchart LR
    E[Source result] --> S{Successful?}
    S -->|yes| A[upsert accumulated\nremove failed entry]
    S -->|no| F[upsert failed\nremove accumulated entry]
    A --> T[set FireAt\nkeep HardDeadline]
    F --> P{failure policy}
    P -->|Block| B[Blocked\nclear FireAt]
    P -->|ProceedWithPartial| T
    T --> D{timer due?}
    D -->|eligible sources| R[Create aggregated\nRenovate PipelineRun]
    D -->|none eligible| X[Failed\nno PipelineRun]
    R --> I[Firing]
    I -->|succeeds| C[Completed]
    I -->|fails| Y{retry budget remains?}
    Y -->|yes| R
    Y -->|no| X
    FF[forceFire action] --> CL[Claim request with receipt]
    CL -->|eligible batch| R
    CL -->|strict rejection or ineligible batch| IG[Rejected or Ignored receipt]
    X -->|forceFire eligible| MR[Increment manualRecoveryGeneration\nreset delivery retry budgets]
    MR --> R
```

## Invariants and policy

`failurePolicy` is resolved per target: `targetConfig[].batchPolicy` overrides
`batchDefaults`, which otherwise falls back to the API runtime default.

- `Block` changes a batch to `Blocked`, clears `fireAt`, and prevents timer
  delivery until a repair or a qualifying force-fire action.
- `ProceedWithPartial` keeps the batch `Accumulating`. A failed source is
  visible in `failed`, while successful sources can still be delivered.
- The latest result for a source is authoritative. A newer failure removes any
  older successful digest from `accumulated`; a later success removes the
  failure and restores that source as eligible. This avoids intentionally
  delivering a known-stale digest.
- Every observation in an accepting partial batch resets `fireAt` to
  `now + debounceTimeout`. `createdAt` and `hardDeadline` never move, so
  continuous activity cannot delay delivery forever.
- A partial batch with no eligible sources reaches its timer, becomes `Failed`,
  and never creates an empty Renovate PipelineRun.
- Once a batch is `Firing`, later source observations are collected by the
  next accepting batch. The selected firing payload is therefore stable across
  retries and controller restart recovery.
- A `forceFire` request is first bound to a batch by a durable receipt. It is
  consumed only after an `Applied`, `Rejected`, or `Ignored` disposition is
  persisted. Replaced actions are `Superseded` and remain for the next
  reconcile; a claimed batch that expires before delivery is `Ignored` rather
  than silently redirected to a newer batch.
- A force-fire of a `Failed` batch begins a distinct manual recovery: it
  increments `manualRecoveryGeneration`, clears the prior PipelineRun identity,
  and resets both delivery and creation retry counters. The new generation is
  included in the deterministic PipelineRun name, so it cannot adopt the
  terminal run from the failed attempt.
- A missing firing PipelineRun has an unknown outcome and does not consume the
  delivery retry budget. The controller rechecks firing batches every five
  seconds, allowing a delayed cache or API observation to recover without
  creating a duplicate delivery.
- Retryable PipelineRun creation failures return the batch to `Accumulating`
  and defer the next attempt by five seconds. This keeps the bounded creation
  retry budget from becoming an immediate API retry loop.

## Implementation boundaries

The state transitions and timer scheduling live in
`tekton/nudging/nudge_batch.go`. Aggregated Renovate configuration and
annotations are built by the existing batched PipelineRun path. Filtering
eligible sources immediately before payload construction ensures that both
`nudging-components` and `nudging-digests` represent only the delivered
sources, including when status contains legacy or overlapping entries.

## References

- ADR-0072, *Batched Nudging for Many-to-One Component Dependencies*.
- KFLUXSE-580, Phase 3 failure-handling Epic; KFLUXSE-485, KFLUXSE-487,
  KFLUXSE-593, and KFLUXSE-595 define the detailed lifecycle behavior.
- [#1766](https://github.com/konflux-ci/integration-service/pull/1766), hard
  deadline firing.
- [#1824](https://github.com/konflux-ci/integration-service/pull/1824),
  aggregated Renovate PipelineRun creation.
- [#1825](https://github.com/konflux-ci/integration-service/pull/1825),
  completion tracking; [#1815](https://github.com/konflux-ci/integration-service/pull/1815),
  cleanup; and [#1816](https://github.com/konflux-ci/integration-service/pull/1816),
  restart recovery.

## Removing a batch policy

Removing a target's `batchPolicy` or its `targetConfig` entry stops new build
completions from entering that target's batch. The controller drains captured
work immediately, bypassing `Block` for eligible successful sources; failed
sources are excluded. A batch with no eligible successes is removed without
creating an empty PipelineRun.

Before creating the drain PipelineRun, the controller persists `Firing`, the
planned PipelineRun name, and `drainPending: true`. A restart or uncertain API
response retries the same identity and payload. Once creation succeeds, the
controller clears `drainPending` and tracks the PipelineRun normally. It
removes the batch only after successful delivery. If creation keeps failing,
inspect controller logs and repair the cause; the reservation remains in status
for retry. Exhausted or otherwise failed deliveries remain in status for manual
recovery, including beyond the usual terminal-batch retention period.

New completions use the immediate nudge path, but their PipelineRuns wait for
older removed-policy work for the same target to succeed and be cleaned up.
The build PipelineRun's nudge finalizer remains while it waits. This ordering
prevents a late drain from overwriting a newer immediate update. A failed drain
must be investigated and recovered before those immediate deliveries proceed.
If a policy is re-added after a drain is reserved, the reserved delivery still
completes under its original identity.

## Inspect and recover a batch

Use a test tenant and preserve its existing NudgeConfig fields when issuing an
operation. Set `NS` to the tenant namespace and `TARGET` to the affected target:

```bash
kubectl get nudgeconfig nudge-config -n "$NS" -o json | jq \
  --arg target "$TARGET" '{conditions: .status.conditions, action: .spec.actions, receipt: .status.forceFireReceipt, batches: [.status.activeBatches[]? | select(.target == $target)]}'
```

For `Blocked`, inspect `failed[].from`, `failed[].buildPipelineRun`, and
`failed[].reason`, then inspect the source build and repair it. A later
successful build for that source removes its failure. Once all failures clear,
the batch returns to `Accumulating`; confirm the new digest and eventual target
update. `BatchBlocked` summarizes all blocked targets, so examine each batch
rather than assuming the condition applies to every target.

`OrphanedTargetConfig` lists configured targets without an incoming nudge edge;
connect the missing edges or remove the unused target configuration to clear it.
A force-fire for a target without a matching eligible batch is ignored.

To explicitly deliver successful sources despite failed ones, request a
partial force-fire. This is a one-shot action; do not overwrite another pending
operation. `includePartial` defaults to true, but the example makes the choice
explicit:

```bash
kubectl patch nudgeconfig nudge-config -n "$NS" --type=merge \
  -p "{\"spec\":{\"actions\":{\"forceFire\":{\"target\":\"$TARGET\",\"includePartial\":true}}}}"
```

Set `includePartial` to `false` for strict behavior: a batch with failed sources
is rejected instead of delivering only successes. Inspect `ForceFireRejected` or
`ForceFireIgnored` promptly after the action clears; these conditions are
transient. A batch with no eligible successes cannot deliver an empty payload.

For `Failed`, distinguish source failures in `failed[]` from delivery failures:
inspect `message`, `creationRetryCount`, `retryCount`, and `nudgePipelineRun`.
Read the named PipelineRun's status and task logs if it exists; creation errors
may leave no run. Correct credentials, source failures, or the underlying
Renovate error before requesting a force-fire. A manual recovery of an eligible
failed batch increments `manualRecoveryGeneration` and starts a new delivery
attempt. Confirm the new PipelineRun's batch ID and source digest annotations,
its successful completion, and the actual target repository update or pull
request. A patched PipelineRun status proves only state-machine behavior, not
that Renovate updated the target.

For reproducible cluster evidence, record the NudgeConfig status and conditions,
source build names and outcomes, batch ID, delivery PipelineRun and its logs,
and the target commit or pull request. Exercise Block and repair, partial
force-fire, strict rejection, and manual delivery recovery independently. Do not
remove a batch policy as a recovery shortcut while the policy-removal drain is
not available in the deployed controller.
