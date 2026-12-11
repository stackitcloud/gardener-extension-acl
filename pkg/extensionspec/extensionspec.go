package extensionspec

import "github.com/stackitcloud/gardener-extension-acl/pkg/envoyfilters"

// ExtensionSpec is the content of the ProviderConfig of the acl extension object of a Shoot.
type ExtensionSpec struct {
	// Rule contain the user-defined Access Control Rule
	Rule *envoyfilters.ACLRule `json:"rule"`
}

// GardenExtensionSpec is the content of the ProviderConfig of the acl extension
// object of the Garden (spec.extensions of the operator's Garden resource).
type GardenExtensionSpec struct {
	// Rule is the Access Control Rule applied to all Garden Gateways that do not
	// have an entry in GatewayRules.
	Rule *envoyfilters.ACLRule `json:"rule,omitempty"`
	// GatewayRules optionally overrides Rule for named Garden Gateway resources.
	GatewayRules []GatewayRule `json:"gatewayRules,omitempty"`
}

// GatewayRule configures the rule of a single Garden Gateway.
type GatewayRule struct {
	// Name is the name of the Gateway resource.
	Name string `json:"name"`
	// Rule replaces the common rule for this Gateway.
	Rule *envoyfilters.ACLRule `json:"rule"`
}
