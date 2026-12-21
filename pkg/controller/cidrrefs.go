package controller

import (
	"context"
	"fmt"
	"slices"

	"github.com/gardener/gardener/extensions/pkg/controller"
	gardencorev1beta1 "github.com/gardener/gardener/pkg/apis/core/v1beta1"
	v1beta1constants "github.com/gardener/gardener/pkg/apis/core/v1beta1/constants"
	"github.com/go-logr/logr"
	autoscalingv1 "k8s.io/api/autoscaling/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	k8syaml "sigs.k8s.io/yaml"

	"github.com/stackitcloud/gardener-extension-acl/pkg/envoyfilters"
	"github.com/stackitcloud/gardener-extension-acl/pkg/extensionspec"
	"github.com/stackitcloud/gardener-extension-acl/pkg/helper"
)

// cidrRefsKey is the key of the ConfigMap data that holds the YAML list of CIDRs.
const cidrRefsKey = "cidrs"

// cidrRefSource looks up the ConfigMap that a cidrRef name refers to. The names are declared in the spec.resources
// of the owner of the extension, which is either a Shoot or the Garden.
type cidrRefSource interface {
	ConfigMap(ctx context.Context, name string) (*corev1.ConfigMap, error)
}

// shootCIDRRefSource resolves cidrRefs via the spec.resources of a Shoot. Gardenlet copies the referenced
// ConfigMaps into the Shoot's control-plane namespace on the seed.
type shootCIDRRefSource struct {
	client    client.Client
	namespace string
	resources []gardencorev1beta1.NamedResourceReference
}

func (s shootCIDRRefSource) ConfigMap(ctx context.Context, name string) (*corev1.ConfigMap, error) {
	ref := findResourceRef(s.resources, name)
	if ref == nil {
		return nil, fmt.Errorf("cidrRef %q not found in shoot spec.resources", name)
	}
	cm := &corev1.ConfigMap{}
	// GetObjectByReference reads the copy with Gardener's prefix for referenced resources.
	if err := controller.GetObjectByReference(ctx, s.client, ref, s.namespace, cm); err != nil {
		return nil, fmt.Errorf("failed to get resource reference %q: %w", name, err)
	}
	return cm, nil
}

// gardenCIDRRefSource resolves cidrRefs via the spec.resources of the Garden. The referenced ConfigMaps live in the
// garden namespace of the runtime cluster and are not copied.
type gardenCIDRRefSource struct {
	client    client.Reader
	resources []gardencorev1beta1.NamedResourceReference
}

func (s gardenCIDRRefSource) ConfigMap(ctx context.Context, name string) (*corev1.ConfigMap, error) {
	ref := findResourceRef(s.resources, name)
	if ref == nil {
		return nil, fmt.Errorf("cidrRef %q not found in Garden spec.resources", name)
	}
	if ref.APIVersion != "v1" || ref.Kind != "ConfigMap" {
		return nil, fmt.Errorf("cidrRef %q must refer to a ConfigMap, found %s %s", name, ref.APIVersion, ref.Kind)
	}
	cm := &corev1.ConfigMap{}
	key := client.ObjectKey{Namespace: v1beta1constants.GardenNamespace, Name: ref.Name}
	if err := s.client.Get(ctx, key, cm); err != nil {
		return nil, fmt.Errorf("failed to get ConfigMap %s referenced by cidrRef %q: %w", key, name, err)
	}
	return cm, nil
}

// findResourceRef returns the reference that is declared under the given name in spec.resources, or nil if there is none.
func findResourceRef(resources []gardencorev1beta1.NamedResourceReference, name string) *autoscalingv1.CrossVersionObjectReference {
	for i := range resources {
		if resources[i].Name == name {
			return &resources[i].ResourceRef
		}
	}
	return nil
}

// resolveCIDRRefs reads the CIDRs of all ConfigMaps referenced by rule.CIDRRefs and appends them to rule.Cidrs. The
// merged list is normalized (invalid entries removed, duplicates removed, subnets of broader CIDRs collapsed).
func resolveCIDRRefs(ctx context.Context, rule *envoyfilters.ACLRule, source cidrRefSource) error {
	for _, ref := range rule.CIDRRefs {
		cm, err := source.ConfigMap(ctx, ref.Name)
		if err != nil {
			return err
		}
		cidrs, err := cidrsOf(cm)
		if err != nil {
			return err
		}
		rule.Cidrs = append(rule.Cidrs, cidrs...)
	}
	if len(rule.CIDRRefs) > 0 {
		rule.Cidrs = helper.NormalizeCIDRs(rule.Cidrs)
	}
	return nil
}

// cidrsOf parses the YAML list of CIDRs of the ConfigMap. A ConfigMap without the key contributes no CIDRs.
func cidrsOf(cm *corev1.ConfigMap) ([]string, error) {
	raw, ok := cm.Data[cidrRefsKey]
	if !ok {
		return nil, nil
	}
	var cidrs []string
	if err := k8syaml.Unmarshal([]byte(raw), &cidrs); err != nil {
		return nil, fmt.Errorf("failed to parse cidrs from ConfigMap %s/%s: %w", cm.Namespace, cm.Name, err)
	}
	return cidrs, nil
}

// resolveGardenCIDRRefs resolves the cidrRefs in the common rule and in the Gateway rules of the Garden spec.
//
// A missing or unreadable ConfigMap fails the reconciliation, so that the previously applied ACLs stay in place
// instead of being replaced by a partial allow- or deny-list.
//
// There is one exception: while no ACLs have been applied yet, missing ConfigMaps are ignored and the rules are
// applied with their inline CIDRs only. Otherwise a Garden created together with its ConfigMaps would have to wait
// for them, although the Garden's reconciliation waits for this extension. The ConfigMap watch triggers a new
// reconciliation once the ConfigMaps exist.
func (a *actuator) resolveGardenCIDRRefs(
	ctx context.Context,
	log logr.Logger,
	namespace string,
	spec *extensionspec.GardenExtensionSpec,
	resources []gardencorev1beta1.NamedResourceReference,
) error {
	source := gardenCIDRRefSource{client: a.client, resources: resources}
	err := transformRules(spec, func(rule *envoyfilters.ACLRule) (*envoyfilters.ACLRule, error) {
		resolved := *rule
		resolved.Cidrs = slices.Clone(rule.Cidrs)
		return &resolved, resolveCIDRRefs(ctx, &resolved, source)
	})
	if err == nil || !apierrors.IsNotFound(err) {
		return err
	}

	applied, existsErr := a.managedResourceExists(ctx, namespace, ResourceNameGarden)
	if existsErr != nil {
		return existsErr
	}
	if applied {
		return err
	}
	if fallbackErr := transformRules(spec, withoutCIDRRefs); fallbackErr != nil {
		return fmt.Errorf("%w (and no fallback to the inline CIDRs is possible: %v)", err, fallbackErr)
	}
	log.Info("Referenced ConfigMaps are missing and no ACLs have been applied yet, applying the inline CIDRs only",
		"reason", err.Error())
	return nil
}

// withoutCIDRRefs returns a copy of the rule without cidrRefs. It fails if no inline CIDRs are left, as the rule
// would then protect nothing or everything.
func withoutCIDRRefs(rule *envoyfilters.ACLRule) (*envoyfilters.ACLRule, error) {
	if len(rule.Cidrs) == 0 {
		return nil, fmt.Errorf("the rule has no inline CIDRs")
	}
	stripped := *rule
	stripped.CIDRRefs = nil
	return &stripped, nil
}

// transformRules replaces the common rule and the Gateway rules of the spec by the result of transform. Rules that
// are not set are skipped. The spec is only changed if the transformation succeeds for all rules.
func transformRules(
	spec *extensionspec.GardenExtensionSpec,
	transform func(*envoyfilters.ACLRule) (*envoyfilters.ACLRule, error),
) error {
	var (
		rule         = spec.Rule
		gatewayRules = slices.Clone(spec.GatewayRules)
		err          error
	)
	if rule != nil {
		if rule, err = transform(rule); err != nil {
			return err
		}
	}
	for i := range gatewayRules {
		if gatewayRules[i].Rule == nil {
			continue
		}
		if gatewayRules[i].Rule, err = transform(gatewayRules[i].Rule); err != nil {
			return fmt.Errorf("gateway %s: %w", gatewayRules[i].Name, err)
		}
	}

	spec.Rule = rule
	spec.GatewayRules = gatewayRules
	return nil
}
