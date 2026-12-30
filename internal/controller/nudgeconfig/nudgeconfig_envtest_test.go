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

package nudgeconfig

import (
	"context"
	"errors"
	gobuild "go/build"
	"path/filepath"
	"time"

	applicationv1alpha1 "github.com/konflux-ci/application-api/api/v1alpha1"
	konfluxv1beta2 "github.com/konflux-ci/integration-service/api/konflux/v1beta2"
	"github.com/konflux-ci/integration-service/api/v1beta2"
	tektonconsts "github.com/konflux-ci/integration-service/tekton/consts"
	"github.com/konflux-ci/integration-service/tekton/nudging"
	toolkit "github.com/konflux-ci/operator-toolkit/test"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	pacv1alpha1 "github.com/openshift-pipelines/pipelines-as-code/pkg/apis/pipelinesascode/v1alpha1"
	tektonv1 "github.com/tektoncd/pipeline/pkg/apis/pipeline/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	controllerconfig "sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/metrics/server"
)

var _ = Describe("NudgeConfig controller with an API server", Ordered, func() {
	var env *envtest.Environment
	var api client.WithWatch
	var stop context.CancelFunc
	var managerDone chan error
	var restartManager func()
	var build *tektonv1.PipelineRun
	const ns = "nudge-lifecycle"
	key := client.ObjectKey{Namespace: ns, Name: v1beta2.NudgeConfigSingletonName}

	BeforeAll(func() {
		env = &envtest.Environment{CRDDirectoryPaths: []string{
			filepath.Join("..", "..", "..", "config", "crd", "bases"),
			filepath.Join(gobuild.Default.GOPATH, "pkg", "mod", toolkit.GetRelativeDependencyPath("tektoncd/pipeline"), "config", "300-crds"),
			filepath.Join(gobuild.Default.GOPATH, "pkg", "mod", toolkit.GetRelativeDependencyPath("application-api"), "config", "crd", "bases"),
			filepath.Join(gobuild.Default.GOPATH, "pkg", "mod", toolkit.GetRelativeDependencyPath("openshift-pipelines"), "config"),
		}, ErrorIfCRDPathMissing: true}
		cfg, err := env.Start()
		Expect(err).NotTo(HaveOccurred())
		scheme := runtime.NewScheme()
		Expect(corev1.AddToScheme(scheme)).To(Succeed())
		Expect(v1beta2.AddToScheme(scheme)).To(Succeed())
		Expect(konfluxv1beta2.AddToScheme(scheme)).To(Succeed())
		Expect(tektonv1.AddToScheme(scheme)).To(Succeed())
		Expect(applicationv1alpha1.AddToScheme(scheme)).To(Succeed())
		Expect(pacv1alpha1.AddToScheme(scheme)).To(Succeed())
		api, err = client.NewWithWatch(cfg, client.Options{Scheme: scheme})
		Expect(err).NotTo(HaveOccurred())
		restartManager = func() {
			skipNameValidation := true
			manager, err := ctrl.NewManager(cfg, ctrl.Options{Scheme: scheme, Metrics: server.Options{BindAddress: "0"}, Controller: controllerconfig.Controller{SkipNameValidation: &skipNameValidation}})
			Expect(err).NotTo(HaveOccurred())
			logger := logf.Log
			Expect(SetupController(manager, &logger)).To(Succeed())
			managerCtx, cancel := context.WithCancel(context.Background())
			stop = cancel
			managerDone = make(chan error, 1)
			go func() { managerDone <- manager.Start(managerCtx) }()
		}
		restartManager()
		Expect(api.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		Expect(api.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "integration-service"}})).To(Succeed())
		for _, object := range []client.Object{
			&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "registry", Namespace: ns}, Type: corev1.SecretTypeDockerConfigJson, Data: map[string][]byte{corev1.DockerConfigJsonKey: []byte(`{"auths":{"quay.io/example/source":{"username":"user","password":"secret"}}}`)}},
			&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "scm", Namespace: ns}, Type: corev1.SecretTypeBasicAuth, StringData: map[string]string{corev1.BasicAuthUsernameKey: "user", corev1.BasicAuthPasswordKey: "token"}},
			&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: tektonconsts.DefaultPipelineServiceAccount, Namespace: ns}, Secrets: []corev1.ObjectReference{{Name: "registry"}}},
			&pacv1alpha1.Repository{ObjectMeta: metav1.ObjectMeta{Name: "target-repo", Namespace: ns}, Spec: pacv1alpha1.RepositorySpec{URL: "https://gitlab.com/example/target", GitProvider: &pacv1alpha1.GitProvider{Secret: &pacv1alpha1.Secret{Name: "scm"}}}},
			&applicationv1alpha1.Component{ObjectMeta: metav1.ObjectMeta{Name: "source", Namespace: ns}, Spec: applicationv1alpha1.ComponentSpec{ContainerImage: "quay.io/example/source:latest", Source: applicationv1alpha1.ComponentSource{ComponentSourceUnion: applicationv1alpha1.ComponentSourceUnion{GitSource: &applicationv1alpha1.GitSource{URL: "https://gitlab.com/example/source", Revision: "main"}}}}},
			&applicationv1alpha1.Component{ObjectMeta: metav1.ObjectMeta{Name: "bundle", Namespace: ns}, Spec: applicationv1alpha1.ComponentSpec{Source: applicationv1alpha1.ComponentSource{ComponentSourceUnion: applicationv1alpha1.ComponentSourceUnion{GitSource: &applicationv1alpha1.GitSource{URL: "https://gitlab.com/example/target", Revision: "main"}}}}},
		} {
			Expect(api.Create(ctx, object)).To(Succeed())
		}
		build = &tektonv1.PipelineRun{ObjectMeta: metav1.ObjectMeta{Name: "source-build", Namespace: ns}, Spec: tektonv1.PipelineRunSpec{PipelineRef: &tektonv1.PipelineRef{Name: "build"}, TaskRunTemplate: tektonv1.PipelineTaskRunTemplate{ServiceAccountName: tektonconsts.DefaultPipelineServiceAccount}}}
		Expect(api.Create(ctx, build)).To(Succeed())
	})
	AfterAll(func() {
		if stop != nil {
			stop()
			Eventually(managerDone, 10*time.Second).Should(Receive(Succeed()))
		}
		if env != nil {
			Expect(env.Stop()).To(Succeed())
		}
	})
	BeforeEach(func() {
		nc := &v1beta2.NudgeConfig{ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: ns}, Spec: v1beta2.NudgeConfigSpec{TargetConfig: []v1beta2.TargetConfig{{Target: "bundle", BatchPolicy: &v1beta2.BatchPolicy{}}, {Target: "other", BatchPolicy: &v1beta2.BatchPolicy{}}}}}
		Expect(api.Create(ctx, nc)).To(Succeed())
	})
	AfterEach(func() {
		nc := &v1beta2.NudgeConfig{}
		Expect(api.Get(ctx, key, nc)).To(Succeed())
		Expect(api.Delete(ctx, nc)).To(Succeed())
		Eventually(func() bool {
			return apierrors.IsNotFound(api.Get(ctx, key, &v1beta2.NudgeConfig{}))
		}, 10*time.Second, 100*time.Millisecond).Should(BeTrue())
	})

	It("persists a blocked source and clears the condition when a later build repairs it", func() {
		nc := &v1beta2.NudgeConfig{}
		Expect(api.Get(ctx, key, nc)).To(Succeed())
		failed := &tektonv1.PipelineRun{ObjectMeta: metav1.ObjectMeta{Name: "failed-build", Namespace: ns}}
		Expect(nudging.RecordFailedBuildForBatchedNudge(ctx, api, nc, "bundle", "source", failed, "build failed")).To(Succeed())
		Eventually(func(g Gomega) {
			current := &v1beta2.NudgeConfig{}
			g.Expect(api.Get(ctx, key, current)).To(Succeed())
			g.Expect(current.Status.ActiveBatches).To(HaveLen(1))
			g.Expect(current.Status.ActiveBatches[0].Phase).To(Equal(v1beta2.BatchPhaseBlocked))
			g.Expect(current.Status.ActiveBatches[0].Failed[0].Reason).To(Equal("build failed"))
			g.Expect(meta.FindStatusCondition(current.Status.Conditions, v1beta2.NudgeConfigConditionBatchBlocked)).NotTo(BeNil())
		}, 10*time.Second, 100*time.Millisecond).Should(Succeed())
		successful := &tektonv1.PipelineRun{ObjectMeta: metav1.ObjectMeta{Name: "repaired-build", Namespace: ns}}
		Expect(nudging.RecordBuildForBatchedNudge(ctx, api, nc, "bundle", successful, &nudging.NudgeBuildResult{SourceComponentName: "source", Digest: "sha256:abc", BuiltImageRepository: "quay.io/example/source"})).To(Succeed())
		Eventually(func(g Gomega) {
			current := &v1beta2.NudgeConfig{}
			g.Expect(api.Get(ctx, key, current)).To(Succeed())
			g.Expect(current.Status.ActiveBatches).To(HaveLen(1))
			batch := current.Status.ActiveBatches[0]
			g.Expect(batch.Phase).To(Equal(v1beta2.BatchPhaseAccumulating))
			g.Expect(batch.Failed).To(BeEmpty())
			g.Expect(batch.Accumulated).To(HaveLen(1))
			g.Expect(batch.Accumulated[0].BuiltImageRepository).To(Equal("quay.io/example/source"))
			g.Expect(meta.FindStatusCondition(current.Status.Conditions, v1beta2.NudgeConfigConditionBatchBlocked)).To(BeNil())
		}, 10*time.Second, 100*time.Millisecond).Should(Succeed())
	})

	It("fails an empty partial batch when its deadline is due", func() {
		nc := &v1beta2.NudgeConfig{}
		policy := v1beta2.FailurePolicyProceedWithPartial
		Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
			if err := api.Get(ctx, key, nc); err != nil {
				return err
			}
			nc.Spec.TargetConfig[0].BatchPolicy.FailurePolicy = &policy
			return api.Update(ctx, nc)
		})).To(Succeed())
		failed := &tektonv1.PipelineRun{ObjectMeta: metav1.ObjectMeta{Name: "failed-build", Namespace: ns}}
		Expect(nudging.RecordFailedBuildForBatchedNudge(ctx, api, nc, "bundle", "source", failed, "build failed")).To(Succeed())
		Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
			current := &v1beta2.NudgeConfig{}
			if err := api.Get(ctx, key, current); err != nil {
				return err
			}
			due := metav1.NewTime(time.Now().Add(-time.Minute))
			current.Status.ActiveBatches[0].FireAt = &due
			return api.Status().Update(ctx, current)
		})).To(Succeed())
		Eventually(func(g Gomega) {
			current := &v1beta2.NudgeConfig{}
			g.Expect(api.Get(ctx, key, current)).To(Succeed())
			g.Expect(current.Status.ActiveBatches).To(HaveLen(1))
			batch := current.Status.ActiveBatches[0]
			g.Expect(batch.Phase).To(Equal(v1beta2.BatchPhaseFailed))
			g.Expect(batch.Accumulated).To(BeEmpty())
			g.Expect(batch.Failed).To(HaveLen(1))
		}, 10*time.Second, 100*time.Millisecond).Should(Succeed())
	})

	It("reports a blocked target without marking a second target blocked", func() {
		nc := &v1beta2.NudgeConfig{}
		Expect(api.Get(ctx, key, nc)).To(Succeed())
		failed := &tektonv1.PipelineRun{ObjectMeta: metav1.ObjectMeta{Name: "failed-build", Namespace: ns}}
		Expect(nudging.RecordFailedBuildForBatchedNudge(ctx, api, nc, "bundle", "source", failed, "build failed")).To(Succeed())
		success := &tektonv1.PipelineRun{ObjectMeta: metav1.ObjectMeta{Name: "other-build", Namespace: ns}}
		Expect(nudging.RecordBuildForBatchedNudge(ctx, api, nc, "other", success, &nudging.NudgeBuildResult{SourceComponentName: "other-source", Digest: "sha256:abc"})).To(Succeed())
		Eventually(func(g Gomega) {
			current := &v1beta2.NudgeConfig{}
			g.Expect(api.Get(ctx, key, current)).To(Succeed())
			g.Expect(current.Status.ActiveBatches).To(HaveLen(2))
			phases := map[string]v1beta2.BatchPhase{}
			for _, batch := range current.Status.ActiveBatches {
				phases[batch.Target] = batch.Phase
			}
			g.Expect(phases["bundle"]).To(Equal(v1beta2.BatchPhaseBlocked))
			g.Expect(phases["other"]).To(Equal(v1beta2.BatchPhaseAccumulating))
			cond := meta.FindStatusCondition(current.Status.Conditions, v1beta2.NudgeConfigConditionBatchBlocked)
			g.Expect(cond).NotTo(BeNil())
			g.Expect(cond.Message).To(ContainSubstring("bundle"))
			g.Expect(cond.Message).NotTo(ContainSubstring("other"))
		}, 10*time.Second, 100*time.Millisecond).Should(Succeed())
	})

	It("drains a blocked batch through the controller when its policy is removed", func() {
		nc := &v1beta2.NudgeConfig{}
		Expect(api.Get(ctx, key, nc)).To(Succeed())
		Expect(nudging.RecordBuildForBatchedNudge(ctx, api, nc, "bundle", build, &nudging.NudgeBuildResult{SourceComponentName: "source", Digest: "sha256:drain", BuiltImageRepository: "quay.io/example/source", BuiltImageTag: "latest"})).To(Succeed())
		failed := &tektonv1.PipelineRun{ObjectMeta: metav1.ObjectMeta{Name: "drain-failed", Namespace: ns}}
		Expect(nudging.RecordFailedBuildForBatchedNudge(ctx, api, nc, "bundle", "failed", failed, "build failed")).To(Succeed())
		Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
			current := &v1beta2.NudgeConfig{}
			if err := api.Get(ctx, key, current); err != nil {
				return err
			}
			current.Spec.TargetConfig[0].BatchPolicy = nil
			return api.Update(ctx, current)
		})).To(Succeed())
		var runName string
		Eventually(func(g Gomega) {
			current := &v1beta2.NudgeConfig{}
			g.Expect(api.Get(ctx, key, current)).To(Succeed())
			g.Expect(current.Status.ActiveBatches).To(HaveLen(1))
			batch := current.Status.ActiveBatches[0]
			g.Expect(batch.Phase).To(Equal(v1beta2.BatchPhaseFiring))
			g.Expect(batch.DrainPending).To(BeFalse())
			g.Expect(batch.Failed).To(HaveLen(1))
			runName = batch.NudgePipelineRun
			g.Expect(runName).NotTo(BeEmpty())
			delivery := &tektonv1.PipelineRun{}
			g.Expect(api.Get(ctx, client.ObjectKey{Namespace: ns, Name: runName}, delivery)).To(Succeed())
			g.Expect(delivery.Annotations[tektonconsts.NudgingDigestsAnnotation]).To(ContainSubstring("sha256:drain"))
		}, 20*time.Second, 100*time.Millisecond).Should(Succeed())
		Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
			delivery := &tektonv1.PipelineRun{}
			if err := api.Get(ctx, client.ObjectKey{Namespace: ns, Name: runName}, delivery); err != nil {
				return err
			}
			now := metav1.Now()
			delivery.Status.CompletionTime = &now
			delivery.Status.MarkSucceeded(tektonv1.PipelineRunReasonCompleted.String(), "drained")
			return api.Status().Update(ctx, delivery)
		})).To(Succeed())
		Eventually(func(g Gomega) {
			current := &v1beta2.NudgeConfig{}
			g.Expect(api.Get(ctx, key, current)).To(Succeed())
			g.Expect(current.Status.ActiveBatches).To(BeEmpty())
		}, 20*time.Second, 100*time.Millisecond).Should(Succeed())
	})

	It("creates a delivery PipelineRun and tracks it from running to success", func() {

		nc := &v1beta2.NudgeConfig{}
		Expect(api.Get(ctx, key, nc)).To(Succeed())
		Expect(nudging.RecordBuildForBatchedNudge(ctx, api, nc, "bundle", build, &nudging.NudgeBuildResult{SourceComponentName: "source", Digest: "sha256:abc", BuiltImageRepository: "quay.io/example/source", BuiltImageTag: "latest"})).To(Succeed())
		Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
			current := &v1beta2.NudgeConfig{}
			if err := api.Get(ctx, key, current); err != nil {
				return err
			}
			current.Spec.Actions = &v1beta2.Actions{ForceFire: &v1beta2.ForceFireAction{Target: "bundle"}}
			return api.Update(ctx, current)
		})).To(Succeed())
		var runName string
		Eventually(func(g Gomega) {
			current := &v1beta2.NudgeConfig{}
			g.Expect(api.Get(ctx, key, current)).To(Succeed())
			g.Expect(current.Status.ActiveBatches).To(HaveLen(1))
			batch := current.Status.ActiveBatches[0]
			g.Expect(batch.Phase).To(Equal(v1beta2.BatchPhaseFiring), "batch=%+v actions=%+v receipt=%+v conditions=%+v", batch, current.Spec.Actions, current.Status.ForceFireReceipt, current.Status.Conditions)
			runName = batch.NudgePipelineRun
			g.Expect(runName).NotTo(BeEmpty())
			delivery := &tektonv1.PipelineRun{}
			g.Expect(api.Get(ctx, client.ObjectKey{Namespace: ns, Name: runName}, delivery)).To(Succeed())
			g.Expect(delivery.Annotations[tektonconsts.NudgeBatchIDAnnotation]).To(Equal(batch.BatchID))
			g.Expect(delivery.Annotations[tektonconsts.NudgingDigestsAnnotation]).To(ContainSubstring("sha256:abc"))
			g.Expect(delivery.Status.CompletionTime).To(BeNil())
		}, 20*time.Second, 100*time.Millisecond).Should(Succeed())
		Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
			delivery := &tektonv1.PipelineRun{}
			if err := api.Get(ctx, client.ObjectKey{Namespace: ns, Name: runName}, delivery); err != nil {
				return err
			}
			now := metav1.Now()
			delivery.Status.CompletionTime = &now
			delivery.Status.MarkSucceeded(tektonv1.PipelineRunReasonCompleted.String(), "done")
			return api.Status().Update(ctx, delivery)
		})).To(Succeed())
		Eventually(func(g Gomega) {
			current := &v1beta2.NudgeConfig{}
			g.Expect(api.Get(ctx, key, current)).To(Succeed())
			g.Expect(current.Status.ActiveBatches).To(HaveLen(1))
			g.Expect(current.Status.ActiveBatches[0].Phase).To(Equal(v1beta2.BatchPhaseCompleted))
		}, 15*time.Second, 100*time.Millisecond).Should(Succeed())

		// A second batch contains a failed source and can be delivered only by a
		// partial override. Exercise real delivery failures and manual recovery.
		failedBuild := &tektonv1.PipelineRun{ObjectMeta: metav1.ObjectMeta{Name: "failed-source-build", Namespace: ns}}
		Expect(api.Get(ctx, key, nc)).To(Succeed())
		Expect(nudging.RecordFailedBuildForBatchedNudge(ctx, api, nc, "bundle", "failed-source", failedBuild, "build failed")).To(Succeed())
		Expect(nudging.RecordBuildForBatchedNudge(ctx, api, nc, "bundle", build, &nudging.NudgeBuildResult{SourceComponentName: "source", Digest: "sha256:def", BuiltImageRepository: "quay.io/example/source", BuiltImageTag: "latest"})).To(Succeed())
		watcher, err := api.Watch(ctx, &v1beta2.NudgeConfigList{}, client.InNamespace(ns))
		Expect(err).NotTo(HaveOccurred())
		defer watcher.Stop()
		Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
			current := &v1beta2.NudgeConfig{}
			if err := api.Get(ctx, key, current); err != nil {
				return err
			}
			partial := false
			current.Spec.Actions = &v1beta2.Actions{ForceFire: &v1beta2.ForceFireAction{Target: "bundle", IncludePartial: &partial}}
			return api.Update(ctx, current)
		})).To(Succeed())
		Eventually(func(g Gomega) {
			select {
			case event := <-watcher.ResultChan():
				observed, ok := event.Object.(*v1beta2.NudgeConfig)
				g.Expect(ok).To(BeTrue())
				condition := meta.FindStatusCondition(observed.Status.Conditions, v1beta2.NudgeConfigConditionForceFireRejected)
				g.Expect(condition).NotTo(BeNil())
				g.Expect(condition.Message).To(ContainSubstring("failed-source"))
			default:
				g.Expect(false).To(BeTrue(), "waiting for strict rejection")
			}
		}, 10*time.Second, 50*time.Millisecond).Should(Succeed())
		Eventually(func(g Gomega) {
			current := &v1beta2.NudgeConfig{}
			g.Expect(api.Get(ctx, key, current)).To(Succeed())
			g.Expect(current.Spec.Actions == nil || current.Spec.Actions.ForceFire == nil).To(BeTrue())
			g.Expect(current.Status.ActiveBatches).To(HaveLen(1))
			g.Expect(current.Status.ActiveBatches[0].Phase).To(Equal(v1beta2.BatchPhaseBlocked))
		}, 10*time.Second, 100*time.Millisecond).Should(Succeed())
		forceFire := func() {
			Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
				current := &v1beta2.NudgeConfig{}
				if err := api.Get(ctx, key, current); err != nil {
					return err
				}
				partial := true
				current.Spec.Actions = &v1beta2.Actions{ForceFire: &v1beta2.ForceFireAction{Target: "bundle", IncludePartial: &partial}}
				return api.Update(ctx, current)
			})).To(Succeed())
		}
		forceFire()
		var batchID string
		Eventually(func(g Gomega) {
			current := &v1beta2.NudgeConfig{}
			g.Expect(api.Get(ctx, key, current)).To(Succeed())
			g.Expect(current.Status.ActiveBatches).To(HaveLen(1))
			batch := current.Status.ActiveBatches[0]
			g.Expect(batch.Phase).To(Equal(v1beta2.BatchPhaseFiring), "batch=%+v actions=%+v receipt=%+v conditions=%+v", batch, current.Spec.Actions, current.Status.ForceFireReceipt, current.Status.Conditions)
			g.Expect(batch.Failed).To(HaveLen(1))
			runName, batchID = batch.NudgePipelineRun, batch.BatchID
			delivery := &tektonv1.PipelineRun{}
			g.Expect(api.Get(ctx, client.ObjectKey{Namespace: ns, Name: runName}, delivery)).To(Succeed())
			g.Expect(delivery.Annotations[tektonconsts.NudgingDigestsAnnotation]).To(ContainSubstring("sha256:def"))
			g.Expect(delivery.Annotations[tektonconsts.NudgingComponentsAnnotation]).NotTo(ContainSubstring("failed-source"))
		}, 20*time.Second, 100*time.Millisecond).Should(Succeed())
		for attempt := int32(0); attempt <= 3; attempt++ {
			Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
				delivery := &tektonv1.PipelineRun{}
				if err := api.Get(ctx, client.ObjectKey{Namespace: ns, Name: runName}, delivery); err != nil {
					return err
				}
				now := metav1.Now()
				delivery.Status.CompletionTime = &now
				delivery.Status.MarkFailed(tektonv1.PipelineRunReasonFailed.String(), "delivery failed")
				return api.Status().Update(ctx, delivery)
			})).To(Succeed())
			previous := runName
			Eventually(func(g Gomega) {
				current := &v1beta2.NudgeConfig{}
				g.Expect(api.Get(ctx, key, current)).To(Succeed())
				g.Expect(current.Status.ActiveBatches).To(HaveLen(1))
				batch := current.Status.ActiveBatches[0]
				if attempt == 3 {
					g.Expect(batch.Phase).To(Equal(v1beta2.BatchPhaseFailed))
					return
				}
				g.Expect(batch.Phase).To(Equal(v1beta2.BatchPhaseFiring), "batch=%+v actions=%+v receipt=%+v conditions=%+v", batch, current.Spec.Actions, current.Status.ForceFireReceipt, current.Status.Conditions)
				g.Expect(batch.RetryCount).To(Equal(attempt + 1))
				g.Expect(batch.NudgePipelineRun).NotTo(Equal(previous))
				runName = batch.NudgePipelineRun
			}, 15*time.Second, 100*time.Millisecond).Should(Succeed())
		}
		forceFire()
		Eventually(func(g Gomega) {
			current := &v1beta2.NudgeConfig{}
			g.Expect(api.Get(ctx, key, current)).To(Succeed())
			g.Expect(current.Status.ActiveBatches).To(HaveLen(1))
			batch := current.Status.ActiveBatches[0]
			g.Expect(batch.Phase).To(Equal(v1beta2.BatchPhaseFiring), "batch=%+v actions=%+v receipt=%+v conditions=%+v", batch, current.Spec.Actions, current.Status.ForceFireReceipt, current.Status.Conditions)
			g.Expect(batch.BatchID).To(Equal(batchID))
			g.Expect(batch.ManualRecoveryGeneration).To(Equal(int32(1)))
			g.Expect(batch.RetryCount).To(BeZero())
			g.Expect(batch.NudgePipelineRun).NotTo(Equal(runName))
			runName = batch.NudgePipelineRun
		}, 20*time.Second, 100*time.Millisecond).Should(Succeed())
		Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
			delivery := &tektonv1.PipelineRun{}
			if err := api.Get(ctx, client.ObjectKey{Namespace: ns, Name: runName}, delivery); err != nil {
				return err
			}
			now := metav1.Now()
			delivery.Status.CompletionTime = &now
			delivery.Status.MarkSucceeded(tektonv1.PipelineRunReasonCompleted.String(), "recovered")
			return api.Status().Update(ctx, delivery)
		})).To(Succeed())
		Eventually(func(g Gomega) {
			current := &v1beta2.NudgeConfig{}
			g.Expect(api.Get(ctx, key, current)).To(Succeed())
			g.Expect(current.Status.ActiveBatches).To(HaveLen(1))
			g.Expect(current.Status.ActiveBatches[0].Phase).To(Equal(v1beta2.BatchPhaseCompleted))
		}, 15*time.Second, 100*time.Millisecond).Should(Succeed())
	})

	It("reports orphaned targets and clears them as edges are added", func() {
		Eventually(func(g Gomega) {
			current := &v1beta2.NudgeConfig{}
			g.Expect(api.Get(ctx, key, current)).To(Succeed())
			condition := meta.FindStatusCondition(current.Status.Conditions, v1beta2.NudgeConfigConditionOrphanedTargetConfig)
			g.Expect(condition).NotTo(BeNil())
			g.Expect(condition.Message).To(ContainSubstring("bundle"))
			g.Expect(condition.Message).To(ContainSubstring("other"))
		}, 10*time.Second, 100*time.Millisecond).Should(Succeed())
		Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
			current := &v1beta2.NudgeConfig{}
			if err := api.Get(ctx, key, current); err != nil {
				return err
			}
			current.Spec.Nudges = []v1beta2.NudgeRelationship{
				{From: v1beta2.ComponentVersion{Component: "source"}, To: v1beta2.ComponentVersion{Component: "bundle"}},
				{From: v1beta2.ComponentVersion{Component: "source"}, To: v1beta2.ComponentVersion{Component: "other"}},
			}
			return api.Update(ctx, current)
		})).To(Succeed())
		Eventually(func(g Gomega) {
			current := &v1beta2.NudgeConfig{}
			g.Expect(api.Get(ctx, key, current)).To(Succeed())
			g.Expect(meta.FindStatusCondition(current.Status.Conditions, v1beta2.NudgeConfigConditionOrphanedTargetConfig)).To(BeNil())
		}, 10*time.Second, 100*time.Millisecond).Should(Succeed())
	})

	It("wakes for a spec action and records ignored feedback before clearing it", func() {
		nc := &v1beta2.NudgeConfig{}
		Expect(api.Get(ctx, key, nc)).To(Succeed())
		watcher, err := api.Watch(ctx, &v1beta2.NudgeConfigList{}, client.InNamespace(ns))
		Expect(err).NotTo(HaveOccurred())
		defer watcher.Stop()
		Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
			if err := api.Get(ctx, key, nc); err != nil {
				return err
			}
			nc.Spec.Actions = &v1beta2.Actions{ForceFire: &v1beta2.ForceFireAction{Target: "missing"}}
			return api.Update(ctx, nc)
		})).To(Succeed())
		Eventually(func(g Gomega) {
			current := &v1beta2.NudgeConfig{}
			g.Expect(api.Get(ctx, key, current)).To(Succeed())
			g.Expect(current.Spec.Actions == nil || current.Spec.Actions.ForceFire == nil).To(BeTrue())
		}, 10*time.Second, 100*time.Millisecond).Should(Succeed())
		Eventually(func(g Gomega) {
			select {
			case event := <-watcher.ResultChan():
				observed, ok := event.Object.(*v1beta2.NudgeConfig)
				g.Expect(ok).To(BeTrue())
				cond := meta.FindStatusCondition(observed.Status.Conditions, v1beta2.NudgeConfigConditionForceFireIgnored)
				g.Expect(cond).NotTo(BeNil())
				g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
			default:
				g.Expect(false).To(BeTrue(), "waiting for ignored condition")
			}
		}, 10*time.Second, 50*time.Millisecond).Should(Succeed())
	})
	It("retries a status conflict and resumes an interrupted action clear after restart", func() {
		stop()
		Eventually(managerDone, 10*time.Second).Should(Receive(Succeed()))
		stop = nil
		current := &v1beta2.NudgeConfig{}
		Expect(api.Get(ctx, key, current)).To(Succeed())
		meta.RemoveStatusCondition(&current.Status.Conditions, v1beta2.NudgeConfigConditionOrphanedTargetConfig)
		Expect(api.Status().Update(ctx, current)).To(Succeed())
		conflicts := 0
		wrapped := interceptor.NewClient(api, interceptor.Funcs{
			SubResourcePatch: func(ctx context.Context, c client.Client, subresource string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
				if subresource == "status" && conflicts == 0 {
					conflicts++
					return apierrors.NewConflict(schema.GroupResource{Group: "konflux-ci.dev", Resource: "nudgeconfigs"}, obj.GetName(), errors.New("injected conflict"))
				}
				return c.SubResource(subresource).Patch(ctx, obj, patch, opts...)
			},
		})
		r := &Reconciler{Client: wrapped, APIReader: api, Log: logf.Log}
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(conflicts).To(Equal(1))
		Expect(api.Get(ctx, key, current)).To(Succeed())
		Expect(meta.FindStatusCondition(current.Status.Conditions, v1beta2.NudgeConfigConditionOrphanedTargetConfig)).NotTo(BeNil())
		current.Spec.Actions = &v1beta2.Actions{ForceFire: &v1beta2.ForceFireAction{Target: "missing"}}
		Expect(api.Update(ctx, current)).To(Succeed())
		wrapped = interceptor.NewClient(api, interceptor.Funcs{
			Patch: func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
				return errors.New("injected action clear failure")
			},
		})
		r = &Reconciler{Client: wrapped, APIReader: api, Log: logf.Log}
		_, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
		Expect(err).To(MatchError(ContainSubstring("injected action clear failure")))
		Expect(api.Get(ctx, key, current)).To(Succeed())
		Expect(current.Spec.Actions.ForceFire.Target).To(Equal("missing"))
		Expect(current.Status.ForceFireReceipt).NotTo(BeNil())
		Expect(current.Status.ForceFireReceipt.Disposition).To(Equal(string(nudging.ForceFireIgnored)))
		restartManager()
		Eventually(func(g Gomega) {
			latest := &v1beta2.NudgeConfig{}
			g.Expect(api.Get(ctx, key, latest)).To(Succeed())
			g.Expect(latest.Spec.Actions == nil || latest.Spec.Actions.ForceFire == nil).To(BeTrue())
			g.Expect(latest.Status.ForceFireReceipt).To(BeNil())
		}, 15*time.Second, 100*time.Millisecond).Should(Succeed())
	})

	It("adopts a delivery created before an interrupted status update", func() {
		stop()
		Eventually(managerDone, 10*time.Second).Should(Receive(Succeed()))
		stop = nil
		nc := &v1beta2.NudgeConfig{}
		Expect(api.Get(ctx, key, nc)).To(Succeed())
		Expect(nudging.RecordBuildForBatchedNudge(ctx, api, nc, "bundle", build, &nudging.NudgeBuildResult{SourceComponentName: "source", Digest: "sha256:restart", BuiltImageRepository: "quay.io/example/source", BuiltImageTag: "latest"})).To(Succeed())
		Expect(api.Get(ctx, key, nc)).To(Succeed())
		batchID := nc.Status.ActiveBatches[0].BatchID
		nc.Spec.Actions = &v1beta2.Actions{ForceFire: &v1beta2.ForceFireAction{Target: "bundle"}}
		Expect(api.Update(ctx, nc)).To(Succeed())
		interrupted := false
		wrapped := interceptor.NewClient(api, interceptor.Funcs{
			SubResourcePatch: func(ctx context.Context, c client.Client, subresource string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
				config, ok := obj.(*v1beta2.NudgeConfig)
				if subresource == "status" && ok && len(config.Status.ActiveBatches) > 0 && config.Status.ActiveBatches[0].Phase == v1beta2.BatchPhaseFiring {
					interrupted = true
					return apierrors.NewServiceUnavailable("injected status outage after creation")
				}
				return c.SubResource(subresource).Patch(ctx, obj, patch, opts...)
			},
		})
		r := &Reconciler{Client: wrapped, APIReader: api, Log: logf.Log}
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
		Expect(err).To(HaveOccurred())
		Expect(interrupted).To(BeTrue())
		runName := nudging.BatchedNudgePipelineRunName(batchID, 0)
		delivery := &tektonv1.PipelineRun{}
		Expect(api.Get(ctx, client.ObjectKey{Namespace: ns, Name: runName}, delivery)).To(Succeed())
		Expect(api.Get(ctx, key, nc)).To(Succeed())
		Expect(nc.Status.ActiveBatches[0].Phase).To(Equal(v1beta2.BatchPhaseAccumulating))
		Expect(nc.Spec.Actions.ForceFire).NotTo(BeNil())
		restartManager()
		Eventually(func(g Gomega) {
			current := &v1beta2.NudgeConfig{}
			g.Expect(api.Get(ctx, key, current)).To(Succeed())
			g.Expect(current.Status.ActiveBatches).To(HaveLen(1))
			g.Expect(current.Status.ActiveBatches[0].Phase).To(Equal(v1beta2.BatchPhaseFiring))
			g.Expect(current.Status.ActiveBatches[0].NudgePipelineRun).To(Equal(runName))
			g.Expect(current.Spec.Actions == nil || current.Spec.Actions.ForceFire == nil).To(BeTrue())
			var runs tektonv1.PipelineRunList
			g.Expect(api.List(ctx, &runs, client.InNamespace(ns))).To(Succeed())
			count := 0
			for _, run := range runs.Items {
				if run.Annotations[tektonconsts.NudgeBatchIDAnnotation] == batchID {
					count++
				}
			}
			g.Expect(count).To(Equal(1))
		}, 20*time.Second, 100*time.Millisecond).Should(Succeed())
	})

})
