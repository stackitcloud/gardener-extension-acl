package controller

import (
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
	seedmanagementv1alpha1 "github.com/gardener/gardener/pkg/apis/seedmanagement/v1alpha1"
	"github.com/gardener/gardener/pkg/utils/managedresources"
	"github.com/go-logr/logr"
	istionetworkv1alpha3 "istio.io/client-go/pkg/apis/networking/v1alpha3"
	istionetworkv1beta1 "istio.io/client-go/pkg/apis/networking/v1beta1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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
)

// ResourceNameGarden is the ManagedResource containing the virtual Garden API ACLs.
const ResourceNameGarden = "acl-garden"

func (a *actuator) reconcileGarden(ctx context.Context, log logr.Logger, ex *extensionsv1alpha1.Extension) error {
	spec, err := a.extensionSpec(ex)
	if err != nil {
		return err
	}

	gardens := &operatorv1alpha1.GardenList{}
	if err := a.client.List(ctx, gardens); err != nil {
		return fmt.Errorf("failed to list Garden resources: %w", err)
	}
	if len(gardens.Items) != 1 {
		return fmt.Errorf("expected exactly one Garden resource, found %d", len(gardens.Items))
	}
	var managedSeedCIDRs []string
	if strings.EqualFold(spec.Rule.Action, "ALLOW") {
		managedSeedCIDRs, err = a.availableManagedSeedEgressCIDRs(ctx, log)
		if err != nil {
			return err
		}
	}
	alwaysAllowedCIDRs := slices.Concat(
		gardens.Items[0].Spec.RuntimeCluster.Networking.Pods,
		gardens.Items[0].Spec.RuntimeCluster.Networking.Nodes,
		managedSeedCIDRs,
		a.extensionConfig.AdditionalAllowedCIDRs,
	)

	data := map[string][]byte{}
	for _, name := range []string{
		operatorv1alpha1.DeploymentNameVirtualGardenKubeAPIServer,
		operatorv1alpha1.DeploymentNameVirtualGardenKubeAPIServer + "-wildcard",
	} {
		gateway := &istionetworkv1beta1.Gateway{}
		if err := a.client.Get(ctx, client.ObjectKey{Namespace: ex.Namespace, Name: name}, gateway); err != nil {
			if apierrors.IsNotFound(err) && name != operatorv1alpha1.DeploymentNameVirtualGardenKubeAPIServer {
				continue
			}
			return fmt.Errorf("failed to get virtual Garden API gateway: %w", err)
		}

		namespace, err := a.findIstioNamespace(ctx, gateway.Spec.Selector)
		if err != nil {
			return err
		}
		for i, server := range gateway.Spec.Servers {
			if server == nil || len(server.Hosts) == 0 {
				return fmt.Errorf("virtual Garden API gateway %s has a server without hosts", name)
			}
			// Each Gateway server represents one SNI filter chain. Matching one
			// host protects all its aliases without inserting duplicate filters.
			filterSpec, err := envoyfilters.BuildAPIEnvoyFilterSpecForHelmChart(
				spec.Rule, server.Hosts, alwaysAllowedCIDRs, gateway.Spec.Selector,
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
					Name:      fmt.Sprintf("acl-api-%s-%d", name, i),
					Namespace: namespace,
				},
			}
			filterSpec.DeepCopyInto(&filter.Spec)
			serialized, err := json.Marshal(filter)
			if err != nil {
				return err
			}
			data[filter.Name+".json"] = serialized
		}
	}
	if len(data) == 0 {
		return fmt.Errorf("virtual Garden API gateways have no servers")
	}
	return managedresources.CreateForSeed(ctx, a.client, ex.Namespace, ResourceNameGarden, false, data)
}

func gardenNetworkingPredicate() predicate.TypedPredicate[*operatorv1alpha1.Garden] {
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

			return !slices.Equal(oldPods, newPods) || !slices.Equal(oldNodes, newNodes)
		},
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
// for the source's cache. The virtual Garden informers cannot sync before the RBAC deployed with the admission
// virtual chart exists, which gardener-operator only deploys after the Garden (and thus this extension) is ready.
type nonBlockingSource struct {
	source.Source
}

func watchGarden(mgr manager.Manager, gardenCluster cluster.Cluster) extensionscontroller.WatchBuilder {
	builder := extensionscontroller.NewWatchBuilder(func(ctrl controller.Controller) error {
		return ctrl.Watch(source.Kind(mgr.GetCache(), &operatorv1alpha1.Garden{},
			handler.TypedEnqueueRequestsFromMapFunc(mapToGardenExtensions[*operatorv1alpha1.Garden](mgr.GetClient())),
			gardenNetworkingPredicate(),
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
