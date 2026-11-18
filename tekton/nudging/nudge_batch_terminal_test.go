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
	"time"

	"github.com/konflux-ci/integration-service/api/v1beta2"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

var _ = Describe("findOrCreateAcceptingBatch", func() {
	It("replaces a terminal batch for the target while retaining other targets", func() {
		now := metav1.NewTime(time.Now())
		batches := []v1beta2.ActiveBatch{
			{Target: "target", BatchID: "old-failed", Phase: v1beta2.BatchPhaseFailed},
			{Target: "other", BatchID: "other-completed", Phase: v1beta2.BatchPhaseCompleted},
		}

		idx, batch, updated := findOrCreateAcceptingBatch(batches, "target", now, time.Hour, nil)

		Expect(idx).To(Equal(1))
		Expect(batch).To(Equal(&updated[idx]))
		Expect(batch.Target).To(Equal("target"))
		Expect(batch.BatchID).NotTo(Equal("old-failed"))
		Expect(batch.Phase).To(Equal(v1beta2.BatchPhaseAccumulating))
		Expect(updated).To(ConsistOf(
			v1beta2.ActiveBatch{Target: "other", BatchID: "other-completed", Phase: v1beta2.BatchPhaseCompleted},
			*batch,
		))
	})
})
