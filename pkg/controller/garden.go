package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	extensionscontroller "github.com/gardener/gardener/extensions/pkg/controller"
	gardencorev1beta1 "github.com/gardener/gardener/pkg/apis/core/v1beta1"
	v1beta1constants "github.com/gardener/gardener/pkg/apis/core/v1beta1/constants"
	extensionsv1alpha1 "github.com/gardener/gardener/pkg/apis/extensions/v1alpha1"
	operatorv1alpha1 "github.com/gardener/gardener/pkg/apis/operator/v1alpha1"
	resourcesv1alpha1 "github.com/gardener/gardener/pkg/apis/resources/v1alpha1"
	seedmanagementv1alpha1 "github.com/gardener/gardener/pkg/apis/seedmanagement/v1alpha1"
	"github.com/gardener/gardener/pkg/client/kubernetes"
	"github.com/gardener/gardener/pkg/utils/managedresources"
	"github.com/go-logr/logr"
	istionetworkv1alpha3 "istio.io/client-go/pkg/apis/networking/v1alpha3"
	istionetworkv1beta1 "istio.io/client-go/pkg/apis/networking/v1beta1"
	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/cluster"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	"github.com/stackitcloud/gardener-extension-acl/pkg/envoyfilters"
	"github.com/stackitcloud/gardener-extension-acl/pkg/extensionspec"
)

// ResourceNameGarden is the ManagedResource containing the virtual Garden ACLs.
const ResourceNameGarden = "acl-garden"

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

	gardens := &operatorv1alpha1.GardenList{}
	if err := a.client.List(ctx, gardens); err != nil {
		return fmt.Errorf("failed to list Garden resources: %w", err)
	}
	if len(gardens.Items) != 1 {
		return fmt.Errorf("expected exactly one Garden resource, found %d", len(gardens.Items))
	}

	if err := a.resolveGardenCIDRRefs(ctx, log, ex.Namespace, spec, gardens.Items[0].Spec.Resources); err != nil {
		return err
	}
	if err := ValidateGardenExtensionSpec(spec, a.extensionConfig.MaxAllowedCIDRs); err != nil {
		return err
	}
	gatewayRules := make(map[string]*envoyfilters.ACLRule, len(spec.GatewayRules))
	for _, gatewayRule := range spec.GatewayRules {
		gatewayRules[gatewayRule.Name] = gatewayRule.Rule
	}

	gateways := &istionetworkv1beta1.GatewayList{}
	if err := a.client.List(ctx, gateways, client.InNamespace(ex.Namespace)); err != nil {
		return fmt.Errorf("failed to list virtual Garden gateways: %w", err)
	}
	apiGatewayFound := false
	for i := range gateways.Items {
		if gateways.Items[i].Name == operatorv1alpha1.DeploymentNameVirtualGardenKubeAPIServer {
			apiGatewayFound = true
			break
		}
	}
	if !apiGatewayFound {
		return fmt.Errorf("virtual Garden API gateway %s was not found", operatorv1alpha1.DeploymentNameVirtualGardenKubeAPIServer)
	}
	// Gateways other than the API Gateway are deployed by gardener-operator and other components after this
	// extension has been created, so a configured Gateway may not exist yet when a Garden is created with the
	// extension enabled. This must not fail the reconciliation: the Gateway watch triggers a new reconciliation
	// once the Gateway is created, which then applies its rule.
	for _, rule := range spec.GatewayRules {
		if !slices.ContainsFunc(gateways.Items, func(gw *istionetworkv1beta1.Gateway) bool { return gw.Name == rule.Name }) {
			log.Info("Configured Garden Gateway does not exist (yet), its rule is applied once it is created", "gateway", rule.Name)
		}
	}

	type gatewayRule struct {
		gateway    *istionetworkv1beta1.Gateway
		rule       *envoyfilters.ACLRule
		cidrs      []string
		namePrefix string
	}
	ruleFor := func(name string) *envoyfilters.ACLRule {
		if rule, ok := gatewayRules[name]; ok {
			return rule
		}
		return spec.Rule
	}
	apiGatewayNames := map[string]struct{}{
		operatorv1alpha1.DeploymentNameVirtualGardenKubeAPIServer:               {},
		operatorv1alpha1.DeploymentNameVirtualGardenKubeAPIServer + "-wildcard": {},
	}

	// Only API traffic is used by gardenlets, so only an ALLOW rule on an API
	// Gateway needs the egress CIDRs of ManagedSeed Shoots.
	var managedSeedCIDRs []string
	needsManagedSeedCIDRs := false
	for i := range gateways.Items {
		if _, isAPIGateway := apiGatewayNames[gateways.Items[i].Name]; isAPIGateway &&
			strings.EqualFold(ruleFor(gateways.Items[i].Name).Action, "ALLOW") {
			needsManagedSeedCIDRs = true
			break
		}
	}
	if needsManagedSeedCIDRs {
		managedSeedCIDRs, err = a.availableManagedSeedEgressCIDRs(ctx, log)
		if err != nil {
			return err
		}
	}
	baseAllowedCIDRs := slices.Concat(
		gardens.Items[0].Spec.RuntimeCluster.Networking.Pods,
		gardens.Items[0].Spec.RuntimeCluster.Networking.Nodes,
		a.extensionConfig.AdditionalAllowedCIDRs,
	)

	sortedGateways := slices.Clone(gateways.Items)
	slices.SortFunc(sortedGateways, func(a, b *istionetworkv1beta1.Gateway) int { return strings.Compare(a.Name, b.Name) })
	var gatewayACLs []gatewayRule
	for _, gateway := range sortedGateways {
		rule := ruleFor(gateway.Name)
		cidrs := baseAllowedCIDRs
		namePrefix := "acl-gateway"
		if _, isAPIGateway := apiGatewayNames[gateway.Name]; isAPIGateway {
			namePrefix = "acl-api"
			if strings.EqualFold(rule.Action, "ALLOW") {
				cidrs = slices.Concat(baseAllowedCIDRs, managedSeedCIDRs)
			}
		}
		gatewayACLs = append(gatewayACLs, gatewayRule{
			gateway:    gateway,
			rule:       rule,
			cidrs:      cidrs,
			namePrefix: namePrefix,
		})
	}

	// Compress the manifests with brotli (single key 'data.yaml.br', decompressed by gardener-resource-manager) to keep
	// the ManagedResource secret below the API server size limit, even with a large number of configured CIDRs.
	registry := managedresources.NewRegistry(kubernetes.SeedScheme, kubernetes.SeedCodec, kubernetes.SeedSerializer)
	filterCount := 0
	for _, gw := range gatewayACLs {
		gateway, name := gw.gateway, gw.gateway.Name

		namespace, err := a.findIstioNamespace(ctx, gateway.Spec.Selector)
		if err != nil {
			return err
		}
		for i, server := range gateway.Spec.Servers {
			if server == nil || len(server.Hosts) == 0 {
				return fmt.Errorf("virtual Garden gateway %s has a server without hosts", name)
			}
			// Each Gateway server represents one SNI filter chain. Matching one
			// host protects all its aliases without inserting duplicate filters.
			filterSpec, err := envoyfilters.BuildAPIEnvoyFilterSpecForHelmChart(
				gw.rule, server.Hosts, gw.cidrs, gateway.Spec.Selector,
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
					Name:      fmt.Sprintf("%s-%s-%d", gw.namePrefix, name, i),
					Namespace: namespace,
				},
			}
			filterSpec.DeepCopyInto(&filter.Spec)
			serialized, err := runtime.Encode(kubernetes.SeedSerializer, filter)
			if err != nil {
				return err
			}
			registry.AddSerialized(filter.Name+".yaml", serialized)
			filterCount++
		}
	}
	if filterCount == 0 {
		return fmt.Errorf("virtual Garden gateways have no servers")
	}
	data, err := registry.SerializedObjects()
	if err != nil {
		return fmt.Errorf("failed to compress virtual Garden envoy filters: %w", err)
	}
	return managedresources.CreateForSeed(ctx, a.client, ex.Namespace, ResourceNameGarden, false, data)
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

// gardenPredicate triggers reconciliations if the runtime networking or the resource references of the Garden change.
func gardenPredicate() predicate.TypedPredicate[*operatorv1alpha1.Garden] {
	return predicate.TypedFuncs[*operatorv1alpha1.Garden]{
		UpdateFunc: func(e event.TypedUpdateEvent[*operatorv1alpha1.Garden]) bool {
			oldNetworks := e.ObjectOld.Spec.RuntimeCluster.Networking
			newNetworks := e.ObjectNew.Spec.RuntimeCluster.Networking

			oldPods := slices.Clone(oldNetworks.Pods)
			newPods := slices.Clone(newNetworks.Pods)
			oldNodes := slices.Clone(oldNetworks.Nodes)
			newNodes := slices.Clone(newNetworks.Nodes)
			slices.Sort(oldPods)
			slices.Sort(newPods)
			slices.Sort(oldNodes)
			slices.Sort(newNodes)

			return !slices.Equal(oldPods, newPods) || !slices.Equal(oldNodes, newNodes) ||
				!apiequality.Semantic.DeepEqual(e.ObjectOld.Spec.Resources, e.ObjectNew.Spec.Resources)
		},
	}
}

// referencedConfigMapPredicate only lets through changes of the CIDR lists in ConfigMaps.
func referencedConfigMapPredicate() predicate.TypedPredicate[*corev1.ConfigMap] {
	return predicate.TypedFuncs[*corev1.ConfigMap]{
		UpdateFunc: func(e event.TypedUpdateEvent[*corev1.ConfigMap]) bool {
			return e.ObjectOld.Data[cidrRefsKey] != e.ObjectNew.Data[cidrRefsKey]
		},
	}
}

// mapReferencedConfigMapToGardenExtensions enqueues the Garden-class ACL Extensions if the ConfigMap is
// referenced in the Garden's spec.resources. The garden namespace contains many unrelated ConfigMaps.
func mapReferencedConfigMapToGardenExtensions(reader client.Reader) handler.TypedMapFunc[*corev1.ConfigMap, reconcile.Request] {
	mapToExtensions := mapToGardenExtensions[*corev1.ConfigMap](reader)
	return func(ctx context.Context, cm *corev1.ConfigMap) []reconcile.Request {
		gardens := &operatorv1alpha1.GardenList{}
		if err := reader.List(ctx, gardens); err != nil {
			return nil
		}
		for _, garden := range gardens.Items {
			for _, resource := range garden.Spec.Resources {
				if resource.ResourceRef.APIVersion == "v1" && resource.ResourceRef.Kind == "ConfigMap" &&
					resource.ResourceRef.Name == cm.Name {
					return mapToExtensions(ctx, cm)
				}
			}
		}
		return nil
	}
}

func managedSeedShootPredicate() predicate.TypedPredicate[*seedmanagementv1alpha1.ManagedSeed] {
	return predicate.TypedFuncs[*seedmanagementv1alpha1.ManagedSeed]{
		UpdateFunc: func(e event.TypedUpdateEvent[*seedmanagementv1alpha1.ManagedSeed]) bool {
			return managedSeedShootName(e.ObjectOld) != managedSeedShootName(e.ObjectNew)
		},
	}
}

func managedSeedShootName(managedSeed *seedmanagementv1alpha1.ManagedSeed) string {
	if managedSeed.Spec.Shoot == nil {
		return ""
	}
	return managedSeed.Spec.Shoot.Name
}

func shootEgressCIDRsPredicate() predicate.TypedPredicate[*gardencorev1beta1.Shoot] {
	return predicate.TypedFuncs[*gardencorev1beta1.Shoot]{
		UpdateFunc: func(e event.TypedUpdateEvent[*gardencorev1beta1.Shoot]) bool {
			oldCIDRs := shootEgressCIDRs(e.ObjectOld)
			newCIDRs := shootEgressCIDRs(e.ObjectNew)
			slices.Sort(oldCIDRs)
			slices.Sort(newCIDRs)
			return !slices.Equal(oldCIDRs, newCIDRs)
		},
	}
}

func shootEgressCIDRs(shoot *gardencorev1beta1.Shoot) []string {
	if shoot.Status.Networking == nil {
		return nil
	}
	return slices.Clone(shoot.Status.Networking.EgressCIDRs)
}

// mapToGardenExtensions enqueues all Garden-class ACL Extensions. Gardener prefixes their names with "garden-".
func mapToGardenExtensions[T client.Object](reader client.Reader) handler.TypedMapFunc[T, reconcile.Request] {
	return func(ctx context.Context, _ T) []reconcile.Request {
		extensions := &extensionsv1alpha1.ExtensionList{}
		if err := reader.List(ctx, extensions, client.InNamespace(v1beta1constants.GardenNamespace)); err != nil {
			return nil
		}

		var requests []reconcile.Request
		for _, ex := range extensions.Items {
			if ex.Spec.Type == Type && ex.Spec.Class != nil && *ex.Spec.Class == extensionsv1alpha1.ExtensionClassGarden {
				requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&ex)})
			}
		}
		return requests
	}
}

// nonBlockingSource hides the WaitForSync method of a syncing source, so the controller starts without waiting
// for the source's cache. The virtual Garden informers cannot sync before the RBAC exists, which the extension
// deploys as ManagedResource once it reconciles and which is applied as soon as the virtual Garden is running.
type nonBlockingSource struct {
	source.Source
}

func watchGarden(mgr manager.Manager, gardenCluster cluster.Cluster) extensionscontroller.WatchBuilder {
	builder := extensionscontroller.NewWatchBuilder(func(ctrl controller.Controller) error {
		return ctrl.Watch(source.Kind(mgr.GetCache(), &operatorv1alpha1.Garden{},
			handler.TypedEnqueueRequestsFromMapFunc(mapToGardenExtensions[*operatorv1alpha1.Garden](mgr.GetClient())),
			gardenPredicate(),
		))
	}, func(ctrl controller.Controller) error {
		// CIDR lists referenced via cidrRefs. The cache of ConfigMaps is restricted to the garden namespace.
		return ctrl.Watch(source.Kind(mgr.GetCache(), &corev1.ConfigMap{},
			handler.TypedEnqueueRequestsFromMapFunc(mapReferencedConfigMapToGardenExtensions(mgr.GetClient())),
			referencedConfigMapPredicate(),
		))
	}, func(ctrl controller.Controller) error {
		// Additional Garden Gateways may appear after the first reconciliation.
		return ctrl.Watch(source.Kind(mgr.GetCache(), &istionetworkv1beta1.Gateway{},
			handler.TypedEnqueueRequestsFromMapFunc(mapToGardenExtensions[*istionetworkv1beta1.Gateway](mgr.GetClient())),
			gatewayPredicate(),
		))
	})
	if gardenCluster == nil {
		return builder
	}

	builder.Register(
		func(ctrl controller.Controller) error {
			return ctrl.Watch(nonBlockingSource{source.Kind(gardenCluster.GetCache(), &seedmanagementv1alpha1.ManagedSeed{},
				handler.TypedEnqueueRequestsFromMapFunc(mapToGardenExtensions[*seedmanagementv1alpha1.ManagedSeed](mgr.GetClient())),
				managedSeedShootPredicate(),
			)})
		},
		func(ctrl controller.Controller) error {
			return ctrl.Watch(nonBlockingSource{source.Kind(gardenCluster.GetCache(), &gardencorev1beta1.Shoot{},
				handler.TypedEnqueueRequestsFromMapFunc(mapToGardenExtensions[*gardencorev1beta1.Shoot](mgr.GetClient())),
				shootEgressCIDRsPredicate(),
			)})
		},
	)
	return builder
}
