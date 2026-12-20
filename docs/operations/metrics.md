# Metrics & Alerting

The controller exposes Prometheus metrics for monitoring and alerting.

## Endpoints

| Endpoint | Port | Description |
|----------|------|-------------|
| `/metrics` | 8080 | Prometheus metrics |
| `/healthz` | 8081 | Liveness probe |
| `/readyz` | 8081 | Readiness probe |

## Available Metrics

### Route Synchronization Metrics

These metrics track the core synchronization of routes to Cloudflare Tunnel.

| Metric | Type | Labels | Description |
|--------|------|--------|-------------|
| `cftunnel_sync_duration_seconds` | Histogram | `status` | Duration of route sync operations |
| `cftunnel_synced_routes` | Gauge | `type` | Number of routes synced (http/grpc) |
| `cftunnel_ingress_rules` | Gauge | - | Total ingress rules in tunnel config |
| `cftunnel_failed_backend_refs` | Gauge | `type` | Failed backend references by route type |
| `cftunnel_sync_errors_total` | Counter | `error_type` | Sync errors by type |

A sustained run of failed `error_type="proxy_push"` pushes for one data plane also surfaces on the affected routes as a `cf.k8s.lex.la/ProxyConfigPushed=False` condition (plus a Warning Event), so a proxy that stops receiving config is visible on route status, not only on this counter. The condition clears on the first successful push. A push held back because the controller cannot read a backend's TLS, `appProtocol`, client certificate or `ReferenceGrant` inputs (see [Fail-closed enforcement](../gateway-api/limitations.md#fail-closed-enforcement)) counts here too but does not raise the condition: watch this counter, or the `proxy config not pushed` log line, to catch a data plane that has stopped receiving config that way. A push abandoned because the proxy already holds a newer config is not counted until it happens three times in a row for the same data plane; from the third on, each one counts here and toward the run of failures that raises the condition.

### Cloudflare API Metrics

Track Cloudflare API interactions for performance and reliability monitoring.

| Metric | Type | Labels | Description |
|--------|------|--------|-------------|
| `cftunnel_cloudflare_api_duration_seconds` | Histogram | `method`, `resource` | API call latency |
| `cftunnel_cloudflare_api_calls_total` | Counter | `method`, `resource`, `status` | API calls count |
| `cftunnel_cloudflare_api_errors_total` | Counter | `method`, `error_type` | API errors by type |
| `cftunnel_cloudflare_api_calls_skipped_total` | Counter | `method`, `resource` | Calls not made because the cached result was still current |

**Label values:**

- `method`: `get`, `list`, `update`
- `resource`: `tunnel_config`, `account`
- `status`: `success`, `error`
- `error_type`: `auth`, `rate_limit`, `timeout`, `server_error`, `network`

### Ingress Builder Metrics

Track the conversion of Gateway API routes to Cloudflare ingress rules.

| Metric | Type | Labels | Description |
|--------|------|--------|-------------|
| `cftunnel_ingress_build_duration_seconds` | Histogram | `type` | Rule building duration |
| `cftunnel_backend_ref_validation_total` | Counter | `type`, `result`, `reason` | Backend ref validation results |

### Controller Runtime Metrics

Built-in metrics from controller-runtime.

| Metric | Type | Description |
|--------|------|-------------|
| `controller_runtime_reconcile_total` | Counter | Total reconciliations per controller |
| `controller_runtime_reconcile_errors_total` | Counter | Total reconciliation errors |
| `controller_runtime_reconcile_time_seconds` | Histogram | Reconciliation duration |
| `controller_runtime_max_concurrent_reconciles` | Gauge | Max concurrent reconciles |
| `controller_runtime_active_workers` | Gauge | Current active workers |

### Workqueue Metrics

| Metric | Type | Description |
|--------|------|-------------|
| `workqueue_adds_total` | Counter | Items added to queue |
| `workqueue_depth` | Gauge | Current queue depth |
| `workqueue_queue_duration_seconds` | Histogram | Time in queue |
| `workqueue_work_duration_seconds` | Histogram | Processing time |
| `workqueue_retries_total` | Counter | Item retries |
| `workqueue_longest_running_processor_seconds` | Gauge | Longest running item |

### Go Runtime Metrics

| Metric | Type | Description |
|--------|------|-------------|
| `go_goroutines` | Gauge | Number of goroutines |
| `go_gc_duration_seconds` | Summary | GC pause duration |
| `go_memstats_alloc_bytes` | Gauge | Allocated memory |
| `go_memstats_heap_inuse_bytes` | Gauge | Heap in use |

### Process Metrics

| Metric | Type | Description |
|--------|------|-------------|
| `process_cpu_seconds_total` | Counter | CPU time used |
| `process_resident_memory_bytes` | Gauge | Resident memory |
| `process_open_fds` | Gauge | Open file descriptors |

### Proxy (Data-Plane) Metrics

The in-process L7 proxy serves its own exposition at `/metrics` on the config API port (8081, no auth — the endpoint carries no secrets; the Bearer token protects config writes). The chart's proxy ServiceMonitor scrapes it when `serviceMonitor.enabled` is set (and `proxy.metrics.enabled` is on — the template is gated on both); metrics are on by default and can be disabled with `proxy.metrics.enabled: false`. That ServiceMonitor selects only the ClusterIP proxy Service, which carries the `cf.k8s.lex.la/metrics: "true"` label. The headless proxy Service exposes the same `config-api` port for config pushes, and a scrape through both would count every pod twice, so a scrape config of your own should target the ClusterIP Service too. The same endpoint also surfaces the embedded cloudflared connector metrics (`cloudflared_*`, for example `cloudflared_tunnel_ha_connections`). With `proxy.configAPITLS.enabled` (the default) the port, and so this exposition, is served over HTTPS with a certificate from the controller's own CA, and the chart's ServiceMonitor scrapes it with `insecureSkipVerify`; a scrape config of your own needs the same — see [Config API TLS](../reference/security.md#config-api-tls).

On a multi-tenant shared plane the exposition reveals per-tenant hostname series to anything that can reach the pod, so the chart ships this NetworkPolicy on by default (`proxy.networkPolicy.enabled: true`) — it admits the config API port (and therefore `/metrics`) only from the controller pod itself. To keep Prometheus scraping working, admit your monitoring namespace too: add it to `proxy.networkPolicy.ingress.from` for the shared proxy, or set `proxy.networkPolicy.monitoringNamespaceSelector` for the per-Gateway data planes the controller renders. Where the CNI does not enforce NetworkPolicy this is a no-op and scraping is unaffected.

!!! warning "Strict CNIs and kubelet health probes"
    The proxy's liveness/readiness/startup probes also target the config API port, and they originate from the **node's kubelet** (host network), not from a pod — so a `namespaceSelector` ingress rule does not match them. Most CNIs (Calico, Cilium) permit node→pod health-check traffic regardless of NetworkPolicy, so probes work out of the box. A CNI configured to enforce policy on host→pod traffic will block them and CrashLoop the proxy; on such clusters add an ingress rule admitting the kubelet/node source for the config API port, or run with `proxy.networkPolicy.enabled: false`.

Series count scales with the number of CONFIGURED hostnames — a tenant can legitimately mint series by creating many hostnames under its allowed suffix, so budget Prometheus accordingly on hostname-heavy shared planes.

The `hostname` label always carries the MATCHED route hostname pattern (exact host, `*.suffix` wildcard pattern, or empty for default-bucket and unmatched requests) — never the raw client Host — so series cardinality is bounded by the pushed config.

| Metric | Type | Labels | Description |
|--------|------|--------|-------------|
| `cftunnel_proxy_requests_in_flight` | Gauge | — | Requests currently being served (excluding hijacked WebSocket sessions). The saturation signal for horizontal scaling. |
| `cftunnel_proxy_websocket_active_sessions` | Gauge | — | Live post-upgrade WebSocket sessions. |
| `cftunnel_proxy_request_duration_seconds` | Histogram | `hostname` | Wall time from arrival to response completion; WebSocket upgrades observe time-to-upgrade, not session lifetime. |
| `cftunnel_proxy_requests_total` | Counter | `hostname`, `status_class` | Completed exchanges by status class: `1xx`..`5xx`, `aborted` (no response written — e.g. client canceled first), `other` (handler wrote a status outside 100-599). A WebSocket upgrade counts as `1xx` at hijack time. A gRPC `UNAVAILABLE` the proxy sends on HTTP 200 in place of a 5xx counts as `5xx`; a grpc-status sent by a backend keeps the class of its HTTP status. A backend's non-gRPC answer to a gRPC request, which the proxy replaces with a gRPC status, counts in the class of the backend's HTTP status, so a 404 mapped to `UNIMPLEMENTED` counts as `4xx`. |
| `cftunnel_proxy_backend_errors_total` | Counter | `hostname`, `reason` | Backend dial/connect failures (`dial`, `timeout`, `tls`, `canceled`, `ws_dial`, `ws_handshake`, `other`). |
| `cftunnel_proxy_backend_retries_total` | Counter | `hostname`, `reason` | Backend attempts abandoned for another attempt under an HTTPRoute retry policy: `status` (the backend answered a listed status code), or for an attempt the backend never received: `dial` (connection refused, DNS failure, connect timeout), `tls` (the backend's certificate failed verification, or it does not speak TLS), `timeout` (TLS handshake timeout), `other` (an HTTP/2 stream refused or left out of a `GOAWAY`, or another failure before the connection was established). Counts retries, not requests: a request that succeeds on its third attempt adds 2. The final attempt's outcome is in `cftunnel_proxy_requests_total` and `cftunnel_proxy_backend_errors_total`. |
| `cftunnel_proxy_response_bytes_total` | Counter | `hostname` | Response body bytes written (post-hijack WebSocket bytes excluded). |
| `cftunnel_proxy_request_bytes_total` | Counter | `hostname` | Request body bytes read. |
| `cftunnel_proxy_handler_panics_total` | Counter | `site` | Panics the proxy recovered from instead of crashing: `request` (the request handler, tunnel mode), `websocket_copy` (a hijacked WebSocket session's copy goroutine), `mirror` (a RequestMirror dispatch). A contained panic leaves nothing else an operator would notice, so any increase is worth an alert. Client disconnects mid-response are routine and not counted. |
| `cftunnel_proxy_mirror_dropped_total` | Counter | — | RequestMirror copies dropped because the filter already had its dispatch limit in flight (`proxy.mirror.maxInFlight`, default 64). The primary request is unaffected. |
| `cftunnel_proxy_external_auth_total` | Counter | `outcome` | Requests an `ExternalAuth` filter decided: `allowed` (a `200`), `denied` (an answer from `300` up, relayed to the client) or `error` (no usable answer, the client got `403`) for a call to its authorization service, and `rejected` for a request refused before any call because of its body under `forwardBody` (`413` over `maxSize`, `408` not received in time, `400` unreadable, or a gRPC request). A request cut short because the client went away counts under none of them. All four series exist from startup; a sum over `outcome` counts decisions, so subtract `rejected` to count calls. A rising `error` rate means requests are being refused because the service is unreachable, slow or misbehaving. With `forwardBody`, receiving the body and the call share one 5-second bound, so a client that sends its body slowly leaves the call less time, and a call cut short that way counts under `error` too. A service that still answers but answers `5xx` counts under `denied`, so watch the `denied` rate as well; see [External Authorization](../guides/external-auth.md). |

#### Scaling the proxy on concurrency

The proxy is an I/O-bound L7 hop behind an outbound tunnel: CPU is a poor saturation proxy and there is no Service load balancer producing ingress signals. Scale on the in-flight gauge instead. Two ways to feed it to an HPA:

**KEDA** (Prometheus scaler):

```yaml
apiVersion: keda.sh/v1alpha1
kind: ScaledObject
metadata:
  name: proxy-inflight
spec:
  scaleTargetRef:
    name: <proxy-deployment>
  triggers:
    - type: prometheus
      metadata:
        serverAddress: http://prometheus.monitoring:9090
        query: sum(cftunnel_proxy_requests_in_flight{job="<release>-proxy"})
        threshold: "50"
```

**prometheus-adapter** (Pods metric for a native `autoscaling/v2` HPA):

```yaml
# prometheus-adapter values: expose the gauge through the custom-metrics API
rules:
  custom:
    - seriesQuery: 'cftunnel_proxy_requests_in_flight{namespace!="",pod!=""}'
      resources:
        overrides:
          namespace: {resource: "namespace"}
          pod: {resource: "pod"}
      metricsQuery: sum(<<.Series>>{<<.LabelMatchers>>}) by (<<.GroupBy>>)
```

Per-Gateway data planes render this HPA automatically when `GatewayConfig.spec.autoscaling` is set — see [Per-Gateway Isolation](../guides/per-gateway-isolation.md).

## Prometheus Configuration

### ServiceMonitor (Prometheus Operator)

```yaml
apiVersion: monitoring.coreos.com/v1
kind: ServiceMonitor
metadata:
  name: cloudflare-tunnel-gateway-controller
  namespace: cloudflare-tunnel-system
  labels:
    app.kubernetes.io/name: cloudflare-tunnel-gateway-controller
spec:
  selector:
    matchLabels:
      app.kubernetes.io/name: cloudflare-tunnel-gateway-controller
  endpoints:
    - port: metrics
      interval: 30s
      path: /metrics
```

### Scrape Config (Prometheus)

```yaml
scrape_configs:
  - job_name: cloudflare-tunnel-gateway-controller
    kubernetes_sd_configs:
      - role: endpoints
        namespaces:
          names:
            - cloudflare-tunnel-system
    relabel_configs:
      - source_labels: [__meta_kubernetes_service_name]
        action: keep
        regex: cloudflare-tunnel-gateway-controller
      - source_labels: [__meta_kubernetes_endpoint_port_name]
        action: keep
        regex: metrics
  - job_name: cloudflare-tunnel-gateway-controller-proxy
    # The proxy's /metrics shares the config API port, which serves HTTPS
    # while proxy.configAPITLS.enabled is on (the default). The CA sits only
    # in the controller's Secret, so the scrape skips verification.
    scheme: https
    tls_config:
      insecure_skip_verify: true
    kubernetes_sd_configs:
      - role: endpoints
        namespaces:
          names:
            - cloudflare-tunnel-system
    relabel_configs:
      - source_labels: [__meta_kubernetes_service_name]
        action: keep
        regex: cloudflare-tunnel-gateway-controller-proxy
      - source_labels: [__meta_kubernetes_endpoint_port_name]
        action: keep
        regex: config-api
```

With `proxy.configAPITLS.enabled: false` drop `scheme` and `tls_config` from the proxy job. The proxy NetworkPolicy, on by default, admits the config API port only from the controller, so list Prometheus in `proxy.networkPolicy.ingress.from` as well.

## PromQL Queries

### Route Sync Performance

```promql
# Sync duration P95
histogram_quantile(0.95,
  sum(rate(cftunnel_sync_duration_seconds_bucket[5m])) by (le)
)

# Sync error rate
sum(rate(cftunnel_sync_errors_total[5m])) by (error_type)

# Routes synced by type
sum(cftunnel_synced_routes) by (type)

# Total ingress rules
cftunnel_ingress_rules

# Failed backend references
sum(cftunnel_failed_backend_refs) by (type)
```

### Cloudflare API Health

```promql
# API success rate
sum(rate(cftunnel_cloudflare_api_calls_total{status="success"}[5m]))
/
sum(rate(cftunnel_cloudflare_api_calls_total[5m]))

# API latency P99
histogram_quantile(0.99,
  sum(rate(cftunnel_cloudflare_api_duration_seconds_bucket[5m])) by (le, method)
)

# API errors by type
sum(rate(cftunnel_cloudflare_api_errors_total[5m])) by (method, error_type)
```

### Reconciliation Rate

```promql
# Reconciliations per second by controller
sum(rate(controller_runtime_reconcile_total[5m])) by (controller)

# Error rate
sum(rate(controller_runtime_reconcile_errors_total[5m])) by (controller)

# Error percentage
sum(rate(controller_runtime_reconcile_errors_total[5m])) by (controller)
/
sum(rate(controller_runtime_reconcile_total[5m])) by (controller)
* 100
```

### Reconciliation Latency

```promql
# P50 latency
histogram_quantile(0.50,
  sum(rate(controller_runtime_reconcile_time_seconds_bucket[5m])) by (le, controller)
)

# P95 latency
histogram_quantile(0.95,
  sum(rate(controller_runtime_reconcile_time_seconds_bucket[5m])) by (le, controller)
)

# P99 latency
histogram_quantile(0.99,
  sum(rate(controller_runtime_reconcile_time_seconds_bucket[5m])) by (le, controller)
)
```

### Queue Health

```promql
# Queue depth (should be low)
workqueue_depth{name=~".*gateway.*|.*httproute.*"}

# Average time in queue
sum(workqueue_queue_duration_seconds_sum) by (name)
/
sum(workqueue_queue_duration_seconds_count) by (name)

# Processing time
sum(workqueue_work_duration_seconds_sum) by (name)
/
sum(workqueue_work_duration_seconds_count) by (name)
```

### Resource Usage

```promql
# Memory usage
process_resident_memory_bytes{job="cloudflare-tunnel-gateway-controller"}

# CPU usage
rate(process_cpu_seconds_total{job="cloudflare-tunnel-gateway-controller"}[5m])

# Goroutines
go_goroutines{job="cloudflare-tunnel-gateway-controller"}
```

## Alerting Rules

```yaml
apiVersion: monitoring.coreos.com/v1
kind: PrometheusRule
metadata:
  name: cloudflare-tunnel-gateway-controller
  namespace: cloudflare-tunnel-system
spec:
  groups:
    - name: cloudflare-tunnel-sync
      rules:
        - alert: CloudflareTunnelSyncErrors
          expr: |
            sum(increase(cftunnel_sync_errors_total{error_type!="proxy_push"}[15m])) > 0
          for: 15m
          labels:
            severity: warning
          annotations:
            summary: "Sync errors for 15 minutes"
            description: "A failing tunnel document write, such as a revoked API token, shows up only here, in TunnelDocumentWriteFailed Events and in the controller log"

        - alert: CloudflareTunnelProxyPushFailing
          expr: |
            sum(increase(cftunnel_sync_errors_total{error_type="proxy_push"}[15m])) > 0
          for: 15m
          labels:
            severity: warning
          annotations:
            summary: "Proxy config pushes failing or held back"
            description: "Counts every failed proxy push; a push abandoned because the proxy already holds a newer config counts only from the third in a row; a push held back while backend inputs cannot be read does not set ProxyConfigPushed=False on routes, so this counter is where it shows"

        - alert: CloudflareTunnelSyncSlow
          expr: |
            histogram_quantile(0.95,
              sum(rate(cftunnel_sync_duration_seconds_bucket[5m])) by (le)
            ) > 10
          for: 10m
          labels:
            severity: warning
          annotations:
            summary: "Slow route synchronization"
            description: "P95 sync duration is {{ $value | humanizeDuration }}"

        - alert: CloudflareTunnelFailedBackendRefs
          expr: |
            sum(cftunnel_failed_backend_refs) > 0
          for: 15m
          labels:
            severity: warning
          annotations:
            summary: "Failed backend references"
            description: "{{ $value }} backend references are failing validation"

    - name: cloudflare-tunnel-api
      rules:
        - alert: CloudflareTunnelAPIErrors
          expr: |
            sum(rate(cftunnel_cloudflare_api_errors_total[5m])) by (error_type) > 0
          for: 5m
          labels:
            severity: critical
          annotations:
            summary: "Cloudflare API errors"
            description: "{{ $labels.error_type }} errors: {{ $value | humanize }}/sec"

        - alert: CloudflareTunnelAPISlow
          expr: |
            histogram_quantile(0.99,
              sum(rate(cftunnel_cloudflare_api_duration_seconds_bucket[5m])) by (le)
            ) > 10
          for: 10m
          labels:
            severity: warning
          annotations:
            summary: "Cloudflare API latency high"
            description: "P99 API latency is {{ $value | humanizeDuration }}"

        - alert: CloudflareTunnelAPIRateLimited
          expr: |
            sum(rate(cftunnel_cloudflare_api_errors_total{error_type="rate_limit"}[5m])) > 0
          for: 2m
          labels:
            severity: critical
          annotations:
            summary: "Cloudflare API rate limited"
            description: "Controller is being rate limited by Cloudflare API"

    - name: cloudflare-tunnel-controller
      rules:
        - alert: CloudflareTunnelControllerHighErrorRate
          expr: |
            sum(rate(controller_runtime_reconcile_errors_total[5m])) by (controller)
            /
            sum(rate(controller_runtime_reconcile_total[5m])) by (controller)
            > 0.1
          for: 5m
          labels:
            severity: warning
          annotations:
            summary: "High reconciliation error rate"
            description: "Controller {{ $labels.controller }} has error rate {{ $value | humanizePercentage }}"

        - alert: CloudflareTunnelControllerSlowReconciliation
          expr: |
            histogram_quantile(0.99,
              sum(rate(controller_runtime_reconcile_time_seconds_bucket[5m])) by (le, controller)
            ) > 30
          for: 10m
          labels:
            severity: warning
          annotations:
            summary: "Slow reconciliation"
            description: "Controller {{ $labels.controller }} P99 latency is {{ $value | humanizeDuration }}"

        - alert: CloudflareTunnelControllerQueueBacklog
          expr: workqueue_depth{name=~".*gateway.*|.*httproute.*"} > 100
          for: 5m
          labels:
            severity: warning
          annotations:
            summary: "Workqueue backlog"
            description: "Queue {{ $labels.name }} has {{ $value }} items pending"

        - alert: CloudflareTunnelControllerDown
          expr: up{job="cloudflare-tunnel-gateway-controller"} == 0
          for: 2m
          labels:
            severity: critical
          annotations:
            summary: "Controller is down"
            description: "Cloudflare Tunnel Gateway Controller is not responding"

        - alert: CloudflareTunnelControllerHighMemory
          expr: |
            process_resident_memory_bytes{job="cloudflare-tunnel-gateway-controller"}
            > 512 * 1024 * 1024
          for: 10m
          labels:
            severity: warning
          annotations:
            summary: "High memory usage"
            description: "Controller using {{ $value | humanize1024 }}B memory"
```

## Grafana Dashboard

Example dashboard panels:

```json
{
  "title": "Cloudflare Tunnel Gateway Controller",
  "panels": [
    {
      "title": "Routes Synced",
      "type": "stat",
      "gridPos": { "x": 0, "y": 0, "w": 6, "h": 4 },
      "targets": [
        {
          "expr": "sum(cftunnel_synced_routes) by (type)",
          "legendFormat": "{{ type }}"
        }
      ]
    },
    {
      "title": "Ingress Rules",
      "type": "stat",
      "gridPos": { "x": 6, "y": 0, "w": 6, "h": 4 },
      "targets": [
        {
          "expr": "cftunnel_ingress_rules"
        }
      ]
    },
    {
      "title": "Failed Backend Refs",
      "type": "stat",
      "gridPos": { "x": 12, "y": 0, "w": 6, "h": 4 },
      "targets": [
        {
          "expr": "sum(cftunnel_failed_backend_refs)",
          "legendFormat": "failed"
        }
      ],
      "fieldConfig": {
        "defaults": {
          "thresholds": {
            "steps": [
              { "value": 0, "color": "green" },
              { "value": 1, "color": "red" }
            ]
          }
        }
      }
    },
    {
      "title": "Sync Duration (P95)",
      "type": "timeseries",
      "gridPos": { "x": 0, "y": 4, "w": 12, "h": 8 },
      "targets": [
        {
          "expr": "histogram_quantile(0.95, sum(rate(cftunnel_sync_duration_seconds_bucket[5m])) by (le))",
          "legendFormat": "p95"
        },
        {
          "expr": "histogram_quantile(0.50, sum(rate(cftunnel_sync_duration_seconds_bucket[5m])) by (le))",
          "legendFormat": "p50"
        }
      ],
      "fieldConfig": {
        "defaults": { "unit": "s" }
      }
    },
    {
      "title": "Cloudflare API Latency",
      "type": "timeseries",
      "gridPos": { "x": 12, "y": 4, "w": 12, "h": 8 },
      "targets": [
        {
          "expr": "histogram_quantile(0.99, sum(rate(cftunnel_cloudflare_api_duration_seconds_bucket[5m])) by (le, method))",
          "legendFormat": "p99 {{ method }}"
        }
      ],
      "fieldConfig": {
        "defaults": { "unit": "s" }
      }
    },
    {
      "title": "API Calls/sec",
      "type": "timeseries",
      "gridPos": { "x": 0, "y": 12, "w": 12, "h": 8 },
      "targets": [
        {
          "expr": "sum(rate(cftunnel_cloudflare_api_calls_total[5m])) by (method, status)",
          "legendFormat": "{{ method }} ({{ status }})"
        }
      ]
    },
    {
      "title": "Sync Errors/sec",
      "type": "timeseries",
      "gridPos": { "x": 12, "y": 12, "w": 12, "h": 8 },
      "targets": [
        {
          "expr": "sum(rate(cftunnel_sync_errors_total[5m])) by (error_type)",
          "legendFormat": "{{ error_type }}"
        }
      ]
    },
    {
      "title": "Reconciliations/sec",
      "type": "timeseries",
      "gridPos": { "x": 0, "y": 20, "w": 12, "h": 8 },
      "targets": [
        {
          "expr": "sum(rate(controller_runtime_reconcile_total[5m])) by (controller)",
          "legendFormat": "{{ controller }}"
        }
      ]
    },
    {
      "title": "Reconciliation Latency",
      "type": "timeseries",
      "gridPos": { "x": 12, "y": 20, "w": 12, "h": 8 },
      "targets": [
        {
          "expr": "histogram_quantile(0.95, sum(rate(controller_runtime_reconcile_time_seconds_bucket[5m])) by (le, controller))",
          "legendFormat": "p95 {{ controller }}"
        }
      ],
      "fieldConfig": {
        "defaults": { "unit": "s" }
      }
    },
    {
      "title": "Queue Depth",
      "type": "timeseries",
      "gridPos": { "x": 0, "y": 28, "w": 12, "h": 8 },
      "targets": [
        {
          "expr": "workqueue_depth",
          "legendFormat": "{{ name }}"
        }
      ]
    },
    {
      "title": "Memory Usage",
      "type": "stat",
      "gridPos": { "x": 12, "y": 28, "w": 6, "h": 4 },
      "targets": [
        {
          "expr": "process_resident_memory_bytes{job=\"cloudflare-tunnel-gateway-controller\"}"
        }
      ],
      "fieldConfig": {
        "defaults": { "unit": "bytes" }
      }
    },
    {
      "title": "Goroutines",
      "type": "stat",
      "gridPos": { "x": 18, "y": 28, "w": 6, "h": 4 },
      "targets": [
        {
          "expr": "go_goroutines{job=\"cloudflare-tunnel-gateway-controller\"}"
        }
      ]
    }
  ]
}
```

## Health Checks

### Liveness Probe

```bash
curl http://localhost:8081/healthz
# Returns: ok
```

### Readiness Probe

```bash
curl http://localhost:8081/readyz
# Returns: ok
```

### Kubernetes Configuration

```yaml
livenessProbe:
  httpGet:
    path: /healthz
    port: 8081
  initialDelaySeconds: 15
  periodSeconds: 20

readinessProbe:
  httpGet:
    path: /readyz
    port: 8081
  initialDelaySeconds: 5
  periodSeconds: 10
```
