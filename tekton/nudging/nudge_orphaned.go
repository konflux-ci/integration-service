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
	"fmt"
	"sort"
	"strings"

	"github.com/konflux-ci/integration-service/api/v1beta2"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// SyncOrphanedTargetConfigCondition reports configured targets with no incoming nudge edge.
func SyncOrphanedTargetConfigCondition(ctx context.Context, c client.Client, nc *v1beta2.NudgeConfig) error {
	return retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		latest := &v1beta2.NudgeConfig{}
		if err := c.Get(ctx, client.ObjectKeyFromObject(nc), latest); err != nil {
			return fmt.Errorf("loading NudgeConfig for orphaned target condition: %w", err)
		}
		original := latest.DeepCopy()
		targets := make(map[string]struct{}, len(latest.Spec.Nudges))
		for _, edge := range latest.Spec.Nudges {
			targets[edge.To.Component] = struct{}{}
		}
		var orphans []string
		for _, config := range latest.Spec.TargetConfig {
			if _, ok := targets[config.Target]; !ok {
				orphans = append(orphans, config.Target)
			}
		}
		sort.Strings(orphans)
		if len(orphans) == 0 {
			meta.RemoveStatusCondition(&latest.Status.Conditions, v1beta2.NudgeConfigConditionOrphanedTargetConfig)
		} else {
			message := "targets without incoming nudges: " + strings.Join(orphans, ", ")
			meta.SetStatusCondition(&latest.Status.Conditions, metav1.Condition{Type: v1beta2.NudgeConfigConditionOrphanedTargetConfig, Status: metav1.ConditionTrue, Reason: "Orphaned", Message: message, ObservedGeneration: latest.Generation})
		}
		before := meta.FindStatusCondition(original.Status.Conditions, v1beta2.NudgeConfigConditionOrphanedTargetConfig)
		after := meta.FindStatusCondition(latest.Status.Conditions, v1beta2.NudgeConfigConditionOrphanedTargetConfig)
		if before == nil && after == nil {
			return nil
		}
		if before != nil && after != nil && *before == *after {
			return nil
		}
		if err := c.Status().Patch(ctx, latest, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{})); err != nil {
			return fmt.Errorf("updating orphaned target condition: %w", err)
		}
		return nil
	})
}
