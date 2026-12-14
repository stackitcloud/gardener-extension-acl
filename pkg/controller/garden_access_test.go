package controller

import (
	"context"
	"errors"
	"os"
	"path/filepath"

	gardencorev1beta1 "github.com/gardener/gardener/pkg/apis/core/v1beta1"
	extensionsv1alpha1 "github.com/gardener/gardener/pkg/apis/extensions/v1alpha1"
	seedmanagementv1alpha1 "github.com/gardener/gardener/pkg/apis/seedmanagement/v1alpha1"
	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	fakeclient "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"
)

var _ = Describe("ManagedSeed egress CIDRs", func() {
	It("collects and deduplicates reported CIDRs from associated Shoots", func() {
		gardenClient := newFakeVirtualGardenClient(
			&seedmanagementv1alpha1.ManagedSeed{
				ObjectMeta: metav1.ObjectMeta{Name: "seed-a", Namespace: "garden"},
				Spec: seedmanagementv1alpha1.ManagedSeedSpec{
					Shoot: &seedmanagementv1alpha1.Shoot{Name: "shoot-a"},
				},
			},
			&seedmanagementv1alpha1.ManagedSeed{
				ObjectMeta: metav1.ObjectMeta{Name: "seed-b", Namespace: "garden"},
				Spec: seedmanagementv1alpha1.ManagedSeedSpec{
					Shoot: &seedmanagementv1alpha1.Shoot{Name: "shoot-b"},
				},
			},
			&seedmanagementv1alpha1.ManagedSeed{
				ObjectMeta: metav1.ObjectMeta{Name: "seed-other-namespace", Namespace: "other"},
				Spec: seedmanagementv1alpha1.ManagedSeedSpec{
					Shoot: &seedmanagementv1alpha1.Shoot{Name: "missing"},
				},
			},
			&seedmanagementv1alpha1.ManagedSeed{
				ObjectMeta: metav1.ObjectMeta{Name: "seed-without-shoot", Namespace: "garden"},
			},
			&gardencorev1beta1.Shoot{
				ObjectMeta: metav1.ObjectMeta{Name: "shoot-a", Namespace: "garden"},
				Status: gardencorev1beta1.ShootStatus{
					Networking: &gardencorev1beta1.NetworkingStatus{
						EgressCIDRs: []string{"203.0.113.8/32", "203.0.113.0/24"},
					},
				},
			},
			&gardencorev1beta1.Shoot{
				ObjectMeta: metav1.ObjectMeta{Name: "shoot-b", Namespace: "garden"},
				Status: gardencorev1beta1.ShootStatus{
					Networking: &gardencorev1beta1.NetworkingStatus{
						EgressCIDRs: []string{"203.0.113.8/32"},
					},
				},
			},
		)

		cidrs, err := managedSeedEgressCIDRs(context.Background(), gardenClient)

		Expect(err).NotTo(HaveOccurred())
		Expect(cidrs).To(Equal([]string{"203.0.113.0/24", "203.0.113.8/32"}))
	})

	It("skips ManagedSeeds whose Shoot does not exist", func() {
		gardenClient := newFakeVirtualGardenClient(
			&seedmanagementv1alpha1.ManagedSeed{
				ObjectMeta: metav1.ObjectMeta{Name: "seed-a", Namespace: "garden"},
				Spec: seedmanagementv1alpha1.ManagedSeedSpec{
					Shoot: &seedmanagementv1alpha1.Shoot{Name: "missing-shoot"},
				},
			},
			&seedmanagementv1alpha1.ManagedSeed{
				ObjectMeta: metav1.ObjectMeta{Name: "seed-b", Namespace: "garden"},
				Spec: seedmanagementv1alpha1.ManagedSeedSpec{
					Shoot: &seedmanagementv1alpha1.Shoot{Name: "shoot-b"},
				},
			},
			&gardencorev1beta1.Shoot{
				ObjectMeta: metav1.ObjectMeta{Name: "shoot-b", Namespace: "garden"},
				Status: gardencorev1beta1.ShootStatus{
					Networking: &gardencorev1beta1.NetworkingStatus{
						EgressCIDRs: []string{"203.0.113.8/32"},
					},
				},
			},
		)

		cidrs, err := managedSeedEgressCIDRs(context.Background(), gardenClient)

		Expect(err).NotTo(HaveOccurred())
		Expect(cidrs).To(Equal([]string{"203.0.113.8/32"}))
	})

	It("returns an error when the Shoot of a ManagedSeed cannot be read", func() {
		scheme := runtime.NewScheme()
		Expect(gardencorev1beta1.AddToScheme(scheme)).To(Succeed())
		Expect(seedmanagementv1alpha1.AddToScheme(scheme)).To(Succeed())
		gardenClient := interceptor.NewClient(
			fakeclient.NewClientBuilder().WithScheme(scheme).WithObjects(&seedmanagementv1alpha1.ManagedSeed{
				ObjectMeta: metav1.ObjectMeta{Name: "seed-a", Namespace: "garden"},
				Spec: seedmanagementv1alpha1.ManagedSeedSpec{
					Shoot: &seedmanagementv1alpha1.Shoot{Name: "shoot-a"},
				},
			}).Build(),
			interceptor.Funcs{
				Get: func(_ context.Context, _ client.WithWatch, _ client.ObjectKey, _ client.Object, _ ...client.GetOption) error {
					return errors.New("forbidden")
				},
			},
		)

		_, err := managedSeedEgressCIDRs(context.Background(), gardenClient)

		Expect(err).To(MatchError(ContainSubstring("referenced by ManagedSeed garden/seed-a")))
	})

	It("rejects malformed egress CIDRs reported by a Shoot", func() {
		gardenClient := newFakeVirtualGardenClient(
			&seedmanagementv1alpha1.ManagedSeed{
				ObjectMeta: metav1.ObjectMeta{Name: "seed-a", Namespace: "garden"},
				Spec: seedmanagementv1alpha1.ManagedSeedSpec{
					Shoot: &seedmanagementv1alpha1.Shoot{Name: "shoot-a"},
				},
			},
			&gardencorev1beta1.Shoot{
				ObjectMeta: metav1.ObjectMeta{Name: "shoot-a", Namespace: "garden"},
				Status: gardencorev1beta1.ShootStatus{
					Networking: &gardencorev1beta1.NetworkingStatus{
						EgressCIDRs: []string{"not-a-cidr"},
					},
				},
			},
		)

		_, err := managedSeedEgressCIDRs(context.Background(), gardenClient)

		Expect(err).To(MatchError(ContainSubstring(`invalid egress CIDR "not-a-cidr"`)))
	})
})

var _ = Describe("operator-injected Garden kubeconfig", func() {
	It("does not create a virtual Garden cluster before the kubeconfig is injected", func() {
		GinkgoT().Setenv(GardenKubeconfigEnv, "")

		gardenCluster, err := NewVirtualGardenCluster(logr.Discard())

		Expect(err).NotTo(HaveOccurred())
		Expect(gardenCluster).To(BeNil())
	})

	DescribeTable("reports unusable injected kubeconfigs", func(contents []byte) {
		path := filepath.Join(GinkgoT().TempDir(), "kubeconfig")
		GinkgoT().Setenv(GardenKubeconfigEnv, path)
		if contents != nil {
			Expect(os.WriteFile(path, contents, 0600)).To(Succeed())
		}

		_, err := NewVirtualGardenCluster(logr.Discard())

		Expect(err).To(MatchError(ContainSubstring("failed to load injected Garden kubeconfig")))
	},
		Entry("missing file", nil),
		Entry("malformed file", []byte("invalid: [")),
	)
})

var _ = Describe("virtual Garden watches", func() {
	It("do not let the controller wait for the virtual Garden cache to sync", func() {
		var src source.Source = nonBlockingSource{source.Kind[client.Object](nil, &gardencorev1beta1.Shoot{}, nil)}

		_, isSyncing := src.(source.SyncingSource)

		Expect(isSyncing).To(BeFalse())
	})
})

var _ = Describe("Garden Extension mapping", func() {
	It("enqueues only Garden-class ACL Extensions", func() {
		scheme := runtime.NewScheme()
		Expect(extensionsv1alpha1.AddToScheme(scheme)).To(Succeed())
		newExtension := func(name, extensionType string, class *extensionsv1alpha1.ExtensionClass) client.Object {
			return &extensionsv1alpha1.Extension{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "garden"},
				Spec: extensionsv1alpha1.ExtensionSpec{
					DefaultSpec: extensionsv1alpha1.DefaultSpec{Type: extensionType, Class: class},
				},
			}
		}
		reader := fakeclient.NewClientBuilder().WithScheme(scheme).WithObjects(
			newExtension("garden-acl", Type, ptr.To(extensionsv1alpha1.ExtensionClassGarden)),
			newExtension("acl", Type, nil),
			newExtension("garden-other", "other", ptr.To(extensionsv1alpha1.ExtensionClassGarden)),
		).Build()

		requests := mapToGardenExtensions[*gardencorev1beta1.Shoot](reader)(context.Background(), &gardencorev1beta1.Shoot{})

		Expect(requests).To(ConsistOf(reconcile.Request{NamespacedName: types.NamespacedName{Namespace: "garden", Name: "garden-acl"}}))
	})
})

func newFakeVirtualGardenClient(objects ...client.Object) client.Client {
	scheme := runtime.NewScheme()
	Expect(gardencorev1beta1.AddToScheme(scheme)).To(Succeed())
	Expect(seedmanagementv1alpha1.AddToScheme(scheme)).To(Succeed())
	return fakeclient.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
}
