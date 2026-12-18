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

package cache

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"sigs.k8s.io/controller-runtime/pkg/client"

	konfluxv1beta2 "github.com/konflux-ci/integration-service/api/konflux/v1beta2"
	"github.com/konflux-ci/integration-service/api/v1beta2"
)

var _ = Describe("IntegrationTestScenario indexes", func() {
	const namespace = "cache-index"

	BeforeEach(func() {
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}})).To(Succeed())
		DeferCleanup(func() {
			Expect(k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}})).To(Succeed())
		})
	})

	It("finds scenarios from both groups by application and component group", func() {
		Expect(k8sClient.Create(ctx, scenarioForIndex("cache-appstudio-app", namespace, "cache-app", ""))).To(Succeed())
		Expect(k8sClient.Create(ctx, scenarioForIndex("cache-appstudio-group", namespace, "", "cache-group"))).To(Succeed())
		Expect(k8sClient.Create(ctx, konfluxScenarioForIndex("cache-konflux-app", namespace, "cache-app", ""))).To(Succeed())
		Expect(k8sClient.Create(ctx, konfluxScenarioForIndex("cache-konflux-group", namespace, "", "cache-group"))).To(Succeed())

		Eventually(func(g Gomega) {
			appstudioByApp := &v1beta2.IntegrationTestScenarioList{}
			g.Expect(k8sClient.List(ctx, appstudioByApp, client.InNamespace(namespace), client.MatchingFields{"spec.application": "cache-app"})).To(Succeed())
			g.Expect(namesOf(appstudioByApp.Items)).To(ConsistOf("cache-appstudio-app"))

			appstudioByGroup := &v1beta2.IntegrationTestScenarioList{}
			g.Expect(k8sClient.List(ctx, appstudioByGroup, client.InNamespace(namespace), client.MatchingFields{"spec.componentGroup": "cache-group"})).To(Succeed())
			g.Expect(namesOf(appstudioByGroup.Items)).To(ConsistOf("cache-appstudio-group"))

			konfluxByApp := &konfluxv1beta2.IntegrationTestScenarioList{}
			g.Expect(k8sClient.List(ctx, konfluxByApp, client.InNamespace(namespace), client.MatchingFields{"spec.application": "cache-app"})).To(Succeed())
			g.Expect(konfluxNamesOf(konfluxByApp.Items)).To(ConsistOf("cache-konflux-app"))

			konfluxByGroup := &konfluxv1beta2.IntegrationTestScenarioList{}
			g.Expect(k8sClient.List(ctx, konfluxByGroup, client.InNamespace(namespace), client.MatchingFields{"spec.componentGroup": "cache-group"})).To(Succeed())
			g.Expect(konfluxNamesOf(konfluxByGroup.Items)).To(ConsistOf("cache-konflux-group"))
		}, "5s").Should(Succeed())
	})
})

func TestIntegrationTestScenarioIndexFuncs(t *testing.T) {
	appstudio := &v1beta2.IntegrationTestScenario{Spec: v1beta2.IntegrationTestScenarioSpec{
		Application:    "sample-app",
		ComponentGroup: "sample-group",
	}}
	konflux := &konfluxv1beta2.IntegrationTestScenario{Spec: konfluxv1beta2.IntegrationTestScenarioSpec{
		Application:    "konflux-app",
		ComponentGroup: "konflux-group",
	}}

	if got := integrationTestScenarioApplication(appstudio); len(got) != 1 || got[0] != "sample-app" {
		t.Fatalf("integrationTestScenarioApplication() = %v", got)
	}
	if got := integrationTestScenarioComponentGroup(appstudio); len(got) != 1 || got[0] != "sample-group" {
		t.Fatalf("integrationTestScenarioComponentGroup() = %v", got)
	}
	if got := konfluxIntegrationTestScenarioApplication(konflux); len(got) != 1 || got[0] != "konflux-app" {
		t.Fatalf("konfluxIntegrationTestScenarioApplication() = %v", got)
	}
	if got := konfluxIntegrationTestScenarioComponentGroup(konflux); len(got) != 1 || got[0] != "konflux-group" {
		t.Fatalf("konfluxIntegrationTestScenarioComponentGroup() = %v", got)
	}
}

func scenarioForIndex(name, namespace, application, componentGroup string) *v1beta2.IntegrationTestScenario {
	return &v1beta2.IntegrationTestScenario{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec:       indexScenarioSpec(application, componentGroup),
	}
}

func konfluxScenarioForIndex(name, namespace, application, componentGroup string) *konfluxv1beta2.IntegrationTestScenario {
	return &konfluxv1beta2.IntegrationTestScenario{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec:       indexScenarioSpec(application, componentGroup),
	}
}

func indexScenarioSpec(application, componentGroup string) v1beta2.IntegrationTestScenarioSpec {
	return v1beta2.IntegrationTestScenarioSpec{
		Application:    application,
		ComponentGroup: componentGroup,
		ResolverRef: v1beta2.ResolverRef{
			Resolver: "git",
			Params: []v1beta2.ResolverParameter{{
				Name:  "url",
				Value: "https://github.com/konflux-ci/integration-service",
			}},
		},
	}
}

func namesOf(scenarios []v1beta2.IntegrationTestScenario) []string {
	names := make([]string, 0, len(scenarios))
	for _, scenario := range scenarios {
		names = append(names, scenario.Name)
	}
	return names
}

func konfluxNamesOf(scenarios []konfluxv1beta2.IntegrationTestScenario) []string {
	names := make([]string, 0, len(scenarios))
	for _, scenario := range scenarios {
		names = append(names, scenario.Name)
	}
	return names
}
