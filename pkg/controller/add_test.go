// Copyright (c) 2019 SAP SE or an SAP affiliate company. All rights reserved.
// This file is licensed under the Apache Software License, v. 2 except as noted otherwise in the LICENSE file
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.
package controller

import (
	"slices"

	gardencorev1beta1 "github.com/gardener/gardener/pkg/apis/core/v1beta1"
	extensionsv1alpha1 "github.com/gardener/gardener/pkg/apis/extensions/v1alpha1"
	operatorv1alpha1 "github.com/gardener/gardener/pkg/apis/operator/v1alpha1"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	istionetworkingv1beta1 "istio.io/client-go/pkg/apis/networking/v1beta1"
	autoscalingv1 "k8s.io/api/autoscaling/v1"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
)

var _ = Describe("infrastructurePredicate", func() {
	var (
		p     predicate.TypedPredicate[*extensionsv1alpha1.Infrastructure]
		infra *extensionsv1alpha1.Infrastructure
	)

	BeforeEach(func() {
		p = infrastructurePredicate()

		infra = &extensionsv1alpha1.Infrastructure{
			Status: extensionsv1alpha1.InfrastructureStatus{
				EgressCIDRs: []string{"52.53.54.55/32", "152.153.154.155/32"},
			},
		}
	})

	Describe("#Create", func() {
		It("should return false", func() {
			Expect(p.Create(event.TypedCreateEvent[*extensionsv1alpha1.Infrastructure]{})).To(BeFalse())
		})
	})

	var _ = Describe("gardenPredicate", func() {
		var (
			p      predicate.TypedPredicate[*operatorv1alpha1.Garden]
			garden *operatorv1alpha1.Garden
		)

		BeforeEach(func() {
			p = gardenPredicate()
			garden = &operatorv1alpha1.Garden{
				Spec: operatorv1alpha1.GardenSpec{
					RuntimeCluster: operatorv1alpha1.RuntimeCluster{
						Networking: operatorv1alpha1.RuntimeNetworking{
							Pods:  []string{"10.1.0.0/16", "10.2.0.0/16"},
							Nodes: []string{"172.18.0.0/24", "172.19.0.0/24"},
						},
					},
				},
			}
		})

		It("reconciles when pod or node CIDRs change", func() {
			updated := garden.DeepCopy()
			updated.Spec.RuntimeCluster.Networking.Pods = []string{"10.3.0.0/16"}
			Expect(p.Update(event.TypedUpdateEvent[*operatorv1alpha1.Garden]{ObjectOld: garden, ObjectNew: updated})).To(BeTrue())

			updated = garden.DeepCopy()
			updated.Spec.RuntimeCluster.Networking.Nodes = []string{"172.20.0.0/24"}
			Expect(p.Update(event.TypedUpdateEvent[*operatorv1alpha1.Garden]{ObjectOld: garden, ObjectNew: updated})).To(BeTrue())
		})

		It("reconciles when the resource references change", func() {
			updated := garden.DeepCopy()
			updated.Spec.Resources = []gardencorev1beta1.NamedResourceReference{{
				Name:        "office",
				ResourceRef: autoscalingv1.CrossVersionObjectReference{APIVersion: "v1", Kind: "ConfigMap", Name: "cidrs"},
			}}
			Expect(p.Update(event.TypedUpdateEvent[*operatorv1alpha1.Garden]{ObjectOld: garden, ObjectNew: updated})).To(BeTrue())
		})

		It("ignores unrelated changes and reordered CIDRs", func() {
			updated := garden.DeepCopy()
			slices.Reverse(updated.Spec.RuntimeCluster.Networking.Pods)
			slices.Reverse(updated.Spec.RuntimeCluster.Networking.Nodes)
			Expect(p.Update(event.TypedUpdateEvent[*operatorv1alpha1.Garden]{ObjectOld: garden, ObjectNew: updated})).To(BeFalse())

			updated = garden.DeepCopy()
			updated.Spec.RuntimeCluster.Ingress.Domains = []operatorv1alpha1.DNSDomain{{Name: "example.com"}}
			Expect(p.Update(event.TypedUpdateEvent[*operatorv1alpha1.Garden]{ObjectOld: garden, ObjectNew: updated})).To(BeFalse())
		})
	})

	var _ = Describe("referencedConfigMapPredicate", func() {
		It("only reconciles when the CIDR list changes", func() {
			p := referencedConfigMapPredicate()
			cm := &corev1.ConfigMap{Data: map[string]string{"cidrs": "- 192.0.2.0/24"}}

			other := cm.DeepCopy()
			other.Data["other"] = "value"
			Expect(p.Update(event.TypedUpdateEvent[*corev1.ConfigMap]{ObjectOld: cm, ObjectNew: other})).To(BeFalse())

			changed := cm.DeepCopy()
			changed.Data["cidrs"] = "- 198.51.100.0/24"
			Expect(p.Update(event.TypedUpdateEvent[*corev1.ConfigMap]{ObjectOld: cm, ObjectNew: changed})).To(BeTrue())
		})
	})

	Describe("#Delete", func() {
		It("should return false", func() {
			Expect(p.Delete(event.TypedDeleteEvent[*extensionsv1alpha1.Infrastructure]{})).To(BeFalse())
		})
	})

	Describe("#Generic", func() {
		It("should return false", func() {
			Expect(p.Generic(event.TypedGenericEvent[*extensionsv1alpha1.Infrastructure]{})).To(BeFalse())
		})
	})

	Describe("#Update", func() {
		It("should return true if EgressCIDRs changed", func() {
			newInfra := infra.DeepCopy()
			newInfra.Status.EgressCIDRs = append(newInfra.Status.EgressCIDRs, "42.43.44.45/32")

			Expect(p.Update(event.TypedUpdateEvent[*extensionsv1alpha1.Infrastructure]{ObjectNew: newInfra, ObjectOld: infra})).To(BeTrue())
		})

		It("should return false if EgressCIDRs have not changed", func() {
			newInfra := infra.DeepCopy()

			Expect(p.Update(event.TypedUpdateEvent[*extensionsv1alpha1.Infrastructure]{ObjectNew: newInfra, ObjectOld: infra})).To(BeFalse())
		})

		It("should return false if EgressCIDRs contain the same values in different order", func() {
			newInfra := infra.DeepCopy()
			slices.Reverse(newInfra.Status.EgressCIDRs)

			Expect(p.Update(event.TypedUpdateEvent[*extensionsv1alpha1.Infrastructure]{ObjectNew: newInfra, ObjectOld: infra})).To(BeFalse())
		})

		It("should return false if any other status field changed", func() {
			newInfra := infra.DeepCopy()
			newInfra.Status.LastOperation = &gardencorev1beta1.LastOperation{Progress: 42}

			Expect(p.Update(event.TypedUpdateEvent[*extensionsv1alpha1.Infrastructure]{ObjectNew: newInfra, ObjectOld: infra})).To(BeFalse())
		})
	})
})

var _ = Describe("gatewayPredicate", func() {
	var p predicate.TypedPredicate[*istionetworkingv1beta1.Gateway]

	BeforeEach(func() {
		p = gatewayPredicate()
	})

	Describe("#Create", func() {
		It("should return true", func() {
			Expect(p.Create(event.TypedCreateEvent[*istionetworkingv1beta1.Gateway]{})).To(BeTrue())
		})
	})

	Describe("#Update", func() {
		It("should return false", func() {
			Expect(p.Update(event.TypedUpdateEvent[*istionetworkingv1beta1.Gateway]{})).To(BeFalse())
		})
	})

	Describe("#Delete", func() {
		It("should return false", func() {
			Expect(p.Delete(event.TypedDeleteEvent[*istionetworkingv1beta1.Gateway]{})).To(BeFalse())
		})
	})

	Describe("#Generic", func() {
		It("should return false", func() {
			Expect(p.Generic(event.TypedGenericEvent[*istionetworkingv1beta1.Gateway]{})).To(BeFalse())
		})
	})
})
