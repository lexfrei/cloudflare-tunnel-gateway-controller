# GatewayClassConfig

GatewayClassConfig is a cluster-scoped Custom Resource Definition (CRD) that provides tunnel configuration for the controller.

## Overview

The GatewayClassConfig is referenced by a GatewayClass via `spec.parametersRef` and carries the contract the controller needs for Cloudflare API calls:

- Cloudflare API credentials (optional — omit them for [no-API mode](#no-api-mode))
- Tunnel ID
- Optional account ID override

!!! note "Proxy settings live in the chart"
    The proxy-side configuration (tunnel token, replicas, liveness probes) lives in the Helm chart `proxy.*` values, not in the CRD. The in-process L7 proxy is the only data plane. There is no AmneziaWG sidecar; an install coming from v2, which attached one to a controller-managed cloudflared deployment, follows [Upgrading v2 → v3](../upgrading/v2-to-v3.md).

## API Reference

```yaml
apiVersion: cf.k8s.lex.la/v1alpha1
kind: GatewayClassConfig
metadata:
  name: cloudflare-tunnel-config
spec:
  # Required: Cloudflare Tunnel UUID
  tunnelID: "550e8400-e29b-41d4-a716-446655440000"

  # Optional: Cloudflare Account ID (32-character lowercase hex; auto-detected if not specified)
  accountId: "0123456789abcdef0123456789abcdef"

  # Optional: Reference to Secret containing API token
  # (omit for no-API mode — see below)
  cloudflareCredentialsSecretRef:
    name: cloudflare-credentials
    # key: api-token  # Default: "api-token"
```

## Field Reference

### `spec.tunnelID` (required)

The UUID of the Cloudflare Tunnel. You can find this in the Cloudflare Zero Trust dashboard under Networks > Tunnels.

```yaml
spec:
  tunnelID: "550e8400-e29b-41d4-a716-446655440000"
```

### `spec.accountId` (optional)

The Cloudflare account ID. Must be a 32-character lowercase hexadecimal string (the format Cloudflare uses for account IDs); a value that does not match this pattern is rejected at admission time by a CRD-level CEL rule. If not specified, it is read from the `account-id` key in the credentials Secret; if that key is also absent, it is auto-detected from the Cloudflare API when the token has access to a single account. Tokens with access to multiple accounts must set this field (or the `account-id` Secret key) explicitly. Without `cloudflareCredentialsSecretRef` ([no-API mode](#no-api-mode)) the value is ignored.

```yaml
spec:
  accountId: "0123456789abcdef0123456789abcdef"
```

### `spec.allowSharedTunnels` (optional)

Permits a Gateway with a dedicated data plane to serve a Cloudflare Tunnel that another namespace's Gateway — or this GatewayClass itself — already serves. Defaults to `false`.

A connector token that Cloudflare confirms proves access to its tunnel, not a right to the routes another namespace serves on it, and one tunnel's token can end up in two namespaces — handed to both, or copied. Sharing a tunnel merges both parties' routes and pushes the union to both parties' proxies. With this off, a Gateway claiming a tunnel another namespace already serves is refused (`Accepted=False`, reason `InvalidParameters`), none of its routes are programmed, and its data plane is not rendered at all — see the [Per-Gateway Isolation guide](../guides/per-gateway-isolation.md).

The flag waives only that contest: a claim Cloudflare does not confirm is refused either way. Turn it on only where every party on a shared tunnel is trusted to see the others' routes: a single-tenant cluster, or a migration from the shared plane to dedicated ones. The field lives on the cluster-scoped GatewayClassConfig, not on the namespaced `GatewayConfig`, so a tenant cannot grant it to themselves.

```yaml
spec:
  allowSharedTunnels: true
```

### `spec.maxDataPlanesPerNamespace` (optional)

Caps how many Gateways in one namespace may each have a dedicated data plane. Leave it unset for no cap. `0` is rejected rather than accepted as another spelling of unlimited: it is what an operator writes for "no dedicated planes at all", and a field that granted the opposite would fail open.

Every Gateway with a dedicated data plane, through its own `spec.infrastructure.parametersRef` or `spec.perGatewayDataPlanes`, renders a proxy Deployment, a headless Service, a NetworkPolicy and an optional HPA into its own namespace, and registers a connector on its tunnel. Without a cap, a tenant who can create Gateways and `GatewayConfig` objects decides how much of the cluster to consume.

Past the cap the newest Gateways are refused (`Accepted=False`, reason `DataPlaneQuotaExceeded`), no plane is rendered for them, and their routes are programmed nowhere. Ordering is by creation timestamp, so a Gateway created now takes a free slot or is refused and never evicts one already serving. Two things do evict: lowering the cap, and an OLDER Gateway opting in later — see the [Per-Gateway Isolation guide](../guides/per-gateway-isolation.md#capping-data-planes-per-namespace).

Like `allowSharedTunnels`, the field lives on the cluster-scoped GatewayClassConfig so a tenant cannot raise their own cap.

```yaml
spec:
  maxDataPlanesPerNamespace: 5
```

### `spec.restrictPerGatewayEgress` (optional)

Restricts the egress of every dedicated data plane of the class to what the shared plane allows under the chart's `proxy.networkPolicy.egressRestricted`: DNS on port 53, the Cloudflare ranges on TCP 443 and TCP and UDP 7844, and TCP to pods in any namespace. Defaults to `false`, which keeps the ingress-only NetworkPolicy and leaves egress open. `proxy.networkPolicy.egressRestricted` covers the shared plane only. While the shared proxy's egress is restricted, the controller emits one Warning Event with reason `PerGatewayEgressUnrestricted` on the GatewayClass, and logs one line at `warn`, for each class that has a dedicated plane and leaves this field off. The signal is advisory: it changes nothing, it is repeated once after every controller restart and when the field is turned on and then off again, and it is the expected result for a class whose planes are left open on purpose.

The Cloudflare ranges are the chart's `networkPolicy.cloudflareIpRanges`, passed to the controller as `--cloudflare-ip-ranges`. Out-of-cluster backends and authorization services outside those ranges stop being reachable from these planes; see [Proxy Egress Requirements](../reference/security.md#proxy-egress-requirements). Turning the field on while the controller cannot render the policy, because it runs with `--render-network-policy=false`, without Cloudflare ranges, or with a range that is not a CIDR, restricts nothing: the class's dedicated-plane Gateways are refused (`Accepted=False`, reason `InvalidParameters`) with a message naming which of these applies, no new plane is rendered, and a plane already running keeps the NetworkPolicy it had, so one rendered before the field was set stays unrestricted. Check the Gateways' `Accepted` condition after turning the field on.

The field lives on the cluster-scoped GatewayClassConfig so a tenant cannot switch it off. NetworkPolicies are additive, though: a tenant allowed to create NetworkPolicies in its namespace can open egress for its own plane with a policy of its own.

```yaml
spec:
  restrictPerGatewayEgress: true
```

An installation that runs with dedicated data planes disabled (the chart's `perGatewayDataPlanes.enabled=false`) has no plane for the field to restrict. The chart refuses to render a GatewayClassConfig with the field set in that case; on a GatewayClassConfig created outside the chart the field then does nothing.

### `spec.perGatewayDataPlanes` (optional)

Makes a dedicated data plane the default for every Gateway of the class. `defaultGatewayConfigName` names a `GatewayConfig`; a Gateway without its own `spec.infrastructure.parametersRef` is configured as if it referenced the GatewayConfig of that name in its own namespace. Omitted, such Gateways keep the shared data plane.

A Gateway whose namespace has no GatewayConfig of that name is refused (`Accepted=False`, reason `InvalidParameters`) rather than served by the shared plane. A Gateway's own `parametersRef` replaces the default, and the two are never merged. The tunnel comes from the connector token in that GatewayConfig, so the controller creates no tunnels. Tunnel arbitration, `allowSharedTunnels` and `maxDataPlanesPerNamespace` apply to these Gateways as to any other dedicated one. See [A dedicated plane for every Gateway of the class](../guides/per-gateway-isolation.md#a-dedicated-plane-for-every-gateway-of-the-class).

```yaml
spec:
  perGatewayDataPlanes:
    defaultGatewayConfigName: edge-config
```

An installation that runs with dedicated data planes disabled (the chart's `perGatewayDataPlanes.enabled=false`) cannot serve such a class. The chart refuses to render a GatewayClassConfig with `defaultGatewayConfigName` set in that case; on a GatewayClassConfig created outside the chart every Gateway of the class is refused with `Accepted=False`, reason `PerGatewayDataPlanesDisabled`, whether or not its namespace holds the GatewayConfig.

### `spec.cloudflareCredentialsSecretRef` (optional)

Reference to a Kubernetes Secret containing the Cloudflare API token. Omit it to run in [no-API mode](#no-api-mode).

```yaml
spec:
  cloudflareCredentialsSecretRef:
    name: cloudflare-credentials
    # namespace: cloudflare-tunnel-system  # Optional, defaults to the controller namespace
    key: api-token  # Optional, defaults to "api-token"
```

The reference accepts three fields: `name` (required), `namespace` (optional), and `key` (optional). The referenced Secret defaults to the controller's own namespace. To place the Secret in a different namespace, set `cloudflareCredentialsSecretRef.namespace` explicitly:

```yaml
apiVersion: v1
kind: Secret
metadata:
  name: cloudflare-credentials
  namespace: cloudflare-tunnel-system
type: Opaque
stringData:
  api-token: "YOUR_API_TOKEN"
```

## No-API mode

Leave `spec.cloudflareCredentialsSecretRef` unset (with the Helm chart, set `gatewayClassConfig.noAPIMode: true` and leave `gatewayClassConfig.cloudflareCredentialsSecretRef` empty; an empty `name` without the flag fails the render) and the controller makes **no Cloudflare API calls for the shared data plane**. With no `GatewayConfig` credential override anywhere (the common case — see the last bullet), that is no API calls at all: the cluster holds only the tunnel's connector token (`proxy.tunnelTokenSecretRef`), which can run that one tunnel and nothing else, and no account-wide credential ever reaches it.

```yaml
apiVersion: cf.k8s.lex.la/v1alpha1
kind: GatewayClassConfig
metadata:
  name: cloudflare-tunnel-config
spec:
  tunnelID: "550e8400-e29b-41d4-a716-446655440000"
  # no cloudflareCredentialsSecretRef: no-API mode
```

!!! warning "Apply the CRD before dropping the reference on an existing install"

    Helm never updates the `crds/` directory on upgrade, and the installed `GatewayClassConfig` CRD still marks `cloudflareCredentialsSecretRef` as required, so removing the reference fails validation until the new CRD is applied. Apply it first, with `vX.Y.Z` replaced by the chart version you upgrade to, prefixed with `v` (the same command as in [CRD upgrades](../upgrading/index.md#crd-upgrades)):

    ```bash
    VERSION=vX.Y.Z
    kubectl apply \
      --filename "https://raw.githubusercontent.com/lexfrei/cloudflare-tunnel-gateway-controller/${VERSION}/charts/cloudflare-tunnel-gateway-controller/crds/cf.k8s.lex.la_gatewayclassconfigs.yaml" \
      --filename "https://raw.githubusercontent.com/lexfrei/cloudflare-tunnel-gateway-controller/${VERSION}/charts/cloudflare-tunnel-gateway-controller/crds/cf.k8s.lex.la_gatewayconfigs.yaml" \
      --filename "https://raw.githubusercontent.com/lexfrei/cloudflare-tunnel-gateway-controller/${VERSION}/charts/cloudflare-tunnel-gateway-controller/crds/cf.k8s.lex.la_externalbackends.yaml"
    ```

What this changes, and what it does not:

- **Routing is unaffected.** The [in-process L7 proxy](../guides/l7-proxy.md) serves every request from the pushed HTTPRoute/GRPCRoute configuration; the tunnel ingress document the API would be used for only feeds the Cloudflare dashboard. Gateways go `Accepted`/`Programmed`, publish their `<tunnelID>.cfargotunnel.com` address, and routes are matched and filtered exactly as with credentials.
- **The tunnel ingress document is not managed.** Whatever the dashboard shows is whoever owns the tunnel's business — typically the central system that created the tunnel. A Gateway on the shared plane says so in its `Programmed` condition message (`the tunnel ingress document is not managed`); a dedicated Gateway that shares the class tunnel through a `GatewayConfig` credential override does not, although nothing writes the document there either.
- **The account ID is never needed.** `spec.accountId` may stay unset; nothing is auto-detected because nothing is called, and a value set anyway is ignored.
- **Per-Gateway dedicated data planes are refused** (`Accepted=False`, reason `InvalidParameters`) unless their `GatewayConfig` carries its own `cloudflareCredentialsSecretRef`: a dedicated plane's tunnel claim is [verified against Cloudflare](../guides/per-gateway-isolation.md) before its document is written, and with no credential there is nothing to verify with. The shared data plane is unaffected. Note that a plane which does carry an override is **not** covered by the no-API guarantee: its credential sits in its namespace and its tunnel claim is checked against Cloudflare. On its own tunnel the override also writes that tunnel's ingress document. On the class tunnel (`allowSharedTunnels: true`) it is used for the claim check only: the shared plane's group comes first, takes the class configuration, which has no credential, and nothing is written.
- **Switching an existing class to no-API mode freezes its dedicated planes.** A class whose dedicated Gateways inherit the class credential sends them to `InvalidParameters` when the reference goes, and their planes keep running on the last configuration pushed, with no further route updates, until each `GatewayConfig` gets its own `cloudflareCredentialsSecretRef` or the Gateway moves to the shared plane.

Use this when a central authority owns the tunnel, its configuration and DNS, and the cluster should hold no credential that can read or write other tunnels in the account — which also means supplying no `GatewayConfig` credential overrides. The owner should leave a catch-all rule (for example `http_status:404`) in the tunnel's remote configuration — Cloudflare requires one — and need never update it as routes change.

## Proxy configuration

The L7 proxy that terminates the tunnel and applies HTTPRoute filters is configured via Helm chart values, not via the CRD. The minimum required value is:

```yaml
proxy:
  tunnelTokenSecretRef:
    name: cloudflare-tunnel-token
    # key: tunnel-token  # Default
```

Additional knobs (replicas, image, resources, health probes, access log, websocket timeouts, auth token) are documented in the [Helm values reference](helm-values.md).

## GatewayClass Reference

The GatewayClass references the GatewayClassConfig via `parametersRef`:

```yaml
apiVersion: gateway.networking.k8s.io/v1
kind: GatewayClass
metadata:
  name: cloudflare-tunnel
spec:
  controllerName: cf.k8s.lex.la/tunnel-controller
  parametersRef:
    group: cf.k8s.lex.la
    kind: GatewayClassConfig
    name: cloudflare-tunnel-config
```

Leave `parametersRef.namespace` unset. GatewayClassConfig is cluster-scoped, and Gateway API requires the namespace to be unset for a cluster-scoped referent. Since v4.0.0 a GatewayClass reports `Accepted: False` with reason `InvalidParameters` when its `parametersRef` is missing, names a group or kind other than `cf.k8s.lex.la` `GatewayClassConfig`, sets `namespace`, or names a GatewayClassConfig that does not exist. The message says which. While a Gateway uses a class whose ref sets `namespace`, the controller refuses to resolve that ref and programs no routes for any of its Gateways until the field is removed. Creating the missing GatewayClassConfig re-evaluates the class. Earlier releases reported every such class as accepted.

One controller serves one GatewayClassConfig. Several GatewayClasses may name the same `controllerName`, but every one of them that a Gateway uses must carry the same `parametersRef`; a class without one conflicts with any class that has one. A class no Gateway uses is ignored while some Gateway uses another; with no Gateway on any class, route sync stays stopped until the classes agree, and the class tunnel keeps its last document until then. While the classes in use disagree, the controller programs no routes, every Gateway on those classes reports `Accepted: False` with reason `InvalidParameters` and a message naming the classes, so does each of those GatewayClasses and any other class whose Gateways would join the conflict, and no new per-Gateway data plane is rendered. Data planes already running keep the configuration they last received, unless the tunnel rule or the per-namespace cap refuses them, which still removes them; such a Gateway's status reports that refusal rather than the conflict. Their Deployments are frozen too: a `GatewayConfig` edit, an image change or a token rotation reaches a running plane only once the classes agree. Gateways keep the tunnel address in their status, so DNS records published from it stay in place. Delete a GatewayClass you do not use rather than leave it pointing elsewhere. GatewayClass is cluster-scoped, so only the operator can create one, but a Gateway from any namespace that names it puts it back in use and stops route sync for every Gateway.

## Complete Example

```yaml
---
apiVersion: v1
kind: Secret
metadata:
  name: cloudflare-credentials
  namespace: cloudflare-tunnel-system
type: Opaque
stringData:
  api-token: "YOUR_API_TOKEN"
---
apiVersion: v1
kind: Secret
metadata:
  name: cloudflare-tunnel-token
  namespace: cloudflare-tunnel-system
type: Opaque
stringData:
  tunnel-token: "YOUR_TUNNEL_TOKEN"
---
apiVersion: cf.k8s.lex.la/v1alpha1
kind: GatewayClassConfig
metadata:
  name: cloudflare-tunnel-config
spec:
  tunnelID: "550e8400-e29b-41d4-a716-446655440000"
  cloudflareCredentialsSecretRef:
    name: cloudflare-credentials
---
apiVersion: gateway.networking.k8s.io/v1
kind: GatewayClass
metadata:
  name: cloudflare-tunnel
spec:
  controllerName: cf.k8s.lex.la/tunnel-controller
  parametersRef:
    group: cf.k8s.lex.la
    kind: GatewayClassConfig
    name: cloudflare-tunnel-config
---
apiVersion: gateway.networking.k8s.io/v1
kind: Gateway
metadata:
  name: cloudflare-tunnel
  namespace: cloudflare-tunnel-system
spec:
  gatewayClassName: cloudflare-tunnel
  listeners:
    - name: https
      protocol: HTTPS
      port: 443
```

## Configuration Resolution

The controller resolves configuration in the following order:

```mermaid
flowchart LR
    subgraph Kubernetes
        GCC[GatewayClassConfig]
        SEC[Secrets]
    end

    subgraph Controller
        RES[ConfigResolver]
        CONFIG[ResolvedConfig]
        CTRL[Controllers]
    end

    GCC --> RES
    SEC --> RES
    RES --> CONFIG
    CONFIG --> CTRL
```

1. GatewayClass references GatewayClassConfig via `parametersRef`
2. Controller reads GatewayClassConfig
3. Controller fetches the referenced credentials Secret (skipped in [no-API mode](#no-api-mode))
4. Controller resolves the account ID: `spec.accountId` first, then the `account-id` key in the credentials Secret, then auto-detection via the Cloudflare API (skipped in [no-API mode](#no-api-mode))
5. Resolved configuration is used by controllers

## Troubleshooting

### Config Not Found

If the controller cannot find the GatewayClassConfig:

```bash
kubectl get gatewayclassconfig cloudflare-tunnel-config
```

Check that the name matches the `parametersRef.name` in GatewayClass. The GatewayClass reports this as `Accepted: False` with reason `InvalidParameters`:

```bash
kubectl get gatewayclass cloudflare-tunnel --output jsonpath='{.status.conditions[?(@.type=="Accepted")]}'
```

### Secret Not Found

If the controller cannot find the referenced Secret:

```bash
kubectl get secret cloudflare-credentials --namespace cloudflare-tunnel-system
```

Ensure the Secret exists in the controller's namespace, or set `cloudflareCredentialsSecretRef.namespace` to the namespace where it actually lives.

### Account ID Detection Failed

If auto-detection fails, specify `accountId` explicitly:

```yaml
spec:
  accountId: "YOUR_ACCOUNT_ID"
```

You can find your account ID in the Cloudflare dashboard URL or via API.
