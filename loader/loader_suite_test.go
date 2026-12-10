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

package loader

import (
	"context"
	"go/build"
	"path/filepath"
	"testing"

	"sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/konflux-ci/integration-service/cache"

	toolkit "github.com/konflux-ci/operator-toolkit/test"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"

	ctrl "sigs.k8s.io/controller-runtime"

	applicationapiv1alpha1 "github.com/konflux-ci/application-api/api/konflux/v1alpha1"
	oldapplicationapiv1alpha1 "github.com/konflux-ci/application-api/api/v1alpha1"
	imagerepositoryv1alpha1 "github.com/konflux-ci/image-controller/api/v1alpha1"
	konfluxv1beta2 "github.com/konflux-ci/integration-service/api/konflux/v1beta2"
	integrationbeta2 "github.com/konflux-ci/integration-service/api/v1beta2"
	releasev1alpha1 "github.com/konflux-ci/release-service/api/v1alpha1"
	pacv1alpha1 "github.com/openshift-pipelines/pipelines-as-code/pkg/apis/pipelinesascode/v1alpha1"
	tektonv1 "github.com/tektoncd/pipeline/pkg/apis/pipeline/v1"
	resolutionv1beta1 "github.com/tektoncd/pipeline/pkg/apis/resolution/v1beta1"
	clientsetscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
)

var (
	cfg       *rest.Config
	k8sClient client.Client
	testEnv   *envtest.Environment
	ctx       context.Context
	cancel    context.CancelFunc
)

func TestLoader(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Loader Test Suite")
}

var _ = BeforeSuite(func() {
	logf.SetLogger(zap.New(zap.WriteTo(GinkgoWriter), zap.UseDevMode(true)))
	ctx, cancel = context.WithCancel(context.TODO())

	//adding required CRDs, including tekton for PipelineRun Kind
	testEnv = &envtest.Environment{
		CRDDirectoryPaths: []string{
			filepath.Join("..", "config", "crd", "bases"),
			filepath.Join(
				build.Default.GOPATH,
				"pkg", "mod", toolkit.GetRelativeDependencyPath("tektoncd/pipeline"), "config",
			),
			filepath.Join(
				build.Default.GOPATH,
				"pkg", "mod", toolkit.GetRelativeDependencyPath("tektoncd/pipeline"), "config", "300-crds",
			),
			filepath.Join(
				build.Default.GOPATH,
				"pkg", "mod", toolkit.GetRelativeDependencyPath("application-api"),
				"config", "crd", "bases",
			),
			filepath.Join(
				build.Default.GOPATH,
				"pkg", "mod", toolkit.GetRelativeDependencyPath("image-controller"), "config", "crd", "bases",
			),
			filepath.Join(
				build.Default.GOPATH,
				"pkg", "mod", toolkit.GetRelativeDependencyPath("release-service"), "config", "crd", "bases",
			),
			filepath.Join(
				build.Default.GOPATH,
				"pkg", "mod", toolkit.GetRelativeDependencyPath("openshift-pipelines"), "config",
			),
		},
		ErrorIfCRDPathMissing: true,
	}

	var err error
	cfg, err = testEnv.Start()
	Expect(err).NotTo(HaveOccurred())
	Expect(cfg).NotTo(BeNil())

	Expect(oldapplicationapiv1alpha1.AddToScheme(clientsetscheme.Scheme)).To(Succeed())
	Expect(applicationapiv1alpha1.AddToScheme(clientsetscheme.Scheme)).To(Succeed())
	Expect(tektonv1.AddToScheme(clientsetscheme.Scheme)).To(Succeed())
	Expect(releasev1alpha1.AddToScheme(clientsetscheme.Scheme)).To(Succeed())
	Expect(resolutionv1beta1.AddToScheme(clientsetscheme.Scheme)).To(Succeed())
	Expect(integrationbeta2.AddToScheme(clientsetscheme.Scheme)).To(Succeed())
	Expect(konfluxv1beta2.AddToScheme(clientsetscheme.Scheme)).To(Succeed())
	Expect(pacv1alpha1.AddToScheme(clientsetscheme.Scheme)).To(Succeed())
	Expect(imagerepositoryv1alpha1.AddToScheme(clientsetscheme.Scheme)).To(Succeed())

	k8sManager, _ := ctrl.NewManager(cfg, ctrl.Options{
		Scheme: clientsetscheme.Scheme,
		Metrics: server.Options{
			BindAddress: "0", // disables metrics
		},
		LeaderElection: false,
		// New-style Components are excluded from the production cache. Keep the
		// test manager consistent so a newly-created Component is read directly
		// from the API server instead of racing cache observation.
		Client: client.Options{
			Cache: &client.CacheOptions{
				DisableFor: []client.Object{
					&applicationapiv1alpha1.Component{},
				},
			},
		},
	})

	k8sClient = k8sManager.GetClient()
	go func() {
		defer GinkgoRecover()
		Expect(cache.SetupIntegrationTestScenarioCache(k8sManager)).To(Succeed())
		Expect(cache.SetupIntegrationTestScenarioCacheApplication(k8sManager)).To(Succeed())
		Expect(cache.SetupReleaseCache(k8sManager)).To(Succeed())
		Expect(cache.SetupReleasePlanCache(k8sManager)).To(Succeed())
		Expect(cache.SetupReleasePlanCacheApplication(k8sManager)).To(Succeed())
		Expect(cache.SetupApplicationComponentCache(k8sManager)).To(Succeed())
		Expect(cache.SetupSnapshotCache(k8sManager)).To(Succeed())
		Expect(cache.SetupKonfluxSnapshotCache(k8sManager)).To(Succeed())
		Expect(k8sManager.Start(ctx)).To(Succeed())
	}()
})

var _ = AfterSuite(func() {
	cancel()
	By("tearing down the test environment")
	err := testEnv.Stop()
	Expect(err).NotTo(HaveOccurred())
})
