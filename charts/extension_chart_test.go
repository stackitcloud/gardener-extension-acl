package charts_test

import (
	"embed"
	"strings"

	"github.com/gardener/gardener/pkg/chartrenderer"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/apimachinery/pkg/version"
)

//go:embed all:gardener-extension-acl
var extensionChart embed.FS

// The extension chart is installed by gardenlet (shoot-class controller in a seed) and by gardener-operator
// (Garden-class controller in the garden runtime cluster). The values below mirror what each of them merges into the
// chart values (see Gardener docs/extensions/registration.md and pkg/operator/controller/extension/extension/runtime).
var _ = Describe("gardener-extension-acl chart", func() {
	const (
		shootControllerName   = "gardener-extension-acl"
		runtimeControllerName = "gardener-extension-acl-runtime"
	)

	render := func(gardenerValues map[string]any) *appsv1.Deployment {
		GinkgoHelper()

		values := map[string]any{
			"image":    map[string]any{"repository": "example.com/acl", "tag": "v0.0.0"},
			"gardener": gardenerValues,
		}

		rendered, err := chartrenderer.NewWithServerVersion(&version.Info{GitVersion: "v1.33.0"}).
			RenderEmbeddedFS(extensionChart, "gardener-extension-acl", "acl", "extension-acl", values)
		Expect(err).NotTo(HaveOccurred())

		manifest := rendered.FileContent("deployment.yaml")
		Expect(manifest).NotTo(BeEmpty())

		deployment := &appsv1.Deployment{}
		Expect(yaml.NewYAMLOrJSONDecoder(strings.NewReader(manifest), 4096).Decode(deployment)).To(Succeed())
		return deployment
	}

	args := func(d *appsv1.Deployment) []string {
		GinkgoHelper()
		Expect(d.Spec.Template.Spec.Containers).To(HaveLen(1))
		return d.Spec.Template.Spec.Containers[0].Args
	}

	DescribeTable("controller flavor",
		func(gardenerValues map[string]any, expectRuntime bool) {
			d := render(gardenerValues)
			if expectRuntime {
				Expect(d.Name).To(Equal(runtimeControllerName))
				Expect(args(d)).To(ContainElement("--extension-classes=garden"))
				Expect(d.Spec.Template.Spec.PriorityClassName).To(Equal("gardener-garden-system-200"))
			} else {
				Expect(d.Name).To(Equal(shootControllerName))
				Expect(args(d)).NotTo(ContainElement(HavePrefix("--extension-classes")))
				Expect(d.Spec.Template.Spec.PriorityClassName).To(Equal("gardener-system-900"))
			}
		},
		Entry("gardenlet: ordinary seed",
			map[string]any{
				"clusterTypes": map[string]any{"gardenRuntimeCluster": false, "seedCluster": true, "shootCluster": false},
			}, false),
		Entry("gardenlet: seed that is also the garden runtime cluster",
			map[string]any{
				"clusterTypes": map[string]any{"gardenRuntimeCluster": true, "seedCluster": true, "shootCluster": false},
			}, false),
		Entry("gardener-operator: garden runtime cluster",
			map[string]any{
				"clusterTypes": map[string]any{"gardenRuntimeCluster": true, "selfHostedShootCluster": false},
				"runtimeCluster": map[string]any{
					"enabled":           "true",
					"priorityClassName": "gardener-garden-system-200",
				},
			}, true),
		Entry("gardener-operator: garden runtime cluster once runtimeCluster.enabled is removed",
			map[string]any{
				"clusterTypes": map[string]any{"gardenRuntimeCluster": true, "selfHostedShootCluster": false},
				"runtimeCluster": map[string]any{
					"priorityClassName": "gardener-garden-system-200",
				},
			}, true),
	)
})
