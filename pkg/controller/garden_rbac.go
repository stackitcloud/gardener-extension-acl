package controller

import (
	"context"
	"fmt"

	v1beta1constants "github.com/gardener/gardener/pkg/apis/core/v1beta1/constants"
	"github.com/gardener/gardener/pkg/client/kubernetes"
	"github.com/gardener/gardener/pkg/utils/managedresources"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	// ResourceNameGardenRBAC is the ManagedResource containing the RBAC that is deployed into the virtual Garden.
	ResourceNameGardenRBAC = "acl-garden-virtual"

	// gardenRBACName is the name of the Role and RoleBinding in the virtual Garden.
	gardenRBACName = "gardener-extension-acl-managedseed-egress-reader"

	// gardenRBACOrigin identifies this extension as creator of the ManagedResource.
	gardenRBACOrigin = "gardener-extension-acl"

	// virtualGardenServiceAccountName and virtualGardenServiceAccountNamespace identify the ServiceAccount in the
	// virtual Garden that backs the kubeconfig injected by gardener-operator into the runtime extension
	// (spec.deployment.extension.injectGardenKubeconfigInRuntimeCluster).
	virtualGardenServiceAccountName      = "extension"
	virtualGardenServiceAccountNamespace = metav1.NamespaceSystem
)

// reconcileGardenRBAC deploys the Role and RoleBinding that allow the runtime extension to read ManagedSeeds and
// their Shoots in the virtual Garden. gardener-operator offers no way to deploy resources for the extension
// controller into the virtual Garden, so they are deployed via a ManagedResource without class, which the
// virtual Garden's gardener-resource-manager applies once it is running.
func (a *actuator) reconcileGardenRBAC(ctx context.Context, namespace string) error {
	labels := map[string]string{"app.kubernetes.io/name": "gardener-extension-acl"}

	registry := managedresources.NewRegistry(kubernetes.ShootScheme, kubernetes.ShootCodec, kubernetes.ShootSerializer)
	data, err := registry.AddAllAndSerialize(
		&rbacv1.Role{
			ObjectMeta: metav1.ObjectMeta{Name: gardenRBACName, Namespace: v1beta1constants.GardenNamespace, Labels: labels},
			Rules: []rbacv1.PolicyRule{
				{
					APIGroups: []string{"seedmanagement.gardener.cloud"},
					Resources: []string{"managedseeds"},
					Verbs:     []string{"get", "list", "watch"},
				},
				{
					APIGroups: []string{"core.gardener.cloud"},
					Resources: []string{"shoots"},
					Verbs:     []string{"get", "list", "watch"},
				},
			},
		},
		&rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: gardenRBACName, Namespace: v1beta1constants.GardenNamespace, Labels: labels},
			RoleRef: rbacv1.RoleRef{
				APIGroup: rbacv1.GroupName,
				Kind:     "Role",
				Name:     gardenRBACName,
			},
			Subjects: []rbacv1.Subject{{
				Kind:      rbacv1.ServiceAccountKind,
				Name:      virtualGardenServiceAccountName,
				Namespace: virtualGardenServiceAccountNamespace,
			}},
		},
	)
	if err != nil {
		return fmt.Errorf("failed to serialize virtual Garden RBAC: %w", err)
	}
	return managedresources.CreateForShoot(ctx, a.client, namespace, ResourceNameGardenRBAC, gardenRBACOrigin, false, data)
}
