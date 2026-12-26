# Controller Options

This document describes all configuration options for the controller binary. For Helm chart values, see [Helm Values](helm-values.md).

## Command Line Flags

| Flag | Environment Variable | Default | Description |
|------|---------------------|---------|-------------|
| `--controller-name` | `CF_CONTROLLER_NAME` | `cf.k8s.lex.la/tunnel-controller` | Controller name matching GatewayClass spec.controllerName |
| `--cluster-domain` | `CF_CLUSTER_DOMAIN` | (auto-detect) | Kubernetes cluster domain. Also appended to any `--proxy-endpoints` host ending in `.svc` |
| `--metrics-addr` | `CF_METRICS_ADDR` | `:8080` | Metrics endpoint address |
| `--health-addr` | `CF_HEALTH_ADDR` | `:8081` | Health probe endpoint address |
| `--log-level` | `CF_LOG_LEVEL` | `info` | Log level (`debug`, `info`, `warn`, `error`); any other value refuses to start |
| `--log-format` | `CF_LOG_FORMAT` | `json` | Log format (json, text) |
| `--leader-elect` | `CF_LEADER_ELECT` | `false` | Enable leader election for HA |
| `--leader-election-namespace` | `CF_LEADER_ELECTION_NAMESPACE` | | Namespace for leader election lease |
| `--leader-election-name` | `CF_LEADER_ELECTION_NAME` | `cloudflare-tunnel-gateway-controller-leader` | Leader election lease name |
| `--proxy-endpoints` | `CF_PROXY_ENDPOINTS` | | Proxy config API endpoints for L7 proxy sync (required). Repeat the flag or comma-separate the URLs; the environment variable takes a comma-separated list (`CF_PROXY_ENDPOINTS=http://a:8081/config,http://b:8081/config`). A host ending in `.svc` gets the resolved cluster domain appended, which is how the chart passes the proxy's headless Service. The Service each one names has requirements, see [Proxy Endpoints](#proxy-endpoints) |
| `--proxy-auth-token` | `CF_PROXY_AUTH_TOKEN` | | Bearer token for proxy config push authentication, as a direct value. For callers outside the chart only -- the chart always sets `--proxy-auth-secret-ref` instead, for both the bring-your-own and generated cases. Overridden by `--proxy-auth-secret-ref` when both are set |
| `--proxy-auth-secret-ref` | `CF_PROXY_AUTH_SECRET_REF` | | Shared-proxy config-API auth-token Secret to resolve, in `<namespace>/<name>` form, and use for the controller's own push auth. Resolved directly via the API, not a pod-level `secretKeyRef` (which the controller creating its own dependency would deadlock on). The single mechanism the chart uses for both the bring-your-own and generated cases; combine with `--proxy-auth-secret-generate` |
| `--proxy-auth-secret-key` | `CF_PROXY_AUTH_SECRET_KEY` | `auth-token` | Data key to read within the `--proxy-auth-secret-ref` Secret |
| `--proxy-auth-secret-generate` | `CF_PROXY_AUTH_SECRET_GENERATE` | `false` | Allow creating the `--proxy-auth-secret-ref` Secret (with a random token) when it does not exist. `false` is the bring-your-own contract: the Secret must already exist. The chart sets this `true` only when `proxy.authTokenSecretRef.name` is empty |
| `--proxy-config-ca-secret` | `CF_PROXY_CONFIG_CA_SECRET` | | Config API CA Secret in `<namespace>/<name>` form. Setting it turns on config API TLS: the controller creates the CA once, issues every data plane's serving certificate from it, and pushes only to planes presenting one (`https://` endpoints only). Empty keeps the plaintext push and creates nothing. Set together with `--proxy-config-tls-secret`; the chart sets both when `proxy.configAPITLS.enabled` is `true` |
| `--proxy-config-tls-secret` | `CF_PROXY_CONFIG_TLS_SECRET` | | Shared data plane's config API serving-certificate Secret in `<namespace>/<name>` form, created and renewed in place by the controller and mounted by the shared proxy. Set together with `--proxy-config-ca-secret` |
| `--proxy-token-secret` | `CF_PROXY_TOKEN_SECRET` | | Tunnel-token Secret to watch in `<namespace>/<name>` form; the controller rolls the proxy Deployment when the Secret data changes. Empty disables the watcher |
| `--proxy-deployment-label` | `CF_PROXY_DEPLOYMENT_LABEL` | `app.kubernetes.io/component=proxy` | Label selector (`key=value`) identifying the proxy Deployment(s) to roll on tunnel-token change. Per-Gateway data planes (Deployments controlled by a Gateway) are skipped: they roll when the token Secret their GatewayConfig names changes |
| `--proxy-deployment-name` | `CF_PROXY_DEPLOYMENT_NAME` | | Exact Deployment name to roll on tunnel-token change, within the `--proxy-deployment-label` matches. The chart passes its own proxy's name when `perGatewayDataPlanes.enabled=false`, so a second release's proxy sharing the namespace (which matches the generic label too) is never touched — under that mode's namespace-scoped RBAC, patching it would be Forbidden anyway. With the planes on the chart leaves it unset and selection is by label only. Empty keeps label-only selection |
| `--tunnel-protocol` | `CF_TUNNEL_PROTOCOL` | `auto` | Edge transport protocol (`auto`, `http2`, `quic`); used to warn when GRPCRoutes are present on an explicit `quic` tunnel |
| `--ws-idle-timeout` | `CF_WS_IDLE_TIMEOUT` | | Idle bound (Go duration) rendered onto per-Gateway data planes: an established WebSocket session carrying no bytes in either direction for this long is closed. Empty leaves the proxy's own 1h default. The chart passes `proxy.websocket.idleTimeout` here, so one value covers the shared plane and the per-Gateway ones |
| `--proxy-token-from-file` | `CF_PROXY_TOKEN_FROM_FILE` | `false` | Render per-Gateway data planes with the connector token as a mounted Secret file named by `TUNNEL_TOKEN_FILE` instead of a `TUNNEL_TOKEN` env var. Needs a proxy image that supports `TUNNEL_TOKEN_FILE`, including every `GatewayConfig.spec.image`. The chart passes it from `proxy.tunnelTokenFromFile`, so the shared plane and the dedicated ones always agree |
| `--proxy-config-api-port` | `CF_PROXY_CONFIG_API_PORT` | `8081` | Config-API port per-Gateway data planes listen on, rendered into their container port, headless Service and NetworkPolicy, and used for the controller's pushes to them. The chart passes `proxy.configAPIPort` here when it is not 8081, so one value covers the shared plane and the per-Gateway ones |
| `--proxy-log-level` | `CF_PROXY_LOG_LEVEL` | | Log level (`debug`, `info`, `warn`, `error`) rendered onto per-Gateway data planes. Empty leaves the proxy's own default, `info`; any other value refuses to start. The chart passes `proxy.logLevel` here when it is not `info`, so one value covers the shared plane and the per-Gateway ones; GatewayConfig has no field for it |
| `--mirror-max-in-flight` | `CF_MIRROR_MAX_IN_FLIGHT` | `0` | Mirror dispatches each `RequestMirror` filter may keep in flight, rendered onto per-Gateway data planes. `0` or less leaves the proxy's own default of 64. The chart passes `proxy.mirror.maxInFlight` here, so one value covers the shared plane and the per-Gateway ones |
| `--proxy-allow-x-original-host` | `CF_PROXY_ALLOW_X_ORIGINAL_HOST` | `false` | Render per-Gateway data planes that trust the client-supplied `X-Original-Host` header, and `X-Original-Proto` / `X-Original-Port` as the request scheme and port. Test deployments only ([details](../guides/l7-proxy.md)). The chart passes `proxy.allowXOriginalHost` here, so one value covers the shared plane and the per-Gateway ones; GatewayConfig has no field for it |
| `--tracing-enabled` | `CF_TRACING_ENABLED` | `false` | Enable OpenTelemetry distributed tracing |
| `--tracing-endpoint` | `CF_TRACING_ENDPOINT` | | OTLP/gRPC collector endpoint; see [endpoint forms](../operations/tracing.md#endpoint-forms) (defers to `OTEL_EXPORTER_OTLP_ENDPOINT` when empty) |
| `--tracing-sample-rate` | `CF_TRACING_SAMPLE_RATE` | `1.0` | Head-sampling probability in `[0,1]` |
| `--proxy-image` | `CF_PROXY_IMAGE` | | Container image for per-Gateway rendered proxy Deployments ([per-Gateway isolation](../guides/per-gateway-isolation.md)). When BOTH this flag and the `GatewayConfig.spec.image` override are empty, rendering is skipped and the Gateway surfaces a Warning Event instead of a data plane. The Helm chart always sets it; manual installs should pass it (or set `spec.image` per GatewayConfig) |
| `--per-gateway-data-planes` | `CF_PER_GATEWAY_DATA_PLANES` | `true` | Serve per-Gateway dedicated data planes ([per-Gateway isolation](../guides/per-gateway-isolation.md)). `false` skips the infra reconciler entirely and refuses any Gateway requesting a dedicated plane with `Accepted=False/PerGatewayDataPlanesDisabled` — for installations whose RBAC leaves out the cluster-wide writes dedicated planes need (the chart's `perGatewayDataPlanes.enabled=false`). Set `--secret-namespaces` alongside it when the Secret RBAC is namespace-scoped. Tear down existing dedicated planes before switching to `false`: a leftover plane cannot be removed any more and keeps serving its last-pushed routes (an Error is logged per leftover at startup) |
| `--secret-namespaces` | `CF_SECRET_NAMESPACES` | | Comma-separated namespaces the controller's Secret cache (informers and cached reads) is restricted to; the controller's own namespace is always included. Set together with namespace-scoped Secret RBAC when per-Gateway data planes are off — a Secret read outside the list fails closed. Empty keeps the cluster-wide cache. The chart passes the release namespace, the Cloudflare credentials Secret's namespace and `perGatewayDataPlanes.extraSecretNamespaces` |
| `--hostname-ownership-enforce` | `CF_HOSTNAME_OWNERSHIP_ENFORCE` | `false` | Controller-side hostname-ownership layer: routes whose hostnames fall outside their namespace's allowed-suffix label are rejected (`HostnameNotPermitted`) and never programmed, and a Gateway listener or ListenerSet entry whose hostname does is not accepted and owns no host. Independent of the chart's `ValidatingAdmissionPolicy` — see [Multi-Tenancy](../guides/multi-tenancy.md) |
| `--hostname-ownership-label-key` | `CF_HOSTNAME_OWNERSHIP_LABEL_KEY` | `cf.k8s.lex.la/hostname-suffix` | Namespace label carrying the tenant's allowed hostname suffix |
| `--hostname-ownership-namespace-selector` | `CF_HOSTNAME_OWNERSHIP_NAMESPACE_SELECTOR` | | Label selector (kubectl syntax) scoping which namespaces are policed; empty polices every namespace (fail-closed) |
| `--controller-pod-selector` | `CF_CONTROLLER_POD_SELECTOR` | | Label selector (kubectl syntax) identifying this controller's own pods, AND'd with the controller namespace in the rendered per-Gateway NetworkPolicy; empty admits every pod in that namespace. The chart sets it from the controller's own labels. A value that does not parse fails the start, with `--per-gateway-data-planes=false` too |
| `--monitoring-namespace-selector` | `CF_MONITORING_NAMESPACE_SELECTOR` | | Label selector (kubectl syntax) for namespaces additionally allowed to reach a per-Gateway proxy's config-API/metrics port in the rendered NetworkPolicy; empty admits the controller pod only — see [Per-Gateway Isolation](../guides/per-gateway-isolation.md). A value that does not parse fails the start, with `--per-gateway-data-planes=false` too |
| `--render-network-policy` | `CF_RENDER_NETWORK_POLICY` | `true` | Render the per-Gateway config-API NetworkPolicy. Wired from the chart's `proxy.networkPolicy.enabled`. Set `false` on strict CNIs where node-sourced kubelet probes are blocked by the policy's `namespaceSelector` ingress rule; a previously-rendered policy is then deleted |
| `--shared-proxy-egress-restricted` | `CF_SHARED_PROXY_EGRESS_RESTRICTED` | `false` | The shared proxy runs with restricted egress. Wired from the chart's `proxy.networkPolicy.enabled` and `proxy.networkPolicy.egressRestricted`, true only when both are on. A class with a dedicated plane and without [`restrictPerGatewayEgress`](gatewayclassconfig.md#specrestrictpergatewayegress-optional) then gets one advisory Warning Event on its GatewayClass and one `warn` log line per controller start |
| `--cloudflare-ip-ranges` | `CF_CLOUDFLARE_IP_RANGES` | | Cloudflare edge CIDRs, comma-separated on the flag and space-separated in the environment variable, for the restricted egress policy of the per-Gateway data planes of a class with [`restrictPerGatewayEgress`](gatewayclassconfig.md#specrestrictpergatewayegress-optional). Wired from the chart's `networkPolicy.cloudflareIpRanges`. Host bits are cleared. With none, or with an entry that is not a CIDR, the first of which is logged at start, such a class's dedicated-plane Gateways are refused with `InvalidParameters`; the controller starts either way and other classes are not affected |

For full distributed-tracing setup, see [Distributed Tracing](../operations/tracing.md).

## Proxy Endpoints

Each `--proxy-endpoints` URL names the Service the controller pushes proxy config to. The chart passes its own headless proxy Service, and the controller renders one per Gateway data plane; both meet the requirements below. A Service you bring yourself must meet them too.

- It is headless (`clusterIP: None`), so its name resolves to every proxy pod. A ClusterIP Service name resolves to one virtual IP, so each push reaches a single pod and the other replicas never get a config.
- It sets `publishNotReadyAddresses: true`, so DNS also returns NotReady pods. A joining proxy stays NotReady until it has its first config, so without the setting DNS never returns it and it never receives that config.
- Its name resolves through the controller's own DNS. A name that only an egress proxy set in `HTTP_PROXY`/`HTTPS_PROXY` can resolve fails the push instead of being sent through that proxy.

## Environment Variables

All flags can be set via environment variables with the `CF_` prefix. Dashes in flag names are replaced with underscores.

Examples:

- `--controller-name` → `CF_CONTROLLER_NAME`
- `--log-level` → `CF_LOG_LEVEL`
- `--leader-elect` → `CF_LEADER_ELECT`

## Cluster Domain Auto-Detection

The controller automatically detects the Kubernetes cluster domain from `/etc/resolv.conf` search domains. If detection fails, it falls back to `cluster.local`.

To override auto-detection:

```bash
--cluster-domain=my-cluster.local
```

Or via environment variable:

```bash
CF_CLUSTER_DOMAIN=my-cluster.local
```

## Leader Election

The binary starts with leader election off; the Helm chart and the manifests under `deploy/` turn it on:

```bash
--leader-elect=true
```

Only the leader processes events; other replicas remain on standby for automatic failover. The lease lives in the controller's namespace unless `--leader-election-namespace` names another. The chart names the lease `<fullname>-leader`, so two releases in one namespace do not share it; `leaderElection.leaseName` overrides the name. The controller creates the Lease, so `helm uninstall` leaves it behind; nothing reads it, and a later install with the same release name takes it over.

A controller does not release its lease when it stops, and a candidate counts the 15-second lease duration from when it first saw the current lease, not from the lease's renew time. On one replica, after a rollout or after the leader pod is deleted, the new pod therefore reconciles nothing for at least 15 seconds after it starts, however old the lease is. With several replicas a standby takes over about 15 seconds after the old leader's last renewal. Routing is not affected meanwhile, since the proxy pods serve requests from the configuration they were last pushed. Every pod reports Ready whether or not it holds the lease, so a standby never stalls a rollout or a PodDisruptionBudget. A leader that cannot renew its lease for longer than the renew deadline, 10 seconds, for instance while the API server is unreachable, exits with an error and is restarted; a controller without leader election keeps running through the outage. No controller can start while the API server is unreachable, so the restarted leader goes into `CrashLoopBackOff` until it is back. On a single-node cluster whose API server is often down for longer than the renew deadline, one replica with leader election off avoids those restarts.

Without leader election nothing stops two controller processes from acting at once: each pushes proxy config, writes status and, unless no-API mode is on, writes the tunnel ingress document. Run exactly one replica then, rolled with `maxSurge: 0` and `maxUnavailable: 1`, so a rollout scales the old pod away before it adds the new one. The Helm chart renders that strategy for the controller Deployment whatever `leaderElection.enabled` says: it also keeps the rollout that turns leader election on from running an old pod started without it next to a new one holding the lease. The two pods still overlap while the old one shuts down: on SIGTERM the controller cancels the work in flight, so its pushes and API writes fail, and the kubelet kills it once `terminationGracePeriodSeconds` runs out. On a node that has lost contact with the API server the kubelet never acts on the deletion, and the old controller keeps running until the node comes back. The proxy Deployment rolls as before; requests keep flowing while the controller restarts.

```mermaid
flowchart LR
    subgraph Replicas
        R1[Replica 1<br/>Leader]
        R2[Replica 2<br/>Standby]
        R3[Replica 3<br/>Standby]
    end

    LEASE[(Lease)]

    R1 -->|holds| LEASE
    R2 -.->|watches| LEASE
    R3 -.->|watches| LEASE
```

## Logging

### Log Levels

| Level | Description |
|-------|-------------|
| `debug` | Detailed debugging information |
| `info` | Normal operational messages |
| `warn` | Warning conditions |
| `error` | Error conditions |

### Log Formats

| Format | Description |
|--------|-------------|
| `json` | Structured JSON logs (recommended for production) |
| `text` | Human-readable text logs (useful for development) |

Example JSON log:

```json
{
  "level": "info",
  "ts": "2024-01-15T10:30:00Z",
  "msg": "HTTPRoute reconciled",
  "route": "default/my-app",
  "hostnames": ["app.example.com"]
}
```

## Health Endpoints

The controller exposes health endpoints for Kubernetes probes:

| Endpoint | Port | Description |
|----------|------|-------------|
| `/healthz` | 8081 | Liveness probe |
| `/readyz` | 8081 | Readiness probe |

These are used by Kubernetes to determine pod health:

```yaml
livenessProbe:
  httpGet:
    path: /healthz
    port: 8081
readinessProbe:
  httpGet:
    path: /readyz
    port: 8081
```

## Metrics Endpoint

The controller exposes Prometheus metrics on the metrics port:

| Endpoint | Port | Description |
|----------|------|-------------|
| `/metrics` | 8080 | Prometheus metrics |

See [Metrics & Alerting](../operations/metrics.md) for available metrics.
