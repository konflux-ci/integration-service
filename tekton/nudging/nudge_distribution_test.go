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

package nudging_test

import (
	"github.com/konflux-ci/integration-service/tekton/nudging"
	releasev1alpha1 "github.com/konflux-ci/release-service/api/v1alpha1"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

var _ = Describe("ResolveDistributionRepositories", func() {
	const (
		tenantNamespace = "rhel-bootc-operator-tenant"
		componentName   = "bootc-operator"
	)

	releasePlanAdmission := func(origin, data string) releasev1alpha1.ReleasePlanAdmission {
		return releasev1alpha1.ReleasePlanAdmission{
			ObjectMeta: metav1.ObjectMeta{Name: "rpa", Namespace: "rhtap-releng-tenant"},
			Spec: releasev1alpha1.ReleasePlanAdmissionSpec{
				Origin: origin,
				Data:   &runtime.RawExtension{Raw: []byte(data)},
			},
		}
	}

	mappingFor := func(data string) string {
		return `{"mapping":{"components":[` + data + `]}}`
	}

	It("keeps a repository that already uses the release registry verbatim", func() {
		rpa := releasePlanAdmission(tenantNamespace,
			mappingFor(`{"name":"bootc-operator","repositories":[{"url":"registry.redhat.io/rhel10/bootc-rhel10-operator"}]}`))

		Expect(nudging.ResolveDistributionRepositories([]releasev1alpha1.ReleasePlanAdmission{rpa}, tenantNamespace, componentName)).
			To(Equal([]string{"registry.redhat.io/rhel10/bootc-rhel10-operator"}))
	})

	It("derives registry.redhat.io and registry.stage.redhat.io from release repository conventions", func() {
		rpa := releasePlanAdmission(tenantNamespace,
			mappingFor(`{"name":"bootc-operator","repositories":[`+
				`{"url":"quay.io/redhat-prod/rhel10----bootc-rhel10-operator"},`+
				`{"url":"quay.io/redhat-pending/rhel10----bootc-rhel10-operator"}]}`))

		Expect(nudging.ResolveDistributionRepositories([]releasev1alpha1.ReleasePlanAdmission{rpa}, tenantNamespace, componentName)).
			To(Equal([]string{
				"quay.io/redhat-prod/rhel10----bootc-rhel10-operator",
				"registry.redhat.io/rhel10/bootc-rhel10-operator",
				"quay.io/redhat-pending/rhel10----bootc-rhel10-operator",
				"registry.stage.redhat.io/rhel10/bootc-rhel10-operator",
			}))
	})

	It("ignores ReleasePlanAdmissions that originate from another namespace", func() {
		rpa := releasePlanAdmission("another-tenant",
			mappingFor(`{"name":"bootc-operator","repositories":[{"url":"registry.redhat.io/rhel10/bootc-rhel10-operator"}]}`))

		Expect(nudging.ResolveDistributionRepositories([]releasev1alpha1.ReleasePlanAdmission{rpa}, tenantNamespace, componentName)).
			To(BeNil())
	})

	It("only returns repositories mapped to the component that built", func() {
		rpa := releasePlanAdmission(tenantNamespace,
			mappingFor(`{"name":"bootc-operator-helm-charts","repositories":[{"url":"registry.redhat.io/rhel10/bootc-operator-helm-charts"}]}`))

		Expect(nudging.ResolveDistributionRepositories([]releasev1alpha1.ReleasePlanAdmission{rpa}, tenantNamespace, componentName)).
			To(BeNil())
	})

	It("deduplicates repositories mapped by several ReleasePlanAdmissions", func() {
		first := releasePlanAdmission(tenantNamespace,
			mappingFor(`{"name":"bootc-operator","repositories":[{"url":"registry.redhat.io/rhel10/bootc-rhel10-operator"}]}`))
		second := releasePlanAdmission(tenantNamespace,
			mappingFor(`{"name":"bootc-operator","repositories":[{"url":"registry.redhat.io/rhel10/bootc-rhel10-operator"}]}`))

		Expect(nudging.ResolveDistributionRepositories([]releasev1alpha1.ReleasePlanAdmission{first, second}, tenantNamespace, componentName)).
			To(Equal([]string{"registry.redhat.io/rhel10/bootc-rhel10-operator"}))
	})

	It("skips ReleasePlanAdmissions without usable data", func() {
		noData := releasePlanAdmission(tenantNamespace, "")
		noData.Spec.Data = nil
		malformed := releasePlanAdmission(tenantNamespace, "not-json")

		Expect(nudging.ResolveDistributionRepositories([]releasev1alpha1.ReleasePlanAdmission{noData, malformed}, tenantNamespace, componentName)).
			To(BeNil())
	})

	It("returns nothing when the component is not mapped by any ReleasePlanAdmission", func() {
		Expect(nudging.ResolveDistributionRepositories(nil, tenantNamespace, componentName)).To(BeNil())
	})
})
