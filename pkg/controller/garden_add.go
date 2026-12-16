package controller

import (
	"context"
	"slices"

	extensionscontroller "github.com/gardener/gardener/extensions/pkg/controller"
	gardencorev1beta1 "github.com/gardener/gardener/pkg/apis/core/v1beta1"
	v1beta1constants "github.com/gardener/gardener/pkg/apis/core/v1beta1/constants"
	extensionsv1alpha1 "github.com/gardener/gardener/pkg/apis/extensions/v1alpha1"
	operatorv1alpha1 "github.com/gardener/gardener/pkg/apis/operator/v1alpha1"
	seedmanagementv1alpha1 "github.com/gardener/gardener/pkg/apis/seedmanagement/v1alpha1"
	istionetworkv1beta1 "istio.io/client-go/pkg/apis/networking/v1beta1"
	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/cluster"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"
)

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
	return func(ctx context.Context, cm *corev1.ConfigMap) []reconcile.Request {
		gardens := &operatorv1alpha1.GardenList{}
		if err := reader.List(ctx, gardens); err != nil {
			return nil
		}
		for _, garden := range gardens.Items {
			for _, resource := range garden.Spec.Resources {
				if resource.ResourceRef.APIVersion == "v1" && resource.ResourceRef.Kind == "ConfigMap" &&
					resource.ResourceRef.Name == cm.Name {
					return mapToGardenExtensions[*corev1.ConfigMap](reader)(ctx, cm)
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
