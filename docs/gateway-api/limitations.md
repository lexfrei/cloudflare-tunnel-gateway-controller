# Limitations

This document describes the known limitations of the Cloudflare Tunnel Gateway Controller and provides workarounds where applicable.

## Controller Limitations

| Limitation | Description |
|------------|-------------|
| Full sync | Any change triggers full config sync |
| Backend kinds | `Service` (ClusterIP, NodePort, LoadBalancer, ExternalName, and headless `clusterIP: None` — expanded to one backend per ready endpoint), `ServiceImport` (multicluster.x-k8s.io, resolved via `clusterset.local` DNS), and `ExternalBackend` (`cf.k8s.lex.la`, an out-of-cluster HTTP(S) URL). Any other kind → `ResolvedRefs=False, InvalidKind`. |

## Unsupported config is surfaced on resource status

When the controller will not serve a piece of route config exactly as written, it surfaces the decision on the resource's status conditions — not only in a log line — so `kubectl describe httproute` / `grpcroute` shows the problem and the fix. Several shapes are used, chosen per the Gateway API spec:

- **`Accepted=False` / `UnsupportedValue`** — the whole route cannot be served. This fires when every rule of the route is unservable, e.g. each rule carries an unsupported filter type. When every rule is refused for combining `RequestRedirect` with `URLRewrite`, the reason is `IncompatibleFilters` instead.
- **`Accepted=False` / `Pending`** — the route bound to its parent, but the parent refuses to serve it until someone changes a resource: a Gateway claiming a tunnel it does not own, or one whose claim Cloudflare did not confirm, says so on its own `Accepted` condition (`InvalidParameters`); so does a Gateway over its namespace's data-plane quota, a Gateway refused as a whole, a dedicated data plane whose spec does not resolve, and, on every route, an invalid GatewayClassConfig. The spec lists `Pending` only under `Accepted=Unknown`, for a route not reconciled yet. Here the controller has reconciled the route and decided, so `Unknown` would misread as "not looked at yet"; `Pending` stays the reason because the route reason enum has none that names a refusal by the parent. Recorded as SH-78 in the [spec compliance matrix](_spec-audit/00-compliance-matrix.md).
- **`Accepted=Unknown` / `Pending`** — the controller has not yet reconciled the route on this parent and retries on its own: a sync that failed for a reason that says nothing about the configuration (an API server read, say) reports every route this way, a dedicated data plane whose configuration could not be read (an API server error, for example) recovers on a later sync without touching the Gateway's status, and a Gateway whose tunnel claim could not be checked because the Cloudflare API was unreachable, or because the API credential was rejected or could not be read, clears once Cloudflare confirms it. A parent the controller could not evaluate at all is reported the same way when the controller can read that Gateway for status; the controller log names the error, and the sync is retried until the parent can be evaluated. If that Gateway can never be read, for example because the read is permanently Forbidden, the route's previous status entry for that parent stays as it was, possibly `Accepted=True`, and the sync keeps retrying every 15 seconds until the read works.
- **`PartiallyInvalid=True`** (alongside `Accepted=True`) — some rules or backends are dropped while the route still serves the rest. The message starts with the spec-mandated `Dropped Rule` prefix and names the affected rule indices. This covers a single unsupported filter among several rules, an unsupported per-backend filter (only that backend's traffic fraction fails closed), a rule whose `timeouts` value or `retry` policy cannot be used (the rule is dropped rather than served without it), a rule combining `RequestRedirect` with `URLRewrite`, and a match pattern that does not compile (the rule is dropped, since a match that never compiles can serve nothing).
- **`ResolvedRefs=False`** — a backend or object reference cannot be resolved or declares an unsupported app protocol. This covers a missing `Service`, a missing `ServiceImport` (or one that does not export the requested port), a missing `ExternalBackend`, a backend kind outside the supported set (`Reason=InvalidKind`), an unauthorized cross-namespace `backendRef` (`Reason=RefNotPermitted`), plus `appProtocol: https`/`wss` without a `BackendTLSPolicy` (`Reason=UnsupportedProtocol`), a `BackendTLSPolicy` the proxy cannot enforce (`Reason=InvalidBackendTLSPolicy`, see [Fail-closed enforcement](#fail-closed-enforcement)), an unrecognised `appProtocol`, and a dropped `RequestMirror` backendRef. A cross-namespace reference whose `ReferenceGrant`s cannot be read is none of these: the route keeps its previous `ResolvedRefs` condition, the data plane serving the route keeps the config it has and receives no config change until the grants can be read, the controller log names the error, and the sync is retried.
- **Dedicated `cf.k8s.lex.la/` condition** (alongside `Accepted=True`) — a problem that leaves the route valid and bound but unserved, shadowed, or un-isolated, where the Gateway API defines no condition. `cf.k8s.lex.la/RouteShadowed=True` marks a route whose `(hostname, match)` pair is exactly claimed by a higher-precedence route on a port and scheme both reach it on; `cf.k8s.lex.la/ProxyConfigPushed=False` marks a SUSTAINED proxy config-push failure (the spec is valid, but the in-cluster proxy never received the config, so requests 502 — it clears on the first successful push; the same condition with reason `ParentNotEvaluated` marks a route that may be missing hostnames because a parent could not be evaluated: it serves only the hostnames its other parents lend, or is left out of the proxy config when none lends one; it clears once that parent can be evaluated); `cf.k8s.lex.la/TunnelShared=True` marks a per-Gateway data plane sharing one Cloudflare Tunnel with ANOTHER DEDICATED Gateway. Cross-namespace sharing is refused by default, so this condition appears only where the operator opted in with `allowSharedTunnels` on the GatewayClassConfig, or where the sharing Gateways live in one namespace; its reason, `TunnelSharedAcrossNamespaces` or `TunnelSharedWithinNamespace`, says which. Sharing the class tunnel is not flagged — the detector counts dedicated partitions, and the shared plane is not one. On a route with several parents, each of these conditions is written only under the `status.parents[]` entries whose Gateway is served by the data plane it describes. Each mirrors a Warning Event. The same domain-prefixed scheme is used for a listener advisory: `cf.k8s.lex.la/PermissiveHostname=True` flags a Gateway listener OR a ListenerSet entry combining `allowedRoutes.namespaces.from: All` with no hostname pin (the hostname-capture combination); the listener stays `Accepted` and the condition clears once it is pinned or scoped.
- **Kubernetes Event** (`reason=ConfigOverridden`) — config applied successfully but a redundant or conflicting hint was overridden, where no standard condition fits. A Normal event covers a cleartext `appProtocol` (`h2c`, `ws`) superseded by a `BackendTLSPolicy` ("TLS wins"); a Warning event covers a `ResponseHeaderModifier` that strips a WebSocket handshake header (honored as written, but it breaks the upgrade) and a retry `attempts` above the proxy's limit of 10 (served with 10, see [Retries](#retries)).

Separately, Gateway and ListenerSet listeners whose protocol this controller cannot serve (`TCP`, `TLS`, `UDP`, or any unrecognised protocol) are marked `Accepted=False, Reason=UnsupportedProtocol` on the listener status. The Gateway reflects that on its own `Accepted` condition per the Gateway API spec: a Gateway holding any such listener alongside at least one servable one stays `Accepted=True` but with `Reason=ListenersNotValid`, and a Gateway whose listeners are all unservable is `Accepted=False, Reason=ListenersNotValid`. A ListenerSet reports its own entries the same way on its `Accepted` condition.

Unsupported filters fail closed: per the Gateway API spec an `ExtensionRef`, an `ExternalAuth` filter the proxy cannot run as written ([External authorization](#external-authorization)), or unknown HTTPRoute filter type — and a GRPCRoute `RequestMirror` or `ExtensionRef` filter — must not be silently skipped. Requests matching the affected rule (or backend) receive HTTP 500, or gRPC status `UNAVAILABLE` for a gRPC request, rather than being served without the dropped filter. A rule-level filter takes the whole rule down; a per-backend filter (HTTPRoute or GRPCRoute `backendRef.filters`) fails only that backend's traffic fraction while the rule keeps serving its other backends. A `RequestRedirect` and a `URLRewrite` on the same rule are refused the same way, with HTTP 500 (gRPC: `UNAVAILABLE`) for the whole rule, wherever they sit: the CRD's validation rejects the pair inside one filter list, but checks the rule's list and each `backendRef`'s list separately, so a rule-level `URLRewrite` next to a `backendRef`-level `RequestRedirect`, or the two on sibling `backendRefs`, are admitted and refused by the controller. The GRPCRoute core `RequestHeaderModifier` and the extended `ResponseHeaderModifier` filters are served — gRPC metadata is carried as HTTP/2 headers, so they route through the same header-modifier pipeline as HTTPRoute.

A `RequestMirror` filter is best-effort by specification, and the proxy keeps at most 64 mirror dispatches in flight per filter instance by default (`proxy.mirror.maxInFlight` changes it on the shared proxy and on per-Gateway data planes). Past that the copy is dropped rather than queued, because each in-flight dispatch pins its buffered request body — up to 1 MiB, above which the request is not mirrored at all — and a mirror backend that stops answering would otherwise let that memory grow with request rate. At the default, budget around 64 MiB of proxy memory for each mirror filter a config carries; a burst of config pushes can exceed that briefly, since every push builds fresh filters while the previous generation's dispatches hold their bodies until they time out. The chart ships `proxy.resources.limits.memory: 512Mi`, so one mirror filter at its ceiling accounts for roughly an eighth of it, and a config carrying several of them wants that limit raised. Every drop is counted by `cftunnel_proxy_mirror_dropped_total`. Drops are also logged at each power of ten per filter instance, so a mirror backend that is down does not write a line per dropped request; that log count restarts with each new generation of filters, so the metric is the signal to alert on. The mirror holds the primary request back at most 5 seconds while it reads the body: a body that has not fully arrived by then, or is larger than 1 MiB, is not mirrored and reaches the backend whole, with the length the client declared, or chunked when it declared none. Neither skip is counted in `cftunnel_proxy_mirror_dropped_total`; one past the 5 seconds is logged only at debug level, since slow uploads are ordinary. A body whose upload fails within those 5 seconds and 1 MiB is answered `400` and reaches neither the backend nor the mirror; one that fails later ends the request to the backend, as it would without the mirror. A `RequestMirror` listed before an `ExternalAuth` filter with `forwardBody` gives each its own 5 seconds to receive the body, so a client that sends it slowly waits up to 10 seconds for the filter's `408`; each further `RequestMirror` on the rule adds up to 5 seconds before the backend is called.

The mirror copy leaves out the client's hop-by-hop headers (`Connection`, `Upgrade` and the rest of the RFC 7230 set, plus any header `Connection` names), keeping `TE: trailers`. The forwarding headers (`Forwarded`, `X-Forwarded-For`, `X-Forwarded-Host`, `X-Forwarded-Proto`) are kept even when `Connection` names them, and the connection's peer address is appended to `X-Forwarded-For`, both as on the primary path; see [Forwarded Headers Reaching Backends](../reference/security.md#forwarded-headers-reaching-backends). A mirrored WebSocket upgrade request therefore reaches the mirror backend as a plain request, the same way the primary path forwards an upgrade to a backend without WebSocket enabled.

A TLS `appProtocol` (`https`, `kubernetes.io/wss`) without a `BackendTLSPolicy` fails the backend closed (HTTP 500, or `UNAVAILABLE` for a gRPC request) rather than dialing plaintext to a TLS backend. An unrecognised `appProtocol` is report-only: the proxy keeps serving over HTTP/1.1 and records the diagnostic so the ignored hint is visible.

## Non-Service backend kinds

Because the data plane is a generic in-process L7 proxy that ultimately dials a URL, a `backendRef` may target more than a core `Service`:

- **`ServiceImport` (`multicluster.x-k8s.io`)** — a multicluster Service imported by the Multi-Cluster Services (MCS) API. The controller reads `spec.ports` to validate the requested port and resolves the backend to `<name>.<namespace>.svc.clusterset.local:<port>`, letting the cluster's MCS DNS plane route to the imported endpoints. An absent `ServiceImport`, or one that does not export the requested port, is surfaced as `ResolvedRefs=False, BackendNotFound`. The cluster must run an MCS implementation that serves `clusterset.local`; the zero-ready-endpoint 503 probe (applied to core Services) is **not** applied to `ServiceImport`, since MCS `EndpointSlice` labelling is implementation-specific. Unlike `ExternalBackend`, a `ServiceImport` is **not** watched (its CRD is not guaranteed installed, and a hard watch would crash the controller on clusters without MCS): editing a `ServiceImport` — e.g. adding the port a route requested — does not auto-retrigger a reconcile, so the referencing route clears `BackendNotFound` on its next reconcile (a route or `Service` change, or a controller restart) rather than immediately.
- **`ExternalBackend` (`cf.k8s.lex.la`)** — a namespaced CRD declaring an out-of-cluster HTTP(S) origin (`spec.scheme` / `spec.host` / `spec.port` / optional `spec.path`). The proxy dials that URL directly from the pod. The `backendRef` port is ignored in favour of `spec.port`. A missing `ExternalBackend` is surfaced as `ResolvedRefs=False, BackendNotFound` and returns HTTP 500 (gRPC: `UNAVAILABLE`) for its traffic fraction. There is no SSRF allowlist: an `ExternalBackend` is operator-authored and the trust boundary is namespace write-access plus `ReferenceGrant`, identical to a `Service` of type `ExternalName` — supporting which is itself a deliberate deviation from the Gateway API recommendation that implementations SHOULD NOT support `ExternalName` Services (CVE-2021-25740), accepted on that same trust-boundary basis. gRPC over an `ExternalBackend` uses h2c when `scheme: http` and HTTP/2 over TLS (ALPN) when `scheme: https`.

A cross-namespace `ServiceImport` or `ExternalBackend` `backendRef` requires a `ReferenceGrant` whose `to` entry names the matching `group`/`kind` (`multicluster.x-k8s.io`/`ServiceImport` or `cf.k8s.lex.la`/`ExternalBackend`) — a Service-only grant does not authorize them.

## The `core` group spelling is tolerated in some references and not others

Gateway API gives the Kubernetes core API group exactly one spelling: the empty string. Write `group: ""` in a `ReferenceGrant` and in the reference it authorises, and none of the following matters.

This implementation also accepts the non-canonical `core` in several places. That predates the current code and stays for compatibility, but the spec does not sanction it and it is not applied everywhere, so a spelling carried from one working manifest to another can be refused with no obvious reason:

| Reference | `group: core` |
| --- | --- |
| A `backendRef` to a `Service` | Accepted |
| The `ReferenceGrant` `to` entry authorising that `Service` | Accepted |
| `BackendTLSPolicy.spec.validation.caCertificateRefs` to a `ConfigMap` | Accepted |
| `Gateway.spec.tls.backend.clientCertificateRef` to a `Secret` | **Rejected** |
| A `Gateway` or `ListenerSet` listener `tls.certificateRefs` entry to a `Secret` | **Rejected** |
| The `ReferenceGrant` `to` entry authorising any of those `Secret`s | **Rejected** |

The asymmetry is deliberate. Accepting `core` on backend references is kept only so manifests that already rely on it keep working; Secret references never accepted it, so there is nothing to keep compatible there, and they follow the spec.

Both halves of the Secret case reject it, and they fail in different places, so either one alone is enough to break a working manifest. A `clientCertificateRef` spelled `core` is not recognised as a core `Secret` reference at all, so the Gateway reports `ResolvedRefs=False`; across namespaces the reason is `RefNotPermitted` unless a grant also spells the group `core`. A grant spelled `core` — the shape you get by copying a working `Service` grant and changing `kind` — matches nothing, so a canonically spelled reference across namespaces is still refused, as `RefNotPermitted`. A listener `certificateRefs` entry spelled `core` fails on the listener instead: it reports `ResolvedRefs=False`, with reason `RefNotPermitted` across namespaces unless a grant also spells the group `core`, and `InvalidCertificateRef` otherwise.

Both are fail-closed: the backend hop proceeds without a client certificate rather than with someone else's, and nothing is served that should not be. But if you arrived here because a certificate reference stopped working after you carried over a spelling that works for `backendRef`, one of those two is why.

Use `group: ""` everywhere and this asymmetry cannot bite.

## Traffic Splitting and Load Balancing

The in-process L7 proxy performs weighted traffic splitting across the `backendRefs` of a rule, for both HTTPRoute and GRPCRoute. Each backend's `weight` is honoured by a weighted-random selection at request time: traffic is distributed in proportion to the weights, and a backend with `weight: 0` receives no traffic (a rule whose backends all have weight 0 serves nothing). Weighted splitting works directly in the proxy and does not require an external load balancer.

A headless `Service` (`spec.clusterIP: None`) has no VIP for kube-proxy to balance, so the controller resolves its `EndpointSlices` and expands the `backendRef` into one backend per ready endpoint, dialing each pod at its `targetPort`. The endpoints share the `backendRef`'s weight equally, so a headless Service is load-balanced per-endpoint by the proxy's own weighted-random selection while preserving the `backendRef`'s overall traffic proportion against any siblings. A normal Service with a ClusterIP is left to route through its VIP and kube-proxy.

For plain round-robin between pods of one Deployment, a standard Kubernetes `Service` is still the simplest option — point the route at the Service and let kube-proxy balance:

```yaml
apiVersion: v1
kind: Service
metadata:
  name: my-app
spec:
  selector:
    app: my-app
  ports:
    - port: 80
      targetPort: 8080
```

This keeps the controller simple and predictable, and gives you full control over load balancing behavior.

### Unavailable backends return a status, not a dial error

When a rule's `backendRefs` include a backend that cannot serve traffic, the proxy answers _that backend's traffic fraction_ with an error status rather than dialing a dead address (which would surface as a generic 502). The backend stays in the weighted pool, so the fraction is preserved and the other backends keep serving their share, as the Gateway API spec requires.

A gRPC request (`Content-Type: application/grpc`) gets gRPC status `UNAVAILABLE` in place of either HTTP status below, as GRPCRoute requires. The choice follows the request's content type, not the route kind, and gRPC-Web (`application/grpc-web`) is not gRPC here: it gets the HTTP status, which its client maps itself, because a browser cannot read a status sent in a trailer. A gRPC request routed by an HTTPRoute gets `UNAVAILABLE` too, although HTTPRoute asks for the HTTP status: a gRPC client cannot read an HTTP error status and reports it as `Unknown`. The status travels in a trailer, so like every gRPC response it needs the [`http2` tunnel transport](#grpc-needs-the-http2-tunnel-transport-auto-upgrades-for-you). The same goes for a backend the proxy dials but gets no response from: a plain HTTP request gets `502`, or `504` on a timeout, and a gRPC request gets `UNAVAILABLE` for both, following the gRPC mapping of those HTTP statuses. A proxy-side timeout is not the client's own deadline, so it is not reported as `DEADLINE_EXCEEDED`. The HTTP status of such a response is 200, and the access-log `status` field shows 200. It is still counted as `5xx` in `cftunnel_proxy_requests_total`, logged regardless of sampling and marked as an error on the trace span, as the 5xx it replaces would be. A gRPC error status sent by a backend gets none of this.

Two cases are handled:

- **Invalid `backendRef` → 500.** The `backendRef` is invalid for any reason the spec recognises: it names a Service that does not exist, a cross-namespace Service with no permitting `ReferenceGrant`, a non-`Service` kind, or an out-of-range port. As long as the ref carries traffic (`weight` greater than 0) it stays in the weighted pool and requests routed to it receive `500` for its fraction. A `weight: 0` invalid ref carries no traffic, so it is dropped rather than marked (no fraction is lost). The marking belongs to the route that made the reference: another route that a `ReferenceGrant` allows to use the same Service keeps serving it.
- **Service with no ready endpoints → 503.** The Service exists (and is authorized) but currently has zero ready endpoints (for example, all pods are `NotReady` during a rollout or a scale-to-zero). Requests routed to this backend receive `503`. An `ExternalName` Service is never treated this way — it has no `EndpointSlices` yet is legitimately reachable. As pods become Ready/NotReady the controller re-evaluates the marking (it watches `EndpointSlices`), so the `503` clears automatically once an endpoint is ready.

If a backend is both nonexistent and endpoint-less the `500` (invalid-ref) status wins. A single-backend rule whose only backend is unavailable returns the corresponding status for all of its traffic.

## Multi-Tenant Isolation Boundary

By default all Gateways of the class share one proxy process and one Cloudflare Tunnel; route-level scoping is enforced at two depths: `allowedRoutes` and the optional hostname-ownership policy gate admission (control plane), while route-listener hostname intersection is also enforced in the data plane — the proxy narrows each route to the hostnames its bound listeners cover, so a Host outside every listener's scope returns 404. The Gateway API defines no route-to-route hostname ownership — same-hostname routes merge by precedence, and a shadowed route is reported via the `cf.k8s.lex.la/RouteShadowed` condition rather than rejected. That condition is exact-match only: it does not flag overlapping-but-non-identical wildcards (`*.example.com` versus `*.app.example.com`), so cross-tenant wildcard overlap stays invisible to it — use the hostname-ownership policy to bound a tenant's wildcards rather than relying on collision detection. Per-ListenerSet TLS certificate refs are validated for status, never served (TLS terminates at the Cloudflare edge). For hard isolation a Gateway can opt into a dedicated proxy + tunnel. See the [Multi-Tenancy](../guides/multi-tenancy.md) and [Per-Gateway Isolation](../guides/per-gateway-isolation.md) guides.

### Gateways share the tunnel address

Every Gateway on the shared data plane reports the same address, the tunnel's `<tunnel-id>.cfargotunnel.com`, and so does every dedicated plane registered on the same tunnel. A request carries nothing that names a Gateway: the edge picks the tunnel by the request's hostname, so the address a client resolved never reaches the proxy. The proxy serves those Gateways as one merged set of listeners. A route bound to one Gateway is reachable through another's address for any hostname, port and path they both answer, and routes of different Gateways that serve the same hostname compete by the order in [Route Conflict Resolution](#route-conflict-resolution).

Gateway API permits merging only Gateways whose listeners are distinct from each other: "Implementations MAY merge separate Gateways onto a single set of Addresses if all Listeners across all Gateways are compatible" (`apis/v1/gateway_types.go:235-236`), and HTTP listeners are distinct only by port or hostname. The shared plane merges Gateways whose listeners are not distinct too, such as two Gateways that both listen for HTTP on port 80 for the same hostname or for none, and reports no conflict. This is a deviation. Marking such listeners `Conflicted` would refuse the listeners of every Gateway that shares a port and hostname with another Gateway of the class, which is the common shape of a shared class, so it is not done. To make a Gateway's routes reachable only through its own address, give it a dedicated data plane on a tunnel of its own via `spec.infrastructure.parametersRef`; dedicated planes registered on one tunnel serve each other's routes.

Four Gateway API conformance tests rely on separate addresses and do not run. `HTTPRouteMultipleGateways` and `GRPCRouteMultipleGateways` are skipped. `HTTPRouteMultipleRoutesAttachmentSameHostnameIntersection` and `GRPCRouteMultipleRoutesAttachmentSameHostnameIntersection` belong to the feature `GatewayRouteHostnameIntersectionPrecedence`, which the controller implements but does not claim: the tests create Gateways whose listeners are not distinct and send the same hostname to each Gateway's address, expecting each to answer with its own routes. Neither conformance run gives the Gateways separate addresses, since the per-Gateway run registers every plane on the one test tunnel. The project's own tests replay each of their cases against a single Gateway.

## `spec.infrastructure` metadata needs a dedicated data plane

`spec.infrastructure.labels` and `.annotations` are applied to the resources the controller renders for a Gateway with a dedicated data plane: its proxy Deployment and pods, Service, NetworkPolicy, HPA and generated Secrets. The shared data plane renders nothing per Gateway, so a Gateway on it has nothing for them to land on. To give every Gateway of a class a plane, set a default GatewayConfig on the class (see [Per-Gateway Isolation](../guides/per-gateway-isolation.md#a-dedicated-plane-for-every-gateway-of-the-class)).

For the same reason the conformance feature `GatewayInfrastructure` is claimed only by a run in which every suite Gateway gets a dedicated plane from the class default (`hack/conformance-setup.sh --per-gateway-planes`). That run records its mode as `per-gateway-data-planes` in the report. The default run serves the suite from the shared plane and exempts the feature.

## Routes attached to another implementation's Gateway

A route may carry parentRefs to this controller's Gateway and to one owned by another Gateway API implementation at the same time, which is the normal shape of a migration. A Gateway whose `GatewayClass.spec.controllerName` names a different controller contributes nothing to what this data plane serves: its listeners lend no hostname to the route's served set. The same applies to a `ListenerSet`, judged by its parent Gateway. A Gateway whose class is missing or cannot be read at that moment is not treated as foreign, so a route bound to this controller's own Gateway keeps inheriting its listener's hostname. A parent that cannot be evaluated at that moment lends no hostname either: its Gateway, its ListenerSet or the ListenerSet's parent Gateway cannot be read, or the ListenerSet's namespace cannot be read for the parent Gateway's `allowedListeners` selector. Likewise a listener that admits routes by namespace selector lends no hostname while the route's namespace cannot be read, though the parent's other listeners still lend theirs. A route that another parent or listener lends hostnames to serves only those, and a route that no other parent or listener lends a hostname to is left out of the proxy configuration, instead of being served with the hostnames it declares, or under every Host when it declares none. The route is marked `cf.k8s.lex.la/ProxyConfigPushed=False` with reason `ParentNotEvaluated`, and the controller retries the sync until the parent can be evaluated, unless the route declares hostnames and its other parents or listeners already cover all of them.

## The tunnel ingress document only feeds the dashboard

The controller writes each tunnel an ingress document through the Cloudflare API, and that document does not decide where requests go. The edge sends a request to the tunnel by the DNS record of its hostname, and the connector hands every request to the in-cluster proxy, which does all routing. A hostname is reachable once its DNS record points at the tunnel, whether the document lists it or not. The document is what the Cloudflare dashboard shows for the tunnel.

The document carries **one rule per distinct hostname**, without a path, since the proxy does all path, method, header and query matching itself. A hostname served by several rules, routes or route kinds, from one namespace or from several, is still one rule. That rule names the lexicographically smallest of the backend URLs serving the hostname. This is the backend the dashboard shows for it, and it has no effect on where requests go. A route that declares no hostnames adds no rule. The document has no size cap.

The controller remembers the last document it read or wrote for each tunnel. A sync whose document matches it makes no API call; the document is read back once the remembered copy is 5 minutes old, on the next sync after that. An edit made outside the controller, for example in the dashboard, is therefore reverted by the next sync that changes the tunnel's document, and while the routes do not change, by the first sync at least 5 minutes after the controller last read or wrote that document. The calls this saves are counted in `cftunnel_cloudflare_api_calls_skipped_total`.

A failed write, such as an unreachable Cloudflare API, a refused credential or a deleted tunnel, changes nothing for traffic or for route and Gateway status. Routes keep their `Accepted` condition and keep serving. The controller counts every failure in `cftunnel_sync_errors_total`, emits a Warning Event with reason `TunnelDocumentWriteFailed` on every Gateway served from that tunnel, logs the error once for as long as it keeps failing the same way, and retries the write every 15 seconds. A wrong or revoked API token for the class tunnel therefore shows up only there: in those Events, that metric and the controller log. While the routes do not change, the controller makes no API call for a tunnel's document for up to 5 minutes after it last read or wrote a tunnel's document, so a token revoked or a tunnel deleted in that window shows up only once that time has passed. A dedicated Gateway's tunnel claim is still checked through the Cloudflare API, see [below](#a-dedicated-gateway-waits-for-cloudflare-to-confirm-its-tunnel).

## A dedicated Gateway waits for Cloudflare to confirm its tunnel

A Gateway with its own data plane is accepted only after the Cloudflare API confirms that its connector token holds the tunnel it names: the controller fetches that tunnel's token with the API credential that will write the tunnel's configuration, and compares the secrets. A token with an edited tunnel UUID, or one for a tunnel whose secret has since been rotated, is refused with `Accepted=False` / `InvalidParameters`, and no data plane is rendered. An API credential that Cloudflare rejects counts as an outage, not a refusal.

This ties dedicated planes to the Cloudflare API's availability. While the API cannot be reached, a Gateway created in that window stays `Accepted=False` and is retried until the check can run. A Gateway already serving its tunnel is not affected: it keeps the tunnel for the length of the outage, unless another namespace's claim on the same tunnel is confirmed. The [Per-Gateway Isolation guide](../guides/per-gateway-isolation.md#proving-a-tunnel-claim) covers the cache and what the outage fallback trusts.

## Informational (1xx) responses are not forwarded

A backend's informational response, such as `103 Early Hints`, does not reach the client through the tunnel. The proxy drops it and sends only the final status and headers. Over QUIC the connector sends exactly one response head, so a forwarded 1xx would replace the real response; over HTTP/2 the connector records the response as started on the first status it is given. The final response is unaffected; the client only loses the hint. Outside the tunnel, on a rule with `retry`, a 1xx from an attempt that may still be retried is held until that attempt's final response, and dropped if the attempt is retried.

## SSL Certificate Limitations

Cloudflare's free [Universal SSL](https://developers.cloudflare.com/ssl/edge-certificates/universal-ssl/limitations/) certificates only cover root and first-level subdomains:

| Hostname | Covered | Notes |
|----------|---------|-------|
| `example.com` | Yes | Root domain |
| `*.example.com` | Yes | First-level wildcard |
| `app.example.com` | Yes | First-level subdomain |
| `app.dev.example.com` | No | Multi-level subdomain |
| `*.dev.example.com` | No | Multi-level wildcard |

### Workaround

For multi-level subdomains, you need:

- [Advanced Certificate Manager](https://developers.cloudflare.com/ssl/edge-certificates/advanced-certificate-manager/) (paid add-on — see Cloudflare pricing)
- Business or Enterprise plan

## Client certificate validation (`spec.tls.frontend`) is refused

Clients complete TLS with the Cloudflare edge, and the tunnel does not carry their certificate to the proxy, so this controller cannot validate client certificates. A Gateway that sets `spec.tls.frontend`, with any content (default or per-port validation, any `caCertificateRefs` and `mode`, or an empty block), is refused:

- The Gateway reports `Accepted=False` and `Programmed=False` with `Reason=Invalid`, and its listeners report `Programmed=False`. A Gateway on the shared plane clears `status.addresses`; a dedicated Gateway keeps its address ([see below](#a-dedicated-gateway-keeps-its-statusaddresses-through-a-configuration-error)).
- Routes attached to it, directly or through a ListenerSet, report `Accepted=False` with `Reason=NoMatchingParent` for that parent and are not served through it.
- Its ListenerSets report `Accepted=False` with `Reason=ParentNotAccepted`.
- A dedicated data plane (`spec.infrastructure.parametersRef`) is removed, so no connector of it stays registered on the tunnel.

The refusal covers the whole Gateway, not only its `HTTPS` listeners: the edge terminates every client's TLS, so no listener on the Gateway sees a client certificate and none could honour the setting. Removing `spec.tls.frontend` restores the Gateway and its routes.

To require client certificates, enforce them at the Cloudflare edge before requests reach the tunnel, for example with Cloudflare's client-certificate (mTLS) or Access policies; check which of them your Cloudflare plan includes.

The upstream conformance tests for this feature (`GatewayFrontendClientCertificateValidation`, `GatewayFrontendClientCertificateValidationInsecureFallback`, `GatewayFrontendInvalidDefaultClientCertificateValidation`, `GatewayInvalidFrontendClientCertificateValidation`) do not run: the conformance setup exempts the feature, since this controller does not support it.

## Gateway Listener Configuration

Gateway listeners follow Gateway API specification. Some fields are ignored because Cloudflare Tunnel manages them at the edge:

| Field | Status | Notes |
|-------|--------|-------|
| `port` | Supported | A request is served only by routes on a listener with the port it arrived on, as named in `Host`; the port is not an access boundary ([Listener ports and schemes](#listener-ports-and-schemes)) |
| `protocol` | Supported | An `HTTP` listener serves only plain-HTTP requests and an `HTTPS` listener only HTTPS ones ([Listener ports and schemes](#listener-ports-and-schemes)). Only these two are served (they carry HTTPRoute / GRPCRoute). A `TCP`, `TLS`, or `UDP` listener has no data plane here and is marked `Accepted=False, Reason=UnsupportedProtocol` (and not Programmed) on its listener status |
| `hostname` | Supported | Routes must have intersecting hostnames; see [Listener isolation](#listener-isolation) |
| `tls` | Validated | `certificateRefs` are checked (a valid TLS `Secret`, with a `ReferenceGrant` for a cross-namespace ref) and reported on the listener status, but never served: clients get the Cloudflare edge certificate |
| `allowedRoutes` | Supported | Namespace (Same/All/Selector) and kind filtering |
| `filters` | Partial | Experimental channel. HTTP `ExternalAuth` on a Gateway alone on its dedicated tunnel; see [Pre-routing listener filters](#pre-routing-listener-filters) |

An `HTTPS` listener is accepted and serves the requests clients send to the edge over HTTPS. The client completes TLS with the Cloudflare edge and gets the edge certificate for the hostname ([SSL Certificate Limitations](#ssl-certificate-limitations)), never one of the listener's `certificateRefs`; the tunnel carries the decrypted request to the in-cluster proxy, so no TLS is terminated in the cluster. The same `Accepted=False, Reason=UnsupportedProtocol` listener verdict applies to ListenerSet entries.

### Pre-routing listener filters

A Gateway listener runs its `filters.requests` only when the Gateway has a [dedicated data plane](../guides/per-gateway-isolation.md) and is the only Gateway on that plane's tunnel. Only `ExternalAuth` with the `HTTP` protocol runs, with the same limits as on a rule ([External authorization](#external-authorization)). For each request the proxy picks the listener from the host, port and scheme the client sent, runs that listener's filters in order, and then matches routes once. A request the filters allow that matches no route gets 404. The proxy never picks the listener again after the filters ran, so a `Host` or `:authority` change from a filter has no effect on routing.

Every other case is refused, with `Programmed=False`, and the listener admits no route:

- A filter the proxy cannot run (`ExtensionRef`, the `GRPC` protocol, a `forwardBody.maxSize` above 65536, a `backendRef` that is not a Service with a port, or an unusable `http.path`) gives `Accepted=False, Reason=UnsupportedValue`.
- A listener on the shared data plane, or on a Gateway whose tunnel another Gateway also uses, gives `Accepted=False, Reason=ListenerFiltersRequireDedicatedTunnel`. Two Gateways of one namespace share a tunnel when they use the same GatewayConfig, including the class default `defaultGatewayConfigName`. Gateways of different namespaces share one only under `allowSharedTunnels`.
- A ListenerSet entry with filters is refused with `UnsupportedValue`, whatever its Gateway.

A route that names a refused listener, and that the listener would otherwise admit, gets `Accepted=False, Reason=NotAllowedByListeners`. A route accepted through another listener still counts in the refused listener's `attachedRoutes` when that listener's `allowedRoutes` selects it. The Gateway or ListenerSet reports `ListenersNotValid`, and its other listeners keep serving. A refused listener keeps its hostname for [listener isolation](#listener-isolation): a sibling listener without a hostname, or with a wildcard that matches, does not serve it, and a request for it on that listener's port and scheme gets 404. A `filters` stanza with no request filter is accepted.

A filtered listener whose chain cannot be built, for example because its `backendRef` points into another namespace without a `ReferenceGrant` from the Gateway, answers every request it owns with 500. A rule attached through a filtered listener is never served without the chain: a proxy that predates listener filters answers it with 500, and so does a proxy whose configuration carries no chain for that listener.

Limits:

- **The Gateway must stay alone on its tunnel.** When a second Gateway starts using the tunnel, the listener is refused as above and a Warning Event is raised on the Gateway. The routes behind it answer 500 for their own matches on every data plane of the tunnel, while their status says `NotAllowedByListeners`, so a request meant for them never reaches another Gateway's route. Anyone who may create a Gateway in the namespace can cause this, by pointing it at the same GatewayConfig or by relying on `defaultGatewayConfigName`, and so can anyone who may edit that GatewayConfig or its token Secret, and, under `allowSharedTunnels`, any namespace holding the token. The result is always 500, never a request served without the filters. Removing the other Gateway brings the listener back.
- **Adding filters to a listener that already serves routes.** Until the data plane accepts a configuration built after the change, it keeps serving the previous one, which serves those routes without the filters. A push that keeps failing extends this; the routes then show `ProxyConfigPushed=False` and the push error metric rises.
- **The filters do not bound the Gateway's own namespace.** That namespace controls the GatewayConfig, including its proxy `image`, and the connector token.
- **A hostname, not a listener, is what clients reach.** A route attached through the filtered listener and also through a Gateway on another tunnel is served there without these filters. An unfiltered ListenerSet entry with a more specific hostname takes that host from a filtered wildcard listener of the same Gateway, by listener isolation; `allowedListeners` controls which namespaces may attach entries.
- **The filters run for every request the listener owns**, including requests that match no route, as the specification orders it, so unmatched traffic reaches the authorization service too.

### Certificate references of an unsupported kind

Only a core `Secret` is supported. A listener `certificateRefs` entry, or a `clientCertificateRef`, that names any other kind is refused with `ResolvedRefs=False`. Across namespaces the `ReferenceGrant` is checked first, and it must name that kind: with no such grant the reason is `RefNotPermitted`, otherwise `InvalidCertificateRef` (`InvalidClientCertificateRef` for the client certificate).

### `Programmed` on the shared plane does not track the proxy

A Gateway on the shared data plane reports `Programmed=True` unless it is not accepted or the tunnel can serve none of its `spec.addresses` entries ([`AddressNotUsable` or `AddressNotAssigned`](#specaddresses-accepts-only-the-tunnel-hostname)). A Gateway that is not accepted reports `Programmed=False` on either plane, with `Reason=Invalid` when every listener of its own is invalid (`Accepted=False, Reason=ListenersNotValid`). The exception is such a Gateway with an attached ListenerSet (counted in `status.attachedListenerSets`): the ListenerSet's listeners are served as the Gateway's, so it stays `Programmed=True`. The condition does not follow the readiness of the chart-managed proxy or its tunnel connection, so a Gateway can show `Programmed=True` while no proxy replica is ready. A Gateway with a dedicated data plane reports `Programmed=True` only once its proxy Deployment has a ready replica. For the shared plane's health, watch the ready replicas of the proxy Deployment the chart installs.

### Listener isolation

A request belongs to the most specific listener matching its hostname among every listener the data plane serves, and only routes attached to one of those listeners can answer it. With listeners `*.example.com` and `foo.example.com`, a request for `foo.example.com` is served only by routes attached to `foo.example.com`; a route attached to `*.example.com` answers `bar.example.com` but not `foo.example.com`, even when it lists `foo.example.com` in its own `hostnames`. A listener without a hostname gets only the hosts no other listener matches. An exact hostname is more specific than any wildcard, and a wildcard with more labels is more specific than one with fewer. ListenerSet entries count as listeners of their parent Gateway. A listener that is not `Accepted` admits no route and owns nothing: a conflicted listener, one with an unsupported protocol, one whose namespace selector does not parse, and one whose hostname the [hostname-ownership policy](../guides/multi-tenancy.md#enforcing-hostname-ownership) does not allow in its namespace. A listener refused for [pre-routing filters](#pre-routing-listener-filters) is the exception: it admits no route but keeps owning its hostname, so those requests get a 404. A listener that is `Accepted` owns its hostname even while no route is attached to it, so those requests get a 404.

The Gateways a data plane serves form one merged set of listeners: all Gateways on the shared plane, and the Gateways whose dedicated planes share one tunnel. A wildcard or hostname-less listener of one Gateway does not answer a host an exact listener of another Gateway owns, even when no rule in the exact-hostname bucket matches the request, which gets a 404. Gateways whose matching listeners are equally specific, for example two Gateways with a `*.example.com` listener, which the shared plane merges without reporting a conflict, all own the host, and their routes compete by [Route Conflict Resolution](#route-conflict-resolution). A route attached to several Gateways answers a request when one of them gives it to a listener the route is attached through that is among the data plane's most specific matching listeners.

Only listeners on the port and scheme the request arrived with take part, so two listeners with the same hostname on different ports each own that hostname on their own port ([Listener ports and schemes](#listener-ports-and-schemes)).

### Listener ports and schemes

A request reaches a listener only when both its port and its scheme match: an `HTTP` listener takes plain-HTTP requests and an `HTTPS` listener HTTPS requests, each on its own port. The Cloudflare edge keeps a port other than the scheme's default in `Host` (`app.example.com:8443`) and sets `X-Forwarded-Proto` to the scheme the client used, overwriting any value the client sent, so a request without a port in `Host` arrived on 80 for `http` and 443 for `https`. A request that no listener of the Gateway takes by port and scheme gets a 404, like a host no listener matches.

So a Gateway with only an `HTTP` listener on 80 does not serve HTTPS, and one with only an `HTTPS` listener on 443 does not serve plain HTTP. Clients reach the edge mostly over HTTPS, gRPC always is, and a zone with [Always Use HTTPS](https://developers.cloudflare.com/ssl/edge-certificates/additional-options/always-use-https/) on answers every plain-HTTP request with a redirect to HTTPS on 443 before it reaches the tunnel. Most Gateways therefore need an `HTTPS` listener on 443; give a Gateway both that and an `HTTP` listener on 80 to serve both schemes.

```yaml
listeners:
  - name: http
    protocol: HTTP
    port: 80
  - name: https
    protocol: HTTPS
    port: 443
```

The edge passes `Host` on as the client sent it and carries the port the client connected to nowhere else, so the port named in `Host` is the one the proxy matches. A client that names a different port in `Host` than the one it connected to, such as `app.example.com:8443` on a connection to 443, is served by the listener on the port it names. This deviates from the Gateway API, which matches the listener by the connection's port; browsers and other clients that write `Host` from the URL are unaffected.

The edge proxies a [fixed set of ports](https://developers.cloudflare.com/fundamentals/reference/network-ports/): 80, 8080, 8880, 2052, 2082, 2086 and 2095 for HTTP, and 443, 2053, 2083, 2087, 2096 and 8443 for HTTPS. A listener on any other port, or an `HTTP` listener on an HTTPS port, is reached only by a client that names that port in `Host` by hand, which the edge passes on whatever the port. A listener port therefore separates traffic but is not an access boundary: keep a route that must not be reachable off the Gateway, rather than on a port the edge does not proxy.

The conformance setup does not claim `GatewayPort8080` or `HTTPRouteParentRefPort`, although their tests pass. Those tests send plain HTTP to listeners on 8080 and 8090. The test zone has Always Use HTTPS on, so the edge redirects plain HTTP on every port to HTTPS on 443 before the tunnel, and 8090 is not a port the edge proxies at all. The tests pass only because the test harness names the scheme and port it meant in the `X-Original-Proto` and `X-Original-Port` headers, so a pass shows nothing about the edge. The project's end-to-end suite checks port and scheme matching through the real edge on the HTTPS ports instead. Keep both features unclaimed until a test zone without Always Use HTTPS can run the suite over plain HTTP on 8080.

### HTTPRoute and GRPCRoute on one listener

When an HTTPRoute and a GRPCRoute are attached to the same listener and their hostnames intersect, the older one by `creationTimestamp` (then `{namespace}/{name}`) is accepted, as the GRPCRoute spec requires, and the other reports `Accepted=False` with reason `Conflicted`. A ListenerSet entry is its own listener, and two listeners of one Gateway are two listeners, so routes on different listeners never conflict. Two listeners with the same hostname differ in port or protocol, so routes on them answer different requests.

The losing route is rejected on every parent that binds it to the listener's Gateway, including a parent that attaches it through another listener of that Gateway, and stays accepted on its other Gateways. The proxy scopes a route to the Gateways it is accepted on, not to single listeners, so keeping such a parent would serve the route on the contested listener too.

### `spec.addresses` accepts only the tunnel hostname

The only reachable address for a Cloudflare Tunnel is the tunnel CNAME (`<tunnel-id>.cfargotunnel.com`), which the controller assigns and reports in `status.addresses`. A Gateway cannot request any other address, the same constraint as the Gateway API `GatewayStaticAddresses` feature, which this implementation does not claim. The controller reports what it cannot serve:

- A `Hostname` address equal to the tunnel CNAME, or with no value, is served as usual, provided it sets no `routability` or an empty one. The tunnel has one address, so only the first such entry is served; a second one counts as an entry the tunnel cannot serve.
- A `Hostname` address the tunnel cannot serve, because it names another hostname or asks for a `routability` (see [below](#address-routability)), leaves the Gateway `Accepted=True` and serving at the tunnel CNAME. The `AddressesAssigned` condition is `False` and its message names the entries left out: reason `PartiallyAssigned` when another entry is served, `NotAssigned` when none is. When none is, `Programmed` is also `False`, with reason `AddressNotUsable` for another hostname or `AddressNotAssigned` for a routability. A Gateway with at least one served entry stays `Programmed`. Where any entry names another hostname, the reason is `AddressNotUsable`, which the Gateway API godoc gives for an address that cannot be used, although GEP-5093 names `AddressNotAssigned` for a Gateway with no entry served.
- Any other address type (`IPAddress`, which is also the type an entry without one gets, `NamedAddress` or a custom type) makes the Gateway `Accepted=False` with reason `UnsupportedAddress`. Like any refused Gateway it serves no route: its routes report `Accepted=False` with reason `NoMatchingParent`, its ListenerSets report `ParentNotAccepted`, a Gateway on the shared plane clears `status.addresses`, and a dedicated data plane is removed.

Remove `spec.addresses`, or leave a single `Hostname` entry without a value, to let the controller assign the address. `AddressesAssigned` is `True` once it is.

A Gateway refused for any reason reports `AddressesAssigned=False` with reason `NotAssigned`, also when it keeps its tunnel CNAME in `status.addresses`. The exception is a Gateway whose own listeners are all invalid but which serves an attached ListenerSet's: its entries are judged as on any served Gateway.

An accepted Gateway's `status.addresses` holds the tunnel CNAME also when it matches no `spec.addresses` entry, which GEP-5093 does not allow: the CNAME is the address that carries traffic and the one DNS automation publishes, so removing it would break routing for a Gateway whose only fault is an unserved address request.

### Address routability

The Gateway API features `GatewayAddressRoutability` and `GatewayAddressRoutabilityCluster` are not supported and not claimed. The tunnel CNAME resolves to the Cloudflare edge: it is neither an IP address, which the first feature is defined on, nor a ClusterIP, which `Cluster` requires. A `spec.addresses` entry that sets `routability` is never served (above), and `status.addresses` carries no `routability`, which readers take as the default.

### `status.addresses` is not dialable in-cluster

`Gateway.status.addresses` reports the tunnel CNAME (`<tunnel-id>.cfargotunnel.com`), which resolves nowhere inside the cluster — the data plane is tunnel-only and exposes no in-cluster HTTP listener for routed traffic. Any tooling that expects to reach a Gateway's data plane by dialing its status address directly from inside the cluster (rather than through the Cloudflare edge) cannot do so. This breaks Knative Serving's `net-gateway-api` readiness prober specifically; see the [Knative Serving guide](../guides/knative-serving.md) for the mechanism and the supported split-horizon workaround.

### A dedicated Gateway keeps its `status.addresses` through a configuration error

A Gateway with its own data plane retains its `<tunnel-id>.cfargotunnel.com` address while reporting `Accepted=False`, where a Gateway on the shared plane clears it. The address is what records which tunnel that plane holds, and tunnel ownership is decided by it — clearing it during an ordinary token rotation would surrender the tunnel to the next claimant.

The visible consequence is for external-dns: it does not withdraw the DNS record when such a Gateway's configuration breaks, so the record outlives the failure and is removed only when the Gateway is deleted or opts out of its dedicated plane.

A Gateway refused by the tunnel-ownership rule reaches the same state, and there it is not a passing failure: the refusal stands until the contested tunnel is released, so the Gateway advertises — and external-dns publishes — a tunnel it will never serve. Deleting the Gateway or removing its `spec.infrastructure.parametersRef` withdraws the record.

## Backend Protocol (`Service.spec.ports[].appProtocol`)

The L7 proxy reads the backend Service port's `appProtocol` to pick the upstream transport. The supported Kubernetes-defined values:

| `appProtocol` | Supported | Notes |
| --- | --- | --- |
| _(unset)_ | Yes | Default — proxy speaks HTTP/1.1 to the backend |
| `kubernetes.io/h2c` | Yes | Proxy speaks HTTP/2 cleartext (prior knowledge) |
| `kubernetes.io/ws` | Yes | The proxy detects `Connection: Upgrade` + `Upgrade: websocket` headers and routes the request through a dedicated WebSocket upgrade path that dials the backend, forwards the upgrade, writes the 101 to the response writer, and bidirectionally copies bytes after hijack. Plain HTTP requests to the same backend continue to use the default HTTP/1.1 transport |
| `kubernetes.io/wss` | Yes | Requires a `BackendTLSPolicy` targeting the Service (same precondition as `appProtocol: https`); without one the proxy fails the backend closed (HTTP 500) and sets `ResolvedRefs=False, Reason=UnsupportedProtocol` on the route — dialing plaintext to a TLS backend would silently fail |
| any other value | No | Report-only: the proxy serves over HTTP/1.1 (a safe default the backend may speak) and sets `ResolvedRefs=False, Reason=UnsupportedProtocol` on the route so the ignored hint is visible |

An upgrade request to a backend without `kubernetes.io/ws` or `kubernetes.io/wss` is forwarded as plain HTTP: the proxy does not pass on the `Upgrade` header or the `upgrade` token of `Connection`, so the backend receives an ordinary request and the client gets its ordinary response on either tunnel transport. If a backend switches protocols anyway, the client gets a 502.

The upstream conformance test `HTTPRouteBackendProtocolWebSocket` runs through the Cloudflare edge like the HTTP and gRPC suites: the conformance run supplies a tunnel-aware WebSocket dialer through the suite's injectable dialer option, rewriting the target to the edge hostname over `wss` and carrying the test's intended host in `X-Original-Host` (which the proxy honours only when the deployment sets `proxy.allowXOriginalHost`, as the conformance setup does) — the Gateway address itself (`<tunnel-id>.cfargotunnel.com`, AAAA records in Cloudflare's ULA `fd10::/8`) is unreachable from any test runner. `test/e2e/e2e_backend_protocol_websocket_test.go` additionally proves the WebSocket path end to end against the real tunnel hostname without the header pattern.

### gRPC backends and `appProtocol`

The table above describes HTTPRoute backends. A GRPCRoute backend is HTTP/2 by definition, so it is dialed h2c (cleartext HTTP/2) by default and the only `appProtocol` decision that applies is TLS-vs-cleartext. That decision is honoured identically to the HTTP path: a Service port declaring a TLS `appProtocol` (`https`, `HTTPS`, or `kubernetes.io/wss`) with no `BackendTLSPolicy` targeting the Service fails the gRPC backend closed (gRPC status `UNAVAILABLE`) and sets `ResolvedRefs=False, Reason=UnsupportedProtocol` on the GRPCRoute — dialing cleartext h2c to a backend that asked for TLS would silently defeat the operator's intent. A `BackendTLSPolicy` puts TLS on the wire (ALPN negotiates HTTP/2); every other `appProtocol` value (unset, `kubernetes.io/h2c`, or an unrecognised string) keeps the h2c default — the correct gRPC transport regardless.

### A non-gRPC backend response to a gRPC request

A backend can answer a gRPC request with something that is not gRPC: an HTML 404 page, a plain-text 503 from a sidecar, or an error from an HTTPS server that speaks only HTTP/1.1. Such a response carries no `grpc-status`, so the client has to guess a code from the HTTP status if it sees one, and behind the tunnel it can arrive as a stream error with no code at all. The proxy replaces it with a gRPC response instead: HTTP 200, `Content-Type: application/grpc`, a `grpc-status` chosen by the [gRPC HTTP-to-gRPC status mapping](https://github.com/grpc/grpc/blob/master/doc/http-grpc-status-mapping.md) and a `grpc-message` that names the backend's HTTP status, for example `backend answered HTTP 404 instead of gRPC`.

| Backend HTTP status | gRPC status |
| --- | --- |
| 400 | `INTERNAL` |
| 401 | `UNAUTHENTICATED` |
| 403 | `PERMISSION_DENIED` |
| 404 | `UNIMPLEMENTED` |
| 429, 502, 503, 504 | `UNAVAILABLE` |
| any other, 200 included | `UNKNOWN` |

A response counts as gRPC, and passes through untouched, when its `Content-Type` is `application/grpc`, optionally followed by `+` and a codec or by parameters, or when it carries a `grpc-status` header. Streaming responses, trailers-only errors and every other gRPC response are relayed byte for byte. The decision is made on the response headers alone: the backend's body is neither read nor forwarded. As with [unavailable backends](#unavailable-backends-return-a-status-not-a-dial-error), the request's content type decides, so a gRPC request routed by an HTTPRoute is treated the same way. A gRPC-Web request (`application/grpc-web`, with or without a suffix) is left alone: its client reads the status from the response body and maps a plain HTTP status itself.

`retry.codes` still sees the backend's HTTP status, so a `503` listed there is retried before it is replaced. The access log `status` field, the `status_class` of `cftunnel_proxy_requests_total` and the trace span record the backend's HTTP status, not the 200 sent to the client. The response is not counted in `cftunnel_proxy_backend_errors_total`, since the backend did answer. The status travels in a trailer, so it needs the [`http2` tunnel transport](#grpc-needs-the-http2-tunnel-transport-auto-upgrades-for-you) like every gRPC response.

### Interaction with `appProtocol: kubernetes.io/ws`

When a backend Service carries both `appProtocol: kubernetes.io/ws` AND a `BackendTLSPolicy` targeting the same Service, the TLS policy wins: `resolveBackendTLS` rewrites the URL to `https://`, the proxy completes a TLS handshake, and the WebSocket upgrade runs over TLS regardless of the cleartext appProtocol hint. The config is applied successfully, so this is surfaced as a Normal Kubernetes Event (reason `ConfigOverridden`) on the route — not a condition — so operators can either drop the BackendTLSPolicy (if they actually wanted cleartext WebSocket) or flip the hint to `kubernetes.io/wss` (if they wanted the TLS-protected variant all along). The same Normal event fires for `appProtocol: kubernetes.io/h2c` suppressed by a BackendTLSPolicy.

### `ResponseHeaderModifier` MUST preserve WebSocket handshake headers

The L7 proxy applies route-level + per-backend `ResponseHeaderModifier` filters to every backend response, including the 101 Switching Protocols response that carries the WebSocket handshake. Per Gateway API spec the filter pipeline runs unconditionally; the proxy makes no exception for upgrade responses. The operator-facing consequence: a `Remove` list that strips `Sec-WebSocket-Accept`, `Upgrade`, or `Connection` on a route whose backend is WS-marked silently breaks every upgrade on that route. The 101 reaches the client missing a header the RFC 6455 handshake requires, and the client just disconnects.

The converter scans rule-level and per-backend `ResponseHeaderModifier` filters at HTTPRoute apply time. If a `Remove` list on a WS-marked route intersects `{Sec-WebSocket-Accept, Upgrade, Connection}`, the controller emits a Warning Kubernetes Event (reason `ConfigOverridden`) on the route naming the offending header(s) and the filter scope (`rule` or `backend`). The filter still applies as configured — the event is a diagnostic, not a hard rejection, because the misconfiguration is operator-fixable and bypassing the filter would silently violate spec.

Same guidance applies symmetrically to `Set` overriding these headers with a non-handshake-compatible value, though that is rarer and not currently checked.

### Interaction with `spec.rules[].timeouts`

`timeouts.request` and `timeouts.backendRequest` are enforced as **header-only deadlines** on the backend transport (`http.Transport.ResponseHeaderTimeout`), not as full-request context deadlines. The deadline bounds only the wait for backend response headers; once headers arrive, the body streams freely. On a rule without `retry`, both Gateway API knobs collapse onto the same transport-level header timeout, since a single backend attempt is the whole request; when both are set the stricter (`min(Request, Backend)`) value wins. On a rule with `retry`, `timeouts.backendRequest` bounds each attempt and `timeouts.request` bounds all attempts together; see [Retries](#retries).

This is a deliberate spec interpretation. The spec is underspecified on whether `timeouts.request` should kill an in-flight streaming response (Server-Sent Events, chunked transfer, large file downloads, gRPC server-streaming). A context-based deadline cancels the body read mid-stream and truncates the response at the timeout boundary, which is hostile to any streaming workload. The header-only deadline avoids that while still catching slow-to-respond backends in the dial-and-headers phase — exactly where timeouts are operationally useful.

Backends that take longer than the deadline to send response headers get a 504 Gateway Timeout (gRPC: `UNAVAILABLE`) to the client (the transport's `ResponseHeaderTimeout` error is mapped to 504 in `errorHandler`, parallel to the existing 504 for `context.DeadlineExceeded`).

Symmetric consequence on request uploads: per the stdlib godoc, `ResponseHeaderTimeout` starts measuring only _after_ the request body is fully written. On a rule without `retry`, a streaming or very large request upload (chunked PUT, multipart, gRPC client-streaming) is therefore NOT bounded by `timeouts.request` either. Operators who expected `timeouts.request` to act as an upload budget should know that the deadline starts only when the upload completes and the wait for response headers begins. The transport's connect timeout (dial / TLS handshake) still bounds the establishment phase. A rule with `retry` differs: its request timeout does cover the upload, see [Retries](#retries).

The same shift removes the slow-loris-upload protection the old context-based deadline incidentally provided: a malicious client that drip-feeds request body bytes will keep the proxy → backend conn open as long as it sends at least one byte before the underlying TCP read timeout. The Cloudflare edge in front of the tunnel has its own upload deadlines, so the operational risk in production is bounded by edge policy rather than by `timeouts.request`. Per-rule upload-phase deadlines are out of scope for this knob and would need a separate mechanism (e.g. a wrapping `io.Reader` with its own inter-byte deadline) if ever required.

WebSocket routes are naturally exempt: WS upgrades flow through the dedicated `proxyWebSocketUpgrade` path (because cloudflared's HTTP/2 response writer cannot be hijacked the way stdlib `httputil.ReverseProxy` expects), and that path bypasses the cached transport entirely. Once the upgrade completes, two `io.Copy` goroutines pipe bytes bidirectionally between the hijacked client conn and the backend conn. They run until either side closes its conn, or until the session carries no bytes in either direction for `proxy.websocket.idleTimeout` (1h by default) — a bound on abandonment, not on duration, since any traffic either way resets it. That bound covers the upgraded session only. When the backend refuses the upgrade, its non-101 response body is copied through with no deadline of any kind, so a backend that stalls part-way into that body still holds the goroutine and the tunnel stream open.

`BackendProtocol: H2C` backends go through the same `http.Transport.ResponseHeaderTimeout`, which net/http applies to HTTP/2 streams too, so everything above holds for h2c and gRPC backends as well, including the upload rule: a gRPC client-streaming call is not bounded by `timeouts.request` while the client is still sending. The h2c dialer's own connect timeout still catches a fully dead backend.

When a rule's `timeouts` value cannot be parsed (not a valid GEP-2257 duration), the rule is dropped: its requests receive HTTP 500, and the route is marked `PartiallyInvalid=True` with a `Dropped Rule` message naming the rule and the value. Serving the rule without the timeout would apply a policy nobody wrote. When every rule of the route is dropped, the route is `Accepted=False` with reason `UnsupportedValue` instead.

## Retries

`spec.rules[].retry` is in the Standard channel from Gateway API v1.7.0; a cluster running older Standard CRDs prunes the field, so it reaches the controller only with v1.7.0 or newer CRDs, or any Experimental CRDs. When set, the proxy retries a backend request:

- on any status listed in `codes` (400–599, so 4xx codes are honoured too);
- on a transport error that shows the backend never received the request, whatever `codes` lists: the connection could not be established (connection refused, DNS failure, connect or TLS handshake timeout, TLS handshake failure), or an HTTP/2 backend refused the stream (`REFUSED_STREAM`) or left it out of a `GOAWAY`. That includes a failed connection when Go's HTTP client replays a request on its own, as described below. The copy that went out before the replay may have reached the backend, so this one case repeats a request the backend may have processed. It reaches only the requests Go replays: idempotent ones without a body, and ones that declare an idempotency key.

A failure after the connection was established is not retried, because the backend may already have acted on the request: a connection closed or reset before the response came back, and an attempt that reached `timeouts.backendRequest`. A backend that drops a new connection before reading the request looks the same to the proxy as one that read it first, so neither is retried. A keep-alive connection the backend closed while idle, just as the proxy sent a request on it, is not retried either: Go resends that request itself only when it is one of the replayable requests described below. The client gets `502`, or `504` for the timeout (gRPC: `UNAVAILABLE`). A backend that wants a request retried can answer a status listed in `codes`, such as `503`.

`attempts` counts retries after the first request, so a backend sees at most `attempts + 1` requests; unset, it is 1, and `0` disables the rule's retries. Independently of `retry`, Go's HTTP client replays a request it considers replayable, one without a body that uses `GET`, `HEAD`, `OPTIONS` or `TRACE` or carries an `Idempotency-Key` or `X-Idempotency-Key` header, once on a new connection when a reused keep-alive connection to the backend fails before the response starts, on every rule, `attempts: 0` included. The backend may have processed the first copy, so this is the one case where a request that may have been processed is sent again; it reaches only methods HTTP defines as idempotent and requests that declare an idempotency key. Whether a request has a body here depends on the tunnel transport: over QUIC a `GET` arrives without one and can be replayed, over HTTP/2 it arrives with an open body stream and is not. Go's HTTP/2 client likewise resends, on its own and up to seven times, most requests without a body whose stream an HTTP/2 or h2c backend refused or left out of a `GOAWAY`, on every rule as well; the backend did not process those. When the retries run out, the client gets the last outcome: the backend's error response as it was sent, or `502` / `504` for a transport error (gRPC: `UNAVAILABLE`). `backoff` is the fixed wait between attempts, with no exponential growth or jitter; unset, it is 25ms. The spec makes the backoff curve implementation-specific, so a fixed wait at the base interval is within it. Every retry is counted in the proxy's `cftunnel_proxy_backend_retries_total` [metric](../operations/metrics.md#proxy-data-plane-metrics).

The proxy is shared by every route on its data plane, so one route must not be able to make it hammer a failing backend. Two limits apply whatever the route says. A request is retried at most 10 times: a rule with a larger `attempts` keeps serving with 10, and the controller emits a Warning Event (reason `ConfigOverridden`) on the route saying so. The route's conditions do not change, since retrying fewer times than `attempts` stays within the spec. Attempts are at least 10ms apart: a `backoff` of `0s`, or below 10ms, waits 10ms. The spec words `attempts` as a maximum and lets an implementation choose its backoff curve, so retrying less and waiting longer both stay within it.

Every attempt goes to the backend chosen for the request, so in a weighted rule a retry does not move to another backend. Every method is retried, `POST` and other non-idempotent ones included: for those, a transport error is retried only when the backend never received the request, and a listed status code is the backend's own answer.

A request body is kept in memory, up to 64 KiB, so a retry can resend it. A body with a declared `Content-Length` of at most 64 KiB is read before the first attempt, so a client sending `Expect: 100-continue` gets `100 Continue` from the proxy and the backend can no longer refuse the request before the upload. If such a body turns out longer or shorter than declared, the client gets `502` (gRPC: `UNAVAILABLE`) and no attempt is made, since every attempt would fail the same way. That read waits at most 5 seconds: a body still arriving then goes to the backend once, whole and with its declared length, and is not resent; a wrong length in it is caught only as it is sent, as on a rule without `retry`. Each `RequestMirror` on the same rule waits for the body first and adds up to 5 seconds before the retry gives up on it. A body of unknown length (a chunked upload, a streaming gRPC call, or a request the edge forwards over HTTP/2 without closing the stream) streams to the backend as it arrives and is recorded on the way, so it can be resent only if the first attempt sent all of it within 64 KiB. A bodyless request forwarded that way counts as fully sent. Any other request is not resent once the proxy has started reading its body for the backend, whatever the attempt returns: a body over 64 KiB, an upload the backend answered before it finished, or a request whose stream is still open while the attempt runs. For a method that usually has no body (`GET`, `HEAD`, `DELETE`, `OPTIONS`, `PROPFIND`, `SEARCH`), the transport to an HTTP/1 backend waits briefly to learn whether such a stream carries a body; for any other method, and to an HTTP/2 or h2c backend, it starts reading at once. A connection that could not be established never started reading the body, so the request is retried with the body untouched, unless it is a body the proxy gave up buffering after 5 seconds, which is never resent. For those methods, if the backend answered a listed status while that read was still waiting on the client, with nothing read yet, the proxy waits for the read to end before deciding: a stream that closes empty is retried, one that delivers data is not. The wait lasts until the client sends data, closes the stream or goes away, or until `timeouts.request` runs out and the client gets `504` (gRPC: `UNAVAILABLE`). For any other method, a read still waiting on the client counts as started, so the request is not retried. WebSocket upgrades are never retried. GRPCRoute has no `retry` field.

Timeouts on a rule with `retry`:

- `timeouts.backendRequest` is the per-attempt header deadline. An attempt that reaches it is abandoned and not retried, and the client gets `504` (gRPC: `UNAVAILABLE`): the deadline starts once the request has been sent, so the backend may be acting on it. The `backoff` godoc says to schedule the next attempt after such a timeout, while the `HTTPRouteRetry` godoc says not to retry by default a request the backend may have processed; the proxy follows the second.
- `timeouts.request` covers every attempt and every backoff wait. When it runs out the in-flight attempt is cancelled and the client gets `504` (gRPC: `UNAVAILABLE`), even if the last attempt had returned a retriable status. It stops once the final response headers arrive, so as above a streaming body is not cut. It starts after a body with a declared length of at most 64 KiB has been read, which can matter for a slow upload of that size; when the proxy gives up buffering such a body after 5 seconds, it still starts only once the rest has arrived. A body of that kind that never ends is therefore not bounded by `timeouts.request`, only by the client or the edge closing the stream, as before. Any other body is sent inside the budget, so unlike on a rule without `retry`, a slow upload gets `504` once `timeouts.request` runs out.
- Without `timeouts.backendRequest`, an attempt has no deadline of its own and waits until `timeouts.request`, or indefinitely when neither is set.

A `backoff` that cannot be parsed, a negative `attempts` or `backoff`, or a code outside 400–599 drops the rule, as for an unparseable timeout: its requests receive HTTP 500 and the route is marked `PartiallyInvalid=True` with a `Dropped Rule` message.

## Backend mTLS (BackendTLSPolicy)

The L7 proxy supports Gateway API `BackendTLSPolicy` for proxy → backend TLS, with the following minimum-viable scope:

| Behaviour | Status | Notes |
| --- | --- | --- |
| CA via same-namespace `ConfigMap` ref with `ca.crt` | Yes | Core support level. The CA bundle is parsed as PEM and rejected with `Accepted=False, Reason=NoValidCACertificate` if it contains no `CERTIFICATE` blocks |
| CA via `ClusterTrustBundle` ref (`group: certificates.k8s.io`) | Yes | Extended support level. The bundle is looked up by name, from a policy in any namespace, and its `spec.trustBundle` is parsed like a `ConfigMap`'s `ca.crt`. Needs the `certificates.k8s.io/v1` API, served by default from Kubernetes 1.37; the controller checks for it once at startup. On a cluster that does not serve it the reference reports `ResolvedRefs=False, Reason=InvalidCACertificateRef` with a message saying so (not `InvalidKind`: the kind is supported, the cluster cannot serve the object), and after the API becomes available the controller needs a restart before such references resolve. A large bundle, such as a full set of public roots, is copied into the proxy config once for every backend whose policy references it |
| Multiple `CACertificateRefs` per policy | Yes | The bundles of the valid refs are concatenated into the trust pool. An invalid ref among valid ones sets `ResolvedRefs=False` (`Reason=InvalidCACertificateRef` or `InvalidKind`, the message names every invalid ref) and is left out of the pool; the policy stays `Accepted`. Only when every ref is invalid is the policy `Accepted=False, Reason=NoValidCACertificate` and its backends fail closed |
| `Hostname` as TLS SNI + authentication (when no SANs) | Yes | Required field; matches stdlib RFC 6125 hostname verification |
| `SubjectAltNames` of type `Hostname` (OR-matching) | Yes | Cert must match at least one entry. Wildcards in the cert SAN list are honoured via `x509.Certificate.VerifyHostname` |
| `SubjectAltNames` of type `URI` (e.g. SPIFFE) | Yes | Matched by exact string equality against the leaf cert's `URIs` field. OR-matched alongside Hostname SANs in the same policy — either path passing accepts the handshake (matches `BackendTLSPolicySANValidation` conformance) |
| SNI / authentication split when SANs are set | Yes | When ANY `SubjectAltNames` entry is present (Hostname OR URI), `Hostname` is used only for SNI and NOT for authentication, per Gateway API spec. Authentication runs against the SAN list |
| `WellKnownCACertificates: System` | No | Only explicit `CACertificateRefs` are honoured. A policy relying solely on `WellKnownCACertificates` is rejected with `Accepted=False, Reason=Invalid` and a message naming the unsupported value and directing the operator to configure explicit `caCertificateRefs` instead |
| Multiple `targetRefs` per policy | Yes | All targeted Services share the same TLS config |
| Target kinds | Core `Service` only | A `targetRef` applies only when its `group` is the core group (`""`) and its `kind` is `Service`, and only to `backendRef`s and `RequestMirror` destinations of kind `Service`. A `ServiceImport`, `ExternalBackend` or any other backend never takes the policy of a same-named `Service`, and a `ServiceImport` backend never takes that `Service`'s port `appProtocol` either: it is dialed plaintext over HTTP/1.1 (h2c for gRPC). A `targetRef` of another group or kind (for example `multicluster.x-k8s.io`/`ServiceImport`) attaches to nothing; under each Gateway whose routes use that exact object as a backend the policy reports `Accepted=False, Reason=TargetNotFound` |
| `SectionName` per-port targeting | Yes | When a `TargetRef` carries `sectionName`, only the matching named Service port receives TLS; siblings on the same Service stay plaintext. A policy scoped to a named port and one covering the whole Service select different targets, so both are `Accepted`, and the scoped one governs its port whatever their creation order. Until the controller sees the Service, the policy applies to every port of it (see [Fail-closed enforcement](#fail-closed-enforcement)) |
| Conflict resolution across multiple policies on the same target | Yes | Oldest-creationTimestamp wins, alphabetical name on tie. Losers are stamped `Accepted=False, Reason=Conflicted, Message="conflicts with BackendTLSPolicy <ns/name>"` per GEP-713; the upstream `BackendTLSPolicyConflictResolution` conformance subtest passes. Distinct `SectionName` scopes do not conflict (a policy targeting all Service ports and another scoped to a specific named port are different scopes). When a losing policy also has an invalid CA, `Reason=InvalidCACertificateRef` / `NoValidCACertificate` dominates over `Conflicted` — the actionable CA error surfaces first |
| Cross-namespace CA refs | No | A `ConfigMap` is read from the policy's own namespace only. A `ClusterTrustBundle` is cluster-scoped and has no namespace |
| `options` | Ignored | The controller defines no implementation-specific keys and reads none, so every entry is accepted and has no effect. The policy reports no condition for them, which the spec permits |
| `GatewayBackendClientCertificate` (mutual TLS) | Yes | The Gateway's `spec.tls.backend.clientCertificateRef` (Standard channel) loads a `kubernetes.io/tls` Secret and the proxy presents the keypair during backend TLS handshakes. Cross-namespace refs require ReferenceGrant. The client cert is attached **only** when the target Service has a `BackendTLSPolicy` — sending a cert over plaintext is meaningless. A route's backends present the certificate of a parent Gateway that accepted the route and whose data plane serves it. The shared plane serves the Gateways without a dedicated data plane, and a dedicated plane serves its own Gateway; planes that share a tunnel serve each other's Gateways as well, since they carry each other's routes. When several parents qualify, the first of them in `parentRefs` order with a resolvable client cert wins; foreign-controller parents and parents without a cert are skipped, not blocking. A `ListenerSet` parent stands for its parent Gateway, so a route attached through a `ListenerSet` presents that Gateway's certificate under the same rule. The conformance test does not exercise this multi-parent edge case; the project's own end-to-end suite does |
| HTTPS-listener Re-encrypt (frontend TLS termination + backend TLS) | No | Cloudflare terminates TLS at the edge, so a `protocol: HTTPS` listener serves the edge's HTTPS traffic without terminating TLS in the cluster, and re-encrypt behind an in-cluster termination is not possible (see [Gateway Listener Configuration](#gateway-listener-configuration)). The upstream `BackendTLSPolicy` parent test needs this case, so the conformance setup does not claim the `BackendTLSPolicy` feature and none of its tests run. Moving that case into its own test is open upstream as [kubernetes-sigs/gateway-api#5103](https://github.com/kubernetes-sigs/gateway-api/issues/5103) |

Policy status (`Accepted` / `ResolvedRefs`) is maintained per-Gateway-ancestor. A Gateway is an ancestor when a route it accepted sends traffic (a `backendRef` or a `RequestMirror`) to the policy's target: a route a `ListenerSet` accepted counts for the `ListenerSet`'s parent Gateway, and a route in another namespace counts when a `ReferenceGrant` lets it use the target. A parent that rejected the route carries none of its traffic and is not listed; a new route is listed once its parent accepts it. When no Gateway of this controller is affected any more, the controller removes its own ancestor entries; other controllers' entries are left alone. Edits to the CA `ConfigMap` or `ClusterTrustBundle` (creation, content patch, or deletion), to `ReferenceGrant`s in the policy's namespace, and to a `ListenerSet` its routes attach to re-trigger status reconciliation. The `Status.Ancestors` slice is capped at the spec's limit of 16 entries; entries are sorted deterministically by `{namespace, name}` so the truncated set stays stable across reconciles. Each Gateway left out gets a Warning Event (`reason=PolicyAncestorsFull`) naming the policy, since the Gateway API defines no condition for it. The policy still applies to that Gateway's traffic: refusing it would break the routes, and leaving it out would send plaintext to a backend that requires TLS. `LastTransitionTime` is maintained via `meta.SetStatusCondition`, so it only flips when `Status` actually changes; `Reason` and `Message` updates leave it alone.

### Fail-closed enforcement

When a `BackendTLSPolicy` targets a Service but cannot be enforced — every CA ref is invalid (its `ConfigMap` or `ClusterTrustBundle` is missing, the cluster does not serve the `ClusterTrustBundle` API, `ca.crt` is empty, the bundle is malformed PEM), the policy relies on `wellKnownCACertificates` alone, or it lists a `subjectAltNames` type the controller does not support — the backendRef is invalid, and requests routed to it get HTTP 500 (gRPC: `UNAVAILABLE`) without a dial. It is NOT silently downgraded to plaintext. The operator's stated intent ("this hop MUST be authenticated TLS") is preserved. Every route whose backend or `RequestMirror` points at that Service reports `ResolvedRefs=False` with `Reason=InvalidBackendTLSPolicy` and a message naming the policy and the cause; a mirror target only loses the mirrored copies. The policy's own `Accepted` condition carries the detail as well (`Reason=NoValidCACertificate` for the CA causes, `Reason=Invalid` for `wellKnownCACertificates`).

When the controller cannot tell how to reach a backend safely, it pushes no new config to that data plane. That happens when, for a reason other than the object not existing, the namespace's `BackendTLSPolicies` cannot be listed, or one of these cannot be read: the Service a `sectionName`-scoped policy targets, a policy's CA `ConfigMap` or `ClusterTrustBundle`, the backend Service whose `appProtocol` decides between TLS and plaintext, or what decides the backend client certificate: the parent Gateway, its `GatewayClass`, a `ListenerSet` parent, the certificate `Secret`, or the `ReferenceGrant` a cross-namespace `Secret` needs. Unreadable `ReferenceGrant`s of a cross-namespace `backendRef` hold the push the same way. The proxy keeps serving the config it last accepted, and the controller retries the sync every 15 seconds. Every route change for that data plane waits for the read to succeed, a deleted route included: it keeps being served until then. Other data planes are unaffected. After a controller restart nothing has been pushed yet, so while the read keeps failing, proxy replicas that start in the meantime receive no config and stay unready. Each held-back sync logs `proxy config not pushed` with the partition and the error, and counts in `cftunnel_sync_errors_total{error_type="proxy_push"}`. Routes keep their previous `ResolvedRefs` condition while the push is held; their other conditions still update, so a route created or edited meanwhile can report `Accepted` for a generation the data plane does not serve yet. A held-back push neither raises nor clears `cf.k8s.lex.la/ProxyConfigPushed=False`: a data plane whose pushes were already failing before the hold keeps the condition, and one that was healthy does not get it. The policy's own status follows the same rule: when its CA `ConfigMap` or `ClusterTrustBundle`, the other policies in its namespace, the routes, a `ReferenceGrant`, or a candidate ancestor (a Gateway, its `GatewayClass`, or a `ListenerSet` parent) cannot be read, it keeps its current conditions and ancestor entries, and the controller retries.

Until the controller sees the Service a `sectionName`-scoped policy targets, it cannot map the policy to a port, so a `Service` reference gets the policy on every port of that Service. A `RequestMirror` to a Service created moments ago therefore dials TLS with the policy's settings, and the handshake fails if that port does not serve TLS.

### Interaction with `appProtocol: kubernetes.io/h2c`

When a backend Service carries both `appProtocol: kubernetes.io/h2c` AND a `BackendTLSPolicy` targets it, the policy wins: the proxy dials TLS (HTTPS, with HTTP/2 negotiated via ALPN). h2c is by definition cleartext HTTP/2 and cannot coexist with backend TLS; the h2c marker is silently ignored on that hop. If you genuinely want HTTP/2 over TLS, omit the `appProtocol` hint and let ALPN negotiate it during the handshake.

### gRPC needs the `http2` tunnel transport (auto upgrades for you)

cloudflared does not forward HTTP trailers over QUIC (its default transport): the QUIC response adapter's `AddTrailer` is a no-op. gRPC carries the mandatory `grpc-status` in a trailer, so over a QUIC tunnel that trailer is dropped at the edge and every gRPC call fails with `server closed the stream without sending trailers`. This is a cloudflared/Cloudflare limitation, not a controller bug.

With the default `proxy.tunnel.protocol: auto` (or unset) you do not need to do anything for the common case: the proxy waits for the controller's first config push at startup and, when a GRPCRoute is present, dials `http2` instead of letting cloudflared negotiate QUIC. A steady-state deploy that already has GRPCRoutes therefore serves gRPC on the default transport. If a GRPCRoute is added _after_ the proxy has already dialed a non-`http2` transport, a live re-dial is not safe, so the proxy logs a restart-needed error; restart the proxy (it re-dials on `http2`) or pin `proxy.tunnel.protocol: http2`. An explicit `proxy.tunnel.protocol: quic` is never upgraded — it cannot serve gRPC. The controller both logs an error and sets the GRPCRoute's `Accepted` condition to `False` with `Reason=UnsupportedProtocol`, so `kubectl describe grpcroute` shows the incompatibility and the remediation (switch to `http2` or `auto`).

`auto` costs no startup time over a pinned transport: every tunnel-mode proxy, whatever its transport, waits for the controller's first config push before it establishes the tunnel, and `auto` reads the GRPCRoute signal from that same push. The controller pushes a config even on a route-less cluster (an empty one), so under normal operation the wait ends within seconds. When no push arrives at all (for example, the controller itself is down or cannot reach the proxy), the proxy exits after two minutes without having registered, and kubelet restarts it; see [Health Endpoints](../guides/l7-proxy.md#health-endpoints).

### gRPC requires Cloudflare zone gRPC proxying

Separate from the tunnel transport above, the Cloudflare _zone_ must have gRPC proxying enabled (dashboard → Network → gRPC). When it is disabled, the Cloudflare edge returns `403` with `content-type: text/html` zone-wide for any request whose `content-type` is `application/grpc` — the request never reaches the in-cluster proxy.

Because the 403 happens at the edge, upstream of the tunnel, the controller never sees it: the GRPCRoute reports `Accepted=True` / `ResolvedRefs=True` while every gRPC call fails. The client-side symptom is opaque:

```text
rpc error: code = PermissionDenied desc = unexpected HTTP status code received from server: 403 (Forbidden); transport: received unexpected content-type "text/html"
```

The toggle is dashboard-only: there is no zone-settings API for it (`PATCH /settings/grpc` returns `400` / code `1006` "Unrecognized zone setting name" even with a full-scope token) and the Terraform provider has no resource, so the controller cannot read the setting to validate it. As a breadcrumb, the controller emits a Normal Kubernetes Event (`reason: GRPCEdgeProxyingRequired`) on every accepted GRPCRoute naming this prerequisite, so `kubectl describe grpcroute <name>` points at the fix without edge packet inspection.

**Fix:** enable Network → gRPC for the zone in the Cloudflare dashboard.

### Gateway client cert rotation is hot-reloaded

A rotation of the `Secret` referenced by `Gateway.spec.tls.backend.clientCertificateRef` enqueues the affected routes directly — `ConfigMapper.MapSecretToRequests` matches credentials, the Secrets a per-Gateway data plane reads (connector token, push auth token and API-credential override) and Gateway-level client-cert Secrets, including cross-namespace refs guarded by a matching `ReferenceGrant` (`from: Gateway`, `to: Secret`). On the resulting reconcile the new keypair is loaded by `loadGatewayClientCertPEM`, the converter stamps it onto every affected `BackendTLSConfig`, and the per-cert transport-pool hash on the proxy evicts the stale transport. The next request to that backend handshakes with the rotated keypair.

Frontend listener `certificateRefs` are not in scope — Cloudflare terminates TLS at the edge, so a `protocol: HTTPS` listener serves the edge's HTTPS traffic but no TLS is terminated in the cluster with its certificates (see [Gateway Listener Configuration](#gateway-listener-configuration)).

### RequestMirror filter honours BackendTLSPolicy

The Gateway API `RequestMirror` filter sends a fire-and-forget copy of the request to a secondary backend. When a `BackendTLSPolicy` targets the mirror destination Service, the converter stamps the resulting `BackendTLSConfig` on the filter's `MirrorConfig` and the proxy borrows a per-cert `RoundTripper` from the same transport pool the main leg uses. The mirror dial then completes a TLS handshake exactly the way the main leg would, so a TLS-only mirror backend receives the mirrored copy correctly and the operator's TLS expectation is preserved on both legs.

Cross-namespace mirror destinations follow the same `ReferenceGrant` rule as cross-namespace `backendRefs` — without a permitting grant the mirror is dropped entirely, and deleting the grant stops a running mirror. A dropped mirror (unsupported kind, out-of-range port, or unauthorized cross-namespace ref) is surfaced as `ResolvedRefs=False` on the route with the mirror-specific reason (`InvalidKind` / `UnsupportedValue` / `RefNotPermitted`); the main request is unaffected, so the route stays `Accepted`.

A mirror destination must be a `Service` or a `ServiceImport` — both resolve to an in-cluster DNS name the converter can build directly. An `ExternalBackend` is **not** supported as a mirror destination (only as a primary backend): its URL lives in the CRD spec, which the converter cannot read, and the sentinel-rewrite step does not walk mirror filters. An `ExternalBackend` mirror ref is therefore dropped with `Reason=InvalidKind`.

### Interaction with `appProtocol: https` / `HTTPS`

`appProtocol: https` (or `HTTPS`) is treated as a hint that the backend expects TLS — but the proxy cannot dial TLS on its own without a CA to verify against. The behaviour:

- With a matching `BackendTLSPolicy`: the policy provides the CA, the proxy dials TLS, and the request goes through normally. The `appProtocol` hint is redundant but accepted silently.
- Without a matching `BackendTLSPolicy`: the backend fails closed — requests routed to it receive HTTP 500 (gRPC: `UNAVAILABLE`) instead of being dialed in plaintext — and the route's `ResolvedRefs` condition is set to `False, Reason=UnsupportedProtocol` with a message naming the fix. `kubectl describe httproute` shows the dropped backend; attach a `BackendTLSPolicy` to upgrade the hop to authenticated TLS.

## External authorization

`ExternalAuth` runs as an HTTPRoute rule filter; [External Authorization](../guides/external-auth.md) describes what the authorization service receives and how its answer decides the request. The limits:

- **Rules, and listeners on a dedicated tunnel.** As a pre-routing listener filter it runs only on a Gateway alone on its dedicated tunnel, see [Pre-routing listener filters](#pre-routing-listener-filters). In a `backendRef`'s filters it fails that backend closed.
- **HTTP only.** The `GRPC` protocol, which speaks Envoy's `ext_authz` gRPC API, is not implemented and fails the rule closed with HTTP 500.
- **A forwarded body is at most 64 KiB, never a gRPC stream.** `forwardBody.maxSize` above `65536` fails the rule closed the same way, since the proxy holds the body in memory: up to `maxSize` bytes per request, and one more copy when the rule has a retry policy. A body over `maxSize` is answered `413`, as Gateway API v1.7.1 asks, and one the client does not finish within the filter's 5-second bound is answered `408`; in the proxy's standalone mode, without a tunnel, the server's 5-minute read timeout bounds that wait instead. A gRPC request on a filter with `forwardBody` is refused with `PERMISSION_DENIED` without calling the service, because its body is a stream; a WebSocket handshake arrives without a body, so there is nothing to forward.
- **`backendRef` is a core Service with a port.** A cross-namespace one needs a `ReferenceGrant` from the HTTPRoute. A headless Service is called on the Service port at the pod addresses, so a `targetPort` that differs fails every call, which denies. Under a BackendTLSPolicy the call presents the Gateway's `spec.tls.backend.clientCertificateRef`, as a backend call does. The call is HTTP/1.1, or HTTPS under a BackendTLSPolicy, so an authorization service that only speaks h2c cannot be used. Without a policy, a Service port 443 is called over HTTPS verified against the system trust roots, as a backend on that port is, which an in-cluster certificate usually fails, so every call denies. A Service port whose `appProtocol` asks for TLS (`https` or `kubernetes.io/wss`) without a BackendTLSPolicy is not called in cleartext: the rule answers 500 and the route reports `ResolvedRefs=False`, `UnsupportedProtocol`, as for a backend in that state.
- **A missing Service is not reported on the route.** Every call then fails, which denies with 403. An unenforceable BackendTLSPolicy on the Service is reported on the route's `ResolvedRefs`.
- **Failure denies with 403.** The spec requires failing closed and names no status. A service that cannot be reached, answers after 5 seconds, answers a `1xx` or a `2xx` other than `200`, or answers past 64 KiB of body, 64 header values or 16 KiB of headers gets the client a `403` with the body `external authorization failed`. The 5-second bound is the proxy's bound on a mirror call and has no setting; with `forwardBody` it also covers receiving the body. It is not part of the rule's `timeouts.request`, which bounds only the wait for the backend, so a request can take up to 5 seconds longer than that timeout.
- **The service's own denials reach the client as sent,** status, headers (`Set-Cookie` and CORS headers included) and body, except the hop-by-hop headers and `Content-Length`. A `3xx` is relayed, never followed. The spec does not say what a denied client receives; relaying is what makes a login redirect work. The rule's own response filters (`ResponseHeaderModifier`, `CORS` response headers) do not apply to a denial, as they do not apply to a redirect the rule answers itself.
- **Not every listed header of an allowing answer is copied.** Only the headers named in `allowedResponseHeaders` are copied, and none when the list is empty, as the spec asks. A list naming a control header (`Content-Length`, `Transfer-Encoding`, `TE`, `Connection`, `Keep-Alive`, `Upgrade`, `Proxy-Connection`, `Trailer`, `HTTP2-Settings`, `Expect`, `Host`, `Authority`, `:authority`, `Proxy-Authenticate`, `Proxy-Authorization`) is rejected: the rule answers 500 and the route reports `UnsupportedValue`, and a listener with such a filter is refused with `UnsupportedValue`. A listed header the proxy owns is skipped without a status: `X-Original-Host`, `X-Original-Proto`, `X-Original-Port`, `X-Proxy-Host-Rewritten`, `Forwarded`, `X-Forwarded-For`, `X-Forwarded-Host`, `X-Forwarded-Proto`, `Content-Type` and `Content-Encoding`. A listed header the answer's `Connection` names is not copied either, and is removed like every listed header. Every listed header is removed before the copy, whatever value the request carries when the filter runs, the client's or one an earlier filter set, so after the filter a listed header has the service's value or none; a listed header the proxy owns is left as it is. Because each filter removes what it lists, of two `ExternalAuth` filters that list the same header, a listener's and a rule's, the later one decides it; a header a filter does not list is left as it is.
- **The `Connection` rule covers HTTP/1.x answers.** HTTP/2 has no `Connection` field: an answer that carries one breaks the protocol (RFC 9113, section 8.2.2), Go's HTTP/2 client drops it before the proxy reads the answer, and the headers it names are not recognised.
- **Behind an HTTP proxy, an HTTPS answer that closes the connection denies.** When the proxy pods reach an HTTPS authorization service through a proxy set in `HTTPS_PROXY`, an HTTP/1.1 answer whose `Connection` header carries `close`, or that has no `Connection` header and ends its body by closing the connection, is treated as a failed call and denied with 403, because the proxy cannot read which headers the answer's `Connection` header names.
- **`Content-Length: 0` is not sent on every authorization request.** The spec asks for it on every request that forwards no body; a forwarded body's length is always sent. Over HTTP/1.1 it is sent for every method but `GET` and `HEAD`; over HTTPS to a service that negotiates HTTP/2 it is sent only for `POST`, `PUT` and `PATCH`, and the end of the empty stream marks the empty body instead. Go's HTTP client decides this and has no setting for it; to the service a missing header means the same as `0`.
- **Filter order.** Rule filters run in list order, so list order decides whether a `RequestMirror` sees unauthorized requests: listed before `ExternalAuth` it receives every matching request, also those the service then denies; listed after it, only allowed ones. A `CORS` filter listed before `ExternalAuth` answers a preflight without calling the service; listed after it, the preflight is authorized first.
- **Conformance covers the body limit only.** `HTTPRouteExternalAuth`, `HTTPRouteExternalAuthHTTP` and `HTTPRouteExternalAuthForwardBody` are claimed. Gateway API v1.7.1 has one `ExternalAuth` conformance test, `HTTPRouteExternalAuthForwardBodyLimit`, which checks that a body up to `maxSize` is served and a larger one answered `413`; the rest of the filter is covered by the project's own unit and end-to-end tests.

## HTTP CORS filter (`HTTPRouteCORS`)

The L7 proxy honours the Gateway API `HTTPCORSFilter` for both CORS preflight (OPTIONS + `Access-Control-Request-Method`) and simple cross-origin requests.

| Behaviour | Status | Notes |
| --- | --- | --- |
| Exact-match origins (`https://www.foo.com`) | Yes | Compared by full scheme + host + port string |
| Wildcard host (`https://*.bar.com`) | Yes | Greedy left-match against any number of DNS labels; the base domain (`bar.com`) does NOT match — only proper subdomains do |
| Universal wildcard (`"*"` alone) | Yes | Matches every origin |
| Port matching | Yes | When the pattern carries a port, the origin must include the same port (and vice versa). Defaults (80/443) are NOT auto-applied — operators who care about port matching spell it out |
| `allowMethods: ["*"]` | Yes | When the request is uncredentialed and carries `Access-Control-Request-Method`, the requested method is echoed back. When credentialed AND no requested method is in the header, the proxy omits the `Access-Control-Allow-Methods` response header entirely rather than emitting `*` (per spec, `*` with credentials is forbidden) |
| `allowHeaders: ["*"]` | Yes | Same wildcard-vs-credentials logic as `allowMethods` |
| `allowCredentials: true` | Yes | The proxy never emits `*` for `Access-Control-Allow-Origin`, `-Methods`, or `-Headers` while credentials are enabled — it echoes the request's Origin / requested method / requested headers, or omits the header entirely when there is nothing to echo |
| `exposeHeaders` | Yes | Joined with a comma+space separator and stamped on both preflight and simple responses. With `allowCredentials: true` and `exposeHeaders: ["*"]` the header is omitted entirely (spec forbids `*` with credentials) |
| `maxAge` | Yes | Emitted as `Access-Control-Max-Age`. Defaults to 5 seconds when the policy carries 0 (matches the CRD default; applied at emit time so the controller doesn't need to mirror CRD-default logic) |

Preflight handling: a matched OPTIONS preflight short-circuits with HTTP 204 and the negotiated CORS headers — the backend is never hit. A preflight from a non-matched Origin still returns 204 but with no CORS headers, so the browser fails the cross-origin request on the client side. Simple cross-origin requests pass through to the backend and receive `Access-Control-Allow-Origin` (and credentials/expose headers when applicable) stamped on the way back; same-origin requests (no `Origin` header) are untouched.

## Route Types Not Supported

| Route Type | Status | Reason |
|------------|--------|--------|
| TCPRoute | Not supported | Cloudflare Tunnel is HTTP-focused |
| TLSRoute | Not supported | TLS is terminated at edge |
| UDPRoute | Not supported | No UDP support in tunnels |

### Workaround for TCP/UDP

For non-HTTP traffic:

1. Use [Cloudflare Spectrum](https://www.cloudflare.com/products/cloudflare-spectrum/) (separate product)
2. Use a different ingress solution (LoadBalancer, NodePort)

## Full Sync Behavior

Any change to an HTTPRoute or GRPCRoute triggers a full desired-state rebuild from the controller's informer cache:

1. Controller lists all HTTPRoutes and GRPCRoutes (cached, no API traffic)
2. Filters by GatewayClass
3. Rebuilds the entire ingress configuration and diffs it against the deployed one
4. Writes the tunnel ingress document to the Cloudflare API **only when the resulting document differs** (the PUT is skipped on steady-state syncs, and the GET too while the document matches the copy the controller read or wrote less than 5 minutes ago)
5. Pushes the rebuilt L7 routing config to the in-process proxy replicas **only when the config content or the replica set changed** (content-hash deduplication; a new replica always receives the current config)

### Why there is no true incremental sync

The Cloudflare Tunnel configurations endpoint is a whole-document update — there is no rule-level PATCH — so a "delta" write to Cloudflare is not expressible: any change requires writing the full ingress document. The controller therefore optimises the only thing it can: it never writes when nothing changed. The full rebuild itself is cheap — benchmarked at roughly 2 ms for a 500-route fleet (`BenchmarkRebuildAndDiff_500Routes`) — so reconcile latency is dominated by the (skippable) network calls, not by the rebuild.

### Implications

- A real route change costs one GET + one PUT to Cloudflare and one config push per proxy replica, regardless of how many routes changed.
- Steady-state route reconciles (status updates, periodic resyncs) cost no Cloudflare call per tunnel, or one GET once the cached document is 5 minutes old, zero PUTs, and no proxy pushes.
- A change to a proxy EndpointSlice replays the cached config to that data plane's proxy replicas, or to every plane's when the slice cannot be attributed to one, with no Cloudflare call. The replay of every plane runs once and is not retried: a plane it fails to reach is pushed again by its own slice's next change or the next route sync. When the plane's slices list pods but no replica of the plane has accepted a config yet, the event pushes the config the plane's last sync built, or runs a full route sync if none was built yet, as after a controller restart. While none of the plane's pods takes the built config, it is pushed again every ten seconds, with a Warn line, no reconcile error and no Cloudflare call. A route sync that builds nothing for the plane, as with no GatewayClass yet, during a credentials or Cloudflare API outage, or for a broken Gateway, runs once per version of each of the plane's EndpointSlices (a sync error is logged at Error). After it the event still comes back every ten seconds without a Cloudflare call, and pushes the plane's config once another sync has built it.
- At controller start, each proxy EndpointSlice seen before the first route sync has cached a config can run its own full route sync, alongside the startup sync. They produce the same config, so the extra syncs cost proxy pushes but change nothing; they find the tunnel documents the first sync read or wrote still cached and make no Cloudflare call for them.
- A route sync started by rendering a per-Gateway data plane, or by a plane's pods appearing before anything was built for it, is run again for as long as it fails or asks for a requeue. A sync asks for one on conditions anywhere in the cluster, such as another tunnel's write failing or a Gateway whose configuration does not resolve. While such a condition lasts, these retries add one full route sync about every 15 seconds, or sooner when the sync asks for it, however many planes triggered them. Each reads only the tunnels whose document is not cached or was cached more than 5 minutes ago, such as one whose write failed.
- All routes are re-evaluated on any change; full sync remains the startup and recovery path (drift introduced out-of-band is corrected on the next change-triggering sync).

### Mitigation

For very large deployments:

- Batch route changes when possible
- Monitor Cloudflare API rate limits
- Consider separating high-churn routes to different tunnels

## Route Conflict Resolution

A request first selects a hostname bucket — exact hostname over wildcard over the default (no-hostname) bucket — skipping routes that [listener isolation](#listener-isolation) excludes for the request's host, port and scheme. A route serves only the intersection of its hostnames with its listener's hostname, so routes that declared different hostnames can land in one bucket: a route declaring `*.example.com` on a listener for `abc.example.com` serves `abc.example.com`, as does a route declaring `abc.example.com`. Inside a bucket, routes are first ranked by the hostname they declared: a non-wildcard hostname first, then the longer hostname, and a route that declared no hostnames last. Only routes that declared equally specific hostnames go on to the match criteria. Gateway API sets this order for routes attached to one listener (`apis/v1/httproute_types.go:111-114`). Routes of other Gateways served on the same tunnel land in the same buckets ([Gateways share the tunnel address](#gateways-share-the-tunnel-address)) and are ranked by the same order, a case the spec does not cover. Within that bucket every match is ranked on its own, not as part of its rule: a rule's other matches never lift or lower the one that fired. HTTPRoute matches are ordered as the spec lists the criteria, each one deciding only when every criterion before it ties:

1. Path match type: exact, then regex, then prefix (where regex sits is implementation-specific)
2. Longer path value before shorter
3. A method match
4. More header matches
5. More query parameter matches

GRPCRoute matches are ordered by the characters in the matched service, then in the matched method, then by header-match count. The match type (exact or regular expression) is not a criterion. Where an HTTPRoute and a GRPCRoute share a hostname bucket, which happens only across Gateways served by the same data plane, a GRPCRoute match naming a service or method ranks above every HTTPRoute match from a route that declared an equally specific hostname; the spec defines no order between the two kinds.

The most specific match wins, and the controller does not merge rules from different routes. Within a bucket the declared hostname outranks every match criterion: a route declaring `abc.example.com` with `PathPrefix: /` wins over an older route declaring `*.example.com` with `PathPrefix: /api` for `abc.example.com/api/users`, and a request it does not match falls through to the other route. When two equally-specific matches from different Routes still tie, the cross-Route tiebreak is applied per the Gateway API spec: the oldest Route by creationTimestamp wins, then the Route first alphabetically by `{namespace}/{name}`. The within-Route fallback is the first matching rule in list order.

### Example Conflict

```yaml
# Route A
rules:
  - matches:
      - path:
          type: PathPrefix
          value: /api
    backendRefs:
      - name: api-v1

# Route B
rules:
  - matches:
      - path:
          type: PathPrefix
          value: /api/v2
    backendRefs:
      - name: api-v2
```

Route B's `/api/v2` matches first (longer path), then Route A's `/api` matches remaining traffic.

### Case-variant header match names

HTTP header match names are compared case-insensitively at request time (Go's `http.Header.Values` canonicalises the key), but the CRD enforces name uniqueness case-sensitively via its list-map key. Two header matches in one rule that differ only in case (for example `Foo` and `foo`) are therefore both admitted and both required to match, where the spec treats them as equivalent and says only the first should be considered. The effect is a single over-strict (never-matching) rule, not mis-routing; impact is negligible. Query-parameter match names are exact (case-sensitive) string matches per the spec, so `Foo` and `foo` are legitimately distinct parameters and are not affected.

## Route rule name uniqueness (`spec.rules[].name`)

Gateway API states that `HTTPRouteRule.name` / `GRPCRouteRule.name` MUST be unique within a Route when set. Upstream enforces this through a CEL admission rule in the CRDs: the Experimental channel and Standard-channel CRDs v1.7.0 or newer carry it, so on those the apiserver rejects a Route whose rules share a `name`. Older Standard-channel CRDs omit it and admit such a Route. Rule names are used only for status diagnostics, not for routing, so a duplicate does not affect traffic, but on those clusters the normative MUST is unenforced.

The controller does not add an equivalent runtime check: Gateway API defines no status condition for this violation, the `HTTPRoute`/`GRPCRoute` CRDs are owned upstream (the project cannot add the CEL to them), and flagging a working Route as `Accepted=False` would misreport reality.

To enforce uniqueness at admission on CRDs without the rule, enable the bundled opt-in `ValidatingAdmissionPolicy` (`ruleNameUniquenessPolicy.enabled=true` in the Helm chart). It replicates the upstream CRD CEL natively in the apiserver — no webhook server, no CRD ownership — and rejects a Route with duplicate rule names.

### Why it is off by default

The policy is cluster-scoped: it applies to every `HTTPRoute`/`GRPCRoute` in the cluster (a Route carries no `controllerName` at admission, so it cannot be limited to this controller's routes) and can block updates to routes that already have duplicate names. Enable it deliberately when those trade-offs are acceptable.

## No Native Multi-Cluster Discovery

The controller performs no direct peer-cluster discovery or mesh-style cross-cluster routing on its own. It does not connect clusters together or watch endpoints in remote clusters. Cross-cluster backends ARE reachable, however, through the Multi-Cluster Services (MCS) API: a `backendRef` targeting a `ServiceImport` (`multicluster.x-k8s.io`) resolves to the `clusterset.local` DNS plane, so the cluster's own MCS implementation routes to the imported remote endpoints (see [Non-Service backend kinds](#non-service-backend-kinds)).

### Workaround

For multi-cluster scenarios:

1. Deploy the controller in each cluster with separate tunnels
2. Use Cloudflare Load Balancing to distribute traffic between tunnels
3. Consider a service mesh with cross-cluster capabilities

## GatewayClass behaviour

### GatewayClass changes propagate to existing Gateways

The Gateway API spec (`gatewayclass_types.go:43`) recommends snapshotting GatewayClass configuration when a Gateway is created and NOT propagating later GatewayClass changes; an implementation that does propagate MUST document it. This controller propagates: it watches GatewayClass and, whenever the spec of one of its classes changes, re-reconciles every managed Gateway and re-syncs the routes they accept — notably `parametersRef`, which points at the `GatewayClassConfig` holding the Cloudflare credentials and tunnel ID. Credential and tunnel-config updates therefore take effect on already-running Gateways without recreating them.

### `SupportedVersion` condition is verified against the installed CRD bundle

The GatewayClass `SupportedVersion` condition is an Experimental-channel surface (`gatewayclass_types.go:247`, marked `// <gateway:experimental>`); this controller pins and runs the Standard channel (Gateway API v1.7.1), where `SupportedVersion` is not a required condition. The controller populates it anyway as a best-effort operator signal: on each GatewayClass reconcile it reads the `gateway.networking.k8s.io/bundle-version` annotation on every Gateway API CRD the controller serves (GatewayClass, Gateway, HTTPRoute, GRPCRoute, ReferenceGrant, ListenerSet and BackendTLSPolicy) and compares each one's `major.minor` to the Gateway API version the controller is built against (`consts.BundleVersion`). A matching `major.minor` sets `SupportedVersion=True` (patch releases are treated as compatible); an older or newer minor on any of them, a missing annotation, or a missing CRD sets `SupportedVersion=False` with reason `UnsupportedVersion` and a message naming the CRD and the mismatch, so a CRD/controller version skew surfaces on status rather than as silent field-drift at runtime.

### The gateway-exists finalizer is managed

The Gateway API spec recommends adding the `gateway-exists-finalizer.gateway.networking.k8s.io` finalizer to a GatewayClass while at least one Gateway uses it. The controller honours this: the finalizer is added when the first Gateway referencing the class appears and removed when the last one goes away, so deleting an in-use GatewayClass blocks until its Gateways are gone.

## Policy discoverability conditions stay on the policy

GEP-713 recommends that implementations surface a policy's effect by writing a condition onto the **affected** objects (the Gateway, or the targeted Service) for discoverability. This controller deviates: BackendTLSPolicy acceptance, conflict, and resolution verdicts are written to the policy's own `status.ancestors` (namespaced per ancestor Gateway and controller, per GEP-713's ancestor-status mechanism), but no condition is stamped onto the affected Gateway or Service objects. Rationale: Services are user-owned objects whose `status` this controller deliberately never writes, and the ancestor entries on the policy already name every affected Gateway — `kubectl describe backendtlspolicy` shows the full effect surface. Use the policy's status, not the Service's, to discover what applies to a backend.

## Redirect port

An explicit `port` in a `RequestRedirect` filter is honoured, except that `Location` leaves out 80 for `http` and 443 for `https`. When the filter sets a `scheme` but no `port`, `Location` carries no port, because both schemes the CRD allows (`http`, `https`) have well-known ports; the spec's fallback to the listener port for a scheme without one is therefore unreachable and not implemented.

When the filter sets neither, the redirect keeps the scheme and the port of the request, which is the port of the listener that served it ([Listener ports and schemes](#listener-ports-and-schemes)), and leaves the port out of `Location` when it is the scheme's well-known one (80 for `http`, 443 for `https`).

## Metrics and Observability

The controller provides Prometheus metrics for monitoring, but:

- Per-request access logs are off by default. Enable via `proxy.accessLog.enabled: true` in Helm values; see [Access Logging](../operations/access-logging.md) for the contract, sampling semantics, and the WS-upgrade carve-out. The Cloudflare dashboard remains the only edge-side view (TLS termination, geographic distribution, etc.).
- Edge-side request visibility (traffic volume, geographic distribution, WAF/firewall events) is available only through the Cloudflare dashboard, not from in-cluster metrics.

Distributed tracing is supported (off by default) via OpenTelemetry. Controller-side Cloudflare API calls and the in-cluster request path both emit spans when enabled. See [Distributed Tracing](../operations/tracing.md) for the end-to-end span model, propagation, and the one known gap (WebSocket backend handshakes are not yet span-propagated).

See [Metrics & Alerting](../operations/metrics.md) for available metrics.
