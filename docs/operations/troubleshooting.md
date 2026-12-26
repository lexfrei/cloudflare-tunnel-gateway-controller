# Troubleshooting

This guide helps diagnose and resolve common issues with the Cloudflare Tunnel Gateway Controller.

## Quick Diagnostics

```bash
# Check controller status
kubectl get pods --namespace cloudflare-tunnel-system

# View controller logs
kubectl logs --namespace cloudflare-tunnel-system \
  deployment/cloudflare-tunnel-gateway-controller

# Check Gateway status
kubectl get gateway --all-namespaces

# Check HTTPRoute status
kubectl get httproute --all-namespaces
```

## Installation Issues

### Schema Validation Errors

**Problem**: `values don't meet the specifications of the schema`

**Common causes**:

1. Empty `tunnelID`:

    ```text
    Error: execution error at (...gatewayclassconfig.yaml:...): gatewayClassConfig.tunnelID is required
    ```

    **Solution**: Provide a valid Tunnel ID from Cloudflare Zero Trust Dashboard

2. Invalid characters in `tunnelID`:

    ```text
    Error: at '/gatewayClassConfig/tunnelID': pattern mismatch
    ```

    **Solution**: Use a valid UUID from the Cloudflare Zero Trust Dashboard (format: `xxxxxxxx-xxxx-xxxx-xxxx-xxxxxxxxxxxx` with lowercase hex digits a-f and 0-9 only)

3. Missing API credentials:

    ```text
    Error: execution error at (...gatewayclassconfig.yaml:...): gatewayClassConfig.cloudflareCredentialsSecretRef.name is required (or set gatewayClassConfig.noAPIMode=true to run without Cloudflare API credentials)
    ```

    **Solution**: Set `gatewayClassConfig.cloudflareCredentialsSecretRef.name` to the name of a Secret containing an `api-token` key. To run without Cloudflare API credentials on purpose, set `gatewayClassConfig.noAPIMode: true` instead and leave the reference empty (see [no-API mode](../configuration/gatewayclassconfig.md#no-api-mode)); setting both fails the render.

4. Missing proxy tunnel token:

    ```text
    Error: execution error at (...deployment-proxy.yaml:41:18): proxy.tunnelTokenSecretRef.name is required
    ```

    **Solution**: Set `proxy.tunnelTokenSecretRef.name` to the name of a Secret containing a `tunnel-token` key (see Getting Started / Prerequisites). This field is required on every install, before any `gatewayClassConfig.*` value.

**Verification**:

```bash
# Validate values before installation
helm lint charts/cloudflare-tunnel-gateway-controller --values my-values.yaml

# Dry-run installation
helm install --dry-run --debug my-release \
  oci://ghcr.io/lexfrei/charts/cloudflare-tunnel-gateway-controller \
  --values my-values.yaml
```

## Pod Startup Problems

### CrashLoopBackOff

**Diagnosis**:

```bash
kubectl get pods --namespace cloudflare-tunnel-system

kubectl logs --namespace cloudflare-tunnel-system \
  deployment/cloudflare-tunnel-gateway-controller

kubectl describe pod --namespace cloudflare-tunnel-system \
  --selector app.kubernetes.io/name=cloudflare-tunnel-gateway-controller
```

**Common causes**:

| Error | Cause | Solution |
|-------|-------|----------|
| `secret not found` | Missing secret | Create required secret |
| `read-only file system` | Security context issue | Check emptyDir volumes |

### Config API Auth Secret Missing or Broken

**Symptoms**:

- Controller pod in `CrashLoopBackOff` immediately after startup, before it reconciles anything
- Every Gateway managed by this controller loses reconciliation, not just one
- If a proxy pod is also (re)starting against the same broken Secret, it crash-loops too instead of serving anything unauthenticated

**Diagnosis**:

```bash
kubectl logs --namespace cloudflare-tunnel-system \
  deployment/cloudflare-tunnel-gateway-controller
```

```text
error: failed to run controller: resolving shared-proxy auth secret: cloudflare-tunnel-system/cloudflare-tunnel-gateway-controller-proxy-auth-token key "auth-token": shared-proxy auth secret exists but has no usable value at the expected key
```

A proxy pod hitting the same broken Secret on its own startup logs (JSON, via its structured logger) instead:

```bash
kubectl logs --namespace cloudflare-tunnel-system \
  --selector app.kubernetes.io/component=proxy
```

```text
{"time":"...","level":"ERROR","msg":"refusing to start with a broken config-API auth configuration","error":"PROXY_AUTH_TOKEN is set but empty"}
```

**Cause**: a Secret already exists at the name the controller expects for the shared proxy's config-API bearer token, but its `auth-token` key is missing or empty. Most often this is a hand-created Secret with a typo'd key name. The controller resolves this token once at startup, before wiring any reconciler, and fails closed rather than start with an unusable token: the config API must never be left unauthenticated. Unlike a broken per-Gateway auth Secret, which only stops that one Gateway's data plane, this stops the controller process entirely, because the resolution happens before any Gateway is reconciled.

The controller cannot repair this itself. Its RBAC on Secrets grants `create` but not `update`.

!!! danger "A proxy pod already running against a present-but-empty key may be unauthenticated"

    The proxy refuses to start when `PROXY_AUTH_TOKEN` is set but empty, the same fail-closed behavior as the controller -- a *new* proxy pod hitting this broken Secret crash-loops instead of serving anything. But Kubernetes never re-reads a `secretKeyRef` into a running container, so a proxy pod that already started against this Secret *before* the fix reached it (an older image, or before you noticed the problem) is still running with `PROXY_AUTH_TOKEN=""` baked into its environment, still accepting `PUT /config` from anyone with no `Authorization` header. Deleting the Secret and restarting only the controller does not touch that pod. Restart the proxy too.

**Solution**: delete the broken Secret and restart both the controller and the proxy, so neither is left running with an empty or stale token.

```bash
kubectl delete secret cloudflare-tunnel-gateway-controller-proxy-auth-token \
  --namespace cloudflare-tunnel-system

kubectl rollout restart deployment/cloudflare-tunnel-gateway-controller \
  --namespace cloudflare-tunnel-system

kubectl rollout restart deployment/cloudflare-tunnel-gateway-controller-proxy \
  --namespace cloudflare-tunnel-system
```

If `proxy.authTokenSecretRef.name` is set to a Secret you manage yourself, the controller never creates or repairs it; fix the key in that Secret instead, then restart the proxy the same way so it picks up the corrected value.

### Proxy Refuses to Start Without a Config-API Token

The proxy exits immediately in tunnel mode with:

```text
{"time":"...","level":"ERROR","msg":"refusing to start with a broken config-API auth configuration","error":"PROXY_AUTH_TOKEN is not set: the config API would accept an unauthenticated routing table. Set a token, or set PROXY_ALLOW_UNAUTHENTICATED_CONFIG_API=1 (or =true) to run without one"}
```

The config API listens on every interface and one successful `PUT /config` replaces the whole routing table, so tunnel mode will not start without a Bearer token. Chart installs never see this: the chart wires `PROXY_AUTH_TOKEN` unconditionally and the controller generates a token when you do not supply one. It reaches you on a hand-written proxy Deployment.

Wire a token, or set `PROXY_ALLOW_UNAUTHENTICATED_CONFIG_API=1` if the config API is reachable only over a path you already control. The acknowledgement is read as `1` or `true`; any other spelling is treated as unset, and the message above is what you get.

A `PROXY_AUTH_TOKEN` that is set but empty is a different problem — see [Config API Auth Secret Missing or Broken](#config-api-auth-secret-missing-or-broken). The acknowledgement does not cover it, in either mode.

### Proxy Pod Stuck NotReady After a Restart

**Symptoms**:

- A proxy pod is `Running` but `0/1 Ready` for longer than expected after a restart or node reboot, with a low or zero `RESTARTS` count in `kubectl get pods` — this is the tell that distinguishes the new behavior from the old crash loop an operator might be expecting
- Logs repeat `tunnel bootstrap dial failed, retrying`, one line per attempt, or `tunnel bootstrap: the edge rejected this connector's registration, retrying; check the tunnel token and that the tunnel still exists` when the Cloudflare edge answered the registration with a refusal, or `tunnel bootstrap: the tunnel is at its connection limit, retrying` when the edge refused the registration because the tunnel has reached its connection limit
- Logs repeat cloudflared's own `Bootstrap request failed; retrying`, with no `tunnel bootstrap` line from the proxy

**Cause**: this is expected, not a bug. The proxy retries the tunnel's bootstrap dial instead of exiting on a transient failure — cluster DNS not yet reachable while the CNI is still wiring pods up after a reboot, or the Cloudflare edge briefly unreachable. Each retry waits a random duration between 0 and an exponentially growing cap (2s up to 30s, jittered so that replicas which failed at the same instant do not all retry in lockstep), so the logged `backoff` value moves around rather than climbing in a straight line. `/readyz` stays false for the whole retry window; the pod does not crash-loop.

**Diagnosis**: a proxy that is retrying, not wedged, keeps emitting a new retry log line on every attempt — an `attempt` count that keeps climbing is the pod actively working the problem, not stuck. Follow the logs to watch it happen:

```bash
kubectl logs --namespace cloudflare-tunnel-system \
  --selector app.kubernetes.io/component=proxy --follow
```

**Solution**: if the retry log line keeps repeating well past the time the underlying network issue should have cleared (DNS, egress to the Cloudflare edge), check the error text on each attempt:

- A DNS/dial/edge-unreachable error clears on its own once connectivity is restored — no action needed.
- `the edge rejected this connector's registration` means the edge answered the registration with a refusal, which is what a revoked token, a deleted tunnel or a wrong secret produces. A registration that timed out or lost its connection logs the generic line instead. The pod keeps retrying rather than exiting, because cloudflared treats an Unauthorized rejection as possibly transient: a tunnel created moments ago can be refused until it propagates across the edge, and that case clears on its own. If the line keeps repeating, check that the tunnel still exists in the Cloudflare Zero Trust Dashboard, then regenerate the connector token and update `proxy.tunnelTokenSecretRef`.
- `the tunnel is at its connection limit` means the token is valid but the tunnel has reached the connection limit Cloudflare sets for one tunnel. Every proxy replica is a connector that opens several connections, and so is any other `cloudflared` running with the same token. The pod retries until connections free up; to clear it, lower `proxy.replicas` or stop the extra connectors.
- `Bootstrap request failed; retrying` comes from cloudflared itself. When Cloudflare has enabled tunnel bootstrap for the account, cloudflared asks the Cloudflare Tunnel API at `api.cftunnel.com` (`api.fed.cftunnel.com` for a FedRAMP tunnel) for the edge's root certificates and server names before its first connection. It retries without a limit on its own schedule, with waits that grow to about half a minute and no `attempt` or `backoff` field. Its `error` field tells the cases apart: a `fetch` or `read` error means the pod cannot reach the API over HTTPS, so allow egress to that host on 443; `returned HTTP 401` or `403` means the API refused the token, which needs the same checks as a rejected registration above; any other status, or `bootstrap identity does not match tunnel`, is an answer from Cloudflare's side; a `decode`, `parse` or `missing ... SNI` error means something answered that is not the Tunnel API, such as a TLS-inspecting proxy that returns its own page, or the API answered incompletely. With `proxy.networkPolicy.egressRestricted`, the chart's rule covers `api.cftunnel.com`, but the IPv6 addresses of `api.fed.cftunnel.com` lie outside the ranges Cloudflare publishes, so a FedRAMP tunnel on IPv6 needs a NetworkPolicy of your own that admits them.
- A malformed token (fails to decode) makes the pod exit immediately instead of retrying.

### Proxy Pod Ready but Running on Fewer Tunnel Connections

**Symptoms**:

- A proxy pod is `Ready` and serving, but `cloudflared_tunnel_ha_connections` on its `/metrics` reads less than 4
- The pod's logs carry `Connection terminated` with a `RateLimitExceeded: tunnel connection limit exceeded` error, and no later `Registered tunnel connection` for the same `connIndex`

The gauge alone is not the symptom: it also dips below 4 for a moment while an ordinary reconnect waits out its backoff. Look for the log line as well.

**Cause**: each proxy pod opens 4 connections to the Cloudflare edge. When the edge refuses one of them because the tunnel has reached its connection limit, cloudflared stops that connection and does not try it again. This happens when a pod starts in a tunnel that is close to the limit: its first connection registers, so the pod turns `Ready`, and the edge refuses the rest. It also happens when a running pod loses a connection and the edge refuses the reconnect. The pod keeps serving on its remaining connections. If all of them end this way, the proxy exits and Kubernetes restarts it.

**Solution**: free connections on the tunnel by lowering `proxy.replicas` or stopping other connectors that use the same token, then restart the affected pods so they open all 4 connections again:

```bash
kubectl rollout restart deployment/cloudflare-tunnel-gateway-controller-proxy \
  --namespace cloudflare-tunnel-system
```

For a Gateway with its own data plane, lower `replicas` or `autoscaling.maxReplicas` in its `GatewayConfig` instead, and restart the Deployment `cf-proxy-<gateway-name>` in the Gateway's namespace.

### Proxy Pod Restarting Without a Config

**Symptoms**:

- A proxy pod is `0/1 Ready` and its `RESTARTS` count keeps climbing, one restart per two-minute wait plus kubelet's back-off between restarts
- Its logs show `waiting for the first config before dialing the edge`, then `tunnel error` with `not registering with the edge: waited 2m0s: no config received from the controller`

**Cause**: in tunnel mode the proxy registers with the Cloudflare edge only after the controller has pushed it a config, because the edge sends traffic to every registered connector and one without a routing table would answer every request with a 404. When no push arrives within two minutes the proxy exits rather than wait forever, and kubelet restarts it. Something is stopping the controller's push: the controller is not running or has not been elected leader, or its pushes to this pod fail. For a Service that sets `publishNotReadyAddresses: true`, as the chart's does, a pod that cluster DNS does not return yet is usually not a cause on its own: the controller compares the addresses its replay reached with the proxy EndpointSlice and retries every ten seconds until DNS returns the pod. The check covers every EndpointSlice of the Service in the same address family, so a Service split over several slices is checked as a whole. A `--proxy-endpoints` Service without that setting is a cause: DNS never returns a pod that is not Ready yet, and a joining proxy is not Ready until it has its first config, so no push ever reaches it.

**Diagnosis**: check the controller's logs for `failed to push config to endpoint` and `failed to resync config to endpoint` lines naming this pod's IP; the error text says whether the push was refused (auth token, config-API TLS) or never connected (for example, a NetworkPolicy blocks it). A repeated `proxy config replay missed pods DNS did not return yet` line naming this pod's IP means cluster DNS still does not return the pod. A `no successfully pushed config to resync` warning names a data plane that no replica has accepted a config from, which a replay skips. It shows when the controller replays to every plane because a proxy EndpointSlice was deleted or could not be attributed to one plane, or for a plane whose Service's EndpointSlices list no pod to configure. A repeated `no proxy pod of the partition has taken its config yet` warning means no pod of that data plane has taken its first config yet; the `failed to push config to endpoint` lines next to it say why. A `proxy config push superseded by a newer concurrent push` info line is not a failure: the pod normally already holds a newer config, and the controller re-runs the sync within seconds to confirm it. The third superseded push in a row for one data plane is logged as an error instead, naming another controller process pushing to the same proxies as the likely cause. The info line `a proxy replica holds a config newer than the one cached for replay; running a route sync` means a replay was refused by a pod holding a config the controller had not cached, for example one another controller process pushed during a rollout; the route sync it starts gives every pod of the data plane a newer config, and the `failed to resync config to endpoint` lines just before it are not repeated once the sync lands. A Service without `publishNotReadyAddresses: true` produces neither a push error nor a `missed pods` line for the pod: the sign is a `Ready=false` address for it in the proxy EndpointSlice and no controller log line naming its IP at all.

```bash
kubectl logs --namespace cloudflare-tunnel-system \
  deployment/cloudflare-tunnel-gateway-controller | grep --extended-regexp 'failed to (push|resync) config|replay missed pods|config push superseded'
```

**Solution**: fix what the controller's push error names. When no push or resync line carries the pod's IP and `--proxy-endpoints` names a Service the chart did not render, give that Service `publishNotReadyAddresses: true`, so DNS returns pods that are not Ready yet; see [Proxy Endpoints](../configuration/controller.md#proxy-endpoints). Once a push lands, the waiting pod dials the edge and turns Ready without a restart.

### ImagePullBackOff

**Diagnosis**:

```bash
kubectl describe pod --namespace cloudflare-tunnel-system POD_NAME
```

**Solutions**:

```yaml
image:
  repository: ghcr.io/lexfrei/cloudflare-tunnel-gateway-controller
  tag: ""  # Uses appVersion from Chart.yaml
  pullPolicy: IfNotPresent

# For private registries
imagePullSecrets:
  - name: ghcr-credentials
```

## Authentication and API Issues

### Invalid Cloudflare API Token

**Symptoms**:

- `TunnelDocumentWriteFailed` Warning Events on Gateways
- `cftunnel_sync_errors_total` keeps rising
- Logs show `401 Unauthorized` or `403 Forbidden`

Routes keep serving and their status does not change: the tunnel's ingress document, which this token writes, only feeds the Cloudflare dashboard. A dedicated Gateway's tunnel claim is also checked with the token, see [Limitations](../gateway-api/limitations.md#a-dedicated-gateway-waits-for-cloudflare-to-confirm-its-tunnel).

**Diagnosis**:

```bash
# Test API token manually
export CF_API_TOKEN="your-token"
curl --header "Authorization: Bearer $CF_API_TOKEN" \
  https://api.cloudflare.com/client/v4/user/tokens/verify
```

**Solution**:

1. Create new API token with required scopes:
   - Account > Cloudflare Tunnel > Edit

2. Update secret:

    ```bash
    kubectl create secret generic cloudflare-credentials \
      --from-literal=api-token="NEW_TOKEN" \
      --namespace cloudflare-tunnel-system \
      --dry-run=client --output yaml | kubectl apply --filename -

    kubectl rollout restart deployment/cloudflare-tunnel-gateway-controller \
      --namespace cloudflare-tunnel-system
    ```

## Network Connectivity

### NetworkPolicy Blocking Traffic

**Symptoms**:

- Metrics not accessible from Prometheus
- Health checks failing
- Cannot communicate with Cloudflare API

**Diagnosis**:

```bash
# Check NetworkPolicy rules
kubectl get networkpolicy --namespace cloudflare-tunnel-system

# Test connectivity from debug pod
kubectl run debug --rm -it --image=nicolaka/netshoot \
  --namespace cloudflare-tunnel-system -- bash

# Inside debug pod:
curl http://cloudflare-tunnel-gateway-controller:8080/metrics
curl http://cloudflare-tunnel-gateway-controller:8081/healthz
curl --head https://api.cloudflare.com
```

With `networkPolicy.enabled: true` the controller admits only the sources listed in `networkPolicy.ingress.from` to its metrics and health ports, so the first two requests from a debug pod fail unless the pod matches one of them. An empty list admits no in-cluster source.

### `PerGatewayEgressUnrestricted` Event on a GatewayClass

**Symptoms**: a Warning Event with reason `PerGatewayEgressUnrestricted` on a GatewayClass, and a controller log line at `warn` that names the class.

**Cause**: the shared proxy runs with `proxy.networkPolicy.egressRestricted` and `proxy.networkPolicy.enabled` on, but the class's GatewayClassConfig leaves `restrictPerGatewayEgress` off, so its dedicated data planes have open egress. The two are separate switches.

**Solution**: to restrict those planes too, set `restrictPerGatewayEgress: true`; see [Restricting egress](../guides/per-gateway-isolation.md#restricting-egress). If the planes are meant to stay open, ignore it: the signal is advisory and comes once per class per controller start.

```bash
kubectl describe gatewayclass <class-name>
```

### DNS Resolution Issues

**Symptoms**:

- Cannot resolve Cloudflare API endpoints
- Errors: `no such host` or `dial tcp: lookup failed`

**Diagnosis**:

```bash
kubectl exec --namespace cloudflare-tunnel-system POD_NAME -- \
  cat /etc/resolv.conf

kubectl exec --namespace cloudflare-tunnel-system POD_NAME -- \
  nslookup api.cloudflare.com
```

**Solution**: Configure custom DNS

```yaml
dnsPolicy: "None"
dnsConfig:
  nameservers:
    - 1.1.1.1
    - 8.8.8.8
  searches:
    - cloudflare-tunnel-system.svc.cluster.local
    - svc.cluster.local
    - cluster.local
```

## Gateway API Resources

### Gateway Not Ready

**Diagnosis**:

```bash
kubectl get gateway --all-namespaces
kubectl describe gateway my-gateway --namespace my-namespace

kubectl logs --namespace cloudflare-tunnel-system \
  deployment/cloudflare-tunnel-gateway-controller | grep -i gateway
```

**Common causes**:

| Issue | Solution |
|-------|----------|
| GatewayClass not found | Set `gatewayClass.create: true` in Helm values |
| Wrong controller name | Check GatewayClass `spec.controllerName` matches `controller.controllerName` in chart values |
| Service not found | Verify backend Services exist |

### HTTPRoute Not Attached

**Diagnosis**:

```bash
kubectl describe httproute my-route --namespace my-namespace
```

**Common causes**:

- Namespace mismatch (use ReferenceGrant for cross-namespace)
- Invalid hostname patterns
- Backend service not found

### Status Not Updating

**Problem**: Gateway/HTTPRoute status conditions not updating

**Diagnosis**:

```bash
kubectl auth can-i update gateways/status \
  --as=system:serviceaccount:cloudflare-tunnel-system:cloudflare-tunnel-gateway-controller
```

**Solution**: Ensure ClusterRole has status subresource permissions

## Runtime Errors

### Panic Logged in the Proxy

```text
{"time":"...","level":"ERROR","msg":"panic in request handler; request failed, proxy kept running","panic":"...","host":"app.example.com","path":"/api","stack":"..."}
```

One request's handler panicked and the proxy contained it: that request got a 500, or its stream was reset when the response had already started, and every other connection kept running. The entry carries the host, the path and a stack trace.

This is a bug worth reporting with the stack.

A client that closes the connection mid-download is a different thing and never produces this line or counts as a panic. On the `http2` tunnel transport it produces no log line at all: the stream to the edge is reset silently.

A panic inside a WebSocket session logs `websocket: panic while copying, closing the session`, and only that session ends. A panic during the upgrade itself — the backend dial, the handshake — happens before the copy starts and logs the ordinary line above.

Each panic that writes one of these lines is also counted in `cftunnel_proxy_handler_panics_total`, labelled by `site`, so an alert on its increase finds these without anyone reading the logs. See [Metrics](metrics.md).

## Performance Issues

### High Memory Usage

**Symptoms**:

- Pods OOMKilled
- Memory usage growing over time

**Diagnosis**:

```bash
kubectl top pod --namespace cloudflare-tunnel-system
```

**Solution**:

```yaml
resources:
  limits:
    memory: 512Mi  # Increase from default
  requests:
    memory: 256Mi
```

### Slow Reconciliation

**Problem**: Changes to Gateway/HTTPRoute take long to apply

**Diagnosis**: the per-reconcile progress lines are logged at `debug`, so set `controller.logLevel: debug` first (see [Debug Logging](#debug-logging)), then:

```bash
kubectl logs --namespace cloudflare-tunnel-system \
  deployment/cloudflare-tunnel-gateway-controller | grep -i reconcil
```

**Solutions**:

1. Check Cloudflare API rate limits in logs
2. Verify network latency to Cloudflare API
3. Ensure sufficient resources (CPU not throttled)

## Debug Logging

Enable debug logging for detailed diagnostics:

```yaml
controller:
  logLevel: "debug"
  logFormat: "json"
proxy:
  logLevel: "debug"
```

```bash
helm upgrade cloudflare-tunnel-gateway-controller \
  oci://ghcr.io/lexfrei/charts/cloudflare-tunnel-gateway-controller \
  --values values.yaml \
  --namespace cloudflare-tunnel-system

kubectl logs --follow --namespace cloudflare-tunnel-system \
  deployment/cloudflare-tunnel-gateway-controller
```

At `info` the controller logs what changed and what failed. Lines that only say a pass ran are logged at `debug`: `reconciling gateway`, `reconciling httproute`, `reconciling grpcroute`, `reconciling listenerset`, `reconciling GatewayClass`, `reconciling BackendTLSPolicy`, `validating GatewayClassConfig`, `syncing routes to cloudflare`, `syncing proxy config` and `resolved endpoints`. Every JSON line below `info`, including those controller-runtime writes for itself and for the client-go code it drives, carries level `DEBUG`, so one filter on that value finds them all. client-go code that logs through klog directly writes plain text to stderr instead and is not affected by `controller.logLevel`.

The proxy logs JSON at the level `proxy.logLevel` sets, `info` by default, on the shared plane and every per-Gateway plane. Lines from the embedded cloudflared connector use the same format and carry `"component":"cloudflared"`, so the connector's own errors can be filtered like any other line:

```bash
kubectl logs --namespace cloudflare-tunnel-system \
  deployment/cloudflare-tunnel-gateway-controller-proxy \
  | jq --compact-output 'select(.component == "cloudflared" and .level == "ERROR")'
```

## Collecting Diagnostic Information

```bash
# Pod status and events
kubectl get pods --namespace cloudflare-tunnel-system --output wide
kubectl describe pod --namespace cloudflare-tunnel-system POD_NAME

# Recent logs
kubectl logs --tail=100 --namespace cloudflare-tunnel-system \
  deployment/cloudflare-tunnel-gateway-controller

# Resource usage
kubectl top pod --namespace cloudflare-tunnel-system

# Gateway API resources
kubectl get gatewayclasses,gateways,httproutes --all-namespaces
```

## Reporting Issues

When reporting issues, include:

1. Helm chart version: `helm list --namespace cloudflare-tunnel-system`
2. Kubernetes version: `kubectl version`
3. Cloud provider and CNI plugin
4. Relevant pod logs (sanitize secrets!)
5. Gateway/HTTPRoute manifests (sanitize sensitive data)

Report issues at: <https://github.com/lexfrei/cloudflare-tunnel-gateway-controller/issues>
