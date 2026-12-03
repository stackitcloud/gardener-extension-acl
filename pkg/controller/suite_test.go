package controller

import (
	"context"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	gardencorev1beta1 "github.com/gardener/gardener/pkg/apis/core/v1beta1"
	gardenercorev1beta1constants "github.com/gardener/gardener/pkg/apis/core/v1beta1/constants"
	extensionsv1alpha1 "github.com/gardener/gardener/pkg/apis/extensions/v1alpha1"
	operatorv1alpha1 "github.com/gardener/gardener/pkg/apis/operator/v1alpha1"
	resourcesv1alpha1 "github.com/gardener/gardener/pkg/apis/resources/v1alpha1"
	"github.com/go-logr/logr"
	"github.com/go-logr/logr/testr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"istio.io/api/networking/v1beta1"
	istionetworkingv1alpha3 "istio.io/client-go/pkg/apis/networking/v1alpha3"
	istionetworkingv1beta1 "istio.io/client-go/pkg/apis/networking/v1beta1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

var cfg *rest.Config
var k8sClient client.Client
var testEnv *envtest.Environment
var clientScheme *runtime.Scheme
var logger logr.Logger
var ctx = context.TODO()
var shootNamespaceCounter = 1
var istioNamespaceCounter = 1

func TestAPIs(t *testing.T) {
	RegisterFailHandler(Fail)

	logger = testr.New(t)

	RunSpecs(t, "Extension Test Suite")
}

var _ = BeforeSuite(func() {
	var err error

	By("bootstrapping test environment")
	testEnv = &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "upstream-crds")},
		ErrorIfCRDPathMissing: true,
		CRDs: []*apiextensionsv1.CustomResourceDefinition{{
			ObjectMeta: metav1.ObjectMeta{Name: "gardens.operator.gardener.cloud"},
			Spec: apiextensionsv1.CustomResourceDefinitionSpec{
				Group: operatorv1alpha1.SchemeGroupVersion.Group,
				Names: apiextensionsv1.CustomResourceDefinitionNames{
					Plural:   "gardens",
					Singular: "garden",
					Kind:     "Garden",
					ListKind: "GardenList",
				},
				Scope: apiextensionsv1.ClusterScoped,
				Versions: []apiextensionsv1.CustomResourceDefinitionVersion{{
					Name:    operatorv1alpha1.SchemeGroupVersion.Version,
					Served:  true,
					Storage: true,
					Schema: &apiextensionsv1.CustomResourceValidation{
						OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{
							Type: "object",
							Properties: map[string]apiextensionsv1.JSONSchemaProps{
								"spec": {
									Type:                   "object",
									XPreserveUnknownFields: ptr.To(true),
								},
							},
						},
					},
				}},
			},
		}},
	}

	clientScheme = runtime.NewScheme()
	Expect(clientgoscheme.AddToScheme(clientScheme)).To(Succeed())
	Expect(extensionsv1alpha1.AddToScheme(clientScheme)).To(Succeed())
	Expect(operatorv1alpha1.AddToScheme(clientScheme)).To(Succeed())
	Expect(resourcesv1alpha1.AddToScheme(clientScheme)).To(Succeed())
	Expect(apiextensions.AddToScheme(clientScheme)).To(Succeed())
	Expect(istionetworkingv1beta1.AddToScheme(clientScheme)).To(Succeed())
	Expect(istionetworkingv1alpha3.AddToScheme(clientScheme)).To(Succeed())

	cfg, err = testEnv.Start()
	Expect(err).ToNot(HaveOccurred())
	Expect(cfg).NotTo(BeNil())

	//+kubebuilder:scaffold:scheme

	k8sClient, err = client.New(cfg, client.Options{Scheme: clientScheme})
	Expect(err).ToNot(HaveOccurred())
	Expect(k8sClient).NotTo(BeNil())
	createGardenNamespace()
})

var _ = AfterSuite(func() {
	By("tearing down the test environment")
	err := testEnv.Stop()
	Expect(err).ToNot(HaveOccurred())
})

func createGardenNamespace() {
	namespace := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: "garden",
		},
	}
	Expect(k8sClient.Create(ctx, namespace)).ShouldNot(HaveOccurred())
}

func createNewShootNamespace() string {
	generatedName := "shoot--project--test" + strconv.Itoa(shootNamespaceCounter)
	namespace := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: generatedName,
		},
	}
	shootNamespaceCounter++
	Expect(k8sClient.Create(ctx, namespace)).ShouldNot(HaveOccurred())
	return generatedName
}

func createNewIstioNamespace() string { //nolint:gocritic // no named results needed
	generatedName := "istio-ingress-namespace" + strconv.Itoa(istioNamespaceCounter)
	namespace := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: generatedName,
			Labels: map[string]string{
				"istioNamespace": generatedName,
			},
		},
	}
	istioNamespaceCounter++
	Expect(k8sClient.Create(ctx, namespace)).ShouldNot(HaveOccurred())
	return generatedName
}

func createNewIstioDeployment(namespace string, labels map[string]string) {
	deployment := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: "istio-ingressgateway-",
			Namespace:    namespace,
			Labels:       labels,
		},
		Spec: appsv1.DeploymentSpec{
			Selector: &metav1.LabelSelector{
				MatchLabels: labels,
			},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: labels,
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Name:  "fake",
							Image: "pause",
						},
					},
				},
			},
		},
	}
	Expect(k8sClient.Create(ctx, deployment)).ShouldNot(HaveOccurred())
}

func createNewGatewayWithHosts(name, shootNamespace string, labels map[string]string, hosts []string) *istionetworkingv1beta1.Gateway {
	gw := &istionetworkingv1beta1.Gateway{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: shootNamespace,
		},
		Spec: v1beta1.Gateway{
			Selector: labels,
			Servers:  []*v1beta1.Server{{Hosts: hosts}},
		},
	}
	Expect(k8sClient.Create(ctx, gw)).ShouldNot(HaveOccurred())
	return gw
}

//nolint:unparam
func createNewGateway(name, shootNamespace string, labels map[string]string) *istionetworkingv1beta1.Gateway {
	gw := &istionetworkingv1beta1.Gateway{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: shootNamespace,
		},
		Spec: v1beta1.Gateway{
			Selector: labels,
		},
	}
	Expect(k8sClient.Create(ctx, gw)).ShouldNot(HaveOccurred())
	return gw
}

func createNewService(name, namespace string, labels map[string]string, serviceType corev1.ServiceType) {
	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Labels:    labels,
			Name:      name,
			Namespace: namespace,
		},
		Spec: corev1.ServiceSpec{
			Type: serviceType,
			Ports: []corev1.ServicePort{{
				Port: 80,
			}},
		},
	}
	logr.Logger{}.Info("creating service", "name", svc.Name, "namespace", svc.Namespace, "labels", svc.Labels)
	Expect(k8sClient.Create(ctx, svc)).ShouldNot(HaveOccurred())
}

func updateServiceStatus(name, namespace string, status corev1.ServiceStatus) {
	svc := &corev1.Service{}
	Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: namespace}, svc)).ShouldNot(HaveOccurred())
	svc.Status = status
	Expect(k8sClient.Status().Update(ctx, svc)).ShouldNot(HaveOccurred())
}

func createNewExtension(shootNamespace string, providerConfig []byte) *extensionsv1alpha1.Extension {
	ext := &extensionsv1alpha1.Extension{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "acl",
			Namespace: shootNamespace,
		},
		Spec: extensionsv1alpha1.ExtensionSpec{
			DefaultSpec: extensionsv1alpha1.DefaultSpec{
				Type: "acl",
				ProviderConfig: &runtime.RawExtension{
					Raw: providerConfig,
				},
			},
		},
	}
	Expect(k8sClient.Create(ctx, ext)).ShouldNot(HaveOccurred())
	return ext
}

func createNewEnvoyFilter(shootNamespace, istioNamespace string) {
	envoyfilter := &istionetworkingv1alpha3.EnvoyFilter{
		ObjectMeta: metav1.ObjectMeta{
			Name:      shootNamespace,
			Namespace: istioNamespace,
		},
	}
	Expect(k8sClient.Create(ctx, envoyfilter)).ShouldNot(HaveOccurred())
}

func createNewInfrastructure(shootNamespace string) {
	cluster := &extensionsv1alpha1.Infrastructure{
		ObjectMeta: metav1.ObjectMeta{
			Name:      shootNamespace,
			Namespace: shootNamespace,
		},
		Spec: extensionsv1alpha1.InfrastructureSpec{},
	}

	Expect(k8sClient.Create(ctx, cluster)).ShouldNot(HaveOccurred())
}

func createNewCluster(shootNamespace string) {
	cluster := &extensionsv1alpha1.Cluster{
		ObjectMeta: metav1.ObjectMeta{
			Name: shootNamespace,
		},
		Spec: extensionsv1alpha1.ClusterSpec{
			CloudProfile: runtime.RawExtension{Raw: []byte("{}")},
			Seed: &runtime.RawExtension{
				Object: &gardencorev1beta1.Seed{
					Spec: gardencorev1beta1.SeedSpec{
						Networks: gardencorev1beta1.SeedNetworks{
							Nodes: ptr.To("10.250.0.0/24"),
							Pods:  "10.10.0.0/24",
						},
						Ingress: &gardencorev1beta1.Ingress{
							Domain: "ingress.test",
						},
					},
				},
			},
			Shoot: runtime.RawExtension{
				Object: &gardencorev1beta1.Shoot{
					ObjectMeta: metav1.ObjectMeta{
						Name: shootNamespace,
					},
					Spec: gardencorev1beta1.ShootSpec{
						Networking: &gardencorev1beta1.Networking{
							Nodes: nil,
							Pods:  nil,
						},
					},
					Status: gardencorev1beta1.ShootStatus{
						TechnicalID: shootNamespace,
						// needed to wait until k8s server is up and running
						AdvertisedAddresses: []gardencorev1beta1.ShootAdvertisedAddress{{
							Name: "test",
							URL:  "https://test",
						}},
					},
				},
			},
		},
	}

	Expect(k8sClient.Create(ctx, cluster)).ShouldNot(HaveOccurred())
}

func createShootInfo(cidrs []string) {
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      gardenercorev1beta1constants.ConfigMapNameShootInfo,
			Namespace: "kube-system",
		},
		Data: map[string]string{
			"egressCIDRs": strings.Join(cidrs, ","),
		},
	}
	Expect(k8sClient.Create(ctx, cm)).ShouldNot(HaveOccurred())
}

func deleteShootInfo() {
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      gardenercorev1beta1constants.ConfigMapNameShootInfo,
			Namespace: "kube-system",
		},
	}
	Expect(func() error {
		err := k8sClient.Delete(ctx, cm)
		if err != nil && !apierrors.IsNotFound(err) {
			return err
		}
		return nil
	}()).ShouldNot(HaveOccurred())
}

func deleteNamespace(name string) {
	namespace := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: name,
		},
	}
	Expect(k8sClient.Delete(ctx, namespace)).ShouldNot(HaveOccurred())
}
