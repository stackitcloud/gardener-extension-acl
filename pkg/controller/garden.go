package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	extensionsv1alpha1 "github.com/gardener/gardener/pkg/apis/extensions/v1alpha1"
	operatorv1alpha1 "github.com/gardener/gardener/pkg/apis/operator/v1alpha1"
	resourcesv1alpha1 "github.com/gardener/gardener/pkg/apis/resources/v1alpha1"
	"github.com/gardener/gardener/pkg/client/kubernetes"
	"github.com/gardener/gardener/pkg/utils/managedresources"
	"github.com/go-logr/logr"
	istionetworkv1alpha3 "istio.io/client-go/pkg/apis/networking/v1alpha3"
	istionetworkv1beta1 "istio.io/client-go/pkg/apis/networking/v1beta1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/stackitcloud/gardener-extension-acl/pkg/envoyfilters"
	"github.com/stackitcloud/gardener-extension-acl/pkg/extensionspec"
)

const (
	// ResourceNameGarden is the ManagedResource containing the virtual Garden ACLs.
	ResourceNameGarden = "acl-garden"

	// filterNamePrefixAPI is the name prefix of the EnvoyFilters of the virtual Garden API Gateways.
	filterNamePrefixAPI = "acl-api"
	// filterNamePrefixGateway is the name prefix of the EnvoyFilters of all other Garden Gateways.
	filterNamePrefixGateway = "acl-gateway"
)

// gatewayACL is the ACL that is applied to a Garden Gateway.
type gatewayACL struct {
	gateway *istionetworkv1beta1.Gateway
	// rule is the rule of the Gateway: its entry in gatewayRules or else the common rule.
	rule *envoyfilters.ACLRule
	// cidrs are the CIDRs that an ALLOW rule allows in addition to the CIDRs of the rule.
	cidrs []string
}

// isAPIGateway returns true for the Gateways of the virtual Garden API: the Gateway for the default certificate and the
// one for the wildcard certificate.
func isAPIGateway(name string) bool {
	return name == operatorv1alpha1.DeploymentNameVirtualGardenKubeAPIServer ||
		name == operatorv1alpha1.DeploymentNameVirtualGardenKubeAPIServer+"-wildcard"
}

// filterNamePrefix returns the name prefix of the EnvoyFilters of the Gateway.
func (g gatewayACL) filterNamePrefix() string {
	if isAPIGateway(g.gateway.Name) {
		return filterNamePrefixAPI
	}
	return filterNamePrefixGateway
}

// needsManagedSeedCIDRs returns true if the egress CIDRs of ManagedSeed Shoots have to be allowed. Only API traffic is
// used by gardenlets, so only an ALLOW rule on an API Gateway needs them.
func (g gatewayACL) needsManagedSeedCIDRs() bool {
	return isAPIGateway(g.gateway.Name) && g.rule.IsAllowed()
}

func (a *actuator) reconcileGarden(ctx context.Context, log logr.Logger, ex *extensionsv1alpha1.Extension) error {
	// The virtual Garden watches on ManagedSeeds and Shoots start with the controller, independent of the ACL
	// configuration. Grant the injected kubeconfig access first, so that neither a missing rule nor any failure
	// further down (e.g. missing Gateways) leaves them without permissions.
	if a.gardenReader != nil {
		if err := a.reconcileGardenRBAC(ctx, ex.Namespace); err != nil {
			return err
		}
	}

	spec, err := parseGardenExtensionSpec(ex)
	if err != nil {
		return err
	}
	// The extension is enabled for the Garden (e.g. via autoEnable) but no ACL
	// is configured, neither in the Garden's providerConfig nor via a default
	// rule. Nothing is to be protected, so remove any ACLs applied earlier
	// instead of failing the reconciliation. gatewayRules without a common
	// rule are a misconfiguration and are still reported by the validation.
	if spec.Rule == nil && a.extensionConfig.DefaultRule == nil && len(spec.GatewayRules) == 0 {
		log.Info("No ACL rule configured for the Garden, not protecting any Gateways")
		return a.deleteResources(ctx, log, ex.Namespace, ResourceNameGarden)
	}
	if spec.Rule == nil {
		spec.Rule = a.extensionConfig.DefaultRule
	}

	garden, err := a.getGarden(ctx)
	if err != nil {
		return err
	}
	if err := a.resolveGardenCIDRRefs(ctx, log, ex.Namespace, spec, garden.Spec.Resources); err != nil {
		return err
	}
	if err := ValidateGardenExtensionSpec(spec, a.extensionConfig.MaxAllowedCIDRs); err != nil {
		return err
	}

	gateways, err := a.listGardenGateways(ctx, log, ex.Namespace, spec)
	if err != nil {
		return err
	}
	gatewayACLs, err := a.buildGatewayACLs(ctx, log, garden, spec, gateways)
	if err != nil {
		return err
	}
	data, err := a.renderGatewayFilters(ctx, gatewayACLs)
	if err != nil {
		return err
	}
	return managedresources.CreateForSeed(ctx, a.client, ex.Namespace, ResourceNameGarden, false, data)
}

// getGarden returns the Garden resource, of which there must be exactly one.
func (a *actuator) getGarden(ctx context.Context) (*operatorv1alpha1.Garden, error) {
	gardens := &operatorv1alpha1.GardenList{}
	if err := a.client.List(ctx, gardens); err != nil {
		return nil, fmt.Errorf("failed to list Garden resources: %w", err)
	}
	if len(gardens.Items) != 1 {
		return nil, fmt.Errorf("expected exactly one Garden resource, found %d", len(gardens.Items))
	}
	return &gardens.Items[0], nil
}

// listGardenGateways returns the Gateways in the namespace of the Extension, sorted by name. The API Gateway is
// required, as without it the ACL would not protect the virtual Garden API.
func (a *actuator) listGardenGateways(
	ctx context.Context,
	log logr.Logger,
	namespace string,
	spec *extensionspec.GardenExtensionSpec,
) ([]*istionetworkv1beta1.Gateway, error) {
	list := &istionetworkv1beta1.GatewayList{}
	if err := a.client.List(ctx, list, client.InNamespace(namespace)); err != nil {
		return nil, fmt.Errorf("failed to list virtual Garden gateways: %w", err)
	}
	gateways := list.Items
	slices.SortFunc(gateways, func(l, r *istionetworkv1beta1.Gateway) int { return strings.Compare(l.Name, r.Name) })

	exists := func(name string) bool {
		return slices.ContainsFunc(gateways, func(gw *istionetworkv1beta1.Gateway) bool { return gw.Name == name })
	}
	if !exists(operatorv1alpha1.DeploymentNameVirtualGardenKubeAPIServer) {
		return nil, fmt.Errorf("virtual Garden API gateway %s was not found", operatorv1alpha1.DeploymentNameVirtualGardenKubeAPIServer)
	}
	// Gateways other than the API Gateway are deployed by gardener-operator and other components after this
	// extension has been created, so a configured Gateway may not exist yet when a Garden is created with the
	// extension enabled. This must not fail the reconciliation: the Gateway watch triggers a new reconciliation
	// once the Gateway is created, which then applies its rule.
	for _, rule := range spec.GatewayRules {
		if !exists(rule.Name) {
			log.Info("Configured Garden Gateway does not exist (yet), its rule is applied once it is created", "gateway", rule.Name)
		}
	}
	return gateways, nil
}

// buildGatewayACLs assigns the rule of the spec to each Gateway, and determines the CIDRs that its ALLOW rule allows in
// addition: the runtime cluster's Pod and Node CIDRs, the additionalAllowedCidrs and, for the API Gateways, the egress
// CIDRs of ManagedSeed Shoots.
func (a *actuator) buildGatewayACLs(
	ctx context.Context,
	log logr.Logger,
	garden *operatorv1alpha1.Garden,
	spec *extensionspec.GardenExtensionSpec,
	gateways []*istionetworkv1beta1.Gateway,
) ([]gatewayACL, error) {
	gatewayRules := make(map[string]*envoyfilters.ACLRule, len(spec.GatewayRules))
	for _, gatewayRule := range spec.GatewayRules {
		gatewayRules[gatewayRule.Name] = gatewayRule.Rule
	}

	gatewayACLs := make([]gatewayACL, 0, len(gateways))
	for _, gateway := range gateways {
		rule, ok := gatewayRules[gateway.Name]
		if !ok {
			rule = spec.Rule
		}
		gatewayACLs = append(gatewayACLs, gatewayACL{gateway: gateway, rule: rule})
	}

	var managedSeedCIDRs []string
	if slices.ContainsFunc(gatewayACLs, gatewayACL.needsManagedSeedCIDRs) {
		var err error
		if managedSeedCIDRs, err = a.availableManagedSeedEgressCIDRs(ctx, log); err != nil {
			return nil, err
		}
	}

	baseAllowedCIDRs := slices.Concat(
		garden.Spec.RuntimeCluster.Networking.Pods,
		garden.Spec.RuntimeCluster.Networking.Nodes,
		a.extensionConfig.AdditionalAllowedCIDRs,
	)
	for i := range gatewayACLs {
		gatewayACLs[i].cidrs = baseAllowedCIDRs
		if gatewayACLs[i].needsManagedSeedCIDRs() {
			gatewayACLs[i].cidrs = slices.Concat(baseAllowedCIDRs, managedSeedCIDRs)
		}
	}
	return gatewayACLs, nil
}

// renderGatewayFilters renders the EnvoyFilters of all Gateways as data for a ManagedResource.
//
// The manifests are compressed with brotli (single key 'data.yaml.br', decompressed by gardener-resource-manager) to
// keep the ManagedResource secret below the API server size limit, even with a large number of configured CIDRs.
func (a *actuator) renderGatewayFilters(ctx context.Context, gatewayACLs []gatewayACL) (map[string][]byte, error) {
	registry := managedresources.NewRegistry(kubernetes.SeedScheme, kubernetes.SeedCodec, kubernetes.SeedSerializer)
	for _, gatewayACL := range gatewayACLs {
		filters, err := a.gatewayEnvoyFilters(ctx, gatewayACL)
		if err != nil {
			return nil, err
		}
		if err := registry.Add(filters...); err != nil {
			return nil, fmt.Errorf("failed to serialize the EnvoyFilters of virtual Garden gateway %s: %w", gatewayACL.gateway.Name, err)
		}
	}
	if len(registry.RegisteredObjects()) == 0 {
		return nil, fmt.Errorf("virtual Garden gateways have no servers")
	}

	data, err := registry.SerializedObjects()
	if err != nil {
		return nil, fmt.Errorf("failed to compress virtual Garden envoy filters: %w", err)
	}
	return data, nil
}

// gatewayEnvoyFilters returns the EnvoyFilters of the Gateway. Each Gateway server represents one SNI filter chain.
// Matching one host protects all its aliases without inserting duplicate filters.
func (a *actuator) gatewayEnvoyFilters(ctx context.Context, gatewayACL gatewayACL) ([]client.Object, error) {
	gateway := gatewayACL.gateway
	istioNamespace, err := a.findIstioNamespace(ctx, gateway.Spec.Selector)
	if err != nil {
		return nil, err
	}

	filters := make([]client.Object, 0, len(gateway.Spec.Servers))
	for i, server := range gateway.Spec.Servers {
		if server == nil || len(server.Hosts) == 0 {
			return nil, fmt.Errorf("virtual Garden gateway %s has a server without hosts", gateway.Name)
		}
		filterSpec, err := envoyfilters.BuildAPIEnvoyFilterSpecForHelmChart(
			gatewayACL.rule, server.Hosts, gatewayACL.cidrs, gateway.Spec.Selector,
		)
		if err != nil {
			return nil, err
		}
		filter := &istionetworkv1alpha3.EnvoyFilter{
			ObjectMeta: metav1.ObjectMeta{
				Name:      fmt.Sprintf("%s-%s-%d", gatewayACL.filterNamePrefix(), gateway.Name, i),
				Namespace: istioNamespace,
			},
		}
		filterSpec.DeepCopyInto(&filter.Spec)
		filters = append(filters, filter)
	}
	return filters, nil
}

// managedResourceExists reports whether the ManagedResource with the given name exists.
func (a *actuator) managedResourceExists(ctx context.Context, namespace, name string) (bool, error) {
	err := a.client.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, &resourcesv1alpha1.ManagedResource{})
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	return err == nil, err
}

// parseGardenExtensionSpec parses the Garden Extension's providerConfig strictly: unknown fields are rejected, as
// a misspelled rule would otherwise silently leave Gateways unprotected.
func parseGardenExtensionSpec(ex *extensionsv1alpha1.Extension) (*extensionspec.GardenExtensionSpec, error) {
	spec := &extensionspec.GardenExtensionSpec{}
	if ex.Spec.ProviderConfig != nil && ex.Spec.ProviderConfig.Raw != nil {
		decoder := json.NewDecoder(bytes.NewReader(ex.Spec.ProviderConfig.Raw))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(spec); err != nil {
			return nil, fmt.Errorf("invalid Garden providerConfig: %w", err)
		}
	}
	return spec, nil
}

// deleteGardenResources deletes the ManagedResources of the Garden ACLs and of the virtual Garden RBAC.
func (a *actuator) deleteGardenResources(ctx context.Context, log logr.Logger, namespace string) error {
	for _, name := range []string{ResourceNameGarden, ResourceNameGardenRBAC} {
		if err := a.deleteResources(ctx, log, namespace, name); err != nil {
			return err
		}
	}
	return nil
}
