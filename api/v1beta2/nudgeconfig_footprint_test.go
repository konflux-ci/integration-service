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
	nudgeConfigFootprintBudgetBytes       = 614 * 1024
	nudgeConfigStatusBudgetBytes          = 160 * 1024
	nudgeConfigManagedFieldsBudgetBytes   = 222 * 1024
	measuredRelationshipCount             = 2115
	maxActiveBatches                      = 360
	representativeBatchEntries            = 10
	representativeManagedFieldsPerManager = 900
)

// TestRepresentativeNudgeConfigFootprint guards the measured KFLUXSE-655
// footprint. The 2,115 relationships are the low end of the measured
// 2,115-4,096 range. All 360 allowed active batches are present, with 10
// representative accumulated/failed records distributed across them.
//
// managedFields contains separate, nested FieldsV1 ownership trees for the
// controller and kube-apiserver. Its 222 KiB sub-budget reflects the measured
// OpenStack managedFields footprint rather than treating metadata as incidental.
// See docs/nudgeconfig-footprint.md for the sizing table and CRD limits.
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

	if len(status) > nudgeConfigStatusBudgetBytes {
		t.Fatalf("representative NudgeConfig status is %d bytes, exceeding the %d byte budget", len(status), nudgeConfigStatusBudgetBytes)
	}
	if len(managedFields) > nudgeConfigManagedFieldsBudgetBytes {
		t.Fatalf("representative NudgeConfig managedFields is %d bytes, exceeding the %d byte budget", len(managedFields), nudgeConfigManagedFieldsBudgetBytes)
	}
	if len(wholeObject) > nudgeConfigFootprintBudgetBytes {
		t.Fatalf("representative NudgeConfig is %d bytes, exceeding the %d byte budget", len(wholeObject), nudgeConfigFootprintBudgetBytes)
	}
}

func representativeNudgeConfigForFootprintTest() *NudgeConfig {
	now := metav1.NewTime(time.Date(2026, time.November, 24, 12, 0, 0, 0, time.UTC))
	component := strings.Repeat("a", 63)
	pipelineName := strings.Repeat("p", 63)
	repository := strings.Repeat("r", 255)
	distributionRepository := strings.Repeat("d", 255)

	nudgeConfig := &NudgeConfig{
		TypeMeta: metav1.TypeMeta{APIVersion: "konflux-ci.dev/v1beta2", Kind: "NudgeConfig"},
		ObjectMeta: metav1.ObjectMeta{
			Name:      NudgeConfigSingletonName,
			Namespace: "representative-namespace",
			ManagedFields: []metav1.ManagedFieldsEntry{
				representativeManagedFieldsEntry("integration-service-controller", "spec", representativeManagedFieldsPerManager),
				representativeManagedFieldsEntry("kube-apiserver", "status", representativeManagedFieldsPerManager),
			},
		},
	}

	for i := 0; i < measuredRelationshipCount; i++ {
		nudgeConfig.Spec.Nudges = append(nudgeConfig.Spec.Nudges, NudgeRelationship{
			From: ComponentVersion{Component: fmt.Sprintf("source-%04d", i), Version: "v1.0.0"},
			To:   ComponentVersion{Component: fmt.Sprintf("target-%04d", i%maxActiveBatches), Version: "v1.0.0"},
		})
	}
	for batchIndex := 0; batchIndex < maxActiveBatches; batchIndex++ {
		batch := ActiveBatch{
			Target:                   fmt.Sprintf("target-%04d", batchIndex),
			BatchID:                  fmt.Sprintf("batch-%04d", batchIndex),
			Phase:                    BatchPhaseBlocked,
			CreatedAt:                now,
			HardDeadline:             metav1.NewTime(now.Add(4 * time.Hour)),
			ManualRecoveryGeneration: 1,
			Message:                  "waiting for a failed source to be rebuilt",
		}
		if batchIndex < representativeBatchEntries {
			batch.Accumulated = append(batch.Accumulated, AccumulatedEntry{
				From: component, ImageDigest: "sha256:" + strings.Repeat("a", 64),
				BuildPipelineRun: pipelineName, BuiltImageRepository: repository,
				BuiltImageTag: strings.Repeat("t", 128), NudgeFileMatches: strings.Repeat("f", 1024),
				GitRepoAtShaLink:         strings.Repeat("g", 2048),
				DistributionRepositories: []string{distributionRepository, distributionRepository, distributionRepository},
				BuildPipelineRunUID:      "123e4567-e89b-12d3-a456-426614174000",
				BuildServiceAccountName:  component, CapturedAt: now,
			})
			batch.Failed = append(batch.Failed, FailedEntry{
				From: component, BuildPipelineRun: pipelineName,
				Reason: strings.Repeat("x", 1024), CapturedAt: now,
			})
		}
		nudgeConfig.Status.ActiveBatches = append(nudgeConfig.Status.ActiveBatches, batch)
	}
	return nudgeConfig
}

func representativeManagedFieldsEntry(manager, field string, entries int) metav1.ManagedFieldsEntry {
	ownedItems := make(map[string]any, entries)
	for i := 0; i < entries; i++ {
		ownedItems[fmt.Sprintf("k:{\"id\":\"%s-%04d\"}", field, i)] = map[string]any{
			".":      map[string]any{},
			"f:from": map[string]any{"f:component": map[string]any{}, "f:version": map[string]any{}},
			"f:to":   map[string]any{"f:component": map[string]any{}, "f:version": map[string]any{}},
		}
	}
	raw, err := json.Marshal(map[string]any{
		"f:metadata": map[string]any{"f:labels": map[string]any{"f:appstudio.openshift.io/name": map[string]any{}}},
		"f:" + field: map[string]any{"f:entries": ownedItems},
	})
	if err != nil {
		panic(fmt.Sprintf("marshal representative %s managedFields: %v", manager, err))
	}
	return metav1.ManagedFieldsEntry{
		Manager: manager, Operation: metav1.ManagedFieldsOperationApply,
		APIVersion: "konflux-ci.dev/v1beta2", FieldsType: "FieldsV1",
		FieldsV1: &metav1.FieldsV1{Raw: raw},
	}
}
