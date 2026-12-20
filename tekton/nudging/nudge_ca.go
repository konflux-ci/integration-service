package nudging

import (
	"context"
	"fmt"
	"os"

	tektonv1 "github.com/tektoncd/pipeline/pkg/apis/pipeline/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	tektonconsts "github.com/konflux-ci/integration-service/tekton/consts"
	logger "sigs.k8s.io/controller-runtime/pkg/log"
)

// nudgeCA describes the trusted CA bundle a nudge PipelineRun mounts in its Renovate container.
type nudgeCA struct {
	// configMapName is the ConfigMap the pod mounts. Empty means no CA bundle is mounted.
	configMapName string
	// copy is a PipelineRun-owned ConfigMap to create for the pod to mount. It is nil when the
	// tenant namespace's own bundle is mounted directly.
	copy *corev1.ConfigMap
}

// resolveNudgeCA picks the CA bundle for a nudge PipelineRun in namespace.
//
// The tenant namespace's own trusted-ca ConfigMap is mounted directly when it has the bundle, so
// the nudge creates no extra ConfigMap (STONEINTG-1976). Every ConfigMap a nudge adds counts
// against the namespace quota and has to be garbage-collected. Only when the tenant namespace has
// no such bundle does the bundle of the operator namespace get copied into copyName, which is the
// behaviour from before.
func resolveNudgeCA(ctx context.Context, c client.Client, namespace, copyName string) (*nudgeCA, error) {
	log := logger.FromContext(ctx)

	tenantCA := &corev1.ConfigMap{}
	err := c.Get(ctx, types.NamespacedName{Name: tektonconsts.TenantCaConfigMapName, Namespace: namespace}, tenantCA)
	switch {
	case err == nil:
		if tenantCA.Data[tektonconsts.CaConfigMapKey] != "" {
			log.Info("mounting the CA config map of the tenant namespace", "name", tenantCA.Name)
			return &nudgeCA{configMapName: tenantCA.Name}, nil
		}
		log.Info("tenant CA config map has no bundle, falling back to the operator CA bundle", "name", tenantCA.Name)
	case apierrors.IsNotFound(err):
		// The tenant namespace has no CA bundle (a cluster without the injection): fall back.
	default:
		return nil, fmt.Errorf("getting CA config map %s in namespace %s: %w", tektonconsts.TenantCaConfigMapName, namespace, err)
	}

	data, err := operatorCaBundle(ctx, c)
	if err != nil {
		return nil, err
	}
	if data == "" {
		return &nudgeCA{}, nil
	}
	log.Info("copying the CA config map of the operator namespace")
	return &nudgeCA{
		configMapName: copyName,
		copy: &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: copyName, Namespace: namespace},
			Data:       map[string]string{tektonconsts.CaConfigMapKey: data},
		},
	}, nil
}

// operatorCaBundle returns the CA bundle of the operator namespace, or "" when there is none. It
// is both the source of the copy a nudge PipelineRun mounts when its tenant namespace has no
// bundle of its own, and the source for healing the copy an adopted PipelineRun still mounts.
func operatorCaBundle(ctx context.Context, c client.Client) (string, error) {
	operatorNamespace := os.Getenv("INTEGRATION_NS")
	if operatorNamespace == "" {
		operatorNamespace = "integration-service"
	}
	operatorCAs := &corev1.ConfigMapList{}
	if err := c.List(ctx, operatorCAs,
		client.InNamespace(operatorNamespace),
		client.MatchingLabels{tektonconsts.CaConfigMapLabel: "true"},
	); err != nil {
		return "", fmt.Errorf("listing CA config maps in %s namespace: %w", operatorNamespace, err)
	}
	if len(operatorCAs.Items) == 0 {
		return "", nil
	}
	return operatorCAs.Items[0].Data[tektonconsts.CaConfigMapKey], nil
}

// healAdoptedCaMount returns the CA copy ConfigMap to create for an adopted nudge PipelineRun that
// still mounts the pre-STONEINTG-1976 copy (renovate-ca-*) while the freshly resolved CA would
// mount the tenant namespace's own bundle or nothing at all. An adopted PipelineRun's spec cannot
// be changed in place, so the copy it references is created for it, owned by it and
// garbage-collected with it. It returns nil when the PipelineRun mounts no such copy, and also
// when no operator bundle exists to fill one with.
func healAdoptedCaMount(ctx context.Context, c client.Client, adopted *tektonv1.PipelineRun, namespace, copyName string) (*corev1.ConfigMap, error) {
	if adopted == nil || !mountsCaCopy(adopted, copyName) {
		return nil, nil
	}
	data, err := operatorCaBundle(ctx, c)
	if err != nil {
		return nil, err
	}
	if data == "" {
		logger.FromContext(ctx).Info("adopted nudge PipelineRun mounts a CA copy but no operator CA bundle exists to fill it", "name", adopted.Name)
		return nil, nil
	}
	logger.FromContext(ctx).Info("creating the CA copy an adopted nudge PipelineRun still mounts", "name", adopted.Name, "copyName", copyName)
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: copyName, Namespace: namespace},
		Data:       map[string]string{tektonconsts.CaConfigMapKey: data},
	}, nil
}

// mountsCaCopy reports whether the first task of plr mounts the ConfigMap named copyName.
func mountsCaCopy(plr *tektonv1.PipelineRun, copyName string) bool {
	if plr.Spec.PipelineSpec == nil || len(plr.Spec.PipelineSpec.Tasks) == 0 {
		return false
	}
	task := plr.Spec.PipelineSpec.Tasks[0]
	if task.TaskSpec == nil {
		return false
	}
	for _, volume := range task.TaskSpec.Volumes {
		if volume.ConfigMap != nil && volume.ConfigMap.Name == copyName {
			return true
		}
	}
	return false
}

// addTo mounts the CA bundle in the first step of the first task of the PipelineRun.
func (ca *nudgeCA) addTo(plr *tektonv1.PipelineRun) {
	if ca.configMapName == "" {
		return
	}
	taskSpec := plr.Spec.PipelineSpec.Tasks[0].TaskSpec
	taskSpec.Volumes = append(taskSpec.Volumes, corev1.Volume{
		Name: tektonconsts.CaVolumeMountName,
		VolumeSource: corev1.VolumeSource{
			ConfigMap: &corev1.ConfigMapVolumeSource{
				LocalObjectReference: corev1.LocalObjectReference{Name: ca.configMapName},
				Items: []corev1.KeyToPath{{
					Key:  tektonconsts.CaConfigMapKey,
					Path: tektonconsts.CaFilePath,
				}},
			},
		},
	})
	taskSpec.Steps[0].VolumeMounts = append(taskSpec.Steps[0].VolumeMounts, corev1.VolumeMount{
		Name:      tektonconsts.CaVolumeMountName,
		MountPath: tektonconsts.CaMountPath,
		ReadOnly:  true,
	})
}
