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
	"encoding/json"
	"slices"

	extensionscontroller "github.com/gardener/gardener/extensions/pkg/controller"
	"github.com/gardener/gardener/extensions/pkg/controller/extension"
	extensionsv1alpha1 "github.com/gardener/gardener/pkg/apis/extensions/v1alpha1"
	istionetworkingv1beta1 "istio.io/client-go/pkg/apis/networking/v1beta1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	controllerconfig "github.com/stackitcloud/gardener-extension-acl/pkg/controller/config"
	"github.com/stackitcloud/gardener-extension-acl/pkg/extensionspec"
)

const (
	// Type is the type of Extension resource.
	Type   = "acl"
	suffix = "-extension-service"
)

var (
	// DefaultAddOptions are the default AddOptions for AddToManager.
	DefaultAddOptions = AddOptions{}
)

// AddOptions are options to apply when adding the shoot service controller to the manager.
type AddOptions struct {
	// ControllerOptions contains options for the controller.
	ControllerOptions controller.Options
	// ExtensionConfig contains configuration for the extension service
	ExtensionConfig controllerconfig.Config
	// IgnoreOperationAnnotation specifies whether to ignore the operation annotation or not.
	IgnoreOperationAnnotation bool
	// ExtensionClass defines the extension class this extension is responsible for.
	ExtensionClass extensionsv1alpha1.ExtensionClass
}

// AddToManager adds a controller with the default Options to the given Controller Manager.
func AddToManager(ctx context.Context, mgr manager.Manager) error {
	return AddToManagerWithOptions(ctx, mgr, &DefaultAddOptions)
}

// AddToManagerWithOptions adds a controller with the given Options to the given manager.
// The opts.Reconciler is being set with a newly instantiated actuator.
func AddToManagerWithOptions(ctx context.Context, mgr manager.Manager, opts *AddOptions) error {
	return extension.Add(mgr, extension.AddArgs{
		Actuator:          NewActuator(mgr, opts.ExtensionConfig),
		ControllerOptions: opts.ControllerOptions,
		Name:              Type + suffix,
		FinalizerSuffix:   Type + suffix,
		Resync:            0,
		Predicates:        extension.DefaultPredicates(ctx, mgr, DefaultAddOptions.IgnoreOperationAnnotation),
		Type:              Type,
		ExtensionClasses:  []extensionsv1alpha1.ExtensionClass{opts.ExtensionClass},
		WatchBuilder:      extensionscontroller.NewWatchBuilder(append(append(watchInfrastructure(mgr), watchGateways(mgr)...), watchCIDRConfigMaps(mgr)...)...),
	})
}

func infrastructurePredicate() predicate.TypedFuncs[*extensionsv1alpha1.Infrastructure] {
	return predicate.TypedFuncs[*extensionsv1alpha1.Infrastructure]{
		UpdateFunc: func(e event.TypedUpdateEvent[*extensionsv1alpha1.Infrastructure]) bool {
			// We want to reconcile if the EgressCIDRs of the Infrastructure changed
			oldEgressCIDRs := slices.Clone(e.ObjectOld.Status.EgressCIDRs)
			newEgressCIDRs := slices.Clone(e.ObjectNew.Status.EgressCIDRs)
			slices.Sort(oldEgressCIDRs)
			slices.Sort(newEgressCIDRs)

			return !slices.Equal(oldEgressCIDRs, newEgressCIDRs)
		},
		CreateFunc: func(_ event.TypedCreateEvent[*extensionsv1alpha1.Infrastructure]) bool {
			return false
		},
		DeleteFunc: func(_ event.TypedDeleteEvent[*extensionsv1alpha1.Infrastructure]) bool {
			return false
		},
		GenericFunc: func(_ event.TypedGenericEvent[*extensionsv1alpha1.Infrastructure]) bool {
			return false
		},
	}
}

func gatewayPredicate() predicate.TypedFuncs[*istionetworkingv1beta1.Gateway] {
	return predicate.TypedFuncs[*istionetworkingv1beta1.Gateway]{
		CreateFunc: func(_ event.TypedCreateEvent[*istionetworkingv1beta1.Gateway]) bool {
			return true
		},
		UpdateFunc: func(_ event.TypedUpdateEvent[*istionetworkingv1beta1.Gateway]) bool {
			return false
		},
		DeleteFunc: func(_ event.TypedDeleteEvent[*istionetworkingv1beta1.Gateway]) bool {
			return false
		},
		GenericFunc: func(_ event.TypedGenericEvent[*istionetworkingv1beta1.Gateway]) bool {
			return false
		},
	}
}

// watchGateways watches for Gateway creates in shoot namespaces and triggers
// the Extension reconciliation so that new Gateways are not missed.
func watchGateways(mgr manager.Manager) extensionscontroller.WatchBuilder {
	mapFunc := func(_ context.Context, gw *istionetworkingv1beta1.Gateway) []reconcile.Request {
		return []reconcile.Request{{NamespacedName: types.NamespacedName{
			Name:      Type,
			Namespace: gw.Namespace,
		}}}
	}

	return extensionscontroller.NewWatchBuilder(func(ctrl controller.Controller) error {
		return ctrl.Watch(source.Kind(mgr.GetCache(), &istionetworkingv1beta1.Gateway{},
			handler.TypedEnqueueRequestsFromMapFunc(mapFunc),
			gatewayPredicate(),
		))
	})
}

func watchInfrastructure(mgr manager.Manager) extensionscontroller.WatchBuilder {
	// Map Infrastructure changes to the Extension
	mapFunc := func(_ context.Context, infrastructure *extensionsv1alpha1.Infrastructure) []reconcile.Request {
		return []reconcile.Request{{NamespacedName: types.NamespacedName{
			Name:      Type,
			Namespace: infrastructure.Namespace,
		}}}
	}

	// Watch for Infrastructure changes outside shoot reconciliation
	return extensionscontroller.NewWatchBuilder(func(ctrl controller.Controller) error {
		return ctrl.Watch(source.Kind(mgr.GetCache(), &extensionsv1alpha1.Infrastructure{},
			handler.TypedEnqueueRequestsFromMapFunc(mapFunc),
			infrastructurePredicate(),
		))
	})
}

func cidrConfigMapPredicate() predicate.TypedFuncs[*corev1.ConfigMap] {
	return predicate.TypedFuncs[*corev1.ConfigMap]{
		CreateFunc: func(_ event.TypedCreateEvent[*corev1.ConfigMap]) bool {
			return true
		},
		UpdateFunc: func(e event.TypedUpdateEvent[*corev1.ConfigMap]) bool {
			return e.ObjectOld.Data["cidrs"] != e.ObjectNew.Data["cidrs"]
		},
		DeleteFunc: func(_ event.TypedDeleteEvent[*corev1.ConfigMap]) bool {
			return false
		},
		GenericFunc: func(_ event.TypedGenericEvent[*corev1.ConfigMap]) bool {
			return false
		},
	}
}

// watchCIDRConfigMaps watches for ConfigMap creates and data changes, and
// re-queues any Extension whose cidr_refs reference the changed ConfigMap.
func watchCIDRConfigMaps(mgr manager.Manager) extensionscontroller.WatchBuilder {
	mapFunc := func(ctx context.Context, cm *corev1.ConfigMap) []reconcile.Request {
		extList := &extensionsv1alpha1.ExtensionList{}
		if err := mgr.GetClient().List(ctx, extList); err != nil {
			return nil
		}
		var requests []reconcile.Request
		for _, ext := range extList.Items {
			if ext.Spec.ProviderConfig == nil || ext.Spec.ProviderConfig.Raw == nil {
				continue
			}
			spec := &extensionspec.ExtensionSpec{}
			if err := json.Unmarshal(ext.Spec.ProviderConfig.Raw, spec); err != nil {
				continue
			}
			if spec.Rule == nil {
				continue
			}
			for _, ref := range spec.Rule.CIDRRefs {
				if ref.Namespace == cm.Namespace && ref.Name == cm.Name {
					requests = append(requests, reconcile.Request{
						NamespacedName: types.NamespacedName{Name: Type, Namespace: ext.Namespace},
					})
					break
				}
			}
		}
		return requests
	}

	return extensionscontroller.NewWatchBuilder(func(ctrl controller.Controller) error {
		return ctrl.Watch(source.Kind(mgr.GetCache(), &corev1.ConfigMap{},
			handler.TypedEnqueueRequestsFromMapFunc(mapFunc),
			cidrConfigMapPredicate(),
		))
	})
}
