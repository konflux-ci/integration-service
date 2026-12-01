package integration

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	tektonconsts "github.com/konflux-ci/integration-service/tekton/consts"
	tektonv1 "github.com/tektoncd/pipeline/pkg/apis/pipeline/v1"
	"k8s.io/apimachinery/pkg/labels"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// ListMatchingBuildPipelineRuns returns every build PipelineRun that matches the same label
// selector GetBuildPipelineRun uses, sorted by Status.StartTime ascending. Unlike
// GetBuildPipelineRun it never polls, so it returns immediately and reports every matching
// object (there should normally be exactly one). It exists purely to support diagnostics.
func (i *IntegrationController) ListMatchingBuildPipelineRuns(componentName, applicationName, namespace string) ([]tektonv1.PipelineRun, error) {
	pipelineRunLabels := map[string]string{
		tektonconsts.PipelineRunComponentLabel:   componentName,
		tektonconsts.PipelineRunApplicationLabel: applicationName,
		tektonconsts.PipelineRunTypeLabel:        tektonconsts.PipelineRunBuildType,
	}

	list := &tektonv1.PipelineRunList{}
	if err := i.KubeRest().List(context.Background(), list,
		&client.ListOptions{LabelSelector: labels.SelectorFromSet(pipelineRunLabels), Namespace: namespace}); err != nil {
		return nil, err
	}

	sort.Slice(list.Items, func(a, b int) bool {
		return list.Items[a].Status.StartTime.Before(list.Items[b].Status.StartTime)
	})

	return list.Items, nil
}

// BuildPipelineRunDiagnostics renders everything needed to explain why an annotation
// (typically chains.tekton.dev/signed) is missing on the target build PipelineRun(s): which
// objects matched the selector, their annotations, and their field-manager history. The
// managedFields identifies which controller last wrote metadata/annotations and when, which
// is the key signal for distinguishing "never persisted at create" from "clobbered later by
// a full-object Update from a stale cache".
func BuildPipelineRunDiagnostics(annotationKey string, plrs []tektonv1.PipelineRun) string {
	var b strings.Builder
	fmt.Fprintf(&b, "matched build PipelineRuns: %d (annotation under test: %q)\n", len(plrs), annotationKey)
	if len(plrs) == 0 {
		fmt.Fprintf(&b, "  none matched the label selector - the build PipelineRun may not have been created, or its labels differ from the selector\n")
		return b.String()
	}

	for idx := range plrs {
		plr := &plrs[idx]
		value, found := plr.Annotations[annotationKey]

		startTime := "<nil>"
		if plr.Status.StartTime != nil {
			startTime = plr.Status.StartTime.Format(time.RFC3339)
		}

		fmt.Fprintf(&b, "  - %s/%s resourceVersion=%s generation=%d created=%s startTime=%s succeeded=%s hasAnnotation=%v value=%q\n",
			plr.Namespace, plr.Name, plr.ResourceVersion, plr.Generation,
			plr.CreationTimestamp.Format(time.RFC3339), startTime, pipelineRunSucceeded(plr), found, value)
		fmt.Fprintf(&b, "    annotations: %s\n", formatAnnotations(plr))
		fmt.Fprintf(&b, "    managedFields: %s\n", formatManagedFields(plr))
	}

	return b.String()
}

func pipelineRunSucceeded(plr *tektonv1.PipelineRun) string {
	for _, condition := range plr.Status.Conditions {
		if string(condition.Type) == "Succeeded" {
			return string(condition.Status)
		}
	}
	return "<none>"
}

func formatAnnotations(plr *tektonv1.PipelineRun) string {
	if len(plr.Annotations) == 0 {
		return "{}"
	}

	keys := make([]string, 0, len(plr.Annotations))
	for key := range plr.Annotations {
		keys = append(keys, key)
	}
	sort.Strings(keys)

	parts := make([]string, 0, len(keys))
	for _, key := range keys {
		parts = append(parts, fmt.Sprintf("%s=%q", key, plr.Annotations[key]))
	}
	return "{" + strings.Join(parts, ", ") + "}"
}

// formatManagedFields summarizes who has written the object's metadata/annotations and when.
// A controller that performs a full-object Update from a stale cache shows up here as the
// manager owning "f:metadata"/"f:annotations" at the timestamp the annotation disappeared.
func formatManagedFields(plr *tektonv1.PipelineRun) string {
	if len(plr.ManagedFields) == 0 {
		return "<none>"
	}

	parts := make([]string, 0, len(plr.ManagedFields))
	for _, entry := range plr.ManagedFields {
		wroteMetadata, wroteAnnotations := false, false
		if entry.FieldsV1 != nil {
			raw := string(entry.FieldsV1.Raw)
			wroteMetadata = strings.Contains(raw, `"f:metadata"`)
			wroteAnnotations = strings.Contains(raw, `"f:annotations"`)
		}

		entryTime := "<nil>"
		if entry.Time != nil {
			entryTime = entry.Time.Format(time.RFC3339)
		}

		parts = append(parts, fmt.Sprintf("{manager=%q operation=%q apiVersion=%q subresource=%q time=%s wroteMetadata=%v wroteAnnotations=%v}",
			entry.Manager, entry.Operation, entry.APIVersion, entry.Subresource, entryTime, wroteMetadata, wroteAnnotations))
	}

	return strings.Join(parts, " ")
}
