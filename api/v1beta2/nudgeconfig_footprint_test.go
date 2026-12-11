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

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	nudgeConfigFootprintBudgetBytes = 614 * 1024
	representativeActiveBatches     = 8
	representativeEntriesPerBatch   = 8
)

// TestRepresentativeNudgeConfigFootprint documents the serialized JSON budget used
// by KFLUXSE-655. It intentionally includes managedFields because that metadata is
// persisted with the object and counts towards its API-server footprint.
//
// This is a regression fixture, not an admission limit: the API currently permits
// more entries than this representative workload. Choosing whether to reject a
// write, cap controller-owned status, or externalize history is deliberately left
// to the follow-up architecture decision.
func TestRepresentativeNudgeConfigFootprint(t *testing.T) {
	nudgeConfig := representativeNudgeConfigForFootprintTest()
	wholeObject, err := json.Marshal(nudgeConfig)
	if err != nil {
		t.Fatalf("marshal representative NudgeConfig: %v", err)
	}

	status, err := json.Marshal(nudgeConfig.Status)
	if err != nil {
		t.Fatalf("marshal representative NudgeConfig status: %v", err)
	}
	managedFields, err := json.Marshal(nudgeConfig.ManagedFields)
	if err != nil {
		t.Fatalf("marshal representative NudgeConfig managedFields: %v", err)
	}
	t.Logf("representative NudgeConfig footprint: whole=%d bytes, status=%d bytes, managedFields=%d bytes", len(wholeObject), len(status), len(managedFields))

	if len(wholeObject) > nudgeConfigFootprintBudgetBytes {
		t.Fatalf("representative NudgeConfig is %d bytes, exceeding the %d byte budget", len(wholeObject), nudgeConfigFootprintBudgetBytes)
	}
}

func representativeNudgeConfigForFootprintTest() *NudgeConfig {
	const (
		componentNameLength = 63
		versionLength       = 253
		pipelineNameLength  = 63
		repositoryLength    = 255
		tagLength           = 128
		fileMatchLength     = 1024
		gitLinkLength       = 2048
		failureReasonLength = 1024
	)
	now := metav1.NewTime(time.Date(2026, time.November, 24, 12, 0, 0, 0, time.UTC))
	component := strings.Repeat("a", componentNameLength)
	version := strings.Repeat("v", versionLength)
	pipelineName := strings.Repeat("p", pipelineNameLength)
	batchID := strings.Repeat("b", versionLength)
	repository := strings.Repeat("r", repositoryLength)
	distributionRepository := strings.Repeat("d", repositoryLength)

	nudgeConfig := &NudgeConfig{
		TypeMeta: metav1.TypeMeta{APIVersion: "konflux-ci.dev/v1beta2", Kind: "NudgeConfig"},
		ObjectMeta: metav1.ObjectMeta{
			Name:      NudgeConfigSingletonName,
			Namespace: "representative-namespace",
			Annotations: map[string]string{
				"appstudio.openshift.io/application": "representative-application",
			},
			ManagedFields: []metav1.ManagedFieldsEntry{{
				Manager:    "integration-service-controller",
				Operation:  metav1.ManagedFieldsOperationApply,
				APIVersion: "konflux-ci.dev/v1beta2",
				FieldsType: "FieldsV1",
				FieldsV1:   &metav1.FieldsV1{Raw: []byte(fmt.Sprintf(`{%q:{}}`, "f:"+strings.Repeat("m", 48*1024)))},
			}},
		},
	}

	for i := 0; i < 64; i++ {
		nudgeConfig.Spec.Nudges = append(nudgeConfig.Spec.Nudges, NudgeRelationship{
			From: ComponentVersion{Component: component, Version: version},
			To:   ComponentVersion{Component: component, Version: version},
		})
	}
	for batchIndex := 0; batchIndex < representativeActiveBatches; batchIndex++ {
		batch := ActiveBatch{
			Target:       component,
			BatchID:      fmt.Sprintf("%s-%d", batchID, batchIndex),
			Phase:        BatchPhaseBlocked,
			CreatedAt:    now,
			HardDeadline: metav1.NewTime(now.Add(4 * time.Hour)),
			Message:      strings.Repeat("message-", 32),
		}
		for entryIndex := 0; entryIndex < representativeEntriesPerBatch; entryIndex++ {
			batch.Accumulated = append(batch.Accumulated, AccumulatedEntry{
				From:                     component,
				ImageDigest:              "sha256:" + strings.Repeat("a", 64),
				BuildPipelineRun:         pipelineName,
				BuiltImageRepository:     repository,
				BuiltImageTag:            strings.Repeat("t", tagLength),
				NudgeFileMatches:         strings.Repeat("f", fileMatchLength),
				GitRepoAtShaLink:         strings.Repeat("g", gitLinkLength),
				DistributionRepositories: []string{distributionRepository, distributionRepository, distributionRepository},
				BuildPipelineRunUID:      "123e4567-e89b-12d3-a456-426614174000",
				BuildServiceAccountName:  component,
				CapturedAt:               now,
			})
			batch.Failed = append(batch.Failed, FailedEntry{
				From:             component,
				BuildPipelineRun: pipelineName,
				Reason:           strings.Repeat("x", failureReasonLength),
				CapturedAt:       now,
			})
		}
		nudgeConfig.Status.ActiveBatches = append(nudgeConfig.Status.ActiveBatches, batch)
	}
	return nudgeConfig
}
