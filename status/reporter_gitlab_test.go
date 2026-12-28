/*
Copyright 2024 Red Hat Inc.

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

package status_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"time"

	"github.com/go-logr/logr"
	applicationapiv1alpha1 "github.com/konflux-ci/application-api/api/v1alpha1"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	pacv1alpha1 "github.com/openshift-pipelines/pipelines-as-code/pkg/apis/pipelinesascode/v1alpha1"
	"github.com/tonglil/buflogr"
	gitlab "gitlab.com/gitlab-org/api/client-go/v2"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/konflux-ci/integration-service/gitops"
	"github.com/konflux-ci/integration-service/pkg/integrationteststatus"
	"github.com/konflux-ci/integration-service/pkg/keys"
	"github.com/konflux-ci/integration-service/status"
)

var _ = Describe("GitLabReporter", func() {

	const (
		repoUrl                = "https://gitlab.com/example/example"
		digest                 = "12a4a35ccd08194595179815e4646c3a6c08bb77"
		sourceProjectID        = "123"
		targetProjectID        = "456"
		mergeRequest           = "45"
		mergeRequestPipelineID = "1"
	)

	var (
		hasSnapshot   *applicationapiv1alpha1.Snapshot
		mockK8sClient *MockK8sClient
		buf           bytes.Buffer
		log           logr.Logger
	)

	BeforeEach(func() {
		log = buflogr.NewWithBuffer(&buf)

		hasSnapshot = &applicationapiv1alpha1.Snapshot{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "snapshot-sample",
				Namespace: "default",
				Labels: map[string]string{
					"test.appstudio.openshift.io/type":               "component",
					"appstudio.openshift.io/component":               "component-sample",
					"build.appstudio.redhat.com/pipeline":            "enterprise-contract",
					"pac.test.appstudio.openshift.io/url-org":        "devfile-sample",
					"pac.test.appstudio.openshift.io/url-repository": "devfile-sample-go-basic",
					"pac.test.appstudio.openshift.io/sha":            "12a4a35ccd08194595179815e4646c3a6c08bb77",
					"pac.test.appstudio.openshift.io/event-type":     "Merge Request",
				},
				Annotations: map[string]string{
					"build.appstudio.redhat.com/commit_sha":             digest,
					"pac.test.appstudio.openshift.io/sha":               digest,
					"appstudio.redhat.com/updateComponentOnSuccess":     "false",
					"pac.test.appstudio.openshift.io/git-provider":      "gitlab",
					"pac.test.appstudio.openshift.io/repo-url":          repoUrl,
					"pac.test.appstudio.openshift.io/target-project-id": targetProjectID,
					"pac.test.appstudio.openshift.io/source-project-id": sourceProjectID,
					"pac.test.appstudio.openshift.io/pull-request":      mergeRequest,
				},
			},
			Spec: applicationapiv1alpha1.SnapshotSpec{
				Application: "application-sample",
				Components: []applicationapiv1alpha1.SnapshotComponent{
					{
						Name:           "component-sample",
						ContainerImage: "sample_image",
						Source: applicationapiv1alpha1.ComponentSource{
							ComponentSourceUnion: applicationapiv1alpha1.ComponentSourceUnion{
								GitSource: &applicationapiv1alpha1.GitSource{
									Revision: "sample_revision",
								},
							},
						},
					},
				},
			},
		}

	})

	It("Reporter can return name uninitialized", func() {
		reporter := status.NewGitLabReporter(log, mockK8sClient)
		Expect(reporter.GetReporterName()).To(Equal("GitlabReporter"))
	})

	It("can detect if gitlab reporter should be used", func() {
		reporter := status.NewGitLabReporter(log, mockK8sClient)
		hasSnapshot.Annotations["pac.test.appstudio.openshift.io/git-provider"] = "gitlab"
		Expect(reporter.Detect(hasSnapshot)).To(BeTrue())

		hasSnapshot.Annotations["pac.test.appstudio.openshift.io/git-provider"] = "not-gitlab"
		Expect(reporter.Detect(hasSnapshot)).To(BeFalse())

		hasSnapshot.Labels["pac.test.appstudio.openshift.io/git-provider"] = "gitlab"
		Expect(reporter.Detect(hasSnapshot)).To(BeTrue())

		hasSnapshot.Labels["pac.test.appstudio.openshift.io/git-provider"] = "not-gitlab"
		Expect(reporter.Detect(hasSnapshot)).To(BeFalse())

		delete(hasSnapshot.Annotations, "pac.test.appstudio.openshift.io/git-provider")
		delete(hasSnapshot.Labels, "pac.test.appstudio.openshift.io/git-provider")
		hasSnapshot.Annotations[keys.PAC("git-provider").New] = "gitlab"
		Expect(reporter.Detect(hasSnapshot)).To(BeTrue())
	})

	Context("when provided Gitlab webhook integration credentials", func() {

		var (
			secretData    map[string][]byte
			repo          pacv1alpha1.Repository
			reporter      *status.GitLabReporter
			defaultAPIURL = "/api/v4"
			mux           *http.ServeMux
			server        *httptest.Server
		)

		BeforeEach(func() {
			mux = http.NewServeMux()
			apiHandler := http.NewServeMux()
			apiHandler.Handle(defaultAPIURL+"/", http.StripPrefix(defaultAPIURL, mux))

			// server is a test HTTP server used to provide mock API responses
			server = httptest.NewServer(apiHandler)

			// mock URL with httptest server URL
			hasSnapshot.Annotations[gitops.PipelineAsCodeRepoURLAnnotation] = server.URL

			repo = pacv1alpha1.Repository{
				Spec: pacv1alpha1.RepositorySpec{
					URL: server.URL, // mocked URL
					GitProvider: &pacv1alpha1.GitProvider{
						Secret: &pacv1alpha1.Secret{
							Name: "example-secret-name",
							Key:  "example-token",
						},
					},
				},
			}

			mockK8sClient = &MockK8sClient{
				getInterceptor: func(key client.ObjectKey, obj client.Object) {
					if secret, ok := obj.(*v1.Secret); ok {
						secret.Data = secretData
					}
				},
				listInterceptor: func(list client.ObjectList) {
					if repoList, ok := list.(*pacv1alpha1.RepositoryList); ok {
						repoList.Items = []pacv1alpha1.Repository{repo}
					}
				},
			}

			secretData = map[string][]byte{
				"example-token": []byte("example-personal-access-token"),
			}

			reporter = status.NewGitLabReporter(log, mockK8sClient)

			statusCode, err := reporter.Initialize(context.TODO(), hasSnapshot)
			Expect(err).To(Succeed())
			Expect(statusCode).To(Equal(http.StatusOK))

		})

		AfterEach(func() {
			server.Close()
		})

		DescribeTable("test handling of missing labels/annotations", func(missingKey string, isLabel bool) {
			if isLabel {
				delete(hasSnapshot.Labels, missingKey)
			} else {
				delete(hasSnapshot.Annotations, missingKey)
			}
			statusCode, err := reporter.Initialize(context.TODO(), hasSnapshot)
			Expect(err).ToNot(Succeed())
			Expect(statusCode).To(Equal(0))
		},
			Entry("Missing repo_url", gitops.PipelineAsCodeRepoURLAnnotation, false),
			Entry("Missing SHA", gitops.PipelineAsCodeSHALabel, true),
			Entry("Missing target project ID", gitops.PipelineAsCodeTargetProjectIDAnnotation, false),
			Entry("Missing source project ID", gitops.PipelineAsCodeSourceProjectIDAnnotation, false),
		)

		It("returns error when pull-request annotation is missing for non-push event", func() {
			delete(hasSnapshot.Annotations, gitops.PipelineAsCodePullRequestAnnotation)
			// Add pull-request as a label so IsSnapshotCreatedByPACPushEvent returns false
			hasSnapshot.Labels[gitops.PipelineAsCodePullRequestAnnotation] = "45"
			statusCode, err := reporter.Initialize(context.TODO(), hasSnapshot)
			Expect(err).To(HaveOccurred())
			Expect(statusCode).To(Equal(0))
			Expect(err.Error()).To(ContainSubstring("pull-request annotation not found"))
		})

		It("returns error when target project ID is not a valid integer", func() {
			hasSnapshot.Annotations[gitops.PipelineAsCodeTargetProjectIDAnnotation] = "not-a-number"
			statusCode, err := reporter.Initialize(context.TODO(), hasSnapshot)
			Expect(err).To(HaveOccurred())
			Expect(statusCode).To(Equal(0))
			Expect(err.Error()).To(ContainSubstring("failed to convert project ID"))
		})

		It("returns error when source project ID is not a valid integer", func() {
			hasSnapshot.Annotations[gitops.PipelineAsCodeSourceProjectIDAnnotation] = "not-a-number"
			statusCode, err := reporter.Initialize(context.TODO(), hasSnapshot)
			Expect(err).To(HaveOccurred())
			Expect(statusCode).To(Equal(0))
			Expect(err.Error()).To(ContainSubstring("failed to convert project ID"))
		})

		It("returns error when merge request number is not a valid integer for non-push event", func() {
			hasSnapshot.Annotations[gitops.PipelineAsCodePullRequestAnnotation] = "not-a-number"
			// Add pull-request as a label so IsSnapshotCreatedByPACPushEvent returns false
			hasSnapshot.Labels[gitops.PipelineAsCodePullRequestAnnotation] = "not-a-number"
			statusCode, err := reporter.Initialize(context.TODO(), hasSnapshot)
			Expect(err).To(HaveOccurred())
			Expect(statusCode).To(Equal(0))
			Expect(err.Error()).To(ContainSubstring("failed to convert merge request number"))
		})

		It("creates a commit status for snapshot with correct textual data", func() {

			summary := "Integration test for component component-sample snapshot snapshot-sample and scenario scenario1 failed"

			muxCommitStatusPost(mux, sourceProjectID, digest, summary)
			pipelines := []*gitlab.Pipeline{{ID: 101, SHA: digest, Status: "success"}}
			muxMergeRequestPipelineGet(mux, targetProjectID, pipelines)

			statusCode, err := reporter.ReportStatus(
				context.TODO(),
				status.TestReport{
					FullName:     "fullname/scenario1",
					ScenarioName: "scenario1",
					Status:       integrationteststatus.IntegrationTestStatusEnvironmentProvisionError_Deprecated,
					Summary:      summary,
					Text:         "detailed text here",
				})
			Expect(err).To(Succeed())
			Expect(statusCode).To(Equal(http.StatusCreated))
		})

		It("creates a commit status for push snapshot with correct textual data without comments", func() {

			pushSnapshot := hasSnapshot.DeepCopy()
			// Removing the pull request annotation and adding the push label
			delete(pushSnapshot.Annotations, gitops.PipelineAsCodePullRequestAnnotation)
			pushSnapshot.Annotations[gitops.PipelineAsCodeEventTypeLabel] = "Push"

			pushEventReporter := status.NewGitLabReporter(log, mockK8sClient)

			statusCode, err := pushEventReporter.Initialize(context.TODO(), pushSnapshot)
			Expect(err).To(Succeed())
			Expect(statusCode).To(Equal(http.StatusOK))

			summary := "Integration test for component component-sample snapshot snapshot-sample and scenario scenario1 failed"

			muxCommitStatusPost(mux, sourceProjectID, digest, summary)
			muxMergeRequestPipelineGet(mux, targetProjectID, []*gitlab.Pipeline{{}})
			muxMergeRequestPipelineGet(mux, sourceProjectID, []*gitlab.Pipeline{{}})

			statusCode, err = pushEventReporter.ReportStatus(
				context.TODO(),
				status.TestReport{
					FullName:     "fullname/scenario1",
					ScenarioName: "scenario1",
					Status:       integrationteststatus.IntegrationTestStatusEnvironmentProvisionError_Deprecated,
					Summary:      summary,
					Text:         "detailed text here",
				})
			Expect(err).To(Succeed())
			Expect(statusCode).To(Equal(http.StatusCreated))
		})

		It("creates a commit status and comment for snapshot with TargetURL in CommitStatus", func() {

			PipelineRunName := "TestPipeline"
			expectedURL := status.FormatPipelineURL(PipelineRunName, hasSnapshot.Namespace, logr.Discard())
			commentPrefix := status.GenerateTestSummaryPrefixForComponent("component-sample")

			muxCommitStatusPost(mux, sourceProjectID, digest, expectedURL)
			muxCommitStatusesGet(mux, sourceProjectID, digest, nil)
			muxMergeNotesForCreatingNote(mux, targetProjectID, mergeRequest, commentPrefix)
			muxMergeRequestPipelineGet(mux, targetProjectID, []*gitlab.Pipeline{{}})
			pipelines := []*gitlab.Pipeline{{ID: 101, SHA: digest, Status: "success"}}
			muxMergeRequestPipelineGet(mux, sourceProjectID, pipelines)

			statusCode, err := reporter.ReportStatus(
				context.TODO(),
				status.TestReport{
					FullName:            "fullname/scenario1",
					ScenarioName:        "scenario1",
					TestPipelineRunName: PipelineRunName,
					Status:              integrationteststatus.IntegrationTestStatusInProgress,
					Summary:             "summary",
					Text:                "detailed text here",
				})
			Expect(err).To(Succeed())
			Expect(statusCode).To(Equal(http.StatusCreated))
		})

		It("does not create a commit status or comment for snapshot with existing matching checkRun in running state", func() {
			summary := "Integration test for component component-sample snapshot snapshot-sample and scenario scenario1 is running"

			report := status.TestReport{
				FullName:     "fullname/scenario1",
				ScenarioName: "scenario1",
				Status:       integrationteststatus.IntegrationTestStatusInProgress,
				Summary:      summary,
				Text:         "detailed text here",
			}

			muxCommitStatusesGet(mux, sourceProjectID, digest, &report)
			muxMergeRequestPipelineGet(mux, targetProjectID, []*gitlab.Pipeline{{}})
			pipelines := []*gitlab.Pipeline{{ID: 101, SHA: digest, Status: "success"}}
			muxMergeRequestPipelineGet(mux, sourceProjectID, pipelines)

			statusCode, err := reporter.ReportStatus(context.TODO(), report)
			Expect(err).To(Succeed())
			Expect(statusCode).To(Equal(http.StatusOK))
		})

		It("can get an existing commitStatus that matches the report", func() {
			summary := "Integration test for component component-sample snapshot snapshot-sample and scenario scenario1 failed"
			report := status.TestReport{
				FullName:     "fullname/scenario1",
				ScenarioName: "scenario1",
				Status:       integrationteststatus.IntegrationTestStatusTestPassed,
				Summary:      summary,
				Text:         "detailed text here",
			}

			commitStatus := gitlab.CommitStatus{}
			commitStatus.ID = 123
			commitStatus.Name = report.FullName
			commitStatus.Status = string(gitlab.Running)
			commitStatus.Description = report.Summary

			commitStatuses := []*gitlab.CommitStatus{
				&commitStatus,
			}

			existingCommitStatus := reporter.GetExistingCommitStatus(commitStatuses, report.FullName)

			Expect(existingCommitStatus.Name).To(Equal(commitStatus.Name))
			Expect(existingCommitStatus.ID).To(Equal(commitStatus.ID))
			Expect(existingCommitStatus.Status).To(Equal(commitStatus.Status))
		})

		It("can delete mergeRequest notes that match the report then create a new comment", func() {
			reporter := status.NewGitLabReporter(log, mockK8sClient)
			_, err := reporter.Initialize(context.TODO(), hasSnapshot)
			Expect(err).To(Succeed())
			commentPrefix := status.GenerateTestSummaryPrefixForComponent("component-sample")
			commentText, _ := status.GenerateSummaryForAllScenarios(integrationteststatus.IntegrationTestStatusTestPassed, "component-sample")
			muxMergeNoteForUpdatingAndDeletingNote(mux, targetProjectID, mergeRequest)
			muxMergeNotesForListingNotes(mux, targetProjectID, mergeRequest)
			statusCode, err := reporter.UpdateStatusInComment(commentPrefix, commentText, true)
			Expect(err).To(Succeed())
			Expect(statusCode).To(Equal(http.StatusOK))
		})

		It("can create a new mergeRequest notes when there is no existing comment", func() {
			reporter := status.NewGitLabReporter(log, mockK8sClient)
			_, err := reporter.Initialize(context.TODO(), hasSnapshot)
			Expect(err).To(Succeed())
			commentPrefix := status.GenerateTestSummaryPrefixForComponent("component-sample")
			commentText, _ := status.GenerateSummaryForAllScenarios(integrationteststatus.BuildPLRInProgress, "component-sample")
			muxMergeNotesForCreatingNote(mux, targetProjectID, mergeRequest, commentPrefix)
			statusCode, err := reporter.UpdateStatusInComment(commentPrefix, commentText, true)
			Expect(err).To(Succeed())
			Expect(statusCode).To(Equal(http.StatusCreated))
		})
	})
	Context("when testing retry behavior", func() {
		var (
			secretData    map[string][]byte
			repo          pacv1alpha1.Repository
			reporter      *status.GitLabReporter
			defaultAPIURL = "/api/v4"
			mux           *http.ServeMux
			server        *httptest.Server
			savedBackoff  wait.Backoff
		)

		BeforeEach(func() {
			buf.Reset()

			savedBackoff = status.GetReporterRetryBackoff()
			status.SetReporterRetryBackoff(wait.Backoff{
				Steps:    3,
				Duration: 1 * time.Millisecond,
				Factor:   1.0,
				Jitter:   0.0,
			})

			mux = http.NewServeMux()
			apiHandler := http.NewServeMux()
			apiHandler.Handle(defaultAPIURL+"/", http.StripPrefix(defaultAPIURL, mux))
			server = httptest.NewServer(apiHandler)

			hasSnapshot.Annotations[gitops.PipelineAsCodeRepoURLAnnotation] = server.URL

			repo = pacv1alpha1.Repository{
				Spec: pacv1alpha1.RepositorySpec{
					URL: server.URL,
					GitProvider: &pacv1alpha1.GitProvider{
						Secret: &pacv1alpha1.Secret{
							Name: "example-secret-name",
							Key:  "example-token",
						},
					},
				},
			}

			secretData = map[string][]byte{
				"example-token": []byte("example-personal-access-token"),
			}

			mockK8sClient = &MockK8sClient{
				getInterceptor: func(key client.ObjectKey, obj client.Object) {
					if secret, ok := obj.(*v1.Secret); ok {
						secret.Data = secretData
					}
				},
				listInterceptor: func(list client.ObjectList) {
					if repoList, ok := list.(*pacv1alpha1.RepositoryList); ok {
						repoList.Items = []pacv1alpha1.Repository{repo}
					}
				},
			}

			reporter = status.NewGitLabReporter(log, mockK8sClient)
			statusCode, err := reporter.Initialize(context.TODO(), hasSnapshot)
			Expect(err).To(Succeed())
			Expect(statusCode).To(Equal(http.StatusOK))
		})

		AfterEach(func() {
			server.Close()
			status.SetReporterRetryBackoff(savedBackoff)
		})

		// Note: GitLab Go client has internal retryablehttp that retries on >= 500,
		// so we use 409 (not in the unrecoverable list) to test our retry.OnError logic
		// without interference from the client's internal retries.
		It("retries on recoverable error and succeeds on retry", func() {
			var sourceCallCount int32
			muxMergeRequestPipelineGet(mux, targetProjectID, []*gitlab.Pipeline{{}})
			pipelines := []*gitlab.Pipeline{{ID: 101, SHA: digest, Status: "success"}}
			muxMergeRequestPipelineGet(mux, sourceProjectID, pipelines)

			sourcePath := fmt.Sprintf("/projects/%s/statuses/%s", sourceProjectID, digest)
			mux.HandleFunc(sourcePath, func(rw http.ResponseWriter, r *http.Request) {
				call := atomic.AddInt32(&sourceCallCount, 1)
				if call == 1 {
					rw.WriteHeader(http.StatusConflict)
					fmt.Fprintf(rw, `{"error": "conflict"}`)
					return
				}
				rw.WriteHeader(http.StatusCreated)
				fmt.Fprintf(rw, `{"id": 1, "status": "success"}`)
			})

			targetPath := fmt.Sprintf("/projects/%s/statuses/%s", targetProjectID, digest)
			mux.HandleFunc(targetPath, func(rw http.ResponseWriter, r *http.Request) {
				rw.WriteHeader(http.StatusConflict)
				fmt.Fprintf(rw, `{"error": "conflict"}`)
			})

			statusCode, err := reporter.ReportStatus(context.TODO(), status.TestReport{
				FullName:     "fullname/scenario1",
				ScenarioName: "scenario1",
				Status:       integrationteststatus.IntegrationTestStatusTestPassed,
				Summary:      "test passed",
			})

			Expect(err).To(Succeed())
			Expect(statusCode).To(Equal(http.StatusCreated))
			Expect(atomic.LoadInt32(&sourceCallCount)).To(BeNumerically("==", 2))
			Expect(buf.String()).To(ContainSubstring("retrying to set gitlab commit status after transient error"))
		})

		It("does not retry on 401 Unauthorized", func() {
			var sourceCallCount int32
			muxMergeRequestPipelineGet(mux, targetProjectID, []*gitlab.Pipeline{{}})
			pipelines := []*gitlab.Pipeline{{ID: 101, SHA: digest, Status: "success"}}
			muxMergeRequestPipelineGet(mux, sourceProjectID, pipelines)

			sourcePath := fmt.Sprintf("/projects/%s/statuses/%s", sourceProjectID, digest)
			mux.HandleFunc(sourcePath, func(rw http.ResponseWriter, r *http.Request) {
				atomic.AddInt32(&sourceCallCount, 1)
				rw.WriteHeader(http.StatusUnauthorized)
				fmt.Fprintf(rw, `{"error": "unauthorized"}`)
			})

			targetPath := fmt.Sprintf("/projects/%s/statuses/%s", targetProjectID, digest)
			mux.HandleFunc(targetPath, func(rw http.ResponseWriter, r *http.Request) {
				rw.WriteHeader(http.StatusUnauthorized)
				fmt.Fprintf(rw, `{"error": "unauthorized"}`)
			})

			statusCode, err := reporter.ReportStatus(context.TODO(), status.TestReport{
				FullName:     "fullname/scenario1",
				ScenarioName: "scenario1",
				Status:       integrationteststatus.IntegrationTestStatusTestPassed,
				Summary:      "test passed",
			})

			Expect(err).To(HaveOccurred())
			Expect(statusCode).To(Equal(http.StatusUnauthorized))
			Expect(atomic.LoadInt32(&sourceCallCount)).To(BeNumerically("==", 1))
		})

		It("does not retry on 403 Forbidden", func() {
			var sourceCallCount int32
			muxMergeRequestPipelineGet(mux, targetProjectID, []*gitlab.Pipeline{{}})
			pipelines := []*gitlab.Pipeline{{ID: 101, SHA: digest, Status: "success"}}
			muxMergeRequestPipelineGet(mux, sourceProjectID, pipelines)

			sourcePath := fmt.Sprintf("/projects/%s/statuses/%s", sourceProjectID, digest)
			mux.HandleFunc(sourcePath, func(rw http.ResponseWriter, r *http.Request) {
				atomic.AddInt32(&sourceCallCount, 1)
				rw.WriteHeader(http.StatusForbidden)
				fmt.Fprintf(rw, `{"error": "forbidden"}`)
			})

			targetPath := fmt.Sprintf("/projects/%s/statuses/%s", targetProjectID, digest)
			mux.HandleFunc(targetPath, func(rw http.ResponseWriter, r *http.Request) {
				rw.WriteHeader(http.StatusForbidden)
				fmt.Fprintf(rw, `{"error": "forbidden"}`)
			})

			statusCode, err := reporter.ReportStatus(context.TODO(), status.TestReport{
				FullName:     "fullname/scenario1",
				ScenarioName: "scenario1",
				Status:       integrationteststatus.IntegrationTestStatusTestPassed,
				Summary:      "test passed",
			})

			Expect(err).To(HaveOccurred())
			Expect(statusCode).To(Equal(http.StatusForbidden))
			Expect(atomic.LoadInt32(&sourceCallCount)).To(BeNumerically("==", 1))
		})

		It("does not retry and returns OK on :run from :running target project error", func() {
			var targetCallCount int32
			// Use TestPassed (-> Success state) to avoid the commit-statuses GET that
			// happens for Running/Pending states, keeping the mock simple.
			muxMergeRequestPipelineGet(mux, targetProjectID, []*gitlab.Pipeline{{}})
			muxMergeRequestPipelineGet(mux, sourceProjectID, []*gitlab.Pipeline{{}})

			targetPath := fmt.Sprintf("/projects/%s/statuses/%s", targetProjectID, digest)
			mux.HandleFunc(targetPath, func(rw http.ResponseWriter, r *http.Request) {
				atomic.AddInt32(&targetCallCount, 1)
				rw.WriteHeader(http.StatusBadRequest)
				fmt.Fprintf(rw, `{"message":"Cannot transition status via :run from :running"}`)
			})

			statusCode, err := reporter.ReportStatus(context.TODO(), status.TestReport{
				FullName:     "fullname/scenario1",
				ScenarioName: "scenario1",
				Status:       integrationteststatus.IntegrationTestStatusTestPassed,
				Summary:      "passed",
			})

			Expect(err).To(Succeed())
			Expect(statusCode).To(Equal(http.StatusOK))
			Expect(atomic.LoadInt32(&targetCallCount)).To(BeNumerically("==", 1))
			Expect(buf.String()).To(ContainSubstring("Ignoring redundant commit status transition on target project"))
		})

		It("does not retry and returns OK on :enqueue from :pending source project error", func() {
			var sourceCallCount int32
			// Use TestPassed (-> Success state) to avoid the commit-statuses GET that
			// happens for Running/Pending states, keeping the mock simple.
			muxMergeRequestPipelineGet(mux, targetProjectID, []*gitlab.Pipeline{{}})
			muxMergeRequestPipelineGet(mux, sourceProjectID, []*gitlab.Pipeline{{}})

			targetPath := fmt.Sprintf("/projects/%s/statuses/%s", targetProjectID, digest)
			mux.HandleFunc(targetPath, func(rw http.ResponseWriter, r *http.Request) {
				rw.WriteHeader(http.StatusConflict)
				fmt.Fprintf(rw, `{"error": "conflict"}`)
			})

			sourcePath := fmt.Sprintf("/projects/%s/statuses/%s", sourceProjectID, digest)
			mux.HandleFunc(sourcePath, func(rw http.ResponseWriter, r *http.Request) {
				atomic.AddInt32(&sourceCallCount, 1)
				rw.WriteHeader(http.StatusBadRequest)
				fmt.Fprintf(rw, `{"message":"Cannot transition status via :enqueue from :pending"}`)
			})

			statusCode, err := reporter.ReportStatus(context.TODO(), status.TestReport{
				FullName:     "fullname/scenario1",
				ScenarioName: "scenario1",
				Status:       integrationteststatus.IntegrationTestStatusTestPassed,
				Summary:      "passed",
			})

			Expect(err).To(Succeed())
			Expect(statusCode).To(Equal(http.StatusOK))
			Expect(atomic.LoadInt32(&sourceCallCount)).To(BeNumerically("==", 1))
			Expect(buf.String()).To(ContainSubstring("Ignoring redundant commit status transition on source project"))
		})

		It("exhausts all retries on persistent recoverable errors", func() {
			var sourceCallCount int32
			muxMergeRequestPipelineGet(mux, targetProjectID, []*gitlab.Pipeline{{}})
			pipelines := []*gitlab.Pipeline{{ID: 101, SHA: digest, Status: "success"}}
			muxMergeRequestPipelineGet(mux, sourceProjectID, pipelines)

			sourcePath := fmt.Sprintf("/projects/%s/statuses/%s", sourceProjectID, digest)
			mux.HandleFunc(sourcePath, func(rw http.ResponseWriter, r *http.Request) {
				atomic.AddInt32(&sourceCallCount, 1)
				rw.WriteHeader(http.StatusConflict)
				fmt.Fprintf(rw, `{"error": "conflict"}`)
			})

			targetPath := fmt.Sprintf("/projects/%s/statuses/%s", targetProjectID, digest)
			mux.HandleFunc(targetPath, func(rw http.ResponseWriter, r *http.Request) {
				rw.WriteHeader(http.StatusConflict)
				fmt.Fprintf(rw, `{"error": "conflict"}`)
			})

			statusCode, err := reporter.ReportStatus(context.TODO(), status.TestReport{
				FullName:     "fullname/scenario1",
				ScenarioName: "scenario1",
				Status:       integrationteststatus.IntegrationTestStatusTestPassed,
				Summary:      "test passed",
			})

			Expect(err).To(HaveOccurred())
			Expect(statusCode).To(Equal(http.StatusConflict))
			Expect(atomic.LoadInt32(&sourceCallCount)).To(BeNumerically("==", 3))
			Expect(buf.String()).To(ContainSubstring("failed to set gitlab commit status after all retries"))
		})
	})

	Describe("ReportConsolidatedStatus", func() {
		var (
			secretData    map[string][]byte
			repo          pacv1alpha1.Repository
			reporter      *status.GitLabReporter
			defaultAPIURL = "/api/v4"
			mux           *http.ServeMux
			server        *httptest.Server
		)

		BeforeEach(func() {
			buf.Reset()
			mux = http.NewServeMux()
			apiHandler := http.NewServeMux()
			apiHandler.Handle(defaultAPIURL+"/", http.StripPrefix(defaultAPIURL, mux))
			server = httptest.NewServer(apiHandler)
			hasSnapshot.Annotations[gitops.PipelineAsCodeRepoURLAnnotation] = server.URL

			repo = pacv1alpha1.Repository{
				Spec: pacv1alpha1.RepositorySpec{
					URL: server.URL,
					GitProvider: &pacv1alpha1.GitProvider{
						Secret: &pacv1alpha1.Secret{
							Name: "example-secret-name",
							Key:  "example-token",
						},
					},
				},
			}
			secretData = map[string][]byte{"example-token": []byte("token")}
			mockK8sClient = &MockK8sClient{
				getInterceptor: func(key client.ObjectKey, obj client.Object) {
					if secret, ok := obj.(*v1.Secret); ok {
						secret.Data = secretData
					}
				},
				listInterceptor: func(list client.ObjectList) {
					if repoList, ok := list.(*pacv1alpha1.RepositoryList); ok {
						repoList.Items = []pacv1alpha1.Repository{repo}
					}
				},
			}
			reporter = status.NewGitLabReporter(log, mockK8sClient)
			statusCode, err := reporter.Initialize(context.TODO(), hasSnapshot)
			Expect(err).To(Succeed())
			Expect(statusCode).To(Equal(http.StatusOK))
		})

		AfterEach(func() {
			server.Close()
		})

		It("posts a single consolidated status with correct passed/total description", func() {
			var body string
			targetPath := fmt.Sprintf("/projects/%s/statuses/%s", targetProjectID, digest)
			mux.HandleFunc(targetPath, func(rw http.ResponseWriter, r *http.Request) {
				b, _ := io.ReadAll(r.Body)
				body = string(b)
				rw.WriteHeader(http.StatusCreated)
				fmt.Fprintf(rw, `{"id": 1}`)
			})

			reports := []status.TestReport{
				{ScenarioName: "s1", Status: integrationteststatus.IntegrationTestStatusTestPassed},
				{ScenarioName: "s2", Status: integrationteststatus.IntegrationTestStatusTestPassed},
				{ScenarioName: "s3", Status: integrationteststatus.IntegrationTestStatusTestFail},
			}

			statusCode, err := reporter.ReportConsolidatedStatus(context.TODO(), reports)
			Expect(err).To(Succeed())
			Expect(statusCode).To(Equal(http.StatusCreated))
			Expect(body).To(ContainSubstring("2/3 passed"))
			Expect(buf.String()).To(ContainSubstring("Created consolidated gitlab commit status"))
		})

		It("sets overall state to failed when a required scenario fails", func() {
			var body string
			targetPath := fmt.Sprintf("/projects/%s/statuses/%s", targetProjectID, digest)
			mux.HandleFunc(targetPath, func(rw http.ResponseWriter, r *http.Request) {
				b, _ := io.ReadAll(r.Body)
				body = string(b)
				rw.WriteHeader(http.StatusCreated)
				fmt.Fprintf(rw, `{"id": 1}`)
			})

			reports := []status.TestReport{
				{ScenarioName: "s1", Status: integrationteststatus.IntegrationTestStatusTestPassed},
				{ScenarioName: "s2", Status: integrationteststatus.IntegrationTestStatusTestFail, IsOptional: false},
			}

			statusCode, err := reporter.ReportConsolidatedStatus(context.TODO(), reports)
			Expect(err).To(Succeed())
			Expect(statusCode).To(Equal(http.StatusCreated))
			Expect(body).To(ContainSubstring(`"failed"`))
		})

		It("does not set overall state to failed when only optional scenarios fail", func() {
			var body string
			targetPath := fmt.Sprintf("/projects/%s/statuses/%s", targetProjectID, digest)
			mux.HandleFunc(targetPath, func(rw http.ResponseWriter, r *http.Request) {
				b, _ := io.ReadAll(r.Body)
				body = string(b)
				rw.WriteHeader(http.StatusCreated)
				fmt.Fprintf(rw, `{"id": 1}`)
			})

			reports := []status.TestReport{
				{ScenarioName: "s1", Status: integrationteststatus.IntegrationTestStatusTestPassed},
				{ScenarioName: "s2", Status: integrationteststatus.IntegrationTestStatusTestFail, IsOptional: true},
			}

			statusCode, err := reporter.ReportConsolidatedStatus(context.TODO(), reports)
			Expect(err).To(Succeed())
			Expect(statusCode).To(Equal(http.StatusCreated))
			Expect(body).NotTo(ContainSubstring(`"failed"`))
		})

		It("falls back to source project when target project fails", func() {
			var sourceCallCount int32
			targetPath := fmt.Sprintf("/projects/%s/statuses/%s", targetProjectID, digest)
			mux.HandleFunc(targetPath, func(rw http.ResponseWriter, r *http.Request) {
				rw.WriteHeader(http.StatusConflict)
				fmt.Fprintf(rw, `{"error": "conflict"}`)
			})

			sourcePath := fmt.Sprintf("/projects/%s/statuses/%s", sourceProjectID, digest)
			mux.HandleFunc(sourcePath, func(rw http.ResponseWriter, r *http.Request) {
				atomic.AddInt32(&sourceCallCount, 1)
				rw.WriteHeader(http.StatusCreated)
				fmt.Fprintf(rw, `{"id": 1}`)
			})

			reports := []status.TestReport{
				{ScenarioName: "s1", Status: integrationteststatus.IntegrationTestStatusTestPassed},
			}

			statusCode, err := reporter.ReportConsolidatedStatus(context.TODO(), reports)
			Expect(err).To(Succeed())
			Expect(statusCode).To(Equal(http.StatusCreated))
			Expect(atomic.LoadInt32(&sourceCallCount)).To(BeNumerically("==", 1))
		})

		It("sets overall state to running when Pending appears before InProgress in report slice", func() {
			var body string
			targetPath := fmt.Sprintf("/projects/%s/statuses/%s", targetProjectID, digest)
			mux.HandleFunc(targetPath, func(rw http.ResponseWriter, r *http.Request) {
				b, _ := io.ReadAll(r.Body)
				body = string(b)
				rw.WriteHeader(http.StatusCreated)
				fmt.Fprintf(rw, `{"id": 1}`)
			})

			// Pending appears before InProgress — Running must still win regardless of order
			reports := []status.TestReport{
				{ScenarioName: "s1", Status: integrationteststatus.IntegrationTestStatusPending},
				{ScenarioName: "s2", Status: integrationteststatus.IntegrationTestStatusInProgress},
			}

			statusCode, err := reporter.ReportConsolidatedStatus(context.TODO(), reports)
			Expect(err).To(Succeed())
			Expect(statusCode).To(Equal(http.StatusCreated))
			Expect(body).To(ContainSubstring(`"running"`))
		})

		It("sets overall state to running when InProgress appears before Pending in report slice", func() {
			var body string
			targetPath := fmt.Sprintf("/projects/%s/statuses/%s", targetProjectID, digest)
			mux.HandleFunc(targetPath, func(rw http.ResponseWriter, r *http.Request) {
				b, _ := io.ReadAll(r.Body)
				body = string(b)
				rw.WriteHeader(http.StatusCreated)
				fmt.Fprintf(rw, `{"id": 1}`)
			})

			// InProgress appears before Pending — Running must still win regardless of order
			reports := []status.TestReport{
				{ScenarioName: "s1", Status: integrationteststatus.IntegrationTestStatusInProgress},
				{ScenarioName: "s2", Status: integrationteststatus.IntegrationTestStatusPending},
			}

			statusCode, err := reporter.ReportConsolidatedStatus(context.TODO(), reports)
			Expect(err).To(Succeed())
			Expect(statusCode).To(Equal(http.StatusCreated))
			Expect(body).To(ContainSubstring(`"running"`))
		})

		It("keeps overall state failed when InProgress follows a required failure", func() {
			var body string
			targetPath := fmt.Sprintf("/projects/%s/statuses/%s", targetProjectID, digest)
			mux.HandleFunc(targetPath, func(rw http.ResponseWriter, r *http.Request) {
				b, _ := io.ReadAll(r.Body)
				body = string(b)
				rw.WriteHeader(http.StatusCreated)
				fmt.Fprintf(rw, `{"id": 1}`)
			})

			// The failure must come first, so that the later InProgress report has a chance to overwrite it
			reports := []status.TestReport{
				{ScenarioName: "s1", Status: integrationteststatus.IntegrationTestStatusTestFail, IsOptional: false},
				{ScenarioName: "s2", Status: integrationteststatus.IntegrationTestStatusInProgress},
				{ScenarioName: "s3", Status: integrationteststatus.IntegrationTestStatusTestPassed},
			}

			statusCode, err := reporter.ReportConsolidatedStatus(context.TODO(), reports)
			Expect(err).To(Succeed())
			Expect(statusCode).To(Equal(http.StatusCreated))
			Expect(body).To(ContainSubstring(`"failed"`))
			Expect(body).To(ContainSubstring("1/3 passed"))
		})

		It("returns error when not initialized", func() {
			uninitializedReporter := status.NewGitLabReporter(log, mockK8sClient)
			_, err := uninitializedReporter.ReportConsolidatedStatus(context.TODO(), []status.TestReport{})
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("not initialized"))
		})
	})

	Describe("Test helper functions", func() {

		DescribeTable(
			"reports correct gitlab statuses from test statuses",
			func(teststatus integrationteststatus.IntegrationTestStatus, glState gitlab.BuildStateValue) {

				state, err := status.GenerateGitlabCommitState(teststatus, false)
				Expect(err).ToNot(HaveOccurred())
				Expect(state).To(Equal(glState))
			},
			Entry("Provision error", integrationteststatus.IntegrationTestStatusEnvironmentProvisionError_Deprecated, gitlab.Failed),
			Entry("Deployment error", integrationteststatus.IntegrationTestStatusDeploymentError_Deprecated, gitlab.Failed),
			Entry("Deleted", integrationteststatus.IntegrationTestStatusDeleted, gitlab.Canceled),
			Entry("Success", integrationteststatus.IntegrationTestStatusTestPassed, gitlab.Success),
			Entry("Test failure", integrationteststatus.IntegrationTestStatusTestFail, gitlab.Failed),
			Entry("In progress", integrationteststatus.IntegrationTestStatusInProgress, gitlab.Running),
			Entry("Pending", integrationteststatus.IntegrationTestStatusPending, gitlab.Pending),
			Entry("Warning", integrationteststatus.IntegrationTestStatusTestWarning, gitlab.Success),
			Entry("Invalid", integrationteststatus.IntegrationTestStatusTestInvalid, gitlab.Failed),
			Entry("BuildPLRInProgress", integrationteststatus.BuildPLRInProgress, gitlab.Pending),
			Entry("BuildPLRFailed", integrationteststatus.BuildPLRFailed, gitlab.Canceled),
			Entry("SnapshotCreationFailed", integrationteststatus.SnapshotCreationFailed, gitlab.Canceled),
			Entry("GroupSnapshotCreationFailed", integrationteststatus.GroupSnapshotCreationFailed, gitlab.Canceled),
		)

		It("check if all integration tests statuses are supported", func() {
			for _, teststatus := range integrationteststatus.IntegrationTestStatusValues() {
				_, err := status.GenerateGitlabCommitState(teststatus, false)
				Expect(err).ToNot(HaveOccurred())
			}
		})
		DescribeTable(
			"reports correct gitlab statuses from test statuses for optional scenarios",
			func(teststatus integrationteststatus.IntegrationTestStatus, glState gitlab.BuildStateValue) {

				state, err := status.GenerateGitlabCommitState(teststatus, true)
				Expect(err).ToNot(HaveOccurred())
				Expect(state).To(Equal(glState))
			},
			Entry("Pending (optional)", integrationteststatus.IntegrationTestStatusPending, gitlab.Pending),
			Entry("BuildPLRInProgress (optional)", integrationteststatus.BuildPLRInProgress, gitlab.Pending),
			Entry("In progress (optional)", integrationteststatus.IntegrationTestStatusInProgress, gitlab.Pending),
			Entry("Provision error (optional)", integrationteststatus.IntegrationTestStatusEnvironmentProvisionError_Deprecated, gitlab.Skipped),
			Entry("Deployment error (optional)", integrationteststatus.IntegrationTestStatusDeploymentError_Deprecated, gitlab.Skipped),
			Entry("Test failure (optional)", integrationteststatus.IntegrationTestStatusTestFail, gitlab.Skipped),
			Entry("Invalid (optional)", integrationteststatus.IntegrationTestStatusTestInvalid, gitlab.Skipped),
			Entry("Deleted (optional)", integrationteststatus.IntegrationTestStatusDeleted, gitlab.Canceled),
			Entry("BuildPLRFailed (optional)", integrationteststatus.BuildPLRFailed, gitlab.Canceled),
			Entry("SnapshotCreationFailed (optional)", integrationteststatus.SnapshotCreationFailed, gitlab.Canceled),
			Entry("GroupSnapshotCreationFailed (optional)", integrationteststatus.GroupSnapshotCreationFailed, gitlab.Canceled),
			Entry("Success (optional)", integrationteststatus.IntegrationTestStatusTestPassed, gitlab.Success),
			Entry("Warning (optional)", integrationteststatus.IntegrationTestStatusTestWarning, gitlab.Success),
		)

		It("returns error for unknown status (non-optional)", func() {
			_, err := status.GenerateGitlabCommitState(integrationteststatus.IntegrationTestStatus(-1), false)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("unknown status"))
		})

		It("returns error for unknown status (optional)", func() {
			_, err := status.GenerateGitlabCommitState(integrationteststatus.IntegrationTestStatus(-1), true)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("unknown status"))
		})
	})
})

// muxCommitStatusPost mocks commit status POST request, if catchStr is non-empty POST request must contain such substring
func muxCommitStatusPost(mux *http.ServeMux, pid string, sha string, catchStr string) {
	path := fmt.Sprintf("/projects/%s/statuses/%s", pid, sha)
	mux.HandleFunc(path, func(rw http.ResponseWriter, r *http.Request) {
		bit, _ := io.ReadAll(r.Body)
		s := string(bit)
		if catchStr != "" {
			Expect(s).To(ContainSubstring(catchStr))
		}
		rw.WriteHeader(http.StatusCreated)
		fmt.Fprintf(rw, "{}")
	})
}

// muxCommitStatusesGet mocks commit statuses GET request,
// if report is non-empty GET request will return a matching commitStatus
func muxCommitStatusesGet(mux *http.ServeMux, pid string, sha string, report *status.TestReport) {
	path := fmt.Sprintf("/projects/%s/repository/commits/%s/statuses", pid, sha)
	mux.HandleFunc(path, func(rw http.ResponseWriter, r *http.Request) {
		output := "[]"
		if report != nil {
			commitStatus := gitlab.CommitStatus{
				ID:          123,
				Name:        report.FullName,
				Status:      string(gitlab.Running),
				Description: report.Summary,
			}

			jsonStatuses, _ := json.Marshal([]gitlab.CommitStatus{commitStatus})
			output = string(jsonStatuses)
		}
		fmt.Fprint(rw, output)
	})
}

// muxMergeNotes mocks merge request notes GET and POST requests, if catchStr is non-empty POST request must contain such substring
func muxMergeNotesForCreatingNote(mux *http.ServeMux, pid string, mr string, catchStr string) {
	path := fmt.Sprintf("/projects/%s/merge_requests/%s/notes", pid, mr)

	mux.HandleFunc(path, func(rw http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case "GET": // List Notes
			rw.Header().Set("Content-Type", "application/json")
			fmt.Fprint(rw, `[]`)
		case "POST": // Create Note
			bit, _ := io.ReadAll(r.Body)
			defer r.Body.Close()
			if catchStr != "" {
				Expect(string(bit)).To(ContainSubstring(catchStr))
			}
			rw.WriteHeader(http.StatusCreated) // 201
			fmt.Fprint(rw, `{"id": 1, "body": "created"}`)
		default:
			rw.WriteHeader(http.StatusMethodNotAllowed) // 405
		}
	})
}

// muxMergeNotes mocks merge request notes GET request, it will return a list of notes with the provided commentText as body
func muxMergeNotesForListingNotes(mux *http.ServeMux, pid string, mr string) {
	path := fmt.Sprintf("/projects/%s/merge_requests/%s/notes", pid, mr)

	mux.HandleFunc(path, func(rw http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case "GET": // List Notes
			rw.Header().Set("Content-Type", "application/json")
			fmt.Fprint(rw, `[
                {"id": 1, "body": "Integration test for component component-sample"},
                {"id": 2, "body": "Integration test for component component-sample"},
				{"id": 3, "body": "Integration test for component other-component"}
            ]`)
		default:
			rw.WriteHeader(http.StatusMethodNotAllowed) // 405
		}
	})
}

// muxMergeNoteForUpdatingAndDeletingNote mocks merge request note update and delete operations, for update and delete operations the path must contain note ID, if not it will return 400 bad request
func muxMergeNoteForUpdatingAndDeletingNote(mux *http.ServeMux, pid string, mr string) {
	// This function mocks both update and delete operations for merge request notes.
	path := fmt.Sprintf("/projects/%s/merge_requests/%s/notes/", pid, mr)

	mux.HandleFunc(path, func(rw http.ResponseWriter, r *http.Request) {
		if r.URL.Path == path {
			rw.WriteHeader(http.StatusBadRequest)
			return
		}

		switch r.Method {
		case "PUT": // Update Note
			rw.Header().Set("Content-Type", "application/json")
			rw.WriteHeader(http.StatusOK) // 200
			fmt.Fprint(rw, `{"id": 1, "body": "updated"}`)
		case "DELETE": // Delete Note
			rw.WriteHeader(http.StatusNoContent) // 204
		default:
			rw.WriteHeader(http.StatusMethodNotAllowed) // 405
		}
	})
}

// muxMergeRequestPipelineGet mocks sha pipeline GET request,
// if report is non-empty GET request will return matching pipelines for the provided sha
func muxMergeRequestPipelineGet(mux *http.ServeMux, pid string, pipelines []*gitlab.Pipeline) {
	path := fmt.Sprintf("/projects/%s/pipelines", pid)

	mux.HandleFunc(path, func(rw http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" {
			rw.WriteHeader(http.StatusMethodNotAllowed)
			return
		}

		querySha := r.URL.Query().Get("sha")
		var result []*gitlab.Pipeline
		if querySha != "" && pipelines != nil {
			result = pipelines
		}

		if result == nil {
			result = []*gitlab.Pipeline{}
		}

		rw.Header().Set("Content-Type", "application/json")
		rw.WriteHeader(http.StatusOK)

		jsonData, _ := json.Marshal(result)
		fmt.Fprint(rw, string(jsonData))
	})
}
