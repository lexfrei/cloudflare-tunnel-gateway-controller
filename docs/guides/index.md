# Guides

This section contains step-by-step guides for common integration scenarios and advanced configurations.

## Available Guides

<div class="grid cards" markdown>

-   :material-dns:{ .lg .middle } **External-DNS Integration**

    ---

    Automatic DNS record management with external-dns.

    [:octicons-arrow-right-24: External-DNS](external-dns.md)

-   :material-swap-horizontal:{ .lg .middle } **Cross-Namespace Routing**

    ---

    Route traffic to services in different namespaces using ReferenceGrant.

    [:octicons-arrow-right-24: Cross-Namespace](cross-namespace.md)

-   :material-shield-lock:{ .lg .middle } **External Authorization**

    ---

    Ask an authorization service about every request a route rule matches with the `ExternalAuth` filter.

    [:octicons-arrow-right-24: External Authorization](external-auth.md)

-   :material-server-network:{ .lg .middle } **L7 Proxy**

    ---

    Configure the built-in L7 reverse proxy for full HTTPRoute support including header matching, traffic splitting, and request filters.

    [:octicons-arrow-right-24: L7 Proxy](l7-proxy.md)

-   :material-chart-line:{ .lg .middle } **Monitoring**

    ---

    Set up Prometheus metrics, Grafana dashboards, and alerting.

    [:octicons-arrow-right-24: Monitoring](monitoring.md)

-   :material-account-group:{ .lg .middle } **Multi-Tenancy**

    ---

    Scope listeners per tenant, enforce hostname ownership twice, and detect route collisions.

    [:octicons-arrow-right-24: Multi-Tenancy](multi-tenancy.md)

-   :material-shield-lock:{ .lg .middle } **Per-Gateway Isolation**

    ---

    Give a Gateway its own proxy Deployment and Cloudflare Tunnel for hard data-plane isolation.

    [:octicons-arrow-right-24: Per-Gateway Isolation](per-gateway-isolation.md)

-   :material-rocket-launch:{ .lg .middle } **Knative Serving**

    ---

    Run Knative Serving via net-gateway-api without revisions getting stuck not-Ready.

    [:octicons-arrow-right-24: Knative Serving](knative-serving.md)

</div>

## Prerequisites

Before following these guides, ensure you have:

1. Completed the [Getting Started](../getting-started/index.md) guide
2. A working Cloudflare Tunnel Gateway Controller installation
3. Familiarity with Kubernetes and Gateway API concepts

## Choosing a Guide

| Use Case | Recommended Guide |
|----------|-------------------|
| L7 proxy configuration and tuning | [L7 Proxy](l7-proxy.md) |
| Automatic DNS record creation | [External-DNS](external-dns.md) |
| Multi-namespace service mesh | [Cross-Namespace Routing](cross-namespace.md) |
| Production observability | [Monitoring](monitoring.md) |
| Shared cluster with multiple teams | [Multi-Tenancy](multi-tenancy.md) |
| Hard tenant isolation (own proxy + tunnel) | [Per-Gateway Isolation](per-gateway-isolation.md) |
| Knative Serving revisions stuck not-Ready | [Knative Serving](knative-serving.md) |
