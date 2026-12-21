package envoyfilters

import (
	"encoding/json"
	"io/fs"
	"os"

	gardencorev1beta1 "github.com/gardener/gardener/pkg/apis/core/v1beta1"
	"github.com/gardener/gardener/pkg/extensions"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"
)

var _ = Describe("EnvoyFilter Unit Tests", func() {
	var (
		alwaysAllowedCIDRs = []string{
			"10.250.0.0/16",
			"10.96.0.0/11",
		}
		cluster = &extensions.Cluster{
			Shoot: &gardencorev1beta1.Shoot{
				ObjectMeta: metav1.ObjectMeta{
					Name: "foo",
				},
				Status: gardencorev1beta1.ShootStatus{
					TechnicalID: "shoot--bar--foo",
				},
			},
			Seed: &gardencorev1beta1.Seed{
				Spec: gardencorev1beta1.SeedSpec{
					Ingress: &gardencorev1beta1.Ingress{
						Domain: "ingress.testseed.dev.ske.eu01.stackit.cloud",
					},
				},
			},
		}
	)

	Describe("BuildAPIEnvoyFilterSpecForHelmChart", func() {
		When("there is an extension resource with one rule", func() {
			DescribeTable("Should create a envoyFilter spec matching the expected one", func(action, testFile string) {
				rule := createRule(action, "source_ip", "0.0.0.0/0")
				hosts := []string{
					"api.test.garden.s.testseed.dev.ske.eu01.stackit.cloud",
					"api.test.garden.internal.testseed.dev.ske.eu01.stackit.cloud",
				}
				labels := map[string]string{
					"app":   "istio-ingressgateway",
					"istio": "ingressgateway",
				}
				result, err := BuildAPIEnvoyFilterSpecForHelmChart(rule, hosts, alwaysAllowedCIDRs, labels)

				Expect(err).ToNot(HaveOccurred())
				checkIfFilterEquals(result, testFile)
			},
				Entry("allow rule", "allow", "apiEnvoyFilterSpecWithOneAllowRule.yaml"),
				Entry("deny rule", "deny", "apiEnvoyFilterSpecWithOneDenyRule.yaml"),
			)
		})
	})

	Describe("BuildIngressEnvoyFilterSpecForHelmChart", func() {
		When("there is an extension resource with one rule", func() {
			It("Should create an envoyFilter spec matching the expected one", func() {
				rule := createRule("ALLOW", "remote_ip", "10.180.0.0/16")
				labels := map[string]string{
					"app":   "istio-ingressgateway",
					"istio": "ingressgateway",
				}
				ingressHosts := []string{
					"otc-bar--foo.ingress.testseed.dev.ske.eu01.stackit.cloud",
					"v-bar--foo.ingress.testseed.dev.ske.eu01.stackit.cloud",
					"gu-bar--foo.ingress.testseed.dev.ske.eu01.stackit.cloud",
					"p-bar--foo.ingress.testseed.dev.ske.eu01.stackit.cloud",
				}
				ingressEnvoyFilterSpec, err := BuildIngressEnvoyFilterSpecForHelmChart(rule, ingressHosts, alwaysAllowedCIDRs, labels)
				Expect(err).NotTo(HaveOccurred())

				checkIfFilterEquals(ingressEnvoyFilterSpec, "ingressEnvoyFilterSpecWithOneAllowRule.yaml")
			})
			It("Should create a DENY envoyFilter spec without alwaysAllowed CIDRs", func() {
				rule := createRule("DENY", "remote_ip", "10.180.0.0/16")
				labels := map[string]string{
					"app":   "istio-ingressgateway",
					"istio": "ingressgateway",
				}
				ingressHosts := []string{"otc-bar--foo.ingress.testseed.dev.ske.eu01.stackit.cloud"}
				result, err := BuildIngressEnvoyFilterSpecForHelmChart(rule, ingressHosts, alwaysAllowedCIDRs, labels)
				Expect(err).NotTo(HaveOccurred())

				checkIfFilterEquals(result, "ingressEnvoyFilterSpecWithOneDenyRule.yaml")
			})
			It("Should not create an envoyFilter spec when there are no ingress hosts", func() {
				rule := createRule("ALLOW", "remote_ip", "10.180.0.0/16")
				labels := map[string]string{
					"app":   "istio-ingressgateway",
					"istio": "ingressgateway",
				}
				ingressEnvoyFilterSpec, err := BuildIngressEnvoyFilterSpecForHelmChart(rule, nil, alwaysAllowedCIDRs, labels)
				Expect(err).NotTo(HaveOccurred())
				Expect(ingressEnvoyFilterSpec).To(BeNil())
			})
		})
	})

	Describe("BuildVPNEnvoyFilterSpecForHelmChart", func() {
		When("there is one shoot with a rule", func() {
			DescribeTable("Should create a envoyFilter spec matching the expected one", func(action, testFile string) {
				rule := createRule(action, "remote_ip", "10.180.0.0/16")
				labels := map[string]string{
					"app":   "istio-ingressgateway",
					"istio": "ingressgateway",
				}
				result, err := BuildVPNEnvoyFilterSpecForHelmChart(cluster, rule, alwaysAllowedCIDRs, labels)
				Expect(err).NotTo(HaveOccurred())

				checkIfFilterEquals(result, testFile)
			},
				Entry("allow rule", "allow", "vpnEnvoyFilterSpecWithOneAllowRule.yaml"),
				Entry("deny rule", "deny", "vpnEnvoyFilterSpecWithOneDenyRule.yaml"),
			)
		})
	})

	Describe("BuildHTTPProxyEnvoyFilterSpecForHelmChart", func() {
		When("there is one shoot with a rule", func() {
			DescribeTable("Should create a envoyFilter spec matching the expected one", func(action, testFile string) {
				rule := createRule(action, "remote_ip", "10.180.0.0/16")
				labels := map[string]string{
					"app":   "istio-ingressgateway",
					"istio": "ingressgateway",
				}
				result, err := BuildHTTPProxyEnvoyFilterSpecForHelmChart(cluster, rule, alwaysAllowedCIDRs, labels)
				Expect(err).NotTo(HaveOccurred())

				checkIfFilterEquals(result, testFile)
			},
				Entry("allow rule", "allow", "httpProxyEnvoyFilterSpecWithOneAllowRule.yaml"),
				Entry("deny rule", "deny", "httpProxyEnvoyFilterSpecWithOneDenyRule.yaml"),
			)
		})
	})

	Describe("CreateAPIConfigPatchFromRule", func() {
		When("there are no hosts", func() {
			It("should return the appropriate error", func() {
				rule := createRule("ALLOW", "remote_ip", "0.0.0.0/0")

				result, err := createAPIConfigPatchFromRule(rule, nil, alwaysAllowedCIDRs)

				Expect(err).To(Equal(ErrNoHostsGiven))
				Expect(result).To(BeNil())
			})
		})
	})
})

func createRule(action, ruleType, cidr string) *ACLRule {
	return &ACLRule{
		Cidrs: []string{
			cidr,
		},
		Action: action,
		Type:   ruleType,
	}
}

// checkIfFilterEquals takes a map or proto message as input, and tries to compare its
// marshaled contents to the string coming from the specified testdata file.
// Fails the test if strings differ. The file contents are unmarshaled and
// marshaled again to guarantee the strings are comparable.
func checkIfFilterEquals(input any, relTestingFilePath string) {
	goldenYAMLBytes, err := fs.ReadFile(os.DirFS("testdata"), relTestingFilePath)
	Expect(err).ToNot(HaveOccurred())

	goldenJSON, err := yaml.YAMLToJSON(goldenYAMLBytes)
	Expect(err).ToNot(HaveOccurred())

	actual, err := json.Marshal(input)
	Expect(err).ToNot(HaveOccurred())

	Expect(actual).To(MatchJSON(goldenJSON))
}

var _ = Describe("ACLRule", func() {
	DescribeTable("IsAllowed",
		func(action string, expected bool) {
			Expect((&ACLRule{Action: action}).IsAllowed()).To(Equal(expected))
		},
		Entry("ALLOW", "ALLOW", true),
		Entry("allow", "allow", true),
		Entry("Allow", "Allow", true),
		Entry("DENY", "DENY", false),
		Entry("deny", "deny", false),
		Entry("empty", "", false),
		Entry("unknown", "permit", false),
	)
})
