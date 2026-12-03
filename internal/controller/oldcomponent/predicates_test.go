package component

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	applicationapiv1alpha1 "github.com/konflux-ci/application-api/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
)

var _ = Describe("Predicates", func() {
	var comp *applicationapiv1alpha1.Component

	BeforeEach(func() {
		comp = &applicationapiv1alpha1.Component{
			ObjectMeta: metav1.ObjectMeta{Name: "predicate-component", Namespace: "default"},
		}
	})

	Context("ComponentCreatedPredicate", func() {
		instance := ComponentCreatedPredicate()

		It("returns true only for create events", func() {
			Expect(instance.Create(event.CreateEvent{Object: comp})).To(BeTrue())
		})

		It("returns false for delete events", func() {
			Expect(instance.Delete(event.DeleteEvent{Object: comp})).To(BeFalse())
		})

		It("returns false for generic events", func() {
			Expect(instance.Generic(event.GenericEvent{Object: comp})).To(BeFalse())
		})

		It("returns false for update events", func() {
			Expect(instance.Update(event.UpdateEvent{ObjectOld: comp, ObjectNew: comp})).To(BeFalse())
		})
	})

	Context("ComponentDeletedPredicate", func() {
		instance := ComponentDeletedPredicate()

		It("returns false for create events", func() {
			Expect(instance.Create(event.CreateEvent{Object: comp})).To(BeFalse())
		})

		It("returns false for delete events", func() {
			Expect(instance.Delete(event.DeleteEvent{Object: comp})).To(BeFalse())
		})

		It("returns false for generic events", func() {
			Expect(instance.Generic(event.GenericEvent{Object: comp})).To(BeFalse())
		})

		It("returns true for an update that marks the Component for deletion", func() {
			now := metav1.Now()
			newComp := comp.DeepCopy()
			newComp.SetDeletionTimestamp(&now)
			Expect(instance.Update(event.UpdateEvent{ObjectOld: comp, ObjectNew: newComp})).To(BeTrue())
		})

		It("returns false for an update that does not mark the Component for deletion", func() {
			Expect(instance.Update(event.UpdateEvent{ObjectOld: comp, ObjectNew: comp.DeepCopy()})).To(BeFalse())
		})

		It("returns false when the updated objects are not Components", func() {
			old := &applicationapiv1alpha1.Application{ObjectMeta: metav1.ObjectMeta{Name: "app"}}
			Expect(instance.Update(event.UpdateEvent{ObjectOld: client.Object(old), ObjectNew: client.Object(old)})).To(BeFalse())
		})
	})
})
