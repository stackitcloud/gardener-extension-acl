package controller

import (
	"encoding/json"
	"fmt"

	gardencorev1beta1 "github.com/gardener/gardener/pkg/apis/core/v1beta1"
	extensionsv1alpha1 "github.com/gardener/gardener/pkg/apis/extensions/v1alpha1"
	"github.com/gardener/gardener/pkg/apis/resources/v1alpha1"
	. "github.com/gardener/gardener/pkg/utils/test/matchers"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	istionetworkingv1beta1 "istio.io/client-go/pkg/apis/networking/v1beta1"
	appsv1 "k8s.io/api/apps/v1"
	autoscalingv1 "k8s.io/api/autoscaling/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"

	"github.com/stackitcloud/gardener-extension-acl/pkg/controller/config"
	"github.com/stackitcloud/gardener-extension-acl/pkg/envoyfilters"
	"github.com/stackitcloud/gardener-extension-acl/pkg/extensionspec"
)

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
			Expect(secret.Data["seed"]).To(ContainSubstring("1.2.3.4"))
			Expect(secret.Data["seed"]).To(ContainSubstring("acl-api-" + shootNamespace1))
			Expect(secret.Data["seed"]).To(ContainSubstring("acl-vpn-" + shootNamespace1))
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
				Expect(secret.Data["seed"]).To(ContainSubstring("acl-ingress-" + shootNamespace1 + "-0"))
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
				Expect(secret.Data["seed"]).NotTo(ContainSubstring("acl-ingress-" + shootNamespace1))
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
			Expect(secret.Data["seed"]).To(ContainSubstring("1.2.3.4"))
			Expect(secret.Data["seed"]).To(ContainSubstring(istioNamespace1))
			Expect(secret.Data["seed"]).To(ContainSubstring("acl-vpn-" + shootNamespace1))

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
			Expect(a.usesProxyTypeLBService(ctx, istioNamespace1)).To(BeFalse())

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
			Expect(a.usesProxyTypeLBService(ctx, istioNamespace1)).To(BeFalse())
		})

		It("should get the egressIPs if the LoadBalancer IPMode is set to Proxy", func() {
			Expect(a.usesProxyTypeLBService(ctx, istioNamespace1)).To(BeTrue())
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
			Expect(secret.Data["seed"]).To(ContainSubstring("1.2.3.4"))
			Expect(secret.Data["seed"]).To(ContainSubstring("1.1.1.1"))
			Expect(secret.Data["seed"]).To(ContainSubstring("1.1.1.2"))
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
			Expect(secret.Data["seed"]).To(ContainSubstring("1.2.3.4"))
			Expect(secret.Data["seed"]).To(ContainSubstring(istioNamespace1))
			Expect(secret.Data["seed"]).To(ContainSubstring("acl-vpn-" + shootNamespace1))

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
			Expect(secret.Data["seed"]).To(ContainSubstring(istioNamespace2))
			Expect(secret.Data["seed"]).To(ContainSubstring("acl-vpn-" + shootNamespace1))

			By("4) should have removed the EnvoyFilter object in the ORIGINAL namespace")
			Expect(secret.Data["seed"]).NotTo(ContainSubstring(istioNamespace1))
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
			Expect(secret.Data["seed"]).To(ContainSubstring("5.6.7.8"))
			Expect(secret.Data["seed"]).To(ContainSubstring("acl-api-" + shootNamespace1))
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
			Expect(secret.Data["seed"]).To(ContainSubstring("1.2.3.4"))
			Expect(secret.Data["seed"]).NotTo(ContainSubstring("5.6.7.8"))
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
		Expect(a.resolveCIDRRefs(ctx, rule, shootNamespace, shootResources)).To(Succeed())
		Expect(rule.Cidrs).To(ContainElement("172.16.0.0/12"))
	})

	It("should return error when cidrRef name is not found in shoot resources", func() {
		rule := &envoyfilters.ACLRule{
			Action:   "ALLOW",
			Type:     "remote_ip",
			CIDRRefs: []envoyfilters.CIDRRef{{Name: "unknown"}},
		}
		Expect(a.resolveCIDRRefs(ctx, rule, shootNamespace, nil)).NotTo(Succeed())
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

	It("resolves the seed istio namespace when a virtual garden gateway Deployment matches the same selector", func() {
		createNewIstioDeployment(istioNs, sel)
		createNewIstioDeployment(ensureVirtualGardenIstioNamespace(), sel)
		createNewGatewayWithHosts("obs", shootNamespace, sel, []string{"host.ingress.test"})
		groups, err := a.findIngressGatewayGroups(ctx, logger, shootNamespace, "ingress.test")
		Expect(err).NotTo(HaveOccurred())
		Expect(groups).To(HaveLen(1))
		Expect(groups[0].Namespace).To(Equal(istioNs))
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

var _ = Describe("findIstioNamespaceForExtension", func() {
	var (
		a              *actuator
		shootNamespace string
		istioNs        string
		sel            map[string]string
		ex             *extensionsv1alpha1.Extension
	)

	BeforeEach(func() {
		shootNamespace = createNewShootNamespace()
		istioNs = createNewIstioNamespace()
		sel = map[string]string{"app": "istio-ingressgateway", "istio": istioNs}
		a = getNewActuator()
		ex = &extensionsv1alpha1.Extension{ObjectMeta: metav1.ObjectMeta{Name: "acl", Namespace: shootNamespace}}
		createNewGateway(istioGatewayName, shootNamespace, sel)
	})

	AfterEach(func() {
		deleteNamespace(shootNamespace)
		deleteNamespace(istioNs)
	})

	It("returns the namespace of the single matching Deployment", func() {
		createNewIstioDeployment(istioNs, sel)
		namespace, labels, err := a.findIstioNamespaceForExtension(ctx, ex)
		Expect(err).NotTo(HaveOccurred())
		Expect(namespace).To(Equal(istioNs))
		Expect(labels).To(Equal(sel))
	})

	It("returns the seed istio namespace when a virtual garden gateway Deployment matches the same selector", func() {
		createNewIstioDeployment(istioNs, sel)
		createNewIstioDeployment(ensureVirtualGardenIstioNamespace(), sel)
		namespace, labels, err := a.findIstioNamespaceForExtension(ctx, ex)
		Expect(err).NotTo(HaveOccurred())
		Expect(namespace).To(Equal(istioNs))
		Expect(labels).To(Equal(sel))
	})

	It("fails when more than one seed gateway Deployment matches the selector", func() {
		istioNs2 := createNewIstioNamespace()
		DeferCleanup(func() { deleteNamespace(istioNs2) })
		createNewIstioDeployment(istioNs, sel)
		createNewIstioDeployment(istioNs2, sel)
		_, _, err := a.findIstioNamespaceForExtension(ctx, ex)
		Expect(err).To(MatchError(ContainSubstring("number of deployments found is 2")))
	})
})

var _ = Describe("filterSeedIstioIngressDeployments", func() {
	deploymentsIn := func(namespaces ...string) []appsv1.Deployment {
		out := make([]appsv1.Deployment, 0, len(namespaces))
		for _, ns := range namespaces {
			out = append(out, appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "istio-ingressgateway", Namespace: ns}})
		}
		return out
	}
	namespacesOf := func(deployments []appsv1.Deployment) []string {
		out := make([]string, 0, len(deployments))
		for i := range deployments {
			out = append(out, deployments[i].Namespace)
		}
		return out
	}

	DescribeTable("keeps only Deployments in seed istio ingress namespaces",
		func(namespaces, expected []string) {
			Expect(namespacesOf(filterSeedIstioIngressDeployments(deploymentsIn(namespaces...)))).To(Equal(expected))
		},
		Entry("default seed gateway next to the virtual garden gateway",
			[]string{"istio-ingress", "virtual-garden-istio-ingress"}, []string{"istio-ingress"}),
		Entry("zonal seed gateway next to the virtual garden gateway",
			[]string{"virtual-garden-istio-ingress", "istio-ingress--zone-a"}, []string{"istio-ingress--zone-a"}),
		Entry("exposure class handler gateway next to the virtual garden gateway",
			[]string{"istio-ingress-handler-internal", "virtual-garden-istio-ingress"}, []string{"istio-ingress-handler-internal"}),
		Entry("two seed gateways stay ambiguous",
			[]string{"istio-ingress", "istio-ingress--zone-a"}, []string{"istio-ingress", "istio-ingress--zone-a"}),
		Entry("no seed gateway at all",
			[]string{"virtual-garden-istio-ingress", "foo"}, []string{}),
	)
})
