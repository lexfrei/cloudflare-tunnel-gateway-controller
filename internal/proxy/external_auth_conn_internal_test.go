package proxy

import (
	"context"
	"encoding/pem"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// scriptedConn returns its chunks from successive Reads.
type scriptedConn struct {
	net.Conn

	chunks []string
}

func (c *scriptedConn) Read(payload []byte) (int, error) {
	if len(c.chunks) == 0 {
		return 0, io.EOF
	}

	n := copy(payload, c.chunks[0])
	c.chunks[0] = c.chunks[0][n:]

	if c.chunks[0] == "" {
		c.chunks = c.chunks[1:]
	}

	return n, nil
}

func (*scriptedConn) Write(payload []byte) (int, error) { return len(payload), nil }

func readAll(conn net.Conn) {
	buf := make([]byte, 7)

	for {
		_, err := conn.Read(buf)
		if err != nil {
			return
		}
	}
}

func bytewise(stream string) []string {
	return strings.Split(stream, "")
}

func TestHeaderRecorder_Connection(t *testing.T) {
	t.Parallel()

	const closing = "HTTP/1.1 200 OK\r\nConnection: x-private, close\r\nX-Private: a\r\n\r\n"

	tests := []struct {
		name   string
		chunks []string
		status int
		want   []string
		fails  bool
	}{
		{name: "one read with the body", chunks: []string{closing + "body\r\n\r\nmore"}, status: 200, want: []string{"x-private, close"}},
		{name: "one byte per read", chunks: bytewise(closing + "body"), status: 200, want: []string{"x-private, close"}},
		{
			name: "informational answers first",
			chunks: []string{
				"HTTP/1.1 100 Continue\r\n\r\nHTTP/1.1 103 Early Hints\r\nConnection: x-hint\r\n\r\n",
				"HTTP/1.1 401 Unauthorized\r\nConnection: x-final, close\r\n\r\n",
			},
			status: 401,
			want:   []string{"x-final, close"},
		},
		{name: "bare line feeds", chunks: []string{"HTTP/1.1 200 OK\nConnection: x-a\nConnection: close\n\n"}, status: 200, want: []string{"x-a", "close"}},
		{name: "folded line", chunks: []string{"HTTP/1.1 200 OK\r\nConnection: x-a,\r\n close\r\n\r\n"}, status: 200, want: []string{"x-a, close"}},
		{name: "no Connection", chunks: []string{"HTTP/1.1 200 OK\r\nX-User: a\r\n\r\n"}, status: 200, want: nil},
		{name: "another status", chunks: []string{closing}, status: 403, fails: true},
		{name: "not HTTP/1", chunks: []string{"SSH-2.0 200 x\r\n\r\n"}, status: 200, fails: true},
		{name: "unfinished block", chunks: []string{"HTTP/1.1 200 OK\r\nConnection: close\r\n"}, status: 200, fails: true},
		{name: "malformed header", chunks: []string{"HTTP/1.1 200 OK\r\nno colon\r\n\r\n"}, status: 200, fails: true},
		{name: "past the limit", chunks: []string{"HTTP/1.1 200 OK\r\nX-Pad: " + strings.Repeat("a", externalAuthHeaderLimit) + "\r\n\r\n"}, status: 200, fails: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			recorder := &headerRecorder{Conn: &scriptedConn{chunks: tt.chunks}}
			readAll(recorder)

			got, err := recorder.connection(tt.status)
			if tt.fails {
				require.Error(t, err)

				return
			}

			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestHeaderRecorder_WriteStartsANewBlock(t *testing.T) {
	t.Parallel()

	conn := &scriptedConn{chunks: []string{"HTTP/1.1 200 OK\r\nConnection: x-first\r\n\r\n"}}
	recorder := &headerRecorder{Conn: conn}
	readAll(recorder)

	_, err := recorder.Write([]byte("GET / HTTP/1.1\r\n\r\n"))
	require.NoError(t, err)

	conn.chunks = []string{"HTTP/1.1 200 OK\r\nConnection: x-second, close\r\n\r\n"}
	readAll(recorder)

	got, err := recorder.connection(http.StatusOK)
	require.NoError(t, err)
	assert.Equal(t, []string{"x-second, close"}, got)
}

func TestHeaderRecorder_BodyIsNotKept(t *testing.T) {
	t.Parallel()

	head := "HTTP/1.1 200 OK\r\nConnection: close\r\n\r\n"
	recorder := &headerRecorder{Conn: &scriptedConn{chunks: []string{head + "body", strings.Repeat("b", 4096)}}}
	readAll(recorder)

	assert.Len(t, recorder.block, len(head))
}

func TestRestoreConnection(t *testing.T) {
	t.Parallel()

	recorded := &headerRecorder{Conn: &scriptedConn{chunks: []string{"HTTP/1.1 200 OK\r\nConnection: x-private, close\r\n\r\n"}}}
	readAll(recorded)

	tests := []struct {
		name         string
		major, minor int
		closing      bool
		conn         net.Conn
		want         []string
		fails        bool
	}{
		{name: "recorded", major: 1, minor: 1, closing: true, conn: recorded, want: []string{"x-private, close"}},
		{name: "recorded over TLS", major: 1, minor: 1, closing: true, conn: &tlsHeaderRecorder{headerRecorder: recorded}, want: []string{"x-private, close"}},
		{name: "not recorded", major: 1, minor: 1, closing: true, conn: &scriptedConn{}, fails: true},
		{name: "no connection", major: 1, minor: 1, closing: true, fails: true},
		{name: "kept open", major: 1, minor: 1},
		{name: "HTTP/1.0 keeps the header", major: 1, minor: 0, closing: true},
		{name: "HTTP/2", major: 2, closing: true},
	}

	for _, tt := range tests {
		resp := &http.Response{
			StatusCode: http.StatusOK, ProtoMajor: tt.major, ProtoMinor: tt.minor, Close: tt.closing,
			Header: http.Header{}, Body: http.NoBody,
		}

		err := restoreConnection(resp, tt.conn)
		_ = resp.Body.Close()

		if tt.fails {
			require.ErrorIs(t, err, errExternalAuthHeaderBlock, tt.name)

			continue
		}

		require.NoError(t, err, tt.name)
		assert.Equal(t, tt.want, resp.Header.Values(headerConnection), tt.name)
	}
}

// TestExternalAuth_SilentTLSServiceIsBounded covers a service that accepts the
// connection and never answers the TLS handshake: the call fails within the
// handshake timeout, and the proxy closes the connection.
func TestExternalAuth_SilentTLSServiceIsBounded(t *testing.T) {
	t.Parallel()

	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })

	closed := make(chan struct{})

	go func() {
		conn, acceptErr := listener.Accept()
		if acceptErr != nil {
			return
		}

		_, _ = io.Copy(io.Discard, conn)
		_ = conn.Close()

		close(closed)
	}()

	transport, ok := newExternalAuthTransport(listener.Addr().String(), &BackendTLSConfig{ServerName: "auth.example"}).(*http.Transport)
	require.True(t, ok)

	transport.TLSHandshakeTimeout = 200 * time.Millisecond

	factory := func(string, BackendProtocol, *BackendTLSConfig, time.Duration) http.RoundTripper { return transport }
	filter, err := newExternalAuthFilter(&ExternalAuthConfig{URL: "https://" + listener.Addr().String()}, factory, 5*time.Second)
	require.NoError(t, err)

	start := time.Now()
	resp := filter.ProcessRequest(httptest.NewRequestWithContext(context.Background(), http.MethodGet, "http://app.example.com/", nil))

	require.NotNil(t, resp)

	defer resp.Body.Close()

	assert.Equal(t, http.StatusForbidden, resp.StatusCode)
	assert.Less(t, time.Since(start), 2*time.Second)

	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("the proxy kept the silent connection open")
	}
}

// TestExternalAuthTransport_RecordsOnlyHTTP1 pins that a TLS connection which
// negotiated HTTP/2 is handed to the transport unwrapped: HTTP/2 has no
// Connection header to recover, and recording would copy its frames.
func TestExternalAuthTransport_RecordsOnlyHTTP1(t *testing.T) {
	t.Parallel()

	for _, h2 := range []bool{false, true} {
		server := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
		server.EnableHTTP2 = h2
		server.StartTLS()
		t.Cleanup(server.Close)

		leaf := server.Certificate()
		caPEM := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leaf.Raw}))
		transport := newExternalAuthTransport(server.Listener.Addr().String(), &BackendTLSConfig{CABundlePEM: caPEM, ServerName: "example.com"})

		ctx, sentOn := withConnTrace(t.Context())
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL, http.NoBody)
		require.NoError(t, err)

		resp, err := transport.RoundTrip(req)
		require.NoError(t, err)
		_ = resp.Body.Close()

		_, recorded := sentOn().(*tlsHeaderRecorder)
		assert.Equal(t, !h2, recorded, "h2=%v", h2)
		assert.Equal(t, map[bool]int{false: 1, true: 2}[h2], resp.ProtoMajor)
	}
}

// rawAuthService answers every connection with answer and closes it.
func rawAuthService(t *testing.T, answer string) string {
	t.Helper()

	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })

	go func() {
		for {
			conn, acceptErr := listener.Accept()
			if acceptErr != nil {
				return
			}

			buf := make([]byte, 4096)
			_, _ = conn.Read(buf)
			_, _ = io.WriteString(conn, answer)
			_ = conn.Close()
		}
	}()

	return "http://" + listener.Addr().String()
}

func askOnce(t *testing.T, url string, transport http.RoundTripper) *http.Request {
	t.Helper()

	factory := func(string, BackendProtocol, *BackendTLSConfig, time.Duration) http.RoundTripper { return transport }
	filter, err := newExternalAuthFilter(&ExternalAuthConfig{URL: url, AllowedResponseHeaders: []string{"X-User"}}, factory, 5*time.Second)
	require.NoError(t, err)

	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "http://app.example.com/", nil)
	if resp := filter.ProcessRequest(req); resp != nil {
		_ = resp.Body.Close()

		return nil
	}

	return req
}

// TestExternalAuth_AnswerEndingAtCloseIsAllowed covers an HTTP/1.1 answer
// framed by closing the connection, which Go reports as resp.Close with no
// Connection header to restore.
func TestExternalAuth_AnswerEndingAtCloseIsAllowed(t *testing.T) {
	t.Parallel()

	url := rawAuthService(t, "HTTP/1.1 200 OK\r\nX-User: alice\r\n\r\nok")

	req := askOnce(t, url, newExternalAuthTransport(strings.TrimPrefix(url, "http://"), nil))
	require.NotNil(t, req, "the answer was not allowed")
	assert.Equal(t, "alice", req.Header.Get("X-User"))
}

// connectProxy is a proxy that serves CONNECT only, over TLS when secure.
// Its TLS side offers HTTP/2 as well, so only a client that offers just
// HTTP/1.1, as Go's own transport does towards a proxy, can tunnel through it.
func connectProxy(t *testing.T, secure bool) string {
	t.Helper()

	proxy := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstream, err := (&net.Dialer{}).DialContext(r.Context(), "tcp", r.Host)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)

			return
		}

		w.WriteHeader(http.StatusOK)

		client, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			_ = upstream.Close()

			return
		}

		go func() {
			_, _ = io.Copy(upstream, client)
			_ = upstream.Close()
		}()

		_, _ = io.Copy(client, upstream)
		_ = client.Close()
	}))

	if secure {
		proxy.EnableHTTP2 = true
		proxy.StartTLS()
	} else {
		proxy.Start()
	}

	t.Cleanup(proxy.Close)

	return proxy.URL
}

// TestExternalAuth_ClosingTLSAnswerThroughAProxyDenies pins the documented
// cost of reaching an HTTPS service through an HTTP proxy: the transport
// layers TLS over the recorded tunnel, so the header block of an answer that
// closes the connection cannot be read back and the call fails.
func TestExternalAuth_ClosingTLSAnswerThroughAProxyDenies(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct{ closing, secureProxy bool }{{}, {closing: true}, {secureProxy: true}, {closing: true, secureProxy: true}} {
		closing := tt.closing
		server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if closing {
				w.Header().Set(headerConnection, "close")
			}

			w.Header().Set("X-User", "alice")
		}))
		server.StartTLS()
		t.Cleanup(server.Close)

		caPEM := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}))

		transport, ok := newExternalAuthTransport(server.Listener.Addr().String(),
			&BackendTLSConfig{CABundlePEM: caPEM, ServerName: "example.com"}).(*http.Transport)
		require.True(t, ok)

		proxyURL, err := url.Parse(connectProxy(t, tt.secureProxy))
		require.NoError(t, err)

		transport.Proxy = http.ProxyURL(proxyURL)

		req := askOnce(t, server.URL, transport)
		assert.Equal(t, closing, req == nil, "%+v", tt)
	}
}
