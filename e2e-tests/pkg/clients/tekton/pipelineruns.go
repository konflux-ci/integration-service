package tekton

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/konflux-ci/integration-service/e2e-tests/pkg/logs"
	"github.com/konflux-ci/integration-service/e2e-tests/pkg/utils"
	tektonconsts "github.com/konflux-ci/integration-service/tekton/consts"

	pipeline "github.com/tektoncd/pipeline/pkg/apis/pipeline/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/yaml"

	g "github.com/onsi/ginkgo/v2"
)

// CreatePipelineRun creates a tekton pipelineRun and returns the pipelineRun or error
func (t *TektonController) CreatePipelineRun(pipelineRun *pipeline.PipelineRun, ns string) (*pipeline.PipelineRun, error) {
	return t.PipelineClient().TektonV1().PipelineRuns(ns).Create(context.Background(), pipelineRun, metav1.CreateOptions{})
}

// UpdatePipelineRunStatus updates the status subresource for a Tekton PipelineRun.
func (t *TektonController) UpdatePipelineRunStatus(pipelineRun *pipeline.PipelineRun, ns string) (*pipeline.PipelineRun, error) {
	var updated *pipeline.PipelineRun
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		latest, err := t.GetPipelineRun(pipelineRun.Name, ns)
		if err != nil {
			return err
		}

		latest.Status = pipelineRun.Status
		updated, err = t.PipelineClient().TektonV1().PipelineRuns(ns).UpdateStatus(context.Background(), latest, metav1.UpdateOptions{})
		return err
	})
	if err != nil {
		return nil, err
	}
	return updated, nil
}

// createPipelineRunWithStatus creates a PipelineRun, restores a desired status snapshot,
// and marks the restored PipelineRun as signed for test processing.
func (t *TektonController) createPipelineRunWithStatus(pipelineRun *pipeline.PipelineRun, status pipeline.PipelineRunStatus, ns string) (*pipeline.PipelineRun, error) {
	updated, err := t.CreatePipelineRunAndRestoreStatus(pipelineRun, status, ns)
	if err != nil {
		return nil, err
	}

	// Annotating the PLR with the chains signed annotation tells the integration service it can begin processing the PLR
	return t.AnnotatePipelineRunWithRetry(updated.Name, ns, tektonconsts.PipelineRunChainsSignedAnnotation, "true")
}

// CreatePipelineRunAndRestoreStatus creates a PipelineRun and restores a desired status snapshot.
func (t *TektonController) CreatePipelineRunAndRestoreStatus(pipelineRun *pipeline.PipelineRun, status pipeline.PipelineRunStatus, ns string) (*pipeline.PipelineRun, error) {
	logChainsSignedAnnotation("create-payload", pipelineRun.GetName(), ns, pipelineRun.GetAnnotations())
	created, err := t.CreatePipelineRun(pipelineRun, ns)
	if err != nil {
		return nil, err
	}

	// make sure the chains signed annotation exists
	if err := t.setChainsSignedAnnotationIfNotPresent(created.Name, ns, "true"); err != nil {
		return nil, fmt.Errorf(
			"refusing to restore completed status for PipelineRun %s/%s: Chains skip annotation %q could not be persisted, "+
				"so Tekton Chains would attempt to attest this prebuilt PipelineRun: %w",
			ns, created.Name, tektonconsts.PipelineRunChainsSignedAnnotation, err)
	}

	// Final read-back right before restoring the terminal status (the first instant the PLR becomes
	// "done" and visible to Chains). This should always show the annotation present.
	if latest, getErr := t.GetPipelineRun(created.Name, ns); getErr != nil {
		g.GinkgoWriter.Printf("[chains-skip] failed to read back %s/%s before status restore: %v\n", ns, created.Name, getErr)
	} else {
		logChainsSignedAnnotation("before-status-restore", latest.GetName(), ns, latest.GetAnnotations())
	}

	return t.restorePipelineRunStatus(created, status, ns)
}

// logChainsSignedAnnotation emits a debug line describing whether the Chains signed skip annotation
// is present (and its value) on the given PipelineRun at a particular stage of create/restore.
func logChainsSignedAnnotation(stage, pipelineRunName, ns string, annotations map[string]string) {
	if value, ok := annotations[tektonconsts.PipelineRunChainsSignedAnnotation]; ok {
		g.GinkgoWriter.Printf("[chains-skip] [%s] annotation %q=%q PRESENT on %s/%s\n",
			stage, tektonconsts.PipelineRunChainsSignedAnnotation, value, ns, pipelineRunName)
		return
	}
	g.GinkgoWriter.Printf("[chains-skip] [%s] annotation %q ABSENT on %s/%s\n",
		stage, tektonconsts.PipelineRunChainsSignedAnnotation, ns, pipelineRunName)
}

// setChainsSignedAnnotationIfNotPresent guarantees that the chains.tekton.dev/signed skip annotation is present
// on the persisted PipelineRun with the expected value, re-applying it if it was stripped during
// create. It is deliberately verbose in its logging so that, when debugging a run, it is obvious
// whether the annotation survived create, had to be re-applied, or is being actively stripped by a
// webhook (which would be the real root cause of Chains attesting these prebuilt PLRs).
func (t *TektonController) setChainsSignedAnnotationIfNotPresent(pipelineRunName, ns, expectedValue string) error {
	// First read-back: confirm whether the value set on the create payload actually persisted.
	current, err := t.GetPipelineRun(pipelineRunName, ns)
	if err != nil {
		return fmt.Errorf("failed to read back PipelineRun to verify Chains skip annotation: %w", err)
	}
	if got, ok := current.GetAnnotations()[tektonconsts.PipelineRunChainsSignedAnnotation]; ok && got == expectedValue {
		// Happy path: the annotation survived create, so Chains will skip this PLR. Nothing to do.
		g.GinkgoWriter.Printf("[chains-skip] annotation %q=%q present on %s/%s after create\n",
			tektonconsts.PipelineRunChainsSignedAnnotation, expectedValue, ns, pipelineRunName)
		return nil
	}

	// The annotation is missing or has an unexpected value -- most likely stripped by an admission
	// webhook on create. Re-apply it explicitly. If a webhook is actively stripping it, this Update
	// will appear to succeed (webhooks mutate rather than reject) but the value will not stick, which
	// the verification poll below will then catch.
	g.GinkgoWriter.Printf("[chains-skip] annotation %q not durably set on %s/%s after create, re-applying\n",
		tektonconsts.PipelineRunChainsSignedAnnotation, ns, pipelineRunName)
	if _, err := t.AnnotatePipelineRunWithRetry(pipelineRunName, ns, tektonconsts.PipelineRunChainsSignedAnnotation, expectedValue); err != nil {
		return fmt.Errorf("failed to re-apply Chains skip annotation %q: %w", tektonconsts.PipelineRunChainsSignedAnnotation, err)
	}

	// Final verification: poll until the re-applied annotation is durably readable before we let the
	// caller restore the terminal status. If it never sticks, surface a clear error -- that points at
	// a webhook stripping chains.tekton.dev/* and tells the operator the skip approach cannot work as-is.
	pollErr := wait.PollUntilContextTimeout(context.Background(), time.Second, 15*time.Second, true,
		func(ctx context.Context) (bool, error) {
			latest, err := t.GetPipelineRun(pipelineRunName, ns)
			if err != nil {
				// Transient read error: keep polling rather than failing immediately.
				return false, nil
			}
			got, ok := latest.GetAnnotations()[tektonconsts.PipelineRunChainsSignedAnnotation]
			return ok && got == expectedValue, nil
		})
	if pollErr != nil {
		return fmt.Errorf("chains skip annotation %q did not persist on %s/%s after re-applying "+
			"(likely stripped by an admission webhook): %w", tektonconsts.PipelineRunChainsSignedAnnotation, ns, pipelineRunName, pollErr)
	}

	g.GinkgoWriter.Printf("[chains-skip] annotation %q=%q confirmed on %s/%s after re-apply\n",
		tektonconsts.PipelineRunChainsSignedAnnotation, expectedValue, ns, pipelineRunName)
	return nil
}

// CreatePipelineRunWithStatusAndLabels creates a PipelineRun, restores a desired status snapshot,
// marks the restored PipelineRun as signed, and then applies the provided labels. This lets tests
// create pre-built PipelineRuns without labels that trigger controllers until the PipelineRun is
// fully prepared.
func (t *TektonController) CreatePipelineRunWithStatusAndLabels(pipelineRun *pipeline.PipelineRun, status pipeline.PipelineRunStatus, ns string, labels map[string]string) (*pipeline.PipelineRun, error) {
	updated, err := t.createPipelineRunWithStatus(pipelineRun, status, ns)
	if err != nil {
		return nil, err
	}

	return t.ApplyPipelineRunLabelsWithRetry(updated.Name, ns, labels)
}

func (t *TektonController) restorePipelineRunStatus(created *pipeline.PipelineRun, status pipeline.PipelineRunStatus, ns string) (*pipeline.PipelineRun, error) {
	created.Status = status
	return t.UpdatePipelineRunStatus(created, ns)
}

// ApplyPipelineRunLabelsWithRetry updates PipelineRun labels and retries on resourceVersion conflicts.
func (t *TektonController) ApplyPipelineRunLabelsWithRetry(pipelineRunName, ns string, labels map[string]string) (*pipeline.PipelineRun, error) {
	var updated *pipeline.PipelineRun
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		latest, err := t.GetPipelineRun(pipelineRunName, ns)
		if err != nil {
			return err
		}

		if latest.Labels == nil {
			latest.Labels = map[string]string{}
		}
		for key, value := range labels {
			latest.Labels[key] = value
		}
		updated, err = t.PipelineClient().TektonV1().PipelineRuns(ns).Update(context.Background(), latest, metav1.UpdateOptions{})
		return err
	})
	if err != nil {
		return nil, err
	}
	return updated, nil
}

// AnnotatePipelineRunWithRetry updates a PipelineRun annotation and retries on resourceVersion conflicts.
func (t *TektonController) AnnotatePipelineRunWithRetry(pipelineRunName, ns, annotationKey, annotationValue string) (*pipeline.PipelineRun, error) {
	var updated *pipeline.PipelineRun
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		latest, err := t.GetPipelineRun(pipelineRunName, ns)
		if err != nil {
			return err
		}

		if latest.Annotations == nil {
			latest.Annotations = map[string]string{}
		}
		latest.Annotations[annotationKey] = annotationValue
		updated, err = t.PipelineClient().TektonV1().PipelineRuns(ns).Update(context.Background(), latest, metav1.UpdateOptions{})
		return err
	})
	if err != nil {
		return nil, err
	}
	return updated, nil
}

// GetPipelineRun returns a pipelineRun with a given name.
func (t *TektonController) GetPipelineRun(pipelineRunName, namespace string) (*pipeline.PipelineRun, error) {
	return t.PipelineClient().TektonV1().PipelineRuns(namespace).Get(context.Background(), pipelineRunName, metav1.GetOptions{})
}

// GetPipelineRunLogs returns logs of a given pipelineRun.
func (t *TektonController) GetPipelineRunLogs(prefix, pipelineRunName, namespace string) (string, error) {
	podClient := t.KubeInterface().CoreV1().Pods(namespace)
	podList, err := podClient.List(context.Background(), metav1.ListOptions{})
	if err != nil {
		return "", err
	}
	podLog := ""
	for _, pod := range podList.Items {
		if !strings.HasPrefix(pod.Name, prefix) {
			continue
		}
		for _, c := range pod.Spec.InitContainers {
			var err error
			var cLog string
			cLog, err = t.fetchContainerLog(pod.Name, c.Name, namespace)
			podLog = podLog + fmt.Sprintf("\n pod: %s | init container: %s\n", pod.Name, c.Name) + cLog
			if err != nil {
				return podLog, err
			}
		}
		for _, c := range pod.Spec.Containers {
			var err error
			var cLog string
			cLog, err = t.fetchContainerLog(pod.Name, c.Name, namespace)
			podLog = podLog + fmt.Sprintf("\npod: %s | container %s: \n", pod.Name, c.Name) + cLog
			if err != nil {
				return podLog, err
			}
		}
	}
	return podLog, nil
}

func (t *TektonController) fetchContainerLog(podName, containerName, namespace string) (string, error) {
	return utils.GetContainerLogs(t.KubeInterface(), podName, containerName, namespace)
}

// WatchPipelineRunSucceeded waits until the pipelineRun succeeds.
func (t *TektonController) WatchPipelineRunSucceeded(pipelineRunName, namespace string, taskTimeout int) error {
	g.GinkgoWriter.Printf("Waiting for pipeline %q to finish\n", pipelineRunName)
	return utils.WaitUntil(t.CheckPipelineRunSucceeded(pipelineRunName, namespace), time.Duration(taskTimeout)*time.Second)
}

// CheckPipelineRunSucceeded checks if pipelineRun succeeded. Returns error if getting pipelineRun fails.
func (t *TektonController) CheckPipelineRunSucceeded(pipelineRunName, namespace string) wait.ConditionFunc {
	return func() (bool, error) {
		pr, err := t.GetPipelineRun(pipelineRunName, namespace)
		if err != nil {
			return false, err
		}
		if len(pr.Status.Conditions) > 0 {
			for _, c := range pr.Status.Conditions {
				if c.Type == "Succeeded" && c.Status == "True" {
					return true, nil
				}
			}
		}
		return false, nil
	}
}

// StorePipelineRun stores a given PipelineRun as an artifact.
func (t *TektonController) StorePipelineRun(prefix string, pipelineRun *pipeline.PipelineRun) error {
	artifacts := make(map[string][]byte)
	pipelineRunLog, err := t.GetPipelineRunLogs(prefix, pipelineRun.Name, pipelineRun.Namespace)
	if err != nil {
		g.GinkgoWriter.Printf("an error happened during storing pipelineRun log %s:%s: %s\n", pipelineRun.GetNamespace(), pipelineRun.GetName(), err.Error())
	}
	artifacts["pipelineRun-"+pipelineRun.Name+".log"] = []byte(pipelineRunLog)

	pipelineRunYaml, err := yaml.Marshal(pipelineRun)
	if err != nil {
		return err
	}
	artifacts["pipelineRun-"+pipelineRun.Name+".yaml"] = pipelineRunYaml

	if err := logs.StoreArtifacts(artifacts); err != nil {
		return err
	}

	return nil
}

func (t *TektonController) RemoveFinalizerFromPipelineRun(pipelineRun *pipeline.PipelineRun, finalizerName string) error {
	ctx := context.Background()
	kubeClient := t.KubeRest()
	patch := client.MergeFrom(pipelineRun.DeepCopy())
	if ok := controllerutil.RemoveFinalizer(pipelineRun, finalizerName); ok {
		err := kubeClient.Patch(ctx, pipelineRun, patch)
		if err != nil {
			return fmt.Errorf("error occurred while patching the updated PipelineRun after finalizer removal: %v", err)
		}
	}
	return nil
}
