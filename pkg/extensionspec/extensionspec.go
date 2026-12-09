package extensionspec

import "github.com/stackitcloud/gardener-extension-acl/pkg/envoyfilters"

// ExtensionSpec is the content of the ProviderConfig of the acl extension object
type ExtensionSpec struct {
	// Rule contain the user-defined Access Control Rule
	Rule *envoyfilters.ACLRule `json:"rule"`
	// GatewayRules optionally overrides Rule for named Garden Gateway resources.
	GatewayRules map[string]GatewaySpec `json:"gatewayRules,omitempty"`
}

// GatewaySpec configures a rule override for a Garden Gateway.
type GatewaySpec struct {
	Rule *envoyfilters.ACLRule `json:"rule,omitempty"`
}
