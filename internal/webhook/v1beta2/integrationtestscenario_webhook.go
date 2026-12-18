/*
Copyright 2023 Red Hat Inc.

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
	applicationapiv1alpha1 "github.com/konflux-ci/application-api/api/v1alpha1"
	konfluxv1beta2 "github.com/konflux-ci/integration-service/api/konflux/v1beta2"
	"github.com/konflux-ci/integration-service/api/v1beta2"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"context"
	"errors"
	"fmt"
	neturl "net/url"
	"strings"
)

// nolint:unused
// log is for logging in this package.
var integrationtestscenariolog = logf.Log.WithName("integrationtestscenario-webhook")

func SetupIntegrationTestScenarioWebhookWithManager(mgr ctrl.Manager) error {
	// Use the APIReader (direct, uncached reads) instead of the manager's cached
	// client: admission must not depend on informer cache freshness. A scenario is
	// typically created right after its Application, and the informer-backed cache
	// may not have observed the Application yet, turning a valid create into a
	// hard denial ("could not find application ...").
	apiReader := mgr.GetAPIReader()
	if err := ctrl.NewWebhookManagedBy(mgr).
		For(&v1beta2.IntegrationTestScenario{}).
		WithDefaulter(&IntegrationTestScenarioCustomDefaulter{
			DefaultResolverRefResourceKind: "pipeline",
			apiReader:                      apiReader,
		}).
		WithValidator(&IntegrationTestScenarioCustomValidator{}).
		Complete(); err != nil {
		return err
	}
	return ctrl.NewWebhookManagedBy(mgr).
		For(&konfluxv1beta2.IntegrationTestScenario{}).
		WithDefaulter(&KonfluxIntegrationTestScenarioCustomDefaulter{
			DefaultResolverRefResourceKind: "pipeline",
			apiReader:                      apiReader,
		}).
		WithValidator(&KonfluxIntegrationTestScenarioCustomValidator{}).
		Complete()
}

// IntegrationTestScenarioCustomValidator is a webhook handler and does not need deepcopy methods.
// +k8s:deepcopy-gen=false
type IntegrationTestScenarioCustomValidator struct {
	// TODO(user): Add more fields as needed for validation
}

// IntegrationTestScenarioCustomDefaulter is a webhook handler and does not need deepcopy methods.
// +k8s:deepcopy-gen=false
type IntegrationTestScenarioCustomDefaulter struct {
	DefaultResolverRefResourceKind string
	apiReader                      client.Reader
}

// +kubebuilder:webhook:path=/validate-appstudio-redhat-com-v1beta2-integrationtestscenario,mutating=false,failurePolicy=fail,sideEffects=None,groups=appstudio.redhat.com,resources=integrationtestscenarios,verbs=create;update;delete,versions=v1beta2,name=vintegrationtestscenario.kb.io,admissionReviewVersions=v1

var _ webhook.CustomValidator = &IntegrationTestScenarioCustomValidator{}

// ValidateCreate implements webhook.Validator so a webhook will be registered for the type
func (v *IntegrationTestScenarioCustomValidator) ValidateCreate(ctx context.Context, obj runtime.Object) (warnings admission.Warnings, err error) {
	scenario, ok := obj.(*v1beta2.IntegrationTestScenario)
	if !ok {
		return nil, fmt.Errorf("expected a IntegrationTestScenario object but got %T", obj)
	}

	integrationtestscenariolog.Info("Validating IntegrationTestScenario upon creation", "name", scenario.GetName())

	// Ensure the ownerReference was set by the mutating webhook
	if ref := scenario.GetOwnerReferences(); len(ref) == 0 {
		integrationtestscenariolog.Info("Owner reference not set for scenario", "name", scenario.Name)
		return nil, fmt.Errorf("owner reference not set for scenario '%s' in namespace '%s'", scenario.Name, scenario.Namespace)
	}

	return nil, validateIntegrationTestScenario(scenario.Name, &scenario.Spec)
}

// validateIntegrationTestScenario runs all validations shared by create and update operations.
func validateIntegrationTestScenario(name string, spec *konfluxv1beta2.IntegrationTestScenarioSpec) error {
	// Validate that exactly one of application or componentGroup is specified
	if err := validateOwnerField(spec); err != nil {
		return err
	}

	if err := validateScenarioName(name); err != nil {
		return err
	}

	if err := validateNoUserSuppliedSnapshotParam(spec); err != nil {
		return err
	}

	if err := validateGitResolverParams(spec); err != nil {
		return err
	}

	integrationtestscenariolog.Info("Validated name and params for scenario", "name", name)

	return nil
}

// validateScenarioName ensures the scenario name conforms to the DNS-1035 label format.
func validateScenarioName(name string) error {
	// We use the DNS-1035 format for application names, so ensure it conforms to that specification
	if len(validation.IsDNS1035Label(name)) != 0 {
		return field.Invalid(field.NewPath("metadata").Child("name"), name,
			"an IntegrationTestScenario resource name must start with a lower case "+
				"alphabetical character, be under 63 characters, and can only consist "+
				"of lower case alphanumeric characters or '-'")
	}

	return nil
}

// validateNoUserSuppliedSnapshotParam ensures the SNAPSHOT param is not manually defined.
func validateNoUserSuppliedSnapshotParam(spec *konfluxv1beta2.IntegrationTestScenarioSpec) error {
	// see stoneintg-896
	for _, param := range spec.Params {
		if param.Name == "SNAPSHOT" {
			errString := "an IntegrationTestScenario resource should not have the SNAPSHOT " +
				"param manually defined because it will be atomatically generated " +
				"by the integration service"
			integrationtestscenariolog.Info(errString)
			return field.Invalid(field.NewPath("Spec").Child("Params"), param.Name, errString)
		}
	}

	return nil
}

// validateGitResolverParams validates git resolver param combinations and values.
func validateGitResolverParams(spec *konfluxv1beta2.IntegrationTestScenarioSpec) error {
	if spec.ResolverRef.Resolver != "git" {
		return nil
	}

	urlResolverExist := false
	repoResolverExist := false
	orgResolverExist := false
	var paramErrors error

	for _, gitResolverParam := range spec.ResolverRef.Params {
		if gitResolverParam.Name == "url" && gitResolverParam.Value != "" {
			urlResolverExist = true
		}
		if gitResolverParam.Name == "repo" && gitResolverParam.Value != "" {
			repoResolverExist = true
		}
		if gitResolverParam.Name == "org" && gitResolverParam.Value != "" {
			orgResolverExist = true
		}

		switch key := gitResolverParam.Name; key {
		case "url", "serverURL":
			paramErrors = errors.Join(paramErrors, validateUrl(key, gitResolverParam.Value))
		case "token":
			paramErrors = errors.Join(paramErrors, validateToken(gitResolverParam.Value))
		default:
			paramErrors = errors.Join(paramErrors, validateNoWhitespace(key, gitResolverParam.Value))
		}
	}

	if urlResolverExist {
		if repoResolverExist || orgResolverExist {
			return field.Invalid(field.NewPath("Spec").Child("ResolverRef").Child("Params"), spec.ResolverRef.Params,
				"an IntegrationTestScenario resource can only have one of the gitResolver parameters,"+
					"either url or repo (with org), but not both.")
		}
	} else {
		if !repoResolverExist || !orgResolverExist {
			return field.Invalid(field.NewPath("Spec").Child("ResolverRef").Child("Params"), spec.ResolverRef.Params,
				"IntegrationTestScenario is invalid: missing mandatory repo or org parameters."+
					"If both are absent, a valid url is highly recommended.")
		}
	}

	return paramErrors
}

// validateOwnerField ensures exactly one of application or componentGroup is specified
func validateOwnerField(spec *konfluxv1beta2.IntegrationTestScenarioSpec) error {
	hasApplication := spec.Application != ""
	hasComponentGroup := spec.ComponentGroup != ""

	if hasApplication && hasComponentGroup {
		return field.Invalid(field.NewPath("spec"),
			fmt.Sprintf("application=%s, componentGroup=%s", spec.Application, spec.ComponentGroup),
			"exactly one of 'application' or 'componentGroup' must be specified, not both")
	}

	if !hasApplication && !hasComponentGroup {
		return field.Required(field.NewPath("spec"),
			"exactly one of 'application' or 'componentGroup' must be specified")
	}

	return nil
}

// Returns an error if 'value' contains leading or trailing whitespace
func validateNoWhitespace(key, value string) error {
	if value != strings.TrimSpace(value) {
		return fmt.Errorf("integration Test Scenario Git resolver param with name '%s', cannot have leading or trailing whitespace", key)
	}
	return nil
}

// Returns an error if the string is not a syntactically valid URL. URL must
// begin with 'https://'
func validateUrl(key, url string) error {
	err := validateNoWhitespace(key, url)
	if err != nil {
		// trim whitespace so we can validate the rest of the url
		url = strings.TrimSpace(url)
	}
	_, uriErr := neturl.ParseRequestURI(url)
	if uriErr != nil {
		return errors.Join(err, uriErr)
	}

	if !strings.HasPrefix(url, "https://") {
		return errors.Join(err, fmt.Errorf("'%s' param value must begin with 'https://'", key))
	}

	return err
}

// Returns an error if the string is not a valid name based on RFC1123. See
// https://kubernetes.io/docs/concepts/overview/working-with-objects/names
func validateToken(token string) error {
	validationErrors := validation.IsDNS1123Label(token)
	if len(validationErrors) > 0 {
		var err error
		for _, e := range validationErrors {
			err = errors.Join(err, errors.New(e))
		}
		return err
	}

	return nil
}

// ValidateUpdate implements webhook.Validator so a webhook will be registered for the type
func (v *IntegrationTestScenarioCustomValidator) ValidateUpdate(ctx context.Context, oldObj, newObj runtime.Object) (warnings admission.Warnings, err error) {
	scenario, ok := newObj.(*v1beta2.IntegrationTestScenario)
	if !ok {
		return nil, fmt.Errorf("expected a IntegrationTestScenario object but got %T", newObj)
	}

	integrationtestscenariolog.Info("Validating IntegrationTestScenario upon update", "name", scenario.GetName())

	return nil, validateIntegrationTestScenario(scenario.Name, &scenario.Spec)
}

// ValidateDelete implements webhook.Validator so a webhook will be registered for the type
func (v *IntegrationTestScenarioCustomValidator) ValidateDelete(ctx context.Context, obj runtime.Object) (admission.Warnings, error) {
	return nil, nil
}

//+kubebuilder:webhook:path=/mutate-appstudio-redhat-com-v1beta2-integrationtestscenario,mutating=true,failurePolicy=ignore,sideEffects=None,groups=appstudio.redhat.com,resources=integrationtestscenarios,verbs=create;update;delete,versions=v1beta2,name=dintegrationtestscenario.kb.io,admissionReviewVersions=v1

var _ webhook.CustomDefaulter = &IntegrationTestScenarioCustomDefaulter{}

func (d *IntegrationTestScenarioCustomDefaulter) Default(ctx context.Context, obj runtime.Object) error {
	integrationtestscenariolog.Info("In Default() function", "object", obj)
	scenario, ok := obj.(*v1beta2.IntegrationTestScenario)
	if !ok {
		return fmt.Errorf("expected an IntegrationTestScenario but got %T", obj)
	}

	err := addOwnerReference(scenario, &scenario.Spec, d.apiReader)
	if err != nil {
		return err
	}

	applyResolverKindDefault(scenario.GetName(), &scenario.Spec, d.DefaultResolverRefResourceKind)
	return nil
}

func addOwnerReference(obj metav1.Object, spec *konfluxv1beta2.IntegrationTestScenarioSpec, c client.Reader) error {
	if len(obj.GetOwnerReferences()) == 0 && obj.GetDeletionTimestamp().IsZero() {
		var ownerReference metav1.OwnerReference

		if spec.Application != "" {
			// Set owner reference to Application
			application := applicationapiv1alpha1.Application{}
			err := c.Get(context.Background(), types.NamespacedName{Name: spec.Application, Namespace: obj.GetNamespace()}, &application)
			if err != nil {
				if k8serrors.IsNotFound(err) {
					return fmt.Errorf("could not find application '%s' in namespace '%s'", spec.Application, obj.GetNamespace())
				}
				return err
			}
			// APIVersion/Kind must be set explicitly: objects returned by the
			// APIReader do not carry TypeMeta (the API server strips it on
			// typed reads), and an ownerReference with an empty GVK is
			// rejected by the API server.
			ownerReference = metav1.OwnerReference{
				APIVersion:         applicationapiv1alpha1.GroupVersion.String(),
				Kind:               "Application",
				Name:               application.Name,
				UID:                application.UID,
				BlockOwnerDeletion: ptr.To(false),
				Controller:         ptr.To(false),
			}
		} else if spec.ComponentGroup != "" {
			// Set owner reference to ComponentGroup
			componentGroup := konfluxv1beta2.ComponentGroup{}
			err := c.Get(context.Background(), types.NamespacedName{Name: spec.ComponentGroup, Namespace: obj.GetNamespace()}, &componentGroup)
			if err != nil {
				if k8serrors.IsNotFound(err) {
					return fmt.Errorf("could not find componentGroup '%s' in namespace '%s'", spec.ComponentGroup, obj.GetNamespace())
				}
				return err
			}
			ownerReference = metav1.OwnerReference{
				APIVersion:         konfluxv1beta2.GroupVersion.String(),
				Kind:               "ComponentGroup",
				Name:               componentGroup.Name,
				UID:                componentGroup.UID,
				BlockOwnerDeletion: ptr.To(false),
				Controller:         ptr.To(false),
			}
		} else {
			return fmt.Errorf("scenario '%s' must specify either application or componentGroup", obj.GetName())
		}

		obj.SetOwnerReferences(append(obj.GetOwnerReferences(), ownerReference))
	}
	return nil
}

func applyResolverKindDefault(name string, spec *konfluxv1beta2.IntegrationTestScenarioSpec, kind string) {
	integrationtestscenariolog.Info("Applying default resolver type", "name", name)
	if spec.ResolverRef.ResourceKind == "" {
		spec.ResolverRef.ResourceKind = kind
	}
}

// KonfluxIntegrationTestScenarioCustomValidator validates konflux-ci.dev IntegrationTestScenarios.
// +k8s:deepcopy-gen=false
type KonfluxIntegrationTestScenarioCustomValidator struct{}

// +kubebuilder:webhook:path=/validate-konflux-ci-dev-v1beta2-integrationtestscenario,mutating=false,failurePolicy=fail,sideEffects=None,groups=konflux-ci.dev,resources=integrationtestscenarios,verbs=create;update;delete,versions=v1beta2,name=vkonfluxintegrationtestscenario.kb.io,admissionReviewVersions=v1

var _ webhook.CustomValidator = &KonfluxIntegrationTestScenarioCustomValidator{}

// ValidateCreate implements webhook.CustomValidator.
func (v *KonfluxIntegrationTestScenarioCustomValidator) ValidateCreate(ctx context.Context, obj runtime.Object) (admission.Warnings, error) {
	scenario, ok := obj.(*konfluxv1beta2.IntegrationTestScenario)
	if !ok {
		return nil, fmt.Errorf("expected a IntegrationTestScenario object but got %T", obj)
	}
	integrationtestscenariolog.Info("Validating IntegrationTestScenario upon creation", "name", scenario.GetName())
	if ref := scenario.GetOwnerReferences(); len(ref) == 0 {
		integrationtestscenariolog.Info("Owner reference not set for scenario", "name", scenario.Name)
		return nil, fmt.Errorf("owner reference not set for scenario '%s' in namespace '%s'", scenario.Name, scenario.Namespace)
	}
	return nil, validateIntegrationTestScenario(scenario.Name, &scenario.Spec)
}

// ValidateUpdate implements webhook.CustomValidator.
func (v *KonfluxIntegrationTestScenarioCustomValidator) ValidateUpdate(ctx context.Context, oldObj, newObj runtime.Object) (admission.Warnings, error) {
	scenario, ok := newObj.(*konfluxv1beta2.IntegrationTestScenario)
	if !ok {
		return nil, fmt.Errorf("expected a IntegrationTestScenario object but got %T", newObj)
	}
	integrationtestscenariolog.Info("Validating IntegrationTestScenario upon update", "name", scenario.GetName())
	return nil, validateIntegrationTestScenario(scenario.Name, &scenario.Spec)
}

// ValidateDelete implements webhook.CustomValidator.
func (v *KonfluxIntegrationTestScenarioCustomValidator) ValidateDelete(ctx context.Context, obj runtime.Object) (admission.Warnings, error) {
	return nil, nil
}

// KonfluxIntegrationTestScenarioCustomDefaulter defaults konflux-ci.dev IntegrationTestScenarios.
// +k8s:deepcopy-gen=false
type KonfluxIntegrationTestScenarioCustomDefaulter struct {
	DefaultResolverRefResourceKind string
	apiReader                      client.Reader
}

// +kubebuilder:webhook:path=/mutate-konflux-ci-dev-v1beta2-integrationtestscenario,mutating=true,failurePolicy=ignore,sideEffects=None,groups=konflux-ci.dev,resources=integrationtestscenarios,verbs=create;update;delete,versions=v1beta2,name=dkonfluxintegrationtestscenario.kb.io,admissionReviewVersions=v1

var _ webhook.CustomDefaulter = &KonfluxIntegrationTestScenarioCustomDefaulter{}

// Default implements webhook.CustomDefaulter.
func (d *KonfluxIntegrationTestScenarioCustomDefaulter) Default(ctx context.Context, obj runtime.Object) error {
	integrationtestscenariolog.Info("In Default() function", "object", obj)
	scenario, ok := obj.(*konfluxv1beta2.IntegrationTestScenario)
	if !ok {
		return fmt.Errorf("expected an IntegrationTestScenario but got %T", obj)
	}
	if err := addOwnerReference(scenario, &scenario.Spec, d.apiReader); err != nil {
		return err
	}
	applyResolverKindDefault(scenario.GetName(), &scenario.Spec, d.DefaultResolverRefResourceKind)
	return nil
}
