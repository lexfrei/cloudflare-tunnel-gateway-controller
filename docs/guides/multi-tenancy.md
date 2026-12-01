# Multi-Tenancy

This guide describes how to run multiple tenants (teams, namespaces) behind one controller installation, what each isolation layer guarantees, and where the boundaries are.

## The isolation model at a glance

| Threat | Fail-fast layer | Authoritative layer |
| --- | --- | --- |
| A tenant claims another tenant's hostname | `ValidatingAdmissionPolicy` rejects the route, Gateway or ListenerSet write at admission | The controller refuses the route or listener, programs nothing for it, and a refused listener owns no host |
| A route is silently shadowed by a higher-precedence route | `cf.k8s.lex.la/RouteShadowed` condition + Warning Event | With hostname ownership enforced, route and listener hostnames stay inside each namespace's suffix, so tenants whose suffixes do not overlap cannot shadow each other |
| Tenant listeners escape operator control | `allowedListeners` / `allowedRoutes` admission status | The same filters are enforced in the data path (merge view) |
| Tenants share one process and one tunnel | Listener scoping (this page) | A dedicated proxy and tunnel per Gateway — see [Per-Gateway Isolation](per-gateway-isolation.md) |
| A tenant claims another tenant's Cloudflare Tunnel | None: a connector token is unverified, so this is caught at reconcile, not admission | The Gateway is refused, its routes are programmed nowhere, and its data plane is not rendered — see [Per-Gateway Isolation](per-gateway-isolation.md) |
| A tenant multiplies dedicated data planes | None: a Gateway is a valid object however many a namespace already has | Past `maxDataPlanesPerNamespace` the newest Gateways are refused and no plane is rendered for them — see [Per-Gateway Isolation](per-gateway-isolation.md) |

Every protection ships as two independent layers by design: if one layer is bypassed (`admissionPolicy: false`, a deleted policy, a write path admission does not gate), the other still holds.

## The hostname-capture problem

The Gateway API defines no route-to-route hostname ownership. When one listener with no hostname pin allows routes from all namespaces, any namespace can create an `HTTPRoute` claiming any hostname — including one another team already serves. Route precedence (oldest `creationTimestamp` wins, then alphabetical `{namespace}/{name}`) then decides who receives the traffic, silently.

The spec-aligned answer is scoping listeners per tenant; the sections below layer enforcement on top.

## Canonical pattern: per-tenant listeners

Pin each tenant to its hostname suffix with a dedicated listener and restrict which namespaces may bind to it:

```yaml
apiVersion: gateway.networking.k8s.io/v1
kind: Gateway
metadata:
  name: shared-gateway
  namespace: cloudflare-tunnel-system
spec:
  gatewayClassName: cloudflare-tunnel
  listeners:
    - name: team-a
      port: 443
      protocol: HTTPS
      hostname: "*.team-a.example.com"
      allowedRoutes:
        namespaces:
          from: Selector
          selector:
            matchLabels:
              tenant: team-a
    - name: team-b
      port: 443
      protocol: HTTPS
      hostname: "*.team-b.example.com"
      allowedRoutes:
        namespaces:
          from: Selector
          selector:
            matchLabels:
              tenant: team-b
```

The controller enforces listener-to-route hostname intersection, so a route in a `tenant: team-a` namespace cannot serve `app.team-b.example.com` through the `team-a` listener. Avoid the permissive combination — a single unpinned listener with `allowedRoutes.namespaces.from: All` — unless every namespace is equally trusted. The controller surfaces that exact combination on the listener as a `cf.k8s.lex.la/PermissiveHostname=True` advisory condition (reason `UnpinnedHostnameAllowsAllNamespaces`), so the capture surface is visible in `kubectl describe gateway`, not just flagged here. The listener stays `Accepted` (the combination is legal); pin its hostname or scope `allowedRoutes` and the condition clears.

## Tenant self-service with ListenerSet

Instead of the platform team editing the Gateway for every tenant, delegate listener management via [ListenerSet](../gateway-api/listenerset.md): the Gateway opts in with `allowedListeners.namespaces.from: Selector`, and each tenant owns a `ListenerSet` (its hostnames, its own TLS certificate references) in its namespace. Conflicting listeners are rejected with `Conflicted=True` following GEP-1713 precedence (Gateway listeners first, then oldest `creationTimestamp`, then `{namespace}/{name}`).

A tenant-authored ListenerSet entry is the highest-risk place for the hostname-capture combination, since the entry author may be untrusted. The controller raises the same `cf.k8s.lex.la/PermissiveHostname=True` advisory on a ListenerSet entry that combines `allowedRoutes.namespaces.from: All` with no hostname pin, exactly as it does for a Gateway-owned listener.

Note the TLS boundary: per-ListenerSet TLS certificate references are validated for status (`ResolvedRefs`, including ReferenceGrant for cross-namespace refs) but never served — TLS terminates at the Cloudflare edge with Cloudflare's certificates. Parent listener secrets are never readable through a child ListenerSet.

## Enforcing hostname ownership

The `hostnameOwnershipPolicy` Helm value binds each namespace to ONE allowed hostname suffix via a namespace label and enforces it twice, for route hostnames and for listener hostnames:

```yaml
# values.yaml
hostnameOwnershipPolicy:
  enabled: true
  labelKey: cf.k8s.lex.la/hostname-suffix
  namespaceSelector:
    matchLabels:
      tenancy: enforced
```

```yaml
apiVersion: v1
kind: Namespace
metadata:
  name: team-a
  labels:
    tenancy: enforced
    cf.k8s.lex.la/hostname-suffix: team-a.example.com
```

With this in place:

1. **Admission layer**: one `ValidatingAdmissionPolicy` denies `HTTPRoute`/`GRPCRoute` writes whose hostnames fall outside the namespace suffix, and a second denies `Gateway`/`ListenerSet` writes whose listener hostnames do. Setting `hostnameOwnershipPolicy.admissionPolicy: false` skips this layer, for example on a cluster where other Gateway implementations' objects live in the policed namespaces.
2. **Controller layer**: independent of admission, the controller rejects violating routes at binding time (`Accepted=False`, reason `HostnameNotPermitted`) and never programs them into the proxy config or the Cloudflare ingress document. A Gateway listener or ListenerSet entry whose hostname falls outside the suffix of its own namespace is `Accepted=False` with the same reason, or with the conflict reason when it also loses a conflict to an earlier listener, and `Programmed=False` with reason `Invalid`: it admits no route and owns no host for [listener isolation](../gateway-api/limitations.md#listener-isolation), so the Gateway's other listeners keep the hosts they match.

A listener hostname is judged by the namespace of the object that declares it: a Gateway's listeners by the Gateway's namespace, a ListenerSet's entries by the ListenerSet's namespace, also when that is the Gateway's namespace. A listener without a hostname is not judged: it takes only the hosts no other listener of its Gateway matches, and the routes behind it are bounded by the route rule.

Both layers are fail-closed within the policed scope:

- A policed namespace without the suffix label cannot program any route, and none of its listeners may set a hostname.
- A route without explicit `spec.hostnames` is rejected — an empty list would inherit the listener hostname, which is exactly the capture vector.
- `evil<suffix>` does not pass: a hostname must equal the suffix or be a subdomain of it (`.`-boundary).

Model constraints: label values cannot contain `*` or `,` and cap at 63 characters (hostnames go to 253 — a longer suffix is not expressible as a label value), so each namespace gets exactly one suffix; uppercase in the label value is normalized. An empty `namespaceSelector` polices every namespace — fail-closed everywhere, including system namespaces — so scope it deliberately (a marker label as above, or `matchExpressions` excluding `kube-system` and the controller namespace).

!!! danger "The suffix lives in a Namespace label — withhold Namespace write from tenants"
    The allowed hostname suffix is the namespace's own label value. A tenant who can patch labels on their own Namespace can rewrite that suffix and authorize any hostname — the entire ownership boundary collapses. This policy assumes tenants cannot write their Namespace object: grant `update`/`patch` on `namespaces` (and the suffix label specifically) to cluster operators only, never to tenant ServiceAccounts. The same applies to who may set the suffix label at namespace-creation time.

!!! warning "Scope difference between the two layers"
    The admission policies match **every** `HTTPRoute`/`GRPCRoute`, `Gateway` and `ListenerSet` written in a policed namespace, regardless of which Gateway implementation it belongs to — admission cannot resolve parentRefs or GatewayClasses. The controller layer polices only routes and listeners of THIS controller's Gateways. On a cluster running multiple Gateway API implementations (Istio, Envoy Gateway, …), enabling the admission layer will also constrain the routes, Gateways and ListenerSets meant for those implementations; scope `namespaceSelector` to namespaces that only use this controller, or run with `admissionPolicy: false` and rely on the controller layer alone.

## Detecting collisions

Same-hostname routes merge legally per the Gateway API, so a collision is not an error — but it should never be invisible. When a route's `(hostname, match)` pair is exactly claimed by a higher-precedence route, the losing route carries a dedicated condition (its `Accepted` stays `True`):

```text
$ kubectl get httproute capture-attempt -o yaml
...
  conditions:
    - type: cf.k8s.lex.la/RouteShadowed
      status: "True"
      reason: HostnameMatchShadowed
      message: 'rule 0 match (host "app.team-a.example.com", ...) is shadowed by
        HTTPRoute team-a/app rule 0 (older creationTimestamp); ...'
```

A Warning Event with reason `RouteShadowed` mirrors the condition for `kubectl events` and event-driven alerting. The condition clears automatically when the collision is resolved.

!!! warning "Shadow detection is exact-match only"
    The condition fires when one route's `(hostname, match)` pair is **exactly** claimed by a higher-precedence route on a port and scheme both routes are reached on; a route that loses on one of its listeners' ports is reported even while it still serves another, and the message names the port. It does NOT detect overlapping-but-non-identical hostnames: a route on `*.example.com` and a route on `*.app.example.com` both legally match `x.app.example.com`, but neither pair is identical, so no `RouteShadowed` condition is raised even though the request resolution is ambiguous between them. Wildcard overlap across tenants is therefore invisible to this signal — enforce hostname ownership (`hostnameOwnershipPolicy`) to keep a tenant's wildcards inside its own suffix instead of relying on collision detection to catch the overlap after the fact.

## The shared-plane boundary

Everything above is admission- and control-plane-level isolation: all tenants still share one proxy process and one Cloudflare Tunnel. That means shared fate (a crash or overload affects everyone), a shared edge identity, and no per-tenant traffic accounting at the tunnel level.

For hard isolation, opt a Gateway into a dedicated data plane — its own proxy Deployment and its own tunnel — via `Gateway.spec.infrastructure.parametersRef`. See [Per-Gateway Isolation](per-gateway-isolation.md).

## Per-tenant observability

The proxy exposes request-level Prometheus metrics labelled by matched hostname pattern (bounded cardinality — never the raw client Host), so per-tenant request rates, latencies, and error classes are visible on the shared plane too. See [Metrics & Alerting](../operations/metrics.md).

## Checklist

| Step | Mechanism |
| --- | --- |
| Pin listeners per tenant | `listener.hostname` + `allowedRoutes: Selector` |
| Delegate listener self-service | `allowedListeners: Selector` + tenant `ListenerSet` |
| Enforce hostname ownership twice | `hostnameOwnershipPolicy.enabled: true` + namespace labels |
| Watch for collisions | `cf.k8s.lex.la/RouteShadowed` condition / `RouteShadowed` Events |
| Hard-isolate critical tenants | [Per-Gateway data plane](per-gateway-isolation.md) |
