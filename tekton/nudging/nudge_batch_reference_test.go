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
	"encoding/json"
	"fmt"
	"time"

	applicationapiv1alpha1 "github.com/konflux-ci/application-api/api/v1alpha1"
	konfluxv1beta2 "github.com/konflux-ci/integration-service/api/konflux/v1beta2"
	"github.com/konflux-ci/integration-service/api/v1beta2"
	tektonconsts "github.com/konflux-ci/integration-service/tekton/consts"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	pacv1alpha1 "github.com/openshift-pipelines/pipelines-as-code/pkg/apis/pipelinesascode/v1alpha1"
	tektonv1 "github.com/tektoncd/pipeline/pkg/apis/pipeline/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

var _ = Describe("referenceBuildPLRForBatch and buildBatchedRenovatePayload", func() {
	const namespace = "ref-batch-ns"

	var scheme *runtime.Scheme

	BeforeEach(func() {
		scheme = runtime.NewScheme()
		Expect(v1beta2.AddToScheme(scheme)).To(Succeed())
		Expect(konfluxv1beta2.AddToScheme(scheme)).To(Succeed())
		Expect(tektonv1.AddToScheme(scheme)).To(Succeed())
		Expect(applicationapiv1alpha1.AddToScheme(scheme)).To(Succeed())
		Expect(corev1.AddToScheme(scheme)).To(Succeed())
		Expect(pacv1alpha1.AddToScheme(scheme)).To(Succeed())
	})

	It("returns the first existing build PipelineRun from accumulated entries", func() {
		buildPLR := &tektonv1.PipelineRun{
			ObjectMeta: metav1.ObjectMeta{Name: "build-plr-1", Namespace: namespace},
			Spec: tektonv1.PipelineRunSpec{
				TaskRunTemplate: tektonv1.PipelineTaskRunTemplate{ServiceAccountName: "build-sa"},
			},
		}
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(buildPLR).Build()
		batch := &v1beta2.ActiveBatch{
			Accumulated: []v1beta2.AccumulatedEntry{
				{BuildPipelineRun: "missing-plr", BuildServiceAccountName: "ignored-sa"},
				{BuildPipelineRun: buildPLR.Name, BuildServiceAccountName: "ignored-sa"},
			},
		}

		reference, err := referenceBuildPLRForBatch(ctx, c, namespace, batch)
		Expect(err).NotTo(HaveOccurred())
		Expect(reference.Name).To(Equal(buildPLR.Name))
		Expect(reference.Spec.TaskRunTemplate.ServiceAccountName).To(Equal("build-sa"))
	})

	It("synthesizes a reference PipelineRun using the first non-empty service account", func() {
		c := fake.NewClientBuilder().WithScheme(scheme).Build()
		batch := &v1beta2.ActiveBatch{
			Accumulated: []v1beta2.AccumulatedEntry{
				{BuildPipelineRun: "missing-a", BuildServiceAccountName: ""},
				{BuildPipelineRun: "missing-b", BuildServiceAccountName: "custom-sa"},
			},
		}

		reference, err := referenceBuildPLRForBatch(ctx, c, namespace, batch)
		Expect(err).NotTo(HaveOccurred())
		Expect(reference.Name).To(BeEmpty())
		Expect(reference.Namespace).To(Equal(namespace))
		Expect(reference.Spec.TaskRunTemplate.ServiceAccountName).To(Equal("custom-sa"))
	})

	It("falls back to the default pipeline service account when none is recorded", func() {
		c := fake.NewClientBuilder().WithScheme(scheme).Build()
		batch := &v1beta2.ActiveBatch{
			Accumulated: []v1beta2.AccumulatedEntry{
				{BuildPipelineRun: "missing-plr"},
			},
		}

		reference, err := referenceBuildPLRForBatch(ctx, c, namespace, batch)
		Expect(err).NotTo(HaveOccurred())
		Expect(reference.Spec.TaskRunTemplate.ServiceAccountName).To(Equal(tektonconsts.DefaultPipelineServiceAccount))
	})

	It("returns an error from buildBatchedRenovatePayload when the target component is missing", func() {
		now := metav1.Now()
		nudgeConfig := &v1beta2.NudgeConfig{
			ObjectMeta: metav1.ObjectMeta{Name: v1beta2.NudgeConfigSingletonName, Namespace: namespace},
		}
		batch := &v1beta2.ActiveBatch{
			Target: "missing-target",
			Accumulated: []v1beta2.AccumulatedEntry{
				{From: "source", BuildPipelineRun: "missing-build", CapturedAt: now},
			},
		}
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(nudgeConfig).Build()

		_, _, _, err := buildBatchedRenovatePayload(ctx, c, nudgeConfig, batch)
		Expect(err).To(MatchError(ContainSubstring(`loading target component "missing-target"`)))
	})

	It("loads credentials and file matches from every accumulated source", func() {
		nudgeConfig := &v1beta2.NudgeConfig{ObjectMeta: metav1.ObjectMeta{Name: v1beta2.NudgeConfigSingletonName, Namespace: namespace}}
		targetComponent := &applicationapiv1alpha1.Component{
			ObjectMeta: metav1.ObjectMeta{Name: "target", Namespace: namespace},
			Spec: applicationapiv1alpha1.ComponentSpec{Source: applicationapiv1alpha1.ComponentSource{ComponentSourceUnion: applicationapiv1alpha1.ComponentSourceUnion{
				GitSource: &applicationapiv1alpha1.GitSource{URL: "https://github.com/org/target"},
			}}},
		}
		sourceA := &applicationapiv1alpha1.Component{ObjectMeta: metav1.ObjectMeta{Name: "source-a", Namespace: namespace}, Spec: applicationapiv1alpha1.ComponentSpec{ContainerImage: "quay.io/org/image-a:latest"}}
		sourceB := &applicationapiv1alpha1.Component{ObjectMeta: metav1.ObjectMeta{Name: "source-b", Namespace: namespace}, Spec: applicationapiv1alpha1.ComponentSpec{ContainerImage: "registry.example.com/org/image-b:latest"}}
		dockerConfig, err := json.Marshal(map[string]any{"auths": map[string]map[string]string{
			"quay.io":              {"username": "quay-user", "password": "quay-password"},
			"registry.example.com": {"username": "example-user", "password": "example-password"},
		}})
		Expect(err).NotTo(HaveOccurred())
		registrySecret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "registry-credentials", Namespace: namespace}, Type: corev1.SecretTypeDockerConfigJson, Data: map[string][]byte{corev1.DockerConfigJsonKey: dockerConfig}}
		serviceAccount := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "build-sa", Namespace: namespace}, Secrets: []corev1.ObjectReference{{Name: registrySecret.Name}}}
		scmSecret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "scm-credentials", Namespace: namespace}, Type: corev1.SecretTypeBasicAuth, Data: map[string][]byte{corev1.BasicAuthUsernameKey: []byte("bot"), corev1.BasicAuthPasswordKey: []byte("token")}}
		repository := &pacv1alpha1.Repository{ObjectMeta: metav1.ObjectMeta{Name: "target-repository", Namespace: namespace}, Spec: pacv1alpha1.RepositorySpec{URL: "https://github.com/org/target", GitProvider: &pacv1alpha1.GitProvider{Secret: &pacv1alpha1.Secret{Name: scmSecret.Name}}}}
		now := metav1.Now()
		batch := &v1beta2.ActiveBatch{Target: targetComponent.Name, Accumulated: []v1beta2.AccumulatedEntry{
			{From: sourceA.Name, ImageDigest: "sha256:aaa", BuildPipelineRun: "pruned-a", BuildServiceAccountName: serviceAccount.Name, BuiltImageRepository: "quay.io/org/image-a", BuiltImageTag: "latest", NudgeFileMatches: "Dockerfile", CapturedAt: now},
			{From: sourceB.Name, ImageDigest: "sha256:bbb", BuildPipelineRun: "pruned-b", BuildServiceAccountName: serviceAccount.Name, BuiltImageRepository: "registry.example.com/org/image-b", BuiltImageTag: "latest", NudgeFileMatches: "Containerfile", CapturedAt: now},
		}}
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(nudgeConfig, targetComponent, sourceA, sourceB, registrySecret, serviceAccount, scmSecret, repository).Build()

		_, target, entries, err := buildBatchedRenovatePayload(ctx, c, nudgeConfig, batch)
		Expect(err).NotTo(HaveOccurred())
		Expect(target.RegistryCredentials).To(ConsistOf(
			RegistryCredential{Host: "quay.io", Username: "quay-user", Password: "quay-password"},
			RegistryCredential{Host: "registry.example.com", Username: "example-user", Password: "example-password"},
		))
		config := GenerateBatchedRenovateConfig(target, target.ComponentName, entries)
		for _, manager := range config.CustomManagers {
			Expect(manager.FileMatch).To(ConsistOf("Dockerfile", "Containerfile"))
		}
	})

	It("marks the batch failed and rejects force-fire when it cannot resolve the target component", func() {
		now := metav1.Now()
		nudgeConfig := &v1beta2.NudgeConfig{
			ObjectMeta: metav1.ObjectMeta{Name: v1beta2.NudgeConfigSingletonName, Namespace: namespace},
			Spec: v1beta2.NudgeConfigSpec{
				Actions: &v1beta2.Actions{
					ForceFire: &v1beta2.ForceFireAction{Target: "missing-target"},
				},
			},
			Status: v1beta2.NudgeConfigStatus{
				ActiveBatches: []v1beta2.ActiveBatch{{
					Target:       "missing-target",
					BatchID:      "force-fail",
					Phase:        v1beta2.BatchPhaseAccumulating,
					CreatedAt:    now,
					HardDeadline: metav1.NewTime(now.Add(time.Hour)),
					Accumulated: []v1beta2.AccumulatedEntry{
						{From: "source", ImageDigest: "sha256:abc", BuildPipelineRun: "build-plr", CapturedAt: now},
					},
				}},
			},
		}
		c := fake.NewClientBuilder().
			WithScheme(scheme).
			WithStatusSubresource(&v1beta2.NudgeConfig{}).
			WithObjects(nudgeConfig).
			Build()

		err := ProcessForceFireAction(ctx, c, nudgeConfig)
		Expect(err).To(HaveOccurred())

		updated := &v1beta2.NudgeConfig{}
		Expect(c.Get(ctx, types.NamespacedName{Name: nudgeConfig.Name, Namespace: namespace}, updated)).To(Succeed())
		Expect(updated.Status.ActiveBatches[0].Phase).To(Equal(v1beta2.BatchPhaseFailed))
		Expect(updated.Status.ForceFireReceipt).NotTo(BeNil())
		Expect(updated.Status.ForceFireReceipt.Disposition).To(Equal(string(ForceFireRejected)))
		Expect(updated.Spec.Actions).NotTo(BeNil())
	})

	It("returns a status persistence error while rejecting a permanent force-fire delivery failure", func() {
		now := metav1.Now()
		nudgeConfig := &v1beta2.NudgeConfig{
			ObjectMeta: metav1.ObjectMeta{Name: v1beta2.NudgeConfigSingletonName, Namespace: namespace},
			Spec: v1beta2.NudgeConfigSpec{
				Actions: &v1beta2.Actions{
					ForceFire: &v1beta2.ForceFireAction{Target: "missing-target"},
				},
			},
			Status: v1beta2.NudgeConfigStatus{
				ActiveBatches: []v1beta2.ActiveBatch{{
					Target:       "missing-target",
					BatchID:      "force-fail-patch",
					Phase:        v1beta2.BatchPhaseAccumulating,
					CreatedAt:    now,
					HardDeadline: metav1.NewTime(now.Add(time.Hour)),
					Accumulated: []v1beta2.AccumulatedEntry{
						{From: "source", ImageDigest: "sha256:abc", BuildPipelineRun: "build-plr", CapturedAt: now},
					},
				}},
			},
		}
		c := fake.NewClientBuilder().
			WithScheme(scheme).
			WithStatusSubresource(&v1beta2.NudgeConfig{}).
			WithObjects(nudgeConfig).
			WithInterceptorFuncs(interceptor.Funcs{
				SubResourcePatch: func(ctx context.Context, cl client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
					if subResourceName == "status" {
						if nc, ok := obj.(*v1beta2.NudgeConfig); ok && len(nc.Status.ActiveBatches) > 0 &&
							nc.Status.ActiveBatches[0].Phase == v1beta2.BatchPhaseFailed {
							return fmt.Errorf("status patch blocked")
						}
					}
					return cl.SubResource(subResourceName).Patch(ctx, obj, patch, opts...)
				},
			}).Build()

		err := ProcessForceFireAction(ctx, c, nudgeConfig)
		Expect(err).To(MatchError(ContainSubstring("status patch blocked")))
	})

	It("returns a wrapped error when loading a reference build PLR fails unexpectedly", func() {
		now := metav1.Now()
		batch := &v1beta2.ActiveBatch{
			Accumulated: []v1beta2.AccumulatedEntry{
				{BuildPipelineRun: "bad-build-plr", CapturedAt: now},
			},
		}
		c := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*tektonv1.PipelineRun); ok && key.Name == "bad-build-plr" {
					return fmt.Errorf("apiserver unavailable")
				}
				return cl.Get(ctx, key, obj, opts...)
			},
		}).Build()

		_, err := referenceBuildPLRForBatch(ctx, c, namespace, batch)
		Expect(err).To(MatchError(ContainSubstring(`loading reference build PipelineRun "bad-build-plr"`)))
	})

	It("returns referenceBuildPLRForBatch errors from buildBatchedRenovatePayload", func() {
		now := metav1.Now()
		nudgeConfig := &v1beta2.NudgeConfig{
			ObjectMeta: metav1.ObjectMeta{Name: v1beta2.NudgeConfigSingletonName, Namespace: namespace},
		}
		batch := &v1beta2.ActiveBatch{
			Target: "nudge-target",
			Accumulated: []v1beta2.AccumulatedEntry{
				{From: "nudge-source", BuildPipelineRun: "bad-build-plr", CapturedAt: now},
			},
		}
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(nudgeConfig).WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*tektonv1.PipelineRun); ok && key.Name == "bad-build-plr" {
					return fmt.Errorf("apiserver unavailable")
				}
				return cl.Get(ctx, key, obj, opts...)
			},
		}).Build()

		_, _, _, err := buildBatchedRenovatePayload(ctx, c, nudgeConfig, batch)
		Expect(err).To(MatchError(ContainSubstring(`loading reference build PipelineRun "bad-build-plr"`)))
	})
})
