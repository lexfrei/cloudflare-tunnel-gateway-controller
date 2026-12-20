# HTTPRoute

HTTPRoute is the primary resource for configuring HTTP routing through Cloudflare Tunnel.

## Feature Support

All matching and filter behavior is performed by the in-process L7 proxy that the chart deploys alongside the controller.

| Feature | Supported | Notes |
| --- | --- | --- |
| Hostname matching | ✅ | Wildcard `*` supported |
| Path matching (Prefix, Exact, RegularExpression) | ✅ | RE2 syntax for regex |
| Header matching | ✅ | Exact and RegularExpression |
| Query parameter matching | ✅ | Exact and RegularExpression |
| HTTP method matching | ✅ | All HTTP methods |
| Weighted traffic splitting | ✅ | True traffic distribution across backends |
| RequestHeaderModifier filter | ✅ | Of `set` or `add` entries whose names differ only in case, the first is used |
| ResponseHeaderModifier filter | ✅ | Of `set` or `add` entries whose names differ only in case, the first is used |
| RequestRedirect filter | ✅ | A `ReplacePrefixMatch` path is built the same way as in URLRewrite |
| URLRewrite filter | ✅ | Replaces the matched prefix and leaves the remaining segments unchanged |
| Filters on a `backendRef` | ✅ | Applied only to requests sent to that backend, after the rule's filters; a URLRewrite on one weighted backend leaves the others unchanged |
| RequestMirror filter | ✅ | |
| ExternalAuth filter | ✅ | Rule filters only, `HTTP` protocol, `forwardBody` up to 64 KiB; Experimental channel. See [External Authorization](../guides/external-auth.md) |
| Per-route timeouts | ✅ | |
| Retries | ✅ | Needs Gateway API CRDs v1.7.0 or newer, or the Experimental channel; see [Retries](limitations.md#retries) |
| Cross-namespace routing | ✅ | Via ReferenceGrant |
| ExternalName service backends | ✅ | |

## Basic Example

```yaml
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata:
  name: my-app
  namespace: default
spec:
  parentRefs:
    - name: cloudflare-tunnel
      namespace: cloudflare-tunnel-system
  hostnames:
    - app.example.com
  rules:
    - matches:
        - path:
            type: PathPrefix
            value: /
      backendRefs:
        - name: my-service
          port: 80
```

## Path-Based Routing

Route different paths to different services:

```yaml
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata:
  name: api-routes
spec:
  parentRefs:
    - name: cloudflare-tunnel
      namespace: cloudflare-tunnel-system
  hostnames:
    - api.example.com
  rules:
    # Exact match takes priority
    - matches:
        - path:
            type: Exact
            value: /health
      backendRefs:
        - name: health-service
          port: 8080
    # Prefix match for API v1
    - matches:
        - path:
            type: PathPrefix
            value: /v1
      backendRefs:
        - name: api-v1
          port: 8080
    # Prefix match for API v2
    - matches:
        - path:
            type: PathPrefix
            value: /v2
      backendRefs:
        - name: api-v2
          port: 8080
```

### Path Match Types

| Type | Description | Notes |
| --- | --- | --- |
| `PathPrefix` | Matches paths starting with value, element by element | A trailing `/` on the value is ignored: `/abc` and `/abc/` both match `/abc`, `/abc/` and `/abc/def`, and neither matches `/abcd`. Being the same prefix, `/abc` and `/abc/` tie on path length, so the remaining precedence rules decide between them |
| `Exact` | Matches exact path only | |
| `RegularExpression` | Matches path against regex pattern (RE2) | |

Every request path is first brought to its canonical form as defined by RFC 3986: percent-encoded unreserved characters are decoded, the remaining escapes are upper-cased, and `.` and `..` segments are resolved. Repeated slashes are kept. Matching, the URLRewrite and RequestRedirect filters, and the backend all work on that one path.

`PathPrefix` and `Exact` compare the path with its escapes decoded, except an encoded slash (`%2F`) and an encoded `%` (`%25`). A request for `/users/%40me` matches `/users/@me`, a value such as `/caf%C3%A9` matches whichever hex case the client sends, and an encoded slash is part of its segment rather than a separator, so `/a%2Fb` does not match the prefix `/a`. `RegularExpression` matches the fully decoded path. A `ReplaceFullPath` or `ReplacePrefixMatch` value is an escaped path, and the rest of the path reaches the backend in its canonical form.

The controller compiles every match before programming a route. A rule it cannot compile is dropped, and the route that carries it reports `PartiallyInvalid=True` naming the rule and the compile error, or `Accepted=False` with reason `UnsupportedValue` when no rule of that route compiles. Routes on the same data plane keep their configuration either way, which is the point: the pattern belongs to whoever wrote it.

A dropped rule is not a rule failing closed. Requests it would have matched fall through to whatever matches next, which may be a lower-precedence rule on another route in another namespace. That differs from the unsupported-filter handling, which serves HTTP 500, and it has to: there is no way to fail closed on a match that cannot be evaluated.

## Multiple Hostnames

Route multiple hostnames to the same service:

```yaml
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata:
  name: multi-host
spec:
  parentRefs:
    - name: cloudflare-tunnel
      namespace: cloudflare-tunnel-system
  hostnames:
    - app.example.com
    - www.example.com
    - "*.staging.example.com"
  rules:
    - backendRefs:
        - name: web-app
          port: 80
```

!!! warning "Wildcard SSL"

    Multi-level subdomains like `*.staging.example.com` require [Advanced Certificate Manager](https://developers.cloudflare.com/ssl/edge-certificates/advanced-certificate-manager/) for SSL certificates.

### Routes Sharing a Hostname

A route serves only the hostnames it shares with its listener, so routes that declare different hostnames can end up serving the same one. When they do, the route that declared the more specific hostname wins before path, method, header, query or creation time are compared: on a listener for `api.example.com`, a route declaring `api.example.com` wins over one declaring `*.example.com`, even when it is newer and its path is shorter. A route that declares no hostnames ranks below both. A request the winning route does not match goes to the next route. The full order is in [Route Conflict Resolution](limitations.md#route-conflict-resolution).

## Backend Selection with Weights

When multiple backends are specified, traffic is split across them in proportion to their weights:

```yaml
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata:
  name: weighted-backend
spec:
  parentRefs:
    - name: cloudflare-tunnel
      namespace: cloudflare-tunnel-system
  hostnames:
    - app.example.com
  rules:
    - backendRefs:
        # Traffic is split proportionally by weight
        - name: primary-service
          port: 80
          weight: 80
        - name: fallback-service
          port: 80
          weight: 20
        # ~80% to primary-service, ~20% to fallback-service
```

!!! note "Traffic splitting"

    Weights are used for true percentage-based traffic splitting across backends — the in-process L7 proxy performs the selection at request time.

## Cross-Namespace Routing

Route to services in different namespaces using ReferenceGrant:

```yaml
---
# ReferenceGrant in target namespace
apiVersion: gateway.networking.k8s.io/v1beta1
kind: ReferenceGrant
metadata:
  name: allow-app-to-backend
  namespace: backend-namespace
spec:
  from:
    - group: gateway.networking.k8s.io
      kind: HTTPRoute
      namespace: app-namespace
  to:
    - group: ""
      kind: Service
---
# HTTPRoute in source namespace
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata:
  name: cross-ns-route
  namespace: app-namespace
spec:
  parentRefs:
    - name: cloudflare-tunnel
      namespace: cloudflare-tunnel-system
  hostnames:
    - myapp.example.com
  rules:
    - backendRefs:
        - name: backend-service
          namespace: backend-namespace
          port: 8080
```

See [ReferenceGrant](referencegrant.md) for more details.

## ExternalName Service Backends

Route traffic to external services using Kubernetes ExternalName Services:

```yaml
---
# ExternalName Service pointing to external API
apiVersion: v1
kind: Service
metadata:
  name: external-api
  namespace: default
spec:
  type: ExternalName
  externalName: api.external.com
---
# HTTPRoute using ExternalName Service
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata:
  name: external-route
  namespace: default
spec:
  parentRefs:
    - name: cloudflare-tunnel
      namespace: cloudflare-tunnel-system
  hostnames:
    - myapp.example.com
  rules:
    - matches:
        - path:
            type: PathPrefix
            value: /external
      backendRefs:
        - name: external-api
          port: 443
```

The controller resolves ExternalName Services and routes traffic directly to the external hostname (`api.external.com:443` in this example).

!!! note "Port and Scheme"

    The scheme (`http` or `https`) is determined by the port: port 443 uses HTTPS, all other ports use HTTP.

## External-DNS Integration

Add annotations for automatic DNS record creation:

```yaml
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata:
  name: with-dns
  annotations:
    external-dns.alpha.kubernetes.io/cloudflare-proxied: "true"
spec:
  parentRefs:
    - name: cloudflare-tunnel
      namespace: cloudflare-tunnel-system
  hostnames:
    - auto-dns.example.com
  rules:
    - backendRefs:
        - name: my-service
          port: 80
```

See [External-DNS Integration](../guides/external-dns.md) for setup.

## Listener Section Matching

Target specific Gateway listeners using `sectionName`:

```yaml
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata:
  name: specific-listener
spec:
  parentRefs:
    - name: cloudflare-tunnel
      namespace: cloudflare-tunnel-system
      sectionName: http  # Match listener name
  hostnames:
    - app.example.com
  rules:
    - backendRefs:
        - name: my-service
          port: 80
```

## Checking Route Status

Verify that the route is accepted:

```bash
kubectl get httproute my-app --output jsonpath='{.status.parents[*].conditions}'
```

Expected output includes `"type":"Accepted","status":"True"`.

### Common Status Conditions

| Condition | Meaning |
|-----------|---------|
| `Accepted: True` | Route is accepted and programmed in the in-process proxy (L7 routing happens in-cluster, not at the Cloudflare edge); the tunnel ingress document may lag behind, see [Limitations](limitations.md#the-tunnel-ingress-document-only-feeds-the-dashboard) |
| `Accepted: False` | Route was rejected (check reason) |
| `ResolvedRefs: True` | All backend references resolved |
| `ResolvedRefs: False` | Backend reference failed (missing service or ReferenceGrant) |

## Troubleshooting

### Route Not Accepted

Check controller logs:

```bash
kubectl logs --selector app.kubernetes.io/name=cloudflare-tunnel-gateway-controller \
  --namespace cloudflare-tunnel-system
```

Common causes:

- Gateway not found (wrong name or namespace in parentRefs)
- Cloudflare credentials Secret missing (the one the GatewayClassConfig names)
- Service not found

### Cross-Namespace Reference Denied

Ensure ReferenceGrant exists in the target namespace and allows your route's namespace.

```bash
kubectl get referencegrant --namespace backend-namespace
```
