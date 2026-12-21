package envoyfilters

import (
	"errors"
	"fmt"
	"net"
	"strings"

	envoy_corev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	envoy_rbacv3 "github.com/envoyproxy/go-control-plane/envoy/config/rbac/v3"
	envoy_routev3 "github.com/envoyproxy/go-control-plane/envoy/config/route/v3"
	envoy_httprbacv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/http/rbac/v3"
	envoy_networkrbacv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/network/rbac/v3"
	envoy_matcherv3 "github.com/envoyproxy/go-control-plane/envoy/type/matcher/v3"
	"github.com/gardener/gardener/extensions/pkg/controller"
	"google.golang.org/protobuf/types/known/wrapperspb"
	istio_networkingv1alpha3 "istio.io/api/networking/v1alpha3"

	"github.com/stackitcloud/gardener-extension-acl/pkg/helper"
)

// Error variables for envoyfilters pkg
var (
	ErrNoHostsGiven = errors.New("no hosts were given, at least one host is needed")
)

// CIDRRef references a Gardener resource reference by its logical name in the
// shoot's spec.resources. Gardener copies the referenced ConfigMap into the
// shoot control-plane namespace on the seed as "ref-<actual-name>".
type CIDRRef struct {
	// Name is the logical name of the resource reference as declared in the
	// shoot's spec.resources list.
	Name string `json:"name"`
}

// ACLRule contains a single ACL rule, consisting of a list of CIDRs, an action
// and a rule type.
type ACLRule struct {
	// Cidrs contains a list of CIDR blocks to which the ACL rule applies
	Cidrs []string `json:"cidrs"`
	// CIDRRefs is an optional list of references to ConfigMaps that contain
	// additional CIDR blocks. The CIDRs from all referenced ConfigMaps are
	// merged with Cidrs before the rule is applied.
	CIDRRefs []CIDRRef `json:"cidrRefs,omitempty"`
	// Action defines if the rule is a DENY or an ALLOW rule
	Action string `json:"action"`
	// Type can either be "source_ip", "direct_remote_ip" or "remote_ip"
	Type string `json:"type"`
}

// IsAllowed returns true if the rule is an ALLOW rule (limit access to the given CIDRs) and false for any other
// action, e.g. a DENY rule. The action is compared case-insensitively, like everywhere else in the extension.
func (r *ACLRule) IsAllowed() bool {
	return strings.EqualFold(r.Action, "allow")
}

func (r *ACLRule) actionProto() (envoy_rbacv3.RBAC_Action, error) {
	switch strings.ToLower(r.Action) {
	case "deny":
		return envoy_rbacv3.RBAC_DENY, nil
	case "allow":
		return envoy_rbacv3.RBAC_ALLOW, nil
	default:
		return -1, fmt.Errorf("unknown action %s", r.Action)
	}
}

// BuildAPIEnvoyFilterSpecForHelmChart assembles EnvoyFilter patches for API server
// networking for every rule in the extension spec.
func BuildAPIEnvoyFilterSpecForHelmChart(
	rule *ACLRule, hosts, alwaysAllowedCIDRs []string, istioLabels map[string]string,
) (*istio_networkingv1alpha3.EnvoyFilter, error) {
	apiConfigPatch, err := createAPIConfigPatchFromRule(rule, hosts, alwaysAllowedCIDRs)
	if err != nil {
		return nil, err
	}
	return &istio_networkingv1alpha3.EnvoyFilter{
		WorkloadSelector: &istio_networkingv1alpha3.WorkloadSelector{
			Labels: istioLabels,
		},
		ConfigPatches: []*istio_networkingv1alpha3.EnvoyFilter_EnvoyConfigObjectPatch{
			apiConfigPatch,
		},
	}, nil
}

// BuildIngressEnvoyFilterSpecForHelmChart assembles EnvoyFilter patches for
// endpoints using the seed ingress domain. ingressHosts is the list of ingress
// hostnames for this shoot (one patch per host, exact SNI match).
func BuildIngressEnvoyFilterSpecForHelmChart(
	rule *ACLRule, ingressHosts, alwaysAllowedCIDRs []string, istioLabels map[string]string,
) (*istio_networkingv1alpha3.EnvoyFilter, error) {
	if len(ingressHosts) == 0 {
		return nil, nil
	}
	patches := make([]*istio_networkingv1alpha3.EnvoyFilter_EnvoyConfigObjectPatch, 0, len(ingressHosts))
	for _, host := range ingressHosts {
		patch, err := createIngressConfigPatchFromRule(rule, host, alwaysAllowedCIDRs)
		if err != nil {
			return nil, err
		}
		patches = append(patches, patch)
	}
	return &istio_networkingv1alpha3.EnvoyFilter{
		WorkloadSelector: &istio_networkingv1alpha3.WorkloadSelector{
			Labels: istioLabels,
		},
		ConfigPatches: patches,
	}, nil
}

// BuildVPNEnvoyFilterSpecForHelmChart assembles EnvoyFilter patches for VPN.
func BuildVPNEnvoyFilterSpecForHelmChart(
	cluster *controller.Cluster, rule *ACLRule, alwaysAllowedCIDRs []string, istioLabels map[string]string,
) (*istio_networkingv1alpha3.EnvoyFilter, error) {
	return buildProxyEnvoyFilterSpecForHelmChart(httpProxyFilterOptions{
		Rule:               rule,
		ShortShootID:       helper.ComputeShortShootID(cluster.Shoot),
		TechnicalShootID:   cluster.Shoot.Status.TechnicalID,
		AlwaysAllowedCIDRs: alwaysAllowedCIDRs,
		IstioLabels:        istioLabels,

		NameSuffix: "-tls-tunnel",
		Header:     "reversed-vpn",
		Port:       8132,
	})
}

// BuildHTTPProxyEnvoyFilterSpecForHelmChart assembles EnvoyFilter patches for the unified HTTP proxy port.
func BuildHTTPProxyEnvoyFilterSpecForHelmChart(
	cluster *controller.Cluster, rule *ACLRule, alwaysAllowedCIDRs []string, istioLabels map[string]string,
) (*istio_networkingv1alpha3.EnvoyFilter, error) {
	return buildProxyEnvoyFilterSpecForHelmChart(httpProxyFilterOptions{
		Rule:               rule,
		ShortShootID:       helper.ComputeShortShootID(cluster.Shoot),
		TechnicalShootID:   cluster.Shoot.Status.TechnicalID,
		AlwaysAllowedCIDRs: alwaysAllowedCIDRs,
		IstioLabels:        istioLabels,

		NameSuffix: "-http-proxy",
		Header:     "X-Gardener-Destination",
		Port:       8443,
	})
}

// createAPIConfigPatchFromRule combines an ACLRule, the first entry  of the
// hosts list and the alwaysAllowedCIDRs into a network filter patch that can be
// applied to the `GATEWAY` network filter chain matching the host.
func createAPIConfigPatchFromRule(
	rule *ACLRule, hosts, alwaysAllowedCIDRs []string,
) (*istio_networkingv1alpha3.EnvoyFilter_EnvoyConfigObjectPatch, error) {
	if len(hosts) == 0 {
		return nil, ErrNoHostsGiven
	}
	rbacName := "acl-api"
	action, err := rule.actionProto()
	if err != nil {
		return nil, err
	}
	principals := ruleCIDRsToPrincipal(rule, action, alwaysAllowedCIDRs)
	principalPatch, err := principalsToPatch(rbacName, action, principals)
	if err != nil {
		return nil, err
	}

	return &istio_networkingv1alpha3.EnvoyFilter_EnvoyConfigObjectPatch{
		ApplyTo: istio_networkingv1alpha3.EnvoyFilter_NETWORK_FILTER,
		Match: &istio_networkingv1alpha3.EnvoyFilter_EnvoyConfigObjectMatch{
			Context: istio_networkingv1alpha3.EnvoyFilter_GATEWAY,
			ObjectTypes: &istio_networkingv1alpha3.EnvoyFilter_EnvoyConfigObjectMatch_Listener{
				Listener: &istio_networkingv1alpha3.EnvoyFilter_ListenerMatch{
					FilterChain: &istio_networkingv1alpha3.EnvoyFilter_ListenerMatch_FilterChainMatch{
						// There is one filter chain per shoot in the SNI listener that has two SNI matches: one for the internal and
						// one for the external shoot domain.
						// We can use either shoot domain to match the filter chain that we want to patch with this EnvoyFilter.
						// The ACL config will apply to traffic going via both the internal and the external API server address.
						// See: https://istio.io/latest/docs/reference/config/networking/envoy-filter/#EnvoyFilter-ListenerMatch-FilterChainMatch
						Sni: hosts[0],
					},
				},
			},
		},
		Patch: principalPatch,
	}, nil
}

func createIngressConfigPatchFromRule(
	rule *ACLRule, host string, alwaysAllowedCIDRs []string,
) (*istio_networkingv1alpha3.EnvoyFilter_EnvoyConfigObjectPatch, error) {
	rbacName := "acl-ingress"
	action, err := rule.actionProto()
	if err != nil {
		return nil, err
	}
	principals := ruleCIDRsToPrincipal(rule, action, alwaysAllowedCIDRs)
	principalPatch, err := principalsToPatch(rbacName, action, principals)
	if err != nil {
		return nil, err
	}

	return &istio_networkingv1alpha3.EnvoyFilter_EnvoyConfigObjectPatch{
		ApplyTo: istio_networkingv1alpha3.EnvoyFilter_NETWORK_FILTER,
		Match: &istio_networkingv1alpha3.EnvoyFilter_EnvoyConfigObjectMatch{
			Context: istio_networkingv1alpha3.EnvoyFilter_GATEWAY,
			ObjectTypes: &istio_networkingv1alpha3.EnvoyFilter_EnvoyConfigObjectMatch_Listener{
				Listener: &istio_networkingv1alpha3.EnvoyFilter_ListenerMatch{
					FilterChain: &istio_networkingv1alpha3.EnvoyFilter_ListenerMatch_FilterChainMatch{
						Sni: host,
					},
				},
			},
		},
		Patch: principalPatch,
	}, nil
}

type httpProxyFilterOptions struct {
	Rule                           *ACLRule
	ShortShootID, TechnicalShootID string
	AlwaysAllowedCIDRs             []string
	IstioLabels                    map[string]string

	NameSuffix string
	Header     string
	Port       uint32
}

func buildProxyEnvoyFilterSpecForHelmChart(p httpProxyFilterOptions) (*istio_networkingv1alpha3.EnvoyFilter, error) {
	rbacName := "acl" + p.NameSuffix
	action, err := p.Rule.actionProto()
	if err != nil {
		return nil, err
	}
	headerMatcher := envoy_routev3.HeaderMatcher{
		Name: p.Header,
		HeaderMatchSpecifier: &envoy_routev3.HeaderMatcher_StringMatch{
			// The actual header value will look something like
			// `outbound|1194||vpn-seed-server.<technical-ID>.svc.cluster.local`.
			// Include dots in the contains matcher as anchors, to always match the entire technical shoot ID.
			// Otherwise, if there was one cluster named `foo` and one named `foo-bar` (in the same project),
			// `foo` would effectively inherit the ACL of `foo-bar`.
			// We don't match with the full header value to allow service names and ports to change while still making sure
			// we catch all traffic targeting this shoot.
			StringMatch: &envoy_matcherv3.StringMatcher{
				MatchPattern: &envoy_matcherv3.StringMatcher_Contains{
					Contains: "." + p.TechnicalShootID + ".",
				},
			},
		},
	}
	policies := map[string]*envoy_rbacv3.Policy{
		p.ShortShootID: {
			Permissions: []*envoy_rbacv3.Permission{
				{
					Rule: &envoy_rbacv3.Permission_Header{
						Header: &headerMatcher,
					},
				},
			},
			Principals: ruleCIDRsToPrincipal(p.Rule, action, p.AlwaysAllowedCIDRs),
		},
	}
	// The listener is shared by all shoots and every RBAC filter in the chain must pass. An ALLOW filter therefore needs
	// the inverse policy to let other shoots' traffic through. A DENY filter only rejects matching requests and lets
	// everything else continue, so it needs no inverse policy.
	if action == envoy_rbacv3.RBAC_ALLOW {
		policies[p.ShortShootID+"-inverse"] = &envoy_rbacv3.Policy{
			Permissions: []*envoy_rbacv3.Permission{
				{
					Rule: &envoy_rbacv3.Permission_NotRule{
						NotRule: &envoy_rbacv3.Permission{
							Rule: &envoy_rbacv3.Permission_Header{
								Header: &headerMatcher,
							},
						},
					},
				},
			},
			Principals: []*envoy_rbacv3.Principal{
				{
					Identifier: &envoy_rbacv3.Principal_RemoteIp{
						RemoteIp: &envoy_corev3.CidrRange{
							AddressPrefix: "0.0.0.0",
							PrefixLen:     wrapperspb.UInt32(0),
						},
					},
				},
				{
					Identifier: &envoy_rbacv3.Principal_RemoteIp{
						RemoteIp: &envoy_corev3.CidrRange{
							AddressPrefix: "::",
							PrefixLen:     wrapperspb.UInt32(0),
						},
					},
				},
			},
		}
	}
	rbacFilter := &envoy_httprbacv3.RBAC{
		RulesStatPrefix: "envoyrbac",
		Rules: &envoy_rbacv3.RBAC{
			Action:   action,
			Policies: policies,
		},
	}
	filterPatch := &filterPatch{
		Name:   rbacName,
		Config: rbacFilter,
	}
	pb, err := filterPatch.AsStructPB()
	if err != nil {
		return nil, err
	}

	configPatch := &istio_networkingv1alpha3.EnvoyFilter_EnvoyConfigObjectPatch{
		ApplyTo: istio_networkingv1alpha3.EnvoyFilter_HTTP_FILTER,
		Match: &istio_networkingv1alpha3.EnvoyFilter_EnvoyConfigObjectMatch{
			Context: istio_networkingv1alpha3.EnvoyFilter_GATEWAY,
			ObjectTypes: &istio_networkingv1alpha3.EnvoyFilter_EnvoyConfigObjectMatch_Listener{
				Listener: &istio_networkingv1alpha3.EnvoyFilter_ListenerMatch{
					Name: fmt.Sprintf("0.0.0.0_%d", p.Port),
				},
			},
		},
		Patch: &istio_networkingv1alpha3.EnvoyFilter_Patch{
			Operation: istio_networkingv1alpha3.EnvoyFilter_Patch_INSERT_FIRST,
			Value:     pb,
		},
	}

	return &istio_networkingv1alpha3.EnvoyFilter{
		WorkloadSelector: &istio_networkingv1alpha3.WorkloadSelector{
			Labels: p.IstioLabels,
		},
		ConfigPatches: []*istio_networkingv1alpha3.EnvoyFilter_EnvoyConfigObjectPatch{
			configPatch,
		},
	}, nil
}

// ruleCIDRsToPrincipal translates a list of strings in the form "0.0.0.0/0"
// into a list of envoy principals. The function checks for the rule action: If
// the action is "ALLOW", the alwaysAllowedCIDRs are appended to the principals
// to guarantee the downstream flow for these CIDRs is not blocked.
func ruleCIDRsToPrincipal(rule *ACLRule, action envoy_rbacv3.RBAC_Action, alwaysAllowedCIDRs []string) []*envoy_rbacv3.Principal {
	principals := []*envoy_rbacv3.Principal{}

	for _, cidr := range rule.Cidrs {
		prefix, length, err := getPrefixAndPrefixLength(cidr)
		if err != nil {
			continue
		}
		cidrRange := envoy_corev3.CidrRange{
			AddressPrefix: prefix,
			PrefixLen:     wrapperspb.UInt32(uint32(length)), //nolint:gosec // G115: Mask.Size() returns 0-128
		}
		p := new(envoy_rbacv3.Principal)
		switch strings.ToLower(rule.Type) {
		case "source_ip":
			//nolint:staticcheck // SA1019 currently still supported in the extension, need to handle deprecation gracefully
			//TODO: remove support for source_ip rule type as it's deprecated in envoy
			p.Identifier = &envoy_rbacv3.Principal_SourceIp{SourceIp: &cidrRange}
		case "remote_ip":
			p.Identifier = &envoy_rbacv3.Principal_RemoteIp{RemoteIp: &cidrRange}
		case "direct_remote_ip":
			p.Identifier = &envoy_rbacv3.Principal_DirectRemoteIp{DirectRemoteIp: &cidrRange}
		default:
			continue
		}
		principals = append(principals, p)
	}

	// if the rule has action "ALLOW" (which means "limit the access to only the
	// specified IPs", we need to insert the node CIDR range to not block
	// cluster-internal communication)
	if action == envoy_rbacv3.RBAC_ALLOW {
		for _, cidr := range alwaysAllowedCIDRs {
			prefix, length, err := getPrefixAndPrefixLength(cidr)
			if err != nil {
				continue
			}
			principals = append(principals, &envoy_rbacv3.Principal{
				Identifier: &envoy_rbacv3.Principal_RemoteIp{
					RemoteIp: &envoy_corev3.CidrRange{
						AddressPrefix: prefix,
						PrefixLen:     wrapperspb.UInt32(uint32(length)), //nolint:gosec // G115: Mask.Size() returns 0-128
					},
				},
			})
		}
	}

	return principals
}

func getPrefixAndPrefixLength(cidr string) (prefix string, prefixLen int, err error) {
	// rule gets validated early in the code
	ip, mask, err := net.ParseCIDR(cidr)
	if err != nil {
		return "", 0, err
	}
	prefixLen, _ = mask.Mask.Size()

	// TODO use ip here or the one from the mask?
	return ip.String(), prefixLen, nil
}

func principalsToPatch(
	rbacName string, ruleAction envoy_rbacv3.RBAC_Action, principals []*envoy_rbacv3.Principal,
) (*istio_networkingv1alpha3.EnvoyFilter_Patch, error) {
	rbacFilter := newRBACFilter(rbacName, ruleAction, principals)
	filterPatch := &filterPatch{
		Name:   rbacName,
		Config: rbacFilter,
	}
	filter, err := filterPatch.AsStructPB()
	if err != nil {
		return nil, err
	}
	return &istio_networkingv1alpha3.EnvoyFilter_Patch{
		Operation: istio_networkingv1alpha3.EnvoyFilter_Patch_INSERT_FIRST,
		Value:     filter,
	}, nil
}

func newRBACFilter(rbacName string, ruleAction envoy_rbacv3.RBAC_Action, principals []*envoy_rbacv3.Principal) *envoy_networkrbacv3.RBAC {
	return &envoy_networkrbacv3.RBAC{
		StatPrefix: "envoyrbac",
		Rules: &envoy_rbacv3.RBAC{
			Action: ruleAction,
			Policies: map[string]*envoy_rbacv3.Policy{
				rbacName: {
					Permissions: []*envoy_rbacv3.Permission{
						{
							Rule: &envoy_rbacv3.Permission_Any{
								Any: true,
							},
						},
					},
					Principals: principals,
				},
			},
		},
	}
}
