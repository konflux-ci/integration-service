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
	"strings"
	"testing"

	tektonconsts "github.com/konflux-ci/integration-service/tekton/consts"
	tektonv1 "github.com/tektoncd/pipeline/pkg/apis/pipeline/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// adoptedNudgePLR returns a PipelineRun of the given name whose first task mounts the given CA
// ConfigMap, mimicking a nudge PipelineRun created before STONEINTG-1976 that is still pending.
func adoptedNudgePLR(name, caConfigMapName string) *tektonv1.PipelineRun {
	return &tektonv1.PipelineRun{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "test-ns", UID: "adopted-uid"},
		Spec: tektonv1.PipelineRunSpec{
			PipelineSpec: &tektonv1.PipelineSpec{
				Tasks: []tektonv1.PipelineTask{{
					Name: "renovate",
					TaskSpec: &tektonv1.EmbeddedTask{
						TaskSpec: tektonv1.TaskSpec{
							Steps: []tektonv1.Step{{Name: "renovate"}},
							Volumes: []corev1.Volume{{
								Name: tektonconsts.CaVolumeMountName,
								VolumeSource: corev1.VolumeSource{
									ConfigMap: &corev1.ConfigMapVolumeSource{
										LocalObjectReference: corev1.LocalObjectReference{Name: caConfigMapName},
									},
								},
							}},
						},
					},
				}},
			},
		},
	}
}

func operatorCAConfigMap(data string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name: "trusted-ca-bundle", Namespace: "integration-service",
			Labels: map[string]string{tektonconsts.CaConfigMapLabel: "true"},
		},
		Data: map[string]string{tektonconsts.CaConfigMapKey: data},
	}
}

func tenantCAConfigMapInternal(data string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: tektonconsts.TenantCaConfigMapName, Namespace: "test-ns"},
		Data:       map[string]string{tektonconsts.CaConfigMapKey: data},
	}
}

func healTestScheme() *runtime.Scheme {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		panic(err)
	}
	if err := tektonv1.AddToScheme(scheme); err != nil {
		panic(err)
	}
	return scheme
}

func healTestClient(objs ...client.Object) client.Client {
	return fake.NewClientBuilder().WithScheme(healTestScheme()).WithObjects(objs...).Build()
}

// TestHealAdoptedCaMountImmediate covers the single-target flow: an adopted nudge PipelineRun
// that still mounts a renovate-ca-* copy gets that copy created even though the tenant namespace
// has its own trusted-ca bundle, so the fresh resolution would mount no copy at all.
func TestHealAdoptedCaMountImmediate(t *testing.T) {
	ctx := context.Background()
	buildPLR := &tektonv1.PipelineRun{
		ObjectMeta: metav1.ObjectMeta{Name: "build-plr", Namespace: "test-ns", UID: "uid-1"},
	}
	name := NudgePipelineRunNameForBuild(buildPLR)
	copyName := "renovate-ca-" + strings.TrimPrefix(name, "renovate-pipeline-")

	c := healTestClient(
		&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "appstudio-pipeline", Namespace: "test-ns"}},
		tenantCAConfigMapInternal("tenant-bundle"),
		operatorCAConfigMap("operator-bundle"),
		adoptedNudgePLR(name, copyName),
	)
	targets := []NudgeTarget{{
		ComponentName: "comp", GitProvider: "github", Username: "u", GitAuthor: "A <a@b.c>",
		Token: "t", Endpoint: "https://api.github.com",
		Repositories:        []RenovateRepository{{Repository: "o/r"}},
		ImageRepositoryHost: "quay.io", ImageRepositoryUsername: "r", ImageRepositoryPassword: "s",
	}}
	buildResult := &NudgeBuildResult{
		BuiltImageRepository: "quay.io/org/img", BuiltImageTag: "v1", Digest: "sha256:aaa",
		FileMatches: ".*.yaml", SourceComponentName: "src",
		GitRepoAtShaLink: "https://github.com/org/repo/commit/aabbccddaabbccddaabbccddaabbccddaabbccdd",
	}

	if err := CreateNudgePipelineRun(ctx, c, buildPLR, targets, buildResult, false); err != nil {
		t.Fatalf("CreateNudgePipelineRun: %v", err)
	}

	// The adopted PipelineRun keeps its spec; the copy it mounts now exists and is owned by it.
	healed := &corev1.ConfigMap{}
	if err := c.Get(ctx, types.NamespacedName{Name: copyName, Namespace: "test-ns"}, healed); err != nil {
		t.Fatalf("expected healed CA copy %s: %v", copyName, err)
	}
	if healed.Data[tektonconsts.CaConfigMapKey] != "operator-bundle" {
		t.Fatalf("healed copy has wrong bundle: %q", healed.Data[tektonconsts.CaConfigMapKey])
	}
	if len(healed.OwnerReferences) != 1 || healed.OwnerReferences[0].Kind != "PipelineRun" ||
		healed.OwnerReferences[0].UID != "adopted-uid" {
		t.Fatalf("healed copy is not owned by the adopted PipelineRun: %+v", healed.OwnerReferences)
	}
}

// TestHealAdoptedCaMountBatched covers the same heal for the batched flow.
func TestHealAdoptedCaMountBatched(t *testing.T) {
	ctx := context.Background()
	batchID := "ca-heal-batch"
	name := BatchedNudgePipelineRunName(batchID, 0)
	copyName := "renovate-ca-" + deterministicSuffix(name)

	referencePLR := &tektonv1.PipelineRun{
		ObjectMeta: metav1.ObjectMeta{Name: "build-plr-source", Namespace: "test-ns"},
	}
	c := healTestClient(
		&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "appstudio-pipeline", Namespace: "test-ns"}},
		tenantCAConfigMapInternal("tenant-bundle"),
		operatorCAConfigMap("operator-bundle"),
		adoptedNudgePLR(name, copyName),
	)
	target := NudgeTarget{
		ComponentName: "downstream-comp", GitProvider: "github", Username: "u", GitAuthor: "A <a@b.c>",
		Token: "t", Endpoint: "https://api.github.com",
		Repositories:        []RenovateRepository{{Repository: "org/downstream"}},
		ImageRepositoryHost: "quay.io", ImageRepositoryUsername: "r", ImageRepositoryPassword: "s",
	}
	entries := []BatchedRenovateEntry{{
		BuildResult: &NudgeBuildResult{
			BuiltImageRepository: "quay.io/org/image-a", BuiltImageTag: "v1", Digest: "sha256:aaa",
			FileMatches: ".*.yaml", SourceComponentName: "source-a",
			GitRepoAtShaLink: "https://github.com/org/repo/commit/aabbccddaabbccddaabbccddaabbccddaabbccdd",
		},
	}}

	if _, err := CreateBatchedNudgePipelineRun(ctx, c, referencePLR, target, entries, batchID, 0); err != nil {
		t.Fatalf("CreateBatchedNudgePipelineRun: %v", err)
	}

	healed := &corev1.ConfigMap{}
	if err := c.Get(ctx, types.NamespacedName{Name: copyName, Namespace: "test-ns"}, healed); err != nil {
		t.Fatalf("expected healed CA copy %s: %v", copyName, err)
	}
	if healed.Data[tektonconsts.CaConfigMapKey] != "operator-bundle" {
		t.Fatalf("healed copy has wrong bundle: %q", healed.Data[tektonconsts.CaConfigMapKey])
	}
}

// TestNoHealWhenAdoptedMountsTenantCA covers an adopted PipelineRun already mounting the tenant
// bundle: no copy is created for it.
func TestNoHealWhenAdoptedMountsTenantCA(t *testing.T) {
	ctx := context.Background()
	buildPLR := &tektonv1.PipelineRun{
		ObjectMeta: metav1.ObjectMeta{Name: "build-plr", Namespace: "test-ns", UID: "uid-2"},
	}
	name := NudgePipelineRunNameForBuild(buildPLR)

	c := healTestClient(
		&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "appstudio-pipeline", Namespace: "test-ns"}},
		tenantCAConfigMapInternal("tenant-bundle"),
		operatorCAConfigMap("operator-bundle"),
		adoptedNudgePLR(name, tektonconsts.TenantCaConfigMapName),
	)
	targets := []NudgeTarget{{
		ComponentName: "comp", GitProvider: "github", Username: "u", GitAuthor: "A <a@b.c>",
		Token: "t", Endpoint: "https://api.github.com",
		Repositories:        []RenovateRepository{{Repository: "o/r"}},
		ImageRepositoryHost: "quay.io", ImageRepositoryUsername: "r", ImageRepositoryPassword: "s",
	}}
	buildResult := &NudgeBuildResult{
		BuiltImageRepository: "quay.io/org/img", BuiltImageTag: "v1", Digest: "sha256:aaa",
		FileMatches: ".*.yaml", SourceComponentName: "src",
		GitRepoAtShaLink: "https://github.com/org/repo/commit/aabbccddaabbccddaabbccddaabbccddaabbccdd",
	}

	if err := CreateNudgePipelineRun(ctx, c, buildPLR, targets, buildResult, false); err != nil {
		t.Fatalf("CreateNudgePipelineRun: %v", err)
	}

	cms := &corev1.ConfigMapList{}
	if err := c.List(ctx, cms); err != nil {
		t.Fatal(err)
	}
	for _, cm := range cms.Items {
		if strings.HasPrefix(cm.Name, "renovate-ca-") {
			t.Fatalf("unexpected CA copy %s created for a PipelineRun that mounts no copy", cm.Name)
		}
	}
}

// TestNoHealWhenNoOperatorBundle covers an adopted PipelineRun that mounts a renovate-ca-* copy
// while no operator CA bundle exists to fill one: nothing is created and the call still succeeds.
func TestNoHealWhenNoOperatorBundle(t *testing.T) {
	ctx := context.Background()
	buildPLR := &tektonv1.PipelineRun{
		ObjectMeta: metav1.ObjectMeta{Name: "build-plr", Namespace: "test-ns", UID: "uid-3"},
	}
	name := NudgePipelineRunNameForBuild(buildPLR)
	copyName := "renovate-ca-" + strings.TrimPrefix(name, "renovate-pipeline-")

	c := healTestClient(
		&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "appstudio-pipeline", Namespace: "test-ns"}},
		tenantCAConfigMapInternal("tenant-bundle"),
		adoptedNudgePLR(name, copyName),
	)
	targets := []NudgeTarget{{
		ComponentName: "comp", GitProvider: "github", Username: "u", GitAuthor: "A <a@b.c>",
		Token: "t", Endpoint: "https://api.github.com",
		Repositories:        []RenovateRepository{{Repository: "o/r"}},
		ImageRepositoryHost: "quay.io", ImageRepositoryUsername: "r", ImageRepositoryPassword: "s",
	}}
	buildResult := &NudgeBuildResult{
		BuiltImageRepository: "quay.io/org/img", BuiltImageTag: "v1", Digest: "sha256:aaa",
		FileMatches: ".*.yaml", SourceComponentName: "src",
		GitRepoAtShaLink: "https://github.com/org/repo/commit/aabbccddaabbccddaabbccddaabbccddaabbccdd",
	}

	if err := CreateNudgePipelineRun(ctx, c, buildPLR, targets, buildResult, false); err != nil {
		t.Fatalf("CreateNudgePipelineRun: %v", err)
	}

	cms := &corev1.ConfigMapList{}
	if err := c.List(ctx, cms); err != nil {
		t.Fatal(err)
	}
	for _, cm := range cms.Items {
		if strings.HasPrefix(cm.Name, "renovate-ca-") {
			t.Fatalf("unexpected CA copy %s created without an operator bundle", cm.Name)
		}
	}
}

// TestHealErrorPropagates covers the list failure of the operator CA bundles surfacing as an
// error instead of a silently unhealed PipelineRun.
func TestHealErrorPropagates(t *testing.T) {
	ctx := context.Background()
	buildPLR := &tektonv1.PipelineRun{
		ObjectMeta: metav1.ObjectMeta{Name: "build-plr", Namespace: "test-ns", UID: "uid-4"},
	}
	name := NudgePipelineRunNameForBuild(buildPLR)
	copyName := "renovate-ca-" + strings.TrimPrefix(name, "renovate-pipeline-")

	c := fake.NewClientBuilder().WithScheme(healTestScheme()).
		WithObjects(
			&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "appstudio-pipeline", Namespace: "test-ns"}},
			tenantCAConfigMapInternal("tenant-bundle"),
			adoptedNudgePLR(name, copyName),
		).
		WithInterceptorFuncs(interceptor.Funcs{
			List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if _, ok := list.(*corev1.ConfigMapList); ok {
					return errors.New("injected CA list failure")
				}
				return cl.List(ctx, list, opts...)
			},
		}).Build()
	targets := []NudgeTarget{{
		ComponentName: "comp", GitProvider: "github", Username: "u", GitAuthor: "A <a@b.c>",
		Token: "t", Endpoint: "https://api.github.com",
		Repositories:        []RenovateRepository{{Repository: "o/r"}},
		ImageRepositoryHost: "quay.io", ImageRepositoryUsername: "r", ImageRepositoryPassword: "s",
	}}
	buildResult := &NudgeBuildResult{
		BuiltImageRepository: "quay.io/org/img", BuiltImageTag: "v1", Digest: "sha256:aaa",
		FileMatches: ".*.yaml", SourceComponentName: "src",
		GitRepoAtShaLink: "https://github.com/org/repo/commit/aabbccddaabbccddaabbccddaabbccddaabbccdd",
	}

	err := CreateNudgePipelineRun(ctx, c, buildPLR, targets, buildResult, false)
	if err == nil || !strings.Contains(err.Error(), "injected CA list failure") {
		t.Fatalf("expected the CA list failure to propagate, got: %v", err)
	}
}

// TestMountsCaCopyGuards covers the malformed-spec guards of mountsCaCopy directly.
func TestMountsCaCopyGuards(t *testing.T) {
	copyName := "renovate-ca-x"
	if mountsCaCopy(&tektonv1.PipelineRun{}, copyName) {
		t.Fatal("expected no mount in a PipelineRun without a PipelineSpec")
	}
	noTasks := &tektonv1.PipelineRun{Spec: tektonv1.PipelineRunSpec{
		PipelineSpec: &tektonv1.PipelineSpec{},
	}}
	if mountsCaCopy(noTasks, copyName) {
		t.Fatal("expected no mount in a PipelineRun without tasks")
	}
	remoteTask := &tektonv1.PipelineRun{Spec: tektonv1.PipelineRunSpec{
		PipelineSpec: &tektonv1.PipelineSpec{Tasks: []tektonv1.PipelineTask{{Name: "t"}}},
	}}
	if mountsCaCopy(remoteTask, copyName) {
		t.Fatal("expected no mount in a PipelineRun whose task has no task spec")
	}
	if !mountsCaCopy(adoptedNudgePLR("plr", copyName), copyName) {
		t.Fatal("expected the copy mount to be found")
	}
	if mountsCaCopy(adoptedNudgePLR("plr", "other-ca"), copyName) {
		t.Fatal("expected no match for another ConfigMap name")
	}
}
