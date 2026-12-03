# Shoot observability components

![Ingress grouping and EnvoyFilter creation](ingress-chain.svg)

Shoot observability components (`plutono`, `prometheus`, `vali`/`victoria-logs`) are exposed via Istio Gateway resources in the shoot namespace on the seed. Each Gateway selects an istio-ingressgateway workload and declares one or more hostnames on the seed ingress domain (e.g. `plutono-shoot--project--name.ingress.seed.example.com`).

Istio translates each Gateway hostname into a separate filter chain in the ingressgateway with an exact `server_names` match on that hostname. Because Istio's `filterChain.sni` field only supports exact matching (no wildcards or suffix matches), the ACL extension must emit one `configPatch` per hostname rather than a single wildcard patch.

## How the extension builds the EnvoyFilters

At reconcile time, `findIngressGatewayGroups` lists all Istio Gateway resources in the shoot namespace and:

1. Groups them by their `spec.selector` (which determines which ingressgateway Deployment — and therefore which istio namespace — they target).
2. For each selector group, collects the first host per server entry that ends with `.<seedIngressDomain>` (one host per server entry avoids duplicate RBAC filters on the same filter chain).
3. Resolves each selector to its istio namespace by listing Deployments cluster-wide with matching labels (expects exactly one result).
4. Returns one `ingressGroup` per distinct selector, sorted by selector key for stable ordering across reconciles.

One `acl-ingress-<shootName>-<index>` EnvoyFilter is created per group, placed in the resolved istio namespace. Each filter contains one `configPatch` per hostname in the group, using an exact SNI match.

The resulting filter chain in envoy looks like this for a single shoot:

```
{
  "filter_chains": [
    {
      "filter_chain_match": {
        "server_names": [
          "plutono-shoot--project--name.ingress.seed.example.com"
        ]
      },
      "filters": [
        {
          "name": "acl-ingress",
          "typed_config": {
            "@type": "type.googleapis.com/envoy.extensions.filters.network.rbac.v3.RBAC",
            "rules": {
              "policies": {
                "acl-ingress": {
                  "permissions": [{ "any": true }],
                  "principals": [
                    { "remote_ip": { "address_prefix": "1.2.3.4", "prefix_len": 32 } }
                  ]
                }
              }
            },
            "stat_prefix": "envoyrbac"
          }
        }
      ]
    },
    {
      "filter_chain_match": {
        "server_names": [
          "prometheus-shoot--project--name.ingress.seed.example.com"
        ]
      },
      "filters": [ ... ]
    }
  ]
}
```

Each shoot gets its own dedicated filter chain per hostname. There is no cross-shoot filtering needed: because each filter chain matches exactly one hostname, traffic for `shoot-a` can never reach the filter chain for `shoot-b`.

## Non-HA shoots

On non-HA seeds, the kube-apiserver Gateway uses a zonal selector (e.g. `istio: ingressgateway-zone0`) while observability Gateways use a non-zonal selector (e.g. `istio: ingressgateway`). These resolve to different istio namespaces and therefore require separate EnvoyFilters with different `workloadSelector` values. `findIngressGatewayGroups` handles this by grouping on the full selector map, so each distinct selector produces its own `ingressGroup` and its own numbered `acl-ingress-*` EnvoyFilter.
