# Exempt/secondary type clause assessment (OTHER-*)

Channel note (v1.6.0): TCPRoute and UDPRoute went GA into the Standard channel (kubernetes-sigs/gateway-api#4920, #4923); their canonical Go types moved to `apis/v1`. The verdicts below are unaffected — the tunnel data plane is HTTP(S)-only, so both remain unsupported/exempt regardless of which channel ships their CRDs.

| ID | Keyword | Class | Status | Evidence | Notes |
| --- | --- | --- | --- | --- | --- |
| OTHER-01 | MUST | N/A | NA | test/conformance/conformance_test.go `exemptFeatures` SupportTLSRoute; docs/gateway-api/limitations.md "Route Types Not Supported" | TLSRoute not supported; tunnel is HTTP(S)-only (TLS terminated at edge); no TLSRoute reconciler exists. |
| OTHER-06 | MUST | N/A | NA | test/conformance/conformance_test.go `exemptFeatures` SupportTLSRoute; docs/gateway-api/limitations.md "Route Types Not Supported" | TLSRoute hostname-matching N/A; no TLSRoute handler — TLS listeners marked Accepted=False/UnsupportedProtocol. |
| OTHER-09 | MUST | N/A | NA | test/conformance/conformance_test.go `exemptFeatures` SupportTLSRoute; docs/gateway-api/limitations.md "Gateway Listener Configuration" | TLSRoute not supported; TLS listener protocol has no data plane and is rejected (UnsupportedProtocol). |
| OTHER-10 | MUST | N/A | NA | test/conformance/conformance_test.go `exemptFeatures` SupportTLSRoute | TLSRoute attach validation N/A; no TLSRoute support; TLS listeners rejected at listener status. |
| OTHER-11 | MUST | N/A | NA | test/conformance/conformance_test.go `exemptFeatures` SupportTLSRoute; docs/gateway-api/limitations.md "Route Types Not Supported" | TLSRouteRule.Name uniqueness N/A; no TLSRoute reconciler. |
| OTHER-20 | MUST | N/A | NA | test/conformance/conformance_test.go `exemptFeatures` SupportTLSRoute; docs/gateway-api/limitations.md "Route Types Not Supported" | v1alpha2 TLSRoute alias of OTHER-06; TLSRoute not supported. |
| OTHER-23 | MUST | N/A | NA | docs/gateway-api/limitations.md "Route Types Not Supported" TCPRoute Not supported; internal/tunnel/origin.go ProxyTCP rejects TCP | TCPRouteRule.Name uniqueness N/A; no TCPRoute reconciler; Cloudflare Tunnel is HTTP-focused. |
| OTHER-25 | MUST | N/A | NA | docs/gateway-api/limitations.md "Route Types Not Supported" TCPRoute Not supported; internal/tunnel/origin.go ProxyTCP rejects TCP | TCPRoute backend-rejection N/A; TCP proxying explicitly rejected, no TCPRoute data plane. |
| OTHER-28 | MUST | N/A | NA | test/conformance/conformance_test.go `exemptFeatures` SupportUDPRoute; docs/gateway-api/limitations.md "Route Types Not Supported" | UDPRouteRule.Name uniqueness N/A; no UDPRoute reconciler; no UDP support in tunnels. |
| OTHER-30 | MUST | N/A | NA | test/conformance/conformance_test.go `exemptFeatures` SupportUDPRoute; docs/gateway-api/limitations.md "Route Types Not Supported" | UDPRoute backend-rejection N/A; no UDPRoute data plane; tunnels have no UDP support. |
| OTHER-33 | MUST NOT | ReferenceGrant | MET | internal/referencegrant/validator.go grantAllowsReference; internal/referencegrant/validator_test.go | v1alpha2 ReferenceGrant alias; same storage as v1beta1 — Validator denies ungranted cross-namespace refs. |
| OTHER-44 | MUST | GatewayClass | MET | v1beta1 alias of GC-01; limitations.md "GatewayClass changes propagate to existing Gateways" | Same storage and reconciler as the v1 GatewayClass: changes propagate to existing Gateways, and that is documented. |
| OTHER-45 | SHOULD | GatewayClass | MET | v1beta1 alias of GC-02; internal/controller/gatewayclass_controller.go `reconcileFinalizer` | The gateway-exists finalizer is added while a Gateway uses the class and removed when none does. |
| OTHER-47 | MUST NOT | ReferenceGrant | MET | internal/referencegrant/validator.go grantAllowsReference; internal/referencegrant/validator_test.go | v1beta1 ReferenceGrant (GA storage version the controller imports); Validator denies ungranted cross-namespace refs. |
| OTHER-48 | SHOULD / MAY | N/A | NA | test/conformance/conformance_test.go exemptFeatures (TLSRoute) | TLSRoute is not served (TLS listeners are refused as UnsupportedProtocol). |
