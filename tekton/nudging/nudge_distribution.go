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
	"regexp"

	"github.com/konflux-ci/integration-service/loader"
	releasev1alpha1 "github.com/konflux-ci/release-service/api/v1alpha1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// release repositories whose URL follows the Konflux release convention are published to
// registry.redhat.io (production) or registry.stage.redhat.io (staging) under a different name.
// The mapping mirrors build-service so both nudging implementations produce the same config.
var (
	prodDistributionRepositoryRegex  = regexp.MustCompile(`^quay\.io/redhat-prod/(.*)----(.*)$`)
	stageDistributionRepositoryRegex = regexp.MustCompile(`^quay\.io/redhat-pending/(.*)----(.*)$`)
)

// releasePlanAdmissionMapping is the subset of ReleasePlanAdmission spec.data used for nudging:
// the repositories each component is released to.
type releasePlanAdmissionMapping struct {
	Mapping struct {
		Components []struct {
			Name         string `json:"name"`
			Repositories []struct {
				URL string `json:"url"`
			} `json:"repositories"`
		} `json:"components"`
	} `json:"mapping"`
}

// GetDistributionRepositories resolves the release repositories of the given component from the
// ReleasePlanAdmissions whose spec.origin points at the component's namespace.
//
// Renovate can only update a released pullspec (for example registry.redhat.io/...) when it is
// told that the pullspec is the same package as the build output, through match strings and
// registry aliases. The returned list is what GenerateRenovateConfig turns into those entries.
func GetDistributionRepositories(ctx context.Context, c client.Client, objectLoader loader.ObjectLoader, namespace, componentName string) ([]string, error) {
	releasePlanAdmissions, err := objectLoader.GetReleasePlanAdmissions(ctx, c)
	if err != nil {
		return nil, fmt.Errorf("listing ReleasePlanAdmissions for namespace %s: %w", namespace, err)
	}
	if releasePlanAdmissions == nil {
		return nil, nil
	}
	return ResolveDistributionRepositories(*releasePlanAdmissions, namespace, componentName), nil
}

// ResolveDistributionRepositories returns the distinct release repositories mapped to componentName
// by the ReleasePlanAdmissions that originate from namespace.
//
// Each repository URL is returned as-is, plus, when it uses the Konflux release convention
// (quay.io/redhat-prod/<ns>----<repo> or quay.io/redhat-pending/<ns>----<repo>), the equivalent
// registry.redhat.io or registry.stage.redhat.io pullspec. ReleasePlanAdmissions with malformed
// spec.data are skipped.
func ResolveDistributionRepositories(releasePlanAdmissions []releasev1alpha1.ReleasePlanAdmission, namespace, componentName string) []string {
	var repositories []string
	seen := make(map[string]struct{})

	add := func(repository string) {
		if repository == "" {
			return
		}
		if _, exists := seen[repository]; exists {
			return
		}
		seen[repository] = struct{}{}
		repositories = append(repositories, repository)
	}

	for i := range releasePlanAdmissions {
		releasePlanAdmission := &releasePlanAdmissions[i]
		if releasePlanAdmission.Spec.Origin != namespace ||
			releasePlanAdmission.Spec.Data == nil ||
			len(releasePlanAdmission.Spec.Data.Raw) == 0 {
			continue
		}

		mapping := releasePlanAdmissionMapping{}
		if err := json.Unmarshal(releasePlanAdmission.Spec.Data.Raw, &mapping); err != nil {
			continue
		}

		for _, component := range mapping.Mapping.Components {
			if component.Name != componentName {
				continue
			}
			for _, repository := range component.Repositories {
				add(repository.URL)
				add(mapToRegistryRedhatIo(repository.URL))
			}
		}
	}

	return repositories
}

// mapToRegistryRedhatIo maps a Konflux release repository to the pullspec it is published under:
// quay.io/redhat-prod/<ns>----<repo> to registry.redhat.io/<ns>/<repo> and
// quay.io/redhat-pending/<ns>----<repo> to registry.stage.redhat.io/<ns>/<repo>.
// It returns an empty string for any other repository.
func mapToRegistryRedhatIo(repository string) string {
	if results := prodDistributionRepositoryRegex.FindStringSubmatch(repository); results != nil {
		return "registry.redhat.io/" + results[1] + "/" + results[2]
	}

	if results := stageDistributionRepositoryRegex.FindStringSubmatch(repository); results != nil {
		return "registry.stage.redhat.io/" + results[1] + "/" + results[2]
	}

	return ""
}
