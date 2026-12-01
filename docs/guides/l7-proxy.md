# L7 Proxy Setup

The L7 proxy runs cloudflared tunnel transport with a built-in reverse proxy that implements full Gateway API HTTPRoute routing in-process, removing the limitations of the Cloudflare Tunnel ingress API.

## Architecture

```mermaid
flowchart TB
    subgraph Internet
        USER[Client]
    end

    subgraph Cloudflare["Cloudflare Edge"]
        EDGE[Edge Network]
    end

    subgraph Kubernetes["Kubernetes Cluster"]
        subgraph Controller["Control Plane"]
            CTRL[Controller]
        end

        subgraph Proxy["Data Plane (N replicas)"]
            CFD[cloudflared transport]
            L7[L7 Reverse Proxy]
            CAPI[Config API]
        end

        SVC[Backend Services]
        HR[HTTPRoute]
        GW[Gateway]
    end

    USER -->|HTTPS| EDGE
    EDGE -->|QUIC tunnel| CFD
    CFD --> L7
    L7 -->|route| SVC

    HR -->|watch| CTRL
    GW -->|watch| CTRL
    CTRL -->|PUT /config| CAPI
    CAPI -->|atomic swap| L7
```

## Prerequisites

- Kubernetes 1.31+, the floor of the Gateway API bundle (see [Compatibility](../getting-started/prerequisites.md#compatibility))
- Gateway API CRDs installed
- Cloudflare Tunnel created with a valid token
- Helm 3.x

## Installation

### 1. Create tunnel token Secret

```bash
kubectl create secret generic tunnel-token \
  --from-literal=tunnel-token=YOUR_BASE64_TUNNEL_TOKEN \
  --namespace cloudflare-tunnel-system
```

### 2. Configure the proxy in Helm values

The chart always renders the L7 proxy. Point it at the tunnel-token Secret and pick a replica count:

```yaml
proxy:
  replicas: 2
  tunnelTokenSecretRef:
    name: tunnel-token
```

### 3. Install or upgrade

```bash
helm upgrade --install cloudflare-tunnel \
  oci://ghcr.io/lexfrei/charts/cloudflare-tunnel-gateway-controller \
  --namespace cloudflare-tunnel-system \
  --create-namespace \
  --values values.yaml
```

## Features Enabled by L7 Proxy

The L7 proxy enables the following Gateway API features that are not available with only the Cloudflare Tunnel API:

- Exact path matching
- Header matching
- Query parameter matching
- HTTP method matching
- Request header modification
- Response header modification
- URL rewriting
- Request redirect
- Request mirroring
- Weighted traffic splitting
- Regex path matching
- Per-route timeouts

## Configuration

The controller automatically discovers proxy pod endpoints via the headless Service and pushes routing configuration whenever HTTPRoute resources change.

### Environment Variables

The proxy binary accepts the following environment variables:

| Variable | Default | Description |
| --- | --- | --- |
| `TUNNEL_TOKEN_FILE` | Set by the chart when `proxy.tunnelTokenFromFile` is `true` | Path of a file holding the Cloudflare tunnel token, like upstream cloudflared's `--token-file` — with `proxy.tunnelTokenFromFile` the chart mounts the `proxy.tunnelTokenSecretRef` Secret and points this at it, so the token never sits in the process environment (readable via `/proc/<pid>/environ` and routinely captured by tooling that records the environment). Surrounding whitespace is trimmed. An unreadable or empty file, an empty value, or setting it together with `TUNNEL_TOKEN` is a broken configuration and refuses to start. |
| `TUNNEL_TOKEN` | Required for tunnel mode unless `TUNNEL_TOKEN_FILE` is set; omit both for standalone/dev mode | Cloudflare tunnel token (base64), as a direct value — what the chart sets by default (from the `proxy.tunnelTokenSecretRef` Secret), and what hand-built deployments and local runs use. Omitting both variables selects standalone mode; setting this to an empty value is a broken configuration and refuses to start, rather than selecting standalone silently. |
| `PROXY_CONFIG_ADDR` | `:8081` in tunnel mode, `127.0.0.1:8081` in standalone mode | Config API listen address |
| `PROXY_ADDR` | `127.0.0.1:8080` | Proxy listen address, standalone mode only (tunnel mode serves traffic in-process) |
| `PROXY_AUTH_TOKEN` | unset | Bearer token for config push API authentication. In tunnel mode an unset token refuses to start, because the config API listens on every interface and a successful push replaces the whole routing table; standalone mode keeps running unauthenticated. Set but empty is a broken configuration in either mode, not a choice to run open, and also refuses to start; see [Config API Auth Wiring](#config-api-auth-wiring). |
| `PROXY_ALLOW_UNAUTHENTICATED_CONFIG_API` | `false` | Run tunnel mode with an unauthenticated config API anyway. Separate from `PROXY_AUTH_TOKEN` on purpose: an empty token is what a broken Secret produces, and a misconfiguration must not be able to spell the same thing as consent. |
| `PROXY_CONFIG_TLS_CERT_FILE` | unset | Certificate file for serving the config API over TLS 1.3; the chart and the per-Gateway renderer point it at the mounted controller-issued Secret. Set together with `PROXY_CONFIG_TLS_KEY_FILE`; one without the other refuses to start. Unset (with the key file unset too) serves plain HTTP. The pair is re-read on every handshake, so a renewed Secret takes effect without a restart. |
| `PROXY_CONFIG_TLS_KEY_FILE` | unset | Private key file matching `PROXY_CONFIG_TLS_CERT_FILE`. |
| `PROXY_LOG_LEVEL` | `info` | Log level: `debug`, `info`, `warn` or `error`. Any other value refuses to start. The embedded cloudflared connector's lines follow it, so `debug` also shows the connector's own debug lines. The access log does not: when enabled it is written at any level. |
| `PROXY_METRICS_ENABLED` | `true` | Expose the data-plane Prometheus metrics at `/metrics` on the config API port. Set `false`/`0` to disable. |
| `PROXY_GRACE_PERIOD` | `30s` | Connector drain window on shutdown (Go duration, capped at 3m): the proxy unregisters from the edge and gives in-flight requests this long before exiting. |
| `PROXY_TUNNEL_PROTOCOL` | `auto` | Edge transport: `auto`, `http2`, or `quic`. `auto` dials QUIC with HTTP/2 fallback. gRPC needs `http2` because QUIC drops trailers; the proxy upgrades `auto` to `http2` only when the first pushed config carries a GRPCRoute. |
| `PROXY_WS_DIAL_TIMEOUT` | `""` (proxy default 30s) | Go-duration cap on the backend dial during a WebSocket upgrade. |
| `PROXY_WS_HANDSHAKE_TIMEOUT` | `""` (proxy default 30s) | Go-duration cap on waiting for the backend's `101 Switching Protocols`. When the backend refuses the upgrade instead, it is also the longest the refusal body may go without a byte. |
| `PROXY_WS_IDLE_TIMEOUT` | `""` (proxy default 1h) | Go-duration bound on an established session with no bytes in either direction. Any WebSocket traffic resets the window; keepalives below the WebSocket layer do not, so an application that can sit silent for longer needs a larger value. The bound acts on the read from the backend, so it does not reclaim a session whose backend-to-client copy is wedged writing to a client that has stopped reading. |
| `PROXY_MIRROR_MAX_IN_FLIGHT` | unset (64) | Mirror dispatches each `RequestMirror` filter may keep in flight before it drops further copies. Unset, non-numeric, zero or negative keeps the built-in 64. |
| `PROXY_ACCESS_LOG_ENABLED` | `false` | Enable per-request structured JSON access logging on stdout. |
| `PROXY_ACCESS_LOG_SAMPLING_RATE` | `1` | Fraction of non-5xx requests to log when access logging is enabled, in `[0, 1]` (5xx are always logged). |
| `PROXY_ACCESS_LOG_STRIP_QUERY` | `false` | Strip the request URL query string from access-log lines. |
| `PROXY_ALLOW_X_ORIGINAL_HOST` | `false` | Trust the client-supplied `X-Original-Host` header as the routing key and backend `Host`, and `X-Original-Proto` / `X-Original-Port` as the request scheme and port. Test deployments only — see the warning below. |
| `PROXY_TRACING_ENABLED` | `false` | Enable OpenTelemetry tracing of proxied requests. |
| `PROXY_TRACING_ENDPOINT` | `""` | OTLP exporter endpoint for traces (when tracing is enabled); see [endpoint forms](../operations/tracing.md#endpoint-forms). |
| `PROXY_TRACING_SAMPLE_RATE` | `1` | Trace sampling fraction in `[0, 1]` (when tracing is enabled). |

!!! warning "Upgrading from a release with no idle bound"

    An established WebSocket session used to end only when one of its two ends closed it. It now also ends after an hour with no bytes in either direction, so a socket that sat silent indefinitely and stayed usable is closed instead. Any traffic either way resets the window. Keepalives below the WebSocket layer, the edge's and the transport's, are not session bytes and do not hold it open, so the application that notices is the one relying on those rather than on its own pings.

    Raise `proxy.websocket.idleTimeout` if that describes yours. The same value is passed to the controller, so Gateways with their own data plane are rendered with it too; leaving it empty keeps the hour on every plane. The other two WebSocket values reach the shared plane only. Both bound the pre-upgrade phase at 30s on every plane whether or not they are set, so what a per-Gateway plane is missing there is the knob, not the bound.

!!! danger "`PROXY_ALLOW_X_ORIGINAL_HOST` is for test deployments only"

    The proxy strips `X-Original-Host` from every request unless this is set. It exists because the Gateway API conformance suite drives domains that are not registered on the Cloudflare account: the edge rejects them by `Host`, so the suite addresses the edge hostname and carries its intended host in that header instead. The test zone also redirects plain HTTP to HTTPS, so the suite carries the scheme it meant in `X-Original-Proto` and the port it connected to in `X-Original-Port`. The proxy strips both under the same rule and otherwise takes the scheme from the edge's `X-Forwarded-Proto` and the port from `Host`.

    The edge forwards arbitrary `X-*` headers from any client, so a proxy that trusts this header lets a client that reaches one hostname be served by a different hostname's backend — with the intended hostname's edge policy (Access, WAF, rate limits) evaluated against the wrong name, and the backend seeing a `Host` of the caller's choosing. Enable it only in a throwaway conformance or e2e deployment. The chart value is `proxy.allowXOriginalHost`; it covers the shared plane and every per-Gateway data plane the controller renders, and a GatewayConfig cannot turn it on. The proxy logs a warning at startup whenever it is on.

### Config API Auth Wiring

The config API is always authenticated when deployed via the chart: leave `proxy.authTokenSecretRef.name` empty (the default) and the controller itself generates a random token into a Secret named `<fullname>-proxy-auth-token` (`<fullname>` is the Helm release fullname, typically `<release>-cloudflare-tunnel-gateway-controller`, or just `<release>` when the release name already contains the chart name) as one of its first startup actions, uses it directly for its own push auth, and the proxy reads the same Secret via a pod-level `secretKeyRef`. The token is created once and reused on every restart, never rotated -- so neither an upgrade nor a controller restart rolls the proxy on its own. Set `proxy.authTokenSecretRef.name` to point at your own Secret instead, for example to manage rotation externally -- the controller resolves it the same way (directly via the API, never a `secretKeyRef` on its own pod) and never creates or modifies it: a missing bring-your-own Secret is a configuration error, not something silently papered over.

On a brand-new install, the proxy Deployment's pod template references the generated Secret before the controller has had a chance to create it -- the affected proxy pod(s) sit briefly in `CreateContainerConfigError` until the controller finishes starting, and kubelet's normal retry picks up the Secret once it exists. This is a one-time, self-resolving startup race, not a failure to act on.

Outside the chart, tunnel mode refuses to start when `PROXY_AUTH_TOKEN` is not set at all. The config API binds `:8081` on every interface and a successful `PUT /config` replaces the entire routing table, so an unauthenticated one is not a state a deployment should reach by leaving a variable out. Standalone mode is a development server and still starts without a token. It binds loopback by default, so its unauthenticated config API and its proxy are not reachable from other hosts or pods unless `PROXY_CONFIG_ADDR` or `PROXY_ADDR` asks for a wider address; if you set one, the network boundary in front of it is yours to provide.

If you deliberately run tunnel mode with no authentication — the config API reachable only over a loopback or an equally closed path — set `PROXY_ALLOW_UNAUTHENTICATED_CONFIG_API=1`. It is a second variable rather than an empty `PROXY_AUTH_TOKEN` because an empty token is what a broken Secret produces, and a misconfiguration must not be able to spell the same thing as consent. The proxy logs a warning at startup whenever it is running open.

!!! note "Upgrading from a release with no auth token"

    If you were pushing config to the proxy directly (bypassing the controller) with no `Authorization` header, that stops working after upgrading to a chart version with this default: find the exact Secret name your release rendered with `helm get manifest <release> | grep -m1 'proxy-auth-secret-ref'`, then read the token with `kubectl get secret <fullname>-proxy-auth-token -o jsonpath='{.data.auth-token}' | base64 -d` and send it as `Authorization: Bearer <token>`. During the rollout itself there is a brief window where the new, already-authenticated proxy pod rejects pushes from an old controller pod that has not yet rolled (401), and the reverse (an old, unauthenticated proxy pod accepting an authenticated push, since it never checks the header). Both resolve on their own once the rolling update finishes and both sides are on the new pod template -- no manual step is needed.

The generated Secret is created by the controller directly, not rendered by Helm, so `helm uninstall` leaves it behind (see [Uninstalling](../getting-started/installation.md#uninstalling)). A Secret at this name with a missing or empty `auth-token` key fails the controller closed at startup instead of running with an unusable token. The proxy fails closed the same way on its own side: a `PROXY_AUTH_TOKEN` set to an empty value refuses to start in either mode rather than silently serving the config API to anyone, and an unset one refuses to start in tunnel mode as described above -- see [Config API Auth Secret Missing or Broken](../operations/troubleshooting.md#config-api-auth-secret-missing-or-broken) for the exact error and the recovery command. The token authenticates the push, it does not encrypt it. Encryption comes from config API TLS, on by default (`proxy.configAPITLS.enabled`): the controller issues each plane a certificate from its own CA and pushes only to a plane presenting one. With it off, the push is plain HTTP carrying that token and, where a route's Gateway configures backend mTLS, the client certificate's private key. The full boundary is written out under [Config API Authentication](../reference/security.md#config-api-authentication) and [Config API TLS](../reference/security.md#config-api-tls).

### Health Endpoints

| Endpoint | Port | Description |
| --- | --- | --- |
| `/healthz` | Config API | Liveness check |
| `/readyz` | Config API | Readiness: config loaded at least once AND, in tunnel mode, the tunnel has connected to the Cloudflare edge (standalone mode latches the tunnel condition at startup) |

In tunnel mode the proxy does not dial the edge until the controller has pushed its first config, whatever `PROXY_TUNNEL_PROTOCOL` says. The edge sends traffic to every connector registered for the tunnel, and a proxy with no routing table would answer each request with a 404 and each gRPC call with `Unimplemented`. The config API serves from the start, so the controller can push while the proxy waits. When a new pod appears in the proxy EndpointSlice, the controller replays to it the latest config that at least one replica accepted, retrying at most ten seconds apart while the push to it fails or cluster DNS does not return the pod yet, so during a rollout the wait normally ends within seconds, even while an old replica is still refusing pushes. A pod that refuses every push keeps being retried at that pace, each failed replay logged as a reconcile error of `proxy-endpoint-reconciler` and counted in `controller_runtime_reconcile_errors_total`, until it is fixed or removed. An EndpointSlice that is deleted, or that is labelled for a Gateway that no longer exists, cannot be tied to one plane, so the controller replays every plane once and does not retry: a plane that replay fails to reach is logged as a warning and is pushed to again by its own slice's next change or the next route sync. A plane that no replica has accepted a config from yet is different, and shows only in the controller log, not as a reconcile error: once a route sync has built its config, the config is pushed again every ten seconds with a `no proxy pod of the partition has taken its config yet` warning. A route sync that built nothing for the plane runs at most once per change to each of the plane's EndpointSlices; until another sync builds the config, the controller checks for it every ten seconds without calling Cloudflare. If no config arrives within two minutes, the proxy exits with an error without ever having registered, and kubelet restarts it; see [Proxy Pod Restarting Without a Config](../operations/troubleshooting.md#proxy-pod-restarting-without-a-config).

Once the proxy has dialed, a bootstrap dial failure (cluster DNS unreachable, the edge briefly unreachable) retries with jittered exponential backoff (2s up to a 30s cap) instead of exiting — the pod stays `Running` and reports `/readyz` false throughout, rather than crash-looping. See [Proxy Pod Stuck NotReady After a Restart](../operations/troubleshooting.md#proxy-pod-stuck-notready-after-a-restart) for diagnosis.

## Example HTTPRoute

```yaml
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata:
  name: advanced-routing
spec:
  parentRefs:
    - name: cloudflare-tunnel
  hostnames:
    - app.example.com
  rules:
    - matches:
        - path:
            type: Exact
            value: /api/v2/health
          headers:
            - name: X-API-Version
              value: "2"
          method: GET
      filters:
        - type: ResponseHeaderModifier
          responseHeaderModifier:
            add:
              - name: X-Proxy
                value: cloudflare-tunnel-gateway
      backendRefs:
        - name: api-v2
          port: 8080
          weight: 80
        - name: api-v2-canary
          port: 8080
          weight: 20
```

## Monitoring

The controller exposes `/metrics` on its dedicated metrics port. The proxy serves its own `/metrics` on the config API port while `proxy.metrics.enabled` is on, which is the default. With `proxy.configAPITLS.enabled` (the default) that port serves HTTPS. See [Metrics](../operations/metrics.md#proxy-data-plane-metrics) for the series.

Setting `serviceMonitor.enabled: true` renders a ServiceMonitor for the controller's `metrics` port and, while `proxy.metrics.enabled` is on, a second one for the proxy's `config-api` port. While config API TLS is on, the second one scrapes over HTTPS with `insecureSkipVerify`:

```yaml
serviceMonitor:
  enabled: true
```

## Troubleshooting

### Proxy pods not becoming ready

Check that the tunnel token is valid:

```bash
kubectl logs --selector app.kubernetes.io/component=proxy \
  --namespace cloudflare-tunnel-system
```

### Routes not updating

Verify the controller can reach the proxy config API:

```bash
kubectl get endpoints --selector app.kubernetes.io/component=proxy \
  --namespace cloudflare-tunnel-system
```

### Some routes answer HTTP 500 after a controller upgrade

A shared proxy whose `proxy.image.tag` lags the controller behaves like the per-Gateway case described in [Image older than the controller](per-gateway-isolation.md#operational-notes): a filter type it does not know makes it answer HTTP 500 (gRPC: `UNAVAILABLE`) for the requests that filter would have processed, while the rest of the pushed config applies. Move the proxy image forward to match the controller.

### Config API returns stale version

The controller pushes config atomically. Check controller logs for push errors:

```bash
kubectl logs --selector app.kubernetes.io/name=cloudflare-tunnel-gateway-controller \
  --namespace cloudflare-tunnel-system
```
