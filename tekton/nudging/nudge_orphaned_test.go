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

	konfluxv1beta2 "github.com/konflux-ci/integration-service/api/konflux/v1beta2"
	"github.com/konflux-ci/integration-service/api/v1beta2"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

var _ = Describe("Orphaned target condition", func() {
	var config *v1beta2.NudgeConfig
	var scheme *runtime.Scheme
	BeforeEach(func() {
		scheme = runtime.NewScheme()
		Expect(konfluxv1beta2.AddToScheme(scheme)).To(Succeed())
		config = &v1beta2.NudgeConfig{ObjectMeta: metav1.ObjectMeta{Name: "nudge-config", Namespace: "test"}, Spec: v1beta2.NudgeConfigSpec{TargetConfig: []v1beta2.TargetConfig{{Target: "z"}, {Target: "a"}, {Target: "connected"}}, Nudges: []v1beta2.NudgeRelationship{{From: v1beta2.ComponentVersion{Component: "source"}, To: v1beta2.ComponentVersion{Component: "connected"}}}}}
	})
	It("sets, updates, and clears the condition while preserving other conditions", func() {
		config.Status.Conditions = []metav1.Condition{{Type: "Other", Status: metav1.ConditionTrue, Reason: "Other", Message: "unchanged"}}
		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(config).WithObjects(config).Build()
		Expect(SyncOrphanedTargetConfigCondition(ctx, c, config)).To(Succeed())
		current := &v1beta2.NudgeConfig{}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(config), current)).To(Succeed())
		condition := meta.FindStatusCondition(current.Status.Conditions, v1beta2.NudgeConfigConditionOrphanedTargetConfig)
		Expect(condition).NotTo(BeNil())
		Expect(condition.Message).To(Equal("targets without incoming nudges: a, z"))
		Expect(meta.FindStatusCondition(current.Status.Conditions, "Other")).NotTo(BeNil())
		Expect(SyncOrphanedTargetConfigCondition(ctx, c, current)).To(Succeed())
		current.Spec.Nudges = append(current.Spec.Nudges, v1beta2.NudgeRelationship{To: v1beta2.ComponentVersion{Component: "a"}})
		Expect(c.Update(ctx, current)).To(Succeed())
		Expect(SyncOrphanedTargetConfigCondition(ctx, c, current)).To(Succeed())
		Expect(c.Get(ctx, client.ObjectKeyFromObject(config), current)).To(Succeed())
		Expect(meta.FindStatusCondition(current.Status.Conditions, v1beta2.NudgeConfigConditionOrphanedTargetConfig).Message).To(Equal("targets without incoming nudges: z"))
		current.Spec.TargetConfig = nil
		Expect(c.Update(ctx, current)).To(Succeed())
		Expect(SyncOrphanedTargetConfigCondition(ctx, c, current)).To(Succeed())
		Expect(c.Get(ctx, client.ObjectKeyFromObject(config), current)).To(Succeed())
		Expect(meta.FindStatusCondition(current.Status.Conditions, v1beta2.NudgeConfigConditionOrphanedTargetConfig)).To(BeNil())
		Expect(meta.FindStatusCondition(current.Status.Conditions, "Other")).NotTo(BeNil())
		Expect(SyncOrphanedTargetConfigCondition(ctx, c, current)).To(Succeed())
	})
	It("retries conflicts and reports persistent API failures", func() {
		count := 0
		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(config).WithObjects(config).WithInterceptorFuncs(interceptor.Funcs{
			SubResourcePatch: func(ctx context.Context, c client.Client, subresource string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
				count++
				if count == 1 {
					return apierrors.NewConflict(schema.GroupResource{Resource: "nudgeconfigs"}, obj.GetName(), errors.New("conflict"))
				}
				return c.SubResource(subresource).Patch(ctx, obj, patch, opts...)
			},
		}).Build()
		Expect(SyncOrphanedTargetConfigCondition(ctx, c, config)).To(Succeed())
		Expect(count).To(Equal(2))
		missing := config.DeepCopy()
		missing.Name = "missing"
		Expect(SyncOrphanedTargetConfigCondition(ctx, c, missing)).To(MatchError(ContainSubstring("loading NudgeConfig")))
		broken := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(config).WithObjects(config).WithInterceptorFuncs(interceptor.Funcs{
			SubResourcePatch: func(context.Context, client.Client, string, client.Object, client.Patch, ...client.SubResourcePatchOption) error {
				return errors.New("status unavailable")
			},
		}).Build()
		Expect(SyncOrphanedTargetConfigCondition(ctx, broken, config)).To(MatchError(ContainSubstring("status unavailable")))
	})
	It("keeps the condition stable across repeated reconciles and reordered targets", func() {
		patches := 0
		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(config).WithObjects(config).WithInterceptorFuncs(interceptor.Funcs{
			SubResourcePatch: func(ctx context.Context, c client.Client, subresource string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
				patches++
				return c.SubResource(subresource).Patch(ctx, obj, patch, opts...)
			},
		}).Build()
		key := client.ObjectKeyFromObject(config)
		Expect(SyncOrphanedTargetConfigCondition(ctx, c, config)).To(Succeed())
		current := &v1beta2.NudgeConfig{}
		Expect(c.Get(ctx, key, current)).To(Succeed())
		initial := *meta.FindStatusCondition(current.Status.Conditions, v1beta2.NudgeConfigConditionOrphanedTargetConfig)
		Expect(initial.Status).To(Equal(metav1.ConditionTrue))
		Expect(patches).To(Equal(1))
		Expect(SyncOrphanedTargetConfigCondition(ctx, c, current)).To(Succeed())
		Expect(patches).To(Equal(1))

		current.Spec.TargetConfig[0], current.Spec.TargetConfig[1] = current.Spec.TargetConfig[1], current.Spec.TargetConfig[0]
		Expect(c.Update(ctx, current)).To(Succeed())
		Expect(SyncOrphanedTargetConfigCondition(ctx, c, current)).To(Succeed())
		Expect(c.Get(ctx, key, current)).To(Succeed())
		condition := meta.FindStatusCondition(current.Status.Conditions, v1beta2.NudgeConfigConditionOrphanedTargetConfig)
		Expect(condition.Message).To(Equal(initial.Message))
		Expect(condition.LastTransitionTime).To(Equal(initial.LastTransitionTime))

		// Removing one policy keeps the other orphan visible, and connecting it clears the condition.
		current.Spec.TargetConfig = []v1beta2.TargetConfig{{Target: "z"}, {Target: "connected"}}
		Expect(c.Update(ctx, current)).To(Succeed())
		Expect(SyncOrphanedTargetConfigCondition(ctx, c, current)).To(Succeed())
		Expect(c.Get(ctx, key, current)).To(Succeed())
		condition = meta.FindStatusCondition(current.Status.Conditions, v1beta2.NudgeConfigConditionOrphanedTargetConfig)
		Expect(condition.Message).To(Equal("targets without incoming nudges: z"))
		Expect(condition.LastTransitionTime).To(Equal(initial.LastTransitionTime))
		current.Spec.Nudges = append(current.Spec.Nudges, v1beta2.NudgeRelationship{To: v1beta2.ComponentVersion{Component: "z"}})
		Expect(c.Update(ctx, current)).To(Succeed())
		Expect(SyncOrphanedTargetConfigCondition(ctx, c, current)).To(Succeed())
		Expect(c.Get(ctx, key, current)).To(Succeed())
		Expect(meta.FindStatusCondition(current.Status.Conditions, v1beta2.NudgeConfigConditionOrphanedTargetConfig)).To(BeNil())
	})
})
