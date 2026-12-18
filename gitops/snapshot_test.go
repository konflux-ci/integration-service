/*
Copyright 2022 Red Hat Inc.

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
	konfluxv1beta2 "github.com/konflux-ci/integration-service/api/konflux/v1beta2"
	"github.com/konflux-ci/integration-service/api/v1beta2"
	"github.com/konflux-ci/integration-service/helpers"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	. "github.com/onsi/gomega/gstruct"
	"knative.dev/pkg/apis"
	v1 "knative.dev/pkg/apis/duck/v1"

	"encoding/json"
	"strconv"
	"time"

	konfluxapiv1alpha1 "github.com/konflux-ci/application-api/api/konflux/v1alpha1"
	applicationapiv1alpha1 "github.com/konflux-ci/application-api/api/v1alpha1"
	"github.com/konflux-ci/integration-service/gitops"
	"github.com/konflux-ci/integration-service/pkg/keys"
	"github.com/konflux-ci/operator-toolkit/metadata"
	pacv1alpha1 "github.com/openshift-pipelines/pipelines-as-code/pkg/apis/pipelinesascode/v1alpha1"
	tektonv1 "github.com/tektoncd/pipeline/pkg/apis/pipeline/v1"

	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

var _ = Describe("Gitops functions for managing Snapshots", Ordered, func() {

	var (
		hasApp                 *applicationapiv1alpha1.Application
		hasComp                *applicationapiv1alpha1.Component
		badComp                *applicationapiv1alpha1.Component
		hasSnapshot            *applicationapiv1alpha1.Snapshot
		hasComSnapshot1        *applicationapiv1alpha1.Snapshot
		hasComSnapshot2        *applicationapiv1alpha1.Snapshot
		hasComSnapshot3        *applicationapiv1alpha1.Snapshot
		hasComSnapshot4        *applicationapiv1alpha1.Snapshot
		pacRepository          *pacv1alpha1.Repository
		sampleImage            string
		logger                 helpers.IntegrationLogger
		integrationPipelinerun *tektonv1.PipelineRun
	)

	const (
		SampleRepoLink      = "https://github.com/devfile-samples/devfile-sample-java-springboot-basic"
		namespace           = "default"
		applicationName     = "application-sample"
		componentName       = "component-sample"
		snapshotName        = "snapshot-sample"
		hasComSnapshot1Name = "hascomsnapshot1-sample"
		hasComSnapshot2Name = "hascomsnapshot2-sample"
		hasComSnapshot3Name = "hascomsnapshot3-sample"
		hasComSnapshot4Name = "hascomsnapshot4-sample"

		SampleCommit       = "a2ba645d50e471d5f084b"
		plrstarttime int64 = 1775992257000 // milliseconds (was 1775992257 seconds)
	)
	BeforeAll(func() {
		hasApp = &applicationapiv1alpha1.Application{
			ObjectMeta: metav1.ObjectMeta{
				Name:      applicationName,
				Namespace: namespace,
			},
			Spec: applicationapiv1alpha1.ApplicationSpec{
				DisplayName: "application-sample",
				Description: "This is an example application",
			},
		}
		Expect(k8sClient.Create(ctx, hasApp)).Should(Succeed())
		hasComp = &applicationapiv1alpha1.Component{
			ObjectMeta: metav1.ObjectMeta{
				Name:      componentName,
				Namespace: namespace,
			},
			Spec: applicationapiv1alpha1.ComponentSpec{
				ComponentName:  componentName,
				Application:    applicationName,
				ContainerImage: "",
				Source: applicationapiv1alpha1.ComponentSource{
					ComponentSourceUnion: applicationapiv1alpha1.ComponentSourceUnion{
						GitSource: &applicationapiv1alpha1.GitSource{
							URL:      SampleRepoLink,
							Revision: SampleCommit,
						},
					},
				},
			},
		}
		Expect(k8sClient.Create(ctx, hasComp)).Should(Succeed())

		badComp = &applicationapiv1alpha1.Component{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "bad-component",
				Namespace: namespace,
			},
			Spec: applicationapiv1alpha1.ComponentSpec{
				ComponentName:  "bad-component",
				Application:    applicationName,
				ContainerImage: sampleImage,
			},
		}
		Expect(k8sClient.Create(ctx, badComp)).Should(Succeed())

		integrationPipelinerun = &tektonv1.PipelineRun{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "integration-pipeline-run",
				Namespace:   namespace,
				Annotations: make(map[string]string),
			},
		}
		Expect(k8sClient.Create(ctx, integrationPipelinerun)).Should(Succeed())

		integrationPipelinerun.Status = tektonv1.PipelineRunStatus{
			PipelineRunStatusFields: tektonv1.PipelineRunStatusFields{
				Results: []tektonv1.PipelineRunResult{},
			},
			Status: v1.Status{
				Conditions: v1.Conditions{
					apis.Condition{
						Reason: "succeeded",
						Status: "True",
						Type:   apis.ConditionSucceeded,
					},
				},
			},
		}
		Expect(k8sClient.Status().Update(ctx, integrationPipelinerun)).Should(Succeed())

	})

	BeforeEach(func() {
		sampleImage = "quay.io/redhat-appstudio/sample-image:latest"

		hasSnapshot = &applicationapiv1alpha1.Snapshot{
			ObjectMeta: metav1.ObjectMeta{
				Name:      snapshotName,
				Namespace: namespace,
				Labels: map[string]string{
					gitops.SnapshotTypeLabel:               gitops.SnapshotComponentType,
					gitops.SnapshotComponentLabel:          componentName,
					gitops.BuildPipelineRunFinishTimeLabel: "1675992257",
					gitops.PipelineAsCodeEventTypeLabel:    gitops.PipelineAsCodePushType,
				},
				Annotations: map[string]string{
					"test.appstudio.openshift.io/pr-last-update": "2023-08-26T17:57:50+02:00",
				},
			},
			Spec: applicationapiv1alpha1.SnapshotSpec{
				Application: hasApp.Name,
				Components: []applicationapiv1alpha1.SnapshotComponent{
					{
						Name:           componentName,
						ContainerImage: sampleImage,
					},
				},
			},
		}
		Expect(k8sClient.Create(ctx, hasSnapshot)).Should(Succeed())

		Eventually(func() error {
			err := k8sClient.Get(ctx, types.NamespacedName{
				Name:      hasSnapshot.Name,
				Namespace: namespace,
			}, hasSnapshot)
			return err
		}, time.Second*10).ShouldNot(HaveOccurred())

		hasComSnapshot1 = &applicationapiv1alpha1.Snapshot{
			ObjectMeta: metav1.ObjectMeta{
				Name:      hasComSnapshot1Name,
				Namespace: namespace,
				Labels: map[string]string{
					gitops.SnapshotTypeLabel:                   gitops.SnapshotComponentType,
					gitops.SnapshotComponentLabel:              hasComSnapshot1Name,
					gitops.PipelineAsCodeEventTypeLabel:        gitops.PipelineAsCodePullRequestType,
					gitops.PipelineAsCodePullRequestAnnotation: "1",
				},
				Annotations: map[string]string{
					"test.appstudio.openshift.io/pr-last-update": "2023-08-26T17:57:50+02:00",
					gitops.BuildPipelineRunStartTime:             strconv.FormatInt(plrstarttime, 10),
				},
				// this CreationTimestamp don't take effect when snapshot is created
				// CreationTimestamp: metav1.NewTime(time.Now().Add(time.Hour * 2)),
			},
			Spec: applicationapiv1alpha1.SnapshotSpec{
				Application: hasApp.Name,
				Components: []applicationapiv1alpha1.SnapshotComponent{
					{
						Name:           "component1",
						ContainerImage: "test-image",
					},
					{
						Name:           componentName,
						ContainerImage: sampleImage,
					},
				},
			},
		}
		Expect(k8sClient.Create(ctx, hasComSnapshot1)).Should(Succeed())

		Eventually(func() error {
			err := k8sClient.Get(ctx, types.NamespacedName{
				Name:      hasComSnapshot1.Name,
				Namespace: namespace,
			}, hasComSnapshot1)
			return err
		}, time.Second*10).ShouldNot(HaveOccurred())

		hasComSnapshot2 = &applicationapiv1alpha1.Snapshot{
			ObjectMeta: metav1.ObjectMeta{
				Name:      hasComSnapshot2Name,
				Namespace: namespace,
				Labels: map[string]string{
					gitops.SnapshotTypeLabel:                   gitops.SnapshotComponentType,
					gitops.SnapshotComponentLabel:              hasComSnapshot2Name,
					gitops.PipelineAsCodeEventTypeLabel:        gitops.PipelineAsCodePullRequestType,
					gitops.PipelineAsCodePullRequestAnnotation: "1",
				},
				Annotations: map[string]string{
					"test.appstudio.openshift.io/pr-last-update": "2023-08-26T17:57:50+02:00",
					gitops.BuildPipelineRunStartTime:             strconv.FormatInt(plrstarttime+100000, 10), // +100 seconds = +100000 milliseconds
				},
				// this CreationTimestamp don't take effect when snapshot is created
				// CreationTimestamp: metav1.NewTime(time.Now().Add(time.Hour * 1)),
			},
			Spec: applicationapiv1alpha1.SnapshotSpec{
				Application: hasApp.Name,
				Components: []applicationapiv1alpha1.SnapshotComponent{
					{
						Name:           "component1",
						ContainerImage: "test-image",
					},
					{
						Name:           componentName,
						ContainerImage: sampleImage,
					},
				},
			},
		}
		Expect(k8sClient.Create(ctx, hasComSnapshot2)).Should(Succeed())

		Eventually(func() error {
			err := k8sClient.Get(ctx, types.NamespacedName{
				Name:      hasComSnapshot2.Name,
				Namespace: namespace,
			}, hasComSnapshot2)
			return err
		}, time.Second*10).ShouldNot(HaveOccurred())

		hasComSnapshot3 = &applicationapiv1alpha1.Snapshot{
			ObjectMeta: metav1.ObjectMeta{
				Name:      hasComSnapshot3Name,
				Namespace: namespace,
				Labels: map[string]string{
					gitops.SnapshotTypeLabel:                   gitops.SnapshotComponentType,
					gitops.SnapshotComponentLabel:              hasComSnapshot3Name,
					gitops.PipelineAsCodeEventTypeLabel:        gitops.PipelineAsCodePullRequestType,
					gitops.PipelineAsCodePullRequestAnnotation: "1",
				},
				Annotations: map[string]string{
					"test.appstudio.openshift.io/pr-last-update": "2023-08-26T17:57:50+02:00",
					gitops.BuildPipelineRunStartTime:             strconv.FormatInt(plrstarttime+200000, 10), // +200 seconds = +200000 milliseconds
				},
				// this CreationTimestamp don't take effect when snapshot is created
				// CreationTimestamp: metav1.NewTime(time.Now()),
			},
			Spec: applicationapiv1alpha1.SnapshotSpec{
				Application: hasApp.Name,
				Components: []applicationapiv1alpha1.SnapshotComponent{
					{
						Name:           "component1",
						ContainerImage: "test-image",
					},
					{
						Name:           componentName,
						ContainerImage: sampleImage,
					},
				},
			},
		}
		Expect(k8sClient.Create(ctx, hasComSnapshot3)).Should(Succeed())

		Eventually(func() error {
			err := k8sClient.Get(ctx, types.NamespacedName{
				Name:      hasComSnapshot3.Name,
				Namespace: namespace,
			}, hasComSnapshot3)
			return err
		}, time.Second*10).ShouldNot(HaveOccurred())

		hasComSnapshot4 = &applicationapiv1alpha1.Snapshot{
			ObjectMeta: metav1.ObjectMeta{
				Name:      hasComSnapshot4Name,
				Namespace: namespace,
				Labels: map[string]string{
					gitops.SnapshotTypeLabel:                   gitops.SnapshotComponentType,
					gitops.SnapshotComponentLabel:              hasComSnapshot4Name,
					gitops.PipelineAsCodeEventTypeLabel:        gitops.PipelineAsCodePullRequestType,
					gitops.PipelineAsCodePullRequestAnnotation: "1",
				},
				Annotations: map[string]string{
					"test.appstudio.openshift.io/pr-last-update": "2023-08-26T17:57:50+02:00",
					gitops.BuildPipelineRunStartTime:             strconv.FormatInt(plrstarttime, 10),
				},
				// this CreationTimestamp don't take effect when snapshot is created
				// CreationTimestamp: metav1.NewTime(time.Now().Add(time.Hour * 2)),
			},
			Spec: applicationapiv1alpha1.SnapshotSpec{
				Application: hasApp.Name,
				Components: []applicationapiv1alpha1.SnapshotComponent{
					{
						Name:           "component-sample",
						ContainerImage: "test-image",
						Version:        "v1",
					},
					{
						Name:           "component-sample",
						ContainerImage: "test-image",
						Version:        "v2",
					},
				},
			},
		}
		Expect(k8sClient.Create(ctx, hasComSnapshot4)).Should(Succeed())

		Eventually(func() error {
			err := k8sClient.Get(ctx, types.NamespacedName{
				Name:      hasComSnapshot4.Name,
				Namespace: namespace,
			}, hasComSnapshot4)
			return err
		}, time.Second*10).ShouldNot(HaveOccurred())
	})

	AfterEach(func() {
		err := k8sClient.Delete(ctx, hasSnapshot)
		Expect(err == nil || errors.IsNotFound(err)).To(BeTrue())
		err = k8sClient.Delete(ctx, hasComSnapshot1)
		Expect(err == nil || errors.IsNotFound(err)).To(BeTrue())
		err = k8sClient.Delete(ctx, hasComSnapshot2)
		Expect(err == nil || errors.IsNotFound(err)).To(BeTrue())
		err = k8sClient.Delete(ctx, hasComSnapshot3)
		Expect(err == nil || errors.IsNotFound(err)).To(BeTrue())
		err = k8sClient.Delete(ctx, hasComSnapshot4)
		Expect(err == nil || errors.IsNotFound(err)).To(BeTrue())
	})

	AfterAll(func() {
		err := k8sClient.Delete(ctx, badComp)
		Expect(err == nil || errors.IsNotFound(err)).To(BeTrue())
		err = k8sClient.Delete(ctx, hasComp)
		Expect(err == nil || errors.IsNotFound(err)).To(BeTrue())
		err = k8sClient.Delete(ctx, hasApp)
		Expect(err == nil || errors.IsNotFound(err)).To(BeTrue())
		err = k8sClient.Delete(ctx, integrationPipelinerun)
		Expect(err == nil || errors.IsNotFound(err)).To(BeTrue())
	})

	It("ensures the a decision can be made to NOT promote when the snaphot has not been marked as passed/failed", func() {
		canBePromoted, reasons := gitops.CanSnapshotBePromoted(hasSnapshot)
		Expect(canBePromoted).To(BeFalse())
		Expect(reasons).To(HaveLen(1))
		Expect(reasons[0]).To(Equal("the Snapshot has not yet finished testing"))
	})

	It("ensures the Snapshots status can be marked as passed", func() {
		err := gitops.MarkSnapshotAsPassed(ctx, k8sClient, hasSnapshot, "Test message")
		Expect(err).ToNot(HaveOccurred())
		Expect(hasSnapshot.Status.Conditions).NotTo(BeNil())
		Expect(meta.IsStatusConditionTrue(hasSnapshot.Status.Conditions, gitops.AppStudioTestSucceededCondition)).To(BeTrue())
		Expect(gitops.IsSnapshotMarkedAsPassed(hasSnapshot)).To(BeTrue())
	})

	It("ensures the Snapshots LegacyTestSucceededCondition status can be marked as passed", func() {
		patch := client.MergeFrom(hasSnapshot.DeepCopy())
		condition := metav1.Condition{
			Type:    gitops.LegacyTestSucceededCondition,
			Status:  metav1.ConditionTrue,
			Reason:  gitops.AppStudioTestSucceededConditionSatisfied,
			Message: "Test message",
		}
		meta.SetStatusCondition(&hasSnapshot.Status.Conditions, condition)

		err := k8sClient.Status().Patch(ctx, hasSnapshot, patch)
		Expect(err).ToNot(HaveOccurred())
		Expect(hasSnapshot).NotTo(BeNil())
		Expect(hasSnapshot.Status.Conditions).NotTo(BeNil())
		Expect(meta.IsStatusConditionTrue(hasSnapshot.Status.Conditions, gitops.LegacyTestSucceededCondition)).To(BeTrue())
		Expect(gitops.IsSnapshotMarkedAsPassed(hasSnapshot)).To(BeTrue())
		Expect(gitops.IsSnapshotMarkedAsFailed(hasSnapshot)).To(BeFalse())
	})

	It("ensures the Snapshots LegacyIntegrationStatusCondition status can be marked as invalid", func() {
		patch := client.MergeFrom(hasSnapshot.DeepCopy())
		condition := metav1.Condition{
			Type:    gitops.LegacyIntegrationStatusCondition,
			Status:  metav1.ConditionFalse,
			Reason:  gitops.AppStudioIntegrationStatusInvalid,
			Message: "Test message",
		}
		meta.SetStatusCondition(&hasSnapshot.Status.Conditions, condition)

		err := k8sClient.Status().Patch(ctx, hasSnapshot, patch)
		Expect(err).ToNot(HaveOccurred())
		Expect(hasSnapshot).NotTo(BeNil())
		Expect(hasSnapshot.Status.Conditions).NotTo(BeNil())
		Expect(meta.IsStatusConditionTrue(hasSnapshot.Status.Conditions, gitops.LegacyIntegrationStatusCondition)).To(BeFalse())
		Expect(gitops.IsSnapshotMarkedAsInvalid(hasSnapshot)).To(BeTrue())
		Expect(gitops.IsSnapshotStatusConditionSet(hasSnapshot, gitops.AppStudioIntegrationStatusCondition, metav1.ConditionFalse, "Valid")).To(BeFalse())
	})

	It("ensures the Snapshots status can be marked as failed", func() {
		err := gitops.MarkSnapshotAsFailed(ctx, k8sClient, hasSnapshot, "Test message")
		Expect(err).ToNot(HaveOccurred())
		Expect(hasSnapshot.Status.Conditions).NotTo(BeNil())
		Expect(meta.IsStatusConditionTrue(hasSnapshot.Status.Conditions, gitops.AppStudioTestSucceededCondition)).To(BeFalse())
		Expect(gitops.IsSnapshotMarkedAsFailed(hasSnapshot)).To(BeTrue())
	})

	It("ensures the Snapshots status can be marked as error", func() {
		gitops.SetSnapshotIntegrationStatusAsError(hasSnapshot, "Test message")
		Expect(hasSnapshot.Status.Conditions).NotTo(BeNil())
		Expect(meta.IsStatusConditionTrue(hasSnapshot.Status.Conditions, gitops.AppStudioIntegrationStatusCondition)).To(BeFalse())
		Expect(gitops.IsSnapshotError(hasSnapshot)).To(BeTrue())
	})

	It("ensures the Snapshots status can be marked as finished", func() {
		err := gitops.MarkSnapshotIntegrationStatusAsFinished(ctx, k8sClient, hasSnapshot, "Test message")
		Expect(err).ToNot(HaveOccurred())
		Expect(hasSnapshot.Status.Conditions).NotTo(BeNil())
		Expect(gitops.IsSnapshotIntegrationStatusMarkedAsFinished(hasSnapshot)).To(BeTrue())
	})

	It("ensures the Snapshots status won't be marked as finished if it is canceled", func() {
		err := gitops.MarkSnapshotAsCanceled(ctx, k8sClient, hasSnapshot, "canceled")
		Expect(err).ToNot(HaveOccurred())
		Expect(hasSnapshot.Status.Conditions).NotTo(BeNil())
		if !gitops.IsSnapshotIntegrationStatusMarkedAsFinished(hasSnapshot) {
			err := gitops.MarkSnapshotIntegrationStatusAsFinished(ctx, k8sClient, hasSnapshot, "Test message")
			Expect(err).ToNot(HaveOccurred())
		}
		Expect(gitops.IsSnapshotMarkedAsCanceled(hasSnapshot)).To(BeTrue())
	})

	It("ensures finalizer can be removed from the finished pipelineruns", func() {
		err := gitops.CancelPipelineRuns(k8sClient, ctx, logger, []tektonv1.PipelineRun{*integrationPipelinerun})
		Expect(err).ToNot(HaveOccurred())
		Expect(integrationPipelinerun.Finalizers).To(BeEmpty())
	})

	It("cancels an unfinished new-style PipelineRun and removes its new-style finalizer", func() {
		pipelineRun := &tektonv1.PipelineRun{ObjectMeta: metav1.ObjectMeta{
			Name:      "unfinished-new-style-cancel",
			Namespace: namespace,
			Annotations: map[string]string{
				keys.Test("style-marker").New: "true",
			},
			Finalizers: []string{keys.Test("pipelinerun").New},
		}}
		Expect(k8sClient.Create(ctx, pipelineRun)).To(Succeed())

		Expect(gitops.CancelPipelineRuns(k8sClient, ctx, logger, []tektonv1.PipelineRun{*pipelineRun})).To(Succeed())
		stored := &tektonv1.PipelineRun{}
		Eventually(func() error {
			return k8sClient.Get(ctx, types.NamespacedName{Name: pipelineRun.Name, Namespace: pipelineRun.Namespace}, stored)
		}).Should(Succeed())
		Expect(string(stored.Spec.Status)).To(Equal(string(tektonv1.PipelineRunSpecStatusCancelledRunFinally)))
		Expect(stored.Annotations).To(HaveKeyWithValue(keys.PAC("cancelled").New, "true"))
		Expect(stored.Annotations).NotTo(HaveKey(gitops.PRGroupCancelledAnnotation))
		Expect(stored.Finalizers).To(BeEmpty())
		Expect(k8sClient.Delete(ctx, stored)).To(Succeed())
	})

	It("reads new-style snapshot update time and PAC SHA metadata", func() {
		snapshot := hasSnapshot.DeepCopy()
		snapshot.Annotations = map[string]string{
			keys.Test("pr-last-update").New: "2026-01-02T03:04:05Z",
			keys.PAC("sha").New:             "123456789abcdef",
		}
		updated, err := gitops.GetLatestUpdateTime(snapshot)
		Expect(err).NotTo(HaveOccurred())
		Expect(updated).To(Equal(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)))
		Expect(gitops.GetShaFromSnapshot(ctx, snapshot)).To(Equal("1234567"))
	})

	It("ensures the Snapshots status can be marked as in progress", func() {
		err := gitops.MarkSnapshotIntegrationStatusAsInProgress(ctx, k8sClient, hasSnapshot, "Test message")
		Expect(err).ToNot(HaveOccurred())
		Expect(hasSnapshot.Status.Conditions).NotTo(BeNil())
		foundStatusCondition := meta.FindStatusCondition(hasSnapshot.Status.Conditions, gitops.AppStudioIntegrationStatusCondition)
		Expect(foundStatusCondition.Reason).To(Equal(gitops.AppStudioIntegrationStatusInProgress))
	})

	It("ensures the Snapshots status can be marked as invalid", func() {
		err := gitops.MarkSnapshotAsInvalid(ctx, k8sClient, hasSnapshot, "Test message")
		Expect(err).ToNot(HaveOccurred())
		Expect(hasSnapshot.Status.Conditions).NotTo(BeNil())
		Expect(meta.IsStatusConditionTrue(hasSnapshot.Status.Conditions, gitops.AppStudioIntegrationStatusCondition)).To(BeFalse())
		Expect(gitops.IsSnapshotMarkedAsPassed(hasSnapshot)).To(BeFalse())
	})

	It("ensures the Snapshots status can be marked as auto released", func() {
		Expect(gitops.IsSnapshotMarkedAsAutoReleased(hasSnapshot)).To(BeFalse())

		err := gitops.MarkSnapshotAsAutoReleased(ctx, k8sClient, hasSnapshot, "Test message")
		Expect(err).ToNot(HaveOccurred())
		Expect(hasSnapshot.Status.Conditions).NotTo(BeNil())
		foundStatusCondition := meta.FindStatusCondition(hasSnapshot.Status.Conditions, gitops.SnapshotAutoReleasedCondition)
		Expect(foundStatusCondition.Status).To(Equal(metav1.ConditionTrue))
		Expect(foundStatusCondition.Message).To(Equal("Test message"))

		Expect(gitops.IsSnapshotMarkedAsAutoReleased(hasSnapshot)).To(BeTrue())
	})

	It("ensures the Snapshots status can be marked as component added to global candidate list", func() {
		Expect(gitops.IsSnapshotMarkedAsAddedToGlobalCandidateList(hasSnapshot)).To(BeFalse())
		addedToGlobalCandidateListStatus := gitops.AddedToGlobalCandidateListStatus{
			Result:          true,
			Reason:          "The Snapshot's component(s) was/were added to the global candidate list",
			LastUpdatedTime: time.Now().Format(time.RFC3339),
		}

		annotationJson, err := json.Marshal(addedToGlobalCandidateListStatus)
		Expect(err).ShouldNot(HaveOccurred())
		err = gitops.MarkSnapshotAsAddedToGlobalCandidateList(ctx, k8sClient, hasSnapshot, string(annotationJson))
		Expect(err).ToNot(HaveOccurred())

		Eventually(func() bool {
			err = k8sClient.Get(ctx, types.NamespacedName{
				Name:      hasSnapshot.Name,
				Namespace: namespace,
			}, hasSnapshot)
			if err != nil {
				return false
			}
			return gitops.IsSnapshotMarkedAsAddedToGlobalCandidateList(hasSnapshot)
		}, time.Second*10).Should(BeTrue())
	})

	It("ensures the Snapshots can be checked for the AppStudioTestSucceededCondition", func() {
		checkResult := gitops.HaveAppStudioTestsFinished(hasSnapshot)
		Expect(checkResult).To(BeFalse())
	})

	It("ensures the Snapshots can be checked for the AppStudioTestSucceededCondition", func() {
		checkResult := gitops.HaveAppStudioTestsSucceeded(hasSnapshot)
		Expect(checkResult).To(BeFalse())
	})

	It("returns true if only AppStudioTestSucceededCondition is set", func() {
		appStudioTestSucceededCondition := "AppStudioTestSucceeded" // Local variable
		condition := metav1.Condition{
			Type:   appStudioTestSucceededCondition,
			Status: metav1.ConditionTrue,
		}
		meta.SetStatusCondition(&hasSnapshot.Status.Conditions, condition)
		Expect(gitops.HaveAppStudioTestsSucceeded(hasSnapshot)).To(BeTrue())
	})

	It("returns true if only LegacyTestSucceededCondition is set", func() {
		legacyTestSucceededCondition := "HACBSStudioTestSucceeded" // Local variable
		condition := metav1.Condition{
			Type:   legacyTestSucceededCondition,
			Status: metav1.ConditionTrue,
		}
		meta.SetStatusCondition(&hasSnapshot.Status.Conditions, condition)
		Expect(gitops.HaveAppStudioTestsSucceeded(hasSnapshot)).To(BeTrue())
	})

	It("returns the LastTransitionTime when AppStudioTestSucceededCondition is set", func() {
		appStudioTestSucceededCondition := "AppStudioTestSucceeded" // Local variable
		testTime := metav1.NewTime(time.Now())
		condition := metav1.Condition{
			Type:               appStudioTestSucceededCondition,
			Status:             metav1.ConditionTrue,
			LastTransitionTime: testTime,
		}
		meta.SetStatusCondition(&hasSnapshot.Status.Conditions, condition)

		returnedTime, ok := gitops.GetAppStudioTestsFinishedTime(hasSnapshot)
		Expect(ok).To(BeTrue())
		Expect(returnedTime).To(Equal(testTime))
	})

	It("returns the LastTransitionTime when LegacyTestSucceededCondition is set", func() {
		legacyTestSucceededCondition := "HACBSStudioTestSucceeded"
		testTime := metav1.NewTime(time.Now())
		condition := metav1.Condition{
			Type:               legacyTestSucceededCondition,
			Status:             metav1.ConditionTrue,
			LastTransitionTime: testTime,
		}
		meta.SetStatusCondition(&hasSnapshot.Status.Conditions, condition)

		returnedTime, ok := gitops.GetAppStudioTestsFinishedTime(hasSnapshot)
		Expect(ok).To(BeTrue())
		Expect(returnedTime).To(Equal(testTime))
	})

	It("returns zero time when neither condition is set", func() {
		returnedTime, ok := gitops.GetAppStudioTestsFinishedTime(hasSnapshot)
		Expect(ok).To(BeFalse())
		Expect(returnedTime).To(Equal(metav1.Time{})) // Empty or zero time
	})

	It("ensures that a new Snapshots can be successfully created", func() {
		snapshotComponents := []applicationapiv1alpha1.SnapshotComponent{}
		createdSnapshot := gitops.NewSnapshot(hasApp, &snapshotComponents)
		Expect(createdSnapshot).NotTo(BeNil())
		// Name should be set with timestamp format
		Expect(createdSnapshot.Name).To(MatchRegexp(`^application-sample-\d{8}-\d{6}-\d{3}$`))
	})

	It("ensures NewApplicationSnapshot truncates application name if longer than 43 characters [APPLICATION]", func() {
		longAppName := "this-is-a-very-long-application-name-that-exceeds-43-chars"
		longApp := &applicationapiv1alpha1.Application{
			ObjectMeta: metav1.ObjectMeta{
				Name:      longAppName,
				Namespace: namespace,
			},
		}
		snapshotComponents := []applicationapiv1alpha1.SnapshotComponent{
			{
				Name:           "component-1",
				ContainerImage: "registry.io/image1:v1.0.0",
			},
		}

		snapshot := gitops.NewSnapshot(longApp, &snapshotComponents)

		// Name should be truncated to 44 characters + "-" + 19 character timestamp
		expectedPrefix := longAppName[:43]
		Expect(snapshot.Name).To(HavePrefix(expectedPrefix + "-"))
		Expect(snapshot.Name).To(MatchRegexp(`^` + expectedPrefix + `-\d{8}-\d{6}-\d{3}$`))
		Expect(snapshot.Spec.Application).To(Equal(longAppName))
	})

	It("ensures NewApplicationSnapshot does not truncate application name at 43 characters [APPLICATION]", func() {
		exactAppName := "this-is-application-name-exactly-43-chars" // 43 chars
		exactApp := &applicationapiv1alpha1.Application{
			ObjectMeta: metav1.ObjectMeta{
				Name:      exactAppName,
				Namespace: namespace,
			},
		}
		snapshotComponents := []applicationapiv1alpha1.SnapshotComponent{
			{
				Name:           "component-1",
				ContainerImage: "registry.io/image1:v1.0.0",
			},
		}

		snapshot := gitops.NewSnapshot(exactApp, &snapshotComponents)

		// Name should be exactAppName + "-" + 19 character timestamp
		Expect(snapshot.Name).To(HavePrefix(exactAppName + "-"))
		Expect(snapshot.Name).To(MatchRegexp(`^` + exactAppName + `-\d{8}-\d{6}-\d{3}$`))
		Expect(snapshot.Spec.Application).To(Equal(exactAppName))
	})

	It("ensures GenerateSnapshotNameWithTimestamp generates correct format", func() {
		prefix := "application-sample"
		// Use a known timestamp: 2025-11-09 13:04:05.123 UTC
		unixMilli := int64(1762693445123) // This represents 2025-11-09 13:04:05.123 UTC

		name := gitops.GenerateSnapshotNameWithTimestamp(prefix, unixMilli)

		// Should match: application-sample-20251109-130405-123
		Expect(name).To(Equal("application-sample-20251109-130405-123"))
	})

	It("ensures GenerateSnapshotNameWithTimestamp truncates long prefixes", func() {
		longPrefix := "this-is-a-very-long-application-name-that-exceeds-44-chars"
		unixMilli := time.Now().UnixMilli()

		name := gitops.GenerateSnapshotNameWithTimestamp(longPrefix, unixMilli)

		// Should be truncated to 43 chars + "-" + timestamp
		expectedPrefix := longPrefix[:43]
		Expect(name).To(HavePrefix(expectedPrefix + "-"))
	})

	It("ensures GenerateSnapshotNameWithTimestamp handles suffix for collision avoidance", func() {
		prefix := "application-sample"
		unixMilli := int64(1762693445123) // 2025-11-09 13:04:05.123 UTC
		suffix := "ab"

		name := gitops.GenerateSnapshotNameWithTimestamp(prefix, unixMilli, suffix)

		// Should match: application-sample-20251109-130405-123-ab
		Expect(name).To(Equal("application-sample-20251109-130405-123-ab"))
		Expect(len(name)).To(BeNumerically("<=", 63)) // Kubernetes limit
	})

	It("ensures GenerateSnapshotNameWithTimestamp truncates prefix when suffix is provided", func() {
		longPrefix := "this-is-a-very-long-application-name-that-exceeds-44-chars"
		unixMilli := time.Now().UnixMilli()
		suffix := "xy"

		name := gitops.GenerateSnapshotNameWithTimestamp(longPrefix, unixMilli, suffix)

		// Should be truncated to 40 chars (maxPrefixLengthWithSuffix) + "-" + timestamp + "-" + suffix
		expectedPrefix := longPrefix[:40]
		Expect(name).To(HavePrefix(expectedPrefix + "-"))
		Expect(name).To(HaveSuffix("-" + suffix))
		Expect(len(name)).To(BeNumerically("<=", 63)) // Kubernetes limit
	})

	It("ensures GenerateSnapshotNameWithTimestamp ignores empty suffix", func() {
		prefix := "application-sample"
		unixMilli := int64(1762693445123)
		emptySuffix := ""

		nameWithEmpty := gitops.GenerateSnapshotNameWithTimestamp(prefix, unixMilli, emptySuffix)
		nameWithout := gitops.GenerateSnapshotNameWithTimestamp(prefix, unixMilli)

		// Should be the same when suffix is empty
		Expect(nameWithEmpty).To(Equal(nameWithout))
		Expect(nameWithEmpty).To(Equal("application-sample-20251109-130405-123"))
	})

	It("ensures the same Snapshots can be successfully compared", func() {
		expectedSnapshot := hasSnapshot.DeepCopy()
		comparisonResult := gitops.CompareSnapshots(hasSnapshot, expectedSnapshot)
		Expect(comparisonResult).To(BeTrue())
	})

	It("ensures the different Snapshots can be successfully compared if they have different event-type", func() {
		expectedSnapshot := hasSnapshot.DeepCopy()
		expectedSnapshot.Labels[gitops.PipelineAsCodeEventTypeLabel] = gitops.PipelineAsCodeMergeUnderscoreRequestType
		comparisonResult := gitops.CompareSnapshots(hasSnapshot, expectedSnapshot)
		Expect(comparisonResult).To(BeFalse())
	})

	It("ensures the different Snapshots can be successfully compared if missing event-type label", func() {
		err := metadata.DeleteLabel(hasSnapshot, gitops.PipelineAsCodeEventTypeLabel)
		Expect(err).ToNot(HaveOccurred())
		expectedSnapshot := hasSnapshot.DeepCopy()
		comparisonResult := gitops.CompareSnapshots(hasSnapshot, expectedSnapshot)
		Expect(comparisonResult).To(BeTrue())
	})

	It("ensures the different Snapshots can be compared and the difference is detected", func() {
		expectedSnapshot := hasSnapshot.DeepCopy()
		newSnapshotComponent := applicationapiv1alpha1.SnapshotComponent{
			Name:           "temporaryComponent",
			ContainerImage: sampleImage,
		}
		expectedSnapshot.Spec.Components = append(expectedSnapshot.Spec.Components, newSnapshotComponent)
		comparisonResult := gitops.CompareSnapshots(hasSnapshot, expectedSnapshot)
		Expect(comparisonResult).To(BeFalse())
	})

	It("ensures the Snapshots status can be detected to be invalid", func() {
		gitops.SetSnapshotIntegrationStatusAsInvalid(hasSnapshot, "Test message")
		Expect(hasSnapshot).NotTo(BeNil())
		Expect(hasSnapshot.Status.Conditions).NotTo(BeNil())
		Expect(gitops.IsSnapshotValid(hasSnapshot)).To(BeFalse())
		Expect(gitops.IsSnapshotStatusConditionSet(hasSnapshot, gitops.AppStudioIntegrationStatusCondition,
			metav1.ConditionFalse, gitops.AppStudioIntegrationStatusInvalid)).To(BeTrue())
	})

	It("ensures the Snapshots status can be detected to be valid", func() {
		err := gitops.MarkSnapshotIntegrationStatusAsFinished(ctx, k8sClient, hasSnapshot, "Test message")
		Expect(err).ToNot(HaveOccurred())
		Expect(hasSnapshot).NotTo(BeNil())
		Expect(hasSnapshot.Status.Conditions).NotTo(BeNil())
		Expect(gitops.IsSnapshotValid(hasSnapshot)).To(BeTrue())
	})

	It("ensures the Snapshots status can be reset", func() {
		err := gitops.MarkSnapshotIntegrationStatusAsFinished(ctx, k8sClient, hasSnapshot, "Test message")
		Expect(err).ToNot(HaveOccurred())
		err = gitops.MarkSnapshotAsPassed(ctx, k8sClient, hasSnapshot, "test passed")
		Expect(err).ToNot(HaveOccurred())
		Expect(gitops.HaveAppStudioTestsFinished(hasSnapshot)).To(BeTrue())
		Expect(gitops.HaveAppStudioTestsSucceeded(hasSnapshot)).To(BeTrue())
		Expect(hasSnapshot.Status.Conditions).NotTo(BeNil())
		Expect(gitops.ResetSnapshotStatusConditions(ctx, k8sClient, hasSnapshot, "in progress")).To(Succeed())
		Expect(gitops.HaveAppStudioTestsSucceeded(hasSnapshot)).To(BeFalse())
		Expect(gitops.HaveAppStudioTestsFinished(hasSnapshot)).To(BeFalse())
	})

	It("ensures the a decision can be made to promote the Snapshot based on its status", func() {
		err := gitops.MarkSnapshotIntegrationStatusAsFinished(ctx, k8sClient, hasSnapshot, "Test message")
		Expect(err).ToNot(HaveOccurred())
		Expect(hasSnapshot).NotTo(BeNil())
		Expect(hasSnapshot.Status.Conditions).NotTo(BeNil())

		err = gitops.MarkSnapshotAsPassed(ctx, k8sClient, hasSnapshot, "Test message")
		Expect(err).ToNot(HaveOccurred())
		Expect(hasSnapshot.Status.Conditions).NotTo(BeNil())

		canBePromoted, reasons := gitops.CanSnapshotBePromoted(hasSnapshot)
		Expect(canBePromoted).To(BeTrue())
		Expect(reasons).To(BeEmpty())
	})

	It("ensures the a decision can be made to NOT promote the Snapshot based on its status", func() {
		err := gitops.MarkSnapshotIntegrationStatusAsFinished(ctx, k8sClient, hasSnapshot, "Test message")
		Expect(err).ToNot(HaveOccurred())
		Expect(hasSnapshot).NotTo(BeNil())
		Expect(hasSnapshot.Status.Conditions).NotTo(BeNil())

		err = gitops.MarkSnapshotAsFailed(ctx, k8sClient, hasSnapshot, "Test message")
		Expect(err).ToNot(HaveOccurred())
		Expect(hasSnapshot.Status.Conditions).NotTo(BeNil())

		canBePromoted, reasons := gitops.CanSnapshotBePromoted(hasSnapshot)
		Expect(canBePromoted).To(BeFalse())
		Expect(reasons).To(HaveLen(1))

		hasSnapshot.Labels[gitops.PipelineAsCodeEventTypeLabel] = gitops.PipelineAsCodePullRequestType
		hasSnapshot.Labels[gitops.PipelineAsCodePullRequestAnnotation] = "1"
		canBePromoted, reasons = gitops.CanSnapshotBePromoted(hasSnapshot)
		Expect(canBePromoted).To(BeFalse())
		Expect(reasons).To(HaveLen(2))

		gitops.SetSnapshotIntegrationStatusAsInvalid(hasSnapshot, "Test message")
		canBePromoted, reasons = gitops.CanSnapshotBePromoted(hasSnapshot)
		Expect(canBePromoted).To(BeFalse())
		Expect(reasons).To(HaveLen(3))

		hasSnapshot.Labels[gitops.AutoReleaseLabel] = "false"
		canBePromoted, reasons = gitops.CanSnapshotBePromoted(hasSnapshot)
		Expect(canBePromoted).To(BeFalse())
		Expect(reasons).To(HaveLen(4))

		// Makes sure the auto-release annotation supercedes the label
		hasSnapshot.Labels[gitops.AutoReleaseLabel] = "true"
		hasSnapshot.Annotations[gitops.AutoReleaseLabel] = "false"
		canBePromoted, reasons = gitops.CanSnapshotBePromoted(hasSnapshot)
		Expect(canBePromoted).To(BeFalse())
		Expect(reasons).To(HaveLen(3))
	})

	It("promotes the Snapshot when auto-release label is true", func() {
		err := gitops.MarkSnapshotIntegrationStatusAsFinished(ctx, k8sClient, hasSnapshot, "Test message")
		Expect(err).ToNot(HaveOccurred())
		err = gitops.MarkSnapshotAsPassed(ctx, k8sClient, hasSnapshot, "Test message")
		Expect(err).ToNot(HaveOccurred())

		snapshotCopy := hasSnapshot.DeepCopy()
		snapshotCopy.Labels[gitops.AutoReleaseLabel] = "true"
		canBePromoted, reasons := gitops.CanSnapshotBePromoted(snapshotCopy)

		Expect(canBePromoted).To(BeTrue())
		Expect(reasons).To(BeEmpty())
	})

	It("does not promote the Snapshot when auto-release label is false even if otherwise eligible", func() {
		err := gitops.MarkSnapshotIntegrationStatusAsFinished(ctx, k8sClient, hasSnapshot, "Test message")
		Expect(err).ToNot(HaveOccurred())
		err = gitops.MarkSnapshotAsPassed(ctx, k8sClient, hasSnapshot, "Test message")
		Expect(err).ToNot(HaveOccurred())

		snapshotCopy := hasSnapshot.DeepCopy()
		snapshotCopy.Labels[gitops.AutoReleaseLabel] = "false"
		canBePromoted, reasons := gitops.CanSnapshotBePromoted(snapshotCopy)

		Expect(canBePromoted).To(BeFalse())
		Expect(reasons).To(HaveLen(1))
		Expect(reasons[0]).To(Equal("the Snapshot '" + gitops.AutoReleaseLabel + "' label is 'false'"))
	})

	It("Return false when the image url contains invalid digest", func() {
		imageUrl := "quay.io/redhat-appstudio/sample-image:latest"
		Expect(gitops.ValidateImageDigest(imageUrl)).NotTo(Succeed())
	})

	It("Return true when the image url contains valid digest", func() {
		// Prepare a valid image with digest
		imageUrl := "quay.io/redhat-appstudio/sample-image@sha256:841328df1b9f8c4087adbdcfec6cc99ac8308805dea83f6d415d6fb8d40227c1"
		Expect(gitops.ValidateImageDigest(imageUrl)).To(Succeed())
	})

	It("can determine if the snapshot originated from a merge queue event", func() {
		mergeQueueSnapshot := hasSnapshot.DeepCopy()
		mergeQueueSnapshot.Annotations[gitops.PipelineAsCodeSourceBranchAnnotation] = "somebranch"
		Expect(gitops.IsSnapshotCreatedByPACMergeQueueEvent(mergeQueueSnapshot)).To(BeFalse())

		mergeQueueSnapshot.Annotations[gitops.PipelineAsCodeSourceBranchAnnotation] = "gh-readonly-queue/main/pr-2987-bda9b312bf224a6b5fb1e7ed6ae76dd9e6b1b75b"
		Expect(gitops.IsSnapshotCreatedByPACMergeQueueEvent(mergeQueueSnapshot)).To(BeTrue())
	})

	It("can extract the pull request number from a valid merge queue snapshot", func() {
		mergeQueueSnapshot := hasSnapshot.DeepCopy()
		pullRequestNumber := gitops.ExtractPullRequestNumberFromMergeQueueSnapshot(mergeQueueSnapshot)
		Expect(pullRequestNumber).To(Equal(""))

		mergeQueueSnapshot.Annotations[gitops.PipelineAsCodeSourceBranchAnnotation] = "main"
		pullRequestNumber = gitops.ExtractPullRequestNumberFromMergeQueueSnapshot(mergeQueueSnapshot)
		Expect(pullRequestNumber).To(Equal(""))

		mergeQueueSnapshot.Annotations[gitops.PipelineAsCodeSourceBranchAnnotation] = "gh-readonly-queue/main"
		pullRequestNumber = gitops.ExtractPullRequestNumberFromMergeQueueSnapshot(mergeQueueSnapshot)
		Expect(pullRequestNumber).To(Equal(""))

		mergeQueueSnapshot.Annotations[gitops.PipelineAsCodeSourceBranchAnnotation] = "gh-readonly-queue/main/invalid-suffix"
		pullRequestNumber = gitops.ExtractPullRequestNumberFromMergeQueueSnapshot(mergeQueueSnapshot)
		Expect(pullRequestNumber).To(Equal(""))

		mergeQueueSnapshot.Annotations[gitops.PipelineAsCodeSourceBranchAnnotation] = "gh-readonly-queue/main/pr-2987-bda9b312bf224a6b5fb1e7ed6ae76dd9e6b1b75b"
		pullRequestNumber = gitops.ExtractPullRequestNumberFromMergeQueueSnapshot(mergeQueueSnapshot)
		Expect(pullRequestNumber).To(Equal("2987"))

		mergeQueueSnapshot.Annotations[gitops.PipelineAsCodeSourceBranchAnnotation] = "refs/heads/gh-readonly-queue/main/pr-7-54e7d2bfec0e0570915f5770c890407c714e6139"
		pullRequestNumber = gitops.ExtractPullRequestNumberFromMergeQueueSnapshot(mergeQueueSnapshot)
		Expect(pullRequestNumber).To(Equal("7"))

		mergeQueueSnapshot.Annotations[gitops.PipelineAsCodePullRequestAnnotation] = "214"
		pullRequestNumber = gitops.ExtractPullRequestNumberFromMergeQueueSnapshot(mergeQueueSnapshot)
		Expect(pullRequestNumber).To(Equal("214"))

		mergeQueueSnapshot.Labels[gitops.PipelineAsCodePullRequestAnnotation] = "219"
		pullRequestNumber = gitops.ExtractPullRequestNumberFromMergeQueueSnapshot(mergeQueueSnapshot)
		Expect(pullRequestNumber).To(Equal("219"))
	})

	It("ensure snapshot can be prepared for pipelinerun ", func() {
		imagePullSpec := "quay.io/redhat-appstudio/sample-image@sha256:841328df1b9f8c4087adbdcfec6cc99ac8308805dea83f6d415d6fb8d40227c1"
		componentSource := &applicationapiv1alpha1.ComponentSource{
			ComponentSourceUnion: applicationapiv1alpha1.ComponentSourceUnion{
				GitSource: &applicationapiv1alpha1.GitSource{
					URL:      SampleRepoLink,
					Revision: SampleCommit,
				},
			},
		}
		allApplicationComponents := &[]applicationapiv1alpha1.Component{*hasComp}
		snapshot, err := gitops.PrepareSnapshot(ctx, k8sClient, hasApp, allApplicationComponents, hasComp, imagePullSpec, componentSource)
		Expect(snapshot).NotTo(BeNil())
		Expect(err).ToNot(HaveOccurred())
		Expect(snapshot.Spec.Components).To(HaveLen(1), "One component should have been added to snapshot.  Other component should have been omited due to empty ContainerImage field or missing valid digest")
		Expect(snapshot.Spec.Components[0].Name).To(Equal(hasComp.Name), "The built component should have been added to the snapshot")
		Expect(snapshot.GetAnnotations()).To(HaveKeyWithValue(gitops.SnapshotGitSourceRepoURLAnnotation, componentSource.GitSource.URL), "The git source repo URL annotation is added")
	})

	It("ensure error is returned if the ContainerImage digest is invalid", func() {
		imagePullSpec := "quay.io/redhat-appstudio/sample-image@invaliDigest"
		componentSource := &applicationapiv1alpha1.ComponentSource{
			ComponentSourceUnion: applicationapiv1alpha1.ComponentSourceUnion{
				GitSource: &applicationapiv1alpha1.GitSource{
					URL:      SampleRepoLink,
					Revision: SampleCommit,
				},
			},
		}
		allApplicationComponents := &[]applicationapiv1alpha1.Component{*hasComp}
		snapshot, err := gitops.PrepareSnapshot(ctx, k8sClient, hasApp, allApplicationComponents, hasComp, imagePullSpec, componentSource)
		Expect(snapshot).To(BeNil())
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).Should(ContainSubstring("quay.io/redhat-appstudio/sample-image@invaliDigest is invalid container image digest from component component-sample"))
	})

	It("ensure that an existing component with invalid image won't be added to the new Snapshot", func() {
		validImagePullSpec := "quay.io/redhat-appstudio/sample-image@sha256:841328df1b9f8c4087adbdcfec6cc99ac8308805dea83f6d415d6fb8d40227c1"
		invalidImagePullSpec := "quay.io/redhat-appstudio/sample-image"

		hasComp2 := &applicationapiv1alpha1.Component{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "second-component",
				Namespace: namespace,
			},
			Spec: applicationapiv1alpha1.ComponentSpec{
				ComponentName:  "second-component",
				Application:    applicationName,
				ContainerImage: invalidImagePullSpec,
				Source: applicationapiv1alpha1.ComponentSource{
					ComponentSourceUnion: applicationapiv1alpha1.ComponentSourceUnion{
						GitSource: &applicationapiv1alpha1.GitSource{
							URL:      SampleRepoLink,
							Revision: SampleCommit,
						},
					},
				},
			},
		}
		componentSource := &applicationapiv1alpha1.ComponentSource{
			ComponentSourceUnion: applicationapiv1alpha1.ComponentSourceUnion{
				GitSource: &applicationapiv1alpha1.GitSource{
					URL:      SampleRepoLink,
					Revision: SampleCommit,
				},
			},
		}
		allApplicationComponents := &[]applicationapiv1alpha1.Component{*hasComp, *hasComp2, *badComp}
		snapshot, err := gitops.PrepareSnapshot(ctx, k8sClient, hasApp, allApplicationComponents, hasComp, validImagePullSpec, componentSource)
		Expect(snapshot).NotTo(BeNil())
		Expect(err).NotTo(HaveOccurred())

		Expect(snapshot.Spec.Components).To(HaveLen(1))
		for _, snapshotComponent := range snapshot.Spec.Components {
			snapshotComponent := snapshotComponent
			Expect(snapshotComponent.ContainerImage).NotTo(Equal(invalidImagePullSpec))
		}
		Expect(snapshot.Annotations["test.appstudio.openshift.io/create-snapshot-status"]).To(Equal("Component(s) 'second-component, bad-component' is(are) not included in snapshot due to missing valid containerImage or git source"))
	})

	It("Return false when the image url contains invalid digest", func() {
		imageUrl := "quay.io/redhat-appstudio/sample-image:latest"
		Expect(gitops.ValidateImageDigest(imageUrl)).NotTo(Succeed())
	})

	It("ensure ComponentSource can returned when component have Status.LastBuiltCommit defined or not", func() {
		componentSource, err := gitops.GetComponentSourceFromComponent(hasComp)
		Expect(componentSource.GitSource.Revision).To(Equal("a2ba645d50e471d5f084b"))
		Expect(err).ShouldNot(HaveOccurred())

		hasComp.Status = applicationapiv1alpha1.ComponentStatus{
			LastBuiltCommit: "lastbuildcommit",
		}
		//Expect(k8sClient.Status().Update(ctx, hasComp)).Should(Succeed())
		componentSource, err = gitops.GetComponentSourceFromComponent(hasComp)
		Expect(componentSource.GitSource.Revision).To(Equal("lastbuildcommit"))
		Expect(err).ShouldNot(HaveOccurred())
	})

	It("ensure ComponentSource can not returned when component have not git source ", func() {
		_, err := gitops.GetComponentSourceFromComponent(badComp)
		Expect(err).Should(HaveOccurred())
	})

	It("ensure existing snapshot can be found", func() {
		allSnapshots := &[]applicationapiv1alpha1.Snapshot{*hasSnapshot}
		existingSnapshot := gitops.FindMatchingSnapshot(hasApp, allSnapshots, hasSnapshot)
		Expect(existingSnapshot.Name).To(Equal(hasSnapshot.Name))
	})

	It("Ensure UpdateComponentImageAndSource can update component containerImage and source", func() {
		hasSnapshot.Labels[gitops.SnapshotTypeLabel] = "override"
		componentSource := applicationapiv1alpha1.ComponentSource{
			ComponentSourceUnion: applicationapiv1alpha1.ComponentSourceUnion{
				GitSource: &applicationapiv1alpha1.GitSource{
					URL:      SampleRepoLink,
					Revision: "revision",
				},
			},
		}
		containerImage := "quay.io/redhat-appstudio/sample-image@sha256:841328df1b9f8c4087adbdcfec6cc99ac8308805dea83f6d415d6fb8d40227c1"
		err := gitops.UpdateComponentImageAndSource(ctx, k8sClient, hasSnapshot, hasComp, componentSource, containerImage)
		Expect(err).ShouldNot(HaveOccurred())
		Eventually(func() bool {
			_ = k8sClient.Get(ctx, types.NamespacedName{
				Name:      hasComp.Name,
				Namespace: namespace,
			}, hasComp)
			return hasComp.Status.LastPromotedImage == containerImage && hasComp.Status.LastBuiltCommit == "revision"
		}, time.Second*15).Should(BeTrue())
	})

	Context("GetIntegrationTestRunLabelValue tests", func() {

		It("snapshot has no label defined", func() {
			_, ok := gitops.GetIntegrationTestRunLabelValue(hasSnapshot)
			Expect(ok).To(BeFalse())
		})

		It("snaphost has label defined", func() {
			testScenario := "test-scenario"
			hasSnapshot.Labels[gitops.SnapshotIntegrationTestRun] = testScenario
			val, ok := gitops.GetIntegrationTestRunLabelValue(hasSnapshot)
			Expect(ok).To(BeTrue())
			Expect(val).To(Equal(testScenario))
		})
	})

	Context("AddIntegrationTestRerunLabel tests", func() {

		It("add run label to snapshot", func() {
			testScenario := "test-scenario"
			err := gitops.AddIntegrationTestRerunLabel(ctx, k8sClient, hasSnapshot, testScenario)
			Expect(err).ToNot(HaveOccurred())
			val, ok := gitops.GetIntegrationTestRunLabelValue(hasSnapshot)
			Expect(ok).To(BeTrue())
			Expect(val).To(Equal(testScenario))
		})

		It("writes only the new run label and routes to the konflux-ci.dev kind for a konflux snapshot", func() {
			testScenario := "test-scenario"
			// Create a konflux-ci.dev Snapshot resource that the tagged canonical snapshot maps to.
			konfluxSnapshot := &konfluxapiv1alpha1.Snapshot{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "konflux-rerun-snapshot",
					Namespace: hasSnapshot.Namespace,
				},
				Spec: konfluxapiv1alpha1.SnapshotSpec{ComponentGroup: "component-group"},
			}
			Expect(k8sClient.Create(ctx, konfluxSnapshot)).Should(Succeed())
			defer func() { Expect(k8sClient.Delete(ctx, konfluxSnapshot)).Should(Succeed()) }()

			// The loader would hand us a canonical Snapshot tagged with the konflux-ci.dev origin.
			canonical := &applicationapiv1alpha1.Snapshot{
				TypeMeta:   metav1.TypeMeta{APIVersion: "konflux-ci.dev/v1alpha1", Kind: "Snapshot"},
				ObjectMeta: *konfluxSnapshot.ObjectMeta.DeepCopy(),
			}
			err := gitops.AddIntegrationTestRerunLabel(ctx, k8sClient, canonical, testScenario)
			Expect(err).ToNot(HaveOccurred())
			Expect(canonical.Labels).To(HaveKeyWithValue(keys.Test("run").New, testScenario))
			Expect(canonical.Labels).NotTo(HaveKey(gitops.SnapshotIntegrationTestRun))

			// The write must have been routed to the konflux-ci.dev object, not an appstudio one.
			// Read via the cached manager client, so allow for cache propagation.
			Eventually(func() map[string]string {
				fetched := &konfluxapiv1alpha1.Snapshot{}
				if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(konfluxSnapshot), fetched); err != nil {
					return nil
				}
				return fetched.Labels
			}, time.Second*10).Should(HaveKeyWithValue(keys.Test("run").New, testScenario))
		})

	})

	Context("RemoveIntegrationTestRerunLabel tests", func() {

		It("won't fail if re-run label is not present", func() {
			err := gitops.RemoveIntegrationTestRerunLabel(ctx, k8sClient, hasSnapshot)
			Expect(err).To(Succeed())
		})

		When("Snapshot has re-run label", func() {
			testScenario := "test-scenario"
			var (
				snapshotRerun *applicationapiv1alpha1.Snapshot
			)

			BeforeEach(func() {
				// cannot create real object, reconciliation would just fetch it and process it
				// rerun label would be removed
				snapshotRerun = hasSnapshot.DeepCopy()
				snapshotRerun.Labels[gitops.SnapshotIntegrationTestRun] = testScenario
			})

			It("removes re-run label from snapshot and saves result into DB", func() {
				m := MatchKeys(IgnoreExtras, Keys{
					gitops.SnapshotIntegrationTestRun: Equal(testScenario),
				})
				Expect(snapshotRerun.GetLabels()).Should(m, "have re-run label")
				err := gitops.RemoveIntegrationTestRerunLabel(ctx, k8sClient, snapshotRerun)
				Expect(err).To(Succeed())
				Expect(snapshotRerun.GetLabels()).ShouldNot(m, "shouldn't have re-run label")
			})

			It("removes a new-style re-run label", func() {
				snapshotRerun.Labels[keys.Test("run").New] = testScenario
				err := gitops.RemoveIntegrationTestRerunLabel(ctx, k8sClient, snapshotRerun)
				Expect(err).To(Succeed())
				Expect(snapshotRerun.Labels).NotTo(HaveKey(keys.Test("run").New))
				Expect(snapshotRerun.Labels).NotTo(HaveKey(gitops.SnapshotIntegrationTestRun))
			})
		})

	})

	Context("Override snapshot tests", func() {
		When("Snapshot has snapshot type label", func() {
			var overrideSnapshot *applicationapiv1alpha1.Snapshot
			BeforeEach(func() {
				overrideSnapshot = hasSnapshot.DeepCopy()
				overrideSnapshot.Labels[gitops.SnapshotTypeLabel] = gitops.SnapshotOverrideType
				Expect(controllerutil.HasControllerReference(overrideSnapshot)).To(BeFalse())
			})

			It("make sure correct label is returned in overrideSnapshot", func() {
				isOverrideSnapshot := gitops.IsOverrideSnapshot(overrideSnapshot)
				Expect(isOverrideSnapshot).To(BeTrue())
			})

			It("Can set owner reference for override snapshot [APPLICATION]", func() {
				overrideSnapshot, err := gitops.SetOwnerReferenceApplication(ctx, k8sClient, overrideSnapshot, hasApp)
				Expect(controllerutil.HasControllerReference(overrideSnapshot)).To(BeTrue())
				Expect(err).ToNot(HaveOccurred())
			})

			It("Can set owner reference for override snapshot [COMPONENT GROUP]", func() {
				componentGroup := &konfluxv1beta2.ComponentGroup{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "component-group-sample",
						Namespace: namespace,
						UID:       types.UID("component-group-uid"),
					},
				}
				overrideSnapshot, err := gitops.SetOwnerReference(ctx, k8sClient, overrideSnapshot, componentGroup)
				Expect(controllerutil.HasControllerReference(overrideSnapshot)).To(BeTrue())
				Expect(err).ToNot(HaveOccurred())
			})
		})
	})

	Context("Filter integration tests for a given Snapshot based on their context", func() {
		When("There are a number of integration test scenarios with different contexts", func() {
			integrationTestScenario := &v1beta2.IntegrationTestScenario{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "example-pass",
					Namespace: "default",

					Labels: map[string]string{
						"test.appstudio.openshift.io/optional": "false",
					},
				},
				Spec: v1beta2.IntegrationTestScenarioSpec{
					Application: "application-sample",
					ResolverRef: v1beta2.ResolverRef{
						Resolver: "git",
						Params: []v1beta2.ResolverParameter{
							{
								Name:  "url",
								Value: "https://github.com/redhat-appstudio/integration-examples.git",
							},
							{
								Name:  "revision",
								Value: "main",
							},
							{
								Name:  "pathInRepo",
								Value: "pipelineruns/integration_pipelinerun_pass.yaml",
							},
						},
					},
				},
			}
			applicationScenario := integrationTestScenario.DeepCopy()
			applicationScenario.Spec.Contexts = []v1beta2.TestContext{{Name: "application", Description: "Application Testing"}}
			componentScenario := integrationTestScenario.DeepCopy()
			componentScenario.Spec.Contexts = []v1beta2.TestContext{{Name: "component", Description: "Component"}}
			componentSampleScenario := integrationTestScenario.DeepCopy()
			componentSampleScenario.Spec.Contexts = []v1beta2.TestContext{{Name: "component_component-sample", Description: "Component component-sample"}}
			componentSample2Scenario := integrationTestScenario.DeepCopy()
			componentSample2Scenario.Spec.Contexts = []v1beta2.TestContext{{Name: "component_component-sample-2", Description: "Component component-sample-2"}}
			pullRequestScenario := integrationTestScenario.DeepCopy()
			pullRequestScenario.Spec.Contexts = []v1beta2.TestContext{{Name: "pull_request", Description: "Pull Request"}}
			pushScenario := integrationTestScenario.DeepCopy()
			pushScenario.Spec.Contexts = []v1beta2.TestContext{{Name: "push", Description: "Component"}}
			groupScenario := integrationTestScenario.DeepCopy()
			groupScenario.Spec.Contexts = []v1beta2.TestContext{{Name: "group", Description: "PR Group Testing"}}
			overrideScenario := integrationTestScenario.DeepCopy()
			overrideScenario.Spec.Contexts = []v1beta2.TestContext{{Name: "override", Description: "Override Snapshot testing"}}
			componentAndGroupScenario := integrationTestScenario.DeepCopy()
			componentAndGroupScenario.Spec.Contexts = []v1beta2.TestContext{{Name: "group"}, {Name: "component"}}
			unsupportedScenario := integrationTestScenario.DeepCopy()
			unsupportedScenario.Spec.Contexts = []v1beta2.TestContext{{Name: "n/a"}}

			allScenarios := []v1beta2.IntegrationTestScenario{*integrationTestScenario, *applicationScenario,
				*componentScenario, *componentSampleScenario, *componentSample2Scenario, *pullRequestScenario,
				*pushScenario, *groupScenario, *componentAndGroupScenario, *unsupportedScenario}

			It("Returns only the scenarios matching the context for a given kind of Snapshot", func() {
				// A component Snapshot for a push event referencing the component-sample
				filteredScenarios := gitops.FilterIntegrationTestScenariosWithContext(&allScenarios, hasSnapshot)
				Expect(*filteredScenarios).To(HaveLen(6))

				// A component Snapshot for pull request event referencing the component-sample
				hasSnapshot.Labels[gitops.PipelineAsCodeEventTypeLabel] = gitops.PipelineAsCodePullRequestType
				hasSnapshot.Labels[gitops.PipelineAsCodePullRequestAnnotation] = "1"
				filteredScenarios = gitops.FilterIntegrationTestScenariosWithContext(&allScenarios, hasSnapshot)
				Expect(*filteredScenarios).To(HaveLen(6))

				// A group Snapshot for pull request event referencing component-sample-2
				hasSnapshot.Labels[gitops.SnapshotComponentLabel] = "component-sample-2"
				filteredScenarios = gitops.FilterIntegrationTestScenariosWithContext(&allScenarios, hasSnapshot)
				Expect(*filteredScenarios).To(HaveLen(6))

				// A group Snapshot for pull request event for a PR group
				hasSnapshot.Labels[gitops.SnapshotTypeLabel] = "group"
				hasSnapshot.Labels[gitops.SnapshotComponentLabel] = ""
				filteredScenarios = gitops.FilterIntegrationTestScenariosWithContext(&allScenarios, hasSnapshot)
				Expect(*filteredScenarios).To(HaveLen(5))

				// An override Snapshot
				hasSnapshot.Labels[gitops.SnapshotTypeLabel] = "override"
				filteredScenarios = gitops.FilterIntegrationTestScenariosWithContext(&allScenarios, hasSnapshot)
				Expect(*filteredScenarios).To(HaveLen(3))
			})

			It("Testing annotating snapshot", func() {
				hasSnapshot.Labels[gitops.PipelineAsCodeEventTypeLabel] = gitops.PipelineAsCodePullRequestType
				componentSnapshotInfos := []gitops.ComponentSnapshotInfo{
					{
						Component:        "com1",
						Snapshot:         "snapshot1",
						BuildPipelineRun: "buildPLR1",
						Namespace:        "default",
					},
					{
						Component:        "com2",
						Snapshot:         "snapshot2",
						BuildPipelineRun: "buildPLR2",
						Namespace:        "default",
					},
				}
				snapshot, err := gitops.SetAnnotationAndLabelForGroupSnapshot(hasSnapshot, hasSnapshot, componentSnapshotInfos)
				Expect(err).ToNot(HaveOccurred())
				Expect(componentSnapshotInfos).To(HaveLen(2))
				Expect(snapshot.Labels[gitops.SnapshotTypeLabel]).To(Equal("group"))
				Expect(gitops.IsSnapshotCreatedByPACPushEvent(snapshot)).To(BeFalse())

			})

			It("writes new-style metadata for a group Snapshot from a new-style component Snapshot", func() {
				componentSnapshot := &applicationapiv1alpha1.Snapshot{
					TypeMeta: metav1.TypeMeta{APIVersion: "konflux-ci.dev/v1alpha1", Kind: "Snapshot"},
					ObjectMeta: metav1.ObjectMeta{
						Labels: map[string]string{
							keys.PAC("event-type").New:    gitops.PipelineAsCodePullRequestType,
							keys.Test("pr-group-sha").New: "group-hash",
						},
						Annotations: map[string]string{
							keys.Test("pr-group").New: "group-name",
						},
					},
					Spec: applicationapiv1alpha1.SnapshotSpec{ComponentGroup: "component-group"},
				}
				groupSnapshot := &applicationapiv1alpha1.Snapshot{}

				result, err := gitops.SetAnnotationAndLabelForGroupSnapshot(groupSnapshot, componentSnapshot, nil)
				Expect(err).NotTo(HaveOccurred())
				Expect(result.Labels).To(HaveKeyWithValue(keys.Test("type").New, gitops.SnapshotGroupType))
				Expect(result.Labels).To(HaveKeyWithValue(keys.PAC("event-type").New, gitops.PipelineAsCodePullRequestType))
				Expect(result.Labels).To(HaveKeyWithValue(keys.Test("pr-group-sha").New, "group-hash"))
				Expect(result.Labels).To(HaveKeyWithValue(keys.ComponentGroupName().New, "component-group"))
				Expect(result.Labels).NotTo(HaveKey(keys.Test("type").Old))
				Expect(result.Labels).NotTo(HaveKey(keys.PAC("event-type").Old))
				Expect(result.Labels).NotTo(HaveKey(keys.Test("pr-group-sha").Old))
				Expect(result.Labels).NotTo(HaveKey(keys.ComponentGroupName().Old))
				Expect(result.Annotations).To(HaveKeyWithValue(keys.Test("pr-group").New, "group-name"))
				Expect(result.Annotations).NotTo(HaveKey(keys.Test("pr-group").Old))
				Expect(result.Annotations).To(HaveKey(keys.Test("group-test-info").New))
				Expect(result.Annotations).NotTo(HaveKey(keys.Test("group-test-info").Old))
			})

			It("Testing detecting if the snapshot is created by a PaC push event", func() {
				snapshot := hasSnapshot.DeepCopy()
				snapshot.Labels = make(map[string]string)
				snapshot.Annotations = make(map[string]string)

				// If the Snapshot is manually created and has no PaC annotations or labels, we consider it a push-type
				Expect(gitops.IsSnapshotCreatedByPACPushEvent(snapshot)).To(BeTrue())

				// If the Snapshot is the group type, we consider it as a pull request type
				snapshot.Labels[gitops.SnapshotTypeLabel] = "group"
				Expect(gitops.IsSnapshotCreatedByPACPushEvent(snapshot)).To(BeFalse())

				// If the snapshot has the push event type for both gitHub and gitLab, we consider it a push-type
				snapshot.Labels = make(map[string]string)
				snapshot.Labels[gitops.PipelineAsCodeEventTypeLabel] = gitops.PipelineAsCodePushType
				Expect(gitops.IsSnapshotCreatedByPACPushEvent(snapshot)).To(BeTrue())
				snapshot.Labels[gitops.PipelineAsCodeEventTypeLabel] = gitops.PipelineAsCodeGLPushType
				Expect(gitops.IsSnapshotCreatedByPACPushEvent(snapshot)).To(BeTrue())
				// We disregard the pull request number label if the event type is `push`
				snapshot.Labels[gitops.PipelineAsCodePullRequestAnnotation] = "12"
				Expect(gitops.IsSnapshotCreatedByPACPushEvent(snapshot)).To(BeTrue())

				// We consider the merge queue snapshot with the `push` event type to be the pull request type
				// This is because merge queues are triggered by pushing to a temporary branch
				snapshot.Labels = make(map[string]string)
				snapshot.Labels[gitops.PipelineAsCodeEventTypeLabel] = gitops.PipelineAsCodePushType
				snapshot.Annotations[gitops.PipelineAsCodeSourceBranchAnnotation] = "gh-readonly-queue/main/pr-2987-bda9b312bf224a6b5fb1e7ed6ae76dd9e6b1b75b"
				Expect(gitops.IsSnapshotCreatedByPACPushEvent(snapshot)).To(BeFalse())
				snapshot.Annotations[gitops.PipelineAsCodeSourceBranchAnnotation] = "refs/heads/gh-readonly-queue/main/pr-7-54e7d2bfec0e0570915f5770c890407c714e6139"
				Expect(gitops.IsSnapshotCreatedByPACPushEvent(snapshot)).To(BeFalse())
			})

			It("should treat commit-comment Snapshots as push even with a pull-request label", func() {
				tempSnapshot := hasSnapshot.DeepCopy()
				tempSnapshot.Labels[gitops.PipelineAsCodeEventTypeLabel] = "test-comment"
				tempSnapshot.Labels[gitops.PipelineAsCodePullRequestLabel] = "42"
				tempSnapshot.Annotations[gitops.PipelineAsCodeSourceBranchAnnotation] = "main"
				tempSnapshot.Annotations[gitops.PipelineAsCodeTargetBranchAnnotation] = "main"
				Expect(gitops.IsSnapshotCreatedByPACPushEvent(tempSnapshot)).To(BeTrue())
			})
			It("should not treat treat PR-comment Snapshots as push", func() {
				tempSnapshot := hasSnapshot.DeepCopy()
				tempSnapshot.Labels[gitops.PipelineAsCodeEventTypeLabel] = "test-comment"
				tempSnapshot.Labels[gitops.PipelineAsCodePullRequestLabel] = "42"
				tempSnapshot.Annotations[gitops.PipelineAsCodeSourceBranchAnnotation] = "feature"
				tempSnapshot.Annotations[gitops.PipelineAsCodeTargetBranchAnnotation] = "main"
				Expect(gitops.IsSnapshotCreatedByPACPushEvent(tempSnapshot)).To(BeFalse())
			})
			It("should treat tag commit-comment Snapshots as push", func() {
				tempSnapshot := hasSnapshot.DeepCopy()
				tempSnapshot.Labels[gitops.PipelineAsCodeEventTypeLabel] = "retest-all-comment"
				tempSnapshot.Labels[gitops.PipelineAsCodePullRequestLabel] = "7"
				tempSnapshot.Annotations[gitops.PipelineAsCodeSourceBranchAnnotation] = "refs/tags/v1.0.0"
				tempSnapshot.Annotations[gitops.PipelineAsCodeTargetBranchAnnotation] = "refs/tags/v1.0.0"
				Expect(gitops.IsSnapshotCreatedByPACPushEvent(tempSnapshot)).To(BeTrue())
			})
			It("should not treat ok-to-test as push-style even if branches match", func() {
				tempSnapshot := hasSnapshot.DeepCopy()
				tempSnapshot.Labels[gitops.PipelineAsCodeEventTypeLabel] = "ok-to-test-comment"
				tempSnapshot.Labels[gitops.PipelineAsCodePullRequestLabel] = "42"
				tempSnapshot.Annotations[gitops.PipelineAsCodeSourceBranchAnnotation] = "main"
				tempSnapshot.Annotations[gitops.PipelineAsCodeTargetBranchAnnotation] = "main"
				Expect(gitops.IsSnapshotCreatedByPACPushEvent(tempSnapshot)).To(BeFalse())
			})

			It("Testing UnmarshalJSON", func() {
				infoString := "[{\"namespace\":\"default\",\"component\":\"devfile-sample-java-springboot-basic-8969\",\"buildPipelineRun\":\"build-plr-java-qjfxz\",\"snapshot\":\"app-8969-bbn7d\"},{\"namespace\":\"default\",\"component\":\"devfile-sample-go-basic-8969\",\"buildPipelineRun\":\"build-plr-go-jmsjq\",\"snapshot\":\"app-8969-kzq2l\"}]"
				componentSnapshotInfos, err := gitops.UnmarshalJSON([]byte(infoString))
				Expect(err).ToNot(HaveOccurred())
				Expect(componentSnapshotInfos[0].Namespace).To(Equal("default"))
				Expect(componentSnapshotInfos).To(HaveLen(2))
			})
		})
	})

	Context("Group snapshot creation tests", func() {
		When("Snapshot has snapshot type label", func() {
			expectedPRGroup := "feature1"
			expectedPRGoupSha := "feature1hash"
			BeforeEach(func() {
				hasComSnapshot1.Labels[gitops.PRGroupHashLabel] = expectedPRGoupSha
				hasComSnapshot1.Annotations[gitops.PRGroupAnnotation] = expectedPRGroup
				hasComSnapshot1.Annotations[gitops.PRGroupCreationAnnotation] = "group snapshot is created"
			})

			It("make sure pr group annotation/label can be found in group", func() {
				prGroupSha, prGroup := gitops.GetPRGroup(hasComSnapshot1)
				Expect(prGroup).To(Equal(expectedPRGroup))
				Expect(prGroupSha).To(Equal(expectedPRGoupSha))
				Expect(gitops.HasPRGroupProcessed(hasComSnapshot1)).To(BeTrue())

				hasComSnapshot1.Annotations[gitops.PRGroupCreationAnnotation] = "a new build PLR component-sample-on-pull-request-jhctk is running for component component-sample, waiting for it to create a new group Snapshot for PR group test-branch"
				Expect(gitops.HasPRGroupProcessed(hasComSnapshot1)).To(BeFalse())
			})

			It("Can find the correct snapshotComponent for the given component name", func() {
				FoundSnapshotComponent := gitops.FindMatchingSnapshotComponent(hasComSnapshot1, hasComp.Name, "")
				Expect(FoundSnapshotComponent.Name).To(Equal(hasComp.Name))
			})

			It("Can find the correct snapshotComponent for the given component name with component version1", func() {
				FoundSnapshotComponentWithVersion := gitops.FindMatchingSnapshotComponent(hasComSnapshot4, hasComp.Name, "v1")
				Expect(FoundSnapshotComponentWithVersion.Name).To(Equal(hasComp.Name))
				Expect(FoundSnapshotComponentWithVersion.Version).To(Equal("v1"))
			})

			It("Can find the correct snapshotComponent for the given component name with component version2", func() {
				FoundSnapshotComponentWithVersion := gitops.FindMatchingSnapshotComponent(hasComSnapshot4, hasComp.Name, "v2")
				Expect(FoundSnapshotComponentWithVersion.Name).To(Equal(hasComp.Name))
				Expect(FoundSnapshotComponentWithVersion.Version).To(Equal("v2"))
			})

			It("Can sort the snapshots according to annotation test.appstudio.openshift.io/pipelinerunstarttime", func() {
				snapshots := []applicationapiv1alpha1.Snapshot{*hasComSnapshot1, *hasComSnapshot2, *hasComSnapshot3}
				sortedSnapshots := gitops.SortSnapshots(snapshots)
				Expect(sortedSnapshots[0].Name).To(Equal(hasComSnapshot3.Name))
				snapshots = []applicationapiv1alpha1.Snapshot{*hasComSnapshot2, *hasComSnapshot1, *hasComSnapshot3}
				sortedSnapshots = gitops.SortSnapshots(snapshots)
				Expect(sortedSnapshots[0].Name).To(Equal(hasComSnapshot3.Name))
			})

			It("Can sort the snapshots according to its creation time when it is not component so there is not annotation test.appstudio.openshift.io/pipelinerunstarttime", func() {
				// CreationTimestamp new>old: 1>2>3
				hasComSnapshot1.CreationTimestamp = metav1.NewTime(time.Now().Add(time.Hour * 2))
				hasComSnapshot2.CreationTimestamp = metav1.NewTime(time.Now().Add(time.Hour * 1))
				hasComSnapshot3.CreationTimestamp = metav1.NewTime(time.Now())
				Expect(metadata.DeleteAnnotation(hasComSnapshot1, gitops.BuildPipelineRunStartTime)).To(Succeed())
				Expect(metadata.DeleteAnnotation(hasComSnapshot2, gitops.BuildPipelineRunStartTime)).To(Succeed())
				Expect(metadata.DeleteAnnotation(hasComSnapshot3, gitops.BuildPipelineRunStartTime)).To(Succeed())
				snapshots := []applicationapiv1alpha1.Snapshot{*hasComSnapshot1, *hasComSnapshot2, *hasComSnapshot3}
				sortedSnapshots := gitops.SortSnapshots(snapshots)
				Expect(sortedSnapshots[0].Name).To(Equal(hasComSnapshot1.Name))
				snapshots = []applicationapiv1alpha1.Snapshot{*hasComSnapshot2, *hasComSnapshot1, *hasComSnapshot3}
				sortedSnapshots = gitops.SortSnapshots(snapshots)
				Expect(sortedSnapshots[0].Name).To(Equal(hasComSnapshot1.Name))
			})

			It("Can notify all component snapshots group snapshot creation status", func() {
				Expect(metadata.HasAnnotation(hasComSnapshot2, gitops.PRGroupCreationAnnotation)).To(BeFalse())
				Expect(metadata.HasAnnotation(hasComSnapshot3, gitops.PRGroupCreationAnnotation)).To(BeFalse())
				componentSnapshotInfos := []gitops.ComponentSnapshotInfo{
					{
						Namespace:         "default",
						Component:         hasComSnapshot2Name,
						BuildPipelineRun:  "plr2",
						Snapshot:          hasComSnapshot2.Name,
						RepoUrl:           SampleRepoLink,
						PullRequestNumber: "1",
					},
					{
						Namespace:         "default",
						Component:         hasComSnapshot1Name,
						BuildPipelineRun:  "plr3",
						Snapshot:          hasComSnapshot3.Name,
						RepoUrl:           SampleRepoLink,
						PullRequestNumber: "1",
					},
				}
				err := gitops.NotifyComponentSnapshotsInGroupSnapshot(ctx, k8sClient, componentSnapshotInfos, "group snapshot created")

				Eventually(func() bool {
					_ = k8sClient.Get(ctx, types.NamespacedName{
						Name:      hasComSnapshot2.Name,
						Namespace: namespace,
					}, hasComSnapshot2)
					return metadata.HasAnnotationWithValue(hasComSnapshot2, gitops.PRGroupCreationAnnotation, "group snapshot created")
				}, time.Second*10).Should(BeTrue())
				Eventually(func() bool {
					_ = k8sClient.Get(ctx, types.NamespacedName{
						Name:      hasComSnapshot3.Name,
						Namespace: namespace,
					}, hasComSnapshot3)
					return metadata.HasAnnotationWithValue(hasComSnapshot3, gitops.PRGroupCreationAnnotation, "group snapshot created")
				}, time.Second*10).Should(BeTrue())
				Expect(err).ShouldNot(HaveOccurred())
			})

			It("Can return correct source repo owner for snapshot", func() {
				sourceRepoOwner := gitops.GetSourceRepoOwnerFromSnapshot(hasSnapshot)
				Expect(sourceRepoOwner).To(Equal(""))
				Expect(metadata.SetAnnotation(hasSnapshot, gitops.PipelineAsCodeGitSourceURLAnnotation, "https://github.com/devfile-sample/devfile-sample-go-basic")).To(Succeed())
				sourceRepoOwner = gitops.GetSourceRepoOwnerFromSnapshot(hasSnapshot)
				Expect(sourceRepoOwner).To(Equal("devfile-sample"))
			})

			It("Can copy snapshot labels and annotations", func() {
				buildPipelineRun := &tektonv1.PipelineRun{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "pipelinerun-build-sample",
						Namespace: "default",
						Labels: map[string]string{
							"pipelines.appstudio.openshift.io/type":    "build",
							"pipelines.openshift.io/used-by":           "build-cloud",
							"pipelines.openshift.io/runtime":           "nodejs",
							"pipelines.openshift.io/strategy":          "s2i",
							"appstudio.openshift.io/component":         "component-sample",
							"build.appstudio.redhat.com/target_branch": "main",
							"pipelinesascode.tekton.dev/event-type":    "pull_request",
							"pipelinesascode.tekton.dev/pull-request":  "1",
						},
						Annotations: map[string]string{
							"appstudio.redhat.com/updateComponentOnSuccess": "false",
							"pipelinesascode.tekton.dev/on-target-branch":   "[main,master]",
							"build.appstudio.openshift.io/repo":             "https://github.com/devfile-samples/devfile-sample-go-basic?rev=c713067b0e65fb3de50d1f7c457eb51c2ab0dbb0",
							"chains.tekton.dev/signed":                      "true",
							"pipelinesascode.tekton.dev/source-branch":      "sourceBranch",
							"pipelinesascode.tekton.dev/url-org":            "redhat",
						},
					},
					Spec: tektonv1.PipelineRunSpec{},
				}
				tempGroupSnapshot := &applicationapiv1alpha1.Snapshot{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "tempGroupSnapshot",
						Namespace: buildPipelineRun.Namespace,
					},
				}
				prefixes := []string{gitops.BuildPipelineRunPrefix}
				gitops.CopyTempGroupSnapshotLabelsAndAnnotations(&hasApp.ObjectMeta, tempGroupSnapshot, hasComp.Name, &buildPipelineRun.ObjectMeta, prefixes, true)
				Expect(metadata.HasLabel(tempGroupSnapshot, "pac.test.appstudio.openshift.io/event-type")).To(BeTrue())
				Expect(metadata.HasLabel(tempGroupSnapshot, "appstudio.openshift.io/component")).To(BeFalse())
			})

			It("can mark snapshot as cancelled", func() {
				Expect(gitops.MarkSnapshotAsCanceled(ctx, k8sClient, hasSnapshot, "Canceled")).Should(Succeed())
				Eventually(func() bool {
					_ = k8sClient.Get(ctx, types.NamespacedName{
						Name:      hasSnapshot.Name,
						Namespace: namespace,
					}, hasSnapshot)
					return gitops.IsSnapshotMarkedAsCanceled(hasSnapshot)
				}, time.Second*15).Should(BeTrue())
			})

			It("can prepare temp group snapshot", func() {
				tempGroupSnapshot := gitops.PrepareTempGroupSnapshot(hasApp, hasSnapshot)
				Expect(metadata.HasLabelWithValue(tempGroupSnapshot, gitops.SnapshotTypeLabel, gitops.SnapshotGroupType)).To(BeTrue())
			})
		})
	})

	Context("Comment disabled setting", func() {
		It("can determine if comments are disabled for a pac repository", func() {
			pacRepository = &pacv1alpha1.Repository{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-repo",
					Namespace: namespace,
				},
				Spec: pacv1alpha1.RepositorySpec{
					URL: SampleRepoLink,
					Settings: &pacv1alpha1.Settings{
						Gitlab: &pacv1alpha1.GitlabSettings{
							CommentStrategy: gitops.GitCommentPolicyAllDisabled,
						},
					},
				},
			}
			Expect(k8sClient.Create(ctx, pacRepository)).Should(Succeed())
			isAllCommentDisabled, err := gitops.IsAllCommentDisabledForPacRepositoryInComponent(ctx, k8sClient, hasComp)
			Expect(err).ToNot(HaveOccurred())
			Expect(isAllCommentDisabled).To(BeTrue())
			Expect(k8sClient.Delete(ctx, pacRepository)).Should(Succeed())
		})

		It("can determine if comments are disabled in component annotation", func() {
			Expect(metadata.SetAnnotation(hasComp, gitops.GitCommentPolicyAnnotation, gitops.GitCommentPolicyAllDisabled)).To(Succeed())
			isIntegrationCommentDisabled := gitops.IsIntegrationTestCommentDisabledForComponent(hasComp)
			Expect(isIntegrationCommentDisabled).To(BeTrue())
		})

		It("can determine if comments are disabled from component spec repository-settings (revised component model)", func() {
			Expect(metadata.DeleteAnnotation(hasComp, gitops.GitCommentPolicyAnnotation)).To(Succeed())
			hasComp.Spec.RepositorySettings = applicationapiv1alpha1.RepositorySettings{
				CommentStrategy: gitops.GitCommentPolicyAllDisabled,
			}
			Expect(k8sClient.Update(ctx, hasComp)).Should(Succeed())
			isCommentDisabled, err := gitops.IsCommentDisabled(ctx, k8sClient, hasComp)
			Expect(err).ToNot(HaveOccurred())
			Expect(isCommentDisabled).To(BeTrue())

			hasComp.Spec.RepositorySettings = applicationapiv1alpha1.RepositorySettings{}
			Expect(k8sClient.Update(ctx, hasComp)).Should(Succeed())
		})

		It("treats repository-settings comment-strategy as disable_all case-insensitively", func() {
			hasComp.Spec.RepositorySettings = applicationapiv1alpha1.RepositorySettings{
				CommentStrategy: "DISABLE_ALL",
			}
			Expect(k8sClient.Update(ctx, hasComp)).Should(Succeed())
			isCommentDisabled, err := gitops.IsCommentDisabled(ctx, k8sClient, hasComp)
			Expect(err).ToNot(HaveOccurred())
			Expect(isCommentDisabled).To(BeTrue())

			hasComp.Spec.RepositorySettings = applicationapiv1alpha1.RepositorySettings{}
			Expect(k8sClient.Update(ctx, hasComp)).Should(Succeed())
		})

		It("can determine if comments are not disabled in pac repository or component annotation", func() {
			Expect(metadata.DeleteAnnotation(hasComp, gitops.GitCommentPolicyAnnotation)).To(Succeed())
			isCommentDisabled, err := gitops.IsCommentDisabled(ctx, k8sClient, hasComp)
			Expect(err).ToNot(HaveOccurred())
			Expect(isCommentDisabled).To(BeFalse())
		})
	})

	Context("Can check if two snapshot have the same git source and mr/pr", func() {
		BeforeEach(func() {
			hasSnapshot.Labels[gitops.PipelineAsCodePullRequestAnnotation] = "1"
			hasSnapshot.Annotations[gitops.PipelineAsCodeRepoUrlAnnotation] = "https://example.com/repo"
			hasComSnapshot1.Labels[gitops.PipelineAsCodePullRequestAnnotation] = "1"
			hasComSnapshot1.Annotations[gitops.PipelineAsCodeRepoUrlAnnotation] = "https://example.com/repo"
		})

		It("when the same snapshot are compared", func() {
			Expect(gitops.HasSameGitSourceAndPRWithProcessedSnapshot(hasSnapshot, hasSnapshot)).To(BeTrue())
		})

		It("When two snapshots have the same git url and pull request number", func() {
			Expect(gitops.HasSameGitSourceAndPRWithProcessedSnapshot(hasSnapshot, hasComSnapshot1)).To(BeTrue())
		})

		It("when the snapshot have different git source repo url", func() {
			hasComSnapshot1.Annotations[gitops.PipelineAsCodeRepoUrlAnnotation] = "https://github.com/different/repo"
			Expect(gitops.HasSameGitSourceAndPRWithProcessedSnapshot(hasSnapshot, hasComSnapshot1)).To(BeFalse())
		})

		It("when the snapshot have different pull request number", func() {
			hasComSnapshot1.Labels[gitops.PipelineAsCodePullRequestAnnotation] = "3"
			Expect(gitops.HasSameGitSourceAndPRWithProcessedSnapshot(hasSnapshot, hasComSnapshot1)).To(BeFalse())
		})

		It("returns false when either snapshot is missing compatible metadata", func() {
			delete(hasComSnapshot1.Annotations, gitops.PipelineAsCodeRepoUrlAnnotation)
			Expect(gitops.HasSameGitSourceAndPRWithProcessedSnapshot(hasSnapshot, hasComSnapshot1)).To(BeFalse())
		})

	})

	Context("The IgnoreSupersessionAnnotation works as expected", func() {
		BeforeEach(func() {
			delete(hasSnapshot.Annotations, gitops.IgnoreSupersessionAnnotation)
		})
		It("when the snapshot does not have the IgnoreSupersessionAnnotation", func() {
			Expect(gitops.IgnoreSupersession(hasSnapshot.ObjectMeta)).To(BeFalse())
		})

		It("when the snapshot's IgnoreSupersessionAnnotation is 'false'", func() {
			hasSnapshot.Annotations[gitops.IgnoreSupersessionAnnotation] = "false"
			Expect(gitops.IgnoreSupersession(hasSnapshot.ObjectMeta)).To(BeFalse())
		})

		It("when the snapshot's IgnoreSupersessionAnnotation is 'true'", func() {
			hasSnapshot.Annotations[gitops.IgnoreSupersessionAnnotation] = "true"
			Expect(gitops.IgnoreSupersession(hasSnapshot.ObjectMeta)).To(BeTrue())
		})
	})
})

var _ = Describe("EnrichBuiltComponentSourceGitContext", func() {
	It("copies context from spec.source.git when built source context is empty", func() {
		src := &applicationapiv1alpha1.ComponentSource{
			ComponentSourceUnion: applicationapiv1alpha1.ComponentSourceUnion{
				GitSource: &applicationapiv1alpha1.GitSource{URL: "https://example.com/repo", Revision: "abc"},
			},
		}
		comp := &applicationapiv1alpha1.Component{
			Spec: applicationapiv1alpha1.ComponentSpec{
				Source: applicationapiv1alpha1.ComponentSource{
					ComponentSourceUnion: applicationapiv1alpha1.ComponentSourceUnion{
						GitSource: &applicationapiv1alpha1.GitSource{
							URL:      "https://example.com/repo",
							Revision: "abc",
							Context:  "ctx-from-cr",
						},
					},
				},
			},
		}
		gitops.EnrichBuiltComponentSourceGitContext(src, comp, "v1")
		Expect(src.GitSource.Context).To(Equal("ctx-from-cr"))
	})

	It("prefers matching spec.source.versions context over top-level git when both are set", func() {
		src := &applicationapiv1alpha1.ComponentSource{
			ComponentSourceUnion: applicationapiv1alpha1.ComponentSourceUnion{
				GitSource: &applicationapiv1alpha1.GitSource{URL: "https://example.com/repo", Revision: "abc"},
			},
		}
		comp := &applicationapiv1alpha1.Component{
			Spec: applicationapiv1alpha1.ComponentSpec{
				Source: applicationapiv1alpha1.ComponentSource{
					ComponentSourceUnion: applicationapiv1alpha1.ComponentSourceUnion{
						GitSource: &applicationapiv1alpha1.GitSource{
							URL:      "https://example.com/repo",
							Revision: "abc",
							Context:  "ctx-top-level",
						},
						Versions: []applicationapiv1alpha1.ComponentVersion{
							{Name: "v1", Revision: "main", Context: "ctx-from-version"},
						},
					},
				},
			},
		}
		gitops.EnrichBuiltComponentSourceGitContext(src, comp, "v1")
		Expect(src.GitSource.Context).To(Equal("ctx-from-version"))
	})

	It("copies context from matching spec.source.versions entry when top-level git context is empty", func() {
		src := &applicationapiv1alpha1.ComponentSource{
			ComponentSourceUnion: applicationapiv1alpha1.ComponentSourceUnion{
				GitSource: &applicationapiv1alpha1.GitSource{URL: "https://example.com/repo", Revision: "abc"},
			},
		}
		comp := &applicationapiv1alpha1.Component{
			Spec: applicationapiv1alpha1.ComponentSpec{
				Source: applicationapiv1alpha1.ComponentSource{
					ComponentSourceUnion: applicationapiv1alpha1.ComponentSourceUnion{
						GitURL: "https://example.com/repo",
						Versions: []applicationapiv1alpha1.ComponentVersion{
							{Name: "v1", Revision: "main", Context: "ctx-from-version"},
						},
					},
				},
			},
		}
		gitops.EnrichBuiltComponentSourceGitContext(src, comp, "v1")
		Expect(src.GitSource.Context).To(Equal("ctx-from-version"))
	})

	It("uses top-level spec.source.git when componentVersion is empty", func() {
		src := &applicationapiv1alpha1.ComponentSource{
			ComponentSourceUnion: applicationapiv1alpha1.ComponentSourceUnion{
				GitSource: &applicationapiv1alpha1.GitSource{URL: "https://example.com/repo", Revision: "abc"},
			},
		}
		comp := &applicationapiv1alpha1.Component{
			Spec: applicationapiv1alpha1.ComponentSpec{
				Source: applicationapiv1alpha1.ComponentSource{
					ComponentSourceUnion: applicationapiv1alpha1.ComponentSourceUnion{
						GitSource: &applicationapiv1alpha1.GitSource{
							URL:      "https://example.com/repo",
							Revision: "abc",
							Context:  "ctx-from-cr",
						},
						Versions: []applicationapiv1alpha1.ComponentVersion{
							{Name: "v1", Revision: "main", Context: "ctx-from-version"},
						},
					},
				},
			},
		}
		gitops.EnrichBuiltComponentSourceGitContext(src, comp, "")
		Expect(src.GitSource.Context).To(Equal("ctx-from-cr"))
	})

	It("does not overwrite non-empty context", func() {
		src := &applicationapiv1alpha1.ComponentSource{
			ComponentSourceUnion: applicationapiv1alpha1.ComponentSourceUnion{
				GitSource: &applicationapiv1alpha1.GitSource{URL: "u", Revision: "r", Context: "already-set"},
			},
		}
		comp := &applicationapiv1alpha1.Component{
			Spec: applicationapiv1alpha1.ComponentSpec{
				Source: applicationapiv1alpha1.ComponentSource{
					ComponentSourceUnion: applicationapiv1alpha1.ComponentSourceUnion{
						GitSource: &applicationapiv1alpha1.GitSource{URL: "u", Revision: "r", Context: "other"},
					},
				},
			},
		}
		gitops.EnrichBuiltComponentSourceGitContext(src, comp, "v1")
		Expect(src.GitSource.Context).To(Equal("already-set"))
	})
})

var _ = Describe("BuildResultAnnotationKey", func() {
	It("lowercases and replaces underscores with hyphens", func() {
		Expect(gitops.BuildResultAnnotationKey("SHOULD_RELEASE")).To(Equal("test.appstudio.openshift.io/result-should-release"))
	})

	It("handles result names with hyphens", func() {
		Expect(gitops.BuildResultAnnotationKey("CHAINS-GIT_URL")).To(Equal("test.appstudio.openshift.io/result-chains-git-url"))
	})
})

var _ = Describe("CopyBuildPipelineRunResultsToSnapshot", func() {
	var (
		pipelineRun *tektonv1.PipelineRun
		snapshot    *applicationapiv1alpha1.Snapshot
	)

	BeforeEach(func() {
		pipelineRun = &tektonv1.PipelineRun{
			Status: tektonv1.PipelineRunStatus{
				PipelineRunStatusFields: tektonv1.PipelineRunStatusFields{
					Results: []tektonv1.PipelineRunResult{
						{
							Name:  "IMAGE_URL",
							Value: *tektonv1.NewStructuredValues("quay.io/test/image"),
						},
						{
							Name:  "IMAGE_DIGEST",
							Value: *tektonv1.NewStructuredValues("sha256:abc123"),
						},
						{
							Name:  "CHAINS-GIT_URL",
							Value: *tektonv1.NewStructuredValues("https://github.com/org/repo"),
						},
						{
							Name:  "SHOULD_RELEASE",
							Value: *tektonv1.NewStructuredValues("false"),
						},
					},
				},
			},
		}
		snapshot = &applicationapiv1alpha1.Snapshot{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-snapshot",
				Namespace: "default",
			},
		}
	})

	It("copies all string results as annotations", func() {
		gitops.CopyBuildPipelineRunResultsToSnapshot(pipelineRun, snapshot)
		Expect(snapshot.Annotations).To(HaveKeyWithValue("test.appstudio.openshift.io/result-image-url", "quay.io/test/image"))
		Expect(snapshot.Annotations).To(HaveKeyWithValue("test.appstudio.openshift.io/result-image-digest", "sha256:abc123"))
		Expect(snapshot.Annotations).To(HaveKeyWithValue("test.appstudio.openshift.io/result-chains-git-url", "https://github.com/org/repo"))
		Expect(snapshot.Annotations).To(HaveKeyWithValue("test.appstudio.openshift.io/result-should-release", "false"))
	})

	It("skips results with empty StringVal", func() {
		pipelineRun.Status.Results = append(pipelineRun.Status.Results, tektonv1.PipelineRunResult{
			Name:  "EMPTY_RESULT",
			Value: *tektonv1.NewStructuredValues(""),
		})
		gitops.CopyBuildPipelineRunResultsToSnapshot(pipelineRun, snapshot)
		Expect(snapshot.Annotations).NotTo(HaveKey("test.appstudio.openshift.io/result-empty-result"))
	})

	It("preserves existing annotations", func() {
		snapshot.Annotations = map[string]string{"existing-key": "existing-value"}
		gitops.CopyBuildPipelineRunResultsToSnapshot(pipelineRun, snapshot)
		Expect(snapshot.Annotations).To(HaveKeyWithValue("existing-key", "existing-value"))
		Expect(snapshot.Annotations).To(HaveKey("test.appstudio.openshift.io/result-image-url"))
	})
})

var _ = Describe("CopySnapshotLabelsAndAnnotations", func() {
	DescribeTable("copies metadata using the source style",
		func(style keys.Style, styleName string) {
			keyForStyle := func(pair keys.Pair) string {
				key, err := pair.Key(style)
				Expect(err).NotTo(HaveOccurred())
				return key
			}

			buildPrefix := keys.PrefixForStyle(keys.PrefixBuildOld, style)
			testPrefix := keys.PrefixForStyle(keys.PrefixTestOld, style)
			releasePrefix := keys.PrefixForStyle(keys.PrefixRelease, style)
			pacPrefix := keys.PrefixForStyle(keys.PrefixPAC, style)
			customPrefix := keys.PrefixCustom
			if style == keys.StyleNew {
				customPrefix = keys.PrefixCustomNew
			}

			source := &metav1.ObjectMeta{
				Labels: map[string]string{
					keyForStyle(keys.PipelineType()):        "build",
					keyForStyle(keys.BuildComponent()):      "component",
					buildPrefix + "/target_branch":          styleName + "-branch",
					testPrefix + "/scenario":                styleName + "-scenario",
					releasePrefix + "/auto-release":         "true",
					"pipelinesascode.tekton.dev/event-type": "pull_request",
					customPrefix + "/example":               "custom",
				},
				Annotations: map[string]string{
					buildPrefix + "/repo":                         styleName + "-repo",
					testPrefix + "/metadata":                      styleName + "-metadata",
					releasePrefix + "/reason":                     styleName + "-release",
					"pipelinesascode.tekton.dev/on-target-branch": "[main]",
					customPrefix + "/annotation":                  "custom-annotation",
				},
			}
			snapshot := &applicationapiv1alpha1.Snapshot{}
			prefixes := []string{keys.PrefixBuildOld, keys.PrefixTestOld, keys.PrefixCustom, keys.PrefixRelease}

			gitops.CopySnapshotLabelsAndAnnotations(&metav1.ObjectMeta{Name: "owner"}, snapshot, "component", source, prefixes, false)

			Expect(snapshot.Labels).To(HaveKeyWithValue(buildPrefix+"/target_branch", styleName+"-branch"))
			Expect(snapshot.Labels).To(HaveKeyWithValue(testPrefix+"/scenario", styleName+"-scenario"))
			Expect(snapshot.Labels).To(HaveKeyWithValue(releasePrefix+"/auto-release", "true"))
			Expect(snapshot.Labels).To(HaveKeyWithValue(pacPrefix+"/event-type", "pull_request"))
			Expect(snapshot.Labels).To(HaveKeyWithValue(customPrefix+"/example", "custom"))
			Expect(snapshot.Annotations).To(HaveKeyWithValue(buildPrefix+"/repo", styleName+"-repo"))
			Expect(snapshot.Annotations).To(HaveKeyWithValue(testPrefix+"/metadata", styleName+"-metadata"))
			Expect(snapshot.Annotations).To(HaveKeyWithValue(releasePrefix+"/reason", styleName+"-release"))
			Expect(snapshot.Annotations).To(HaveKeyWithValue(pacPrefix+"/on-target-branch", "[main]"))
			Expect(snapshot.Annotations).To(HaveKeyWithValue(customPrefix+"/annotation", "custom-annotation"))
			Expect(snapshot.Labels).To(HaveKeyWithValue(keyForStyle(keys.BuildComponent()), "component"))
			Expect(snapshot.Labels).To(HaveKeyWithValue(keyForStyle(keys.Test("type")), gitops.SnapshotComponentType))
			Expect(snapshot.Labels).To(HaveKeyWithValue(keyForStyle(keys.ComponentGroupName()), "owner"))
		},
		Entry("old-style source", keys.StyleOld, "old"),
		Entry("new-style source", keys.StyleNew, "new"),
	)
})

var _ = Describe("CopyTempGroupSnapshotLabelsAndAnnotations", func() {
	DescribeTable("copies metadata using the source style",
		func(style keys.Style, styleName string, objectIsApplication bool) {
			keyForStyle := func(pair keys.Pair, requestedStyle keys.Style) string {
				key, err := pair.Key(requestedStyle)
				Expect(err).NotTo(HaveOccurred())
				return key
			}
			buildPrefix := keys.PrefixForStyle(keys.PrefixBuildOld, style)
			pacPrefix := keys.PrefixForStyle(keys.PrefixPAC, style)
			customPrefix := keys.PrefixCustom
			if style == keys.StyleNew {
				customPrefix = keys.PrefixCustomNew
			}
			oppositeStyle := keys.StyleOld
			if style == keys.StyleOld {
				oppositeStyle = keys.StyleNew
			}

			source := &metav1.ObjectMeta{
				Labels: map[string]string{
					keyForStyle(keys.PipelineType(), style):   "build",
					keyForStyle(keys.BuildComponent(), style): "component",
					buildPrefix + "/target_branch":            styleName + "-branch",
					customPrefix + "/workload":                styleName + "-workload",
					"pipelinesascode.tekton.dev/event-type":   "pull_request",
					"pipelinesascode.tekton.dev/pull-request": "1",
				},
				Annotations: map[string]string{
					buildPrefix + "/repo":                         styleName + "-repo",
					customPrefix + "/metadata":                    styleName + "-metadata",
					"pipelinesascode.tekton.dev/on-target-branch": "[main]",
				},
			}
			snapshot := &applicationapiv1alpha1.Snapshot{}
			gitops.CopyTempGroupSnapshotLabelsAndAnnotations(
				&metav1.ObjectMeta{Name: "owner"},
				snapshot,
				"component",
				source,
				[]string{keys.PrefixBuildOld, keys.PrefixCustom},
				objectIsApplication,
			)

			Expect(snapshot.Labels).To(HaveKeyWithValue(keyForStyle(keys.Test("type"), style), gitops.SnapshotGroupType))
			Expect(snapshot.Labels).NotTo(HaveKey(keyForStyle(keys.Test("type"), oppositeStyle)))
			Expect(snapshot.Labels).To(HaveKeyWithValue(buildPrefix+"/target_branch", styleName+"-branch"))
			Expect(snapshot.Annotations).To(HaveKeyWithValue(buildPrefix+"/repo", styleName+"-repo"))
			Expect(snapshot.Labels).To(HaveKeyWithValue(customPrefix+"/workload", styleName+"-workload"))
			Expect(snapshot.Annotations).To(HaveKeyWithValue(customPrefix+"/metadata", styleName+"-metadata"))
			Expect(snapshot.Labels).To(HaveKeyWithValue(pacPrefix+"/event-type", "pull_request"))
			Expect(snapshot.Annotations).To(HaveKeyWithValue(pacPrefix+"/on-target-branch", "[main]"))
			Expect(snapshot.Labels).NotTo(HaveKey(keys.PrefixForStyle(keys.PrefixBuildOld, oppositeStyle) + "/target_branch"))
			Expect(snapshot.Labels).NotTo(HaveKey(keys.PrefixForStyle(keys.PrefixPAC, oppositeStyle) + "/event-type"))

			if objectIsApplication {
				Expect(snapshot.Labels).To(HaveKeyWithValue(gitops.ApplicationNameLabel, "owner"))
				Expect(snapshot.Labels).NotTo(HaveKey(gitops.ComponentGroupNameLabel))
			} else {
				Expect(snapshot.Labels).To(HaveKeyWithValue(keyForStyle(keys.ComponentGroupName(), style), "owner"))
				Expect(snapshot.Labels).NotTo(HaveKey(keyForStyle(keys.ComponentGroupName(), oppositeStyle)))
				Expect(snapshot.Labels).NotTo(HaveKey(gitops.ApplicationNameLabel))
			}
		},
		Entry("old-style Application", keys.StyleOld, "old", true),
		Entry("new-style Application", keys.StyleNew, "new", true),
		Entry("old-style ComponentGroup", keys.StyleOld, "old", false),
		Entry("new-style ComponentGroup", keys.StyleNew, "new", false),
	)
})

var _ = Describe("AppStudio workload labels on Snapshots", func() {
	DescribeTable("propagates labels while retaining the owning resource identity",
		func(application, group bool) {
			source := &metav1.ObjectMeta{
				Labels: map[string]string{
					"appstudio.openshift.io/example":             "value",
					"appstudio.openshift.io/application":         "untrusted",
					"appstudio.openshift.io/component-group":     "untrusted",
					"appstudio.openshift.io/component":           "untrusted",
					"appstudio.openshift.io/snapshot":            "untrusted",
					"appstudio.openshift.io/service":             "untrusted",
					"appstudio.openshift.io/build-pipelinerun":   "untrusted",
					"appstudio.openshift.io.example.com/example": "unrelated",
				},
				Annotations: map[string]string{"appstudio.openshift.io/example": "annotation"},
			}
			owner := &metav1.ObjectMeta{Name: "owner"}
			snapshot := &applicationapiv1alpha1.Snapshot{}
			prefixes := []string{gitops.BuildPipelineRunPrefix}
			if group {
				gitops.CopyTempGroupSnapshotLabelsAndAnnotations(owner, snapshot, "component", source, prefixes, application)
				Expect(snapshot.Labels).NotTo(HaveKey(gitops.SnapshotComponentLabel))
			} else {
				// The temporary component path already requests this prefix for annotations.
				prefixes = append(prefixes, gitops.AppstudioLabelPrefix)
				gitops.CopySnapshotLabelsAndAnnotations(owner, snapshot, "component", source, prefixes, application)
				Expect(snapshot.Labels).To(HaveKeyWithValue(gitops.SnapshotComponentLabel, "component"))
			}
			Expect(snapshot.Labels).To(HaveKeyWithValue("appstudio.openshift.io/example", "value"))
			Expect(snapshot.Labels).NotTo(HaveKey("appstudio.openshift.io.example.com/example"))
			for _, name := range []string{"snapshot", "service", "build-pipelinerun"} {
				Expect(snapshot.Labels).NotTo(HaveKey("appstudio.openshift.io/" + name))
			}
			if application {
				Expect(snapshot.Labels).To(HaveKeyWithValue(gitops.ApplicationNameLabel, "owner"))
				Expect(snapshot.Labels).NotTo(HaveKey(gitops.ComponentGroupNameLabel))
			} else {
				Expect(snapshot.Labels).To(HaveKeyWithValue(gitops.ComponentGroupNameLabel, "owner"))
				Expect(snapshot.Labels).NotTo(HaveKey(gitops.ApplicationNameLabel))
			}
			if group {
				Expect(snapshot.Annotations).NotTo(HaveKey("appstudio.openshift.io/example"))
			}
		},
		Entry("Application component Snapshot", true, false),
		Entry("ComponentGroup component Snapshot", false, false),
		Entry("Application group Snapshot", true, true),
		Entry("ComponentGroup group Snapshot", false, true),
	)
	It("carries workload labels from the triggering component Snapshot to a group Snapshot", func() {
		component := &applicationapiv1alpha1.Snapshot{
			ObjectMeta: metav1.ObjectMeta{
				Labels: map[string]string{"appstudio.openshift.io/example": "value", gitops.SnapshotComponentLabel: "component"},
			},
			Spec: applicationapiv1alpha1.SnapshotSpec{Application: "owner"},
		}
		group, err := gitops.SetAnnotationAndLabelForGroupSnapshot(&applicationapiv1alpha1.Snapshot{}, component, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(group.Labels).To(HaveKeyWithValue("appstudio.openshift.io/example", "value"))
		Expect(group.Labels).To(HaveKeyWithValue(gitops.ApplicationNameLabel, "owner"))
		Expect(group.Labels).NotTo(HaveKey(gitops.SnapshotComponentLabel))
	})
})

var _ = Describe("PatchSnapshotStatus and PatchSnapshot apiGroup routing", func() {
	const testCondition = "AppStudioTestSucceeded"

	Describe("PatchSnapshotStatus", func() {
		It("routes the status patch to the konflux-ci.dev kind for a konflux snapshot", func() {
			konfluxSnapshot := &konfluxapiv1alpha1.Snapshot{
				ObjectMeta: metav1.ObjectMeta{Name: "konflux-status-snapshot", Namespace: "default"},
				Spec:       konfluxapiv1alpha1.SnapshotSpec{ComponentGroup: "component-group"},
			}
			Expect(k8sClient.Create(ctx, konfluxSnapshot)).Should(Succeed())
			defer func() { Expect(k8sClient.Delete(ctx, konfluxSnapshot)).Should(Succeed()) }()

			// The loader hands us a canonical Snapshot tagged with the konflux-ci.dev origin.
			before := &applicationapiv1alpha1.Snapshot{
				TypeMeta:   metav1.TypeMeta{APIVersion: "konflux-ci.dev/v1alpha1", Kind: "Snapshot"},
				ObjectMeta: *konfluxSnapshot.ObjectMeta.DeepCopy(),
			}
			after := before.DeepCopy()
			meta.SetStatusCondition(&after.Status.Conditions, metav1.Condition{
				Type: testCondition, Status: metav1.ConditionTrue, Reason: "Passed", Message: "ok",
			})

			Expect(gitops.PatchSnapshotStatus(ctx, k8sClient, before, after)).To(Succeed())
			// after is updated in place with the server's resourceVersion.
			Expect(after.ResourceVersion).NotTo(BeEmpty())

			// The write must have been routed to the konflux-ci.dev object (read via the cached
			// manager client, so allow for cache propagation).
			Eventually(func() bool {
				fetched := &konfluxapiv1alpha1.Snapshot{}
				if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(konfluxSnapshot), fetched); err != nil {
					return false
				}
				return meta.IsStatusConditionTrue(fetched.Status.Conditions, testCondition)
			}, time.Second*10).Should(BeTrue())
		})

		It("routes the status patch to the appstudio.redhat.com kind for a canonical snapshot", func() {
			appSnapshot := &applicationapiv1alpha1.Snapshot{
				ObjectMeta: metav1.ObjectMeta{Name: "appstudio-status-snapshot", Namespace: "default"},
				Spec:       applicationapiv1alpha1.SnapshotSpec{Application: "application-sample"},
			}
			Expect(k8sClient.Create(ctx, appSnapshot)).Should(Succeed())
			defer func() { Expect(k8sClient.Delete(ctx, appSnapshot)).Should(Succeed()) }()

			before := appSnapshot.DeepCopy()
			after := before.DeepCopy()
			meta.SetStatusCondition(&after.Status.Conditions, metav1.Condition{
				Type: testCondition, Status: metav1.ConditionTrue, Reason: "Passed", Message: "ok",
			})

			Expect(gitops.PatchSnapshotStatus(ctx, k8sClient, before, after)).To(Succeed())

			Eventually(func() bool {
				fetched := &applicationapiv1alpha1.Snapshot{}
				if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(appSnapshot), fetched); err != nil {
					return false
				}
				return meta.IsStatusConditionTrue(fetched.Status.Conditions, testCondition)
			}, time.Second*10).Should(BeTrue())
		})

		It("returns an error when the konflux-ci.dev snapshot does not exist", func() {
			before := &applicationapiv1alpha1.Snapshot{
				TypeMeta:   metav1.TypeMeta{APIVersion: "konflux-ci.dev/v1alpha1", Kind: "Snapshot"},
				ObjectMeta: metav1.ObjectMeta{Name: "missing-konflux-snapshot", Namespace: "default"},
			}
			after := before.DeepCopy()
			meta.SetStatusCondition(&after.Status.Conditions, metav1.Condition{
				Type: testCondition, Status: metav1.ConditionTrue, Reason: "Passed", Message: "ok",
			})
			err := gitops.PatchSnapshotStatus(ctx, k8sClient, before, after)
			Expect(err).To(HaveOccurred())
			Expect(errors.IsNotFound(err)).To(BeTrue())
		})
	})

	Describe("PatchSnapshot", func() {
		It("routes the metadata patch to the konflux-ci.dev kind for a konflux snapshot", func() {
			konfluxSnapshot := &konfluxapiv1alpha1.Snapshot{
				ObjectMeta: metav1.ObjectMeta{Name: "konflux-meta-snapshot", Namespace: "default"},
				Spec:       konfluxapiv1alpha1.SnapshotSpec{ComponentGroup: "component-group"},
			}
			Expect(k8sClient.Create(ctx, konfluxSnapshot)).Should(Succeed())
			defer func() { Expect(k8sClient.Delete(ctx, konfluxSnapshot)).Should(Succeed()) }()

			before := &applicationapiv1alpha1.Snapshot{
				TypeMeta:   metav1.TypeMeta{APIVersion: "konflux-ci.dev/v1alpha1", Kind: "Snapshot"},
				ObjectMeta: *konfluxSnapshot.ObjectMeta.DeepCopy(),
			}
			after := before.DeepCopy()
			after.Labels = map[string]string{"example.konflux-ci.dev/test": "value"}

			Expect(gitops.PatchSnapshot(ctx, k8sClient, before, after)).To(Succeed())
			Expect(after.ResourceVersion).NotTo(BeEmpty())

			Eventually(func() map[string]string {
				fetched := &konfluxapiv1alpha1.Snapshot{}
				if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(konfluxSnapshot), fetched); err != nil {
					return nil
				}
				return fetched.Labels
			}, time.Second*10).Should(HaveKeyWithValue("example.konflux-ci.dev/test", "value"))
		})

		It("returns an error when the konflux-ci.dev snapshot does not exist", func() {
			before := &applicationapiv1alpha1.Snapshot{
				TypeMeta:   metav1.TypeMeta{APIVersion: "konflux-ci.dev/v1alpha1", Kind: "Snapshot"},
				ObjectMeta: metav1.ObjectMeta{Name: "missing-konflux-meta-snapshot", Namespace: "default"},
			}
			after := before.DeepCopy()
			after.Labels = map[string]string{"example.konflux-ci.dev/test": "value"}
			err := gitops.PatchSnapshot(ctx, k8sClient, before, after)
			Expect(err).To(HaveOccurred())
			Expect(errors.IsNotFound(err)).To(BeTrue())
		})
	})
})
