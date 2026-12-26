# Installation

This guide covers installing the Cloudflare Tunnel Gateway Controller using Helm.

## Helm Installation

Helm is the only supported installation method. It installs the CRDs and RBAC on the first install; `helm upgrade` does not update the CRDs, so apply them by hand on each upgrade, as [Upgrading](#upgrading) below describes.

### Basic Installation

```bash
kubectl create namespace cloudflare-tunnel-system
kubectl create secret generic cloudflare-credentials \
  --namespace cloudflare-tunnel-system \
  --from-literal=api-token="YOUR_API_TOKEN"
kubectl create secret generic cloudflare-tunnel-token \
  --namespace cloudflare-tunnel-system \
  --from-literal=tunnel-token="YOUR_TUNNEL_TOKEN"

helm install cloudflare-tunnel-gateway-controller \
  oci://ghcr.io/lexfrei/charts/cloudflare-tunnel-gateway-controller \
  --namespace cloudflare-tunnel-system \
  --set gatewayClassConfig.create=true \
  --set gatewayClassConfig.tunnelID=YOUR_TUNNEL_ID \
  --set gatewayClassConfig.cloudflareCredentialsSecretRef.name=cloudflare-credentials \
  --set proxy.tunnelTokenSecretRef.name=cloudflare-tunnel-token
```

### Installation with Values File

Create a `values.yaml` file:

```yaml
gatewayClassConfig:
  create: true
  tunnelID: "550e8400-e29b-41d4-a716-446655440000"
  cloudflareCredentialsSecretRef:
    name: cloudflare-credentials

# L7 proxy data plane (embeds cloudflared transport in-process).
# tunnelTokenSecretRef.name is REQUIRED — the chart will fail install otherwise.
proxy:
  replicas: 2
  tunnelTokenSecretRef:
    name: cloudflare-tunnel-token

# Controller deployment
replicaCount: 2
resources:
  limits:
    memory: 256Mi
  requests:
    cpu: 100m
    memory: 128Mi
leaderElection:
  enabled: true
```

Then install:

```bash
helm install cloudflare-tunnel-gateway-controller \
  oci://ghcr.io/lexfrei/charts/cloudflare-tunnel-gateway-controller \
  --namespace cloudflare-tunnel-system \
  --create-namespace \
  --values values.yaml
```

The chart always deploys the in-process L7 proxy alongside the controller (this is the only data plane). For the full list of proxy knobs, see the [Helm values reference](../configuration/helm-values.md) and the [L7 Proxy Guide](../guides/l7-proxy.md).

## Verify Installation

Check that the controller and proxy pods are running:

```bash
kubectl get pods --namespace cloudflare-tunnel-system
```

Expected output:

```text
NAME                                                            READY   STATUS    RESTARTS   AGE
cloudflare-tunnel-gateway-controller-7d8f9b6c5d-x2j9k           1/1     Running   0          30s
cloudflare-tunnel-gateway-controller-proxy-5c4d8b7f6c-m8n3l     1/1     Running   0          30s
cloudflare-tunnel-gateway-controller-proxy-5c4d8b7f6c-pqr4t     1/1     Running   0          30s
```

Check GatewayClass:

```bash
kubectl get gatewayclass cloudflare-tunnel
```

Expected output:

```text
NAME               CONTROLLER                          ACCEPTED   AGE
cloudflare-tunnel  cf.k8s.lex.la/tunnel-controller     True       30s
```

## Upgrading

`helm upgrade` does not update the project CRDs. Apply the CRDs of the release you upgrade to first, as described in [CRD upgrades](../upgrading/index.md#crd-upgrades), and read the [upgrade guide](../upgrading/index.md) for each version you pass. Then upgrade the chart:

```bash
helm upgrade cloudflare-tunnel-gateway-controller \
  oci://ghcr.io/lexfrei/charts/cloudflare-tunnel-gateway-controller \
  --namespace cloudflare-tunnel-system \
  --values values.yaml
```

## Uninstalling

To remove the controller:

```bash
helm uninstall cloudflare-tunnel-gateway-controller \
  --namespace cloudflare-tunnel-system
```

!!! warning "Cleanup"

    Uninstalling the Helm release will remove the controller and proxy pods. The tunnel configuration in Cloudflare will remain. To fully clean up, delete the tunnel from the Cloudflare dashboard.

    If `proxy.authTokenSecretRef.name` is empty (the default), the controller also generated a config-API bearer token into a Secret named `<fullname>-proxy-auth-token`, where `<fullname>` is the Helm release fullname (typically `<release>-cloudflare-tunnel-gateway-controller`, or just `<release>` when the release name already contains the chart name). Helm never rendered that Secret, the controller created it directly via the Kubernetes API, so `helm uninstall` does not remove it either. This is deliberate: reinstalling under the same release name picks the existing token back up instead of generating a new one, so the proxy never has to roll just because you reinstalled. To remove it as part of a full cleanup, first find the exact name your release rendered, then delete it:

    ```bash
    helm get manifest <release> | grep -m1 'proxy-auth-secret-ref'

    kubectl delete secret <fullname>-proxy-auth-token --namespace cloudflare-tunnel-system
    ```

    With `proxy.configAPITLS.enabled` (the default) the controller also created two Secrets for config API TLS in the same way: `<fullname>-config-ca`, which holds the CA private key, and `<fullname>-proxy-config-tls`, the shared proxy's serving certificate. They stay after `helm uninstall` on purpose too: a reinstall under the same release name reuses the CA, so certificates it issued keep verifying. For a full cleanup delete both:

    ```bash
    kubectl delete secret <fullname>-config-ca <fullname>-proxy-config-tls --namespace cloudflare-tunnel-system
    ```

## Alternative: External Secrets

For production deployments, consider using [External Secrets Operator](https://external-secrets.io/) to sync the Cloudflare credentials from an external store. Configure a `SecretStore` or `ClusterSecretStore` for your provider as the [External Secrets provider guides](https://external-secrets.io/latest/provider/aws-secrets-manager/) describe, then create one `ExternalSecret` per Secret the chart reads:

```yaml
apiVersion: external-secrets.io/v1
kind: ExternalSecret
metadata:
  name: cloudflare-credentials
  namespace: cloudflare-tunnel-system
spec:
  refreshInterval: 1h
  secretStoreRef:
    name: vault-backend
    kind: ClusterSecretStore
  target:
    name: cloudflare-credentials
  data:
    - secretKey: api-token
      remoteRef:
        key: cloudflare/api-token
---
apiVersion: external-secrets.io/v1
kind: ExternalSecret
metadata:
  name: cloudflare-tunnel-token
  namespace: cloudflare-tunnel-system
spec:
  refreshInterval: 1h
  secretStoreRef:
    name: vault-backend
    kind: ClusterSecretStore
  target:
    name: cloudflare-tunnel-token
  data:
    - secretKey: tunnel-token
      remoteRef:
        key: cloudflare/tunnel-token
```

The resulting Secrets carry the names and keys the chart expects, so install with `charts/cloudflare-tunnel-gateway-controller/examples/external-secrets-values.yaml` from this repository after setting your tunnel ID in it.

## Next Steps

After installation, proceed to [Quick Start](quickstart.md) to create your first HTTPRoute.
