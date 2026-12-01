package framework

import (
	"context"
	"regexp"
	"strings"
	"time"

	"github.com/konflux-ci/integration-service/e2e-tests/pkg/logs"

	ginkgo "github.com/onsi/ginkgo/v2"
	tektonv1 "github.com/tektoncd/pipeline/pkg/apis/pipeline/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"
)

func ReportFailure(f **Framework) func() {
	namespaces := map[string]string{
		"Build Service":       "build-service",
		"JVM Build Service":   "jvm-build-service",
		"Application Service": "application-service",
		"Image Controller":    "image-controller",
		"Integration Service": "integration-service",
		"Tekton Pipelines":    "tekton-pipelines"}

	return func() {
		if !ginkgo.CurrentSpecReport().Failed() {
			return
		}

		fwk := *f
		if fwk == nil {
			return
		}

		if err := logs.StoreTestTiming(); err != nil {
			ginkgo.GinkgoWriter.Printf("failed to store test timing: %v\n", err)
		}

		allArtifacts := make(map[string][]byte)

		// Pod logs from the platform namespaces plus the spec's own namespace (where the
		// build/integration PipelineRuns under test live).
		podLogNamespaces := make([]string, 0, len(namespaces)+1)
		for _, namespace := range namespaces {
			podLogNamespaces = append(podLogNamespaces, namespace)
		}
		if fwk.UserNamespace != "" {
			podLogNamespaces = append(podLogNamespaces, fwk.UserNamespace)
		}

		for _, namespace := range podLogNamespaces {
			podList, err := fwk.AsKubeAdmin.CommonController.ListAllPods(namespace)
			if err != nil {
				ginkgo.GinkgoWriter.Printf("failed to list pods in namespace %s: %v\n", namespace, err)
				continue
			}

			for _, pod := range podList.Items {
				podLogs := fwk.AsKubeAdmin.CommonController.GetPodLogs(&pod)

				for podName, log := range podLogs {
					if filteredLogs := FilterLogs(string(log), ginkgo.CurrentSpecReport().StartTime); filteredLogs != "" {
						allArtifacts[podName] = []byte(filteredLogs)
					}
				}
			}
		}

		// Dump the Tekton objects and events from the spec namespace. The build PipelineRun is
		// the system under test for many specs; its metadata.managedFields reveal which
		// controller last wrote its annotations (e.g. chains.tekton.dev/signed).
		if fwk.UserNamespace != "" {
			dumpTektonObjectsAndEvents(fwk, fwk.UserNamespace, allArtifacts)
		}

		if err := logs.StoreArtifacts(allArtifacts); err != nil {
			ginkgo.GinkgoWriter.Printf("failed to store failure artifacts: %v\n", err)
		}
	}
}

// dumpTektonObjectsAndEvents stores the PipelineRuns, TaskRuns and Events of a namespace as YAML
// artifacts so a failed spec can be debugged from the collected bundle. It never fails the
// spec; collection errors are only logged.
func dumpTektonObjectsAndEvents(fwk *Framework, namespace string, artifacts map[string][]byte) {
	restClient := fwk.AsKubeAdmin.CommonController.KubeRest()

	pipelineRunList := &tektonv1.PipelineRunList{}
	if err := restClient.List(context.Background(), pipelineRunList, client.InNamespace(namespace)); err != nil {
		ginkgo.GinkgoWriter.Printf("failed to list PipelineRuns in %s: %v\n", namespace, err)
	} else {
		for idx := range pipelineRunList.Items {
			plr := &pipelineRunList.Items[idx]
			if data, err := yaml.Marshal(plr); err == nil {
				artifacts["pipelineRun-"+plr.Name+".yaml"] = data
			}
		}
	}

	taskRunList := &tektonv1.TaskRunList{}
	if err := restClient.List(context.Background(), taskRunList, client.InNamespace(namespace)); err != nil {
		ginkgo.GinkgoWriter.Printf("failed to list TaskRuns in %s: %v\n", namespace, err)
	} else if data, err := yaml.Marshal(taskRunList.Items); err == nil {
		artifacts["taskruns.yaml"] = data
	}

	eventList, err := fwk.AsKubeAdmin.CommonController.KubeInterface().CoreV1().Events(namespace).List(context.Background(), metav1.ListOptions{})
	if err != nil {
		ginkgo.GinkgoWriter.Printf("failed to list Events in %s: %v\n", namespace, err)
	} else if data, err := yaml.Marshal(eventList.Items); err == nil {
		artifacts["events.yaml"] = data
	}
}

func FilterLogs(logs string, start time.Time) string {

	//bit of a hack, the logs are in different formats and are not always valid JSON
	//just look for RFC 3339 dates line by line, once we find one after the start time dump the
	//rest of the lines
	lines := strings.Split(logs, "\n")
	ret := []string{}
	rfc3339Pattern := `(\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(\.\d+)?(Z|[+-]\d{2}:\d{2}))`

	re := regexp.MustCompile(rfc3339Pattern)
	for pos, i := range lines {
		match := re.FindStringSubmatch(i)

		if match != nil {
			dateString := match[1]
			ts, err := time.Parse(time.RFC3339, dateString)
			if err != nil {
				ret = append(ret, "Invalid Time, unable to parse date: "+i)
			} else if ts.Equal(start) || ts.After(start) {
				ret = append(ret, lines[pos:]...)
				break
			}
		}
	}

	return strings.Join(ret, "\n")
}
