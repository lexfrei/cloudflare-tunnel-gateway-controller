# Configuration

This section covers all configuration options for the Cloudflare Tunnel Gateway Controller.

## Overview

The controller can be configured at multiple levels:

1. **Controller Options** - CLI flags and environment variables
2. **Helm Values** - Deployment configuration via Helm chart
3. **GatewayClassConfig** - Cloudflare API credentials and tunnel UUID

## Sections

<div class="grid cards" markdown>

-   :material-console:{ .lg .middle } **Controller Options**

    ---

    CLI flags, environment variables, and runtime configuration.

    [:octicons-arrow-right-24: Controller Options](controller.md)

-   :material-kubernetes:{ .lg .middle } **Helm Values**

    ---

    Complete reference for Helm chart configuration values.

    [:octicons-arrow-right-24: Helm Values](helm-values.md)

-   :material-cog:{ .lg .middle } **GatewayClassConfig**

    ---

    Custom Resource for tunnel credentials and tunnel identity (Cloudflare API token + Tunnel UUID).

    [:octicons-arrow-right-24: GatewayClassConfig](gatewayclassconfig.md)

-   :material-server-network:{ .lg .middle } **L7 Proxy Configuration**

    ---

    Helm values for the L7 reverse proxy: replicas, resources, health probes, networking, and security contexts.

    [:octicons-arrow-right-24: L7 Proxy Values](helm-values.md#l7-proxy-configuration)

</div>

## Configuration Flow

```mermaid
flowchart LR
    subgraph Kubernetes
        GCC[GatewayClassConfig]
        SEC[Secrets]
    end

    subgraph Controller
        RES[ConfigResolver]
        CONFIG[ResolvedConfig]
        CTRL[Controllers]
    end

    GCC --> RES
    SEC --> RES
    RES --> CONFIG
    CONFIG --> CTRL
```

## Quick Reference

| Configuration | Source | Purpose |
|---------------|--------|---------|
| `--controller-name` | CLI flag | GatewayClass `spec.controllerName` this instance binds to |
| `--cloudflare-ip-ranges` | CLI flag | Cloudflare edge CIDRs for the dedicated planes of a class with `restrictPerGatewayEgress` (the chart wires `networkPolicy.cloudflareIpRanges`) |
| `--proxy-endpoints` | CLI flag | Proxy config-API URLs (required; the chart wires this to the proxy headless Service) |
| `tunnelID` | GatewayClassConfig | Cloudflare Tunnel UUID |
| `accountId` | GatewayClassConfig | Optional account ID override (auto-detected otherwise) |
| `cloudflareCredentialsSecretRef` | GatewayClassConfig | API token Secret reference (optional — omit for [no-API mode](gatewayclassconfig.md#no-api-mode)) |
| `allowSharedTunnels` | GatewayClassConfig | Permit dedicated data planes to share one tunnel across namespaces (default `false`; refused otherwise) |
| `maxDataPlanesPerNamespace` | GatewayClassConfig | Cap on dedicated data planes per namespace (unset means no cap; `0` is rejected) |
| `restrictPerGatewayEgress` | GatewayClassConfig | Restrict the egress of the class's dedicated data planes as `proxy.networkPolicy.egressRestricted` restricts the shared proxy's (default `false`) |
| `perGatewayDataPlanes.defaultGatewayConfigName` | GatewayClassConfig | GatewayConfig, in each Gateway's own namespace, that gives every Gateway of the class without its own `parametersRef` a dedicated data plane (unset keeps the shared plane) |
| `proxy.tunnelTokenSecretRef` | Helm values | Tunnel token Secret reference (consumed by the proxy pod) |
