# NudgeConfig footprint budget

This is the sizing evidence for ADR-0072 to keep a batched NudgeConfig below
the 614 KiB serialized-object budget. The regression fixture in
api/v1beta2/nudgeconfig_footprint_test.go exercises the measured lower bound
for relationships and the CRD's full status.activeBatches limit.

The remaining ADR decision and any resulting API-limit changes are tracked in
[issue #1957](https://github.com/konflux-ci/integration-service/issues/1957).

| Item | Sizing value | Enforced by |
| --- | ---: | --- |
| Nudge relationships | 2,115 (measured range: 2,115-4,096) | Footprint regression fixture; CRD maximum is 4,096 |
| Batched targets observed | 1,133 | Measurement input |
| Active batches retained in status | 360 | status.activeBatches MaxItems=360; fixture populates all 360 |
| Managed fields | 222 KiB | Footprint regression fixture sub-budget |
| Serialized status | 160 KiB | Footprint regression fixture sub-budget |
| Serialized object | 614 KiB | Footprint regression fixture |

The fixture sets `manualRecoveryGeneration: 1` on every retained active batch,
so the ADR budget includes the persisted recovery-generation field introduced
for force-fire restart safety.

The 360-item status limit is a protective API limit, not a statement that every
one of the 1,133 observed targets is active at the same instant. It bounds the
persisted in-flight state; the controller removes terminal batches after their
retention period. Any change to these limits or the persisted batch shape must
revisit this table and the regression fixture.
