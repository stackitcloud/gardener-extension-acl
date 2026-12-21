package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/andybalholm/brotli"
	gardencorev1beta1 "github.com/gardener/gardener/pkg/apis/core/v1beta1"
	extensionsv1alpha1 "github.com/gardener/gardener/pkg/apis/extensions/v1alpha1"
	operatorv1alpha1 "github.com/gardener/gardener/pkg/apis/operator/v1alpha1"
	"github.com/gardener/gardener/pkg/apis/resources/v1alpha1"
	seedmanagementv1alpha1 "github.com/gardener/gardener/pkg/apis/seedmanagement/v1alpha1"
	"github.com/gardener/gardener/pkg/utils/managedresources"
	. "github.com/gardener/gardener/pkg/utils/test/matchers"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	istio_networkingv1beta1 "istio.io/api/networking/v1beta1"
	istionetworkingv1alpha3 "istio.io/client-go/pkg/apis/networking/v1alpha3"
	istionetworkingv1beta1 "istio.io/client-go/pkg/apis/networking/v1beta1"
	autoscalingv1 "k8s.io/api/autoscaling/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/yaml"

	"github.com/stackitcloud/gardener-extension-acl/pkg/controller/config"
	"github.com/stackitcloud/gardener-extension-acl/pkg/envoyfilters"
	"github.com/stackitcloud/gardener-extension-acl/pkg/extensionspec"
)

var _ = Describe("Garden ACL reconciliation", func() {
	var (
		a              *actuator
		namespace      string
		istioNamespace string
		ext            *extensionsv1alpha1.Extension
		gateway        *istionetworkingv1beta1.Gateway
		garden         *operatorv1alpha1.Garden
	)

	BeforeEach(func() {
		gardenNamespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "garden-runtime-"}}
		Expect(k8sClient.Create(ctx, gardenNamespace)).To(Succeed())
		namespace = gardenNamespace.Name
		garden = &operatorv1alpha1.Garden{
			ObjectMeta: metav1.ObjectMeta{Name: "runtime"},
			Spec: operatorv1alpha1.GardenSpec{
				RuntimeCluster: operatorv1alpha1.RuntimeCluster{
					Ingress: operatorv1alpha1.Ingress{
						Controller: gardencorev1beta1.IngressController{Kind: "nginx"},
					},
					Networking: operatorv1alpha1.RuntimeNetworking{
						Pods:     []string{"10.1.0.0/16"},
						Nodes:    []string{"172.18.0.0/24"},
						Services: []string{"10.2.0.0/16"},
					},
				},
				VirtualCluster: operatorv1alpha1.VirtualCluster{
					Gardener:   operatorv1alpha1.Gardener{ClusterIdentity: "test"},
					Kubernetes: operatorv1alpha1.Kubernetes{Version: "1.30.0"},
					Maintenance: operatorv1alpha1.Maintenance{
						TimeWindow: gardencorev1beta1.MaintenanceTimeWindow{
							Begin: "000000+0000",
							End:   "010000+0000",
						},
					},
					Networking: operatorv1alpha1.Networking{
						Services: []string{"10.3.0.0/16"},
					},
				},
			},
		}
		Expect(k8sClient.Create(ctx, garden)).To(Succeed())
		istioNamespace = createNewIstioNamespace()
		selector := map[string]string{"app": "istio-ingressgateway", "istio": istioNamespace}
		createNewIstioDeployment(istioNamespace, selector)
		gateway = createNewGateway(operatorv1alpha1.DeploymentNameVirtualGardenKubeAPIServer, namespace, selector)
		gateway.Spec.Servers = []*istio_networkingv1beta1.Server{{
			Hosts: []string{"api.garden.example.com", "api.garden-alias.example.com"},
		}}
		Expect(k8sClient.Update(ctx, gateway)).To(Succeed())

		ext = createNewExtension(namespace, []byte(`{"rule":{"action":"ALLOW","type":"remote_ip","cidrs":["192.0.2.0/24"]}}`))
		ext.Spec.Class = ptr.To(extensionsv1alpha1.ExtensionClassGarden)
		Expect(k8sClient.Update(ctx, ext)).To(Succeed())
		a = getNewActuator()
		a.gardenReader = newFakeVirtualGardenClient()
		a.extensionConfig.AdditionalAllowedCIDRs = []string{"198.51.100.0/24"}
	})

	AfterEach(func() {
		Expect(k8sClient.Delete(ctx, garden)).To(Succeed())
		deleteNamespace(namespace)
		deleteNamespace(istioNamespace)
	})

	readResources := func() map[string][]byte {
		GinkgoHelper()
		mr := &v1alpha1.ManagedResource{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: ResourceNameGarden, Namespace: namespace}, mr)).To(Succeed())
		Expect(mr.Spec.Class).To(Equal(ptr.To("seed")))
		secret := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: mr.Spec.SecretRefs[0].Name, Namespace: namespace}, secret)).To(Succeed())

		// The manifests are brotli-compressed into a single key; split them again into one entry per EnvoyFilter.
		Expect(secret.Data).To(HaveLen(1))
		Expect(secret.Data).To(HaveKey("data.yaml.br"))
		decompressed, err := io.ReadAll(brotli.NewReader(bytes.NewReader(secret.Data["data.yaml.br"])))
		Expect(err).NotTo(HaveOccurred())
		result := map[string][]byte{}
		for _, doc := range strings.Split(string(decompressed), "---\n") {
			filter := &istionetworkingv1alpha3.EnvoyFilter{}
			Expect(yaml.Unmarshal([]byte(doc), filter)).To(Succeed())
			result[filter.Name+".yaml"] = []byte(doc)
		}
		return result
	}

	It("protects the API and wildcard SNI chains without Shoot or Seed objects", func() {
		gateway.Spec.Servers = append(gateway.Spec.Servers, &istio_networkingv1beta1.Server{
			Hosts: []string{"api.other.example.com"},
		})
		Expect(k8sClient.Update(ctx, gateway)).To(Succeed())
		wildcard := createNewGateway(gateway.Name+"-wildcard", namespace, gateway.Spec.Selector)
		wildcard.Spec.Servers = []*istio_networkingv1beta1.Server{{Hosts: []string{"api.wildcard.example.com"}}}
		Expect(k8sClient.Update(ctx, wildcard)).To(Succeed())

		Expect(a.Reconcile(ctx, logger, ext)).To(Succeed())

		data := readResources()
		Expect(data).To(HaveLen(3))
		var hosts []string
		for _, raw := range data {
			filter := &istionetworkingv1alpha3.EnvoyFilter{}
			Expect(yaml.Unmarshal(raw, filter)).To(Succeed())
			Expect(filter.Kind).To(Equal("EnvoyFilter"))
			Expect(filter.APIVersion).To(Equal("networking.istio.io/v1alpha3"))
			Expect(filter.Namespace).To(Equal(istioNamespace))
			Expect(filter.Spec.WorkloadSelector.Labels).To(Equal(gateway.Spec.Selector))
			Expect(filter.Spec.ConfigPatches).To(HaveLen(1))
			hosts = append(hosts, filter.Spec.ConfigPatches[0].Match.GetListener().FilterChain.Sni)
			Expect(raw).To(ContainSubstring("192.0.2.0"))
			Expect(raw).To(ContainSubstring("198.51.100.0"))
			Expect(raw).To(ContainSubstring("10.1.0.0"))
			Expect(raw).To(ContainSubstring("172.18.0.0"))
			Expect(raw).NotTo(ContainSubstring("acl-vpn"))
			Expect(raw).NotTo(ContainSubstring("acl-ingress"))
			Expect(k8sClient.Create(ctx, filter)).To(Succeed())
		}
		Expect(hosts).To(ConsistOf("api.garden.example.com", "api.other.example.com", "api.wildcard.example.com"))
	})

	It("uses the runtime default rule only when no rule is provided", func() {
		a.extensionConfig.DefaultRule = &envoyfilters.ACLRule{
			Action: "ALLOW", Type: "remote_ip", Cidrs: []string{"203.0.113.0/24"},
		}
		Expect(a.Reconcile(ctx, logger, ext)).To(Succeed())
		for _, raw := range readResources() {
			Expect(raw).To(ContainSubstring("192.0.2.0"))
			Expect(raw).NotTo(ContainSubstring("203.0.113.0"))
		}

		ext.Spec.ProviderConfig = nil
		Expect(a.Reconcile(ctx, logger, ext)).To(Succeed())
		for _, raw := range readResources() {
			Expect(raw).To(ContainSubstring("203.0.113.0"))
			Expect(raw).NotTo(ContainSubstring("192.0.2.0"))
			Expect(raw).To(ContainSubstring("10.1.0.0"))
			Expect(raw).To(ContainSubstring("172.18.0.0"))
		}
	})

	It("allows egress CIDRs reported by ManagedSeed Shoots once the virtual Garden cache has synced", func() {
		synced := false
		a.gardenSynced = func(context.Context) bool { return synced }
		a.gardenReader = newFakeVirtualGardenClient(
			&seedmanagementv1alpha1.ManagedSeed{
				ObjectMeta: metav1.ObjectMeta{Name: "managed-seed", Namespace: "garden"},
				Spec: seedmanagementv1alpha1.ManagedSeedSpec{
					Shoot: &seedmanagementv1alpha1.Shoot{Name: "managed-seed-shoot"},
				},
			},
			&gardencorev1beta1.Shoot{
				ObjectMeta: metav1.ObjectMeta{Name: "managed-seed-shoot", Namespace: "garden"},
				Status: gardencorev1beta1.ShootStatus{
					Networking: &gardencorev1beta1.NetworkingStatus{
						EgressCIDRs: []string{"203.0.113.8/32"},
					},
				},
			},
		)

		Expect(a.Reconcile(ctx, logger, ext)).To(Succeed())
		for _, raw := range readResources() {
			Expect(raw).To(ContainSubstring("192.0.2.0"))
			Expect(raw).NotTo(ContainSubstring("203.0.113.8"))
		}

		synced = true
		Expect(a.Reconcile(ctx, logger, ext)).To(Succeed())
		for _, raw := range readResources() {
			Expect(raw).To(ContainSubstring("203.0.113.8"))
		}
	})

	It("reconciles ALLOW rules without ManagedSeed egress CIDRs if no Garden kubeconfig was injected", func() {
		a.gardenReader = nil

		Expect(a.Reconcile(ctx, logger, ext)).To(Succeed())
		for _, raw := range readResources() {
			Expect(raw).To(ContainSubstring("192.0.2.0"))
			Expect(raw).To(ContainSubstring("10.1.0.0"))
		}
	})

	It("does not request Garden API access for DENY rules", func() {
		a.gardenReader = nil
		ext.Spec.ProviderConfig = &runtime.RawExtension{
			Raw: []byte(`{"rule":{"action":"DENY","type":"remote_ip","cidrs":["192.0.2.0/24"]}}`),
		}

		Expect(a.Reconcile(ctx, logger, ext)).To(Succeed())
	})

	It("deploys the virtual Garden RBAC as ManagedResource if a Garden kubeconfig was injected", func() {
		Expect(a.Reconcile(ctx, logger, ext)).To(Succeed())

		mr := &v1alpha1.ManagedResource{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: ResourceNameGardenRBAC, Namespace: namespace}, mr)).To(Succeed())
		Expect(mr.Spec.Class).To(BeNil())

		secret := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: mr.Spec.SecretRefs[0].Name, Namespace: namespace}, secret)).To(Succeed())
		Expect(secret.Data).To(HaveKey("data.yaml.br"))
		raw, err := io.ReadAll(brotli.NewReader(bytes.NewReader(secret.Data["data.yaml.br"])))
		Expect(err).NotTo(HaveOccurred())
		manifests := string(raw)
		Expect(manifests).To(ContainSubstring("kind: Role\n"))
		Expect(manifests).To(ContainSubstring("managedseeds"))
		Expect(manifests).To(ContainSubstring("shoots"))
		Expect(manifests).To(ContainSubstring("kind: RoleBinding"))
		Expect(manifests).To(ContainSubstring("name: extension"))
		Expect(manifests).To(ContainSubstring("namespace: kube-system"))
	})

	It("does not deploy the virtual Garden RBAC without an injected Garden kubeconfig", func() {
		a.gardenReader = nil
		Expect(a.Reconcile(ctx, logger, ext)).To(Succeed())
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: ResourceNameGardenRBAC, Namespace: namespace}, &v1alpha1.ManagedResource{})).To(BeNotFoundError())
	})

	It("does nothing without a configured rule", func() {
		ext.Spec.ProviderConfig = nil
		Expect(a.Reconcile(ctx, logger, ext)).To(Succeed())
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: ResourceNameGarden, Namespace: namespace}, &v1alpha1.ManagedResource{})).To(BeNotFoundError())
	})

	It("removes previously applied ACLs when the rule is removed", func() {
		Expect(a.Reconcile(ctx, logger, ext)).To(Succeed())
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: ResourceNameGarden, Namespace: namespace}, &v1alpha1.ManagedResource{})).To(Succeed())

		ext.Spec.ProviderConfig = nil
		Expect(a.Reconcile(ctx, logger, ext)).To(Succeed())
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: ResourceNameGarden, Namespace: namespace}, &v1alpha1.ManagedResource{})).To(BeNotFoundError())
		// The virtual Garden watches stay active, so their RBAC is kept.
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: ResourceNameGardenRBAC, Namespace: namespace}, &v1alpha1.ManagedResource{})).To(Succeed())
	})

	It("deploys the virtual Garden RBAC even if the ACL reconciliation fails", func() {
		gateway.Spec.Servers = nil
		Expect(k8sClient.Update(ctx, gateway)).To(Succeed())
		Expect(a.Reconcile(ctx, logger, ext)).NotTo(Succeed())
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: ResourceNameGardenRBAC, Namespace: namespace}, &v1alpha1.ManagedResource{})).To(Succeed())
	})

	It("rejects unknown fields and the map form of gatewayRules", func() {
		for _, raw := range []string{
			`{"rule":{"action":"ALLOW","type":"remote_ip","cidrs":["192.0.2.0/24"]},"gatewayRule":[]}`,
			`{"rule":{"action":"ALLOW","type":"remote_ip","cidrs":["192.0.2.0/24"]},"gatewayRules":{"gardener-dashboard":{}}}`,
		} {
			ext.Spec.ProviderConfig = &runtime.RawExtension{Raw: []byte(raw)}
			Expect(a.Reconcile(ctx, logger, ext)).To(MatchError(ContainSubstring("invalid Garden providerConfig")))
		}
	})

	It("rejects gatewayRules without a common rule", func() {
		ext.Spec.ProviderConfig = &runtime.RawExtension{
			Raw: []byte(`{"gatewayRules":[{"name":"gardener-dashboard","rule":{"action":"ALLOW","type":"remote_ip","cidrs":["192.0.2.0/24"]}}]}`),
		}
		Expect(a.Reconcile(ctx, logger, ext)).To(MatchError(ErrSpecRule))
	})

	It("reports missing or unusable API gateways rather than applying an ineffective ACL", func() {
		gateway.Spec.Servers = nil
		Expect(k8sClient.Update(ctx, gateway)).To(Succeed())
		Expect(a.Reconcile(ctx, logger, ext)).To(MatchError(ContainSubstring("no servers")))
		Expect(k8sClient.Delete(ctx, gateway)).To(Succeed())
		Expect(a.Reconcile(ctx, logger, ext)).To(MatchError(ContainSubstring("virtual Garden API gateway")))
	})

	It("protects all Garden Gateways by default", func() {
		createNewGatewayWithHosts("gardener-dashboard", namespace, gateway.Spec.Selector, []string{"dashboard.example.com"})
		createNewGatewayWithHosts("gardener-discovery-server", namespace, gateway.Spec.Selector, []string{"discovery.example.com"})
		createNewGatewayWithHosts("perses-garden", namespace, gateway.Spec.Selector, []string{"perses.example.com"})

		Expect(a.Reconcile(ctx, logger, ext)).To(Succeed())
		Expect(readResources()).To(HaveLen(4))
		Expect(readResources()).To(HaveKey("acl-api-virtual-garden-kube-apiserver-0.yaml"))
		Expect(readResources()).To(HaveKey("acl-gateway-gardener-dashboard-0.yaml"))
		Expect(readResources()).To(HaveKey("acl-gateway-gardener-discovery-server-0.yaml"))
		Expect(readResources()).To(HaveKey("acl-gateway-perses-garden-0.yaml"))
	})

	It("uses the default rule for all Garden Gateways and applies configured overrides", func() {
		createNewGatewayWithHosts("gardener-dashboard", namespace, gateway.Spec.Selector, []string{"dashboard.example.com"})
		createNewGatewayWithHosts("perses-garden", namespace, gateway.Spec.Selector, []string{"perses.example.com"})
		ext.Spec.ProviderConfig.Raw = []byte(`{"rule":{"action":"ALLOW","type":"remote_ip","cidrs":["192.0.2.0/24"]},` +
			`"gatewayRules":[{"name":"gardener-dashboard","rule":{"action":"ALLOW","type":"remote_ip","cidrs":["203.0.113.0/24","198.51.100.0/24"]}}]}`)

		Expect(a.Reconcile(ctx, logger, ext)).To(Succeed())
		data := readResources()
		Expect(data).To(HaveLen(3))
		Expect(string(data["acl-gateway-gardener-dashboard-0.yaml"])).To(And(
			ContainSubstring("203.0.113.0"),
			ContainSubstring("198.51.100.0"),
			Not(ContainSubstring("192.0.2.0")),
		))
		Expect(string(data["acl-gateway-perses-garden-0.yaml"])).To(ContainSubstring("192.0.2.0"))
		Expect(string(data["acl-api-virtual-garden-kube-apiserver-0.yaml"])).To(And(ContainSubstring("192.0.2.0"), Not(ContainSubstring("203.0.113.0"))))

		ext.Spec.ProviderConfig.Raw = []byte(`{"rule":{"action":"ALLOW","type":"remote_ip","cidrs":["192.0.2.0/24"]},` +
			`"gatewayRules":[{"name":"prometheus-garden","rule":{"action":"DENY","type":"remote_ip","cidrs":["192.0.2.0/24"]}}]}`)
	})

	It("tolerates rules for Gateways that do not exist yet and applies them once they are created", func() {
		ext.Spec.ProviderConfig.Raw = []byte(`{"rule":{"action":"ALLOW","type":"remote_ip","cidrs":["192.0.2.0/24"]},` +
			`"gatewayRules":[{"name":"gardener-dashboard","rule":{"action":"ALLOW","type":"remote_ip","cidrs":["198.51.100.0/24"]}}]}`)

		Expect(a.Reconcile(ctx, logger, ext)).To(Succeed())
		Expect(readResources()).To(HaveLen(1))
		Expect(readResources()).To(HaveKey("acl-api-virtual-garden-kube-apiserver-0.yaml"))

		createNewGatewayWithHosts("gardener-dashboard", namespace, gateway.Spec.Selector, []string{"dashboard.example.com"})
		Expect(a.Reconcile(ctx, logger, ext)).To(Succeed())
		data := readResources()
		Expect(data).To(HaveLen(2))
		Expect(string(data["acl-gateway-gardener-dashboard-0.yaml"])).To(And(
			ContainSubstring("198.51.100.0"), Not(ContainSubstring("192.0.2.0"))))
	})

	Context("with cidrRefs", func() {
		const configMapName = "acl-allowed-cidrs"

		declareResource := func(name, apiVersion, kind, refName string) {
			GinkgoHelper()
			garden.Spec.Resources = append(garden.Spec.Resources, gardencorev1beta1.NamedResourceReference{
				Name:        name,
				ResourceRef: autoscalingv1.CrossVersionObjectReference{APIVersion: apiVersion, Kind: kind, Name: refName},
			})
			Expect(k8sClient.Update(ctx, garden)).To(Succeed())
		}
		createConfigMap := func(cidrs string) {
			GinkgoHelper()
			cm := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: configMapName, Namespace: "garden"},
				Data:       map[string]string{"cidrs": cidrs},
			}
			Expect(k8sClient.Create(ctx, cm)).To(Succeed())
			DeferCleanup(func() { Expect(k8sClient.Delete(ctx, cm)).To(Succeed()) })
		}

		BeforeEach(func() {
			ext.Spec.ProviderConfig.Raw = []byte(`{"rule":{"action":"ALLOW","type":"remote_ip","cidrs":["192.0.2.0/24"],"cidrRefs":[{"name":"office"}]},` +
				`"gatewayRules":[{"name":"gardener-dashboard","rule":{"action":"ALLOW","type":"remote_ip","cidrRefs":[{"name":"office"}]}}]}`)
			createNewGatewayWithHosts("gardener-dashboard", namespace, gateway.Spec.Selector, []string{"dashboard.example.com"})
		})

		It("adds the CIDRs of the referenced ConfigMaps to the common rule and to Gateway rules", func() {
			declareResource("office", "v1", "ConfigMap", configMapName)
			createConfigMap("- 203.0.113.0/24\n- 198.18.0.0/15\n")

			Expect(a.Reconcile(ctx, logger, ext)).To(Succeed())
			data := readResources()
			Expect(data).To(HaveLen(2))
			Expect(string(data["acl-api-virtual-garden-kube-apiserver-0.yaml"])).To(And(
				ContainSubstring("192.0.2.0"), ContainSubstring("203.0.113.0"), ContainSubstring("198.18.0.0")))
			Expect(string(data["acl-gateway-gardener-dashboard-0.yaml"])).To(And(
				ContainSubstring("203.0.113.0"), ContainSubstring("198.18.0.0"), Not(ContainSubstring("192.0.2.0"))))
		})

		It("picks up changes of the referenced ConfigMap", func() {
			declareResource("office", "v1", "ConfigMap", configMapName)
			createConfigMap("- 203.0.113.0/24\n")
			Expect(a.Reconcile(ctx, logger, ext)).To(Succeed())

			cm := &corev1.ConfigMap{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: configMapName, Namespace: "garden"}, cm)).To(Succeed())
			cm.Data["cidrs"] = "- 100.64.0.0/10\n"
			Expect(k8sClient.Update(ctx, cm)).To(Succeed())

			Expect(a.Reconcile(ctx, logger, ext)).To(Succeed())
			Expect(string(readResources()["acl-api-virtual-garden-kube-apiserver-0.yaml"])).To(And(
				ContainSubstring("100.64.0.0"), Not(ContainSubstring("203.0.113.0"))))
		})

		It("fails and keeps the applied ACLs if a referenced ConfigMap does not exist", func() {
			declareResource("office", "v1", "ConfigMap", configMapName)
			ext.Spec.ProviderConfig.Raw = []byte(`{"rule":{"action":"ALLOW","type":"remote_ip","cidrs":["192.0.2.0/24"]}}`)
			Expect(a.Reconcile(ctx, logger, ext)).To(Succeed())
			before := readResources()

			ext.Spec.ProviderConfig.Raw = []byte(`{"rule":{"action":"ALLOW","type":"remote_ip","cidrs":["192.0.2.0/24"],"cidrRefs":[{"name":"office"}]}}`)
			Expect(a.Reconcile(ctx, logger, ext)).To(MatchError(And(ContainSubstring(configMapName), ContainSubstring("not found"))))
			Expect(readResources()).To(Equal(before))
		})

		It("applies the inline CIDRs if ConfigMaps are missing while no ACLs have been applied yet", func() {
			declareResource("office", "v1", "ConfigMap", configMapName)
			ext.Spec.ProviderConfig.Raw = []byte(`{"rule":{"action":"ALLOW","type":"remote_ip","cidrs":["192.0.2.0/24"],"cidrRefs":[{"name":"office"}]}}`)

			Expect(a.Reconcile(ctx, logger, ext)).To(Succeed())
			Expect(string(readResources()["acl-api-virtual-garden-kube-apiserver-0.yaml"])).To(And(
				ContainSubstring("192.0.2.0"), Not(ContainSubstring("203.0.113.0"))))

			// Once ACLs have been applied, the missing ConfigMap is an error again and the ACLs stay as they are.
			Expect(a.Reconcile(ctx, logger, ext)).To(MatchError(ContainSubstring("not found")))

			createConfigMap("- 203.0.113.0/24\n")
			Expect(a.Reconcile(ctx, logger, ext)).To(Succeed())
			Expect(string(readResources()["acl-api-virtual-garden-kube-apiserver-0.yaml"])).To(And(
				ContainSubstring("192.0.2.0"), ContainSubstring("203.0.113.0")))
		})

		It("does not fall back if a rule has no inline CIDRs", func() {
			declareResource("office", "v1", "ConfigMap", configMapName)

			Expect(a.Reconcile(ctx, logger, ext)).To(MatchError(And(
				ContainSubstring("not found"), ContainSubstring("no fallback"), ContainSubstring("gardener-dashboard"))))
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: ResourceNameGarden, Namespace: namespace}, &v1alpha1.ManagedResource{})).To(BeNotFoundError())
		})

		It("fails for names that are not declared in spec.resources", func() {
			Expect(a.Reconcile(ctx, logger, ext)).To(MatchError(ContainSubstring(`cidrRef "office" not found in Garden spec.resources`)))
		})

		It("fails for references to other kinds than ConfigMaps", func() {
			declareResource("office", "v1", "Secret", configMapName)
			Expect(a.Reconcile(ctx, logger, ext)).To(MatchError(ContainSubstring("must refer to a ConfigMap")))
		})

		It("does not modify the configured default rule", func() {
			declareResource("office", "v1", "ConfigMap", configMapName)
			createConfigMap("- 203.0.113.0/24\n")
			a.extensionConfig.DefaultRule = &envoyfilters.ACLRule{
				Action: "ALLOW", Type: "remote_ip", Cidrs: []string{"192.0.2.0/24"},
			}
			ext.Spec.ProviderConfig = nil
			Expect(a.Reconcile(ctx, logger, ext)).To(Succeed())
			Expect(a.extensionConfig.DefaultRule.Cidrs).To(Equal([]string{"192.0.2.0/24"}))
		})
	})

	It("restores and deletes Garden resources without deleting Shoot resources", func() {
		Expect(managedresources.CreateForSeed(ctx, k8sClient, namespace, ResourceNameSeed, false, map[string][]byte{})).To(Succeed())
		Expect(k8sClient.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
			Name: "garden-access-extension", Namespace: namespace,
		}})).To(Succeed())
		Expect(a.Restore(ctx, logger, ext)).To(Succeed())
		Expect(readResources()).To(HaveLen(1))
		Expect(a.Delete(ctx, logger, ext)).To(Succeed())
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: ResourceNameGarden, Namespace: namespace}, &v1alpha1.ManagedResource{})).To(BeNotFoundError())
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: ResourceNameSeed, Namespace: namespace}, &v1alpha1.ManagedResource{})).To(Succeed())
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "garden-access-extension", Namespace: namespace}, &corev1.Secret{})).To(Succeed())
	})
})

var _ = Describe("actuator test", func() {
	var (
		a                                                *actuator
		shootNamespace1, shootNamespace2                 string
		istioNamespace1, istioNamespace2                 string
		istioNamespace1Selector, istioNamespace2Selector map[string]string
		istioIngressGatewayServiceName                   string
	)

	BeforeEach(func() {
		shootNamespace1 = createNewShootNamespace()
		istioNamespace1 = createNewIstioNamespace()
		istioIngressGatewayServiceName = "istio-ingressgateway"
		istioNamespace1Selector = map[string]string{
			"app":   "istio-ingressgateway",
			"istio": istioNamespace1,
		}

		createNewEnvoyFilter(shootNamespace1, istioNamespace1)
		createNewGateway("kube-apiserver", shootNamespace1, istioNamespace1Selector)
		createNewIstioDeployment(istioNamespace1, istioNamespace1Selector)
		createNewCluster(shootNamespace1)
		createNewInfrastructure(shootNamespace1)
		createNewService(
			istioIngressGatewayServiceName,
			istioNamespace1,
			istioNamespace1Selector,
			corev1.ServiceTypeLoadBalancer,
		)
		updateServiceStatus(
			istioIngressGatewayServiceName,
			istioNamespace1,
			corev1.ServiceStatus{
				LoadBalancer: corev1.LoadBalancerStatus{
					Ingress: []corev1.LoadBalancerIngress{{
						IP:     "1.1.1.1",
						IPMode: ptr.To(corev1.LoadBalancerIPModeProxy),
					}},
				},
			},
		)

		a = getNewActuator()
	})

	AfterEach(func() {
		deleteNamespace(shootNamespace1)
		deleteNamespace(istioNamespace1)
	})

	Describe("reconciliation of an ACL extension object", func() {
		It("should create managed resource containing acl-api-shoot and acl-vpn-shoot EnvoyFilter object", func() {
			extSpec := extensionspec.ExtensionSpec{
				Rule: &envoyfilters.ACLRule{
					Cidrs:  []string{"1.2.3.4/24"},
					Action: "ALLOW",
					Type:   "remote_ip",
				},
			}
			extSpecJSON, err := json.Marshal(extSpec)
			Expect(err).NotTo(HaveOccurred())
			ext := createNewExtension(shootNamespace1, extSpecJSON)
			Expect(ext).To(Not(BeNil()))

			Expect(a.Reconcile(ctx, logger, ext)).To(Succeed())

			mr := &v1alpha1.ManagedResource{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: ResourceNameSeed, Namespace: shootNamespace1}, mr)).To(Succeed())
			secret := &corev1.Secret{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: mr.Spec.SecretRefs[0].Name, Namespace: shootNamespace1}, secret)).To(Succeed())
			Expect(decompressedSeedData(secret)).To(ContainSubstring("1.2.3.4"))
			Expect(decompressedSeedData(secret)).To(ContainSubstring("acl-api-" + shootNamespace1))
			Expect(decompressedSeedData(secret)).To(ContainSubstring("acl-vpn-" + shootNamespace1))
		})

		It("should record the last seen istio namespace in the status of the extension object", func() {
			// arrange
			extSpec := extensionspec.ExtensionSpec{
				Rule: &envoyfilters.ACLRule{
					Cidrs:  []string{"1.2.3.4/24"},
					Action: "ALLOW",
					Type:   "remote_ip",
				},
			}
			extSpecJSON, err := json.Marshal(extSpec)
			Expect(err).NotTo(HaveOccurred())
			ext := createNewExtension(shootNamespace1, extSpecJSON)
			Expect(ext).To(Not(BeNil()))

			// act
			Expect(a.Reconcile(ctx, logger, ext)).To(Succeed())

			// assert
			ext = &extensionsv1alpha1.Extension{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: shootNamespace1, Name: "acl"}, ext)).To(Succeed())

			extState := &ExtensionState{}
			Expect(ext.Status.State).ToNot(BeNil())
			Expect(ext.Status.State.Raw).ToNot(BeNil())
			Expect(json.Unmarshal(ext.Status.State.Raw, &extState)).To(Succeed())

			Expect(extState.IstioNamespace).ToNot(BeNil())
			Expect(*extState.IstioNamespace).To(Equal(istioNamespace1))
		})

		Context("shoot has ingress Gateways", func() {
			BeforeEach(func() {
				gateway := createNewGatewayWithHosts("logging", shootNamespace1, istioNamespace1Selector, []string{
					"otc-" + shootNamespace1 + ".ingress.test",
					"v-" + shootNamespace1 + ".ingress.test",
				})

				DeferCleanup(func() {
					Expect(k8sClient.Delete(ctx, gateway)).To(Or(Succeed(), BeNotFoundError()))
				})
			})

			It("should create managed resource including acl-ingress-shoot EnvoyFilter object", func() {
				extSpec := extensionspec.ExtensionSpec{
					Rule: &envoyfilters.ACLRule{
						Cidrs:  []string{"1.2.3.4/24"},
						Action: "ALLOW",
						Type:   "remote_ip",
					},
				}
				extSpecJSON, err := json.Marshal(extSpec)
				Expect(err).NotTo(HaveOccurred())
				ext := createNewExtension(shootNamespace1, extSpecJSON)
				Expect(ext).To(Not(BeNil()))

				Expect(a.Reconcile(ctx, logger, ext)).To(Succeed())

				mr := &v1alpha1.ManagedResource{}
				Expect(k8sClient.Get(ctx, types.NamespacedName{Name: ResourceNameSeed, Namespace: shootNamespace1}, mr)).To(Succeed())
				secret := &corev1.Secret{}
				Expect(k8sClient.Get(ctx, types.NamespacedName{Name: mr.Spec.SecretRefs[0].Name, Namespace: shootNamespace1}, secret)).To(Succeed())
				Expect(decompressedSeedData(secret)).To(ContainSubstring("acl-ingress-" + shootNamespace1 + "-0"))
			})
		})

		Context("shoot has no ingress Gateways", func() {
			It("should create managed resource not including acl-ingress-shoot EnvoyFilter object", func() {
				extSpec := extensionspec.ExtensionSpec{
					Rule: &envoyfilters.ACLRule{
						Cidrs:  []string{"1.2.3.4/24"},
						Action: "ALLOW",
						Type:   "remote_ip",
					},
				}
				extSpecJSON, err := json.Marshal(extSpec)
				Expect(err).NotTo(HaveOccurred())
				ext := createNewExtension(shootNamespace1, extSpecJSON)
				Expect(ext).To(Not(BeNil()))

				Expect(a.Reconcile(ctx, logger, ext)).To(Succeed())

				mr := &v1alpha1.ManagedResource{}
				Expect(k8sClient.Get(ctx, types.NamespacedName{Name: ResourceNameSeed, Namespace: shootNamespace1}, mr)).To(Succeed())
				secret := &corev1.Secret{}
				Expect(k8sClient.Get(ctx, types.NamespacedName{Name: mr.Spec.SecretRefs[0].Name, Namespace: shootNamespace1}, secret)).To(Succeed())
				Expect(decompressedSeedData(secret)).NotTo(ContainSubstring("acl-ingress-" + shootNamespace1))
			})
		})
	})

	Describe("reconciliation of an extension object with other ACL extensions being present", func() {
		BeforeEach(func() {
			shootNamespace2 = createNewShootNamespace()
			createNewEnvoyFilter(shootNamespace2, istioNamespace1)
			createNewGateway("kube-apiserver", shootNamespace2, istioNamespace1Selector)
			createNewCluster(shootNamespace2)
			createNewInfrastructure(shootNamespace2)
		})

		AfterEach(func() {
			deleteNamespace(shootNamespace2)
		})

		It("should not fail when the Gateway resource can't be found for an extension other than the one being reconciled (e.g. for hibernated clusters)", func() {
			// arrange
			extSpec1 := extensionspec.ExtensionSpec{
				Rule: &envoyfilters.ACLRule{
					Cidrs:  []string{"1.2.3.4/24"},
					Action: "ALLOW",
					Type:   "remote_ip",
				},
			}
			extSpecJSON1, err := json.Marshal(extSpec1)
			Expect(err).NotTo(HaveOccurred())
			ext1 := createNewExtension(shootNamespace1, extSpecJSON1)
			Expect(ext1).To(Not(BeNil()))

			// contents of the seconds extension don't matter, it just needs to exist
			ext2 := createNewExtension(shootNamespace2, []byte("{}"))
			Expect(ext2).To(Not(BeNil()))

			// simulate a hibernated cluster by deleting the Gateway object
			gw2 := &istionetworkingv1beta1.Gateway{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "kube-apiserver",
					Namespace: shootNamespace2,
				},
			}
			Expect(k8sClient.Delete(ctx, gw2)).To(Succeed())

			// act (reconcile the existing extension)
			Expect(a.Reconcile(ctx, logger, ext1)).To(Succeed())

			// assert
			mr := &v1alpha1.ManagedResource{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: ResourceNameSeed, Namespace: shootNamespace1}, mr)).To(Succeed())
			secret := &corev1.Secret{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: mr.Spec.SecretRefs[0].Name, Namespace: shootNamespace1}, secret)).To(Succeed())
			Expect(decompressedSeedData(secret)).To(ContainSubstring("1.2.3.4"))
			Expect(decompressedSeedData(secret)).To(ContainSubstring(istioNamespace1))
			Expect(decompressedSeedData(secret)).To(ContainSubstring("acl-vpn-" + shootNamespace1))

		})
	})

	Describe("reconciliation of an extension object running on a managedSeed", func() {
		AfterEach(func() {
			deleteShootInfo()
		})

		It("should not get the egressIPs if the LoadBalancer IPMode is not set to Proxy", func() {
			updateServiceStatus(
				istioIngressGatewayServiceName,
				istioNamespace1,
				corev1.ServiceStatus{},
			)
			Expect(a.needsSeedEgressCIDRs(ctx, istioNamespace1)).To(BeFalse())

			updateServiceStatus(
				istioIngressGatewayServiceName,
				istioNamespace1,
				corev1.ServiceStatus{
					LoadBalancer: corev1.LoadBalancerStatus{
						Ingress: []corev1.LoadBalancerIngress{{
							IP:     "1.1.1.1",
							IPMode: ptr.To(corev1.LoadBalancerIPModeVIP),
						}},
					},
				},
			)
			Expect(a.needsSeedEgressCIDRs(ctx, istioNamespace1)).To(BeFalse())
		})

		It("should get the egressIPs if the LoadBalancer is hostname-based", func() {
			updateServiceStatus(
				istioIngressGatewayServiceName,
				istioNamespace1,
				corev1.ServiceStatus{
					LoadBalancer: corev1.LoadBalancerStatus{
						Ingress: []corev1.LoadBalancerIngress{{
							Hostname: "abc.elb.eu-central-1.amazonaws.com",
						}},
					},
				},
			)
			Expect(a.needsSeedEgressCIDRs(ctx, istioNamespace1)).To(BeTrue())
		})

		It("should get the egressIPs if the LoadBalancer IPMode is set to Proxy", func() {
			Expect(a.needsSeedEgressCIDRs(ctx, istioNamespace1)).To(BeTrue())
		})

		It("should return an empty slice of egressIPs if no shoot-info ConfigMap exists", func() {
			cidrs, err := a.getSeedEgressIPOnManagedSeeds(ctx)
			Expect(err).ToNot(HaveOccurred())
			Expect(cidrs).To(BeEmpty())
		})

		It("should fail to return egressIPs if the shoot-info ConfigMap contains invalid CIDRs", func() {
			createShootInfo([]string{"1.1.1.1", "1.1.1.2/32"})

			_, err := a.getSeedEgressIPOnManagedSeeds(ctx)
			Expect(err).To(HaveOccurred())
		})

		It("should return the egressIP CIDRs of the shoot-info ConfigMap", func() {
			c := []string{"1.1.1.1/32", "1.1.1.2/32"}
			createShootInfo(c)

			cidrs, err := a.getSeedEgressIPOnManagedSeeds(ctx)
			Expect(err).ToNot(HaveOccurred())
			Expect(cidrs).To(BeEquivalentTo(c))
		})

		It("should create ACLs including egressIPs of managedSeed", func() {
			createShootInfo([]string{"1.1.1.1/32", "1.1.1.2/32"})

			extSpec := extensionspec.ExtensionSpec{
				Rule: &envoyfilters.ACLRule{
					Cidrs:  []string{"1.2.3.4/24"},
					Action: "ALLOW",
					Type:   "remote_ip",
				},
			}
			extSpecJSON, err := json.Marshal(extSpec)
			Expect(err).NotTo(HaveOccurred())
			ext := createNewExtension(shootNamespace1, extSpecJSON)
			Expect(ext).To(Not(BeNil()))

			Expect(a.Reconcile(ctx, logger, ext)).To(Succeed())

			mr := &v1alpha1.ManagedResource{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: ResourceNameSeed, Namespace: shootNamespace1}, mr)).To(Succeed())
			secret := &corev1.Secret{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: mr.Spec.SecretRefs[0].Name, Namespace: shootNamespace1}, secret)).To(Succeed())
			Expect(decompressedSeedData(secret)).To(ContainSubstring("1.2.3.4"))
			Expect(decompressedSeedData(secret)).To(ContainSubstring("1.1.1.1"))
			Expect(decompressedSeedData(secret)).To(ContainSubstring("1.1.1.2"))
		})
	})

	Describe("a shoot switching the istio namespace (e.g. when being migrated to HA)", func() {
		It("should modify the EnvoyFilter objects accordingly", func() {
			By("1) creating the EnvoyFilter object correctly in the ORIGINAL namespace")
			// arrange
			extSpec := extensionspec.ExtensionSpec{
				Rule: &envoyfilters.ACLRule{
					Cidrs:  []string{"1.2.3.4/24"},
					Action: "ALLOW",
					Type:   "remote_ip",
				},
			}
			extSpecJSON, err := json.Marshal(extSpec)
			Expect(err).NotTo(HaveOccurred())
			ext := createNewExtension(shootNamespace1, extSpecJSON)
			Expect(ext).To(Not(BeNil()))

			// act
			Expect(a.Reconcile(ctx, logger, ext)).To(Succeed())

			// assert
			mr := &v1alpha1.ManagedResource{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: ResourceNameSeed, Namespace: shootNamespace1}, mr)).To(Succeed())
			secret := &corev1.Secret{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: mr.Spec.SecretRefs[0].Name, Namespace: shootNamespace1}, secret)).To(Succeed())
			Expect(decompressedSeedData(secret)).To(ContainSubstring("1.2.3.4"))
			Expect(decompressedSeedData(secret)).To(ContainSubstring(istioNamespace1))
			Expect(decompressedSeedData(secret)).To(ContainSubstring("acl-vpn-" + shootNamespace1))

			By("2) allowing for the shoot to switch to a different Istio namespace")
			istioNamespace2 = createNewIstioNamespace()
			istioNamespace2Selector = map[string]string{
				"app":   "istio-ingressgateway",
				"istio": istioNamespace2,
			}

			// switching the istio namespace by recreating the gateway in the
			// shoot namespace with a new selector and creating a new
			// EnvoyFilter for the shoot and Istio Deployment in the second
			// istio namespace
			gw := &istionetworkingv1beta1.Gateway{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "kube-apiserver",
					Namespace: shootNamespace1,
				},
			}
			Expect(k8sClient.Delete(ctx, gw)).To(Succeed())
			createNewGateway("kube-apiserver", shootNamespace1, istioNamespace2Selector)
			createNewIstioDeployment(istioNamespace2, istioNamespace2Selector)
			createNewEnvoyFilter(shootNamespace1, istioNamespace2)

			By("3) creating the EnvoyFilter object correctly in the NEW namespace")
			// arrange
			ext = &extensionsv1alpha1.Extension{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: shootNamespace1, Name: "acl"}, ext)).To(Succeed())

			// act
			Expect(a.Reconcile(ctx, logger, ext)).To(Succeed())

			// assert
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: ResourceNameSeed, Namespace: shootNamespace1}, mr)).To(Succeed())
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: mr.Spec.SecretRefs[0].Name, Namespace: shootNamespace1}, secret)).To(Succeed())
			Expect(decompressedSeedData(secret)).To(ContainSubstring(istioNamespace2))
			Expect(decompressedSeedData(secret)).To(ContainSubstring("acl-vpn-" + shootNamespace1))

			By("4) should have removed the EnvoyFilter object in the ORIGINAL namespace")
			Expect(decompressedSeedData(secret)).NotTo(ContainSubstring(istioNamespace1))
		})
	})

	Describe("deletion of a hibernated cluster (no Gateway resource exists)", func() {
		It("should properly clean up according ManagedResource", func() {
			// arrange
			extSpec := extensionspec.ExtensionSpec{
				Rule: &envoyfilters.ACLRule{
					Cidrs:  []string{"1.2.3.4/24"},
					Action: "ALLOW",
					Type:   "remote_ip",
				},
			}
			extSpecJSON, err := json.Marshal(extSpec)
			Expect(err).NotTo(HaveOccurred())
			ext := createNewExtension(shootNamespace1, extSpecJSON)
			Expect(ext).To(Not(BeNil()))

			Expect(a.Reconcile(ctx, logger, ext)).To(Succeed())

			mr := &v1alpha1.ManagedResource{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: ResourceNameSeed, Namespace: shootNamespace1}, mr)).To(Succeed())

			// simulate a hibernated cluster by deleting the Gateway object
			gw := &istionetworkingv1beta1.Gateway{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "kube-apiserver",
					Namespace: shootNamespace1,
				},
			}

			Expect(k8sClient.Delete(ctx, gw)).To(Succeed())

			// act
			Expect(a.Delete(ctx, logger, ext)).To(Succeed())

			// assert
			mr = &v1alpha1.ManagedResource{}
			err = k8sClient.Get(ctx, types.NamespacedName{Name: ResourceNameSeed, Namespace: shootNamespace1}, mr)
			Expect(err).To(HaveOccurred())
			Expect(apierrors.IsNotFound(err)).To(BeTrue())

		})
	})
})

var _ = Describe("actuator unit test", func() {
	var (
		namespace       string
		istioNamespace  string
		maxallowedCIDRs int
	)

	BeforeEach(func() {
		var istioNamespaceSelector map[string]string

		namespace = createNewShootNamespace()
		istioNamespace = createNewIstioNamespace()
		istioNamespaceSelector = map[string]string{
			"app":   "istio-ingressgateway",
			"istio": istioNamespace,
		}
		maxallowedCIDRs = 5

		createNewGateway("kube-apiserver", namespace, istioNamespaceSelector)
		createNewIstioDeployment(istioNamespace, istioNamespaceSelector)
		createNewCluster(namespace)
		createNewInfrastructure(namespace)
	})

	AfterEach(func() {
		deleteNamespace(namespace)
	})

	Describe("ValidateGardenExtensionSpec", func() {
		var spec *extensionspec.GardenExtensionSpec

		BeforeEach(func() {
			spec = &extensionspec.GardenExtensionSpec{
				Rule: &envoyfilters.ACLRule{Action: "ALLOW", Type: "remote_ip", Cidrs: []string{"192.0.2.0/24"}},
			}
		})

		It("accepts the common rule with valid Gateway rules", func() {
			spec.GatewayRules = []extensionspec.GatewayRule{
				{Name: "gardener-dashboard", Rule: &envoyfilters.ACLRule{Action: "ALLOW", Type: "remote_ip", Cidrs: []string{"198.51.100.0/24"}}},
				{Name: "perses-garden", Rule: &envoyfilters.ACLRule{Action: "DENY", Type: "remote_ip", Cidrs: []string{"198.51.100.0/24"}}},
			}
			Expect(ValidateGardenExtensionSpec(spec, maxallowedCIDRs)).To(Succeed())
		})

		It("requires the common rule", func() {
			spec.Rule = nil
			Expect(ValidateGardenExtensionSpec(spec, maxallowedCIDRs)).To(MatchError(ErrSpecRule))
		})

		It("rejects invalid, empty and duplicate Gateway names", func() {
			rule := &envoyfilters.ACLRule{Action: "ALLOW", Type: "remote_ip", Cidrs: []string{"198.51.100.0/24"}}
			spec.GatewayRules = []extensionspec.GatewayRule{{Name: "invalid/name", Rule: rule}}
			Expect(ValidateGardenExtensionSpec(spec, maxallowedCIDRs)).To(MatchError(ErrSpecGatewayName))

			spec.GatewayRules = []extensionspec.GatewayRule{{Rule: rule}}
			Expect(ValidateGardenExtensionSpec(spec, maxallowedCIDRs)).To(MatchError(ErrSpecGatewayName))

			spec.GatewayRules = []extensionspec.GatewayRule{{Name: "gardener-dashboard", Rule: rule}, {Name: "gardener-dashboard", Rule: rule}}
			Expect(ValidateGardenExtensionSpec(spec, maxallowedCIDRs)).To(MatchError(ErrSpecGatewayDuplicate))
		})

		It("rejects missing and invalid Gateway rules", func() {
			spec.GatewayRules = []extensionspec.GatewayRule{{Name: "gardener-dashboard"}}
			Expect(ValidateGardenExtensionSpec(spec, maxallowedCIDRs)).To(MatchError(ErrSpecRule))

			spec.GatewayRules = []extensionspec.GatewayRule{{Name: "gardener-dashboard", Rule: &envoyfilters.ACLRule{Action: "INVALID"}}}
			Expect(ValidateGardenExtensionSpec(spec, maxallowedCIDRs)).To(MatchError(ContainSubstring(ErrSpecAction.Error())))
		})
	})

	Describe("ValidateExtensionSpec", func() {
		When("there is an extension resource with one valid rule", func() {
			It("Should not return an error", func() {
				extSpec := &extensionspec.ExtensionSpec{}
				addRuleToSpec(extSpec, "DENY", "source_ip", []string{"0.0.0.0/0"})

				Expect(ValidateExtensionSpec(extSpec, maxallowedCIDRs, nil)).To(Succeed())
			})
		})

		When("there is an extension resource without rules", func() {
			It("Should return an error", func() {
				extSpec := &extensionspec.ExtensionSpec{}
				Expect(ValidateExtensionSpec(extSpec, maxallowedCIDRs, nil)).To(Equal(ErrSpecRule))
			})
		})

		When("there is an extension resource with a rule with invalid rule type", func() {
			It("Should return the correct error", func() {
				extSpec := &extensionspec.ExtensionSpec{}
				addRuleToSpec(extSpec, "DENY", "nonexistent", []string{"0.0.0.0/0"})

				Expect(ValidateExtensionSpec(extSpec, maxallowedCIDRs, nil)).To(Equal(ErrSpecType))
			})
		})

		When("there is an extension resource with a rule with invalid rule action", func() {
			It("Should return the correct error", func() {
				extSpec := &extensionspec.ExtensionSpec{}
				addRuleToSpec(extSpec, "NONEXISTENT", "remote_ip", []string{"0.0.0.0/0"})

				Expect(ValidateExtensionSpec(extSpec, maxallowedCIDRs, nil)).To(Equal(ErrSpecAction))
			})
		})

		When("there is an extension resource with CIDR", func() {
			It("Should return the correct error", func() {
				extSpec := &extensionspec.ExtensionSpec{}
				addRuleToSpec(extSpec, "DENY", "remote_ip", []string{"n0n3x1st3/nt"})

				// we're not testing for a specific error, as they come from the
				// net package here - no need for us to test these
				Expect(ValidateExtensionSpec(extSpec, maxallowedCIDRs, nil)).ToNot(Succeed())
			})
		})

		When("there is an extension resource with a rule without CIDR", func() {
			It("Should return the correct error", func() {
				extSpec := &extensionspec.ExtensionSpec{}

				extSpec.Rule = &envoyfilters.ACLRule{
					Action: "DENY",
					Type:   "remote_ip",
				}

				// we're not testing for a specific error, as they come from the
				// net package here - no need for us to test these
				Expect(ValidateExtensionSpec(extSpec, maxallowedCIDRs, nil)).To(Equal(ErrSpecCIDROrRef))
			})
		})

		When("there is an extension resource with a rule with invalid CIDR", func() {
			It("Should return the correct error", func() {
				extSpec := &extensionspec.ExtensionSpec{}
				addRuleToSpec(extSpec, "DENY", "remote_ip", []string{"n0n3x1st3/nt"})

				// we're not testing for a specific error, as they come from the
				// net package here - no need for us to test these
				Expect(ValidateExtensionSpec(extSpec, maxallowedCIDRs, nil)).ToNot(Succeed())
			})
		})
		When("there is an extension resource with a rule with too many CIDRs", func() {
			It("Should return the correct error", func() {
				extSpec := &extensionspec.ExtensionSpec{}
				var cidrs []string
				for i := 0; i < maxallowedCIDRs+1; i++ {
					cidrs = append(cidrs, fmt.Sprintf("10.%d.0.0/16", i))
				}
				addRuleToSpec(extSpec, "DENY", "remote_ip", cidrs)

				// we're not testing for a specific error, as they come from the
				// net package here - no need for us to test these
				Expect(ValidateExtensionSpec(extSpec, maxallowedCIDRs, nil)).To(Equal(ErrSpecTooManyCIDRs))
			})
		})
	})
})

var _ = Describe("actuator test with a configured default rule", func() {
	var (
		a                       *actuator
		shootNamespace1         string
		istioNamespace1         string
		istioNamespace1Selector map[string]string
	)

	BeforeEach(func() {
		shootNamespace1 = createNewShootNamespace()
		istioNamespace1 = createNewIstioNamespace()
		istioNamespace1Selector = map[string]string{
			"app":   "istio-ingressgateway",
			"istio": istioNamespace1,
		}

		createNewEnvoyFilter(shootNamespace1, istioNamespace1)
		createNewGateway("kube-apiserver", shootNamespace1, istioNamespace1Selector)
		createNewIstioDeployment(istioNamespace1, istioNamespace1Selector)
		createNewCluster(shootNamespace1)
		createNewInfrastructure(shootNamespace1)

		a = getNewActuator()
		a.extensionConfig.DefaultRule = &envoyfilters.ACLRule{
			Cidrs:  []string{"5.6.7.8/32"},
			Action: "ALLOW",
			Type:   "remote_ip",
		}
	})

	AfterEach(func() {
		deleteNamespace(shootNamespace1)
		deleteNamespace(istioNamespace1)
	})

	Describe("reconciliation of an ACL extension object without a providerConfig", func() {
		It("should apply the default rule (auto-enabled extension case)", func() {
			ext := createNewExtension(shootNamespace1, nil)
			Expect(ext).To(Not(BeNil()))

			Expect(a.Reconcile(ctx, logger, ext)).To(Succeed())

			mr := &v1alpha1.ManagedResource{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: ResourceNameSeed, Namespace: shootNamespace1}, mr)).To(Succeed())
			secret := &corev1.Secret{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: mr.Spec.SecretRefs[0].Name, Namespace: shootNamespace1}, secret)).To(Succeed())
			Expect(decompressedSeedData(secret)).To(ContainSubstring("5.6.7.8"))
			Expect(decompressedSeedData(secret)).To(ContainSubstring("acl-api-" + shootNamespace1))
		})
	})

	Describe("reconciliation of an ACL extension object with a providerConfig", func() {
		It("should use the rule from the providerConfig, not the default rule", func() {
			extSpec := extensionspec.ExtensionSpec{
				Rule: &envoyfilters.ACLRule{
					Cidrs:  []string{"1.2.3.4/24"},
					Action: "ALLOW",
					Type:   "remote_ip",
				},
			}
			extSpecJSON, err := json.Marshal(extSpec)
			Expect(err).NotTo(HaveOccurred())
			ext := createNewExtension(shootNamespace1, extSpecJSON)
			Expect(ext).To(Not(BeNil()))

			Expect(a.Reconcile(ctx, logger, ext)).To(Succeed())

			mr := &v1alpha1.ManagedResource{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: ResourceNameSeed, Namespace: shootNamespace1}, mr)).To(Succeed())
			secret := &corev1.Secret{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: mr.Spec.SecretRefs[0].Name, Namespace: shootNamespace1}, secret)).To(Succeed())
			Expect(decompressedSeedData(secret)).To(ContainSubstring("1.2.3.4"))
			Expect(decompressedSeedData(secret)).NotTo(ContainSubstring("5.6.7.8"))
		})
	})
})

var _ = Describe("applyDefaultRule", func() {
	var defaultRule *envoyfilters.ACLRule

	BeforeEach(func() {
		defaultRule = &envoyfilters.ACLRule{
			Cidrs:  []string{"10.0.0.0/8"},
			Action: "ALLOW",
			Type:   "remote_ip",
		}
	})

	It("should apply the default rule when the spec has no rule", func() {
		extSpec := &extensionspec.ExtensionSpec{}
		applyDefaultRule(extSpec, defaultRule)
		Expect(extSpec.Rule).To(Equal(defaultRule))
	})

	It("should not override an existing rule", func() {
		extSpec := &extensionspec.ExtensionSpec{}
		addRuleToSpec(extSpec, "ALLOW", "remote_ip", []string{"1.2.3.4/32"})
		ownRule := extSpec.Rule
		applyDefaultRule(extSpec, defaultRule)
		Expect(extSpec.Rule).To(BeIdenticalTo(ownRule))
	})

	It("should leave the spec untouched when no default rule is configured", func() {
		extSpec := &extensionspec.ExtensionSpec{}
		applyDefaultRule(extSpec, nil)
		Expect(extSpec.Rule).To(BeNil())
	})
})

var _ = Describe("resolveCIDRRefs", func() {
	var (
		a              *actuator
		shootNamespace string
	)

	BeforeEach(func() {
		shootNamespace = createNewShootNamespace()
		a = getNewActuator()
	})

	AfterEach(func() {
		deleteNamespace(shootNamespace)
	})

	It("should resolve a cidrRef by looking up shoot resources and using ref- prefix", func() {
		// Gardener copies the actual ConfigMap "cidr-configmap" into the shoot
		// control-plane namespace as "ref-cidr-configmap".
		cm := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Namespace: shootNamespace, Name: "ref-cidr-configmap"},
			Data:       map[string]string{"cidrs": "- 172.16.0.0/12\n"},
		}
		Expect(k8sClient.Create(ctx, cm)).To(Succeed())

		shootResources := []gardencorev1beta1.NamedResourceReference{
			{
				Name: "my-cidrs",
				ResourceRef: autoscalingv1.CrossVersionObjectReference{
					APIVersion: "v1",
					Kind:       "ConfigMap",
					Name:       "cidr-configmap",
				},
			},
		}
		rule := &envoyfilters.ACLRule{
			Action:   "ALLOW",
			Type:     "remote_ip",
			CIDRRefs: []envoyfilters.CIDRRef{{Name: "my-cidrs"}},
		}
		Expect(resolveCIDRRefs(ctx, rule, shootCIDRRefSource{client: a.client, namespace: shootNamespace, resources: shootResources})).To(Succeed())
		Expect(rule.Cidrs).To(ContainElement("172.16.0.0/12"))
	})

	It("should return error when cidrRef name is not found in shoot resources", func() {
		rule := &envoyfilters.ACLRule{
			Action:   "ALLOW",
			Type:     "remote_ip",
			CIDRRefs: []envoyfilters.CIDRRef{{Name: "unknown"}},
		}
		Expect(resolveCIDRRefs(ctx, rule, shootCIDRRefSource{client: a.client, namespace: shootNamespace})).NotTo(Succeed())
	})
})

var _ = Describe("findIngressGatewayGroups", func() {
	var (
		a              *actuator
		shootNamespace string
		istioNs        string
		sel            map[string]string
	)

	BeforeEach(func() {
		shootNamespace = createNewShootNamespace()
		istioNs = createNewIstioNamespace()
		sel = map[string]string{"app": "istio-ingressgateway", "istio": istioNs}
		a = getNewActuator()
	})

	AfterEach(func() {
		deleteNamespace(shootNamespace)
		deleteNamespace(istioNs)
	})

	It("returns nil when seedIngressDomain is empty", func() {
		groups, err := a.findIngressGatewayGroups(ctx, logger, shootNamespace, "")
		Expect(err).NotTo(HaveOccurred())
		Expect(groups).To(BeNil())
	})

	It("returns empty when no Gateways exist in the namespace", func() {
		createNewIstioDeployment(istioNs, sel)
		groups, err := a.findIngressGatewayGroups(ctx, logger, shootNamespace, "ingress.test")
		Expect(err).NotTo(HaveOccurred())
		Expect(groups).To(BeEmpty())
	})

	It("returns empty when Gateway hosts don't match the seed ingress domain", func() {
		createNewIstioDeployment(istioNs, sel)
		createNewGatewayWithHosts("obs", shootNamespace, sel, []string{"host.other.domain"})
		groups, err := a.findIngressGatewayGroups(ctx, logger, shootNamespace, "ingress.test")
		Expect(err).NotTo(HaveOccurred())
		Expect(groups).To(BeEmpty())
	})

	It("skips a Gateway with an empty selector", func() {
		createNewIstioDeployment(istioNs, sel)
		createNewGatewayWithHosts("obs", shootNamespace, map[string]string{}, []string{"host.ingress.test"})
		groups, err := a.findIngressGatewayGroups(ctx, logger, shootNamespace, "ingress.test")
		Expect(err).NotTo(HaveOccurred())
		Expect(groups).To(BeEmpty())
	})

	It("returns one group with correct namespace and host for a single matching Gateway", func() {
		createNewIstioDeployment(istioNs, sel)
		createNewGatewayWithHosts("obs", shootNamespace, sel, []string{"host.ingress.test"})
		groups, err := a.findIngressGatewayGroups(ctx, logger, shootNamespace, "ingress.test")
		Expect(err).NotTo(HaveOccurred())
		Expect(groups).To(HaveLen(1))
		Expect(groups[0].Namespace).To(Equal(istioNs))
		Expect(groups[0].Hosts).To(ConsistOf("host.ingress.test"))
		Expect(groups[0].Labels).To(Equal(sel))
	})

	It("returns two groups for two Gateways with different selectors, ordered by selector key", func() {
		istioNs2 := createNewIstioNamespace()
		DeferCleanup(func() { deleteNamespace(istioNs2) })
		// sel uses istioNs (lexically larger), sel2 uses "aaa" so sel2's key sorts first
		sel2 := map[string]string{"app": "aaa-ingressgateway", "istio": "aaa"}
		createNewIstioDeployment(istioNs, sel)
		createNewIstioDeployment(istioNs2, sel2)
		createNewGatewayWithHosts("obs1", shootNamespace, sel, []string{"host1.ingress.test"})
		createNewGatewayWithHosts("obs2", shootNamespace, sel2, []string{"host2.ingress.test"})
		groups, err := a.findIngressGatewayGroups(ctx, logger, shootNamespace, "ingress.test")
		Expect(err).NotTo(HaveOccurred())
		Expect(groups).To(HaveLen(2))
		// sel2 key ("app=aaa-ingressgateway,istio=aaa") < sel key ("app=istio-ingressgateway,...")
		Expect(groups[0].Labels).To(Equal(sel2))
		Expect(groups[1].Labels).To(Equal(sel))
	})

	It("merges hosts from two Gateways with the same selector into one group, sorted", func() {
		createNewIstioDeployment(istioNs, sel)
		createNewGatewayWithHosts("obs1", shootNamespace, sel, []string{"host2.ingress.test"})
		createNewGatewayWithHosts("obs2", shootNamespace, sel, []string{"host1.ingress.test"})
		groups, err := a.findIngressGatewayGroups(ctx, logger, shootNamespace, "ingress.test")
		Expect(err).NotTo(HaveOccurred())
		Expect(groups).To(HaveLen(1))
		Expect(groups[0].Hosts).To(Equal([]string{"host1.ingress.test", "host2.ingress.test"}))
	})

	It("includes only the first matching host per server entry", func() {
		createNewIstioDeployment(istioNs, sel)
		// two hosts in one server entry — break after first match, so only first is included
		gw := createNewGatewayWithHosts("obs", shootNamespace, sel, []string{"first.ingress.test", "second.ingress.test"})
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, gw)).To(Or(Succeed(), BeNotFoundError())) })
		groups, err := a.findIngressGatewayGroups(ctx, logger, shootNamespace, "ingress.test")
		Expect(err).NotTo(HaveOccurred())
		Expect(groups).To(HaveLen(1))
		Expect(groups[0].Hosts).To(ConsistOf("first.ingress.test"))
	})

	It("returns error when selector matches zero Deployments", func() {
		createNewGatewayWithHosts("obs", shootNamespace, sel, []string{"host.ingress.test"})
		// no deployment created
		_, err := a.findIngressGatewayGroups(ctx, logger, shootNamespace, "ingress.test")
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("could not resolve istio namespace"))
	})

	It("returns error when selector matches multiple Deployments", func() {
		createNewIstioDeployment(istioNs, sel)
		createNewIstioDeployment(istioNs, sel) // second deployment with same labels
		createNewGatewayWithHosts("obs", shootNamespace, sel, []string{"host.ingress.test"})
		_, err := a.findIngressGatewayGroups(ctx, logger, shootNamespace, "ingress.test")
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("could not resolve istio namespace"))
	})
})

func getNewActuator() *actuator {
	return &actuator{
		client: k8sClient,
		config: cfg,
		extensionConfig: config.Config{
			ChartPath: "../../charts",
		},
	}
}

func addRuleToSpec(extSpec *extensionspec.ExtensionSpec, action, ruleType string, cidr []string) {
	extSpec.Rule = &envoyfilters.ACLRule{
		Cidrs:  cidr,
		Action: action,
		Type:   ruleType,
	}
}

// decompressedSeedData returns the brotli-decompressed manifests stored in the ManagedResource secret.
func decompressedSeedData(secret *corev1.Secret) string {
	GinkgoHelper()
	compressed, ok := secret.Data[v1alpha1.CompressedDataKey]
	Expect(ok).To(BeTrue(), "secret should contain key %q", v1alpha1.CompressedDataKey)
	data, err := io.ReadAll(brotli.NewReader(bytes.NewReader(compressed)))
	Expect(err).NotTo(HaveOccurred())
	return string(data)
}
