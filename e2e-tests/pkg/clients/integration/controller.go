package integration

import (
	"github.com/konflux-ci/integration-service/e2e-tests/pkg/clients/common"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"
)

type IntegrationController struct {
	*common.CustomClient
	kubeClient crclient.Client
}

func NewSuiteController(kube *common.CustomClient) (*IntegrationController, error) {
	return &IntegrationController{
		CustomClient: kube,
	}, nil
}

func (i *IntegrationController) restClient() crclient.Client {
	if i.kubeClient != nil {
		return i.kubeClient
	}
	return i.KubeRest()
}
