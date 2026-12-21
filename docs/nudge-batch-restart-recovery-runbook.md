# Nudge batch restart recovery

Use this procedure to verify that a controller restart does not lose an active
batch. The namespace needs a `NudgeConfig` with at least one batched target and
a source build that can create a nudge PipelineRun.

## Accumulating batch

1. Trigger a successful source build and wait for an `Accumulating` entry in
   `status.activeBatches`.
2. Scale the integration-service controller to zero replicas, then restore its
   previous replica count.
3. Wait until the batch `fireAt` time. The restarted controller must retain the
   entries and create the aggregated nudge PipelineRun; the batch becomes
   `Firing`.

```bash
kubectl get nudgeconfig nudge-config -n <tenant-ns> \
  -o jsonpath='{range .status.activeBatches[*]}{.target}{" "}{.phase}{" "}{.nudgePipelineRun}{"\\n"}{end}'
```

## Firing batch with a deleted PipelineRun

1. Wait for a batch to be `Firing`, then delete the PipelineRun named by
   `status.activeBatches[].nudgePipelineRun`.
2. Restart the controller by scaling it to zero replicas and back up.
3. Confirm the batch remains `Firing` until its hard deadline and does not
   consume `retryCount` or create a replacement PipelineRun: deletion makes the
   delivery result unknowable. At the hard deadline it becomes `Failed`, so it
   remains visible for manual recovery.

Creation-side failures are tracked separately in `creationRetryCount`. The
controller retries a transient creation error up to three times, using the
deterministic name produced by `batchPipelineRunName(batchID, retryAttempt)`;
a completed-delivery retry uses `retryCount` and the same naming rule.

```bash
kubectl get pipelinerun -n <tenant-ns> -o json | \
  jq -r '.items[] | select(.metadata.annotations["build.konflux-ci.dev/batch-id"] != null) | .metadata.name'
```
