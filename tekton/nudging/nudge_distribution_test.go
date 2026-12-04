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
	"context"
	"encoding/json"
	"errors"

	"github.com/konflux-ci/integration-service/loader"
	"github.com/konflux-ci/integration-service/tekton/nudging"
	releasev1alpha1 "github.com/konflux-ci/release-service/api/v1alpha1"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// stubReleasePlanAdmissionLoader lets a test control what the RPA lookup returns
// without a cluster. Embedding the interface keeps the loader.ObjectLoader seal.
type stubReleasePlanAdmissionLoader struct {
	loader.ObjectLoader
	releasePlanAdmissions *[]releasev1alpha1.ReleasePlanAdmission
	err                   error
}

func (s stubReleasePlanAdmissionLoader) GetReleasePlanAdmissions(_ context.Context, _ client.Client) (*[]releasev1alpha1.ReleasePlanAdmission, error) {
	return s.releasePlanAdmissions, s.err
}

var _ = Describe("GetDistributionRepositories", func() {
	const (
		tenantNamespace = "rhel-bootc-operator-tenant"
		componentName   = "bootc-operator"
	)

	releasePlanAdmissionsMappedTo := func(component string, repositories ...string) *[]releasev1alpha1.ReleasePlanAdmission {
		repositoryEntries := make([]map[string]string, 0, len(repositories))
		for _, repository := range repositories {
			repositoryEntries = append(repositoryEntries, map[string]string{"url": repository})
		}
		raw, err := json.Marshal(map[string]interface{}{
			"mapping": map[string]interface{}{
				"components": []map[string]interface{}{
					{"name": component, "repositories": repositoryEntries},
				},
			},
		})
		Expect(err).NotTo(HaveOccurred())

		return &[]releasev1alpha1.ReleasePlanAdmission{{
			ObjectMeta: metav1.ObjectMeta{Name: "rpa", Namespace: "rhtap-releng-tenant"},
			Spec: releasev1alpha1.ReleasePlanAdmissionSpec{
				Origin: tenantNamespace,
				Data:   &runtime.RawExtension{Raw: raw},
			},
		}}
	}

	It("returns the repositories resolved from the loaded ReleasePlanAdmissions", func() {
		repositories, err := nudging.GetDistributionRepositories(context.Background(), nil,
			stubReleasePlanAdmissionLoader{releasePlanAdmissions: releasePlanAdmissionsMappedTo(componentName, "registry.redhat.io/rhel10/bootc-rhel10-operator")},
			tenantNamespace, componentName)

		Expect(err).NotTo(HaveOccurred())
		Expect(repositories).To(Equal([]string{"registry.redhat.io/rhel10/bootc-rhel10-operator"}))
	})

	It("wraps a ReleasePlanAdmission listing error", func() {
		_, err := nudging.GetDistributionRepositories(context.Background(), nil,
			stubReleasePlanAdmissionLoader{err: errors.New("transient API error")},
			tenantNamespace, componentName)

		Expect(err).To(MatchError(ContainSubstring("listing ReleasePlanAdmissions")))
	})

	It("returns nothing when the loader returns no list", func() {
		repositories, err := nudging.GetDistributionRepositories(context.Background(), nil,
			stubReleasePlanAdmissionLoader{}, tenantNamespace, componentName)

		Expect(err).NotTo(HaveOccurred())
		Expect(repositories).To(BeNil())
	})
})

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
		emptyData := releasePlanAdmission(tenantNamespace, "")
		emptyData.Spec.Data = &runtime.RawExtension{}
		malformed := releasePlanAdmission(tenantNamespace, "not-json")

		Expect(nudging.ResolveDistributionRepositories([]releasev1alpha1.ReleasePlanAdmission{noData, emptyData, malformed}, tenantNamespace, componentName)).
			To(BeNil())
	})

	It("ignores empty repository URLs", func() {
		rpa := releasePlanAdmission(tenantNamespace,
			mappingFor(`{"name":"bootc-operator","repositories":[{"url":""}]}`))

		Expect(nudging.ResolveDistributionRepositories([]releasev1alpha1.ReleasePlanAdmission{rpa}, tenantNamespace, componentName)).
			To(BeNil())
	})

	It("returns nothing when the component is not mapped by any ReleasePlanAdmission", func() {
		Expect(nudging.ResolveDistributionRepositories(nil, tenantNamespace, componentName)).To(BeNil())
	})
})
