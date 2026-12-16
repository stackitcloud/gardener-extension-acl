# Gardener ACL Extension

**TL;DR: The Gardener ACL extension allows you to limit the access to shoot
clusters using an allow-list mechanism. Basically, it looks like this:**

```yaml
# in the shoot object
spec:
  extensions:
  - type: acl
    providerConfig:
      rule:
        action: ALLOW
        type: remote_ip
        cidrs:
          - "1.2.3.4/24"
          - "10.250.0.0/16"
          - ...
        # optional: pull additional CIDRs from a referenced ConfigMap
        cidrRefs:
          - name: "shared-cidrs"
```

CIDRs can also be sourced from ConfigMaps via `cidrRefs`. Each entry refers to a resource reference declared in 
`spec.resources` of the same shoot object via the standard [Gardener referenced-resources](https://gardener.cloud/docs/gardener/extensions/referenced-resources/)
mechanism. Gardener resolves the reference and copies the ConfigMap into the
shoot's control-plane namespace on the seed before the extension reconciles.

The referenced ConfigMap must have a `data.cidrs` key containing a YAML list of
CIDR blocks. CIDRs from all referenced ConfigMaps are merged with the inline
`cidrs` list and normalized (duplicates removed, subnets of broader CIDRs
collapsed). At least one inline CIDR or one `cidrRef` must be provided.

Full example:

```yaml
spec:
  extensions:
  - type: acl
    providerConfig:
      rule:
        action: ALLOW
        type: remote_ip
        cidrRefs:
          - name: shared-cidrs

(...)

  resources:
  - name: shared-cidrs          # logical name used in cidrRefs
    resourceRef:
      apiVersion: v1
      kind: ConfigMap
      name: my-cidr-configmap   # the actual ConfigMap in the project namespace of the garden cluster
```

The referenced ConfigMap (e.g. in namespace `garden-myproject`):

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: my-cidr-configmap
  namespace: garden-myproject
data:
  cidrs: |
    - "10.0.0.0/8"
    - "192.168.0.0/16"
```

The extension also supports multiple ingress namespaces, e.g. when using
Gardener `ExposureClasses` or deploying Highly Available Control Planes (see
[ADR03](./docs/adr/03_multiple_istio_namespaces.md) for more information).

Please read on for more information.

## Compatibility

The following lists known compatibility issues of this extension controller with other Gardener features and components.

| ACL Extension | Gardener | Action | Notes |
| ------------- | -------- | ------ |  --- |
| [`< v1.15.0`](https://github.com/stackitcloud/gardener-extension-acl/releases/tag/v1.15.0) | gardenlet featureGate `UseUnifiedHTTPProxyPort` | Older versions of the ACL extension do not create the necessary Envoy filters for the new unified port `8443`. You should update to a newer version of the extension and reconcile all shoots that use it **BEFORE** enabling the feature gate. |       |
| [`<= v1.21.0`](https://github.com/stackitcloud/gardener-extension-acl/releases/tag/v1.21.0) | [Control Plane Migration (CPM)](https://gardener.cloud/docs/gardener/control_plane_migration/) | Older versions of the ACL extensions do not create the necessary `OwnerReference`s for the cleanup of EnvoyFilters after CPM. You should reconcile your shoot cluster once **BEFORE** doing the CPM.| [Manual cleanup in the seed cluster](docs/troubleshoot.md)       |
|               |          |        |       |

----

## Installation

Set your `KUBECONFIG` variable to the Garden cluster.

```sh
kubectl apply -f deploy/extension/base/controller-registration.yaml
```

### Gardener operator and runtime clusters

Alternatively, apply the operator [Extension resource](./example/extension.yaml)
to the **runtime cluster**. Set its chart and image references to a published
version containing runtime-cluster support.

The operator must support `spec.deployment.extension.injectGardenKubeconfigInRuntimeCluster`
(introduced by [gardener/gardener#16002](https://github.com/gardener/gardener/pull/16002)).
The example enables this option so that the operator injects the virtual Garden
kubeconfig, CA data, and renewable token into the runtime controller.

The resource advertises compatibility with both `shoot` and `garden`.
The operator deploys the controller into the runtime cluster when the extension
is enabled for the Garden. It automatically injects the Helm values selecting
Garden-class reconciliation and the runtime priority class. Seed deployments
continue to reconcile Shoot-class extensions.
Runtime controller resources use the name `gardener-extension-acl-runtime` to
avoid cluster-scoped RBAC collisions when the runtime cluster is also a Seed.

Configure the ACL in the operator `Garden` resource:

```yaml
spec:
  extensions:
    - type: acl
      providerConfig:
        rule:
          action: ALLOW
          type: remote_ip
          cidrs:
            - "203.0.113.0/24" # Replace with your trusted client networks.
```

The runtime controller protects **all Istio Gateways in the Garden namespace**
with `rule`, including the virtual Garden Kubernetes API server, the dashboard,
discovery server, and observability endpoints. This also covers Gateways created
after the extension starts reconciling. The API Gateway is required; the
wildcard-certificate API Gateway is protected when present.

Use `gatewayRules`, a list of entries each naming a Gateway, to override the
common rule for that Gateway. For example, to allow a different client range to
the dashboard while other Gateways continue to use `rule`:

```yaml
      providerConfig:
        rule:
          action: ALLOW
          type: remote_ip
          cidrs: ["203.0.113.0/24"]
        gatewayRules:
          - name: gardener-dashboard
            rule:
              action: ALLOW
              type: remote_ip
              cidrs: ["198.51.100.0/24"]
```

Each override replaces `rule` completely and must contain a `rule`. Gateway
names must be unique. A named Gateway does not have to exist yet, so the
desired state can be applied in one step together with the `Garden`: its rule
takes effect once gardener-operator or another component creates the Gateway.
Check the controller logs for names that never match, as a misspelled name
leaves that Gateway on the common `rule`.
`gatewayRules` is only available in the Garden's `providerConfig`; Shoots reject
it, as they only support the single `rule`. Unknown fields in the Garden's
`providerConfig` are rejected.

Runtime Pod/Node CIDRs and `additionalAllowedCidrs` are added to every `ALLOW` rule, while ManagedSeed egress CIDRs are added only to
the API Gateway's `ALLOW` rule. `gatewayRules` require a common `rule` (or a
`defaultRule`); without one, reconciliation fails.

### CIDR lists from ConfigMaps

Like for Shoots, `rule` and the rules in `gatewayRules` accept `cidrRefs` to source
CIDRs from ConfigMaps. The name of a `cidrRef` must be declared in the `Garden`'s
`spec.resources`, which refers to a ConfigMap in the `garden` namespace of the
runtime cluster. Unlike for Shoots, there is no `ref-` copy of the ConfigMap.

```yaml
spec:
  resources:
    - name: office-cidrs
      resourceRef:
        apiVersion: v1
        kind: ConfigMap
        name: acl-office-cidrs   # ConfigMap in the garden namespace of the runtime cluster
  extensions:
    - type: acl
      providerConfig:
        rule:
          action: ALLOW
          type: remote_ip
          cidrRefs:
            - name: office-cidrs
```

The ConfigMap needs a `data.cidrs` key with a YAML list of CIDRs, which is merged
with the inline `cidrs` and normalized. Changes to the ConfigMap and to
`spec.resources` trigger a new reconciliation. Only ConfigMaps are supported.

If a referenced name is not declared or its ConfigMap cannot be read, the
reconciliation fails and the ACLs applied before stay in place, instead of
applying a partial allow- or deny-list.

There is one exception so that a `Garden` can be created together with its
ConfigMaps, as the `Garden`'s reconciliation waits for this extension: while no
ACLs have been applied yet, ConfigMaps that do not exist yet are ignored and the
rules are applied with their inline `cidrs` only. This only works if every rule
has inline `cidrs`; otherwise the reconciliation fails. The ConfigMaps are added
as soon as they are created. Check the controller logs for the fallback, as
clients that are only listed in a ConfigMap are denied (`ALLOW`) or allowed
(`DENY`) until then.

This does not configure Shoot VPN, HTTP proxy or ingress filters in the runtime
cluster or protect the runtime cluster's own API. Ensure the common rule or a
Gateway-specific override allows required monitoring, health-check, and
discovery clients.

Runtime deployment values are configured separately from seed values:

```yaml
# In the operator Extension resource:
spec:
  deployment:
    extension:
      injectGardenKubeconfigInRuntimeCluster: true
      runtimeClusterValues:
        additionalAllowedCidrs:
          - "198.51.100.0/24" # Replace with required infrastructure/client egress networks.
        # Optional fallback for Gardens without a providerConfig rule:
        defaultRule:
          action: ALLOW
          type: remote_ip
          cidrs:
            - "203.0.113.0/24"
```

`spec.deployment.extension.values` still configures the controllers on seeds.
It is **not** inherited by `runtimeClusterValues`; configure runtime image
overrides and defaults there explicitly. A rule in the `Garden` resource takes
precedence over `defaultRule`. If neither a `rule` nor a `defaultRule` is
configured (and no `gatewayRules` are set), the extension does not protect any
Gateways: reconciliation succeeds, and ACLs applied by an earlier configuration
are removed.

To enable the extension using only the operator `Extension` resource, also add
`garden` to the ACL resource entry's `autoEnable` list and configure
`runtimeClusterValues.defaultRule` instead of adding a rule to the `Garden`.

Before enabling an ACL, allow the egress networks of all required Garden API
clients, including gardenlets and external monitoring, to avoid locking them
out. Garden reconciliation automatically includes the runtime cluster's Pod
and Node CIDRs in `ALLOW` rules, so in-cluster clients can continue reaching
the API. Use `additionalAllowedCidrs` for other required egress networks.

For Garden `ALLOW` rules, the runtime controller also discovers egress CIDRs
reported for ManagedSeeds through their associated Shoot status and includes
them in the allow-list. It watches ManagedSeeds and Shoots in the `garden`
namespace of the **virtual Garden cluster** through the kubeconfig injected by
gardener-operator (`GARDEN_KUBECONFIG`, enabled by
`spec.deployment.extension.injectGardenKubeconfigInRuntimeCluster`). The
operator manages the projected kubeconfig and renews its token.

This automatic discovery requires a gardener-operator that supports
`injectGardenKubeconfigInRuntimeCluster`
([gardener/gardener#16002](https://github.com/gardener/gardener/pull/16002)).
With an older operator no kubeconfig is injected, so ManagedSeed egress CIDRs are
not added automatically; add them to `runtimeClusterValues.additionalAllowedCidrs`
instead.

The required read-only Role and RoleBinding in the virtual Garden's `garden`
namespace are deployed by the runtime controller itself as a `ManagedResource`
(`acl-garden-virtual`) that gardener-resource-manager applies to the virtual
Garden; the admission component is not required. They are bound to the
ServiceAccount of the injected kubeconfig, currently `kube-system/extension`.

The operator only injects the kubeconfig once the virtual Garden is available. To
avoid a deadlock, the controller does not fail if the kubeconfig has not been
injected yet or the virtual Garden cache cannot sync, for example because the RBAC
has not been applied yet. It then reconciles without ManagedSeed egress CIDRs and
logs this. As soon as the cache has synced, the ManagedSeed and Shoot watches
trigger a reconciliation that adds them. When first enabling an `ALLOW` rule,
gardenlets of ManagedSeeds might therefore be denied access to the virtual Garden
for a short time; add their egress networks to `additionalAllowedCidrs` if this
is not acceptable.

The operator deploys the runtime controller in `runtime-extension-acl`, separate
from the virtual Garden API Service in `garden`. The controller's pod template
therefore includes the cross-namespace
`networking.resources.gardener.cloud/to-garden-virtual-garden-kube-apiserver-tcp-443=allowed`
label for Gardener's NetworkPolicies.

ManagedSeed Shoots whose infrastructure provider does not
report stable `status.networking.egressCIDRs` cannot be discovered this way;
add those networks, and egress networks for unmanaged Seeds, to
`runtimeClusterValues.additionalAllowedCidrs`.

## Background, Functionality & Limitations

Gardener introduced *Shoot API Server SNI* with [GEP08](https://github.com/gardener/gardener/blob/master/docs/proposals/08-shoot-apiserver-via-sni.md).

Using Istio, Gardener configures a single ingress gateway per seed to proxy
traffic to all API servers on this seed based on some criteria. At it's core,
Istio configures an envoy proxy using a set of
[Kubernetes CRDs](https://istio.io/latest/docs/reference/config/networking/).
We can hook into this mechanism and insert additional configuration, which
further limits the access to a specific cluster.

Broadly speaking, there are two different external traffic flows:

1. Kubernetes API Listener (via SNI name)
2. Apiserver-Proxy / Reversed-VPN Listener

*Please note that this changed with [GEP-30](https://github.com/gardener/gardener/blob/master/docs/proposals/30-apiserver-proxy.md) as the dedicated Kubernetes Service Listener for the apiserver-proxy was removed.*

These ways are described in more detail in the aforementioned GEP. Essentially,
these two ways are all represented by a specific Envoy listener with filters.
The extension needs to hook into each of these filters (and their filter chains)
to implement the desired behavior. Unfortunately, all types of access
require a unique way of handling them, respectively.

1. **SNI Access** - The most straightforward approach. We can deploy one
   additional `EnvoyFilter` per shoot with enabled ACL extension. It contains a
   filter patch that matches on the shoot SNI name and specifies an `ALLOW` rule
   with the provided IPs.
2. **Apiserver-Proxy / VPN Access**

    All apiserver-proxy and VPN traffic routes through a single listener, meaning we can only apply a single `EnvoyFilter`. To make sure this single filter does not accidentally disrupt regular traffic, we bundle two types of policies into one `EnvoyFilter` patch:

      1. **Standard Policies**: Custom rules tailored for every shoot that has the ACL extension enabled.
      2. **An Inverted Policy (Bypass Rule)**: A catch-all fallback rule that explicitly matches and permits traffic for all shoots without the extension enabled.

Because of the second point, we currently see no way of allowing the user to
define multiple rules of different action types (`ALLOW` or `DENY`). Instead, we
only support a single `ALLOW` rule per shoot, which is in our opinion the best
trade-off to efficiently secure Kubernetes API servers.

See [ADR02](./docs/adr/02_envoyfilter_patching.md) for a more in-depth
discussion of the challenges we had.

## Healthchecks

Gardener provides a [Health Check Library](https://gardener.cloud/docs/gardener/extensions/healthcheck-library/)
that we can use to monitor the health of resources that our extension is
responsible for. Example: If the extension controller deploys a Gardener
`ManagedResource`, we can define a health check on the extension that checks for
the health of this `ManagedResource`. This lets the extension reflect the state
of the resources it is responsible for. This is expressed by status conditions
in the extension resource itself (one per health check).

## Generating ControllerRegistration and ControllerDeployment

Extensions are installed on a Gardener cluster by deploying a
`ControllerRegistration` and a `ControllerDeployment` object to the garden
cluster. In this repository, you find an example for both of these resources in
the `deploy/extension/base/controller-registration.yaml` file.

The `ProviderConfig.chart` field contains the entire Helm chart for your
extension as a gzipped and then base64-encoded string. After you altered this
Helm chart in the `charts/gardener-extension-acl` directory, run `make generate` to
re-create this value.

## Tests

To run the test suite, execute:

```bash
make test
```

Place all needed Gardener CRDs in the `upstream-crds` directory, they get
installed automatically in the envtest cluster.

See the [actuator_test.go](pkg/controller/actuator_test.go) for a minimal test
case example.

## Local deployment

Set up a garden [local-setup](https://github.com/gardener/gardener/blob/master/docs/deployment/getting_started_locally.md).

To install the extension with 2 ways:

`make extension-up` this will install the acl-extension into the local gardener environment.

`make extension-dev` this will also install the acl-extension into the local gardener environment but it will rebuild and redeploy if you press any key in the terminal.

### Local debugging

This can only be done with the gardener [local-setup](https://github.com/gardener/gardener/blob/master/docs/deployment/getting_started_locally.md).

After your local gardener is ready you can start the controller

Install extension

```bash
make extension-up
```

Disable reconcile of managed resource

```bash
kubectl annotate managedresource acl-XXXXXX resources.gardener.cloud/ignore="true"
```

Scale down acl-extension:

```bash
kubectl scale deployment -n extension-acl-XXXXXXX --replicas=0 gardener-extension-acl
```

Now you can run the acl-extension locally to debug it.

```bash
make run
```
