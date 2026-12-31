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
	"path/filepath"
	"time"

	konfluxv1beta2 "github.com/konflux-ci/integration-service/api/konflux/v1beta2"
	"github.com/konflux-ci/integration-service/api/v1beta2"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
)

var _ = Describe("Policy removal against the API server", func() {
	It("persists the drain reservation through the admitted NudgeConfig status", func() {
		environment := &envtest.Environment{CRDDirectoryPaths: []string{filepath.Join("..", "..", "..", "config", "crd", "bases")}, ErrorIfCRDPathMissing: true}
		cfg, err := environment.Start()
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { Expect(environment.Stop()).To(Succeed()) })
		scheme := runtime.NewScheme()
		Expect(corev1.AddToScheme(scheme)).To(Succeed())
		Expect(konfluxv1beta2.AddToScheme(scheme)).To(Succeed())
		c, err := client.New(cfg, client.Options{Scheme: scheme})
		Expect(err).NotTo(HaveOccurred())
		Expect(c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "drain-test"}})).To(Succeed())
		nc := &v1beta2.NudgeConfig{ObjectMeta: metav1.ObjectMeta{Name: v1beta2.NudgeConfigSingletonName, Namespace: "drain-test"}, Spec: v1beta2.NudgeConfigSpec{TargetConfig: []v1beta2.TargetConfig{{Target: "target", BatchPolicy: &v1beta2.BatchPolicy{}}}}}
		Expect(c.Create(ctx, nc)).To(Succeed())
		now := metav1.Now()
		nc.Status.ActiveBatches = []v1beta2.ActiveBatch{{Target: "target", BatchID: "target-1", Phase: v1beta2.BatchPhaseBlocked, CreatedAt: now, HardDeadline: metav1.NewTime(now.Add(time.Hour)), Accumulated: []v1beta2.AccumulatedEntry{{From: "source", ImageDigest: "sha256:abc", BuildPipelineRun: "build", CapturedAt: now}}, Failed: []v1beta2.FailedEntry{{From: "failed", BuildPipelineRun: "failed-build", Reason: "failed", CapturedAt: now}}}}
		Expect(c.Status().Update(ctx, nc)).To(Succeed())
		nc.Spec.TargetConfig = nil
		Expect(c.Update(ctx, nc)).To(Succeed())
		reconciler := &Reconciler{Client: c, APIReader: c, Log: logf.Log}
		result, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(nc)})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(Equal(minBatchRequeue))
		current := &v1beta2.NudgeConfig{}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(nc), current)).To(Succeed())
		Expect(current.Status.ActiveBatches).To(HaveLen(1))
		Expect(current.Status.ActiveBatches[0].Phase).To(Equal(v1beta2.BatchPhaseFiring))
		Expect(current.Status.ActiveBatches[0].DrainPending).To(BeTrue())
		Expect(current.Status.ActiveBatches[0].Accumulated[0].ImageDigest).To(Equal("sha256:abc"))
	})
})
