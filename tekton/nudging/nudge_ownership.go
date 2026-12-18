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
	"reflect"
	"strconv"
	"strings"
	"time"

	tektonconsts "github.com/konflux-ci/integration-service/tekton/consts"
	tektonv1 "github.com/tektoncd/pipeline/pkg/apis/pipeline/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logger "sigs.k8s.io/controller-runtime/pkg/log"
)

// nudgeOwnerKind is the Kind of the nudge PipelineRun that owns the support objects.
const nudgeOwnerKind = "PipelineRun"

// errStaleNudgeOwner reports that a nudge support object of the wanted name exists and every
// owner it lists is a PipelineRun of the same name with another UID: the previous nudge
// PipelineRun was deleted and the garbage collector has not removed the object yet. The caller
// requeues; the next pass creates a fresh object (STONEINTG-1907).
var errStaleNudgeOwner = errors.New("nudge support object is owned by a previous PipelineRun of the same name")

// ErrNudgeAttemptCancelled reports that a nudge PipelineRun was cancelled, or found cancelled,
// because its Secret or ConfigMaps could not be created. The attempt is over: a retry needs a new
// PipelineRun (see NudgePipelineRunNameForBuild), not the cancelled one.
var ErrNudgeAttemptCancelled = errors.New("nudge PipelineRun attempt cancelled")

// ErrNudgeCancelFailed reports that creating the support objects of a nudge PipelineRun failed and
// the PipelineRun then could not be cancelled either. The attempt is not over: the PipelineRun is
// still there, so the retry keeps its name, adopts it, and cancels it again if the objects still
// cannot be created. Counting the attempt and moving to a new name instead would leave this
// PipelineRun waiting on its mounts, holding a queue slot and quota, next to its replacement.
var ErrNudgeCancelFailed = errors.New("nudge PipelineRun could not be cancelled")

// cancelBackoff paces the retries of a failed cancel.
var cancelBackoff = wait.Backoff{Duration: 50 * time.Millisecond, Factor: 2, Steps: 4}

// nudgeAttemptSuffix returns the name suffix of the nudge PipelineRun of the given attempt, derived
// from the build PipelineRun UID. The first attempt keeps the plain suffix, so a nudge created by a
// release that predates retries is still found; after n failed attempts the suffix changes, since a
// cancelled PipelineRun keeps its name until it is deleted.
func nudgeAttemptSuffix(uid string, failures int) string {
	if failures <= 0 {
		return deterministicSuffix(uid)
	}
	return deterministicSuffix(fmt.Sprintf("%s:attempt-%d", uid, failures))
}

// nudgeCreateFailures reads the failed-attempt count NudgeCreateFailuresAnnotation holds on the
// build PipelineRun. A missing or malformed value counts as zero.
func nudgeCreateFailures(buildPLR *tektonv1.PipelineRun) int {
	n, err := strconv.Atoi(buildPLR.GetAnnotations()[tektonconsts.NudgeCreateFailuresAnnotation])
	if err != nil || n < 0 {
		return 0
	}
	return n
}

// cancelNudgePipelineRun cancels a nudge PipelineRun whose support objects could not be created, so
// it does not run (and does not hold the objects it did get) for nothing. A PipelineRun that is
// gone, done or already cancelled counts as cancelled. Any other error, conflicts included, is
// retried with a short backoff; the last one is returned.
func cancelNudgePipelineRun(ctx context.Context, c client.Client, plr *tektonv1.PipelineRun) error {
	log := logger.FromContext(ctx)
	err := retry.OnError(cancelBackoff, func(err error) bool { return !apierrors.IsNotFound(err) }, func() error {
		current := &tektonv1.PipelineRun{}
		if err := c.Get(ctx, client.ObjectKeyFromObject(plr), current); err != nil {
			return err
		}
		if current.IsDone() || current.IsCancelled() || current.DeletionTimestamp != nil {
			return nil
		}
		patch := client.MergeFrom(current.DeepCopy())
		current.Spec.Status = tektonv1.PipelineRunSpecStatusCancelled
		return c.Patch(ctx, current, patch)
	})
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	log.Info("cancelled nudge PipelineRun after its support objects could not be created", "name", plr.Name)
	return nil
}

// createNudgeSupportObjectsOrCancel creates the support objects and, when that fails, cancels the
// PipelineRun: a nudge that cannot get its objects must not keep running or holding quota.
//   - Cancelled: the error wraps ErrNudgeAttemptCancelled and the caller counts the attempt.
//   - Cancel failed: the error wraps ErrNudgeCancelFailed and the attempt is not counted, so the retry
//     adopts the same PipelineRun and tries again (adopted PipelineRuns are cancelled too: one that
//     still cannot get its objects is the leftover of an earlier attempt).
//   - errStaleNudgeOwner is only a wait for the garbage collector to remove the objects of a
//     deleted PipelineRun of the same name, not a failure of this attempt: the PipelineRun is left
//     alone and the plain error returned for a retry.
func createNudgeSupportObjectsOrCancel(ctx context.Context, c client.Client, owner *tektonv1.PipelineRun,
	secret *corev1.Secret, configMap, caConfigMap *corev1.ConfigMap) error {
	err := createNudgeSupportObjects(ctx, c, owner, secret, configMap, caConfigMap)
	if err == nil || errors.Is(err, errStaleNudgeOwner) {
		return err
	}
	if cancelErr := cancelNudgePipelineRun(ctx, c, owner); cancelErr != nil {
		logger.FromContext(ctx).Error(cancelErr, "failed to cancel nudge PipelineRun", "name", owner.Name)
		return fmt.Errorf("%w: %w (creating its support objects failed first: %v)", ErrNudgeCancelFailed, cancelErr, err)
	}
	return fmt.Errorf("%w: %w", ErrNudgeAttemptCancelled, err)
}

// ensureNudgePipelineRun creates plr and returns the persisted object, so its UID can be used in the
// owner references of the nudge support objects.
//
// IS does not set or clear spec.status. tekton-kueue owns it: its webhook suspends the PipelineRun
// on creation and its controller clears the field when the Workload is admitted, which is how the
// queue limits how many PipelineRuns run. A component that clears it itself skips the queue, and
// tekton-kueue then stops the PipelineRun because its Workload is not admitted. The pod instead
// waits for the Secret and ConfigMaps it mounts if it starts before they exist (see
// addNudgeSecretVolume).
//
// When a PipelineRun of that name already exists it is adopted instead: the name is derived from
// the build PipelineRun UID or the batch ID, so an existing one is either this nudge's own object
// from an earlier attempt or a duplicate fired by a retry. created reports which of the two
// happened. The returned object is always the persisted one: the local object after an
// AlreadyExists error carries no UID and an owner reference built from it would be rejected.
func ensureNudgePipelineRun(ctx context.Context, c client.Client, plr *tektonv1.PipelineRun) (*tektonv1.PipelineRun, bool, error) {
	log := logger.FromContext(ctx)

	if err := c.Create(ctx, plr); err == nil {
		log.Info("created nudge PipelineRun", "name", plr.Name)
		return plr, true, nil
	} else if !apierrors.IsAlreadyExists(err) {
		return nil, false, err
	}

	existing := &tektonv1.PipelineRun{}
	key := types.NamespacedName{Name: plr.Name, Namespace: plr.Namespace}
	if err := getWithNotFoundRetry(ctx, c, key, existing); err != nil {
		return nil, false, err
	}
	if existing.DeletionTimestamp != nil {
		return nil, false, fmt.Errorf("nudge PipelineRun %s is being deleted", key.Name)
	}

	if existing.IsCancelled() || existing.IsGracefullyCancelled() || existing.IsGracefullyStopped() {
		return nil, false, fmt.Errorf("nudge PipelineRun %s was cancelled: %w", key.Name, ErrNudgeAttemptCancelled)
	}

	log.Info("nudge PipelineRun already exists; adopting it", "name", key.Name, "queued", existing.IsPending())
	return existing, false, nil
}

// createNudgeSupportObjects creates the Secret and ConfigMaps a nudge PipelineRun mounts, each owned
// by the PipelineRun. caConfigMap is nil when the cluster has no CA bundle to inject. The objects
// are independent of one another, so the first failure is returned and the caller retries the lot:
// createOwnedObjectIfMissing leaves the ones that already exist as they are.
func createNudgeSupportObjects(ctx context.Context, c client.Client, owner *tektonv1.PipelineRun,
	secret *corev1.Secret, configMap, caConfigMap *corev1.ConfigMap) error {
	if err := createOwnedObjectIfMissing(ctx, c, owner, secret); err != nil {
		return fmt.Errorf("creating Secret %s: %w", secret.Name, err)
	}
	if err := createOwnedObjectIfMissing(ctx, c, owner, configMap); err != nil {
		return fmt.Errorf("creating ConfigMap %s: %w", configMap.Name, err)
	}
	if caConfigMap != nil {
		if err := createOwnedObjectIfMissing(ctx, c, owner, caConfigMap); err != nil {
			return fmt.Errorf("creating CA ConfigMap %s: %w", caConfigMap.Name, err)
		}
	}
	return nil
}

// createOwnedObjectIfMissing creates obj with a plain owner reference to owner or, when an object
// of that name already exists, leaves it as it is (see checkForStaleNudgeOwner). The reference is a
// plain one — no Controller and no BlockOwnerDeletion — the same form
// helpers.createObjectWithOwnerReferenceIfMissing sets for the per-component ServiceAccount:
// blockOwnerDeletion would need delete on the owner, which integration-service is not granted.
// Owner references are set at creation time only, because OpenShift's
// OwnerReferencesPermissionEnforcement admission plugin refuses a change to ownerReferences by a
// requester that may not delete the object.
//
// The object is created first, deliberately: a cached Get can report an object the garbage
// collector has already removed, and Secrets are not cached at all (cmd/main.go).
func createOwnedObjectIfMissing(ctx context.Context, c client.Client, owner *tektonv1.PipelineRun, obj client.Object) error {
	log := logger.FromContext(ctx)

	obj.SetOwnerReferences(append(obj.GetOwnerReferences(), plainOwnerReference(owner)))

	if err := c.Create(ctx, obj); err == nil {
		log.Info("created nudge support object", "kind", objectKind(obj), "name", obj.GetName(), "namespace", obj.GetNamespace(), "owner", owner.Name)
		return nil
	} else if !apierrors.IsAlreadyExists(err) {
		return err
	}

	existing := obj.DeepCopyObject().(client.Object)
	key := types.NamespacedName{Name: obj.GetName(), Namespace: obj.GetNamespace()}
	if err := getWithNotFoundRetry(ctx, c, key, existing); err != nil {
		return err
	}
	return checkForStaleNudgeOwner(ctx, owner, existing)
}

// plainOwnerReference returns the reference the nudge support objects carry to their PipelineRun.
// It is deliberately constructed rather than taken from controllerutil.SetOwnerReference so that
// the absence of Controller and BlockOwnerDeletion — which keep the reference create-only, without
// extra permissions — is explicit at the call site.
func plainOwnerReference(owner *tektonv1.PipelineRun) metav1.OwnerReference {
	return metav1.OwnerReference{
		APIVersion: tektonv1.SchemeGroupVersion.String(),
		Kind:       nudgeOwnerKind,
		Name:       owner.Name,
		UID:        owner.UID,
	}
}

// checkForStaleNudgeOwner looks at the owners of a support object that already exists. It returns
// errStaleNudgeOwner when every owner it lists is a PipelineRun of owner's API group and name with
// another UID, so the caller requeues and the garbage collector removes the object in the
// meantime. It returns nil when the object lists owner's UID, has no owner, or has an owner that
// is not a PipelineRun of owner's API group and name: an unowned object is migration residue from
// before STONEINTG-1907 and cannot be adopted without delete permission, so it is left as it is.
func checkForStaleNudgeOwner(ctx context.Context, owner *tektonv1.PipelineRun, existing client.Object) error {
	log := logger.FromContext(ctx)
	refs := existing.GetOwnerReferences()
	if len(refs) == 0 {
		log.Info("nudge support object already exists without an owner reference; leaving it unchanged",
			"kind", objectKind(existing), "name", existing.GetName(), "namespace", existing.GetNamespace())
		return nil
	}

	for _, ref := range refs {
		if ref.UID == owner.UID {
			return nil
		}
		// Anything that is not a PipelineRun of this API group and name belongs to someone else,
		// so the object is left as it is rather than reported as belonging to a previous nudge.
		if !strings.HasPrefix(ref.APIVersion, tektonv1.SchemeGroupVersion.Group+"/") ||
			ref.Kind != nudgeOwnerKind || ref.Name != owner.Name {
			return nil
		}
	}

	return errStaleNudgeOwner
}

// getWithNotFoundRetry reads obj, retrying while the API reports it as missing. PipelineRuns and
// ConfigMaps are read through the informer cache, which lags a create made moments earlier in
// another request; Secrets are read uncached.
func getWithNotFoundRetry(ctx context.Context, c client.Client, key types.NamespacedName, obj client.Object) error {
	return retry.OnError(retry.DefaultBackoff, apierrors.IsNotFound, func() error {
		return c.Get(ctx, key, obj)
	})
}

// objectKind returns the Go type name of obj ("Secret", "ConfigMap") for log lines: typed objects
// returned by the client carry no TypeMeta.
func objectKind(obj client.Object) string {
	return reflect.TypeOf(obj).Elem().Name()
}
