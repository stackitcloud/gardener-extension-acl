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
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	istionetworkingv1beta1 "istio.io/client-go/pkg/apis/networking/v1beta1"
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

var _ = Describe("cidrConfigMapPredicate", func() {
	var p predicate.TypedPredicate[*corev1.ConfigMap]

	BeforeEach(func() {
		p = cidrConfigMapPredicate()
	})

	Describe("#Create", func() {
		It("should return true", func() {
			Expect(p.Create(event.TypedCreateEvent[*corev1.ConfigMap]{})).To(BeTrue())
		})
	})

	Describe("#Delete", func() {
		It("should return false", func() {
			Expect(p.Delete(event.TypedDeleteEvent[*corev1.ConfigMap]{})).To(BeFalse())
		})
	})

	Describe("#Generic", func() {
		It("should return false", func() {
			Expect(p.Generic(event.TypedGenericEvent[*corev1.ConfigMap]{})).To(BeFalse())
		})
	})

	Describe("#Update", func() {
		It("should return true if cidrs data changed", func() {
			old := &corev1.ConfigMap{Data: map[string]string{"cidrs": "- 1.2.3.4/32"}}
			new := &corev1.ConfigMap{Data: map[string]string{"cidrs": "- 1.2.3.4/32\n- 5.6.7.8/32"}}
			Expect(p.Update(event.TypedUpdateEvent[*corev1.ConfigMap]{ObjectOld: old, ObjectNew: new})).To(BeTrue())
		})

		It("should return false if cidrs data did not change", func() {
			cm := &corev1.ConfigMap{Data: map[string]string{"cidrs": "- 1.2.3.4/32"}}
			Expect(p.Update(event.TypedUpdateEvent[*corev1.ConfigMap]{ObjectOld: cm, ObjectNew: cm})).To(BeFalse())
		})

		It("should return false if an unrelated key changed", func() {
			old := &corev1.ConfigMap{Data: map[string]string{"cidrs": "- 1.2.3.4/32", "other": "a"}}
			new := &corev1.ConfigMap{Data: map[string]string{"cidrs": "- 1.2.3.4/32", "other": "b"}}
			Expect(p.Update(event.TypedUpdateEvent[*corev1.ConfigMap]{ObjectOld: old, ObjectNew: new})).To(BeFalse())
		})
	})
})
