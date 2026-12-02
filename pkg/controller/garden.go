package controller

import (
	"context"
	"encoding/json"
	"fmt"

	extensionsv1alpha1 "github.com/gardener/gardener/pkg/apis/extensions/v1alpha1"
	operatorv1alpha1 "github.com/gardener/gardener/pkg/apis/operator/v1alpha1"
	"github.com/gardener/gardener/pkg/utils/managedresources"
	istionetworkv1alpha3 "istio.io/client-go/pkg/apis/networking/v1alpha3"
	istionetworkv1beta1 "istio.io/client-go/pkg/apis/networking/v1beta1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/stackitcloud/gardener-extension-acl/pkg/envoyfilters"
)

// ResourceNameGarden is the ManagedResource containing the virtual Garden API ACLs.
const ResourceNameGarden = "acl-garden"

func (a *actuator) reconcileGarden(ctx context.Context, ex *extensionsv1alpha1.Extension) error {
	spec, err := a.extensionSpec(ex)
	if err != nil {
		return err
	}

	data := map[string][]byte{}
	for _, name := range []string{
		operatorv1alpha1.DeploymentNameVirtualGardenKubeAPIServer,
		operatorv1alpha1.DeploymentNameVirtualGardenKubeAPIServer + "-wildcard",
	} {
		gateway := &istionetworkv1beta1.Gateway{}
		if err := a.client.Get(ctx, client.ObjectKey{Namespace: ex.Namespace, Name: name}, gateway); err != nil {
			if apierrors.IsNotFound(err) && name != operatorv1alpha1.DeploymentNameVirtualGardenKubeAPIServer {
				continue
			}
			return fmt.Errorf("failed to get virtual Garden API gateway: %w", err)
		}

		namespace, err := a.findIstioNamespace(ctx, gateway.Spec.Selector)
		if err != nil {
			return err
		}
		for i, server := range gateway.Spec.Servers {
			if server == nil || len(server.Hosts) == 0 {
				return fmt.Errorf("virtual Garden API gateway %s has a server without hosts", name)
			}
			// Each Gateway server represents one SNI filter chain. Matching one
			// host protects all its aliases without inserting duplicate filters.
			filterSpec, err := envoyfilters.BuildAPIEnvoyFilterSpecForHelmChart(
				spec.Rule, server.Hosts, a.extensionConfig.AdditionalAllowedCIDRs, gateway.Spec.Selector,
			)
			if err != nil {
				return err
			}
			filter := &istionetworkv1alpha3.EnvoyFilter{
				TypeMeta: metav1.TypeMeta{
					APIVersion: istionetworkv1alpha3.SchemeGroupVersion.String(),
					Kind:       "EnvoyFilter",
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      fmt.Sprintf("acl-api-%s-%d", name, i),
					Namespace: namespace,
				},
			}
			filterSpec.DeepCopyInto(&filter.Spec)
			serialized, err := json.Marshal(filter)
			if err != nil {
				return err
			}
			data[filter.Name+".json"] = serialized
		}
	}
	if len(data) == 0 {
		return fmt.Errorf("virtual Garden API gateways have no servers")
	}
	return managedresources.CreateForSeed(ctx, a.client, ex.Namespace, ResourceNameGarden, false, data)
}
