# Manual Installation

!!! warning "Not Recommended"

    The recommended installation method is via Helm chart. Use manual installation only if you have specific requirements that prevent using Helm.

## Prerequisites

- Kubernetes cluster with kubectl configured
- Cloudflare account with a pre-created tunnel
- `git`, to clone the manifests at the release tag

## Installation Steps

### 1. Install the CRDs

Every command on this page that fetches from this repository uses the release you install. Replace `vX.Y.Z` with its git tag, which is the release version **with a `v` in front**: release `6.2.1` is the tag `v6.2.1`, listed on the [releases page](https://github.com/lexfrei/cloudflare-tunnel-gateway-controller/releases). Without the `v`, the CRD URLs below return `404 Not Found` and the `git clone` in step 4 fails with `Remote branch ... not found`.

```bash
VERSION=vX.Y.Z
kubectl apply --filename https://github.com/kubernetes-sigs/gateway-api/releases/download/v1.7.1/standard-install.yaml
kubectl apply \
  --filename "https://raw.githubusercontent.com/lexfrei/cloudflare-tunnel-gateway-controller/${VERSION}/charts/cloudflare-tunnel-gateway-controller/crds/cf.k8s.lex.la_gatewayclassconfigs.yaml" \
  --filename "https://raw.githubusercontent.com/lexfrei/cloudflare-tunnel-gateway-controller/${VERSION}/charts/cloudflare-tunnel-gateway-controller/crds/cf.k8s.lex.la_gatewayconfigs.yaml" \
  --filename "https://raw.githubusercontent.com/lexfrei/cloudflare-tunnel-gateway-controller/${VERSION}/charts/cloudflare-tunnel-gateway-controller/crds/cf.k8s.lex.la_externalbackends.yaml"
```

The project CRDs ship with the Helm chart, not under `deploy/`, so this is their only source on this page.

### 2. Create Namespace

```bash
kubectl create namespace cloudflare-tunnel-system
```

### 3. Create Secrets

```bash
# Cloudflare API credentials
kubectl create secret generic cloudflare-credentials \
  --namespace cloudflare-tunnel-system \
  --from-literal=api-token="YOUR_API_TOKEN"

# Tunnel token (consumed by the L7 proxy pod via the chart's proxy.tunnelTokenSecretRef)
kubectl create secret generic cloudflare-tunnel-token \
  --namespace cloudflare-tunnel-system \
  --from-literal=tunnel-token="YOUR_TUNNEL_TOKEN"
```

### 4. Deploy the Controller

The manifests come from a clone of the repository at the release tag. A plain `git clone` checks out `master`, whose manifests can be ahead of any release.

`deploy/controller/deployment.yaml` names a controller image and, in the `--proxy-image` flag, a proxy image, both with the tag `<IMAGE_TAG>`, which is not a valid image reference: applied unchanged, the controller pod stays in `InvalidImageName`. Set both tags to the release you are installing before applying; the `sed` line below does it, and also replaces the numeric tag that earlier releases carry there. An image tag is the release version without its leading `v`: tag `v6.2.1` publishes image tag `6.2.1`, and a `v`-prefixed image tag fails with `ImagePullBackOff`.

```bash
git clone --branch "${VERSION}" --depth 1 https://github.com/lexfrei/cloudflare-tunnel-gateway-controller.git
cd cloudflare-tunnel-gateway-controller
sed -i.bak -E "s#(ghcr\.io/lexfrei/cloudflare-tunnel-gateway-controller(-proxy)?):(<IMAGE_TAG>|[0-9.]+)#\1:${VERSION#v}#" deploy/controller/deployment.yaml
kubectl apply --filename deploy/rbac/
kubectl apply --filename deploy/controller/
```

The Deployment runs one replica with `--leader-elect=true` and rolls without a surge pod, so a rollout scales the old controller away before it adds the new one. The lease is `cloudflare-tunnel-gateway-controller-leader` in the controller's namespace; `--leader-election-name` and `--leader-election-namespace` change it, see [Leader Election](../configuration/controller.md#leader-election). With leader election on the replica count can rise.

!!! danger "Manual manifests ship the controller only — the L7 proxy is not included"

    The in-process L7 proxy is the only data plane, and the controller pushes routing config to it at the `--proxy-endpoints` URL. The `deploy/` manifests intentionally ship only the controller (and the RBAC it needs); they do NOT include the proxy Deployment, Services, or config. Without the proxy running, no HTTPRoute or GRPCRoute takes effect and all traffic is silently non-functional — even though step 3 created the `cloudflare-tunnel-token` Secret. Use the [Helm chart](../getting-started/installation.md) for a complete, working installation, or supply your own proxy Deployment that consumes the tunnel token and serves the config API at the `--proxy-endpoints` URL. Point that URL at a headless Service with `publishNotReadyAddresses: true`: without it, DNS never returns a joining proxy pod, which is NotReady until it has its first config, so it never receives that config (see [Proxy Endpoints](../configuration/controller.md#proxy-endpoints)). `deploy/controller/deployment.yaml` sets `--proxy-auth-secret-ref` so the controller generates and uses a config-API bearer token automatically; point your own proxy's `PROXY_AUTH_TOKEN` env at the same Secret (`auth-token` key) via a pod-level `secretKeyRef` so it validates pushes against the same token. That variable is required in tunnel mode: the proxy refuses to start without it, or without `PROXY_ALLOW_UNAUTHENTICATED_CONFIG_API=1`. See [Config API Auth Wiring](../guides/l7-proxy.md#config-api-auth-wiring). The manifests also leave config API TLS off, which the chart turns on by default: to match it, add `--proxy-config-ca-secret` and `--proxy-config-tls-secret`, switch `--proxy-endpoints` to `https://`, grant the controller `update` on the serving-certificate Secret, and mount that Secret into your proxy with `PROXY_CONFIG_TLS_CERT_FILE` and `PROXY_CONFIG_TLS_KEY_FILE` — see [Config API TLS](../reference/security.md#config-api-tls).

### 5. Create GatewayClassConfig, GatewayClass, and Gateway

Edit `deploy/samples/gatewayclassconfig.yaml` with your tunnel ID:

```bash
kubectl apply --filename deploy/samples/gatewayclassconfig.yaml
kubectl apply --filename deploy/samples/gatewayclass.yaml
kubectl apply --filename deploy/samples/gateway.yaml
```

## Manifest Structure

The `deploy/` directory contains:

```text
deploy/
├── rbac/
│   ├── service_account.yaml
│   ├── role.yaml
│   └── role_binding.yaml
├── controller/
│   └── deployment.yaml
└── samples/
    ├── secrets.yaml
    ├── gatewayclassconfig.yaml
    ├── gatewayclass.yaml
    ├── gateway.yaml
    └── httproute.yaml
```

## Sample GatewayClassConfig

```yaml
apiVersion: cf.k8s.lex.la/v1alpha1
kind: GatewayClassConfig
metadata:
  name: cloudflare-tunnel-config
spec:
  tunnelID: "550e8400-e29b-41d4-a716-446655440000"
  cloudflareCredentialsSecretRef:
    name: cloudflare-credentials
  # accountId: "1234567890abcdef"  # Optional, auto-detected
```

The tunnel token is passed to the L7 proxy pod as the `TUNNEL_TOKEN` environment variable. In the Helm chart this is wired via `proxy.tunnelTokenSecretRef`; for a manual proxy deployment, expose the `cloudflare-tunnel-token` Secret to the proxy container the same way. To keep the token out of `/proc/<pid>/environ` and environment captures instead, mount the Secret into the proxy container and point `TUNNEL_TOKEN_FILE` at the key's file (the proxy accepts either variable, but not both; the file form needs a proxy image that supports `TUNNEL_TOKEN_FILE`, and the chart does the same with `proxy.tunnelTokenFromFile`). The token is not part of the GatewayClassConfig CRD spec.

## Sample GatewayClass

```yaml
apiVersion: gateway.networking.k8s.io/v1
kind: GatewayClass
metadata:
  name: cloudflare-tunnel
spec:
  controllerName: cf.k8s.lex.la/tunnel-controller
  parametersRef:
    group: cf.k8s.lex.la
    kind: GatewayClassConfig
    name: cloudflare-tunnel-config
```

## Sample Gateway

```yaml
apiVersion: gateway.networking.k8s.io/v1
kind: Gateway
metadata:
  name: cloudflare-tunnel
  namespace: cloudflare-tunnel-system
spec:
  gatewayClassName: cloudflare-tunnel
  listeners:
    - name: https
      port: 443
      protocol: HTTPS
      # Allow HTTPRoutes from all namespaces
      allowedRoutes:
        namespaces:
          from: All
```

## Upgrading

When upgrading manually, apply manifests in order:

1. Update the CRDs
2. Update RBAC resources
3. Update controller deployment, after setting both image tags in `deploy/controller/deployment.yaml` to the new release

Run this with `VERSION` set to the new tag as in [step 1](#1-install-the-crds). It starts from a fresh clone at that tag, made next to the old one rather than inside it: an older clone still holds the previous release's RBAC and Deployment.

```bash
cd ..
git clone --branch "${VERSION}" --depth 1 https://github.com/lexfrei/cloudflare-tunnel-gateway-controller.git cloudflare-tunnel-gateway-controller-${VERSION}
cd cloudflare-tunnel-gateway-controller-${VERSION}
kubectl apply \
  --filename "https://raw.githubusercontent.com/lexfrei/cloudflare-tunnel-gateway-controller/${VERSION}/charts/cloudflare-tunnel-gateway-controller/crds/cf.k8s.lex.la_gatewayclassconfigs.yaml" \
  --filename "https://raw.githubusercontent.com/lexfrei/cloudflare-tunnel-gateway-controller/${VERSION}/charts/cloudflare-tunnel-gateway-controller/crds/cf.k8s.lex.la_gatewayconfigs.yaml" \
  --filename "https://raw.githubusercontent.com/lexfrei/cloudflare-tunnel-gateway-controller/${VERSION}/charts/cloudflare-tunnel-gateway-controller/crds/cf.k8s.lex.la_externalbackends.yaml"
sed -i.bak -E "s#(ghcr\.io/lexfrei/cloudflare-tunnel-gateway-controller(-proxy)?):(<IMAGE_TAG>|[0-9.]+)#\1:${VERSION#v}#" deploy/controller/deployment.yaml
```

The fresh clone does not have your edits under `deploy/`, such as the `--proxy-endpoints` URL of your proxy, the config API TLS flags in `deploy/controller/deployment.yaml`, or the `update` grant on the serving-certificate Secret in `deploy/rbac/role.yaml`. `git -C <old clone> diff` lists them, along with the image-tag lines the `sed` above already set, which you skip. Carry the rest over now: applying the files without them puts the shipped defaults back, the controller stops reaching your proxy, and a removed grant fails only later, at certificate renewal. Then apply:

```bash
kubectl apply --filename deploy/rbac/
kubectl apply --filename deploy/controller/
```

## Uninstalling

```bash
kubectl delete --filename deploy/samples/gateway.yaml
kubectl delete --filename deploy/samples/gatewayclass.yaml
kubectl delete --filename deploy/samples/gatewayclassconfig.yaml
kubectl delete --filename deploy/controller/
kubectl delete --filename deploy/rbac/
kubectl delete namespace cloudflare-tunnel-system
```

This leaves the three project CRDs installed. Deleting a CRD deletes every object of its kind, so remove them only when no `GatewayClassConfig`, `GatewayConfig` or `ExternalBackend` is left that you want to keep, from the clone:

```bash
kubectl delete --filename charts/cloudflare-tunnel-gateway-controller/crds/
```

## Comparison with Helm

| Aspect | Helm | Manual |
|--------|------|--------|
| CRD management | Installed on first install, applied by hand on upgrade | Manual |
| RBAC setup | Automatic | Manual |
| Upgrades | `helm upgrade` | `kubectl apply` |
| Rollback | `helm rollback` | Manual |
| Value validation | Schema validation | None |
| Templating | Built-in | None |

## When to Use Manual Installation

- Air-gapped environments without Helm access
- Strict policy requirements against Helm
- Custom modifications not supported by chart
- Educational/debugging purposes

For production deployments, the Helm chart is strongly recommended for its ease of use, upgrade path, and validation features.
