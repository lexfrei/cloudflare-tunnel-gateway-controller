# External Authorization

The proxy can ask an authorization service about every request an HTTPRoute rule matches, before it serves the rule, through the Gateway API `ExternalAuth` filter in the rule's `filters`. It is an Experimental-channel filter type of Gateway API v1.7: a Standard-channel CRD rejects it. Only the `HTTP` protocol is implemented. The same filter on a Gateway listener (`filters.requests`) runs before routing, for a Gateway alone on its dedicated tunnel; see [On a listener](#on-a-listener).

## How a request is decided

The proxy sends the authorization service a request with the client's method, path (behind `http.path` when it is set) and query, the client's `Host`, its `Authorization` header and the headers listed in `http.allowedHeaders`. The body is sent only when `forwardBody.maxSize` is set; see [Forwarding the body](#forwarding-the-body).

- A `200` answer lets the request continue. The request's headers listed in `http.allowedResponseHeaders` are removed, whether the client sent them or an earlier filter set them, and the answer's headers of those names are copied in their place, so after the filter a listed header has only the service's value; with the list empty, no header is removed or copied. Headers the proxy owns are never copied, even when listed; see [limitations](../gateway-api/limitations.md#external-authorization).
- Any answer from `300` up ends the request: the client receives that status, the answer's headers and its body. A redirect is relayed to the client and never followed, so a login redirect works.
- Anything else denies with `403` and the body `external authorization failed`: the service cannot be reached, it answers more slowly than 5 seconds, it answers a `1xx` or a `2xx` other than `200`, or its answer is larger than 64 KiB of body, 64 header values or 16 KiB of headers. Behind a proxy set in `HTTPS_PROXY`, an HTTPS service's HTTP/1.1 answer that closes the connection is a failure too; see [limitations](../gateway-api/limitations.md#external-authorization). There is no setting that lets a failure through.

A gRPC client gets the matching gRPC status instead of the HTTP one: `UNAUTHENTICATED` for `401`, `PERMISSION_DENIED` for `403` and for a failure, `UNAVAILABLE` for `429`, `502`, `503` and `504`, `UNIMPLEMENTED` for `404`, `INTERNAL` for `400`, and `UNKNOWN` for any other status.

Decisions are not cached: every request makes its own call. Several `ExternalAuth` filters on one rule run in the order listed, and the first denial stops the rest. All rule filters run in the order listed, so a `RequestMirror` listed before `ExternalAuth` also copies requests the service then denies, and one listed after it copies only allowed requests.

## Example

```yaml
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata:
  name: admin
  namespace: apps
spec:
  parentRefs:
    - name: internal
  rules:
    - matches:
        - path:
            type: PathPrefix
            value: /admin
      filters:
        - type: ExternalAuth
          externalAuth:
            protocol: HTTP
            backendRef:
              name: authz
              port: 8080
            http:
              path: /check
              allowedHeaders: ["Cookie"]
              allowedResponseHeaders: ["X-User"]
      backendRefs:
        - name: admin
          port: 80
```

The control headers `http.allowedResponseHeaders` may not list are `Content-Length`, `Transfer-Encoding`, `TE`, `Connection`, `Keep-Alive`, `Upgrade`, `Proxy-Connection`, `Trailer`, `HTTP2-Settings`, `Expect`, `Host`, `Authority`, `:authority`, `Proxy-Authenticate` and `Proxy-Authorization`, in any case; on a listener, such a filter refuses the listener with reason `UnsupportedValue`.

The `backendRef` must be a core `Service` with a port. In another namespace it needs a `ReferenceGrant` from the HTTPRoute to that Service. A rule whose filter cannot run (another protocol, a `forwardBody.maxSize` above 65536, an `http.path` with a dot segment or an encoded `?` or `#`, an `http.allowedResponseHeaders` that lists a control header, a reference that is not a Service with a port, or a cross-namespace reference without a `ReferenceGrant`) answers 500 and says why on the route status. Such a rule never holds up the rest of the configuration. A missing Service is not reported on the route: the call then fails and every request is denied with 403.

## Forwarding the body

With `forwardBody.maxSize` above `0`, the proxy reads the request body before it calls the service and sends it along, with a `Content-Length` of the bytes it sends; then the backend receives the same body. The client's `Content-Type` reaches the service only when `http.allowedHeaders` lists it.

```yaml
      filters:
        - type: ExternalAuth
          externalAuth:
            protocol: HTTP
            backendRef:
              name: authz
              port: 8080
            forwardBody:
              maxSize: 8192
```

- A body larger than `maxSize` is answered `413` without calling the service or the backend.
- The 5-second bound covers receiving the body as well as the call: a body the client has not finished sending by then is answered `408`, and the service is not called. The proxy's standalone mode, without a tunnel, is bounded by its server's read timeout instead; see [limitations](../gateway-api/limitations.md#external-authorization).
- `maxSize` can be at most `65536`. The proxy holds up to `maxSize` bytes per request in memory for the filter, and a retry policy on the rule may hold one more copy. A filter with a larger `maxSize` fails its rule closed with 500 and the reason on the route status, or refuses its listener.
- A gRPC request on such a filter is refused with `PERMISSION_DENIED` without calling the service, since its body is a stream the proxy cannot buffer. Do not set `forwardBody` on a rule or listener that carries gRPC traffic.
- A WebSocket handshake arrives without a body, so there is nothing to forward. Upgrade headers do not exempt a request that carries a body.

## On a listener

The same filter in a Gateway listener's `filters.requests` runs before routing, for every request that listener owns, and the listener's routes are matched once after it. The listener runs it only when its Gateway has a [dedicated data plane](per-gateway-isolation.md) and is the only Gateway on that plane's tunnel. Anywhere else the listener is refused with `Accepted=False` and reason `ListenerFiltersRequireDedicatedTunnel` and admits no route. A ListenerSet entry with filters is always refused.

```yaml
apiVersion: gateway.networking.k8s.io/v1
kind: Gateway
metadata:
  name: internal
  namespace: apps
spec:
  gatewayClassName: cloudflare-tunnel
  infrastructure:
    parametersRef:
      group: cf.k8s.lex.la
      kind: GatewayConfig
      name: internal
  listeners:
    - name: admin
      hostname: admin.example.com
      port: 80
      protocol: HTTP
      filters:
        requests:
          - type: ExternalAuth
            externalAuth:
              protocol: HTTP
              backendRef:
                name: authz
                port: 8080
              http:
                allowedResponseHeaders: ["X-User"]
```

A header the service sets in an allowing answer can select a route, for example with a header match on `X-User`. The `backendRef` resolves in the Gateway's namespace, and one in another namespace needs a `ReferenceGrant` from the Gateway. If the chain cannot be built, every request the listener owns gets 500. Give the Gateway its own GatewayConfig and tunnel: a second Gateway on the same tunnel turns the listener off, and its routes then answer 500; see [Pre-routing listener filters](../gateway-api/limitations.md#pre-routing-listener-filters) for who can cause that and the other limits.

## Protect the credentials on the way to the service

The proxy forwards the client's `Authorization` header, and any header you allow, to the authorization service. Without a BackendTLSPolicy that hop is cleartext inside the cluster, unless the Service port is 443. Attach a [BackendTLSPolicy](../gateway-api/limitations.md#backend-mtls-backendtlspolicy) to the authorization Service and the proxy calls it over TLS and verifies its certificate. A Service port that declares `appProtocol: https` without such a policy is never called in cleartext: the rule answers 500 and the route says why.

## Watching decisions

- `cftunnel_proxy_external_auth_total{outcome}` counts decisions by `allowed`, `denied` and `error`, and `rejected` for a request refused before the call because of its body; see [Metrics](../operations/metrics.md).
- An access log line for a request an `ExternalAuth` filter decided carries `external_auth` with the deciding outcome, and a failed call is logged whatever the sampling rate; see [Access logging](../operations/access-logging.md).

## Rolling upgrade

A proxy older than this feature does not know the filter type and answers 500 for a rule that carries it, so while a rollout replaces such proxy pods the rule is never served without the filter. The same holds for a route behind a filtered listener: an older proxy answers it with 500.

A v6.0 proxy still copies every header of an allowing answer when `http.allowedResponseHeaders` is empty, and keeps the value a listed header already had when the answer does not set it, so both rules above hold only once the proxy pods run the current version; the order in which the controller and the proxy roll does not matter. See [Upgrading from v6.0 to v6.1](../upgrading/v6.0-to-v6.1.md#externalauth-follows-the-gateway-api-v171-text).

A filter that forwards the body reaches the proxy as a filter type a v6.0 proxy does not know, so until the proxy pods run the current version its rule or listener answers 500 rather than authorizing without the body.
