# Proxy Architecture

This document describes the internal architecture of the L7 proxy data plane.

## Overview

The proxy sits between cloudflared tunnel transport and backend Kubernetes services. It implements full Gateway API HTTPRoute routing locally, removing the limitations of Cloudflare's tunnel ingress API.

```mermaid
flowchart LR
    subgraph Proxy Binary
        CFD[cloudflared<br/>supervisor]
        OP[OriginProxy]
        HANDLER[Handler]
        ROUTER[Router]
        FILTER[Filters]
        BACKEND[Backend Pool]
    end

    CFD -->|ProxyHTTP| OP
    OP -->|ServeHTTP| HANDLER
    HANDLER --> ROUTER
    ROUTER -->|match| FILTER
    FILTER -->|proxy| BACKEND
```

## Packages

```text
internal/
├── proxy/
│   ├── config.go      # ProxyConfig, RouteRule, RouteMatch types
│   ├── matcher.go     # Path/header/query/method matchers
│   ├── router.go      # Routing table with atomic config swap
│   ├── filter.go      # Request/response filters (headers, redirect, rewrite, mirror)
│   ├── handler.go     # http.Handler: match → filter → proxy → response filter
│   ├── retry.go       # Per-rule backend retries and request-body replay
│   ├── api.go         # Config API (PUT/GET /config, /healthz, /readyz)
│   ├── converter.go   # Gateway API HTTPRoute → proxy config conversion
│   └── pusher.go      # HTTP client for pushing config to proxy replicas
│
├── tunnel/
│   ├── origin.go      # GatewayOriginProxy (connection.OriginProxy)
│   ├── bootstrap.go   # Tunnel startup, token parsing, supervisor config
│   └── retry.go       # StartTunnelWithRetry: bootstrap-dial backoff loop
│
└── cmd/proxy/
    └── main.go        # Binary entry point (tunnel mode / standalone mode)
```

## Request Flow

```mermaid
sequenceDiagram
    participant Edge as Cloudflare Edge
    participant CFD as cloudflared
    participant OP as OriginProxy
    participant H as Handler
    participant R as Router
    participant F as Filters
    participant B as Backend

    Edge->>CFD: QUIC/HTTP2 tunnel
    CFD->>OP: ProxyHTTP(writer, request)
    OP->>H: ServeHTTP(w, r)
    H->>R: Route(request)
    R-->>H: matched rule + backend index
    H->>F: Apply request filters
    alt Redirect filter
        F-->>H: redirect response
        H-->>OP: write redirect
    else Normal flow
        F-->>H: modified request
        H->>B: Select weighted backend
        B-->>H: reverse proxy response
        H->>F: Apply response filters
        F-->>H: modified response
        H-->>OP: write response
    end
    OP-->>CFD: done
    CFD-->>Edge: response
```

## Routing Table

The router uses `atomic.Pointer[routingTable]` for lock-free reads during config updates:

- **Exact hosts**: `map[string][]matchEntry` for O(1) hostname lookup; each rule contributes one entry per match, sorted by precedence
- **Wildcard hosts**: `[]wildcardEntry` for `*.example.com` patterns
- **Default rules**: Fallback rules without hostname
- **Listener owners**: each Gateway's listeners (hostname, port and scheme), ordered most specific hostname first; the Gateways a data plane serves act as one merged set of listeners, so a rule carrying listener attachments is skipped unless one of its Gateways gives the request to an attached listener as specific as the most specific listener any Gateway of the data plane matches. The request's port is the one in `Host`, else 80 or 443 by the scheme in `X-Forwarded-Proto`, and that scheme must equal the listener protocol (listener isolation, `internal/proxy/isolation.go`)

### Precedence (Gateway API spec)

Hostname selects the bucket (exact before wildcard, longest wildcard first). Within a bucket each match is ranked on its own, comparing one criterion at a time (`hostnameRank` and `matchRank` in `internal/proxy/router.go`):

1. The hostname the rule's route declared for this bucket's hostname, which the controller sends in `declaredHostnames` where it differs from the served one: non-wildcard characters, then characters; a route that declared none ranks last
2. GRPCRoute: characters in the service, then in the method (zero for HTTPRoute matches)
3. Path type, HTTPRoute matches only: Exact > Regex > Prefix
4. Longest path value, HTTPRoute matches only
5. Method present
6. Most header matches
7. Most query parameter matches
8. Ties: lower flattened rule index — oldest route, then `{namespace}/{name}`, then rule order

## Config Push

The controller pushes routing config via HTTP:

```text
Controller  ──PUT /config──▶  Proxy Config API
                                    │
                              compile routing table
                                    │
                              atomic.Pointer.Store()
                                    │
                              lock-free reads ◀── request goroutines
```

Config versioning prevents stale updates. Each push includes a monotonically increasing version number; the proxy rejects versions older than current.

## Filters

| Filter | Phase | Behavior |
| --- | --- | --- |
| RequestHeaderModifier | Request | Add/set/remove request headers |
| ResponseHeaderModifier | Response | Add/set/remove response headers |
| RequestRedirect | Request | Return redirect response (short-circuit) |
| URLRewrite | Request | Modify URL path and/or host |
| RequestMirror | Request | Clone request to mirror backend (async) |
| CORS | Response | Short-circuit preflight (204 + CORS headers) and attach CORS headers to simple cross-origin responses |

## Backend Selection

Weighted random selection using cumulative weight sums:

1. Precompute cumulative weights: `[30, 30+70] = [30, 100]`
2. Generate random number in `[0, totalWeight)`
3. Linear scan in cumulative weight array
4. Each backend has its own `*http.Transport` with connection pooling

## Tunnel Integration

`GatewayOriginProxy` implements `connection.OriginProxy`:

- `ProxyHTTP`: Delegates to `proxy.Handler.ServeHTTP`
- `ProxyTCP`: Returns error (TCPRoute is future work)

`StartTunnel` (`internal/tunnel/bootstrap.go`) builds the full cloudflared supervisor config:

- Parse tunnel token (base64 JSON)
- Build edge TLS configs (Cloudflare root CAs + system pool)
- Create protocol selector (auto: QUIC preferred)
- **In-process mode** (default): Set `OverrideProxy` on supervisor config to route all requests directly to `proxy.Handler`, bypassing ingress rules entirely
- Start `supervisor.StartTunnelDaemon`

`cmd/proxy/main.go`'s `runTunnelMode` starts the config API first and then, in `dialTunnel`, waits for the controller's first config push (`proxy.AwaitFirstConfig`) before it starts cloudflared at all. The edge sends traffic to every connector registered for the tunnel, so a proxy that registered with no routing table would answer every request with a 404 and every gRPC call with `Unimplemented`. The transport is chosen from that first config (`proxy.StartupProtocol`: `auto` becomes `http2` when it carries a GRPCRoute). A drain during the wait exits cleanly without dialing; no config within two minutes (`firstConfigTimeout`) exits non-zero, also without dialing. `dialTunnel` then calls `StartTunnelWithRetry` (`internal/tunnel/retry.go`), not `StartTunnel` directly. It wraps `StartTunnel` in a full-jitter exponential-backoff loop scoped to the bootstrap window — before the tunnel has ever registered a connection with the edge — so a transient dial failure (cluster DNS not yet reachable, the edge briefly unreachable) retries instead of exiting the process. A deterministic, config-derived failure (a token that fails to parse, an unsupported protocol setting) is marked non-retryable and still returns immediately. Because the retry loop can call `StartTunnel` more than once per process, everything an attempt spawns is scoped to a per-attempt child context (`attemptCtx`), so a repeated call cannot leak background goroutines. The cloudflared `connection.Observer` is built per attempt too (`newAttemptObserver`) and tied to that same context: when the attempt ends, `Observer.Close` — added by the fork — stops its dispatch goroutine and releases the sinks registered against it, notably the `tunnelstate.ConnTracker` the vendored supervisor registers on every attempt. Reusing one tracker across attempts is not an alternative: the supervisor reads its connection history to choose a fallback protocol, so one attempt's outcome would steer the next one's. Double-registering cloudflared's Prometheus collectors is prevented separately, by the retry-safe registerer in `retry.go`. See the doc comments on `attemptCtx`, `startWaitConnected`, and `newAttemptObserver` in `bootstrap.go` for the full reasoning.

The binary reads its connector token from `TUNNEL_TOKEN` or from the file `TUNNEL_TOKEN_FILE` names, and always understands both; the chart and the per-Gateway renderer choose between them (`proxy.tunnelTokenFromFile` / `--proxy-token-from-file`, default the env var, because an image from before `TUNNEL_TOKEN_FILE` existed would see neither variable and fall through to standalone mode). When both are unset the binary runs in **standalone mode** instead: `runStandaloneMode` (`cmd/proxy/main.go`) starts a plain HTTP server on `PROXY_ADDR` (default `127.0.0.1:8080`) that serves `proxy.Handler` directly, plus the config API on `PROXY_CONFIG_ADDR` (default `127.0.0.1:8081`). Both default to loopback because the config API runs unauthenticated in this mode. `StartTunnel` is never called, so no cloudflared tunnel is started — this mode is for local development and testing.

## Tunnel-Mode Response Writer Semantics

When the proxy runs in in-process mode (production default), the `http.ResponseWriter` `proxy.Handler.ServeHTTP` receives is `cloudflared.connection.http2RespWriter`, NOT a stdlib HTTP/1.1 writer. The two have materially different contracts; missing the gap shipped a production-only WebSocket regression that two rounds of pre-merge code review failed to catch.

| Behaviour | `httptest.NewServer` (HTTP/1.1) | `cloudflared.connection.http2RespWriter` |
| --- | --- | --- |
| `Hijack` before `WriteHeader` | Succeeds — returns the raw TCP conn | **Fails** with `status not yet written before attempting to hijack connection`. The QUIC writer, `httpResponseAdapter` (`connection/quic_connection.go`), has no such precondition and hands out the stream either way |
| `WriteHeader(101)` on the wire | `HTTP/1.1 101 Switching Protocols` literal | Translated to status 200 (HTTP/2 has no 1xx); the Cloudflare edge unpacks the 200 back to 101 for HTTP/1.1 clients on the wire (verified empirically by the WebSocket round-trip — the edge translation itself lives in closed-source Cloudflare code) |
| Headers wire format | RFC 7230 ASCII | Serialised into a single `cf-cloudflared-response-headers` blob the edge unpacks (`vendor/github.com/cloudflare/cloudflared/connection/header.go` `ResponseUserHeaders`) |
| The conn `Hijack` returns | The raw TCP conn — deadlines and `Close` both act on the socket | A `localProxyConnection` (`connection/connection.go`) whose `SetDeadline`, `SetReadDeadline` and `SetWriteDeadline` are no-ops returning nil, wrapping a writer whose `Close` returns nil as well (over QUIC, `Close` cancels the stream's receive side and leaves the send side writable). There is no socket on that side: the bytes ride the HTTP/2 or QUIC stream back to the edge |

Practical consequences:

- `httputil.ReverseProxy.handleUpgradeResponse` calls `Hijack` BEFORE `WriteHeader`. Over HTTP/2 that fails; `ReverseProxy`'s default error handler then writes 502 and the client sees a 502 (or a Cloudflare edge-rewritten 403). This is the bug that motivated the custom `proxyWebSocketUpgrade` path in `handler_websocket.go`.
- Writing a status, hijacking, and bidirectionally piping bytes is the correct shape for WebSocket and any future upgrade flow over the tunnel; do NOT route them through `httputil.ReverseProxy`.
- A request to a backend without WebSocket enabled goes through `httputil.ReverseProxy` even when it asks for an upgrade, and that path does not forward the upgrade: its `Rewrite` drops `Upgrade` and `Connection: Upgrade`, so the backend receives a plain HTTP request. Forwarding them would let a backend answer 101 and leave the outcome to the transport: HTTP/2 refuses the hijack and the client gets a 502, while QUIC allows it and the raw 101 is written to the stream before any response metadata reaches the edge. If a backend answers 101 to the plain request anyway, the client gets a 502 on both transports, because `ReverseProxy` rejects a protocol switch the outbound request did not ask for before it hijacks anything.

### Panic containment

`GatewayOriginProxy.ProxyHTTP` recovers handler panics on both branches, because nothing else does: cloudflared dispatches each QUIC stream on a bare goroutine, and `protocol: auto` dials QUIC first, so an escaping panic took the whole data plane down rather than one request. `x/net/http2` recovers only the handler goroutine, never the ones it spawns, which is why the two WebSocket copy goroutines carry their own guard.

What the recover does next depends on what already reached the client, and the answer differs from a stdlib server's:

- Nothing written yet: the staged headers are cleared and a 500 goes out. Clearing matters because a `Content-Length` staged before the panic would promise a body that never arrives.
- Status already written, or the handler took the connection: nothing can be answered, so the error returns and cloudflared resets the stream. Writing a second status here is worse than useless — the HTTP/2 writer serialises its header map once, so the client keeps the first.

The upgrade branch is the exception for an ordinary panic. It hands cloudflared the raw writer, so it cannot tell what was sent without wrapping it, and it returns the error instead of answering. Cloudflared then applies the same rule from its own side: 502 while the status is unsent, reset once it is out. `http.ErrAbortHandler` is handled the same way on both branches, as below.

`http.ErrAbortHandler` is exempt from logging and `PanicRecorder`. `httputil.ReverseProxy` raises it on any failed response copy when `http.ServerContextKey` is present (HTTP/2), which a client closing mid-download does routinely, and the standard library suppresses its stack for that reason. When `http.ServerContextKey` is present, `ProxyHTTP` re-panics `http.ErrAbortHandler` so `x/net/http2` resets the stream silently without `cloudflared` logging an error; when `http.ServerContextKey` is absent (QUIC streams or direct callers), `ProxyHTTP` contains it and returns `errHandlerAborted` instead of crashing the goroutine or misreporting it as `errHandlerPanic`.

### Required test fixture for tunnel-mode paths

Any proxy code that reads, writes, or hijacks the response MUST be covered by a test that runs through `fakeCloudflaredRespWriter` (`internal/proxy/handler_tunnelfake_test.go`), in addition to any existing `httptest.NewServer`-based coverage. The fake enforces the HTTP/2 contract above and reproduces production failures deterministically:

- `Hijack` rejects unless `statusWritten == true`.
- `WriteHeader(101)` is recorded as 200.
- `WriteHeader` after `Hijack` is a silent no-op (mirroring cloudflared's warn-and-return).
- Second `Hijack` returns `http.ErrHijacked`.
- `newFakeCloudflaredQUICRespWriter` returns the same fake with the QUIC `Hijack`, which skips the status precondition. Use it for any path where hijacking without a status would be a defect, since the HTTP/2 fake turns that defect into a 502 instead of exposing it.
- The conn handed out post-101 ignores deadlines and `Close`, so anything the proxy tries to enforce through the client side is dropped. This is why the WebSocket idle bound in `handler_websocket.go` is actuated on the backend conn: it is the only end of the session that is always a real socket.

Use the fake from the start of design — not as a last-mile add-on during local CI gates. If a test passes against `httptest.NewServer` and you have no fake-fixture coverage of the same code path, treat the green test as inconclusive for production behaviour.

### Re-vendoring discipline

When bumping the `lexfrei/cloudflared` fork (see CLAUDE.md `Cloudflared Fork`), re-verify each contract row in the table above against the new vendored sources. The fake's behaviour is pinned to the snapshot of cloudflared at fake-authoring time; an upstream rename or semantic change is silent until detected by hand. Tests that string-match the cloudflared error message ALSO won't catch drift because they assert against the fake's own copy of the string.

Fix-up points to re-verify on every cloudflared rebase — at least one per contract row in the table above, in the same order:

- **Hijack precondition** — `fakeCloudflaredRespWriter.Hijack`, its `unconditionalHijack` QUIC mode (re-check `httpResponseAdapter.Hijack` in `connection/quic_connection.go`), and the `errFakeStatusNotWritten` constant in `internal/proxy/handler_tunnelfake_test.go`. The fake's error message is pinned to the snapshot of cloudflared at fake-authoring time; if upstream renames the message, update both the constant and any assertion that string-matches against it.
- **101 → 200 translation** — `fakeCloudflaredRespWriter.WriteHeader` mirrors `cloudflared.connection.http2RespWriter.WriteRespHeaders`. Both must keep collapsing `http.StatusSwitchingProtocols` to `http.StatusOK`; if cloudflared changes the translation rule (e.g. adds a different sentinel for Extended CONNECT WebSocket), update the fake to match.
- **WriteHeader after Hijack** — the silent-no-op branch in the fake's `WriteHeader` (cloudflared logs a warning and returns; the fake drops the warning). Re-verify the upstream still no-ops; if it starts panicking or writing a second status, mirror the new behaviour.
- **Second `Hijack` returns `ErrHijacked`** — the fake's `hijacked` flag short-circuits with the stdlib `http.ErrHijacked` sentinel. Re-verify cloudflared still returns the same sentinel (and not a custom error) for the second-call case.
- **Hijacked conn ignores deadlines and `Close`** — `tunnelHijackedConn` in the fake mirrors `localProxyConnection`. If upstream ever makes those methods act on the stream, the fake stops modelling production, and the reasoning behind actuating the idle bound on the backend conn should be revisited rather than left as a comment nobody rechecked.

Treat the table as the authoritative contract and the list above as a mechanical checklist; if upstream adds a new contract row, the table, the fake, and this checklist all need a matching update.
