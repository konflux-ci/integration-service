/*
Copyright 2023 Red Hat Inc.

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

package gitops_test

import (
	"github.com/konflux-ci/integration-service/gitops"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	konfluxapiv1alpha1 "github.com/konflux-ci/application-api/api/konflux/v1alpha1"
	applicationapiv1alpha1 "github.com/konflux-ci/application-api/api/v1alpha1"
	"github.com/konflux-ci/integration-service/pkg/keys"
	"github.com/konflux-ci/operator-toolkit/metadata"

	"sigs.k8s.io/controller-runtime/pkg/event"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

var _ = Describe("Predicates", Ordered, func() {

	const (
		namespace             = "default"
		applicationName       = "test-application"
		componentName         = "test-component"
		snapshotOldName       = "test-snapshot-old"
		snapshotNewName       = "test-snapshot-new"
		snapshotAnnotationOld = "snapshot-annotation-old"
		snapshotAnnotationNew = "snapshot-annotation-new"
	)

	var (
		hasSnapshotUnknownStatus *applicationapiv1alpha1.Snapshot
		hasSnapshotTrueStatus    *applicationapiv1alpha1.Snapshot
		hasSnapshotAnnotationOld *applicationapiv1alpha1.Snapshot
		hasSnapshotAnnotationNew *applicationapiv1alpha1.Snapshot
		sampleImage              string
	)

	BeforeAll(func() {
		sampleImage = "quay.io/redhat-appstudio/sample-image:latest"

		hasSnapshotUnknownStatus = &applicationapiv1alpha1.Snapshot{
			ObjectMeta: metav1.ObjectMeta{
				Name:      snapshotOldName,
				Namespace: namespace,
				Labels: map[string]string{
					gitops.SnapshotTypeLabel:      gitops.SnapshotComponentType,
					gitops.SnapshotComponentLabel: componentName,
				},
			},
			Spec: applicationapiv1alpha1.SnapshotSpec{
				Application: applicationName,
				Components: []applicationapiv1alpha1.SnapshotComponent{
					{
						Name:           componentName,
						ContainerImage: sampleImage,
					},
				},
			},
		}
		hasSnapshotTrueStatus = &applicationapiv1alpha1.Snapshot{
			ObjectMeta: metav1.ObjectMeta{
				Name:      snapshotNewName,
				Namespace: namespace,
				Labels: map[string]string{
					gitops.SnapshotTypeLabel:      gitops.SnapshotComponentType,
					gitops.SnapshotComponentLabel: componentName,
				},
			},
			Spec: applicationapiv1alpha1.SnapshotSpec{
				Application: applicationName,
				Components: []applicationapiv1alpha1.SnapshotComponent{
					{
						Name:           componentName,
						ContainerImage: sampleImage,
					},
				},
			},
		}

		hasSnapshotAnnotationOld = &applicationapiv1alpha1.Snapshot{
			ObjectMeta: metav1.ObjectMeta{
				Name:      snapshotAnnotationOld,
				Namespace: namespace,
				Labels: map[string]string{
					gitops.SnapshotTypeLabel:      gitops.SnapshotComponentType,
					gitops.SnapshotComponentLabel: componentName,
				},
				Annotations: map[string]string{
					gitops.SnapshotTestsStatusAnnotation: "[{\"scenario\":\"scenario-1\",\"status\":\"EnvironmentProvisionError\",\"startTime\":\"2023-07-26T16:57:49+02:00\",\"sompletionTime\":\"2023-07-26T17:57:49+02:00\",\"details\":\"Failed to find deploymentTargetClass with right provisioner for copy of existingEnvironment\"}]",
					gitops.PRGroupCreationAnnotation:     "old",
				},
			},
			Spec: applicationapiv1alpha1.SnapshotSpec{
				Application: applicationName,
				Components: []applicationapiv1alpha1.SnapshotComponent{
					{
						Name:           componentName,
						ContainerImage: sampleImage,
					},
				},
			},
		}

		hasSnapshotAnnotationNew = &applicationapiv1alpha1.Snapshot{
			ObjectMeta: metav1.ObjectMeta{
				Name:      snapshotAnnotationNew,
				Namespace: namespace,
				Labels: map[string]string{
					gitops.SnapshotTypeLabel:                       gitops.SnapshotComponentType,
					gitops.SnapshotComponentLabel:                  componentName,
					"pac.test.appstudio.openshift.io/event-type":   "pull_request",
					"pac.test.appstudio.openshift.io/pull-request": "1",
				},
				Annotations: map[string]string{
					gitops.SnapshotTestsStatusAnnotation: "[{\"scenario\":\"scenario-1\",\"status\":\"TestPassed\",\"startTime\":\"2023-07-26T16:57:49+02:00\",\"completionTime\":\"2023-07-26T17:57:49+02:00\",\"details\": \"test pass\"}]",
					gitops.PRGroupCreationAnnotation:     "new",
				},
			},
			Spec: applicationapiv1alpha1.SnapshotSpec{
				Application: applicationName,
				Components: []applicationapiv1alpha1.SnapshotComponent{
					{
						Name:           componentName,
						ContainerImage: sampleImage,
					},
				},
			},
		}

		// Set the snapshot statuses after they are created
		hasSnapshotUnknownStatus.Status.Conditions = []metav1.Condition{
			{
				Type:   gitops.AppStudioTestSucceededCondition,
				Status: metav1.ConditionUnknown,
			},
		}
		hasSnapshotTrueStatus.Status.Conditions = []metav1.Condition{
			{
				Type:   gitops.AppStudioTestSucceededCondition,
				Status: metav1.ConditionTrue,
			},
		}
	})

	Context("when testing IntegrationSnapshotChangePredicate predicate", func() {
		instance := gitops.IntegrationSnapshotChangePredicate()

		It("returns true when the old Snapshot has unknown status and the new one has true status", func() {
			contextEvent := event.UpdateEvent{
				ObjectOld: hasSnapshotUnknownStatus,
				ObjectNew: hasSnapshotTrueStatus,
			}
			Expect(instance.Update(contextEvent)).To(BeTrue())
		})
		It("returns false when the old Snapshot has true status and the new one has true status", func() {
			contextEvent := event.UpdateEvent{
				ObjectOld: hasSnapshotTrueStatus,
				ObjectNew: hasSnapshotTrueStatus,
			}
			Expect(instance.Update(contextEvent)).To(BeFalse())
		})
		It("returns false when the Snapshot is deleted", func() {
			contextEvent := event.DeleteEvent{
				Object: hasSnapshotUnknownStatus,
			}
			Expect(instance.Delete(contextEvent)).To(BeFalse())
		})
	})

	Context("when testing SnapshotTestAnnotationChangePredicate predicate", func() {
		instance := gitops.SnapshotTestAnnotationChangePredicate()

		It("returns false when a Snapshot has a create event and doesn't have the status annotation", func() {
			contextEvent := event.CreateEvent{
				Object: hasSnapshotUnknownStatus,
			}
			Expect(instance.Create(contextEvent)).To(BeFalse())
		})

		It("returns true when an unfinished Snapshot has a create event and has a valid status annotation", func() {
			contextEvent := event.CreateEvent{
				Object: hasSnapshotAnnotationNew,
			}
			Expect(instance.Create(contextEvent)).To(BeTrue())
		})

		It("returns true when an unfinished Snapshot has a new-style status annotation", func() {
			snapshot := &applicationapiv1alpha1.Snapshot{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						keys.Test("status").New: "{}",
					},
				},
				Status: applicationapiv1alpha1.SnapshotStatus{
					Conditions: []metav1.Condition{{
						Type:   gitops.AppStudioTestSucceededCondition,
						Status: metav1.ConditionUnknown,
					}},
				},
			}
			Expect(instance.Create(event.CreateEvent{Object: snapshot})).To(BeTrue())
		})

		It("returns false when a finished Snapshot has a create event and has a valid status annotation", func() {
			hasSnapshotAnnotationNew.Status.Conditions = []metav1.Condition{
				{
					Type:   gitops.AppStudioTestSucceededCondition,
					Status: metav1.ConditionTrue,
				},
			}
			contextEvent := event.CreateEvent{
				Object: hasSnapshotAnnotationNew,
			}
			Expect(instance.Create(contextEvent)).To(BeFalse())
		})

		It("returns true when the test status annotation of Snapshot changed ", func() {
			contextEvent := event.UpdateEvent{
				ObjectOld: hasSnapshotAnnotationOld,
				ObjectNew: hasSnapshotAnnotationNew,
			}
			Expect(instance.Update(contextEvent)).To(BeTrue())
		})

		It("returns false when the test status annotation of Snapshot is not changed ", func() {
			contextEvent := event.UpdateEvent{
				ObjectOld: hasSnapshotAnnotationOld,
				ObjectNew: hasSnapshotAnnotationOld,
			}
			Expect(instance.Update(contextEvent)).To(BeFalse())
		})

		It("returns true when the test status annotation of old Snapshot doesn't exist but exists in new snapshot ", func() {
			contextEvent := event.UpdateEvent{
				ObjectOld: hasSnapshotTrueStatus,
				ObjectNew: hasSnapshotAnnotationNew,
			}
			Expect(instance.Update(contextEvent)).To(BeTrue())
		})

		It("returns false when the test status annotation doesn't exist in old and new Snapshot", func() {
			contextEvent := event.UpdateEvent{
				ObjectOld: hasSnapshotTrueStatus,
				ObjectNew: hasSnapshotTrueStatus,
			}
			Expect(instance.Update(contextEvent)).To(BeFalse())
		})

		It("returns false when the pr group annotation doesn't exist in old and new Snapshot", func() {
			contextEvent := event.UpdateEvent{
				ObjectOld: hasSnapshotTrueStatus,
				ObjectNew: hasSnapshotTrueStatus,
			}
			Expect(instance.Update(contextEvent)).To(BeFalse())
		})

		It("returns true when the pr group annotation of old Snapshot doesn't exist but exists in new snapshot ", func() {
			Expect(metadata.DeleteAnnotation(hasSnapshotAnnotationNew, gitops.SnapshotTestsStatusAnnotation)).Should(Succeed())
			contextEvent := event.UpdateEvent{
				ObjectOld: hasSnapshotTrueStatus,
				ObjectNew: hasSnapshotAnnotationNew,
			}
			Expect(instance.Update(contextEvent)).To(BeTrue())
		})

		It("returns true when the test status annotation of Snapshot changed ", func() {
			Expect(metadata.DeleteAnnotation(hasSnapshotAnnotationOld, gitops.SnapshotTestsStatusAnnotation)).Should(Succeed())
			Expect(metadata.DeleteAnnotation(hasSnapshotAnnotationNew, gitops.SnapshotTestsStatusAnnotation)).Should(Succeed())
			contextEvent := event.UpdateEvent{
				ObjectOld: hasSnapshotAnnotationOld,
				ObjectNew: hasSnapshotAnnotationNew,
			}
			Expect(instance.Update(contextEvent)).To(BeTrue())
		})

		It("returns false when the Snapshot is deleted", func() {
			contextEvent := event.DeleteEvent{
				Object: hasSnapshotUnknownStatus,
			}
			Expect(instance.Delete(contextEvent)).To(BeFalse())
		})
	})

	Context("testing SnapshotIntegrationTestRerunTriggerPredicate predicate", func() {

		var (
			hasSnapshot             *applicationapiv1alpha1.Snapshot
			hasSnapshotLabelAdded   *applicationapiv1alpha1.Snapshot
			hasSnapshotLabelUpdated *applicationapiv1alpha1.Snapshot
		)

		BeforeAll(func() {
			hasSnapshot = &applicationapiv1alpha1.Snapshot{
				ObjectMeta: metav1.ObjectMeta{
					Name:      snapshotAnnotationOld,
					Namespace: namespace,
					Labels: map[string]string{
						gitops.SnapshotTypeLabel:      gitops.SnapshotComponentType,
						gitops.SnapshotComponentLabel: componentName,
					},
				},
				Spec: applicationapiv1alpha1.SnapshotSpec{
					Application: applicationName,
					Components: []applicationapiv1alpha1.SnapshotComponent{
						{
							Name:           componentName,
							ContainerImage: sampleImage,
						},
					},
				},
			}

			hasSnapshotLabelAdded = hasSnapshot.DeepCopy()
			hasSnapshotLabelAdded.Labels[gitops.SnapshotIntegrationTestRun] = "example-test-rerun"

			hasSnapshotLabelUpdated = hasSnapshotLabelAdded.DeepCopy()
			hasSnapshotLabelUpdated.Labels[gitops.SnapshotIntegrationTestRun] = "example-test-rerun-updated"
		})
		instance := gitops.SnapshotIntegrationTestRerunTriggerPredicate()

		It("returns true when re-run label is added to snapshot", func() {
			contextEvent := event.UpdateEvent{
				ObjectOld: hasSnapshot,
				ObjectNew: hasSnapshotLabelAdded,
			}
			Expect(instance.Update(contextEvent)).To(BeTrue())
		})

		It("returns true when re-run label is updated", func() {
			contextEvent := event.UpdateEvent{
				ObjectOld: hasSnapshotLabelAdded,
				ObjectNew: hasSnapshotLabelUpdated,
			}
			Expect(instance.Update(contextEvent)).To(BeTrue())
		})

		It("returns false when re-run label is the same", func() {
			contextEvent := event.UpdateEvent{
				ObjectOld: hasSnapshotLabelAdded,
				ObjectNew: hasSnapshotLabelAdded,
			}
			Expect(instance.Update(contextEvent)).To(BeFalse())
		})

		It("returns false when re-run label is not present", func() {
			contextEvent := event.UpdateEvent{
				ObjectOld: hasSnapshot,
				ObjectNew: hasSnapshot,
			}
			Expect(instance.Update(contextEvent)).To(BeFalse())
		})

	})

	// The controllers also watch konflux-ci.dev Snapshots, which deliver *konfluxapiv1alpha1.Snapshot
	// objects to the predicates. Verify the predicates handle the new apiGroup type so update events
	// for konflux Snapshots are not silently dropped.
	// TODO: remove when we remove support for the old apiGroup
	Context("when the predicates receive konflux-ci.dev Snapshot objects", func() {
		newKonfluxSnapshot := func(name string) *konfluxapiv1alpha1.Snapshot {
			return &konfluxapiv1alpha1.Snapshot{
				ObjectMeta: metav1.ObjectMeta{
					Name:      name,
					Namespace: namespace,
					Labels: map[string]string{
						gitops.SnapshotTypeLabel:      gitops.SnapshotComponentType,
						gitops.SnapshotComponentLabel: componentName,
					},
				},
				Spec: konfluxapiv1alpha1.SnapshotSpec{
					Application: applicationName,
				},
			}
		}

		It("IntegrationSnapshotChangePredicate returns true when konflux Snapshot testing changes to finished", func() {
			oldSnapshot := newKonfluxSnapshot(snapshotOldName)
			oldSnapshot.Status.Conditions = []metav1.Condition{{
				Type:   gitops.AppStudioTestSucceededCondition,
				Status: metav1.ConditionUnknown,
			}}
			newSnapshot := newKonfluxSnapshot(snapshotNewName)
			newSnapshot.Status.Conditions = []metav1.Condition{{
				Type:   gitops.AppStudioTestSucceededCondition,
				Status: metav1.ConditionTrue,
			}}
			contextEvent := event.UpdateEvent{ObjectOld: oldSnapshot, ObjectNew: newSnapshot}
			Expect(gitops.IntegrationSnapshotChangePredicate().Update(contextEvent)).To(BeTrue())
		})

		It("SnapshotTestAnnotationChangePredicate returns true when konflux Snapshot test annotation changes", func() {
			oldSnapshot := newKonfluxSnapshot(snapshotAnnotationOld)
			newSnapshot := newKonfluxSnapshot(snapshotAnnotationNew)
			newSnapshot.Annotations = map[string]string{
				gitops.SnapshotTestsStatusAnnotation: "[{\"scenario\":\"scenario-1\",\"status\":\"TestPassed\"}]",
			}
			contextEvent := event.UpdateEvent{ObjectOld: oldSnapshot, ObjectNew: newSnapshot}
			Expect(gitops.SnapshotTestAnnotationChangePredicate().Update(contextEvent)).To(BeTrue())
		})

		It("SnapshotIntegrationTestRerunTriggerPredicate returns true when konflux Snapshot rerun label is added", func() {
			oldSnapshot := newKonfluxSnapshot(snapshotOldName)
			newSnapshot := newKonfluxSnapshot(snapshotOldName)
			newSnapshot.Labels[gitops.SnapshotIntegrationTestRun] = "example-test-rerun"
			contextEvent := event.UpdateEvent{ObjectOld: oldSnapshot, ObjectNew: newSnapshot}
			Expect(gitops.SnapshotIntegrationTestRerunTriggerPredicate().Update(contextEvent)).To(BeTrue())
		})
	})
})
