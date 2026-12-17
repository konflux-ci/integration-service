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

package helpers_test

import (
	"fmt"
	"testing"

	applicationapiv1alpha1 "github.com/konflux-ci/application-api/api/v1alpha1"
	"github.com/konflux-ci/integration-service/api/v1beta2"
	"github.com/konflux-ci/integration-service/helpers"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// BenchmarkFindMissingNudgeConfigReferences measures the stale-reference check that
// runs on NudgeConfig admission and on every successful push build in a namespace
// with a NudgeConfig, against components per namespace (C) and nudge entries (N).
//
//	go test ./helpers/ -run '^$' -bench BenchmarkFindMissingNudgeConfigReferences -benchmem
func BenchmarkFindMissingNudgeConfigReferences(b *testing.B) {
	for _, c := range []int{100, 1000, 2000, 5000} {
		components := make([]applicationapiv1alpha1.Component, c)
		for i := range components {
			components[i] = applicationapiv1alpha1.Component{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("comp-%d", i)}}
		}
		for _, n := range []int{100, 360, 1000, 2048, 4096} {
			nudges := make([]v1beta2.NudgeRelationship, n)
			for i := range nudges {
				// All references resolve (the steady-state case); indices wrap within C.
				nudges[i] = v1beta2.NudgeRelationship{
					From: v1beta2.ComponentVersion{Component: fmt.Sprintf("comp-%d", i%c)},
					To:   v1beta2.ComponentVersion{Component: fmt.Sprintf("comp-%d", (i+1)%c)},
				}
			}
			b.Run(fmt.Sprintf("C=%d/N=%d", c, n), func(b *testing.B) {
				b.ReportAllocs()
				for i := 0; i < b.N; i++ {
					if missing := helpers.FindMissingNudgeConfigReferences(components, nudges); missing.Found() {
						b.Fatalf("unexpected missing references: %s", missing.Message("bench-ns"))
					}
				}
			})
		}
	}
}
