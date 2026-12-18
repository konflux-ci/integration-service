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

package helpers_test

import (
	applicationapiv1alpha1 "github.com/konflux-ci/application-api/api/v1alpha1"
	"github.com/konflux-ci/integration-service/api/konflux/v1beta2"
	"github.com/konflux-ci/integration-service/helpers"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func newComponent(name string) applicationapiv1alpha1.Component {
	return applicationapiv1alpha1.Component{
		ObjectMeta: metav1.ObjectMeta{Name: name},
	}
}

var _ = Describe("Helpers for nudges", func() {

	Context("FindMissingNudgeConfigReferences", func() {
		const namespace = "test-namespace"

		It("returns false and an empty message when all nudge references exist", func() {
			components := []applicationapiv1alpha1.Component{
				newComponent("comp-a"),
				newComponent("comp-b"),
			}
			nudges := []v1beta2.NudgeRelationship{
				{From: v1beta2.ComponentVersion{Component: "comp-a"}, To: v1beta2.ComponentVersion{Component: "comp-b"}},
			}

			missing := helpers.FindMissingNudgeConfigReferences(components, nudges)
			Expect(missing.Found()).To(BeFalse())
			Expect(missing.Message(namespace)).To(BeEmpty())
		})

		It("returns false and an empty message when nudges is empty", func() {
			components := []applicationapiv1alpha1.Component{
				newComponent("comp-a"),
			}

			missing := helpers.FindMissingNudgeConfigReferences(components, nil)
			Expect(missing.Found()).To(BeFalse())
			Expect(missing.Message(namespace)).To(BeEmpty())
		})

		It("returns false and an empty message when both components and nudges are empty", func() {
			missing := helpers.FindMissingNudgeConfigReferences(nil, nil)
			Expect(missing.Found()).To(BeFalse())
			Expect(missing.Message(namespace)).To(BeEmpty())
		})

		It("reports missing 'from' component(s)", func() {
			components := []applicationapiv1alpha1.Component{
				newComponent("comp-b"),
			}
			nudges := []v1beta2.NudgeRelationship{
				{From: v1beta2.ComponentVersion{Component: "comp-a"}, To: v1beta2.ComponentVersion{Component: "comp-b"}},
			}

			missing := helpers.FindMissingNudgeConfigReferences(components, nudges)
			Expect(missing.Found()).To(BeTrue())
			Expect(missing.From).To(Equal([]string{"comp-a"}))
			Expect(missing.To).To(BeEmpty())
			msg := missing.Message(namespace)
			Expect(msg).To(ContainSubstring(`NudgeConfig references non-existent Component(s) in namespace "test-namespace"`))
			Expect(msg).To(ContainSubstring("missing 'from' component(s): comp-a"))
			Expect(msg).NotTo(ContainSubstring("missing 'to'"))
		})

		It("reports missing 'to' component(s)", func() {
			components := []applicationapiv1alpha1.Component{
				newComponent("comp-a"),
			}
			nudges := []v1beta2.NudgeRelationship{
				{From: v1beta2.ComponentVersion{Component: "comp-a"}, To: v1beta2.ComponentVersion{Component: "comp-b"}},
			}

			missing := helpers.FindMissingNudgeConfigReferences(components, nudges)
			Expect(missing.Found()).To(BeTrue())
			Expect(missing.From).To(BeEmpty())
			Expect(missing.To).To(Equal([]string{"comp-b"}))
			msg := missing.Message(namespace)
			Expect(msg).To(ContainSubstring(`NudgeConfig references non-existent Component(s) in namespace "test-namespace"`))
			Expect(msg).To(ContainSubstring("missing 'to' component(s): comp-b"))
			Expect(msg).NotTo(ContainSubstring("missing 'from'"))
		})

		It("reports both missing 'from' and 'to' component(s)", func() {
			components := []applicationapiv1alpha1.Component{
				newComponent("comp-existing"),
			}
			nudges := []v1beta2.NudgeRelationship{
				{From: v1beta2.ComponentVersion{Component: "missing-from"}, To: v1beta2.ComponentVersion{Component: "missing-to"}},
			}

			missing := helpers.FindMissingNudgeConfigReferences(components, nudges)
			Expect(missing.Found()).To(BeTrue())
			Expect(missing.From).To(Equal([]string{"missing-from"}))
			Expect(missing.To).To(Equal([]string{"missing-to"}))
			msg := missing.Message(namespace)
			Expect(msg).To(ContainSubstring("missing 'from' component(s): missing-from"))
			Expect(msg).To(ContainSubstring("missing 'to' component(s): missing-to"))
		})

		It("deduplicates repeated missing 'from' and 'to' references", func() {
			components := []applicationapiv1alpha1.Component{}
			nudges := []v1beta2.NudgeRelationship{
				{From: v1beta2.ComponentVersion{Component: "ghost-a"}, To: v1beta2.ComponentVersion{Component: "ghost-b"}},
				{From: v1beta2.ComponentVersion{Component: "ghost-a"}, To: v1beta2.ComponentVersion{Component: "ghost-c"}},
				{From: v1beta2.ComponentVersion{Component: "ghost-d"}, To: v1beta2.ComponentVersion{Component: "ghost-b"}},
			}

			missing := helpers.FindMissingNudgeConfigReferences(components, nudges)
			Expect(missing.Found()).To(BeTrue())
			Expect(missing.From).To(Equal([]string{"ghost-a", "ghost-d"}))
			Expect(missing.To).To(Equal([]string{"ghost-b", "ghost-c"}))
			msg := missing.Message(namespace)
			Expect(msg).To(ContainSubstring("missing 'from' component(s): ghost-a, ghost-d"))
			Expect(msg).To(ContainSubstring("missing 'to' component(s): ghost-b, ghost-c"))
		})

		It("reports all missing references when components list is empty", func() {
			nudges := []v1beta2.NudgeRelationship{
				{From: v1beta2.ComponentVersion{Component: "comp-a"}, To: v1beta2.ComponentVersion{Component: "comp-b"}},
			}

			missing := helpers.FindMissingNudgeConfigReferences(nil, nudges)
			Expect(missing.Found()).To(BeTrue())
			msg := missing.Message(namespace)
			Expect(msg).To(Equal(
				`NudgeConfig references non-existent Component(s) in namespace "test-namespace"; missing 'from' component(s): comp-a; missing 'to' component(s): comp-b`,
			))
		})

		It("reports version-scoped references as component/version", func() {
			components := []applicationapiv1alpha1.Component{
				newComponent("comp-a"),
			}
			nudges := []v1beta2.NudgeRelationship{
				{From: v1beta2.ComponentVersion{Component: "comp-a"}, To: v1beta2.ComponentVersion{Component: "comp-b", Version: "1.2"}},
				{From: v1beta2.ComponentVersion{Component: "comp-c", Version: "main"}, To: v1beta2.ComponentVersion{Component: "comp-b", Version: "1.2"}},
			}

			missing := helpers.FindMissingNudgeConfigReferences(components, nudges)
			Expect(missing.Found()).To(BeTrue())
			Expect(missing.From).To(Equal([]string{"comp-c/main"}))
			Expect(missing.To).To(Equal([]string{"comp-b/1.2"}))
			Expect(missing.Message(namespace)).To(ContainSubstring("missing 'to' component(s): comp-b/1.2"))
		})
	})

	Context("ApplyBatchDefaultsSupportedStatusCondition", func() {
		It("adds a NotImplemented condition when batchDefaults is set", func() {
			conditions := []metav1.Condition{}
			changed := helpers.ApplyBatchDefaultsSupportedStatusCondition(&conditions, &v1beta2.BatchDefaults{})
			Expect(changed).To(BeTrue())
			cond := meta.FindStatusCondition(conditions, helpers.BatchDefaultsSupportedStatusCondition)
			Expect(cond).NotTo(BeNil())
			Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			Expect(cond.Reason).To(Equal(helpers.BatchDefaultsNotImplementedReason))
		})

		It("removes the condition when batchDefaults is cleared", func() {
			conditions := []metav1.Condition{}
			Expect(helpers.ApplyBatchDefaultsSupportedStatusCondition(&conditions, &v1beta2.BatchDefaults{})).To(BeTrue())
			Expect(helpers.ApplyBatchDefaultsSupportedStatusCondition(&conditions, nil)).To(BeTrue())
			Expect(meta.FindStatusCondition(conditions, helpers.BatchDefaultsSupportedStatusCondition)).To(BeNil())
		})

		It("returns false when the desired condition is already present", func() {
			conditions := []metav1.Condition{}
			Expect(helpers.ApplyBatchDefaultsSupportedStatusCondition(&conditions, &v1beta2.BatchDefaults{})).To(BeTrue())
			Expect(helpers.ApplyBatchDefaultsSupportedStatusCondition(&conditions, &v1beta2.BatchDefaults{})).To(BeFalse())
		})
	})
})
