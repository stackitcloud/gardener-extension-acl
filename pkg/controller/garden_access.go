package controller

import (
	"context"
	"fmt"
	"net"
	"os"
	"slices"

	gardencorev1beta1 "github.com/gardener/gardener/pkg/apis/core/v1beta1"
	v1beta1constants "github.com/gardener/gardener/pkg/apis/core/v1beta1/constants"
	seedmanagementv1alpha1 "github.com/gardener/gardener/pkg/apis/seedmanagement/v1alpha1"
	"github.com/gardener/gardener/pkg/client/kubernetes"
	"github.com/go-logr/logr"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/cluster"
)

// GardenKubeconfigEnv is the environment variable through which gardener-operator injects the virtual Garden
// kubeconfig when spec.deployment.extension.injectGardenKubeconfigInRuntimeCluster is enabled.
const GardenKubeconfigEnv = "GARDEN_KUBECONFIG"

// NewVirtualGardenCluster creates a cluster for the operator-injected virtual Garden kubeconfig. Its cache is
// restricted to the garden namespace, which contains the ManagedSeeds and their Shoots. It returns nil if no
// kubeconfig has been injected (yet).
func NewVirtualGardenCluster(log logr.Logger) (cluster.Cluster, error) {
	kubeconfigFile := os.Getenv(GardenKubeconfigEnv)
	if kubeconfigFile == "" {
		return nil, nil
	}

	// The token is read from the referenced tokenFile, so renewals by gardener-operator are picked up.
	restConfig, err := kubernetes.RESTConfigFromKubeconfigFile(kubeconfigFile, kubernetes.AuthTokenFile)
	if err != nil {
		return nil, fmt.Errorf("failed to load injected Garden kubeconfig %q: %w", kubeconfigFile, err)
	}

	scheme := runtime.NewScheme()
	if err := gardencorev1beta1.AddToScheme(scheme); err != nil {
		return nil, fmt.Errorf("failed to register Gardener core APIs for virtual Garden cluster: %w", err)
	}
	if err := seedmanagementv1alpha1.AddToScheme(scheme); err != nil {
		return nil, fmt.Errorf("failed to register Gardener SeedManagement APIs for virtual Garden cluster: %w", err)
	}

	return cluster.New(restConfig, func(opts *cluster.Options) {
		opts.Scheme = scheme
		opts.Logger = log
		opts.Cache.DefaultNamespaces = map[string]cache.Config{v1beta1constants.GardenNamespace: {}}
	})
}

// informersSynced reports whether the virtual Garden informers for ManagedSeeds and Shoots have synced without
// blocking. They cannot sync while the virtual Garden RBAC is missing.
func informersSynced(informers cache.Informers) func(context.Context) bool {
	return func(ctx context.Context) bool {
		for _, obj := range []client.Object{&seedmanagementv1alpha1.ManagedSeed{}, &gardencorev1beta1.Shoot{}} {
			informer, err := informers.GetInformer(ctx, obj, cache.BlockUntilSynced(false))
			if err != nil || !informer.HasSynced() {
				return false
			}
		}
		return true
	}
}

// availableManagedSeedEgressCIDRs returns the ManagedSeed egress CIDRs if the virtual Garden is accessible.
// Missing access is tolerated: the Garden reconciliation waits for this extension, while gardener-operator only
// injects the kubeconfig once the virtual Garden exists, and the required RBAC is deployed by this extension as
// ManagedResource (see reconcileGardenRBAC), which is only applied once the virtual Garden is running. The
// ManagedSeed and Shoot watches trigger a new reconciliation once the virtual Garden cache has synced.
func (a *actuator) availableManagedSeedEgressCIDRs(ctx context.Context, log logr.Logger) ([]string, error) {
	if a.gardenReader == nil {
		log.Info("Virtual Garden kubeconfig has not been injected, ManagedSeed egress CIDRs are not allowed yet",
			"env", GardenKubeconfigEnv)
		return nil, nil
	}
	if a.gardenSynced != nil && !a.gardenSynced(ctx) {
		log.Info("Virtual Garden cache has not synced yet (RBAC missing or API unreachable), ManagedSeed egress CIDRs are not allowed yet")
		return nil, nil
	}
	return managedSeedEgressCIDRs(ctx, a.gardenReader)
}

func managedSeedEgressCIDRs(ctx context.Context, gardenClient client.Reader) ([]string, error) {
	managedSeeds := &seedmanagementv1alpha1.ManagedSeedList{}
	if err := gardenClient.List(ctx, managedSeeds, client.InNamespace(v1beta1constants.GardenNamespace)); err != nil {
		return nil, fmt.Errorf("failed to list ManagedSeeds from virtual Garden API: %w", err)
	}

	cidrs := make([]string, 0)
	for _, managedSeed := range managedSeeds.Items {
		if managedSeed.Spec.Shoot == nil || managedSeed.Spec.Shoot.Name == "" {
			continue
		}

		shootKey := client.ObjectKey{Namespace: managedSeed.Namespace, Name: managedSeed.Spec.Shoot.Name}
		shoot := &gardencorev1beta1.Shoot{}
		if err := gardenClient.Get(ctx, shootKey, shoot); err != nil {
			// The Shoot may not exist (yet or anymore), e.g. while the ManagedSeed is being created or deleted.
			// It has no egress CIDRs then and must not block the Garden reconciliation. The Shoot watch triggers
			// a new reconciliation once it is created.
			if apierrors.IsNotFound(err) {
				continue
			}
			return nil, fmt.Errorf("failed to get Shoot %s referenced by ManagedSeed %s/%s: %w",
				shootKey, managedSeed.Namespace, managedSeed.Name, err)
		}
		if shoot.Status.Networking == nil {
			continue
		}
		for _, cidr := range shoot.Status.Networking.EgressCIDRs {
			if _, _, err := net.ParseCIDR(cidr); err != nil {
				return nil, fmt.Errorf("invalid egress CIDR %q reported by ManagedSeed Shoot %s: %w", cidr, shootKey, err)
			}
			cidrs = append(cidrs, cidr)
		}
	}

	slices.Sort(cidrs)
	return slices.Compact(cidrs), nil
}
