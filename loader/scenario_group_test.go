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

package loader

import (
	"context"
	"errors"

	oldapplicationapiv1alpha1 "github.com/konflux-ci/application-api/api/v1alpha1"
	konfluxv1beta2 "github.com/konflux-ci/integration-service/api/konflux/v1beta2"
	"github.com/konflux-ci/integration-service/api/v1beta2"
	"github.com/konflux-ci/integration-service/pkg/keys"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func gitScenarioSpec(resolver, owner string, componentGroup bool) v1beta2.IntegrationTestScenarioSpec {
	spec := v1beta2.IntegrationTestScenarioSpec{
		ResolverRef: v1beta2.ResolverRef{
			Resolver: resolver,
			Params: []v1beta2.ResolverParameter{{
				Name:  "url",
				Value: "https://github.com/redhat-appstudio/integration-examples.git",
			}},
		},
	}
	if componentGroup {
		spec.ComponentGroup = owner
	} else {
		spec.Application = owner
	}
	return spec
}

var _ = Describe("IntegrationTestScenario apiGroups", func() {
	const (
		namespace = "default"
		owner     = "scenario-group-owner"
	)

	var scenarioLoader ObjectLoader

	BeforeEach(func() {
		scenarioLoader = NewLoader()
	})

	It("finds a konflux-ci.dev scenario by name and keeps the new apiGroup", func() {
		scenario := &konfluxv1beta2.IntegrationTestScenario{
			ObjectMeta: metav1.ObjectMeta{Name: "scenario-konflux-only", Namespace: namespace},
			Spec:       gitScenarioSpec("bundle", owner, false),
		}
		Expect(k8sClient.Create(ctx, scenario)).To(Succeed())
		DeferCleanup(func() {
			err := k8sClient.Delete(ctx, scenario)
			Expect(err == nil || k8serrors.IsNotFound(err)).To(BeTrue())
		})

		Eventually(func(g Gomega) {
			fetched, err := scenarioLoader.GetScenario(ctx, k8sClient, scenario.Name, namespace)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(fetched.Spec.ResolverRef.Resolver).To(Equal("bundle"))
			g.Expect(fetched.APIVersion).To(Equal(konfluxv1beta2.GroupVersion.String()))
			g.Expect(keys.StyleOf(fetched)).To(Equal(keys.StyleNew))
		}, "5s").Should(Succeed())
	})

	It("falls back to appstudio.redhat.com when the konflux-ci.dev scenario is absent", func() {
		scenario := &v1beta2.IntegrationTestScenario{
			ObjectMeta: metav1.ObjectMeta{Name: "scenario-appstudio-only", Namespace: namespace},
			Spec:       gitScenarioSpec("git", owner, false),
		}
		Expect(k8sClient.Create(ctx, scenario)).To(Succeed())
		DeferCleanup(func() {
			err := k8sClient.Delete(ctx, scenario)
			Expect(err == nil || k8serrors.IsNotFound(err)).To(BeTrue())
		})

		Eventually(func(g Gomega) {
			fetched, err := scenarioLoader.GetScenario(ctx, k8sClient, scenario.Name, namespace)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(fetched.Spec.ResolverRef.Resolver).To(Equal("git"))
			g.Expect(keys.StyleOf(fetched)).To(Equal(keys.StyleOld))
		}, "5s").Should(Succeed())
	})

	It("uses the konflux-ci.dev scenario when both names exist in one namespace", func() {
		appstudioScenario := &v1beta2.IntegrationTestScenario{
			ObjectMeta: metav1.ObjectMeta{Name: "scenario-both-groups", Namespace: namespace},
			Spec:       gitScenarioSpec("git", owner, false),
		}
		konfluxScenario := &konfluxv1beta2.IntegrationTestScenario{
			ObjectMeta: metav1.ObjectMeta{Name: "scenario-both-groups", Namespace: namespace},
			Spec:       gitScenarioSpec("bundle", owner, false),
		}
		Expect(k8sClient.Create(ctx, appstudioScenario)).To(Succeed())
		Expect(k8sClient.Create(ctx, konfluxScenario)).To(Succeed())
		DeferCleanup(func() {
			err := k8sClient.Delete(ctx, appstudioScenario)
			Expect(err == nil || k8serrors.IsNotFound(err)).To(BeTrue())
			err = k8sClient.Delete(ctx, konfluxScenario)
			Expect(err == nil || k8serrors.IsNotFound(err)).To(BeTrue())
		})

		Eventually(func(g Gomega) {
			fetched, err := scenarioLoader.GetScenario(ctx, k8sClient, "scenario-both-groups", namespace)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(fetched.Spec.ResolverRef.Resolver).To(Equal("bundle"))
			g.Expect(fetched.APIVersion).To(Equal(konfluxv1beta2.GroupVersion.String()))
		}, "5s").Should(Succeed())
	})

	It("returns not found when the scenario is absent from both groups", func() {
		fetched, err := scenarioLoader.GetScenario(ctx, k8sClient, "scenario-missing", namespace)
		Expect(k8serrors.IsNotFound(err)).To(BeTrue())
		Expect(fetched).To(BeNil())
	})

	It("lists scenarios from both groups and keeps one object when the name collides", func() {
		appstudioScenario := &v1beta2.IntegrationTestScenario{
			ObjectMeta: metav1.ObjectMeta{Name: "scenario-list-old", Namespace: namespace},
			Spec:       gitScenarioSpec("git", owner, false),
		}
		konfluxScenario := &konfluxv1beta2.IntegrationTestScenario{
			ObjectMeta: metav1.ObjectMeta{Name: "scenario-list-new", Namespace: namespace},
			Spec:       gitScenarioSpec("bundle", owner, false),
		}
		collisionOld := &v1beta2.IntegrationTestScenario{
			ObjectMeta: metav1.ObjectMeta{Name: "scenario-list-both", Namespace: namespace},
			Spec:       gitScenarioSpec("git", owner, false),
		}
		collisionNew := &konfluxv1beta2.IntegrationTestScenario{
			ObjectMeta: metav1.ObjectMeta{Name: "scenario-list-both", Namespace: namespace},
			Spec:       gitScenarioSpec("bundle", owner, false),
		}
		Expect(k8sClient.Create(ctx, appstudioScenario)).To(Succeed())
		Expect(k8sClient.Create(ctx, konfluxScenario)).To(Succeed())
		Expect(k8sClient.Create(ctx, collisionOld)).To(Succeed())
		Expect(k8sClient.Create(ctx, collisionNew)).To(Succeed())
		DeferCleanup(func() {
			for _, obj := range []client.Object{appstudioScenario, konfluxScenario, collisionOld, collisionNew} {
				err := k8sClient.Delete(ctx, obj)
				Expect(err == nil || k8serrors.IsNotFound(err)).To(BeTrue())
			}
		})

		Eventually(func(g Gomega) {
			scenarios, err := scenarioLoader.GetAllIntegrationTestScenariosForApplication(ctx, k8sClient, &oldapplicationapiv1alpha1.Application{
				ObjectMeta: metav1.ObjectMeta{Name: owner, Namespace: namespace},
			})
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(scenarios).NotTo(BeNil())
			byName := map[string]v1beta2.IntegrationTestScenario{}
			for _, scenario := range *scenarios {
				byName[scenario.Name] = scenario
			}
			g.Expect(byName).To(HaveKey("scenario-list-old"))
			g.Expect(byName).To(HaveKey("scenario-list-new"))
			g.Expect(byName["scenario-list-both"].Spec.ResolverRef.Resolver).To(Equal("bundle"))
			g.Expect(byName["scenario-list-new"].APIVersion).To(Equal(konfluxv1beta2.GroupVersion.String()))
		}, "5s").Should(Succeed())
	})

	It("lists component group scenarios from the konflux-ci.dev group", func() {
		scenario := &konfluxv1beta2.IntegrationTestScenario{
			ObjectMeta: metav1.ObjectMeta{Name: "scenario-konflux-cg", Namespace: namespace},
			Spec:       gitScenarioSpec("bundle", "scenario-group-cg", true),
		}
		Expect(k8sClient.Create(ctx, scenario)).To(Succeed())
		DeferCleanup(func() {
			err := k8sClient.Delete(ctx, scenario)
			Expect(err == nil || k8serrors.IsNotFound(err)).To(BeTrue())
		})

		componentGroup := &konfluxv1beta2.ComponentGroup{}
		componentGroup.Name = "scenario-group-cg"
		componentGroup.Namespace = namespace
		Eventually(func(g Gomega) {
			scenarios, err := scenarioLoader.GetAllIntegrationTestScenariosForComponentGroup(ctx, k8sClient, componentGroup)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(scenarios).NotTo(BeNil())
			names := make([]string, 0, len(*scenarios))
			for _, item := range *scenarios {
				names = append(names, item.Name)
			}
			g.Expect(names).To(ContainElement("scenario-konflux-cg"))
		}, "5s").Should(Succeed())
	})

	It("falls back when GET on the konflux-ci.dev scenario is forbidden", func() {
		appstudioScenario := &v1beta2.IntegrationTestScenario{
			ObjectMeta: metav1.ObjectMeta{Name: "scenario-forbidden-new", Namespace: namespace},
			Spec:       gitScenarioSpec("git", owner, false),
		}
		cl := fakeScenarioClient(appstudioScenario, func(obj client.Object) error {
			if _, ok := obj.(*konfluxv1beta2.IntegrationTestScenario); ok {
				return k8serrors.NewForbidden(schema.GroupResource{Group: "konflux-ci.dev", Resource: "integrationtestscenarios"}, appstudioScenario.Name, errors.New("forbidden"))
			}
			return nil
		})

		fetched, err := scenarioLoader.GetScenario(ctx, cl, appstudioScenario.Name, namespace)
		Expect(err).NotTo(HaveOccurred())
		Expect(fetched.Spec.ResolverRef.Resolver).To(Equal("git"))
	})

	It("returns an error when the konflux-ci.dev GET fails for another reason", func() {
		cl := fakeScenarioClient(nil, func(obj client.Object) error {
			if _, ok := obj.(*konfluxv1beta2.IntegrationTestScenario); ok {
				return errors.New("konflux api unavailable")
			}
			return nil
		})

		fetched, err := scenarioLoader.GetScenario(ctx, cl, "scenario-broken", namespace)
		Expect(err).To(MatchError(ContainSubstring("konflux api unavailable")))
		Expect(fetched).To(BeNil())
	})

	It("returns the konflux scenario when the appstudio GET fails", func() {
		konfluxScenario := &konfluxv1beta2.IntegrationTestScenario{
			ObjectMeta: metav1.ObjectMeta{Name: "scenario-appstudio-error", Namespace: namespace},
			Spec:       gitScenarioSpec("bundle", owner, false),
		}
		scheme := runtime.NewScheme()
		Expect(v1beta2.AddToScheme(scheme)).To(Succeed())
		Expect(konfluxv1beta2.AddToScheme(scheme)).To(Succeed())
		cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(konfluxScenario).WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*v1beta2.IntegrationTestScenario); ok {
					return errors.New("appstudio api unavailable")
				}
				return c.Get(ctx, key, obj, opts...)
			},
		}).Build()

		fetched, err := scenarioLoader.GetScenario(ctx, cl, konfluxScenario.Name, namespace)
		Expect(err).NotTo(HaveOccurred())
		Expect(fetched.APIVersion).To(Equal(konfluxv1beta2.GroupVersion.String()))
		Expect(fetched.Spec.ResolverRef.Resolver).To(Equal("bundle"))
	})

	It("returns the appstudio GET error when the konflux scenario is absent", func() {
		cl := fakeScenarioClient(nil, func(obj client.Object) error {
			switch obj.(type) {
			case *konfluxv1beta2.IntegrationTestScenario:
				return k8serrors.NewNotFound(schema.GroupResource{Group: "konflux-ci.dev", Resource: "integrationtestscenarios"}, "scenario-appstudio-down")
			case *v1beta2.IntegrationTestScenario:
				return errors.New("appstudio api unavailable")
			default:
				return nil
			}
		})

		fetched, err := scenarioLoader.GetScenario(ctx, cl, "scenario-appstudio-down", namespace)
		Expect(err).To(MatchError(ContainSubstring("appstudio api unavailable")))
		Expect(fetched).To(BeNil())
	})

	It("returns an error when listing appstudio scenarios fails", func() {
		cl := scenarioListClient(func(list client.ObjectList) error {
			if _, ok := list.(*v1beta2.IntegrationTestScenarioList); ok {
				return errors.New("appstudio list failed")
			}
			return nil
		})
		application := &oldapplicationapiv1alpha1.Application{}
		application.Name = owner
		application.Namespace = namespace

		scenarios, err := scenarioLoader.GetAllIntegrationTestScenariosForApplication(ctx, cl, application)
		Expect(err).To(MatchError(ContainSubstring("appstudio list failed")))
		Expect(scenarios).To(BeNil())
	})

	It("returns an error when listing konflux scenarios fails", func() {
		cl := scenarioListClient(func(list client.ObjectList) error {
			if _, ok := list.(*konfluxv1beta2.IntegrationTestScenarioList); ok {
				return errors.New("konflux list failed")
			}
			return nil
		})
		group := &konfluxv1beta2.ComponentGroup{}
		group.Name = owner
		group.Namespace = namespace

		scenarios, err := scenarioLoader.GetAllIntegrationTestScenariosForComponentGroup(ctx, cl, group)
		Expect(err).To(MatchError(ContainSubstring("konflux list failed")))
		Expect(scenarios).To(BeNil())
	})
})

func fakeScenarioClient(appstudioScenario *v1beta2.IntegrationTestScenario, getHook func(client.Object) error) client.Client {
	scheme := runtime.NewScheme()
	Expect(v1beta2.AddToScheme(scheme)).To(Succeed())
	Expect(konfluxv1beta2.AddToScheme(scheme)).To(Succeed())
	builder := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if err := getHook(obj); err != nil {
				return err
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})
	if appstudioScenario != nil {
		builder = builder.WithObjects(appstudioScenario)
	}
	return builder.Build()
}

func scenarioListClient(listHook func(client.ObjectList) error) client.Client {
	scheme := runtime.NewScheme()
	Expect(v1beta2.AddToScheme(scheme)).To(Succeed())
	Expect(konfluxv1beta2.AddToScheme(scheme)).To(Succeed())
	return fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
		List: func(_ context.Context, _ client.WithWatch, list client.ObjectList, _ ...client.ListOption) error {
			return listHook(list)
		},
	}).Build()
}
