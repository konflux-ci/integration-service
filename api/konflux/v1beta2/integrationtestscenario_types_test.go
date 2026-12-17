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

package v1beta2

import "testing"

func TestIntegrationTestScenarioOwner(t *testing.T) {
	applicationScenario := &IntegrationTestScenario{Spec: IntegrationTestScenarioSpec{Application: "sample-app"}}
	if !applicationScenario.HasApplication() {
		t.Fatal("HasApplication() = false, want true")
	}
	if applicationScenario.HasComponentGroup() {
		t.Fatal("HasComponentGroup() = true, want false")
	}
	if got := applicationScenario.OwnerName(); got != "sample-app" {
		t.Fatalf("OwnerName() = %q, want sample-app", got)
	}

	groupScenario := &IntegrationTestScenario{Spec: IntegrationTestScenarioSpec{ComponentGroup: "sample-group"}}
	if groupScenario.HasApplication() {
		t.Fatal("HasApplication() = true, want false")
	}
	if !groupScenario.HasComponentGroup() {
		t.Fatal("HasComponentGroup() = false, want true")
	}
	if got := groupScenario.OwnerName(); got != "sample-group" {
		t.Fatalf("OwnerName() = %q, want sample-group", got)
	}

	emptyScenario := &IntegrationTestScenario{}
	if emptyScenario.HasApplication() || emptyScenario.HasComponentGroup() {
		t.Fatal("empty scenario reported an owner")
	}
	if got := emptyScenario.OwnerName(); got != "" {
		t.Fatalf("OwnerName() = %q, want empty", got)
	}
}

func TestTimeoutAnnotations(t *testing.T) {
	tests := map[string]string{
		"pipeline": PipelineTimeoutAnnotation,
		"tasks":    TasksTimeoutAnnotation,
		"finally":  FinallyTimeoutAnnotation,
	}
	want := map[string]string{
		"pipeline": "integration.konflux-ci.dev/pipeline_timeout",
		"tasks":    "integration.konflux-ci.dev/tasks_timeout",
		"finally":  "integration.konflux-ci.dev/finally_timeout",
	}
	for name, got := range tests {
		if got != want[name] {
			t.Errorf("%s timeout annotation = %q, want %q", name, got, want[name])
		}
	}
}
