// Copyright (c) 2019 SAP SE or an SAP affiliate company. All rights reserved.
// This file is licensed under the Apache Software License, v. 2 except as noted otherwise in the LICENSE file
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package controller

import (
	"context"
	"embed"
	"encoding/json"
	"fmt"
	"net"
	"slices"
	"strings"
	"time"

	"github.com/gardener/gardener/extensions/pkg/controller"
	"github.com/gardener/gardener/extensions/pkg/controller/extension"
	v1beta1helper "github.com/gardener/gardener/pkg/api/core/v1beta1/helper"
	gardencorev1beta1 "github.com/gardener/gardener/pkg/apis/core/v1beta1"
	v1beta1constants "github.com/gardener/gardener/pkg/apis/core/v1beta1/constants"
	extensionsv1alpha1 "github.com/gardener/gardener/pkg/apis/extensions/v1alpha1"
	"github.com/gardener/gardener/pkg/chartrenderer"
	"github.com/gardener/gardener/pkg/client/kubernetes"
	"github.com/gardener/gardener/pkg/utils/chart"
	"github.com/gardener/gardener/pkg/utils/managedresources"
	"github.com/go-logr/logr"
	"github.com/pkg/errors"
	istionetworkv1beta1 "istio.io/client-go/pkg/apis/networking/v1beta1"
	appsv1 "k8s.io/api/apps/v1"
	autoscalingv1 "k8s.io/api/autoscaling/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	"sigs.k8s.io/controller-runtime/pkg/cluster"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	k8syaml "sigs.k8s.io/yaml"

	"github.com/stackitcloud/gardener-extension-acl/charts"
	"github.com/stackitcloud/gardener-extension-acl/pkg/controller/config"
	"github.com/stackitcloud/gardener-extension-acl/pkg/envoyfilters"
	"github.com/stackitcloud/gardener-extension-acl/pkg/extensionspec"
	"github.com/stackitcloud/gardener-extension-acl/pkg/helper"
	"github.com/stackitcloud/gardener-extension-acl/pkg/imagevector"
)

const (
	// ResourceNameSeed is name of the managedResource object
	ResourceNameSeed = "acl-seed"
	// ChartNameSeed name of the helm chart
	ChartNameSeed = "seed"
	// HashAnnotationName name of annotation for triggering the envoyfilter webhook
	// DEPRECATED: Remove after annotation has been removed from all EnvoyFilters
	HashAnnotationName = "acl-ext-rule-hash"
	// ImageName is used for the image vector override.
	// This is currently not implemented correctly.
	// TODO implement
	ImageName        = "image-name"
	deletionTimeout  = 2 * time.Minute
	istioGatewayName = "kube-apiserver"
)

// Error variables for controller pkg
var (
	ErrSpecAction              = errors.New("action must either be 'ALLOW' or 'DENY'")
	ErrSpecRule                = errors.New("rule must be present")
	ErrSpecType                = errors.New("type must either be 'direct_remote_ip', 'remote_ip' or 'source_ip'")
	ErrSpecCIDR                = errors.New("CIDRs must not be empty")
	ErrSpecCIDROrRef           = errors.New("at least one CIDR or one cidrRef must be provided")
	ErrSpecTooManyCIDRs        = errors.New("number of CIDRs exceeds the maximum allowed")
	ErrSpecCIDRRefNotInShoot   = errors.New("cidrRef name not found in shoot spec.resources")
	ErrSpecCIDRRefsUnsupported = errors.New("cidrRefs are not supported for the Garden")
	ErrSpecGatewayName         = errors.New("gatewayRules must contain valid Garden Gateway names")
	ErrNoAdvertisedAddresses   = errors.New("advertised addresses are not available, likely because cluster creation has not yet completed")
)

// ExtensionState contains the State of the Extension
type ExtensionState struct {
	IstioNamespace *string `json:"istioNamespace"`
}

// NewActuator returns an actuator responsible for Extension resources.
// gardenCluster is the optional virtual Garden cluster used for Garden-class Extensions.
func NewActuator(mgr manager.Manager, cfg config.Config, gardenCluster cluster.Cluster) extension.Actuator {
	a := &actuator{
		extensionConfig: cfg,
		client:          mgr.GetClient(),
		config:          mgr.GetConfig(),
		decoder:         serializer.NewCodecFactory(mgr.GetScheme(), serializer.EnableStrict).UniversalDecoder(),
	}
	if gardenCluster != nil {
		a.gardenReader = gardenCluster.GetClient()
		a.gardenSynced = informersSynced(gardenCluster.GetCache())
	}
	return a
}

type actuator struct {
	client          client.Client
	gardenReader    client.Reader
	gardenSynced    func(context.Context) bool
	config          *rest.Config
	decoder         runtime.Decoder
	extensionConfig config.Config
}

// Reconcile the Extension resource.
//
//nolint:gocyclo // this is the main reconcile loop
func (a *actuator) Reconcile(ctx context.Context, log logr.Logger, ex *extensionsv1alpha1.Extension) error {
	if ex.Spec.Class != nil && *ex.Spec.Class == extensionsv1alpha1.ExtensionClassGarden {
		return a.reconcileGarden(ctx, log, ex)
	}

	cluster, err := helper.GetClusterForExtension(ctx, a.client, ex)
	if err != nil {
		return err
	}

	extSpec := &extensionspec.ExtensionSpec{}
	if ex.Spec.ProviderConfig != nil && ex.Spec.ProviderConfig.Raw != nil {
		if err := json.Unmarshal(ex.Spec.ProviderConfig.Raw, &extSpec); err != nil {
			return err
		}
	}

	// Apply the operator-configured default rule if the Extension resource does
	// not define a rule of its own. This happens, for example, when the
	// extension is enabled for all shoots via autoEnable and the Shoot does not
	// specify a providerConfig. A rule provided by the shoot always takes
	// precedence over the default rule.
	applyDefaultRule(extSpec, a.extensionConfig.DefaultRule)

	if extSpec.Rule != nil {
		if err := a.resolveCIDRRefs(ctx, extSpec.Rule, ex.GetNamespace(), cluster.Shoot.Spec.Resources); err != nil {
			return err
		}
	}

	// validate the ExtensionSpec
	if err := ValidateExtensionSpec(extSpec, a.extensionConfig.MaxAllowedCIDRs, nil); err != nil {
		return err
	}

	istioNamespace, istioLabels, err := a.findIstioNamespaceForExtension(ctx, ex)
	if err != nil {
		// we ignore errors for hibernated clusters if they don't have a Gateway
		// resource for the extension to get the istio namespace from
		if controller.IsHibernated(cluster) {
			return client.IgnoreNotFound(err)
		}
		return err
	}

	extState, err := getExtensionState(ex)
	if err != nil {
		return err
	}

	hosts := make([]string, 0)
	if len(cluster.Shoot.Status.AdvertisedAddresses) < 1 {
		return ErrNoAdvertisedAddresses
	}

	for _, address := range cluster.Shoot.Status.AdvertisedAddresses {
		hosts = append(hosts, strings.Split(address.URL, "//")[1])
	}
	var shootSpecificCIDRs []string
	var alwaysAllowedCIDRs []string

	alwaysAllowedCIDRs = append(alwaysAllowedCIDRs, helper.GetSeedSpecificAllowedCIDRs(cluster.Seed)...)

	// This relies on the LB hairpinning in-cluster traffic out and back in
	// through the Seed's egress IP, which is the common case when the LB
	// exposes ipMode: Proxy and the CNI does not short-circuit clusterIP
	// traffic (e.g., Cilium with bpfSocketLBHostnsOnly: true), or when the LB
	// is hostname-based (e.g., AWS) and there is no LB IP to short-circuit.
	if ok, err := a.needsSeedEgressCIDRs(ctx, istioNamespace); err != nil {
		log.Error(err, "unable to get Istio Ingressgateway service", "namespace", istioNamespace)
		return fmt.Errorf("unable to get istio service: %w", err)
	} else if ok {
		egressCIDRs, err := a.getSeedEgressIPOnManagedSeeds(ctx)
		if err != nil {
			return err
		}
		alwaysAllowedCIDRs = append(alwaysAllowedCIDRs, egressCIDRs...)
	}

	if len(a.extensionConfig.AdditionalAllowedCIDRs) >= 1 {
		alwaysAllowedCIDRs = append(alwaysAllowedCIDRs, a.extensionConfig.AdditionalAllowedCIDRs...)
	}

	// Gardener supports workerless Shoots. These don't have an associated
	// Infrastructure object and don't need Node- or Pod-specific CIDRs to be
	// allowed. Therefore, skip these steps for workerless Shoots.
	if !v1beta1helper.IsWorkerless(cluster.Shoot) {
		shootSpecificCIDRs = append(shootSpecificCIDRs, helper.GetShootNodeSpecificAllowedCIDRs(cluster.Shoot)...)

		infra, err := helper.GetInfrastructureForExtension(ctx, a.client, ex, cluster.Shoot.Name)
		if err != nil {
			return err
		}

		shootSpecificCIDRs = append(shootSpecificCIDRs, infra.Status.EgressCIDRs...)
	}

	if err := a.createSeedResources(
		ctx,
		log,
		ex.GetNamespace(),
		extSpec,
		cluster,
		hosts,
		shootSpecificCIDRs,
		alwaysAllowedCIDRs,
		istioNamespace,
		istioLabels,
	); err != nil {
		return err
	}

	extState.IstioNamespace = &istioNamespace

	return a.updateStatus(ctx, ex, extState)
}

// extensionSpec parses the Extension's providerConfig, applies the default rule
// and validates the result.
func (a *actuator) extensionSpec(ex *extensionsv1alpha1.Extension) (*extensionspec.ExtensionSpec, error) {
	spec, err := parseExtensionSpec(ex)
	if err != nil {
		return nil, err
	}
	return spec, a.completeExtensionSpec(spec)
}

// parseExtensionSpec parses the Extension's providerConfig without applying
// defaults or validating it.
func parseExtensionSpec(ex *extensionsv1alpha1.Extension) (*extensionspec.ExtensionSpec, error) {
	spec := &extensionspec.ExtensionSpec{}
	if ex.Spec.ProviderConfig != nil && ex.Spec.ProviderConfig.Raw != nil {
		if err := json.Unmarshal(ex.Spec.ProviderConfig.Raw, spec); err != nil {
			return nil, err
		}
	}
	return spec, nil
}

// completeExtensionSpec applies the default rule to the spec and validates it.
func (a *actuator) completeExtensionSpec(spec *extensionspec.ExtensionSpec) error {
	applyDefaultRule(spec, a.extensionConfig.DefaultRule)
	// cidrRefs reference the resources of a Shoot, which a Garden does not have.
	if spec.Rule != nil && len(spec.Rule.CIDRRefs) > 0 {
		return ErrSpecCIDRRefsUnsupported
	}
	return ValidateExtensionSpec(spec, a.extensionConfig.MaxAllowedCIDRs, nil)
}

// applyDefaultRule sets the given default rule on the ExtensionSpec if the spec
// does not define a rule of its own. A rule from the spec (i.e. from the Shoot's
// providerConfig) always takes precedence; the default is only used as a
// fallback. A nil defaultRule leaves the spec untouched.
func applyDefaultRule(spec *extensionspec.ExtensionSpec, defaultRule *envoyfilters.ACLRule) {
	if spec.Rule == nil && defaultRule != nil {
		spec.Rule = defaultRule
	}
}

// resolveCIDRRefs fetches each ConfigMap referenced by rule.CIDRRefs, parses
// the YAML list stored in data["cidrs"], appends the results to rule.Cidrs, and
// then normalizes the merged list (removes invalids, deduplicates, collapses
// subnets). namespace is the shoot control-plane namespace. shootResources maps
// logical resource reference names to actual CrossVersionObjectReferences.
func (a *actuator) resolveCIDRRefs(ctx context.Context, rule *envoyfilters.ACLRule, namespace string, shootResources []gardencorev1beta1.NamedResourceReference) error {
	for _, ref := range rule.CIDRRefs {
		var cvRef *autoscalingv1.CrossVersionObjectReference
		for _, r := range shootResources {
			if r.Name == ref.Name {
				cvRef = &r.ResourceRef
				break
			}
		}
		if cvRef == nil {
			return fmt.Errorf("cidrRef %q not found in shoot spec.resources", ref.Name)
		}
		cm := &corev1.ConfigMap{}
		if err := controller.GetObjectByReference(ctx, a.client, cvRef, namespace, cm); err != nil {
			return fmt.Errorf("failed to get resource reference %q: %w", ref.Name, err)
		}
		raw, ok := cm.Data["cidrs"]
		if !ok {
			continue
		}
		var cidrs []string
		if err := k8syaml.Unmarshal([]byte(raw), &cidrs); err != nil {
			return fmt.Errorf("failed to parse cidrs from ConfigMap %s/%s: %w", cm.Namespace, cm.Name, err)
		}
		rule.Cidrs = append(rule.Cidrs, cidrs...)
	}
	if len(rule.CIDRRefs) > 0 {
		rule.Cidrs = helper.NormalizeCIDRs(rule.Cidrs)
	}
	return nil
}

// ValidateExtensionSpec checks if the ExtensionSpec exists, and if its action,
// type and CIDRs are valid. It also checks if the number of CIDRs does not exceed maxAllowedCIDRs.
// shootResourceNames is used to verify that each cidrRef name exists in the shoot's spec.resources;
func ValidateExtensionSpec(spec *extensionspec.ExtensionSpec, maxAllowedCIDRs int, shootResourceNames []string) error {
	if err := validateRule(spec.Rule, maxAllowedCIDRs, shootResourceNames); err != nil {
		return err
	}

	for name, gateway := range spec.GatewayRules {
		if len(validation.IsDNS1123Subdomain(name)) > 0 {
			return fmt.Errorf("%w: %q", ErrSpecGatewayName, name)
		}
		if gateway.Rule != nil {
			if len(gateway.Rule.CIDRRefs) > 0 {
				return fmt.Errorf("invalid rule for Gateway %s: %w", name, ErrSpecCIDRRefsUnsupported)
			}
			if err := validateRule(gateway.Rule, maxAllowedCIDRs, nil); err != nil {
				return fmt.Errorf("invalid rule for Gateway %s: %w", name, err)
			}
		}
	}

	return nil
}

func validateRule(rule *envoyfilters.ACLRule, maxAllowedCIDRs int, shootResourceNames []string) error {
	if rule == nil {
		return ErrSpecRule
	}

	// action
	a := strings.ToLower(rule.Action)
	if a != "allow" && a != "deny" {
		return ErrSpecAction
	}

	// type
	t := strings.ToLower(rule.Type)
	if t != "direct_remote_ip" &&
		t != "remote_ip" &&
		t != "source_ip" {
		return ErrSpecType
	}

	// cidrs — at admission time cidrRefs can substitute for inline cidrs
	if len(rule.Cidrs) == 0 && len(rule.CIDRRefs) == 0 {
		return ErrSpecCIDROrRef
	}

	if maxAllowedCIDRs > 0 && len(rule.Cidrs) > maxAllowedCIDRs {
		return ErrSpecTooManyCIDRs
	}

	for ii := range rule.Cidrs {
		_, mask, err := net.ParseCIDR(rule.Cidrs[ii])
		if err != nil {
			return err
		}
		if mask == nil {
			return ErrSpecCIDR
		}
	}

	if shootResourceNames != nil {
		for _, ref := range rule.CIDRRefs {
			found := slices.Contains(shootResourceNames, ref.Name)
			if !found {
				return fmt.Errorf("%w: %q", ErrSpecCIDRRefNotInShoot, ref.Name)
			}
		}
	}

	return nil
}

// Delete the Extension resource.
func (a *actuator) Delete(ctx context.Context, log logr.Logger, ex *extensionsv1alpha1.Extension) error {
	namespace := ex.GetNamespace()
	log.Info("Component is being deleted", "component", "", "namespace", namespace)

	if ex.Spec.Class != nil && *ex.Spec.Class == extensionsv1alpha1.ExtensionClassGarden {
		return a.deleteGardenResources(ctx, log, namespace)
	}
	return a.deleteResources(ctx, log, namespace, ResourceNameSeed)
}

// ForceDelete implements Network.Actuator.
func (a *actuator) ForceDelete(ctx context.Context, log logr.Logger, ex *extensionsv1alpha1.Extension) error {
	return a.Delete(ctx, log, ex)
}

// Restore the Extension resource.
func (a *actuator) Restore(ctx context.Context, log logr.Logger, ex *extensionsv1alpha1.Extension) error {
	return a.Reconcile(ctx, log, ex)
}

// Migrate the Extension resource.
func (a *actuator) Migrate(ctx context.Context, log logr.Logger, ex *extensionsv1alpha1.Extension) error {
	namespace := ex.GetNamespace()
	if err := managedresources.SetKeepObjects(ctx, a.client, namespace, ResourceNameSeed, true); err != nil {
		return client.IgnoreNotFound(err)
	}
	return a.Delete(ctx, log, ex)
}

func (a *actuator) createSeedResources(
	ctx context.Context,
	log logr.Logger,
	namespace string,
	spec *extensionspec.ExtensionSpec,
	cluster *controller.Cluster,
	hosts []string,
	shootSpecificCIDRs []string,
	alwaysAllowedCIDRs []string,
	istioNamespace string,
	istioLabels map[string]string,
) error {
	var err error

	alwaysAllowedCIDRs = append(alwaysAllowedCIDRs, shootSpecificCIDRs...)

	apiEnvoyFilterSpec, err := envoyfilters.BuildAPIEnvoyFilterSpecForHelmChart(
		spec.Rule, hosts, alwaysAllowedCIDRs, istioLabels,
	)
	if err != nil {
		return err
	}

	vpnEnvoyFilterSpec, err := envoyfilters.BuildVPNEnvoyFilterSpecForHelmChart(
		cluster, spec.Rule, alwaysAllowedCIDRs, istioLabels,
	)
	if err != nil {
		return err
	}
	httpProxyEnvoyFilterSpec, err := envoyfilters.BuildHTTPProxyEnvoyFilterSpecForHelmChart(
		cluster, spec.Rule, alwaysAllowedCIDRs, istioLabels,
	)
	if err != nil {
		return err
	}

	ownerNamespace := &corev1.Namespace{}
	if err := a.client.Get(ctx, client.ObjectKey{Name: namespace}, ownerNamespace); err != nil {
		return fmt.Errorf("failed to get namespace %q: %w", namespace, err)
	}
	ownerNamespaceGVK, err := apiutil.GVKForObject(ownerNamespace, kubernetes.SeedScheme)
	if err != nil {
		return fmt.Errorf("failed to get GVK for namespace %q: %w", ownerNamespace.Name, err)
	}
	namespaceOwnerRef := metav1.NewControllerRef(ownerNamespace, ownerNamespaceGVK)

	ingressGroups, err := a.findIngressGatewayGroups(ctx, log, namespace, helper.GetSeedIngressDomain(cluster.Seed))
	if err != nil {
		return err
	}

	var ingressEnvoyFilterSpecs []map[string]interface{}
	for _, g := range ingressGroups {
		spec, err := envoyfilters.BuildIngressEnvoyFilterSpecForHelmChart(
			spec.Rule, g.Hosts, alwaysAllowedCIDRs, g.Labels)
		if err != nil {
			return err
		}
		if spec != nil {
			ingressEnvoyFilterSpecs = append(ingressEnvoyFilterSpecs, map[string]interface{}{
				"namespace": g.Namespace,
				"spec":      spec,
			})
		}
	}

	cfg := map[string]interface{}{
		"shootName":                cluster.Shoot.Status.TechnicalID,
		"targetNamespace":          istioNamespace,
		"namespaceOwnerRef":        namespaceOwnerRef,
		"apiEnvoyFilterSpec":       apiEnvoyFilterSpec,
		"vpnEnvoyFilterSpec":       vpnEnvoyFilterSpec,
		"httpProxyEnvoyFilterSpec": httpProxyEnvoyFilterSpec,
		"ingressEnvoyFilterSpecs":  ingressEnvoyFilterSpecs,
	}

	cfg, err = chart.InjectImages(cfg, imagevector.ImageVector(), []string{ImageName})
	if err != nil {
		return fmt.Errorf("failed to find image version for %s: %v", ImageName, err)
	}

	renderer, err := chartrenderer.NewForConfig(a.config)
	if err != nil {
		return errors.Wrap(err, "could not create chart renderer")
	}

	log.Info("Component is being applied", "component", "component-name", "namespace", namespace)

	return a.createManagedResource(ctx, namespace, ResourceNameSeed, "seed", renderer, ChartNameSeed, namespace, cfg, nil, charts.Seed)
}

func (a *actuator) deleteResources(ctx context.Context, log logr.Logger, namespace, name string) error {
	log.Info("Deleting managed resource", "namespace", namespace, "name", name)

	if err := managedresources.Delete(ctx, a.client, namespace, name, false); err != nil {
		return err
	}

	timeoutCtx, cancel := context.WithTimeout(ctx, deletionTimeout)
	defer cancel()
	return managedresources.WaitUntilDeleted(timeoutCtx, a.client, namespace, name)
}

func (a *actuator) createManagedResource(
	ctx context.Context,
	namespace, name, class string,
	renderer chartrenderer.Interface,
	chartName, chartNamespace string,
	chartValues map[string]interface{},
	injectedLabels map[string]string,
	embeddedChart embed.FS,
) error {
	renderedChart, err := renderer.RenderEmbeddedFS(embeddedChart, chartName, chartName, chartNamespace, chartValues)
	if err != nil {
		return err
	}

	// Compress the rendered manifests with brotli to keep the ManagedResource secret below the size limit, even with
	// a large number of configured CIDRs. gardener-resource-manager decompresses secret keys with suffix '.br'.
	registry := managedresources.NewRegistry(kubernetes.SeedScheme, kubernetes.SeedCodec, kubernetes.SeedSerializer)
	registry.AddSerialized(chartName, renderedChart.Manifest())
	data, err := registry.SerializedObjects()
	if err != nil {
		return fmt.Errorf("failed to compress rendered chart %q: %w", chartName, err)
	}

	keepObjects := false
	forceOverwriteAnnotations := false
	return managedresources.Create(
		ctx,
		a.client,
		namespace,
		name,
		map[string]string{}, // labels
		false,               // secretNameWithPrefix
		class,
		data,
		&keepObjects,
		injectedLabels,
		&forceOverwriteAnnotations,
	)
}

func (a *actuator) updateStatus(
	ctx context.Context,
	ex *extensionsv1alpha1.Extension,
	state *ExtensionState,
) error {
	stateJSON, err := json.Marshal(state)
	if err != nil {
		return err
	}

	patch := client.MergeFrom(ex.DeepCopy())

	ex.Status.State = &runtime.RawExtension{Raw: stateJSON}
	return a.client.Status().Patch(ctx, ex, patch)
}

func getExtensionState(ex *extensionsv1alpha1.Extension) (*ExtensionState, error) {
	extState := &ExtensionState{}
	if ex.Status.State != nil && ex.Status.State.Raw != nil {
		if err := json.Unmarshal(ex.Status.State.Raw, &extState); err != nil {
			return nil, err
		}
	}

	return extState, nil
}

// findIstioNamespaceForExtension finds the Istio namespace by the Istio Gateway
// object named "kube-apiserver", which is expected to be present in every
// Shoot namespace (except when the Shoot is hibernated - in this case, the
// function returns a NotFoundError which the caller should handle).
//
// The Gateway object has a Selector field that selects a Deployment in the
// namespace we need. We list Deployments filtered by the labelSelector and
// return the namespace of the returned Deployment.
func (a *actuator) findIstioNamespaceForExtension(
	ctx context.Context, ex *extensionsv1alpha1.Extension,
) (
	istioNamespace string,
	istioLabels map[string]string,
	err error,
) {
	gw := istionetworkv1beta1.Gateway{}

	err = a.client.Get(ctx, client.ObjectKey{
		Namespace: ex.Namespace,
		Name:      istioGatewayName,
	}, &gw)
	if err != nil {
		return "", nil, err
	}

	istioNamespace, err = a.findIstioNamespace(ctx, gw.Spec.Selector)
	return istioNamespace, gw.Spec.Selector, err
}

func (a *actuator) findIstioNamespace(ctx context.Context, selector map[string]string) (string, error) {
	if len(selector) == 0 {
		return "", errors.New("Istio gateway has no workload selector")
	}
	deployments := appsv1.DeploymentList{}
	if err := a.client.List(ctx, &deployments, client.MatchingLabels(selector)); err != nil {
		return "", err
	}
	if len(deployments.Items) != 1 {
		return "", fmt.Errorf("no istio namespace could be selected, because the number of deployments found is %d", len(deployments.Items))
	}

	return deployments.Items[0].Namespace, nil
}

// ingressGroup holds the hosts and the istio workload selector+namespace for
// one group of ingress Gateway resources that share the same selector.
type ingressGroup struct {
	Namespace string
	Labels    map[string]string
	Hosts     []string
}

// findIngressGatewayGroups lists all Istio Gateway resources in the shoot
// namespace, groups them by selector, and resolves each selector to the istio
// namespace of the matching Deployment. Returns one group per distinct selector.
func (a *actuator) findIngressGatewayGroups(ctx context.Context, log logr.Logger, namespace, seedIngressDomain string) ([]ingressGroup, error) {
	if seedIngressDomain == "" {
		log.Info("findIngressGatewayGroups: no seed ingress domain, skipping")
		return nil, nil
	}
	gwList := istionetworkv1beta1.GatewayList{}
	if err := a.client.List(ctx, &gwList, client.InNamespace(namespace)); err != nil {
		return nil, err
	}
	log.Info("findIngressGatewayGroups: listed gateways", "count", len(gwList.Items), "namespace", namespace, "seedIngressDomain", seedIngressDomain)

	type key = string // JSON-encoded selector map, used for deduplication
	hostsByKey := map[key][]string{}
	selectorByKey := map[key]map[string]string{}

	suffix := "." + seedIngressDomain
	for i := range gwList.Items {
		gw := gwList.Items[i]
		sel := gw.Spec.Selector
		if len(sel) == 0 {
			log.Info("findIngressGatewayGroups: skipping gateway with empty selector", "gateway", gw.Name)
			continue
		}
		k := metav1.FormatLabelSelector(metav1.SetAsLabelSelector(sel))
		selectorByKey[k] = sel
		for _, server := range gw.Spec.Servers {
			for _, host := range server.Hosts {
				if strings.HasSuffix(host, suffix) {
					log.Info("findIngressGatewayGroups: found ingress host", "gateway", gw.Name, "host", host, "selector", sel)
					hostsByKey[k] = append(hostsByKey[k], host)
					break // one host per server entry suffices (avoids duplicate patches on same filter chain)
				}
			}
		}
	}

	var groups []ingressGroup
	for k, sel := range selectorByKey {
		hosts := hostsByKey[k]
		if len(hosts) == 0 {
			log.Info("findIngressGatewayGroups: no ingress hosts for selector, skipping", "selector", sel)
			continue
		}
		deployments := appsv1.DeploymentList{}
		if err := a.client.List(ctx, &deployments, client.MatchingLabels(sel)); err != nil {
			return nil, err
		}
		log.Info("findIngressGatewayGroups: deployment lookup", "selector", sel, "found", len(deployments.Items))
		if len(deployments.Items) != 1 {
			return nil, fmt.Errorf("could not resolve istio namespace for ingress selector %v: found %d deployments", sel, len(deployments.Items))
		}
		slices.Sort(hosts)
		groups = append(groups, ingressGroup{
			Namespace: deployments.Items[0].Namespace,
			Labels:    sel,
			Hosts:     hosts,
		})
	}
	slices.SortFunc(groups, func(a, b ingressGroup) int {
		ka := metav1.FormatLabelSelector(metav1.SetAsLabelSelector(labels.Set(a.Labels)))
		kb := metav1.FormatLabelSelector(metav1.SetAsLabelSelector(labels.Set(b.Labels)))
		return strings.Compare(ka, kb)
	})
	log.Info("findIngressGatewayGroups: returning groups", "count", len(groups))
	return groups, nil
}

// needsSeedEgressCIDRs checks whether in-cluster traffic to the
// `istio-ingressgateway` LoadBalancer Service leaves the cluster and re-enters
// through the load balancer, so that Envoy sees the Seed's egress IP as source.
// This is the case if an ingress entry
//   - exposes the service with the Proxy IPMode, or
//   - is hostname-based (e.g., AWS ELB/NLB). There is no LB IP that kube-proxy
//     or the CNI could short-circuit, so clients resolve the hostname via DNS
//     and connect to the load balancer's public IPs.
func (a *actuator) needsSeedEgressCIDRs(
	ctx context.Context,
	namespace string,
) (bool, error) {
	svc := corev1.Service{}
	err := a.client.Get(
		ctx,
		client.ObjectKey{
			Name:      v1beta1constants.DefaultSNIIngressServiceName,
			Namespace: namespace,
		},
		&svc)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}

	for _, ing := range svc.Status.LoadBalancer.Ingress {
		if m := ing.IPMode; m != nil && *m == corev1.LoadBalancerIPModeProxy {
			return true, nil
		}
		if ing.IP == "" && ing.Hostname != "" {
			return true, nil
		}
	}

	return false, nil
}

// getSeedEgressIPOnManagedSeeds returns the egressIP CIDRs of the ManagedSeed, if the
// Seed is not a shoot, it will return an empty list
func (a *actuator) getSeedEgressIPOnManagedSeeds(ctx context.Context) ([]string, error) {
	cm := corev1.ConfigMap{}
	if err := a.client.Get(ctx,
		client.ObjectKey{
			Name:      v1beta1constants.ConfigMapNameShootInfo,
			Namespace: metav1.NamespaceSystem,
		},
		&cm); err != nil {
		if apierrors.IsNotFound(err) {
			return []string{}, nil
		}
		return nil, err
	}

	cidrsStr, ok := cm.Data["egressCIDRs"]
	if !ok {
		return nil, errors.New("unable to get egress CIDRs from shoot-info ConfigMap")
	}

	var cidrs []string
	for i := range strings.SplitSeq(cidrsStr, ",") {
		_, _, err := net.ParseCIDR(i)
		if err != nil {
			return nil, err
		}
		cidrs = append(cidrs, i)
	}

	return cidrs, nil
}
