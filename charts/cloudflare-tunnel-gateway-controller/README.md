# cloudflare-tunnel-gateway-controller

[![Release](https://img.shields.io/github/v/release/lexfrei/cloudflare-tunnel-gateway-controller)](https://github.com/lexfrei/cloudflare-tunnel-gateway-controller/releases)
[![Artifact Hub](https://img.shields.io/endpoint?url=https://artifacthub.io/badge/repository/cloudflare-tunnel-gateway-controller)](https://artifacthub.io/packages/search?repo=cloudflare-tunnel-gateway-controller)
[![CI](https://github.com/lexfrei/cloudflare-tunnel-gateway-controller/actions/workflows/pr.yaml/badge.svg)](https://github.com/lexfrei/cloudflare-tunnel-gateway-controller/actions/workflows/pr.yaml)
[![Release](https://github.com/lexfrei/cloudflare-tunnel-gateway-controller/actions/workflows/release.yaml/badge.svg)](https://github.com/lexfrei/cloudflare-tunnel-gateway-controller/actions/workflows/release.yaml)

Kubernetes Gateway API controller for Cloudflare Tunnel

**Homepage:** <https://github.com/lexfrei/cloudflare-tunnel-gateway-controller/>

## Features

- Standard Gateway API implementation (GatewayClass, Gateway, HTTPRoute, GRPCRoute, ListenerSet)
- Hot reload of tunnel configuration (no cloudflared restart required)
- In-process L7 proxy embeds cloudflared transport (single data plane, no separate cloudflared deployment)
- Leader election for high availability deployments
- Multi-arch container images (amd64, arm64)
- Signed container images with cosign

> **Warning:** The controller assumes **exclusive ownership** of the tunnel configuration. It will remove any ingress rules not managed by HTTPRoute resources. Do not use a tunnel that has manually configured routes or is shared with other systems.

## Maintainers

| Name | Email | URL |
| ---- | ------ | --- |
| lexfrei | <f@lex.la> | <https://github.com/lexfrei> |

## Source Code

* <https://github.com/lexfrei/cloudflare-tunnel-gateway-controller/>

## Requirements

Kubernetes: `>=1.31.0-0`

## Prerequisites

- Kubernetes 1.31+, the floor of the Gateway API standard bundle the controller needs
- Helm 3.0+
- Gateway API CRDs installed
- Cloudflare Tunnel created

### Install Gateway API CRDs

```bash
kubectl apply -f https://github.com/kubernetes-sigs/gateway-api/releases/download/v1.7.1/standard-install.yaml
```

### Create Cloudflare Tunnel

Before deploying the controller, create a Cloudflare Tunnel:

1. Go to [Cloudflare Zero Trust Dashboard](https://one.dash.cloudflare.com/)
2. Navigate to **Networks** > **Tunnels**
3. Click **Create a tunnel**
4. Choose **Cloudflared** connector type
5. Name your tunnel and save the **Tunnel ID** and **Tunnel Token**

### Cloudflare API Token Permissions

Create an API token at [Cloudflare API Tokens](https://dash.cloudflare.com/profile/api-tokens) with the following permissions:

| Scope | Permission | Access |
|-------|------------|--------|
| Account | Cloudflare Tunnel | Edit |

Account ID is auto-detected from the API token when not explicitly provided (works if the token has access to a single account).

## Installation

### Install from OCI Registry

First create the credentials and tunnel-token Secrets:

```bash
kubectl create namespace cloudflare-tunnel-system
kubectl create secret generic cloudflare-credentials \
  --namespace cloudflare-tunnel-system \
  --from-literal=api-token="YOUR_API_TOKEN"
kubectl create secret generic cloudflare-tunnel-token \
  --namespace cloudflare-tunnel-system \
  --from-literal=tunnel-token="YOUR_TUNNEL_TOKEN"
```

Then install the chart:

```bash
helm install cloudflare-tunnel-gateway-controller \
  oci://ghcr.io/lexfrei/charts/cloudflare-tunnel-gateway-controller \
  --version 1.0.0 \
  --namespace cloudflare-tunnel-system \
  --set gatewayClassConfig.create=true \
  --set gatewayClassConfig.tunnelID="YOUR_TUNNEL_ID" \
  --set gatewayClassConfig.cloudflareCredentialsSecretRef.name=cloudflare-credentials \
  --set proxy.tunnelTokenSecretRef.name=cloudflare-tunnel-token
```

### Verify Chart Signature

Charts are signed with cosign. Verify before installing:

```bash
cosign verify ghcr.io/lexfrei/cloudflare-tunnel-gateway-controller:1.0.0 \
  --certificate-identity-regexp="https://github.com/lexfrei/cloudflare-tunnel-gateway-controller" \
  --certificate-oidc-issuer="https://token.actions.githubusercontent.com"
```

## Configuration Examples

Complete example values files are available in the [examples/](https://github.com/lexfrei/cloudflare-tunnel-gateway-controller/tree/master/charts/cloudflare-tunnel-gateway-controller/examples) directory:

| Example | Description |
|---------|-------------|
| [basic-values.yaml](examples/basic-values.yaml) | Minimal configuration |
| [external-secrets-values.yaml](examples/external-secrets-values.yaml) | Using existing Kubernetes Secrets, such as ones External Secrets Operator syncs |
| [production-values.yaml](examples/production-values.yaml) | Production-ready with HA, monitoring, and security |

## Documentation

Full documentation lives at <https://cf.k8s.lex.la> (built from the `docs/` tree).

## External Resources

- [Gateway API](https://gateway-api.sigs.k8s.io/) - Kubernetes Gateway API specification
- [Cloudflare Tunnel](https://developers.cloudflare.com/cloudflare-one/connections/connect-networks/) - Cloudflare Tunnel documentation
- [Cloudflare API Tokens](https://dash.cloudflare.com/profile/api-tokens) - Create API tokens

### Quick Start (values.yaml)

```yaml
gatewayClassConfig:
  create: true
  tunnelID: "550e8400-e29b-41d4-a716-446655440000"
  cloudflareCredentialsSecretRef:
    name: cloudflare-credentials  # Secret with key "api-token"

proxy:
  tunnelTokenSecretRef:
    name: cloudflare-tunnel-token  # Secret with key "tunnel-token"
```

## Usage

After installation, create Gateway and HTTPRoute resources:

```yaml
apiVersion: gateway.networking.k8s.io/v1
kind: Gateway
metadata:
  name: cloudflare-gateway
spec:
  gatewayClassName: cloudflare-tunnel
  listeners:
    - name: https
      protocol: HTTPS
      port: 443
---
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata:
  name: my-app
spec:
  parentRefs:
    - name: cloudflare-gateway
  hostnames:
    - "app.example.com"
  rules:
    - backendRefs:
        - name: my-app-service
          port: 80
```

**Important:** On startup, the controller performs a full synchronization. All existing ingress rules in the tunnel are replaced with rules derived from current HTTPRoutes. Any rules created outside of this controller will be removed.

## Multi-Tunnel Setup

To use multiple Cloudflare Tunnels in the same cluster, deploy multiple instances of the controller with different `controllerName` values. Each controller binds to GatewayClasses by `spec.controllerName`, not by class name:

```bash
# First tunnel for production apps
# gatewayClassName = name of the GatewayClass K8s resource created by this chart (cosmetic, no filtering effect)
# controllerName = spec.controllerName on the GatewayClass; this is what binds it to this controller instance
helm install controller-prod \
  oci://ghcr.io/lexfrei/charts/cloudflare-tunnel-gateway-controller \
  --namespace cloudflare-system \
  --set controller.gatewayClassName=cloudflare-tunnel-prod \
  --set controller.controllerName=cf.k8s.lex.la/tunnel-prod \
  --set gatewayClassConfig.create=true \
  --set gatewayClassConfig.tunnelID="PROD_TUNNEL_ID" \
  --set gatewayClassConfig.cloudflareCredentialsSecretRef.name=cloudflare-credentials-prod \
  --set proxy.tunnelTokenSecretRef.name=cloudflare-tunnel-token-prod

# Second tunnel for staging apps
helm install controller-staging \
  oci://ghcr.io/lexfrei/charts/cloudflare-tunnel-gateway-controller \
  --namespace cloudflare-system \
  --set controller.gatewayClassName=cloudflare-tunnel-staging \
  --set controller.controllerName=cf.k8s.lex.la/tunnel-staging \
  --set gatewayClassConfig.create=true \
  --set gatewayClassConfig.tunnelID="STAGING_TUNNEL_ID" \
  --set gatewayClassConfig.cloudflareCredentialsSecretRef.name=cloudflare-credentials-staging \
  --set proxy.tunnelTokenSecretRef.name=cloudflare-tunnel-token-staging
```

Each controller instance discovers GatewayClasses by `spec.controllerName` (not by resource name) and manages their associated Gateways and routes independently.

## External-DNS Integration

The controller integrates with [external-dns](https://github.com/kubernetes-sigs/external-dns) for automatic DNS record creation.

The controller automatically sets `status.addresses` on the Gateway with the tunnel CNAME (`TUNNEL_ID.cfargotunnel.com`). External-dns reads this value as the DNS target.

Add provider-specific annotations on HTTPRoute:

```yaml
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata:
  name: my-app
  annotations:
    external-dns.alpha.kubernetes.io/cloudflare-proxied: "true"
spec:
  parentRefs:
    - name: cloudflare-tunnel
      namespace: cloudflare-tunnel-system
      sectionName: http  # Must match listener name
  hostnames:
    - app.example.com
```

## Values

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| affinity | object | `{}` | Affinity rules for pod scheduling |
| controller | object | `{"clusterDomain":"","controllerName":"cf.k8s.lex.la/tunnel-controller","gatewayClassName":"cloudflare-tunnel","logFormat":"json","logLevel":"info","tracing":{"enabled":false,"endpoint":"","sampleRate":1}}` | Controller configuration |
| controller.clusterDomain | string | auto-detected from /etc/resolv.conf, fallback: cluster.local | Kubernetes cluster domain for service DNS resolution, including the proxy config-push URLs |
| controller.controllerName | string | `"cf.k8s.lex.la/tunnel-controller"` | Value for GatewayClass spec.controllerName — this is how the controller discovers its GatewayClasses (must be unique per controller instance) |
| controller.gatewayClassName | string | `"cloudflare-tunnel"` | Name of the GatewayClass resource to create |
| controller.logFormat | string | `"json"` | Log format (json, text) |
| controller.logLevel | string | `"info"` | Log level (debug, info, warn, error) |
| controller.tracing | object | `{"enabled":false,"endpoint":"","sampleRate":1}` | Distributed tracing (OpenTelemetry) for the controller. Off by default. When enabled, the controller instruments its outbound Cloudflare API and proxy config-push clients and exports spans over OTLP/gRPC. This is independent of proxy.tracing (the data-plane knob). |
| controller.tracing.enabled | bool | `false` | Enable distributed tracing on the controller. Defaults to false. |
| controller.tracing.endpoint | string | `""` | OTLP/gRPC collector endpoint. A bare host:port uses plaintext gRPC; prefix with http:// or https:// to choose plaintext vs TLS. unix:///path, unix-abstract:///name, dns:///host:port and passthrough:///host:port are also accepted, all plaintext. Empty defers to the standard OTEL_EXPORTER_OTLP_ENDPOINT / OTEL_EXPORTER_OTLP_TRACES_ENDPOINT environment variables. Under networkPolicy.enabled, an endpoint naming an in-cluster Service with an explicit port gets an egress rule for that Service's namespace on that port; any other endpoint gets none. |
| controller.tracing.sampleRate | float | `1` | Head-sampling probability in [0, 1], applied at the trace root via ParentBased(TraceIDRatioBased). 1.0 samples every trace. |
| dnsConfig | object | `{}` | Custom DNS configuration for pod Example for custom DNS servers:   nameservers:     - 1.1.1.1     - 8.8.8.8   searches:     - cloudflare-tunnel-system.svc.cluster.local     - svc.cluster.local     - cluster.local   options:     - name: ndots       value: "2" |
| dnsPolicy | string | `""` | DNS policy for pod (ClusterFirst, Default, ClusterFirstWithHostNet, None) Use "None" with dnsConfig for custom DNS configuration |
| fullnameOverride | string | `""` | Override the full release name |
| gatewayClass | object | `{"create":true}` | GatewayClass configuration |
| gatewayClass.create | bool | `true` | Create GatewayClass resource |
| gatewayClassConfig | object | `{"accountId":"","allowSharedTunnels":false,"cloudflareCredentialsSecretRef":{"key":"","name":"","namespace":""},"create":false,"maxDataPlanesPerNamespace":null,"name":"","noAPIMode":false,"perGatewayDataPlanes":{"defaultGatewayConfigName":""},"restrictPerGatewayEgress":false,"tunnelID":""}` | GatewayClassConfig configuration This section drives the optional GatewayClassConfig CRD rendered by the chart. The in-process L7 proxy embeds cloudflared transport and is deployed by the chart itself; the tunnel token is supplied directly to the proxy via `proxy.tunnelTokenSecretRef` (see below). |
| gatewayClassConfig.accountId | string | `""` | Cloudflare account ID. Optional - auto-detected when the API token has access to a single account. |
| gatewayClassConfig.allowSharedTunnels | bool | `false` | Permit a Gateway with a dedicated data plane to serve a Cloudflare Tunnel that another namespace's Gateway, or this GatewayClass itself, already serves. Off by default: sharing merges both parties' routes, and one tunnel's token can end up in two namespaces. Such a Gateway is refused with Accepted=False/InvalidParameters instead. A claim Cloudflare does not confirm is refused either way. Turn this on only where every party on a shared tunnel is trusted to see the others' routes. |
| gatewayClassConfig.cloudflareCredentialsSecretRef | object | `{"key":"","name":"","namespace":""}` | Reference to Secret containing Cloudflare API credentials (required unless `noAPIMode` is true) The Secret must hold a valid Cloudflare API token under the key named by `key`, which defaults to "api-token". Optionally, it can contain an "account-id" key; if not present, account ID is auto-detected. |
| gatewayClassConfig.cloudflareCredentialsSecretRef.key | string | `""` | Key in the Secret containing the API token (defaults to "api-token") |
| gatewayClassConfig.cloudflareCredentialsSecretRef.name | string | `""` | Name of the Secret containing API credentials |
| gatewayClassConfig.cloudflareCredentialsSecretRef.namespace | string | `""` | Namespace of the Secret (defaults to release namespace) |
| gatewayClassConfig.create | bool | `false` | Create GatewayClassConfig resource |
| gatewayClassConfig.maxDataPlanesPerNamespace | int | unset (no cap) | Cap on how many Gateways in one namespace may each have a dedicated data plane. Every opted-in Gateway renders a proxy Deployment, a Service, a NetworkPolicy and an optional HPA into its namespace, and registers a connector on its tunnel. Past the cap the newest Gateways are refused with Accepted=False/DataPlaneQuotaExceeded and no plane is rendered for them; the oldest keep theirs. Lowering the cap below what a namespace already holds tears down the newest planes. Leave it unset for no cap; 0 is rejected, since it is what an operator writes for "no dedicated planes at all". |
| gatewayClassConfig.name | string | `""` | Name of the GatewayClassConfig the GatewayClass references. With `create: true` it names the created object and defaults to the release fullname. With `create: false`, set it to point the GatewayClass at an existing GatewayClassConfig; left empty, the GatewayClass renders without a parametersRef and reports Accepted=False. |
| gatewayClassConfig.noAPIMode | bool | `false` | Run without Cloudflare API credentials (no-API mode). The GatewayClassConfig is rendered without a credentials reference, the controller makes no Cloudflare API calls, and the tunnel's dashboard-only ingress document goes unmanaged; routing is unaffected. `cloudflareCredentialsSecretRef` and `accountId` must then stay empty. See the GatewayClassConfig docs for the effect on per-Gateway data planes. |
| gatewayClassConfig.perGatewayDataPlanes | object | `{"defaultGatewayConfigName":""}` | Make a dedicated data plane the default for every Gateway of the class. |
| gatewayClassConfig.perGatewayDataPlanes.defaultGatewayConfigName | string | `""` | Name of the GatewayConfig a Gateway without its own spec.infrastructure.parametersRef is configured from, looked up in the Gateway's own namespace. A namespace without it gets its Gateways refused with Accepted=False/InvalidParameters. Empty keeps the shared data plane as the default. This is not the top-level `perGatewayDataPlanes` block below, which only decides what RBAC the controller gets; naming a GatewayConfig here while that block has `enabled: false` fails the render, since every Gateway of the class would be refused. |
| gatewayClassConfig.restrictPerGatewayEgress | bool | `false` | Restrict the egress of every dedicated (per-Gateway) data plane of the class to the set proxy.networkPolicy.egressRestricted gives the shared proxy: DNS on 53, networkPolicy.cloudflareIpRanges on TCP 443 and TCP/UDP 7844, and TCP to pods in any namespace. Backends and authorization services outside the cluster stop being reachable from those planes. With proxy.networkPolicy.enabled off, or cloudflareIpRanges empty or holding an entry that is not a CIDR, the class's dedicated-plane Gateways are refused with Accepted=False/InvalidParameters. With perGatewayDataPlanes.enabled off there is no dedicated plane to restrict, and the chart refuses the pair. See https://cf.k8s.lex.la/latest/reference/security/#proxy-egress-requirements. |
| gatewayClassConfig.tunnelID | string | `""` | Cloudflare Tunnel ID (REQUIRED) Get from: Zero Trust Dashboard > Networks > Tunnels Example: "550e8400-e29b-41d4-a716-446655440000" |
| healthProbes | object | `{"livenessProbe":{"enabled":true,"failureThreshold":3,"initialDelaySeconds":15,"periodSeconds":20,"timeoutSeconds":5},"readinessProbe":{"enabled":true,"failureThreshold":3,"initialDelaySeconds":5,"periodSeconds":10,"timeoutSeconds":3},"startupProbe":{"enabled":true,"failureThreshold":12,"initialDelaySeconds":0,"periodSeconds":5,"timeoutSeconds":3}}` | Health probes configuration |
| healthProbes.livenessProbe | object | `{"enabled":true,"failureThreshold":3,"initialDelaySeconds":15,"periodSeconds":20,"timeoutSeconds":5}` | Liveness probe configuration Restarts container if probe fails |
| healthProbes.readinessProbe | object | `{"enabled":true,"failureThreshold":3,"initialDelaySeconds":5,"periodSeconds":10,"timeoutSeconds":3}` | Readiness probe configuration Removes pod from service endpoints if probe fails |
| healthProbes.startupProbe | object | `{"enabled":true,"failureThreshold":12,"initialDelaySeconds":0,"periodSeconds":5,"timeoutSeconds":3}` | Startup probe configuration Gives controller time to initialize before liveness probe starts |
| hostnameOwnershipPolicy | object | `{"admissionPolicy":true,"enabled":false,"labelKey":"cf.k8s.lex.la/hostname-suffix","namespaceSelector":{}}` | Per-namespace hostname-ownership policy (multi-tenant isolation). When enabled, a namespace is bound to ONE allowed hostname suffix via the labelKey namespace label, and routes and listeners (Gateway listeners, ListenerSet entries) claiming hostnames outside it are blocked TWICE (defence in depth): fail-fast by ValidatingAdmissionPolicies and authoritatively by the controller (never programmed into the proxy or the Cloudflare ingress document). Fail-closed inside the policed scope: unlabelled policed namespaces, routes without explicit hostnames and hostnamed listeners in unlabelled namespaces are rejected. Label values cannot contain '*' or ',' — one lowercase suffix per namespace. |
| hostnameOwnershipPolicy.admissionPolicy | bool | `true` | Render the ValidatingAdmissionPolicies. Set false to keep only the controller-side layer, for example when other Gateway implementations' objects live in the policed namespaces. |
| hostnameOwnershipPolicy.enabled | bool | `false` | Master switch: installs the admission policies (route hostnames, and Gateway/ListenerSet listener hostnames) AND enables the controller-side enforcement flags. |
| hostnameOwnershipPolicy.labelKey | string | `"cf.k8s.lex.la/hostname-suffix"` | Namespace label carrying the tenant's allowed hostname suffix (lowercase, e.g. "team-a.example.com"). |
| hostnameOwnershipPolicy.namespaceSelector | object | `{}` | LabelSelector scoping which namespaces are policed. Applied to BOTH layers (the admission binding's namespaceSelector and the controller flag, derived from this same value). Empty polices EVERY namespace — fail-closed everywhere; scope it to tenant namespaces, e.g. matchExpressions excluding kube-system and the controller namespace. NOTE: the admission layer matches ALL HTTPRoute/GRPCRoute, Gateway and ListenerSet writes in policed namespaces, including those of OTHER Gateway implementations (admission cannot resolve parentRefs or GatewayClasses); the controller layer polices only routes and listeners of this controller's Gateways. On multi-implementation clusters scope the selector accordingly or set admissionPolicy: false. |
| image | object | `{"digest":"","pullPolicy":"IfNotPresent","repository":"ghcr.io/lexfrei/cloudflare-tunnel-gateway-controller","tag":""}` | Container image configuration |
| image.digest | string | `""` | Image digest (`sha256:...`). When set it replaces `tag` in the rendered reference. See the Container Image Verification section of the security reference for when to set it. |
| image.pullPolicy | string | `"IfNotPresent"` | Image pull policy |
| image.repository | string | `"ghcr.io/lexfrei/cloudflare-tunnel-gateway-controller"` | Image repository |
| image.tag | string | `""` | Image tag (defaults to appVersion) |
| imagePullSecrets | list | `[]` | Image pull secrets for private registries |
| leaderElection | object | `{"enabled":true,"leaseName":"","namespace":""}` | Leader election configuration for high availability |
| leaderElection.enabled | bool | `true` | Enable leader election. Required for more than one replica. The leader exits when it cannot renew the lease, for instance while the API server is unreachable for longer than the renew deadline, and is restarted |
| leaderElection.leaseName | string | `""` | Name of the leader election lease. Empty uses `<fullname>-leader`, unique per release |
| leaderElection.namespace | string | `""` | Namespace for leader election lease (defaults to release namespace) |
| nameOverride | string | `""` | Override the chart name |
| networkPolicy | object | `{"cloudflareIpRanges":{"ipv4":["173.245.48.0/20","103.21.244.0/22","103.22.200.0/22","103.31.4.0/22","141.101.64.0/18","108.162.192.0/18","190.93.240.0/20","188.114.96.0/20","197.234.240.0/22","198.41.128.0/17","162.158.0.0/15","104.16.0.0/13","104.24.0.0/14","172.64.0.0/13","131.0.72.0/22"],"ipv6":["2400:cb00::/32","2606:4700::/32","2803:f800::/32","2405:b500::/32","2405:8100::/32","2a06:98c0::/29","2c0f:f248::/32"]},"enabled":false,"ingress":{"from":[]},"kubernetesApiIpBlocks":[]}` | NetworkPolicy configuration |
| networkPolicy.cloudflareIpRanges | object | `{"ipv4":["173.245.48.0/20","103.21.244.0/22","103.22.200.0/22","103.31.4.0/22","141.101.64.0/18","108.162.192.0/18","190.93.240.0/20","188.114.96.0/20","197.234.240.0/22","198.41.128.0/17","162.158.0.0/15","104.16.0.0/13","104.24.0.0/14","172.64.0.0/13","131.0.72.0/22"],"ipv6":["2400:cb00::/32","2606:4700::/32","2803:f800::/32","2405:b500::/32","2405:8100::/32","2a06:98c0::/29","2c0f:f248::/32"]}` | Cloudflare IP ranges for egress NetworkPolicy. Shared with the proxy policy's edge-egress rule, and passed to the controller (flag `--cloudflare-ip-ranges`) for the per-Gateway data planes of a class with gatewayClassConfig.restrictPerGatewayEgress. Source: https://www.cloudflare.com/ips/ Last updated: 2026-12-20 To update: refresh the copies in hack/cloudflare-ips (see its README), then match these lists to them; a test fails while the two differ.  Emptying both lists is refused whenever networkPolicy.enabled is on, or proxy.networkPolicy.egressRestricted is on together with proxy.networkPolicy.enabled — those arm the guard, and neither guard is armed by default. The rule built from these lists would otherwise render an empty `to:`, which NetworkPolicy reads as allow-all on the ports it carries. To drop the restriction, turn off networkPolicy.enabled for the controller policy and proxy.networkPolicy.egressRestricted for the proxy policy. Each clears only its own policy's guard, so a deployment running both needs both. Per-Gateway planes are guarded by the controller instead: with both lists empty, or an entry that is not a CIDR, it refuses the dedicated-plane Gateways of a class with restrictPerGatewayEgress, and starts either way. |
| networkPolicy.enabled | bool | `false` | Enable NetworkPolicy for controller pods |
| networkPolicy.ingress | object | `{"from":[]}` | Ingress source configuration |
| networkPolicy.ingress.from | list | `[]` | Sources admitted to the controller's metrics and health ports. EMPTY (the default) admits no in-cluster source, so Prometheus cannot scrape the controller until it is listed here. Kubelet probes come from the node, which most CNIs admit regardless of policy; on a CNI that enforces policy on node-to-pod traffic, list the node source here too (for example an ipBlock for the node CIDR) or the probes fail. Example for monitoring namespace:   from:     - namespaceSelector:         matchLabels:           name: monitoring     - podSelector:         matchLabels:           app: prometheus |
| networkPolicy.kubernetesApiIpBlocks | list | `[]` | Destinations the controller may reach on the Kubernetes API ports. EMPTY (the default) renders the rule with no `to`, which permits those ports to every destination. That is what this chart has always done, and it means THE CLOUDFLARE RANGES BELOW ARE INERT while it stays empty: egress rules are OR'd, so an unrestricted rule carrying TCP/443 permits 443 anywhere no matter what the Cloudflare rule says.  Narrowing it is the point of the field, but the chart cannot pick a default for you: an in-cluster ClusterIP, a node IP and a public managed endpoint are all normal places for an API server to live.    kubernetesApiIpBlocks:     - 10.0.0.0/8   # the node subnet serving the API endpoint  Use the address the traffic actually reaches. Most policy-enforcing CNIs evaluate egress after DNAT, so a Service ClusterIP never matches and the packet arrives at a node IP instead.  The default is empty rather than a catch-all CIDR because a catch-all is not equivalent to no restriction on every CNI: on some it denies the API server this controller has to reach, so it would break those clusters while pretending to restrict nothing. What a CIDR peer does and does not match is in the security reference under Egress Requirements. |
| nodeSelector | object | `{}` | Node selector for pod scheduling |
| perGatewayDataPlanes | object | `{"enabled":true,"extraSecretNamespaces":[]}` | Per-Gateway dedicated data planes (issue #479): the installation-level switch for the feature and the RBAC that exists only for it. Which Gateways get a dedicated plane by default is a different value, `gatewayClassConfig.perGatewayDataPlanes.defaultGatewayConfigName`. |
| perGatewayDataPlanes.enabled | bool | `true` | Serve per-Gateway dedicated data planes. This is what grants the controller cluster-wide create/update/delete on Deployments, Services, HorizontalPodAutoscalers and NetworkPolicies, and cluster-wide Secret access — rendered data planes live in arbitrary Gateway namespaces. Set false on clusters that only use the shared data plane: those grants are left out entirely, Secret access moves to namespaced Roles (the release namespace plus `extraSecretNamespaces`) with the controller's cache scoped to match, and a Gateway requesting a dedicated plane is refused with Accepted=False/PerGatewayDataPlanesDisabled instead of silently never working. Tear existing dedicated planes down BEFORE disabling (delete the opted-in Gateways, or, while the feature is still on, remove both their parametersRef and the class default gatewayClassConfig.perGatewayDataPlanes.defaultGatewayConfigName, then confirm their Deployments are gone): with the write RBAC withdrawn the controller cannot remove a leftover plane, which keeps serving its last-pushed routes — the controller logs an Error for each one it finds at startup. Setting false passes the controller flags this release added, so a controller image pinned through `image.*` must be from this release or later (an older one exits on the unknown flag). |
| perGatewayDataPlanes.extraSecretNamespaces | list | `[]` | Namespaces, beyond the release namespace, the controller may read Secrets in when `enabled` is false: Cloudflare credentials Secrets kept outside the release namespace, Gateway listener `certificateRefs` and the Gateway backend client certificate (`spec.tls.backend.clientCertificateRef`). Each listed namespace gets a read-only Role + RoleBinding, so it must already exist or the install or upgrade fails. The controller's Secret cache is restricted to this list plus the release namespace (a Secret read outside it fails closed). Ignored when `enabled` is true — Secret access is cluster-wide then. The namespace of `gatewayClassConfig.cloudflareCredentialsSecretRef` is included automatically. |
| podAnnotations | object | `{}` | Annotations to add to pods |
| podDisruptionBudget | object | `{"enabled":false,"maxUnavailable":null,"minAvailable":1,"unhealthyPodEvictionPolicy":"IfHealthyBudget"}` | PodDisruptionBudget for the controller pods. The proxy has its own under proxy.podDisruptionBudget. |
| podDisruptionBudget.enabled | bool | `false` | Enable PodDisruptionBudget |
| podDisruptionBudget.maxUnavailable | string | `nil` | Maximum number of unavailable pods during disruptions Must not be used together with minAvailable: to use it, set minAvailable to null, or the render fails |
| podDisruptionBudget.minAvailable | int | `1` | Minimum number of available pods during disruptions Must not be used together with maxUnavailable |
| podDisruptionBudget.unhealthyPodEvictionPolicy | string | `"IfHealthyBudget"` | Policy for evicting unhealthy pods (IfHealthyBudget, AlwaysAllow) |
| podLabels | object | `{}` | Additional labels to add to pods |
| podSecurityContext | object | See values.yaml | Pod security context (secure defaults) |
| priorityClassName | string | `""` | Priority class name for pod scheduling priority |
| proxy | object | `{"accessLog":{"enabled":false,"samplingRate":1,"stripQuery":false},"affinity":{},"allowXOriginalHost":false,"authTokenSecretRef":{"key":"auth-token","name":""},"configAPIPort":8081,"configAPITLS":{"enabled":true},"gracePeriodSeconds":30,"healthProbes":{"livenessProbe":{"enabled":true,"failureThreshold":3,"initialDelaySeconds":15,"periodSeconds":20,"timeoutSeconds":5},"readinessProbe":{"enabled":true,"failureThreshold":3,"initialDelaySeconds":5,"periodSeconds":10,"timeoutSeconds":3},"startupProbe":{"enabled":true,"failureThreshold":30,"initialDelaySeconds":0,"periodSeconds":5,"timeoutSeconds":3}},"image":{"digest":"","pullPolicy":"IfNotPresent","repository":"ghcr.io/lexfrei/cloudflare-tunnel-gateway-controller-proxy","tag":""},"logLevel":"info","metrics":{"enabled":true},"mirror":{"maxInFlight":0},"networkPolicy":{"egressRestricted":false,"enabled":true,"ingress":{"from":[]},"monitoringNamespaceSelector":{}},"nodeSelector":{},"podAnnotations":{},"podDisruptionBudget":{"enabled":false,"maxUnavailable":null,"minAvailable":1,"unhealthyPodEvictionPolicy":"IfHealthyBudget"},"podLabels":{},"podSecurityContext":{"runAsNonRoot":true,"runAsUser":65534,"seccompProfile":{"type":"RuntimeDefault"}},"proxyPort":8080,"replicas":2,"resources":{"limits":{"cpu":"500m","memory":"512Mi"},"requests":{"cpu":"100m","memory":"128Mi"}},"securityContext":{"allowPrivilegeEscalation":false,"capabilities":{"drop":["ALL"]},"readOnlyRootFilesystem":true},"service":{"annotations":{}},"serviceAccount":{"annotations":{},"create":false,"name":""},"tolerations":[],"topologySpreadConstraints":[],"tracing":{"enabled":false,"endpoint":"","sampleRate":1},"tunnel":{"protocol":"auto"},"tunnelTokenFromFile":false,"tunnelTokenSecretRef":{"key":"tunnel-token","name":""},"websocket":{"dialTimeout":"","handshakeTimeout":"","idleTimeout":""}}` | L7 Proxy configuration (enhanced-cloudflared data plane). The L7 proxy is the only data plane; the chart always renders the proxy Deployment + Service + (optional) NetworkPolicy and ServiceMonitor. `proxy.tunnelTokenSecretRef` is required. |
| proxy.accessLog | object | `{"enabled":false,"samplingRate":1,"stripQuery":false}` | Structured per-request access logging on the in-process proxy. Off by default (zero allocation on the hot path). When enabled, emits one JSON line per request via the proxy's stdout slog (method, host, path, query, status, bytes_written, duration_ms, user_agent). Cluster logging stack scrapes stdout already, so no additional sink wiring is needed. |
| proxy.accessLog.enabled | bool | `false` | Enable per-request access logging. Defaults to false; setting it true on a high-traffic gateway will materially increase log volume -- pair with samplingRate < 1.0. |
| proxy.accessLog.samplingRate | float | `1` | Fraction of non-5xx requests to log when enabled, in [0, 1]. 1.0 logs everything; 0.0 logs only 5xx (server-side failures are always recorded regardless of rate so the operator never loses error signal). The proxy clamps out-of-range values: a typo like `samplingRate: 50` degrades to "always log" rather than "silently log nothing". |
| proxy.accessLog.stripQuery | bool | `false` | Zero the `query` field in every emitted line. For applications that ride tokens, signed-URL credentials, or PII in query parameters (?token=..., ?sid=..., ?email=...). The `path` field is unaffected -- operators still see WHICH endpoint was hit, just not WHICH parameters carried sensitive values. Defaults to false (verbatim query for triage signal); turn on when the application surface makes query-string privacy a real concern and route-level (headers vs query) / sink-level (log pipeline scrubbing) mitigations aren't viable. |
| proxy.affinity | object | `{}` | Affinity rules for pod scheduling |
| proxy.allowXOriginalHost | bool | `false` | Trust the client-supplied `X-Original-Host` header as the routing key and the Host sent to the backend. TEST DEPLOYMENTS ONLY. The header exists so the Gateway API conformance suite can drive domains that are not registered on the Cloudflare account, which the edge would otherwise reject by Host. The edge forwards arbitrary `X-*` headers from any client, so enabling this in production lets a client that reaches one hostname be served by a different hostname's backend, with the intended hostname's edge policy never evaluated. It also trusts `X-Original-Proto` and `X-Original-Port` as the request scheme and port, which pick the listener a request is matched on. Applies to the shared plane and to every per-Gateway data plane the controller renders; GatewayConfig cannot turn it on. |
| proxy.authTokenSecretRef | object | `{"key":"auth-token","name":""}` | Reference to Secret containing the config API Bearer token. The config API is ALWAYS authenticated -- when name is empty (the default) the CONTROLLER (not chart templating) generates a random token into a Secret named "<fullname>-proxy-auth-token" (<fullname> is the Helm release fullname, typically "<release>-cloudflare-tunnel-gateway-controller", or just "<release>" when the release name already contains the chart name) as one of its first startup actions and reuses it on every subsequent start, so the token never rotates and upgrading never rolls the proxy on its own. Generating it via a live API call rather than at template time means this also works correctly under GitOps controllers that render client-side with no cluster access (e.g. ArgoCD's default `helm template`), where a template-time `lookup` cannot see prior state. Set name to bring your own Secret/token instead, e.g. for external rotation. |
| proxy.authTokenSecretRef.key | string | `"auth-token"` | Key in the Secret containing the auth token |
| proxy.authTokenSecretRef.name | string | `""` | Name of the Secret containing the auth token. Leave empty to let the controller generate and manage the token automatically (recommended). |
| proxy.configAPIPort | int | `8081` | Config API port (controller pushes config here), for the shared plane and every per-Gateway plane |
| proxy.configAPITLS | object | `{"enabled":true}` | TLS on the config API, for the shared plane and every per-Gateway plane. |
| proxy.configAPITLS.enabled | bool | `true` | Serve the config API over TLS with certificates the controller issues from its own CA, generated at runtime into "<fullname>-config-ca" in the release namespace, and push only to planes presenting one. The config API port also serves the probes and /metrics, which move to HTTPS with it. Set false to keep the plaintext config API. |
| proxy.gracePeriodSeconds | int | `30` | Connector drain window in seconds (the proxy's PROXY_GRACE_PERIOD). On SIGTERM the proxy unregisters its tunnel connectors from the Cloudflare edge (stopping new requests) and gives in-flight requests this long to finish before exiting. This MUST stay below the pod's terminationGracePeriodSeconds or kubelet SIGKILLs mid-drain; the chart guarantees that by deriving terminationGracePeriodSeconds as this value plus 15s of headroom — do not override the pod field independently. Capped at 180 (3m) by cloudflared. |
| proxy.healthProbes | object | `{"livenessProbe":{"enabled":true,"failureThreshold":3,"initialDelaySeconds":15,"periodSeconds":20,"timeoutSeconds":5},"readinessProbe":{"enabled":true,"failureThreshold":3,"initialDelaySeconds":5,"periodSeconds":10,"timeoutSeconds":3},"startupProbe":{"enabled":true,"failureThreshold":30,"initialDelaySeconds":0,"periodSeconds":5,"timeoutSeconds":3}}` | Health probes configuration |
| proxy.healthProbes.livenessProbe | object | `{"enabled":true,"failureThreshold":3,"initialDelaySeconds":15,"periodSeconds":20,"timeoutSeconds":5}` | Liveness probe |
| proxy.healthProbes.readinessProbe | object | `{"enabled":true,"failureThreshold":3,"initialDelaySeconds":5,"periodSeconds":10,"timeoutSeconds":3}` | Readiness probe (ready when config is loaded and, in tunnel mode, the tunnel has connected to the edge) |
| proxy.healthProbes.startupProbe | object | `{"enabled":true,"failureThreshold":30,"initialDelaySeconds":0,"periodSeconds":5,"timeoutSeconds":3}` | Startup probe (hits /healthz; gives the process time to start serving — waiting for the tunnel is the readiness probe's job) |
| proxy.image | object | `{"digest":"","pullPolicy":"IfNotPresent","repository":"ghcr.io/lexfrei/cloudflare-tunnel-gateway-controller-proxy","tag":""}` | Proxy container image |
| proxy.image.digest | string | `""` | Image digest (`sha256:...`). When set it replaces `tag` in the rendered reference, and is passed to `--proxy-image` as the default image for per-Gateway data planes. See the Container Image Verification section of the security reference for what that default does and does not guarantee. |
| proxy.image.pullPolicy | string | `"IfNotPresent"` | Image pull policy |
| proxy.image.repository | string | `"ghcr.io/lexfrei/cloudflare-tunnel-gateway-controller-proxy"` | Proxy image repository |
| proxy.image.tag | string | `""` | Image tag (defaults to appVersion) |
| proxy.logLevel | string | `"info"` | Log level (debug, info, warn, error) for the shared proxy and every per-Gateway data plane. The embedded cloudflared connector's lines follow it; the access log (proxy.accessLog) does not, and is written whenever it is enabled. |
| proxy.metrics | object | `{"enabled":true}` | Data-plane Prometheus metrics, served at /metrics on the config API port (no auth — the endpoint carries no secrets and the port is cluster-internal). The endpoint also exposes the embedded cloudflared connector metrics (cloudflared_tunnel_*). |
| proxy.metrics.enabled | bool | `true` | Expose request-level metrics (in-flight, duration, status classes, bytes, backend errors) on the config API port. Disabling this also suppresses the proxy ServiceMonitor (its template is gated on BOTH toggles) — a scrape against a metrics-less proxy would 404. |
| proxy.mirror | object | `{"maxInFlight":0}` | RequestMirror tuning. |
| proxy.mirror.maxInFlight | int | `0` | How many mirror dispatches each RequestMirror filter may keep in flight before it drops further copies (mirroring is best-effort, so a dropped copy never affects the primary request). Each in-flight dispatch holds its buffered body, up to 1 MiB. 0 keeps the built-in limit of 64. Drops are counted by cftunnel_proxy_mirror_dropped_total. The same value is passed to the controller, so per-Gateway data planes are rendered with it too. |
| proxy.networkPolicy | object | `{"egressRestricted":false,"enabled":true,"ingress":{"from":[]},"monitoringNamespaceSelector":{}}` | NetworkPolicy configuration for proxy pods. On by default: it locks the config-API port (which can hijack routing via PUT /config) to the controller pod. No-op where the CNI does not enforce NetworkPolicy. |
| proxy.networkPolicy.egressRestricted | bool | `false` | Also restrict EGRESS to DNS on 53, the cloudflareIpRanges on TCP 443 and TCP/UDP 7844 (both tunnel transports and the Tunnel API), and TCP to pods in any namespace. Backends, authorization services and trace collectors outside the cluster are not admitted unless they sit in those ranges on those ports or listen on 53; see https://cf.k8s.lex.la/latest/reference/security/#proxy-egress-requirements. Off by default: the static Cloudflare CIDR list can drift and break the tunnel. Enable only if you keep cloudflareIpRanges current. Covers the shared proxy only; per-Gateway data planes take the same restriction from gatewayClassConfig.restrictPerGatewayEgress, or from the restrictPerGatewayEgress field of a GatewayClassConfig created outside the chart. While this is on, a class whose dedicated planes stay open gets an advisory Warning Event once per controller start. |
| proxy.networkPolicy.enabled | bool | `true` | Render the proxy NetworkPolicy (ingress-only; locks the config-API port to the controller pod by default) |
| proxy.networkPolicy.ingress | object | `{"from":[]}` | Ingress source configuration |
| proxy.networkPolicy.ingress.from | list | `[]` | EXTRA namespaces/pods allowed to reach the config-API port, ADDED alongside the controller pod — which is always admitted so a config push is never locked out. Its peer names the pod, not the whole release namespace, so a neighbour sharing that namespace needs listing here too. Add your monitoring namespace to let Prometheus scrape /metrics (locking the config-API port also restricts the /metrics it co-serves). |
| proxy.networkPolicy.monitoringNamespaceSelector | object | `{}` | Label selector for namespaces additionally allowed to reach the config-API/metrics port in the PER-GATEWAY (tenant) NetworkPolicies the controller renders (passed to --monitoring-namespace-selector). Empty = the controller pod only. For the SHARED proxy's policy, use `ingress.from` above instead. |
| proxy.nodeSelector | object | `{}` | Node selector for pod scheduling |
| proxy.podAnnotations | object | `{}` | Annotations to add to proxy pods |
| proxy.podDisruptionBudget | object | `{"enabled":false,"maxUnavailable":null,"minAvailable":1,"unhealthyPodEvictionPolicy":"IfHealthyBudget"}` | PodDisruptionBudget for the proxy pods. The top-level podDisruptionBudget covers only the controller. |
| proxy.podDisruptionBudget.enabled | bool | `false` | Enable the proxy PodDisruptionBudget |
| proxy.podDisruptionBudget.maxUnavailable | string | `nil` | Maximum number of unavailable proxy pods during disruptions. Must not be used together with minAvailable |
| proxy.podDisruptionBudget.minAvailable | int | `1` | Minimum number of available proxy pods during disruptions. Must not be used together with maxUnavailable |
| proxy.podDisruptionBudget.unhealthyPodEvictionPolicy | string | `"IfHealthyBudget"` | Policy for evicting unhealthy pods (IfHealthyBudget, AlwaysAllow) |
| proxy.podLabels | object | `{}` | Additional labels to add to proxy pods |
| proxy.podSecurityContext | object | See values.yaml | Pod security context |
| proxy.proxyPort | int | `8080` | Proxy port (internal, traffic arrives through tunnel) |
| proxy.replicas | int | `2` | Number of proxy replicas |
| proxy.resources | object | `{"limits":{"cpu":"500m","memory":"512Mi"},"requests":{"cpu":"100m","memory":"128Mi"}}` | Container resource requests and limits |
| proxy.securityContext | object | See values.yaml | Container security context |
| proxy.service | object | `{"annotations":{}}` | Service configuration for proxy metrics/health |
| proxy.service.annotations | object | `{}` | Service annotations |
| proxy.serviceAccount | object | `{"annotations":{},"create":false,"name":""}` | ServiceAccount for the proxy pods. The proxy never calls the Kubernetes API and its pods do not mount a token either way. |
| proxy.serviceAccount.annotations | object | `{}` | Annotations to add to the created ServiceAccount |
| proxy.serviceAccount.create | bool | `false` | Create a dedicated ServiceAccount for the proxy |
| proxy.serviceAccount.name | string | `""` | ServiceAccount to run the proxy on. With create, names the created account (defaults to the proxy fullname). Without create, names an existing account. Empty with create off keeps the namespace's default ServiceAccount. |
| proxy.tolerations | list | `[]` | Tolerations for pod scheduling |
| proxy.topologySpreadConstraints | list | `[]` | Topology spread constraints for pod distribution |
| proxy.tracing | object | `{"enabled":false,"endpoint":"","sampleRate":1}` | Distributed tracing (OpenTelemetry) on the in-process proxy. Off by default (zero cost on the hot path). When enabled, each request gets a server span, backend calls get a linked client span, and W3C traceparent / tracestate are propagated to backends. Spans export over OTLP/gRPC; the existing log enrichment then surfaces trace_id / span_id on structured log lines. |
| proxy.tracing.enabled | bool | `false` | Enable distributed tracing on the proxy. Defaults to false. |
| proxy.tracing.endpoint | string | `""` | OTLP/gRPC collector endpoint. A bare host:port (e.g. "otel-collector.observability:4317") uses plaintext gRPC; prefix with http:// or https:// to choose plaintext vs TLS explicitly. unix:///path, unix-abstract:///name, dns:///host:port and passthrough:///host:port are also accepted, all plaintext. Empty defers to the standard OTEL_EXPORTER_OTLP_ENDPOINT / OTEL_EXPORTER_OTLP_TRACES_ENDPOINT environment variables. |
| proxy.tracing.sampleRate | float | `1` | Head-sampling probability in [0, 1], applied at the trace root via ParentBased(TraceIDRatioBased). 1.0 samples every trace; 0.1 samples a tenth. An upstream sampling decision is respected, so partial traces stay intact when the proxy sits behind the edge. |
| proxy.tunnel | object | `{"protocol":"auto"}` | Tunnel transport settings. |
| proxy.tunnel.protocol | string | `"auto"` | Edge transport protocol: "auto" (QUIC with HTTP/2 fallback), "http2", or "quic". gRPC needs http2 (cloudflared drops HTTP trailers over QUIC, so grpc-status is lost). With "auto" (or unset) the proxy upgrades to http2 at startup when a GRPCRoute is present, so gRPC works without changing this; a GRPCRoute added after startup needs a proxy restart. An explicit "quic" is never upgraded and cannot serve gRPC. Whatever the value, the proxy dials the edge only after the controller's first config push, so "auto" costs no startup time over a pinned transport. |
| proxy.tunnelTokenFromFile | bool | `false` | Deliver the tunnel token to the shared proxy and to every per-Gateway data plane as a mounted Secret file named by `TUNNEL_TOKEN_FILE`, instead of a `TUNNEL_TOKEN` environment variable. An env token stays readable in `/proc/<pid>/environ` for the pod's whole life and in anything that captures the process environment; a mounted file keeps it out of both (the file stays mounted, and the token still sits in the proxy's memory). Needs a proxy image that supports `TUNNEL_TOKEN_FILE`: an older image, such as one pinned through `proxy.image.*` or a `GatewayConfig.spec.image`, sees no token and starts in standalone mode, Ready but without a tunnel. It also passes `--proxy-token-from-file` to the controller, so a controller image pinned through `image.*` must know that flag too (an older one exits on it). Turning it on rolls the shared proxy and every dedicated plane once. |
| proxy.tunnelTokenSecretRef | object | `{"key":"tunnel-token","name":""}` | Reference to Secret containing tunnel token (REQUIRED) |
| proxy.tunnelTokenSecretRef.key | string | `"tunnel-token"` | Key in the Secret containing the tunnel token |
| proxy.tunnelTokenSecretRef.name | string | `""` | Name of the Secret containing tunnel token |
| proxy.websocket | object | `{"dialTimeout":"","handshakeTimeout":"","idleTimeout":""}` | WebSocket knobs, one per phase. dialTimeout caps the TCP/TLS connect to the backend and handshakeTimeout the wait for its 101 Switching Protocols response (and any stall in a refusal body when the backend declines the upgrade), both defaulting to 30s; idleTimeout then bounds the established session, closing it after an hour with no bytes in either direction. Empty (the default) leaves each at the proxy binary's built-in value. |
| proxy.websocket.dialTimeout | string | `""` | Backend TCP/TLS dial timeout (Go duration, e.g. "10s", "1m"). Empty preserves the 30s default. Use a deliberately large value to effectively disable the bound rather than setting "0". |
| proxy.websocket.handshakeTimeout | string | `""` | 101-Switching-Protocols read deadline (Go duration). When the backend refuses the upgrade, also the longest its refusal body may go without a byte. Empty preserves the 30s default. |
| proxy.websocket.idleTimeout | string | `""` | How long an established session may carry no bytes in either direction before the proxy closes it (Go duration). Any traffic resets the window. Empty preserves the 1h default. Edge and transport keepalives are not session bytes and do not hold it open, so an application whose sockets legitimately sit silent for longer needs a larger value here; as with the other two, raise it rather than setting "0". It acts on the read from the backend, so a session wedged writing to a client that stopped reading is not reclaimed by it. |
| replicaCount | int | `1` | Number of controller replicas. More than one needs leaderElection.enabled: without it every replica reconciles at once |
| resources | object | See values.yaml for recommended production defaults | Container resource requests and limits When resources is empty ({}), the chart will use recommended defaults. Specify explicit values to override defaults. |
| ruleNameUniquenessPolicy | object | `{"enabled":false}` | Optional ValidatingAdmissionPolicy that rejects HTTPRoutes/GRPCRoutes whose rules carry duplicate `name` values, enforcing the Gateway API uniqueness MUST at admission on clusters whose Standard-channel CRDs predate v1.7.0 (from v1.7.0 the CRDs carry the same CEL themselves). Disabled by default because it is cluster-scoped and a deliberate operator choice: the policy matches ALL HTTPRoutes/GRPCRoutes in the cluster (a Route carries no controllerName at admission, so it cannot be limited to this controller's routes) and can block updates to routes that already have duplicate rule names. |
| ruleNameUniquenessPolicy.enabled | bool | `false` | Install the rule-name uniqueness ValidatingAdmissionPolicy and its binding |
| securityContext | object | See values.yaml | Container security context (secure defaults) |
| service | object | `{"annotations":{},"healthPort":8081,"metricsPort":8080,"type":"ClusterIP"}` | Service configuration |
| service.annotations | object | `{}` | Service annotations Example: Prometheus scraping annotations   prometheus.io/scrape: "true"   prometheus.io/port: "8080"   prometheus.io/path: "/metrics" |
| service.healthPort | int | `8081` | Health check endpoint port |
| service.metricsPort | int | `8080` | Metrics endpoint port |
| service.type | string | `"ClusterIP"` | Service type |
| serviceAccount | object | `{"annotations":{},"name":""}` | Service account configuration |
| serviceAccount.annotations | object | `{}` | Annotations to add to the service account |
| serviceAccount.name | string | `""` | The name of the service account to use If empty, uses the fullname template (release-name-chart-name) Override this if you want to use a pre-existing service account |
| serviceMonitor | object | `{"enabled":false,"interval":"","labels":{}}` | ServiceMonitor configuration for Prometheus Operator |
| serviceMonitor.enabled | bool | `false` | Enable ServiceMonitor creation |
| serviceMonitor.interval | string | `""` | Scrape interval (uses Prometheus default if empty) |
| serviceMonitor.labels | object | `{}` | Additional labels for ServiceMonitor (for Prometheus selector) |
| terminationGracePeriodSeconds | int | `30` | Termination grace period in seconds for graceful shutdown |
| tolerations | list | `[]` | Tolerations for pod scheduling |
| topologySpreadConstraints | list | `[]` | Topology spread constraints for pod distribution |

----------------------------------------------
Autogenerated from chart metadata using [helm-docs v1.16.1](https://github.com/norwoodj/helm-docs/releases/v1.16.1)
