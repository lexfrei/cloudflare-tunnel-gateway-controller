# Upgrading from v5 to v6

v6 matches each request to a listener by port and scheme as well as by hostname, as the Gateway API requires. The Kubernetes floor (1.31) is the same as in v5. No chart value is removed or renamed: two optional values are new, the `GatewayClassConfig` CRD gains one optional field, and RBAC gains one read-only rule ([below](#behaviour-change-clustertrustbundle-ca-references-resolve)). v6 is built against Gateway API v1.7, so the Gateway API bundle moves from v1.6.x to v1.7.x ([below](#gateway-api-bundle-v17x)); otherwise the upgrade is a plain `helm upgrade`. What changes most is which listener, and so which routes, a request reaches, and which of several routes sharing a hostname answers it; the Breaking sections below list the rest. v6 also drops the `--gateway-class-name` controller flag, which has done nothing since v2.

Each section headed "Breaking" describes something that works on v5 and can serve differently, or stop, after the upgrade, names who it reaches, how to check, and what to change. Read them before running `helm upgrade`, then follow the [upgrade procedure](#upgrade-procedure) at the end.

The commands below read cluster objects with `kubectl` and filter them with `jq`. None of them changes anything.

## Breaking: a Gateway with only an HTTP listener stops serving HTTPS

A Gateway with only an HTTP listener stops serving HTTPS: add an HTTPS listener. An `HTTP` listener now takes only plain-HTTP requests and an `HTTPS` listener only HTTPS ones. On v5 the scheme was not compared, so an `HTTP` listener on 80 also served every HTTPS request, and most Gateways were written that way. Clients reach the Cloudflare edge mostly over HTTPS, gRPC always does, and a zone with Always Use HTTPS on turns every plain-HTTP request into an HTTPS one before it reaches the tunnel. On v6 such a Gateway answers those requests with a 404, and gRPC requests with `Unimplemented`.

Affected: every Gateway without an `HTTPS` listener on 443, counting the entries of its ListenerSets. List the Gateways and ListenerSets that have none:

```bash
kubectl get gateways.gateway.networking.k8s.io,listenersets.gateway.networking.k8s.io --all-namespaces --output json | jq --raw-output '
  .items[]
  | select(any((.spec.listeners // [])[]; .protocol == "HTTPS" and .port == 443) | not)
  | "\(.kind) \(.metadata.namespace)/\(.metadata.name): \([(.spec.listeners // [])[] | "\(.protocol) \(.port)"] | join(", "))"'
```

A Gateway in the list still serves HTTPS on 443 if one of its ListenerSets has such an entry, that is, a ListenerSet of it is missing from the list. Add an `HTTPS` listener on 443 next to the `HTTP` one. It needs no `tls` block: the edge serves its own certificate for the hostname, and `certificateRefs` would be validated but never served.

```yaml
apiVersion: gateway.networking.k8s.io/v1
kind: Gateway
metadata:
  name: cloudflare-tunnel
  namespace: cloudflare-tunnel-system
spec:
  gatewayClassName: cloudflare-tunnel
  listeners:
    - name: http
      protocol: HTTP
      port: 80
      allowedRoutes:
        namespaces:
          from: All
    - name: https
      protocol: HTTPS
      port: 443
      allowedRoutes:
        namespaces:
          from: All
```

Keep the `HTTP` listener only if plain-HTTP clients reach the zone; on a zone with Always Use HTTPS it gets no traffic. A listener with a hostname needs the same hostname on the new one, so the routes keep the hostnames they answer.

A route binds to the new listener only if nothing pins it elsewhere. A route without `sectionName` and `port` in its parentRef binds to every listener of the Gateway that admits it, so it picks up the `HTTPS` listener by itself. A route whose parentRef names a listener by `sectionName` or `port` binds only to that one. List those parentRefs:

```bash
kubectl get httproutes,grpcroutes --all-namespaces --output json | jq --raw-output '
  .items[]
  | .kind as $kind | .metadata as $m
  | .spec.parentRefs[]? | select(.sectionName != null or .port != null)
  | "\($kind) \($m.namespace)/\($m.name) -> \(.name) sectionName=\(.sectionName // "-") port=\(.port // "-")"'
```

Add a second parentRef with the `HTTPS` listener's `sectionName`, or drop the pin. [Listener ports and schemes](../gateway-api/limitations.md#listener-ports-and-schemes) has the full rule.

## Breaking: listeners are matched by port

A request now reaches only the listeners on the port it arrived on: the port the edge keeps in `Host` when the client used a non-default one (`app.example.com:8443`), else 80 for HTTP and 443 for HTTPS. On v5 ports were not compared, so listeners with the same hostname on different ports shared their routes. A route attached only to a listener on 8443 no longer answers on 443, and the other way round. A request on a port no listener of the Gateway has gets a 404. A listener on a port the Cloudflare edge does not proxy, or an `HTTP` listener on one of the edge's HTTPS ports such as 8443, gets traffic only from a client that names its port in `Host` by hand.

Affected: Gateways and ListenerSets with a listener on a port other than 80 and 443. List them:

```bash
kubectl get gateways.gateway.networking.k8s.io,listenersets.gateway.networking.k8s.io --all-namespaces --output json | jq --raw-output '
  .items[] | .kind as $kind | .metadata as $m
  | .spec.listeners[]? | select(.port != 80 and .port != 443)
  | "\($kind) \($m.namespace)/\($m.name) listener \(.name): \(.protocol) \(.port)"'
```

Requests reach such a listener only on its own port. Move the route to a listener on the port its clients use, or attach it to both.

The port in `Host` is the client's to choose: the edge forwards a `Host` naming any port and carries the port the client connected to nowhere else. A listener port separates traffic but is not an access boundary.

## Breaking: a scheme-less redirect takes the request's scheme and port

A `RequestRedirect` that sets neither `scheme` nor `port` now keeps the scheme and port of the request, as the Gateway API requires. On v5 the controller picked them from the listeners the route was attached to, preferring `https` when the route sat on both an `HTTP` and an `HTTPS` listener. A route on both listeners now redirects a plain-HTTP request to `http://`, so a redirect meant to move clients to HTTPS must set `scheme: https`. The scheme's default port is left out of `Location` as before.

Affected: redirect filters without `scheme` on routes attached to an `HTTP` listener. To force a scheme, set it on the filter. [Redirect port](../gateway-api/limitations.md#redirect-port) has the rule.

## Breaking: routes sharing a hostname are ranked by the hostname they declared

When several routes serve the same hostname, the route that declared the more specific hostname now answers, as Gateway API v1.7 recommends. A route serves only the hostnames it shares with its listener, so on a listener for `abc.example.com` a route declaring `*.example.com` and a route declaring `abc.example.com` both serve `abc.example.com`. On v5 the two were ranked by path, method, headers and query parameters, then by age, so the older or the longer-path route won. On v6 the route that declared the more specific hostname wins first, and the other criteria only rank routes that declared equally specific hostnames. Two shapes change who answers:

- A newer route declaring a more specific hostname now wins over an older route declaring a broader one: `abc.example.com` over `*.example.com`, or `*.example.com` over `*.com`, even when the older route has a longer path or more header matches.
- A route declaring no hostnames now loses to a route declaring a hostname that narrows to the same one, such as `*.example.com` on a listener for `abc.example.com`.

A request the winning route does not match still goes to the next route. Two routes serve the same hostname when a listener with a hostname, a Gateway listener or a ListenerSet entry, narrows one of them to the other's hostname. That happens on one listener, and also across Gateways that share a data plane: every Gateway of the class without a dedicated data plane shares one. A route on a listener without a hostname keeps its own hostnames.

Affected: routes that declare a wildcard hostname or none, since only they can lose to a route that declared a more specific one. List them with their parents:

```bash
kubectl get httproutes,grpcroutes --all-namespaces --output json | jq --raw-output '
  .items[]
  | (.spec.hostnames // []) as $h | .metadata as $m
  | select($h == [] or any($h[]; startswith("*.")))
  | "\(.kind) \($m.namespace)/\($m.name): \(if $h == [] then "no hostnames" else ($h | join(", ")) end) on \([.spec.parentRefs[]? | "\(.kind // "Gateway") \(.namespace // $m.namespace)/\(.name)"] | join(", "))"'
```

For each route in the list, look for a route with a more specific hostname that serves the same hostname, on the same listener or on another Gateway of the same data plane. Where one exists and the listed route should keep answering, give the listed route a more specific hostname, or move one of them to a listener or a data plane of its own. [Route Conflict Resolution](../gateway-api/limitations.md#route-conflict-resolution) has the full order.

## Breaking: the `--gateway-class-name` flag is removed

The controller no longer accepts `--gateway-class-name`. The flag has done nothing since v2, because GatewayClasses are matched by `spec.controllerName`. A controller started with it now exits at once with `unknown flag: --gateway-class-name`.

Affected: controllers deployed from raw manifests or a patched Deployment whose container `args` or `command` still carry the flag. The chart never passes it. To check, run `kubectl get deployment --all-namespaces --output json | jq --raw-output '.items[] | select(any(.spec.template.spec.containers[] | (.command // []) + (.args // []) | .[]; startswith("--gateway-class-name"))) | "\(.metadata.namespace)/\(.metadata.name)"'`, then remove the flag before upgrading.

## Breaking: an unknown controller log level refuses to start

The controller's `--log-level` (`CF_LOG_LEVEL`, chart value `controller.logLevel`) accepts only `debug`, `info`, `warn` and `error`. Any other value, such as a typo, used to run the controller at `info` without a word; it now exits at start with an error that names the value and the accepted ones, for example `--log-level: "verbose", want one of debug, info, warn, error: unknown log level`. The chart's schema already rejected such a value, so this affects controllers deployed from raw manifests or a patched Deployment. The proxy's new `PROXY_LOG_LEVEL` (chart value `proxy.logLevel`) follows the same rule.

## Breaking: a failure after the request was sent is not retried

A rule with `retry` no longer retries a transport error that may follow a request the backend received: a connection closed or reset before the response, and an attempt that reached `timeouts.backendRequest`. On v5 both were retried, so a `POST` could run twice. Now the client gets `502`, or `504` for the timeout. A connection that could not be established, and a stream an HTTP/2 backend refused or left out of a `GOAWAY`, are still retried, and so is every status listed in `codes`.

Affected: routes with `retry` whose backends reset connections or answer slower than `timeouts.backendRequest`, and that relied on a retry to hide it. `cftunnel_proxy_backend_retries_total{reason=~"timeout|other"}` approximates how often v5 retried such failures. On v6 that counter counts only failures the backend never received. Before upgrading, have such a backend answer a status listed in `codes`, such as `503`, instead of dropping the connection, or raise `timeouts.backendRequest` above its slowest answer. An HTTP/1 backend whose keep-alive idle timeout is shorter than the proxy's 90 seconds can close a connection just as a request goes out on it; raise that timeout above 90 seconds. A request that should run again after a timeout has to be retried by the client, which knows whether it is safe to repeat.

## Breaking: a rule with an unusable timeout or retry policy is dropped

A rule whose `timeouts` value cannot be parsed, or whose `retry` policy cannot be used (a `backoff` that cannot be parsed, a negative `attempts` or `backoff`, or a code outside 400–599), is now dropped: its requests get HTTP 500. On v5 the rule was served without the field. Both versions mark the route `PartiallyInvalid=True` with a `Dropped Rule` message naming the rule, and a route whose every rule is dropped is now `Accepted=False` with reason `UnsupportedValue`.

Affected: routes that v5 already reports this way. List them:

```bash
kubectl get httproutes.gateway.networking.k8s.io --all-namespaces --output json | jq --raw-output '
  .items[] | .metadata as $m
  | .status.parents[]?.conditions[]?
  | select(.type == "PartiallyInvalid" and .status == "True")
  | "\($m.namespace)/\($m.name): \(.message)"'
```

A message that names a timeout or a retry setting, or one cut short, marks a rule that may stop serving on v6: fix the value before upgrading. [Retries](../gateway-api/limitations.md#retries) has the rules for both fields.

## Breaking: hostname ownership covers listener hostnames

With `hostnameOwnershipPolicy.enabled`, listener hostnames are policed like route hostnames. A Gateway listener or ListenerSet entry whose hostname falls outside the suffix label of its own namespace, or that sets a hostname in a policed namespace without the label, is refused (`Accepted=False` with reason `HostnameNotPermitted`, or the conflict reason when it also loses a conflict to an earlier listener; `Programmed=False` with reason `Invalid`). It serves no route and owns no host, and the admission policy denies creating or updating such a Gateway or ListenerSet, a change to its labels or annotations alone included; one already being deleted is let through while its listeners stay unchanged, so its finalizers can be removed. A listener without a hostname is not affected. On v5 only route hostnames were policed: a ListenerSet entry in another namespace could name a hostname outside its namespace's suffix and take that host from a wildcard listener of its Gateway, and the route on the wildcard listener then stopped answering it.

Affected: installs with the policy enabled whose in-scope namespaces hold a Gateway or ListenerSet with hostnamed listeners outside the namespace's label, typically a shared Gateway with `*.example.com` in an unlabelled namespace under the default selector `{}`. Before upgrading, list the hostnamed listeners and the suffix label of each namespace:

```bash
kubectl get gateways.gateway.networking.k8s.io,listenersets.gateway.networking.k8s.io --all-namespaces --output json \
  | jq --raw-output '.items[] | .metadata.namespace as $namespace | "\(.kind)/\(.metadata.name)" as $object
      | .spec.listeners[]? | select(.hostname) | [$namespace, $object, .name, .hostname] | @tsv'
kubectl get namespaces --label-columns cf.k8s.lex.la/hostname-suffix
```

The admission policy checks every Gateway and ListenerSet in a policed namespace, including those of other Gateway implementations, so the list above includes them. Give every such namespace a suffix label that covers its listener hostnames, or exclude it with `hostnameOwnershipPolicy.namespaceSelector`, or set `hostnameOwnershipPolicy.admissionPolicy: false` to keep only the controller-side check. With a custom `hostnameOwnershipPolicy.labelKey`, use that key in the second command.

## Breaking: the proxy can need the Cloudflare Tunnel API before it connects

The proxy embeds cloudflared 2026.12.2, which can fetch the edge's root certificates and server names from the Cloudflare Tunnel API before it opens any tunnel connection. Cloudflare turns this on per account, so whether a pod makes the request depends on the account, not on the chart. v5 never contacted the API at startup. A pod that cannot reach it never connects: it stays `NotReady` and logs cloudflared's `Bootstrap request failed; retrying` on every attempt.

Affected: proxy pods whose egress is narrowed, by `proxy.networkPolicy.egressRestricted` or by a policy or firewall of your own. Allow HTTPS on 443 to `api.cftunnel.com`, or `api.fed.cftunnel.com` for a FedRAMP tunnel. The chart's rule already covers `api.cftunnel.com`; [Troubleshooting](../operations/troubleshooting.md#proxy-pod-stuck-notready-after-a-restart) tells the log's error cases apart and covers a FedRAMP tunnel on IPv6.

## Breaking: the tunnel needs TLS 1.3 to the edge

The proxy now connects to the Cloudflare edge over TLS 1.3 only, as cloudflared 2026.12.2 does; v5 also accepted TLS 1.2. QUIC always runs TLS 1.3, so this changes only the `http2` transport, and the edge itself accepts TLS 1.3. A pod whose egress passes through a TLS-inspecting proxy or firewall that cannot negotiate TLS 1.3 fails the handshake, logs the error and stays `NotReady`. Let that device pass TLS 1.3 to the edge, or exempt the edge from inspection.

## Behaviour change: shadowed routes are reported per port and scheme

Shadowing is computed per port and scheme. Two routes with the same match on listeners of different ports, or on an `HTTP` and an `HTTPS` listener, no longer shadow each other. A route that loses its match on one port it is reached on is reported `RouteShadowed` even while it still serves another, and the message names that port.

## Behaviour change: ClusterTrustBundle CA references resolve

A `BackendTLSPolicy` CA reference to a `ClusterTrustBundle` (`group: certificates.k8s.io`) now resolves on a cluster that serves `certificates.k8s.io/v1`, which Kubernetes does by default from 1.37. v5 reported it `InvalidKind` and failed the backend closed. On an older cluster it stays unresolved, now with `Reason=InvalidCACertificateRef` and a message naming the Kubernetes version ([details](../gateway-api/limitations.md#backend-mtls-backendtlspolicy)).

The controller needs read access to `clustertrustbundles` for this. The chart adds the rule. With the raw manifests, re-apply `deploy/rbac/role.yaml` before the new image: on a cluster that serves the API, the controller does not start without it.

## Behaviour change: a non-gRPC backend answer becomes a gRPC status

When a backend answers a gRPC request with a response that is not gRPC, such as an HTML 404 page or a bare 503, the proxy now sends the client a gRPC status mapped from the backend's HTTP status, for example `UNIMPLEMENTED` for a 404 and `UNAVAILABLE` for a 503. On v5 it relayed the response as it was, without a `grpc-status`, so the client had to guess a code or saw a stream error. Genuine gRPC responses are not changed. Clients and alerts that matched on that stream error now see the mapped code, and the backend's body no longer reaches the client. The access log and the proxy metrics still record the backend's HTTP status. A gRPC-Web request now gets the plain HTTP status where v5 answered it with a gRPC status in a trailer, which a browser cannot read: for an unmatched route, for a backend that cannot be served, and for a backend the proxy cannot reach or that does not answer in time. [Details and the mapping table](../gateway-api/limitations.md#a-non-grpc-backend-response-to-a-grpc-request).

## Behaviour change: route and listener status

- A route the controller is still retrying on a parent now reports `Accepted=Unknown` with reason `Pending` where v5 reported `Accepted=False`: after a sync that failed for a reason unrelated to the configuration, a dedicated data plane whose configuration could not be read, a tunnel claim Cloudflare could not be asked about, or a parent that could not be evaluated. Refusals that stand until someone changes a resource keep `Accepted=False` with reason `Pending`. A `kubectl wait` or an alert on `Accepted=False` no longer fires for the retried causes. [Details](../gateway-api/limitations.md#unsupported-config-is-surfaced-on-resource-status).
- An HTTPRoute and a GRPCRoute now conflict only when they share a listener and their hostnames intersect, and the losing route is refused only on that listener's Gateway. A route that v5 reported `Conflicted` on every parent can now be accepted on the others.
- An `HTTPS` listener whose hostname overlaps another `HTTPS` listener's on the same port, ListenerSet entries included, carries the new condition `OverlappingTLSConfig=True` with reason `OverlappingHostnames`. It changes neither `Accepted` nor `Programmed`, and nothing that is served.

## Behaviour change: request paths are normalised before matching

Every request path is brought to its RFC 3986 normal form before routing: percent-encoded unreserved characters are decoded, the other escapes are upper-cased, and `.` and `..` segments are resolved. Matching, the `URLRewrite` and `RequestRedirect` filters and the backend request all work on that path. A match value written with escapes now matches requests for the same path, so `/users/%40me` matches `/users/@me`, and a `ReplaceFullPath` or `ReplacePrefixMatch` value with an escape such as `%20` is sent as written. The access log and the request span keep the path the client sent. [Path Match Types](../gateway-api/httproute.md#path-match-types) has the full contract.

## Behaviour change: an HTTPRoute `ExternalAuth` filter runs

An HTTPRoute rule with an HTTP `ExternalAuth` filter, which v5 answered with 500, is now served behind the authorization service ([External Authorization](../guides/external-auth.md)). During the rollout a v5 proxy pod still answers such a rule with 500, so it is never served without the filter.

## Behaviour change: Gateway address status

Every Gateway now carries the Gateway API v1.7 condition `AddressesAssigned`, which reports whether the tunnel serves the addresses its `spec.addresses` asks for. A Gateway whose `spec.addresses` mixes an entry the tunnel serves with one it cannot (another hostname) was `Programmed=False` with reason `AddressNotUsable` on v5; it is now `Programmed=True` with `AddressesAssigned=False`, reason `PartiallyAssigned`. Traffic does not change: such a Gateway was served at the tunnel CNAME on v5 too. A Gateway none of whose entries is served stays `Programmed=False`. On the Experimental channel, a `Hostname` entry that sets `routability` is not served; v5 did not read the field and served it, so a Gateway with only such entries turns `Programmed=False` with reason `AddressNotAssigned`. Anything that waits on `Programmed` to spot a wrong `spec.addresses` should read `AddressesAssigned` instead. A refused Gateway reports `AddressesAssigned=False` with reason `NotAssigned`, even when it keeps its tunnel CNAME in `status.addresses`, unless it serves an attached ListenerSet.

## Behaviour change: proxy tunnel logs are JSON

The proxy's embedded cloudflared connector used to log human-readable console lines with colour codes, a clock without a date and abbreviated levels. Those lines now go through the proxy's own JSON logger, so they have the same `time`, `level` and `msg` fields as every other proxy line, plus `"component":"cloudflared"`.

Before:

```text
8:37AM ERR Failed to dial a quic connection error="timeout: no recent network activity" component=cloudflared connIndex=0
```

After:

```json
{"time":"2026-11-30T08:37:12.345Z","level":"ERROR","msg":"Failed to dial a quic connection","component":"cloudflared","connIndex":0,"error":"timeout: no recent network activity"}
```

Affected: log pipelines or alerts that parse the old console format, for example a regex on `ERR` or `WRN`. Match on the JSON `level` field and on `component` instead. cloudflared's fatal and panic levels are reported as `ERROR`. An event field that would clash with `msg`, `source` or `component` keeps its value under a `cloudflared_` prefix, as does a `time` or `level` field that cannot be read as a timestamp or a level.

On the `http2` tunnel transport, a client that closes the connection mid-download no longer produces a `failed to serve incoming request` error line: the stream is reset without a log line.

## Behaviour change: quieter controller log

Lines that only say a pass ran, such as `reconciling gateway`, `validating GatewayClassConfig`, `syncing routes to cloudflare` and `syncing proxy config`, are now logged at `debug`. The full list is in [Troubleshooting](../operations/troubleshooting.md#debug-logging). A grep or alert built on them needs `controller.logLevel: debug`.

A config push the proxy refuses because it already holds a newer config is logged at `info` as superseded and is re-delivered within seconds. It no longer produces `failed to push config to endpoint` errors, and it is not counted in `cftunnel_sync_errors_total{error_type="proxy_push"}` until the third in a row for one data plane.

## Behaviour change: a tunnel connection refused at the limit is not retried

The proxy embeds cloudflared 2026.12.2, which no longer retries a tunnel connection the edge refuses because the tunnel has reached its connection limit. Each proxy pod opens 4 connections. A pod that starts on a tunnel close to the limit registers its first connection, turns `Ready`, and runs short of the rest until it restarts; v5 kept retrying them until the limit freed. A running pod refused on reconnect also stays one connection short. A pod whose connections all end this way exits, and Kubernetes restarts it.

Affected: tunnels whose connectors run close to the limit, for example with a high `proxy.replicas` or a GatewayConfig's `spec.autoscaling.maxReplicas`, or with other connectors on the same token. [Troubleshooting](../operations/troubleshooting.md#proxy-pod-ready-but-running-on-fewer-tunnel-connections) shows how to spot such a pod and what to change.

## Behaviour change: tracing span names

With tracing on, the client spans of the controller's Cloudflare API and config-push calls and of the proxy's backend calls are named after the HTTP method (`GET`) instead of `HTTP GET`; a non-standard method gives `HTTP`. When the tracing endpoint is empty and `OTEL_EXPORTER_OTLP_ENDPOINT` carries an `http://` or `https://` scheme, that scheme now takes precedence over `OTEL_EXPORTER_OTLP_INSECURE`. Trace queries and dashboards that select spans by the old names need the new ones.

## Gateway API bundle v1.7.x

v6 is built against Gateway API v1.7. On a v1.6.x bundle it keeps running, but its GatewayClass reports `SupportedVersion=False` with reason `UnsupportedVersion`. Apply the v1.7.x bundle on the channel you run, as [Prerequisites](../getting-started/prerequisites.md#gateway-api-crds) shows, right before or after `helm upgrade`. Between the two steps the GatewayClass reports `UnsupportedVersion`, which changes nothing that is served.

What the v1.7.x bundle changes for routes this controller serves:

- `spec.rules[].retry` is part of the Standard channel. A route whose manifest sets `retry` was stored without it on a v1.6.x Standard CRD, so it starts retrying the next time its manifest is applied after the bundle upgrade; [Retries](../gateway-api/limitations.md#retries) says what is retried.
- Duplicate `spec.rules[].name` values in one HTTPRoute or GRPCRoute are rejected at admission. An existing route with duplicates keeps serving; an edit to its rules can be refused until the names are unique.

On the Experimental channel, a Gateway listener that sets the new `filters` field runs an HTTP `ExternalAuth` chain only when its Gateway has a dedicated data plane and is alone on that tunnel. Every other listener or ListenerSet entry that sets the field is refused (`UnsupportedValue` or `ListenerFiltersRequireDedicatedTunnel`) and serves no route ([details](../gateway-api/limitations.md#pre-routing-listener-filters)). v5 ignored the field and served the listener without its filters. A refused listener's hostname now gets a 404, also on a wildcard or hostname-less sibling listener.

## During the rolling upgrade

The controller and the proxies roll separately. The listener data the v6 controller sends uses new field names, and a proxy ignores fields it does not know, so a mixed pair keeps exchanging config. While old and new pods run side by side:

- A v5 proxy pushed by a v6 controller finds no listener data it can read. It serves every route without listener isolation, and a scheme-less redirect from it carries no port and can get the wrong scheme, since the v6 controller no longer stamps them.
- A v6 proxy pushed by a v5 controller gets the v5 listener data under the old names and ignores it. It serves without listener isolation until the controller is upgraded, and takes the scheme and port of a scheme-less redirect from the v5 controller's stamp.
- Either mixed pair ranks routes sharing a hostname as v5 did: the v5 side does not send or read the hostnames routes declared.
- A v5 proxy answers 500 on the routes behind a Gateway listener with `filters`, which a v5 controller served without the filters, until it is replaced.

Each data plane converges once both sides run v6. Avoid route and Gateway changes until the rollout finishes.

## Upgrade procedure

1. **Add the `HTTPS` listeners** the first Breaking section finds, and the parentRefs for pinned routes, before upgrading. On v5 they change nothing that is served, except that a scheme-less redirect on a route that now sits on both listeners prefers `https`.
2. **Check the other Breaking sections** with the commands they give.
3. **Apply the Gateway API v1.7.x bundle** on the channel you run, as [above](#gateway-api-bundle-v17x).
4. **Apply the chart CRDs** once, as [CRD upgrades](index.md#crd-upgrades) shows. v6 adds one field to `GatewayClassConfig`, `perGatewayDataPlanes`, and Helm does not upgrade CRDs. On the v5 CRD the field is dropped on write, and the v6 controller logs an error naming it at every start.
5. **Run the upgrade.** No existing chart value changed, so no values edit is needed:

    ```bash
    helm upgrade cloudflare-tunnel-gateway-controller \
      oci://ghcr.io/lexfrei/charts/cloudflare-tunnel-gateway-controller \
      --namespace cloudflare-tunnel-system \
      --reset-then-reuse-values \
      --values values.yaml
    ```

### What to watch after the rollout

- 404s on HTTPS traffic for hostnames served before: a Gateway or a pinned route without an `HTTPS` listener.
- 404s on a non-default port: a route attached to a listener on another port.
- `RouteShadowed` conditions that cleared or appeared, and their messages naming a port.
- More `502` and `504` answers on routes with `retry`: a reset or a backend timeout that v5 retried.
- `500` answers from a rule whose `timeouts` or `retry` value is unusable: the rule is dropped.
- Proxy pods whose `cloudflared_tunnel_ha_connections` stays below 4: connections refused at the tunnel's connection limit.
- Proxy pods that stay `NotReady` with cloudflared's `Bootstrap request failed; retrying` in their logs: the Cloudflare Tunnel API is out of reach.
- Proxy pods that stay `NotReady` with TLS handshake errors in their logs: TLS 1.3 to the edge is blocked.
- A different backend answering a hostname that several routes serve: the route that declared the more specific hostname now wins.

## What does not change

- No CR migration, and no chart value removed or renamed. The new chart values `proxy.logLevel` and `gatewayClassConfig.perGatewayDataPlanes.defaultGatewayConfigName` default to v5 behaviour. The only RBAC change is the read rule on `clustertrustbundles`.
- The Kubernetes floor (1.31).
- Hostname matching and listener isolation by hostname, which v5 introduced.
