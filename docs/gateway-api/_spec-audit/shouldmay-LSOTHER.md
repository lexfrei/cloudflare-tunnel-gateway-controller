# SHOULD / MAY audit — ListenerSet (LS-), object_reference (OR-), exempt types (OTHER-)

Gateway API v1.7.0 for the rows the v1.6.3 → v1.7.0 diff touches or added, v1.6.2 for the rest (Standard channel; originally audited at v1.5.1, re-checked against the v1.6.2 keyword text, see `00-compliance-matrix.md` "Baseline refreshes since v1.5.1"). Architecture: in-process L7 proxy; TLS terminated at Cloudflare edge (no in-cluster SNI layer); TLSRoute/TCPRoute/UDPRoute exempt — TCPRoute/UDPRoute went GA into the Standard channel in v1.6.0 (kubernetes-sigs/gateway-api#4920, #4923) but remain unimplemented, same verdicts. Conformance suite green this cycle including `features.SupportListenerSet`.

## SHOULD / SHOULD NOT table

| ID | Keyword | Verdict | Evidence | Notes |
| --- | --- | --- | --- | --- |
| LS-02 | SHOULD (lc) | N-A | No Policy CRD targets ListenerSet listeners; grep PolicyTargetRef/attachPolicy = only BackendTLSPolicy which targets Services not listeners | "Reject policy if it cannot apply to specific listeners" — controller implements no Policy that attaches to ListenerSet listeners, so the clause has nothing to act on. |
| LS-05 | SHOULD | HONOURED-TESTED (TestListenerSetStatus_NeverLeaksSecretContents) | listenerset_controller.go computeAcceptance (messages = own fixed constants + operational err.Error() only); buildListenerSetEntryStatuses (per-entry verdicts only); listenerSetMessageForAccepted/Programmed | Status never echoes parent/sibling Secret contents or sibling TLS cert data; only the child's own-entry verdicts plus operational error strings (list/eval failures) surface. Honoured by construction. Non-leak is pinned by TestListenerSetStatus_NeverLeaksSecretContents (marker secrets on parent and conflicting sibling never reach the child status JSON). |
| LS-10 | SHOULD | N-A | listenerset_types.go `ListenerEntry.Hostname` (HTTPS SHOULD match SNI+Host); docs/gateway-api/limitations.md "Gateway Listener Configuration" (edge TLS termination); same UnsupportedProtocol verdict applies to LS entries | HTTPS dual-layer SNI+Host match: TLS terminated at Cloudflare edge, no in-cluster SNI layer to match; HTTP-layer Host still matched by proxy. Documented. |
| LS-40 | SHOULD NOT (lc) | HONOURED-TESTED | listenerset_controller.go only emits ListenerConditionAccepted/Programmed/ResolvedRefs/Conflicted; grep ListenerEntryConditionReady outside vendor = none | Reserved "Ready" condition is never set by the controller; conformance (SupportListenerSet) green. |
| OR-03 | SHOULD NOT | DEVIATED-DOCUMENTED | service_resolver.go `resolveServiceURL` actively supports ExternalName (scheme://ExternalName:port); object_reference_types.go `BackendObjectReference.Kind` (SHOULD NOT, CVE-2021-25740); docs/gateway-api/limitations.md "Controller Limitations", "Non-Service backend kinds" | Deliberate documented deviation: ExternalName Services are supported; limitations.md "Non-Service backend kinds" cites CVE-2021-25740 and the namespace-write + ReferenceGrant trust boundary. Per task brief — DO NOT re-file. |
| OTHER-45 | SHOULD | HONOURED-TESTED | gatewayclass_controller.go reconcileFinalizer; vendor apis/v1beta1/gatewayclass_types.go `GatewayClass` | v1beta1 alias of GC-02 (same v1 storage, same reconciler). Resolved together with GC-02: the finalizer is now managed; see the GC-02 row. |
| OTHER-48 | SHOULD | N-A | test/conformance/conformance_test.go exemptFeatures | TLSRoute is not served. |

## MAY table

| ID | Verdict | Evidence | Notes |
| --- | --- | --- | --- |
| LS-04 | OMITTED-INTENTIONAL | listenerset_types.go (MAY reject via TooManyListeners); grep TooManyListeners in internal/ = none; CRD MaxItems=64 caps entries at API-server level | Controller never emits the TooManyListeners ListenerEntryStatus reason. The MAY is optional; the apiserver CEL MaxItems=64 already bounds entry count, so the runtime rejection condition is intentionally not implemented. |
| LS-14 | IMPLEMENTED-TESTED | routebinding/listenerset.go ValidateBindingForListenerSet -> evaluateListenerBinding (hostname + namespace + kind + sectionName/port); buildListenerSetEntryStatuses FilterSupportedKinds; tests internal/routebinding/listenerset_test.go; conformance features.SupportListenerSet | AllowedRoutes namespace (Same/All/Selector) + kind filtering honoured per ListenerSet entry. Covered by unit tests and the green conformance ListenerSet feature. |
