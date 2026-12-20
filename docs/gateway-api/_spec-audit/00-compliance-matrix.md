# Gateway API v1.7.0 spec compliance matrix

Clause-by-clause audit of the implementation against the normative (RFC-2119) surface of `sigs.k8s.io/gateway-api v1.7.0` Standard channel, read from `vendor/` while that version was vendored; the v1.6.3 → v1.7.0 tag diff was read clause by clause in the "v1.7.0 refresh" below, and the audit was last at v1.6.2 before that (v1.6.3 changed no API). The full clause extraction and adversarial verification were performed at v1.5.1; the audit was then refreshed against the verified v1.5.1 → v1.6.0 tag diff (see "Baseline refreshes since v1.5.1" below) — v1.6.1 followed as a conformance/test-infrastructure-only patch release with no API or CRD changes (upstream v1.6.1 release notes) and v1.6.2 changed one godoc support level without touching the normative surface, so the v1.6.0 clause diff still covers every release absorbed here; the two object-name clauses it missed were rowed in the v1.6.2 sync below. Like its `rows-*.md` siblings, this file records an audit someone performed at a stated version. A dependency bump does not update it, so it can sit behind the vendored module until the next audit; comparing the version above against `go.mod` is how you tell. This is the deliverable the closed audit issue asked for: every implemented resource's normative clauses classified honoured / justified-deviation / violated, with code evidence.

## Method

1. Extracted every MUST / MUST NOT / SHOULD / SHOULD NOT / MAY clause from the vendored godoc into `01-clause-inventory.md`, by type. The counts here and in the dashboard are of the classified clause set in `rows-*.md`: 376 at v1.5.1, 378 after the v1.6.0 refresh added GW-106 and RG-06, 380 after GW-107 and SH-78 were added for the tunnel-ownership refusal, 381 after SH-48 rowed the second half of the foreign-condition clause, 397 after the v1.6.2 sync added 16 rows for clauses the earlier passes left out (GW-108..GW-115, GC-24, GC-25, HR-73..HR-76, GR-54, POL-19), 419 after the v1.7.0 refresh added 22 (HR-77..HR-85, GR-55..GR-57, GW-116..GW-120, SH-79..SH-82, OTHER-48), and 436 after the ExternalAuth rows added 17 (HR-86..HR-100, BTLS-29, GW-121; see "ExternalAuth text"). That set is the inventory plus the cross-cutting GEP-01..GEP-08 rows: the inventory holds the field-godoc extraction alone, and the GEP rows come from step 2's `02-gep-notes.md`.
2. Added cross-cutting GEP/concept requirements not in field godoc (policy attachment GEP-713, route-attachment semantics) — `02-gep-notes.md`.
3. Classified each clause CRD-enforced / controller-actionable / N/A-tunnel and assessed status MET / PARTIAL / GAP / NA against the real code — per-type detail in `rows-<TYPE>.md`.
4. Ran the official conformance suite (Gateway HTTP + gRPC profiles) against a fresh kind cluster + real Cloudflare test tunnel as pass/fail ground truth.
5. Adversarially re-verified every GAP — a skeptic tried to refute each (CRD enforcement, N/A, conditional-satisfied, documented-deviation) before it was allowed to stand. 18 of 25 first-pass GAPs did not survive.

## Dashboard (436 clauses: 376 from the v1.5.1 first-pass classification, 2 added by the v1.6.0 refresh — GW-106 MET, RG-06 NA — 2 covering the tunnel-ownership refusal — GW-107 MET, SH-78 GAP — SH-48 MET, 16 added by the v1.6.2 sync — classified 11 MET, GW-112 PARTIAL, 4 NA — and 22 added by the v1.7.0 refresh — classified 5 MET, HR-79 PARTIAL, HR-77 DOWNGRADE-DOCUMENTED (since moved), 15 NA — and 17 added for the ExternalAuth text and two v1.7 lowercase clauses beside it — classified 7 MET, 4 PARTIAL, 2 GAP, 4 NA)

Counts are the current `rows-*.md` verdicts (`cat rows-*.md | grep -E '^\| [A-Z]+-[0-9]+ \|' | awk -F'|' '{print $5}' | sort | uniq -c`); rows move as fixes land, so the table drifts from the first-pass split of 221 MET / 31 PARTIAL / 25 GAP / 99 N/A that this table carried when the matrix was first published. The 25 first-pass GAPs are traced under "Adversarial verification".

| Status | Count |
| --- | --- |
| MET | 304 |
| PARTIAL | 22 |
| GAP | 2 |
| REFUTED | 1 |
| DOWNGRADE-NA | 1 |
| DOWNGRADE-MET | 1 |
| DOWNGRADE-CONDITIONAL | 1 |
| DOWNGRADE-DOCUMENTED | 6 |
| N/A (tunnel architecture / exempt / MAY not taken) | 98 |

DOWNGRADE-DOCUMENTED marks a recommendation the controller does not follow on purpose, with the reason in limitations.md: OR-03 (ExternalName Services), since the v1.6.2 sync BTLS-04 (a policy may list several targetRefs), SH-78 (Pending with Accepted=False for a permanent refusal), since the v1.7.0 refresh HR-77 (since moved), and since retries were narrowed HR-81 (no retry after a backendRequest timeout, which HR-77 asks for), and GEP-17 and GEP-18 in `02-gep-notes.md` (the tunnel CNAME stays in `status.addresses` when it matches no entry; `AddressNotUsable` where GEP-5093 names `AddressNotAssigned`), and HR-84 and GR-56 (`GatewayRouteHostnameIntersectionPrecedence` supported but not claimed). It is the rows' spelling of DEVIATED-DOCUMENTED in the `shouldmay-*.md` tables.

Conformance ground truth (v1.5.1 run): 76 top-level subtests PASS, 54 SKIP (documented TLS/TCP/UDP/Mesh/WebSocket/GRPCRouteWeight/HTTPS-listener), **0 FAIL** (`go test ... ok 293s`). GRPCRouteWeight and HTTPRouteBackendProtocolWebSocket were among the SKIPs at that run; both are de-skipped in the current suite configuration (`test/conformance/conformance_test.go`, pinned by `TestStaleSkipsStayLifted`) now that gateway-api v1.6.0 added the injectable `suite.GRPCClient` / `suite.WebSocketDialer` hooks those tests needed, so the current skip categories are TLS/TCP/UDP/Mesh/HTTPS-listener plus the BackendTLSPolicy-gated tests. Conformance ground truth (v1.6.1 run): 77 top-level subtests PASS, 76 SKIP, **0 FAIL** (`go test ... ok 487s`, kind + real Cloudflare Tunnel). Both runs were green; the audit's value is the normative surface the suite does not exercise.

## v1.6.2 sync

The rows were re-read against the vendored v1.6.2 text and the code on master. File and line references became symbol references, since the line numbers had drifted. Verdict changes, each re-checked against the code:

- PARTIAL → MET: GR-24 (RequestMirror is Extended, the core filter is served), HR-21 and HR-24 (explicit `0s` disables the timeout, pinned by tests), HR-60 (Location carries no port, which is the scheme's well-known one), BTLS-06 (one resolver for HTTPRoute, GRPCRoute and mirror backends).
- NA → MET: GR-48 (a TLS appProtocol without a policy reports UnsupportedProtocol on the gRPC path), OTHER-45 (v1beta1 alias of GC-02).
- GAP → PARTIAL: HR-04, to match GR-16: documented, with an opt-in ValidatingAdmissionPolicy.
- PARTIAL → NA: GW-43 (its SNI premise is edge-side; the 404 it asks for is GW-106).
- MET → NA: GW-50, GW-51 (h2c on the client-facing listener is the edge's choice; the rows had read it as the backend hop).
- NA → PARTIAL: SH-19 (the Standard CRD enforces parentRef distinctness, but compares `namespace` literally, so an unset namespace and the route's own namespace count as different parents).
- NA → DOWNGRADE-DOCUMENTED: BTLS-04 (`shouldmay-BTLS.md` already had it as DEVIATED-DOCUMENTED).
- MET → PARTIAL: GW-88 and LS-35, with the new GW-112: a cross-namespace certificate reference of a kind other than Secret is reported InvalidCertificateRef (InvalidClientCertificateRef for the client certificate) before any grant check, where the clause asks for RefNotPermitted when no ReferenceGrant allows it.

Since the sync, GW-88, GW-112 and LS-35 moved PARTIAL → MET: the ReferenceGrant is checked before the kind, and only a grant naming the reference's own kind allows it.

Kept as recorded, pending a maintainer decision: GW-02 and GW-24 (listeners matched without their port), GW-101 and GW-103 (no OverlappingTLSConfig), GR-14 and GR-15 (HTTPRoute/GRPCRoute hostname conflict), SH-33 and SH-34 (an unparseable timeout or retry policy is reported as "Dropped Rule" while the rule keeps serving), SH-78 (Pending with Accepted=False), HR-62 (the scheme of a scheme-less redirect).

Since then, maintainer decisions resolved most of those:

SH-78 moved GAP → DOWNGRADE-DOCUMENTED: the retryable causes now report Accepted=Unknown, and only the permanent refusals keep Pending with Accepted=False.

SH-33 and SH-34 stay MET with the pending note resolved: an unparseable timeout or retry policy now drops its rule instead of serving it without the field.

GR-14 and GR-15 stay MET with the pending note resolved: the rejection follows the vendored godoc's MUST and is scoped to routes attached to the same listener, and the loser is rejected only on the Gateway carrying that listener.

GW-101, GW-103 and GW-105 moved NA → MET: overlapping hostnames among HTTPS listeners on one port now raise OverlappingTLSConfig on every listener involved, and it is never written False.

HR-50 and HR-65 moved NA → MET: the proxy runs HTTP ExternalAuth on HTTPRoute rules, failing closed, and checks the path prefix again on the proxy. HR-48 and HR-53 stay NA: they bind the authorization service, not the implementation.

GW-02 and GW-24 stay MET with the pending note resolved, and HR-59 and HR-62 moved PARTIAL → MET: the proxy matches each request to a listener by hostname, the port the edge keeps in `Host` and the scheme it sets in `X-Forwarded-Proto`, and a scheme-less redirect keeps the request's scheme and port. HR-01 moved MET → PARTIAL with it: the port named in `Host` selects the listener, since the edge carries the connection port nowhere else.

HR-83 and GR-55 moved NA → MET, HR-84 and GR-56 NA → DOWNGRADE-DOCUMENTED, and HR-85 and GR-57 MET → NA: routes that narrow to the same hostname on one listener are ranked by the hostnames they declared, so the intersection fallback the MAY permits is no longer taken. `GatewayRouteHostnameIntersectionPrecedence` is not claimed, because its conformance tests need a separate address per Gateway (limitations.md "Gateways share the tunnel address").

## v1.7.0 refresh

Read against the upstream v1.7.0 release notes and the v1.6.3 → v1.7.0 diff of `apis/`, `pkg/features/`, `config/crd/standard/` and `conformance/tests/`, on the code of this branch. Every uppercase keyword the diff adds to `apis/v1` godoc now sits in a row; the rewritten retry clauses replace the HR-26 and HR-28 text. Clause line numbers of rows the diff did not touch were not re-pinned.

| Delta | Upstream PR | Classification | Where it landed |
| --- | --- | --- | --- |
| HTTPRoute `retry` (codes, attempts, backoff) moves to the Standard channel; features HTTPRouteRetry and HTTPRouteRetryBackendTimeout replaced by HTTPRouteRetryCodes (Standard) | kubernetes-sigs/gateway-api#5357, #5167 | The retry rows now apply to Standard-channel installs. The conformance suite claims RetryCodes and RetryConnectionError in every run instead of only against Experimental CRDs. | HR-26, HR-28 rewritten; `test/conformance/conformance_test.go`. |
| Retry only when the backend did not process the request; SHOULD NOT retry maybe-processed failures by default; MUST document doing so | #5269, #5359 | The proxy retries every transport error, a reset after sending and a per-attempt timeout included. Kept, so the bump changes no routing behaviour, and documented. | HR-26, HR-77 DOWNGRADE-DOCUMENTED, HR-78 MET; limitations.md "Retries". |
| `attempts` defaults to 1, minimum 0; an explicit zero MUST disable retries | #5269, #5387 | The retry policy honours 0. net/http's own replay of an idempotent request on a failed reused connection is outside the policy. | HR-79 PARTIAL. |
| `backoff` is a base interval with an implementation-specific curve; immediate retriers MUST NOT advertise it | #5359 | Fixed wait, floored at 10ms: within the new wording, and never immediate. | HR-28, HR-80, HR-81, HR-82. |
| Route precedence by original route hostnames (SHOULD, Extended feature GatewayRouteHostnameIntersectionPrecedence) for HTTPRoute, GRPCRoute, TLSRoute | #5212 | Implemented for HTTPRoute and GRPCRoute: routes sharing a served hostname rank by the hostnames they declared, before match specificity. Not claimed: the conformance tests need a separate address per Gateway. TLSRoute is not served. Upstream expects the feature to move to Core. | HR-83..HR-85, GR-55..GR-57, OTHER-48; `test/conformance/conformance_test.go`; limitations.md "Route Conflict Resolution", "Gateways share the tunnel address". |
| GRPCRoute godoc: cross-type hostname conflict is MAY-reject, with MUST accept exactly one when rejecting | (tag diff) | The godoc now matches the v1.6.0 site docs; the controller's rejection is the permitted option. | Inventory GR-14; `rows-GR.md` GR-14. |
| Rule `name` uniqueness CEL in the Standard CRDs | #5009 | Enforced at admission by v1.7.0 CRDs; the opt-in admission policy covers older ones. | HR-04, GR-16 PARTIAL → MET; limitations.md "Route rule name uniqueness". |
| Pre-routing listener filters on Gateway and ListenerSet listeners (Experimental) | #5315, #5370 | HTTP ExternalAuth runs on a Gateway listener of a Gateway alone on its dedicated tunnel, before routing and in list order; everything else is refused (`UnsupportedValue` or `ListenerFiltersRequireDedicatedTunnel`) and admits no route, and a ListenerSet entry with filters is always refused. A refused listener keeps its hostname for listener isolation. | GW-116..GW-119; limitations.md "Pre-routing listener filters". |
| ClusterTrustBundle in `caCertificateRefs` (Experimental) | #5272, #5356 | Frontend validation is refused. A BackendTLSPolicy CA ref of that kind resolves by name to the bundle's trust anchors when the cluster serves `certificates.k8s.io/v1`, and is `InvalidCACertificateRef` otherwise. The feature is not claimed: the v1.7.0 suite has no test for it, and BackendTLSPolicy itself is unclaimed. The clause adds no keyword, so no row was added. | GW-120; BTLS-14 and BTLS-16 evidence; limitations.md "Backend mTLS (BackendTLSPolicy)". |
| SessionPersistence reshaped (`sessionName` removed, `cookie`/`header`), XBackend, XTelemetryPolicy (Experimental) | #4873, #5046, #5287, #5323 | Not implemented; no controller surface. | SH-77 moved, SH-79..SH-82 NA. |
| Gateway address `routability`, the `AddressesAssigned` condition, features GatewayAddressRoutability and GatewayAddressRoutabilityCluster (Experimental) | #5304 | The godoc carries no keyword; the obligations are GEP-5093's, read at the v1.7.0 tag. A Hostname entry asking for a routability the tunnel lacks is unserved, `AddressesAssigned` is reported, and a partly served Gateway stays programmed. Both features are exempt: the tunnel has no IP address and no ClusterIP. The v1.7.0 suite has no test gated on either feature. | GEP-17..GEP-19 in `02-gep-notes.md`; GW-31, GW-87; GW-121 (the lowercase `k8s.io` reservation, rowed with the ExternalAuth rows); limitations.md "Address routability". |
| BackendTLSPolicy SANs and options, TLSRouteMixedMode marked Standard | #4999, #5412 | Channel labels only; BackendTLSPolicy verdicts stand, TLSRoute is exempt. | No row change. |
| New conformance tests | (release notes) | GRPCRouteMultipleGateways is skipped for the reason HTTPRouteMultipleGateways is. GatewayNameMaximumLength, HTTPRouteRuleOrder, the provisional HTTPRoutePreserveForeignStatus and GatewayPreserveForeignConditions tests and the provisional retry-with-timeout tests run. GRPCRouteRequestHeaderModifier and the provisional HTTPRouteBackendURLRewrite run, their features claimed; the gRPC test compares status, method, namespace and backend only, so its header assertions are not checked by the suite. BackendTLSPolicyGRPCRoute and BackendTLSPolicyPreserveForeignStatus do not run, because the `BackendTLSPolicy` feature stays unclaimed (limitations.md "Backend mTLS"); BackendTLSPolicyGRPCRoute also calls the gRPC helpers with a nil client, which dials the Gateway address instead of the tunnel client, so claiming the feature would not run it either. BackendTLSPolicyTLSRouteTerminate needs TLSRoute, which is exempt. | `test/conformance/conformance_test.go`. |

## ExternalAuth text

The inventory took its rows from uppercase keywords, and the ExternalAuth godoc states most of its obligations in lowercase, so HR-48, HR-50, HR-53 and HR-65 covered the filter only in part. Every obligation of `HTTPExternalAuthFilter`, `GRPCAuthConfig`, `HTTPAuthConfig` and `ForwardBodyConfig` now has a row, read from the v1.7.1 text, which changed four of them: an empty `allowedResponseHeaders` copies nothing where v1.7.0 copied every header, a list naming a control header MUST be refused and a header the answer's `Connection` names MUST be rejected (both new, uppercase), and a body over `forwardBody.maxSize` is answered 413 where v1.7.0 contradicted itself. A Gateway listener filter reuses the same type, and the proxy runs it with the same code, so these rows cover it too.

| Rows | Verdict | Note |
| --- | --- | --- |
| HR-87, HR-89, HR-91, HR-94, HR-100 | MET | Evidence in `rows-HR.md`. |
| HR-93, HR-95, HR-99 | PARTIAL | `Content-Length: 0` is not sent on every authorization request, and a listed response header the proxy owns is not copied; limitations.md "External authorization". |
| HR-98 | PARTIAL | Pinned by `TestExternalAuthAdmit_SkipsConnectionNominatedHeaders`, added with these rows; an HTTP/1.1 answer that also asks to close the connection loses its `Connection` names before the check (#1150). |
| HR-96, HR-97 | GAP | The proxy keeps the v1.7.0 copy-all behaviour for an empty `allowedResponseHeaders`, and the controller does not refuse a list naming a control header. Tracked in #1149. |
| HR-86, HR-88, HR-90, HR-92 | NA | The GRPC protocol and `forwardBody` are refused and fail closed; HR-88 binds the authorization service. |

The same check over the rest of the v1.6.3 → v1.7.1 diff found two more lowercase obligations, both enforced at admission and MET: BTLS-29 (exactly one of `caCertificateRefs` and `wellKnownCACertificates`) and GW-121 (a `routability` under `k8s.io` is reserved). The other lowercase text it adds is CEL messages, a session-persistence header that binds the client, cookie-name guidance for users carried over from the removed `SessionName` (SH-77), and descriptive restatements of rowed retry, hostname-precedence and listener-filter clauses.

## Baseline refreshes since v1.5.1

The v1.6.0 baseline bump was audited against the verified upstream tag diff; v1.6.1 followed as a conformance/test-infrastructure-only patch (upstream v1.6.1 release notes: TCPRoute/UDPRoute conformance timeout and flake fixes, no API or CRD changes), and v1.6.2 followed with a single godoc support-level change (below). Every delta below cites the upstream PR; pre-existing verdicts stand unless a row carries an explicit v1.6.0 note.

| Delta | Upstream PR | Classification | Where it landed |
| --- | --- | --- | --- |
| `ReferenceGrant.spec` is REQUIRED in both served versions (breaking at admission) | kubernetes-sigs/gateway-api#4845 | CRD-enforced; no controller obligation. The validator (`internal/referencegrant/validator.go`) is fail-closed on an empty/missing spec anyway (nil `From`/`To` → no match → deny), so a legacy spec-less object persisted from before the upgrade cannot grant access. | Inventory RG-06; `rows-RG.md` RG-06. |
| Gateway listeners description: traffic matching no listener hostname MUST be rejected — HTTP 404, gRPC Unimplemented | kubernetes-sigs/gateway-api#4408 | New controller-actionable clause, MET on both halves: HTTP no-match returns 404, and an unmatched gRPC request gets a trailers-only response (HTTP 200 + grpc-status: 12) so the client observes Unimplemented. Verified on both response writers — standalone Go HTTP/2 (real grpc-go client) and the production cloudflared writer via the trailer bridge; a bare 404 is seen as Internal ("stream closed without trailers") over the tunnel, so the trailer is load-bearing. | Inventory GW-106; `rows-GW.md` GW-106. |
| `infrastructure.annotations` maxProperties 8 → 16 | kubernetes-sigs/gateway-api#4707 | CRD limit relaxation, informational. GW-84 (annotation propagation, per-Gateway plane) is a size-independent map copy — unaffected. | No row change. |
| `frontendValidation.caCertificateRefs` maxItems 8 → 16 | kubernetes-sigs/gateway-api#4088 | N/A — frontendValidation is not implemented (GW-63..GW-71 exempt, edge terminates TLS). | No row change. |
| Shared hostnames between HTTPRoute and GRPCRoute: site docs relaxed MUST-reject to MAY-reject | kubernetes-sigs/gateway-api#4598 | The controller's cross-type rejection (`internal/controller/route_crosstype.go`) was MET under the v1.5.1 MUST and remains compliant under the v1.6.0 MAY (enforcing is one of the permitted options); serving both route types on an intersecting hostname without rejection is now also spec-permitted, so the enforcement is a product choice, not an obligation. Upstream inconsistency: the v1.6.0 API godoc (`grpcroute_types.go` Hostnames) still carries the old MUST wording — candidate upstream docs issue. | Inventory GR-14/GR-15 notes; `rows-GR.md` GR-14/GR-15 notes; `shouldmay-GRSH.md` MAY row. |
| TCPRoute/UDPRoute went GA into the Standard channel | kubernetes-sigs/gateway-api#4920, #4923 | Channel inventory only — the tunnel data plane is HTTP(S)-only, so both remain unsupported/exempt; they now ship in the standard CRD bundle rather than experimental-only. | Inventory OTHER channel note; `rows-OTHER.md` header note. |
| `SessionPersistence.IdleTimeout` removed from the Go API | kubernetes-sigs/gateway-api#4771 | Experimental feature; SessionPersistence is unimplemented here and no audit row referenced IdleTimeout (SH-77 covers SessionName only). | No row change. |
| HTTPRoute Standard schema: NO changes | kubernetes-sigs/gateway-api#4639 (CORS repeated-filter CEL was already in v1.5.1), #4907 (retry validation is experimental-only; the Standard HTTPRoute CRD has no `retry` field in v1.6.0) | HR verdicts stand, including the HR-26..HR-39 retry block (then N/A, re-audited since, when the proxy gained Experimental-channel retry support). | `rows-HR.md` header note. |
| GRPCRoute / GatewayClass: doc-only changes | (tag diff) | No normative delta; verdicts stand. | No row change. |
| `HTTPRequestRedirectFilter.statusCode` support retiered: 301 and 302 Core, the other enum values Extended | (v1.6.2 tag diff) | Support-level reclassification only. The added godoc carries no RFC-2119 keyword and the `Enum=301;302;303;307;308` validation is unchanged, so no clause enters or leaves the inventory. No row cites redirect `statusCode` — every `statusCode` row in `01-clause-inventory.md`, `rows-HR.md` and `shouldmay-HR.md` is `HTTPRouteRetryStatusCode` in the retry block, so those files were checked against v1.6.2 and left at the version they were audited at; the retry rows have since been re-audited against v1.6.2. | No row change. |
| Gateway and GatewayClass object names: SHOULD be RFC 1035, MUST start and end with an alphanumeric character | (v1.6.0 tag diff) | Missed by the v1.6.0 refresh and rowed in the v1.6.2 sync. N/A: the apiserver validates custom resource names as DNS-1123 subdomains, so a name that breaks the MUST never reaches the controller. | GW-114, GW-115, GC-24, GC-25. |
| Well-known labels for generated resources (GEP-1762) | kubernetes-sigs/gateway-api#4705 | Lowercase must/should, rowed in the v1.6.2 sync as GW-108 (MET) and GW-109 (MET) — `apis/v1/well_known_labels.go` adds `gateway.networking.k8s.io/gateway-name` / `gateway-class-name` constants with lowercase must/should godoc (non-normative per the RFC-8174 caveat). Implemented: the per-Gateway rendered plane stamps both well-known keys on every rendered resource's metadata and on the Secrets generated for the plane (`internal/render/render.go` `ResourceLabels`) in addition to its own selector label (`cf.k8s.lex.la/gateway`); the Deployment selector itself stays controller-specific. | `02-gep-notes.md` GEP-16; GW-108, GW-109. |

## Adversarial verification: 25 first-pass GAPs → final verdicts

| Clauses | First pass | Final verdict | Basis |
| --- | --- | --- | --- |
| HR-41, HR-42, HR-43, HR-44, GR-34, GR-35 | GAP (duplicate match-name first-wins not honoured) | DOWNGRADE-CRD | `Headers`/`QueryParams` are `+listType=map`+`+listMapKey=name` (`vendor/sigs.k8s.io/gateway-api/apis/v1/httproute_types.go` `HTTPRouteMatch.Headers` / `QueryParams`, `grpcroute_types.go` `GRPCRouteMatch.Headers`); the API server rejects duplicate names at admission. Header names match case-insensitively, so case-variant names (`Foo`/`foo`) bypass the case-sensitive listMapKey and are ANDed rather than first-wins — a negligible header-only edge (doc note). Query-param names are exact-match per spec, so case-variants are legitimately distinct and there is no residual. |
| SH-47, SH-57 | GAP | **CONFIRMED (MUST NOT)** | At the first pass, route_status.go `updateRouteParentStatuses` set `Parents = nil` and a full `Status().Update` (not SSA) wiped other controllers' RouteParentStatus every reconcile; backendtlspolicy_controller.go `updateStatus` preserved foreign entries — route status does not. |
| SH-51, GC-21 | GAP (also GW-81, GW-100, POL-11 same class) | **CONFIRMED (MUST NOT), low** | No observedGeneration regression guard; status writers stamp `ObservedGeneration: generation` unconditionally. Get+RetryOnConflict guards resourceVersion only, not a stale-generation overwrite. Narrow race. |
| HR-04 (and GR-16) | GAP | **CONFIRMED (MUST), minor** | Rule-name uniqueness CEL is experimental-channel only (httproute_types.go `HTTPRouteSpec.Rules`); shipped Standard CRD strips it; no controller-side uniqueness check. |
| GC-05 | GAP | RESOLVED (was: CONFIRMED but **SHOULD**) | The GatewayClass reconciler now reports an unusable parametersRef (missing, unsupported group or kind, namespaced, or naming a GatewayClassConfig that does not exist) as Accepted=False/InvalidParameters, and re-evaluates the class when its config is created or deleted. |
| GC-02 | GAP | RESOLVED (was: CONFIRMED but **SHOULD**) | `gateway-exists-finalizer` is now managed by the GatewayClass reconciler (added while any Gateway uses the class, removed when none do). |
| GW-31, GW-87 | GAP | RESOLVED (was: DOWNGRADE-NA) | spec.addresses is never user-selectable for a tunnel, but a requested address it cannot serve is now reported: a non-Hostname type → Accepted=False/UnsupportedAddress, another hostname → Programmed=False/AddressNotUsable with a prescriptive message. |
| GW-75, GW-86 | GAP | DOWNGRADE-MET | Precondition is "if empty value NOT supported"; the controller supports empty (claims SupportGatewayAddressEmpty, always auto-assigns the tunnel CNAME), so the obligation is vacuously satisfied. GW-86 is MET since the controller uses AddressNotAssigned for an unserved routability. |
| GC-09 | GAP | RESOLVED (was: DOWNGRADE-DEFENSIBLE) | Accepted is set False when the class cannot be served because its parametersRef is unusable (see GC-05). |
| GC-22 | GAP | DOWNGRADE-CONDITIONAL | Publishing `status.supportedFeatures` is optional; the "MUST be sorted" clause governs order only if published. Not published → vacuously satisfied. |
| SH-36 | GAP | REFUTED | The "Dropped Rule" PartiallyInvalid approach is implemented and tested (route_status.go `droppedConfigMessage`, `TestDiagnostics_SomeRulesDropped_PartiallyInvalid`); the spec requires only one of two approaches. |
| SH-43 | GAP | RESOLVED (was: DOWNGRADE-CONDITIONAL) | The controller removes its own entries from a route that no longer leads to a managed Gateway, including after its GatewayClass is deleted. |
| HR-61 | GAP | DOWNGRADE-NA | Redirect `Scheme` enum is http;https; both have well-known ports, so the "scheme without well-known port" precondition is unreachable. |
| GR-44, GR-45 | GAP | DOWNGRADE-NA | A GRPCRoute backend is gRPC-over-HTTP/2 by definition; forcing h2c is correct, and the one protocol-relevant signal (TLS via BackendTLSPolicy) is honoured. |
| OR-03 | GAP | DOWNGRADE-DOCUMENTED | ExternalName Service support is a deliberate, documented deviation (limitations.md "Controller Limitations", "Non-Service backend kinds") with a stated trust-boundary rationale that already cites CVE-2021-25740. |

## Confirmed findings (post-verification)

### Code bugs (file as kind/bug)

1. **Route status reconcile clobbers other controllers' `RouteParentStatus` (SH-47, SH-57; MUST NOT).** Fixed: `route_status.go` partitions the stored parents by controllerName, carries foreign entries over verbatim, and reserves their slots before truncating its own. The listener-status rebuild had the same shape and is fixed in `preserveConditionTransitions` on both the reconcile and config-error paths (GW-96/GW-98 MET).
2. **Status writers lack an observedGeneration regression guard (SH-51, GC-21, GW-81, GW-100, POL-11; MUST NOT).** Fixed: every status writer now runs `statusGenerationStale` / `ownedConditionsStale` (`internal/controller/status_generation.go`) or, for per-listener conditions, `ownedListenerConditionsStale`, and skips the write when a stored own condition already carries a newer observedGeneration.
3. **HTTPRoute/GRPCRoute rule-name uniqueness not enforced (HR-04, GR-16; MUST).** The uniqueness CEL is experimental-channel; the shipped Standard CRD omits it and the controller does not validate. Minor. Addressed with a documented limitation (limitations.md "Route rule name uniqueness (`spec.rules[].name`)") and an opt-in ValidatingAdmissionPolicy that enforces it at admission; no controller-side check, so both rows stay PARTIAL.

### Documentation additions (justified deviations, recorded in limitations.md by this change)

- spec.addresses accepts only the tunnel hostname (the tunnel address is not user-selectable; same basis as the exempt static-addresses feature); anything else is reported with UnsupportedAddress or AddressNotUsable — recorded in limitations.md "`spec.addresses` accepts only the tunnel hostname".
- ExternalName Service support now cites CVE-2021-25740 in its existing trust-boundary rationale.
- Case-variant duplicate header match names (`Foo` vs `foo`) bypass the case-sensitive CRD listMapKey and are ANDed rather than first-wins — negligible header-only edge (query-param names are exact-match, so unaffected); recorded under Route Conflict Resolution.
- A route bound only to a Gateway that refuses to serve it reports `Accepted=False` with `Reason=Pending`, where the spec lists `Pending` under `Accepted=Unknown` for a route not yet reconciled (SH-78). The polarity is deliberate for the permanent causes — a refused tunnel claim, a namespace over its data-plane quota, or a dedicated data plane whose resolve failed deterministically — since the condition stands until the Gateway is fixed and `Unknown` would read as "not looked at yet". The retryable causes report `Accepted=Unknown`.

## SHOULD / MAY tiers (verified)

The SHOULD and MAY tiers were re-verified in a second pass after the MUST audit — per-type adversarial review for SHOULD, catalogue for MAY. Per-clause detail in `shouldmay-<TYPE>.md`.

Since the refresh, retries were narrowed to requests the backend cannot have received. HR-77 moved DOWNGRADE-DOCUMENTED → PARTIAL: the retry policy no longer retries a failure after the request was sent, and the residue is net/http's own replay of an idempotent bodyless request (HR-79). HR-81 moved MET → DOWNGRADE-DOCUMENTED: an attempt that reaches backendRequest is not retried, since HR-77 and HR-81 ask opposite things of it. HR-26 and HR-34 keep their verdicts with new evidence.

### SHOULD / SHOULD NOT (53 clauses)

- HONOURED-TESTED (~22) and N/A for the tunnel architecture (~20) account for the bulk. The v1.6.2 sync added the two object-name SHOULDs, GW-114 and GC-24, both N/A.
- HONOURED-TESTED since the audit (was HONOURED-UNTESTED, 7): HR-21, HR-24, HR-63, BTLS-06, SH-31, SH-32, LS-05 — each now pinned by a regression test (explicit-zero timeouts, redirect Location port, BackendTLS HTTP/gRPC equivalence, reason-vocabulary AST guard, ListenerSet status leak guard).
- HONOURED-TESTED since the audit (was N/A, 3): HR-26 (except a request body that cannot be resent), HR-32, HR-34 — the proxy gained Experimental-channel retry support.
- DEVIATED-DOCUMENTED (5): BTLS-04, OR-03, POL-18, and GEP-08 and HR-61 from the next item — permitted deviations with a written rationale in limitations.md. POL-18 joined since the audit: past 16 ancestors each left-out Gateway gets a Warning Event, and the policy keeps applying to its traffic. GW-74, another before, was one and is now HONOURED-TESTED since the controller reports a spec.addresses type it cannot assign as UnsupportedAddress, and GW-82, GW-83, GW-84 and GW-87 moved to HONOURED-TESTED with the spec.addresses reporting and the labels on generated Secrets. SH-43, another at the audit, is HONOURED-TESTED since the controller removes its own status entries from routes that no longer lead to a managed Gateway. GC-05, another at the audit, is HONOURED-TESTED since the GatewayClass reconciler began reporting an unusable parametersRef as Accepted=False/InvalidParameters; GC-10 moved from N/A to HONOURED-TESTED with it.
- DEVIATED-SILENT (originally 3 distinct gaps across 4 clause IDs) — all resolved since the audit: GC-02 and its v1beta1 alias OTHER-45 are HONOURED (the reconciler now manages the gateway-exists-finalizer); GEP-08 (discoverability condition on the policy ancestor status, not the affected Gateway/Service) and HR-61 (no redirect-port fallback to the listener port — unreachable through the Standard CRD scheme enum http/https) are DEVIATED-DOCUMENTED with rationales in limitations.md. POL-11, which `shouldmay-BTLS.md` still listed as DEVIATED-SILENT, is HONOURED-TESTED: the observedGeneration guard covers policy ancestor entries too. Also resolved earlier: GR-44 / GR-45 (gRPC silently dialing cleartext when a Service declared a TLS appProtocol without a BackendTLSPolicy) now fails the backend closed, matching the HTTP path — #438.

### MAY (34 clauses)

Catalogued implemented / intentionally-omitted; zero worthwhile candidates surfaced. Every MAY is IMPLEMENTED, OMITTED-INTENTIONAL (edge-terminated TLS, status-only reconciler, single flattened ingress) or N-A: GW-50, h2c from clients on an HTTP listener, is the Cloudflare edge's choice. The optional surface is a deliberate product choice.

## Provenance

- `01-clause-inventory.md` — verbatim field-godoc clause extraction; the GEP rows are not in it (see Method step 1).
- `02-gep-notes.md` — GEP/concept cross-cutting requirements.
- `rows-<TYPE>.md` — per-clause classification + evidence (GW, HR, GR, SH, GC, RG, BTLS, LS, OTHER), holding the current verified verdict: a clause the adversarial pass fixed in code carries MET, and a clause it refuted or downgraded without a code change carries that verdict (REFUTED, DOWNGRADE-NA, DOWNGRADE-MET, DOWNGRADE-DEFENSIBLE, DOWNGRADE-CONDITIONAL, DOWNGRADE-DOCUMENTED) rather than the superseded first-pass GAP; the DOWNGRADE-CRD group (HR-41, HR-42, HR-43, HR-44, GR-34, GR-35) is graded directly as PARTIAL or MET on its case-variant residual instead of carrying that label. See the verification table above for how each was decided.
- shouldmay-<TYPE>.md — verified SHOULD-tier verdicts and MAY catalogue, per type.
