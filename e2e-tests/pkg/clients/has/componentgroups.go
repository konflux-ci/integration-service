package has

import (
	"context"
	"fmt"
	"time"

	konfluxappv1alpha1 "github.com/konflux-ci/application-api/api/konflux/v1alpha1"
	konfluxv1beta2 "github.com/konflux-ci/integration-service/api/konflux/v1beta2"
	"github.com/konflux-ci/integration-service/e2e-tests/pkg/utils"
	k8sErrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
)

// GetComponentGroup returns a ComponentGroup given a name and namespace from the kubernetes cluster.
func (h *HasController) GetComponentGroup(name string, namespace string) (*konfluxv1beta2.ComponentGroup, error) {
	componentGroup := &konfluxv1beta2.ComponentGroup{}
	if err := h.KubeRest().Get(context.Background(), types.NamespacedName{Name: name, Namespace: namespace}, componentGroup); err != nil {
		return nil, err
	}
	return componentGroup, nil
}

// CreateComponentGroup creates a ComponentGroup in the kubernetes cluster that groups the given
// components (by name) at the given version. The version is the ComponentVersion name (typically the
// branch name like "main"), which must match the build.konflux-ci.dev/version label on the build
// PipelineRuns so the build pipeline controller can associate them with this ComponentGroup.
func (h *HasController) CreateComponentGroup(name, namespace, version string, componentNames ...string) (*konfluxv1beta2.ComponentGroup, error) {
	componentRefs := make([]konfluxv1beta2.ComponentReference, 0, len(componentNames))
	for _, componentName := range componentNames {
		componentRefs = append(componentRefs, konfluxv1beta2.ComponentReference{
			Name: componentName,
			Kind: "component",
			ComponentVersion: konfluxv1beta2.ComponentVersionReference{
				Name: version,
			},
		})
	}

	componentGroup := &konfluxv1beta2.ComponentGroup{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		Spec: konfluxv1beta2.ComponentGroupSpec{
			Components: componentRefs,
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute*1)
	defer cancel()
	if err := h.KubeRest().Create(ctx, componentGroup); err != nil {
		return nil, err
	}

	return componentGroup, nil
}

// DeleteComponentGroup deletes a ComponentGroup resource from the given namespace.
// Optionally, it can avoid returning an error if the resource did not exist:
// - specify 'false', if it's likely the ComponentGroup has already been deleted (for example, because the Namespace was deleted)
func (h *HasController) DeleteComponentGroup(name string, namespace string, reportErrorOnNotFound bool) error {
	componentGroup := konfluxv1beta2.ComponentGroup{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
	}
	if err := h.KubeRest().Delete(context.Background(), &componentGroup); err != nil {
		if !k8sErrors.IsNotFound(err) || (k8sErrors.IsNotFound(err) && reportErrorOnNotFound) {
			return fmt.Errorf("error deleting a component group: %+v", err)
		}
	}
	return utils.WaitUntil(h.ComponentGroupDeleted(&componentGroup), 1*time.Minute)
}

// ComponentGroupDeleted checks if a given ComponentGroup object was deleted successfully from the kubernetes cluster.
func (h *HasController) ComponentGroupDeleted(componentGroup *konfluxv1beta2.ComponentGroup) wait.ConditionFunc {
	return func() (bool, error) {
		_, err := h.GetComponentGroup(componentGroup.Name, componentGroup.Namespace)
		return err != nil && k8sErrors.IsNotFound(err), nil
	}
}

// GetKonfluxComponent returns a konflux-ci.dev Component object from the kubernetes cluster.
func (h *HasController) GetKonfluxComponent(name string, namespace string) (*konfluxappv1alpha1.Component, error) {
	component := &konfluxappv1alpha1.Component{}
	if err := h.KubeRest().Get(context.Background(), types.NamespacedName{Name: name, Namespace: namespace}, component); err != nil {
		return nil, err
	}
	return component, nil
}

// CreateKonfluxComponent creates a konflux-ci.dev Component in the kubernetes cluster. The given
// annotations are applied so image-controller provisions an ImageRepository and build-service keeps
// the component from opening an automatic PaC merge request.
func (h *HasController) CreateKonfluxComponent(name, namespace, gitURL, revision, version string, annotations map[string]string) (*konfluxappv1alpha1.Component, error) {
	component := &konfluxappv1alpha1.Component{
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Namespace:   namespace,
			Annotations: annotations,
		},
		Spec: konfluxappv1alpha1.ComponentSpec{
			Source: konfluxappv1alpha1.ComponentSource{
				GitURL: gitURL,
				Versions: []konfluxappv1alpha1.ComponentVersion{
					{
						Name:     version,
						Revision: revision,
					},
				},
			},
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute*1)
	defer cancel()
	if err := h.KubeRest().Create(ctx, component); err != nil {
		return nil, err
	}

	return component, nil
}

// DeleteKonfluxComponent deletes a konflux-ci.dev Component resource from the given namespace.
func (h *HasController) DeleteKonfluxComponent(name string, namespace string, reportErrorOnNotFound bool) error {
	component := konfluxappv1alpha1.Component{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
	}
	if err := h.KubeRest().Delete(context.Background(), &component); err != nil {
		if !k8sErrors.IsNotFound(err) || (k8sErrors.IsNotFound(err) && reportErrorOnNotFound) {
			return fmt.Errorf("error deleting a konflux-ci.dev component: %+v", err)
		}
	}

	return utils.WaitUntil(h.KonfluxComponentDeleted(&component), 15*time.Minute)
}

// KonfluxComponentDeleted checks if a given konflux-ci.dev Component object was deleted successfully.
func (h *HasController) KonfluxComponentDeleted(component *konfluxappv1alpha1.Component) wait.ConditionFunc {
	return func() (bool, error) {
		_, err := h.GetKonfluxComponent(component.Name, component.Namespace)
		return err != nil && k8sErrors.IsNotFound(err), nil
	}
}
