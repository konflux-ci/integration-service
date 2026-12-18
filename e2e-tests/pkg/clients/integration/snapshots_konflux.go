// TODO: remove this entire file when the integration service creates konflux-ci.dev Snapshots by
// default. These helpers exist only to exercise the konflux-ci.dev apiGroup dual-serve path in e2e
// tests. They mirror an appstudio.redhat.com Snapshot into the konflux-ci.dev apiGroup and read it
// back as the canonical appstudio.redhat.com type so the existing *appstudioApi.Snapshot based check
// helpers can be reused unchanged. Once konflux-ci.dev Snapshots are created by default, this file
// and its callers can simply be deleted.
package integration

import (
	"context"

	konfluxapiv1alpha1 "github.com/konflux-ci/application-api/api/konflux/v1alpha1"
	appstudioApi "github.com/konflux-ci/application-api/api/v1alpha1"
	"github.com/konflux-ci/integration-service/gitops"
	"github.com/konflux-ci/integration-service/pkg/conversion"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// runtimeSnapshotAnnotations are annotations that record the result of a previous reconciliation of
// the source appstudio.redhat.com Snapshot (test results, git reporting state, PR-group/supersession
// bookkeeping, global candidate list status). They must NOT be copied onto the mirrored
// konflux-ci.dev Snapshot: if they are, the controller treats the mirror as already finished (and/or
// superseded) and never creates its own integration PipelineRuns.
var runtimeSnapshotAnnotations = []string{
	gitops.SnapshotTestsStatusAnnotation,
	gitops.SnapshotStatusReportAnnotation,
	gitops.GitReportingFailureAnnotation,
	gitops.PRGroupCreationAnnotation,
	gitops.AddedToGlobalCandidateListAnnotation,
}

// CreateKonfluxSnapshotFromAppstudio creates a konflux-ci.dev Snapshot whose spec, labels and
// annotations mirror the given appstudio.redhat.com Snapshot, under the provided name. In addition to
// stripping server-managed metadata (resourceVersion, UID, ownerReferences, ...) so the Snapshot is
// created fresh, this also clears the source Snapshot's status and any runtime/supersession metadata
// that records the outcome of a previous reconciliation. Without this, the mirror would inherit the
// completed integration-test status (so the controller would skip creating new PipelineRuns) and the
// original PR-group/supersession markers (so it would be treated as superseded). It returns a
// canonical (*appstudioApi.Snapshot) view of the created konflux-ci.dev Snapshot so the existing
// check helpers can be reused unchanged.
func (i *IntegrationController) CreateKonfluxSnapshotFromAppstudio(source *appstudioApi.Snapshot, name string) (*appstudioApi.Snapshot, error) {
	sourceCopy := source.DeepCopy()
	konfluxSnapshot := conversion.ConvertSnapshotOldToNew(*sourceCopy)
	konfluxSnapshot.ObjectMeta = metav1.ObjectMeta{
		Name:        name,
		Namespace:   sourceCopy.Namespace,
		Labels:      sourceCopy.Labels,
		Annotations: sourceCopy.Annotations,
	}

	// Drop any runtime/supersession metadata so the mirror is reconciled as a brand-new Snapshot
	// rather than inheriting the source Snapshot's already-finished test results.
	for _, annotation := range runtimeSnapshotAnnotations {
		delete(konfluxSnapshot.Annotations, annotation)
	}

	// Clear the inherited status; Create does not persist status via the subresource, but zeroing it
	// keeps the local object consistent and prevents the "tests finished" condition from leaking into
	// the returned canonical view.
	konfluxSnapshot.Status = konfluxapiv1alpha1.SnapshotStatus{}

	if err := i.KubeRest().Create(context.Background(), &konfluxSnapshot); err != nil {
		return nil, err
	}
	view := conversion.ConvertSnapshotNewToOld(konfluxSnapshot)
	return &view, nil
}

// GetKonfluxSnapshotAsAppstudioView gets a konflux-ci.dev Snapshot and returns it converted to the
// canonical appstudio.redhat.com type so existing *appstudioApi.Snapshot based check helpers can read
// its current labels, annotations and status.
func (i *IntegrationController) GetKonfluxSnapshotAsAppstudioView(name, namespace string) (*appstudioApi.Snapshot, error) {
	konfluxSnapshot := &konfluxapiv1alpha1.Snapshot{}
	if err := i.KubeRest().Get(context.Background(), types.NamespacedName{Name: name, Namespace: namespace}, konfluxSnapshot); err != nil {
		return nil, err
	}
	view := conversion.ConvertSnapshotNewToOld(*konfluxSnapshot)
	return &view, nil
}

// DeleteKonfluxSnapshot deletes the named konflux-ci.dev Snapshot.
func (i *IntegrationController) DeleteKonfluxSnapshot(name, namespace string) error {
	konfluxSnapshot := &konfluxapiv1alpha1.Snapshot{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
	}
	return i.KubeRest().Delete(context.Background(), konfluxSnapshot)
}
