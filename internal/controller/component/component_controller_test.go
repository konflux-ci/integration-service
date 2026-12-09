package component

import (
	"reflect"
	"time"

	"k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/metrics/server"
	crwebhook "sigs.k8s.io/controller-runtime/pkg/webhook"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	ctrl "sigs.k8s.io/controller-runtime"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	applicationapiv1alpha1 "github.com/konflux-ci/application-api/api/konflux/v1alpha1"
	"github.com/konflux-ci/integration-service/helpers"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientsetscheme "k8s.io/client-go/kubernetes/scheme"
	klog "k8s.io/klog/v2"
)

var _ = Describe("ComponentController", Ordered, func() {
	var (
		manager             ctrl.Manager
		componentReconciler *Reconciler
		scheme              runtime.Scheme
		req                 ctrl.Request
		hasComp             *applicationapiv1alpha1.Component
	)
	const (
		SampleRepoLink = "https://github.com/devfile-samples/devfile-sample-java-springboot-basic"
	)

	BeforeAll(func() {

		hasComp = &applicationapiv1alpha1.Component{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "component-sample",
				Namespace: "default",
			},
			Spec: applicationapiv1alpha1.ComponentSpec{
				Source: applicationapiv1alpha1.ComponentSource{
					GitURL: SampleRepoLink,
				},
			},
		}
		Expect(k8sClient.Create(ctx, hasComp)).Should(Succeed())

		req = ctrl.Request{
			NamespacedName: types.NamespacedName{
				Namespace: "default",
				Name:      hasComp.Name,
			},
		}

		webhookInstallOptions := &testEnv.WebhookInstallOptions

		klog.Info(webhookInstallOptions.LocalServingHost)
		klog.Info(webhookInstallOptions.LocalServingPort)
		klog.Info(webhookInstallOptions.LocalServingCertDir)

		var err error
		manager, err = ctrl.NewManager(cfg, ctrl.Options{
			Scheme: clientsetscheme.Scheme,
			WebhookServer: crwebhook.NewServer(crwebhook.Options{
				CertDir: webhookInstallOptions.LocalServingCertDir,
				Host:    webhookInstallOptions.LocalServingHost,
				Port:    webhookInstallOptions.LocalServingPort,
			}),
			Metrics: server.Options{
				BindAddress: "0", // disables metrics
			},
			LeaderElection: false,
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(err).ToNot(HaveOccurred())

		componentReconciler = NewComponentReconciler(k8sClient, &logf.Log, &scheme)
	})
	AfterAll(func() {
		err := k8sClient.Delete(ctx, hasComp)
		Expect(err == nil || errors.IsNotFound(err)).To(BeTrue())
	})

	It("can create and return a new Reconciler object", func() {
		Expect(reflect.TypeOf(componentReconciler)).To(Equal(reflect.TypeOf(&Reconciler{})))
	})

	It("reconciles an existing Component and ensures the integration pipeline ServiceAccount", func() {
		accountName := helpers.ComponentIntegrationPipelineServiceAccountName(hasComp.Name)
		accountKey := types.NamespacedName{Name: accountName, Namespace: "default"}
		Eventually(func() error {
			return k8sClient.Get(ctx, req.NamespacedName, &applicationapiv1alpha1.Component{})
		}, time.Second*10).Should(Succeed())

		result, err := componentReconciler.Reconcile(ctx, req)
		Expect(err).ToNot(HaveOccurred())
		Expect(result).To(Equal(ctrl.Result{}))

		sa := &corev1.ServiceAccount{}
		rb := &rbacv1.RoleBinding{}
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, accountKey, sa)).To(Succeed())
			g.Expect(sa.OwnerReferences).To(HaveLen(1))
			g.Expect(sa.OwnerReferences[0].UID).To(Equal(hasComp.UID))
			g.Expect(k8sClient.Get(ctx, accountKey, rb)).To(Succeed())
			g.Expect(rb.OwnerReferences).To(HaveLen(1))
			g.Expect(rb.OwnerReferences[0].UID).To(Equal(hasComp.UID))
		}, time.Second*10).Should(Succeed())

		// envtest has no garbage collector
		Expect(k8sClient.Delete(ctx, sa)).Should(Succeed())
		Expect(k8sClient.Delete(ctx, rb)).Should(Succeed())
	})

	It("can fail when Reconcile fails to prepare the adapter when Component is not found", func() {
		Expect(k8sClient.Delete(ctx, hasComp)).Should(Succeed())
		Eventually(func() error {
			_, err := componentReconciler.Reconcile(ctx, req)
			return err
		}).Should(Succeed())
	})

	It("can Reconcile function prepare the adapter and return the result of the reconcile handling operation", func() {
		req := ctrl.Request{
			NamespacedName: types.NamespacedName{
				Name:      "non-existent",
				Namespace: "default",
			},
		}
		result, err := componentReconciler.Reconcile(ctx, req)
		Expect(reflect.TypeOf(result)).To(Equal(reflect.TypeOf(reconcile.Result{})))
		Expect(err).ToNot(HaveOccurred())
	})

	It("can setup a new controller manager via SetupController", func() {
		Expect(SetupController(manager, &logf.Log)).To(Succeed())
	})
})
