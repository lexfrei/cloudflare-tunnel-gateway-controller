package proxy_test

import (
	"bytes"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/hpack"

	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/proxy"
)

// nominatingCloseAnswer answers with status, a Connection header that
// nominates X-Private beside "close", and the listed X-User.
func nominatingCloseAnswer(status int) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Connection", "x-private, close")
		w.Header().Set("X-Private", "from-auth")
		w.Header().Set("X-User", "alice")
		w.WriteHeader(status)
	}
}

func TestExternalAuth_DenialBesideCloseDropsNominatedHeaders(t *testing.T) {
	t.Parallel()

	auth := newRecordingServer(t, nominatingCloseAnswer(http.StatusUnauthorized))
	backend := newRecordingServer(t, respondStatus(http.StatusOK))
	handler := newHandlerWith(t, authConfig([]proxy.RouteFilter{externalAuth(auth.server.URL)},
		backendRule(nil, backend.server.URL)))

	recorder := do(handler, guardedRequest(http.MethodGet, "/", nil))
	assert.Equal(t, http.StatusUnauthorized, recorder.Code)
	assert.Empty(t, recorder.Header().Values("X-Private"))
	assert.Equal(t, "alice", recorder.Header().Get("X-User"))

	for _, mode := range tunnelWriterModes {
		fake := mode.new()
		handler.ServeHTTP(fake, guardedRequest(http.MethodGet, "/", nil))

		assert.Equal(t, http.StatusUnauthorized, fake.Status(), mode.name)
		assert.Empty(t, fake.Header().Values("X-Private"), mode.name)
		assert.Equal(t, "alice", fake.Header().Get("X-User"), mode.name)
	}

	assert.Zero(t, backend.count())
}

// tlsAuthServer is an authorization service over TLS that speaks only
// HTTP/1.1, the only protocol whose Connection header Go drops on "close".
type tlsAuthServer struct {
	server *httptest.Server
	caPEM  string

	mu      sync.Mutex
	clients []string
}

func newTLSAuthServer(t *testing.T, respond http.HandlerFunc, configure func(*httptest.Server)) *tlsAuthServer {
	t.Helper()

	auth := &tlsAuthServer{}
	auth.server = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS != nil && len(r.TLS.PeerCertificates) > 0 {
			auth.mu.Lock()
			auth.clients = append(auth.clients, r.TLS.PeerCertificates[0].Subject.CommonName)
			auth.mu.Unlock()
		}

		respond(w, r)
	}))

	auth.server.TLS = &tls.Config{MinVersion: tls.VersionTLS12}

	if configure != nil {
		configure(auth.server)
	}

	auth.server.StartTLS()
	t.Cleanup(auth.server.Close)
	auth.caPEM = caPEMFromTLSServer(t, auth.server)

	return auth
}

func (a *tlsAuthServer) presentedClients() []string {
	a.mu.Lock()
	defer a.mu.Unlock()

	return append([]string(nil), a.clients...)
}

func tlsExternalAuth(url string, tlsCfg *proxy.BackendTLSConfig) proxy.RouteFilter {
	filter := externalAuth(url)
	filter.ExternalAuth.TLS = tlsCfg
	filter.ExternalAuth.AllowedResponseHeaders = []string{"X-Private", "X-User"}

	return filter
}

func TestExternalAuth_TLSAnswerBesideCloseDropsNominatedHeaders(t *testing.T) {
	t.Parallel()

	auth := newTLSAuthServer(t, nominatingCloseAnswer(http.StatusOK), nil)
	backend := newRecordingServer(t, respondStatus(http.StatusOK))

	filter := tlsExternalAuth(auth.server.URL, &proxy.BackendTLSConfig{CABundlePEM: auth.caPEM, ServerName: "example.com"})
	handler := newHandlerWith(t, authConfig([]proxy.RouteFilter{filter}, backendRule(nil, backend.server.URL)))

	require.Equal(t, http.StatusOK, do(handler, guardedRequest(http.MethodGet, "/", nil)).Code)
	assert.Empty(t, backend.request(0).Header.Values("X-Private"))
	assert.Equal(t, "alice", backend.request(0).Header.Get("X-User"))
}

// TestExternalAuth_TLSVerificationOfTheService pins that the authorization
// call verifies the service the way a backend call under the same
// BackendTLSPolicy does: its CA, its hostname or SAN list, and the client
// certificate the proxy presents.
func TestExternalAuth_TLSVerificationOfTheService(t *testing.T) {
	t.Parallel()

	otherCA := newURITLSServer(t, []string{"example.com"}, nil).CAPEM
	clientCert, clientKey := generateClientKeypairPEM(t, "proxy-client")

	tests := []struct {
		name      string
		tls       func(caPEM string) *proxy.BackendTLSConfig
		configure func(*httptest.Server)
		status    int
		clients   []string
	}{
		{
			name: "trusted",
			tls: func(caPEM string) *proxy.BackendTLSConfig {
				return &proxy.BackendTLSConfig{CABundlePEM: caPEM, ServerName: "example.com"}
			},
			status: http.StatusOK,
		},
		{
			name: "another CA",
			tls: func(string) *proxy.BackendTLSConfig {
				return &proxy.BackendTLSConfig{CABundlePEM: otherCA, ServerName: "example.com"}
			},
			status: http.StatusForbidden,
		},
		{
			name: "another hostname",
			tls: func(caPEM string) *proxy.BackendTLSConfig {
				return &proxy.BackendTLSConfig{CABundlePEM: caPEM, ServerName: "other.example"}
			},
			status: http.StatusForbidden,
		},
		{
			name: "matching SAN",
			tls: func(caPEM string) *proxy.BackendTLSConfig {
				return &proxy.BackendTLSConfig{CABundlePEM: caPEM, ServerName: "auth.example", SubjectAltNames: []string{"example.com"}}
			},
			status: http.StatusOK,
		},
		{
			name: "another SAN",
			tls: func(caPEM string) *proxy.BackendTLSConfig {
				return &proxy.BackendTLSConfig{CABundlePEM: caPEM, ServerName: "example.com", SubjectAltNames: []string{"other.example"}}
			},
			status: http.StatusForbidden,
		},
		{
			name: "client certificate",
			tls: func(caPEM string) *proxy.BackendTLSConfig {
				return &proxy.BackendTLSConfig{
					CABundlePEM: caPEM, ServerName: "example.com",
					ClientCertPEM: clientCert, ClientKeyPEM: clientKey,
				}
			},
			configure: func(server *httptest.Server) { server.TLS.ClientAuth = tls.RequireAnyClientCert },
			status:    http.StatusOK,
			clients:   []string{"proxy-client"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			auth := newTLSAuthServer(t, nominatingCloseAnswer(http.StatusOK), tt.configure)
			backend := newRecordingServer(t, respondStatus(http.StatusOK))
			handler := newHandlerWith(t, authConfig([]proxy.RouteFilter{tlsExternalAuth(auth.server.URL, tt.tls(auth.caPEM))},
				backendRule(nil, backend.server.URL)))

			assert.Equal(t, tt.status, do(handler, guardedRequest(http.MethodGet, "/", nil)).Code)
			assert.Equal(t, tt.clients, auth.presentedClients())
		})
	}
}

// connCounter counts the connections a test server accepted and closed.
type connCounter struct {
	mu     sync.Mutex
	opened int
	closed int
}

func (c *connCounter) track(_ net.Conn, state http.ConnState) {
	c.mu.Lock()
	defer c.mu.Unlock()

	switch state {
	case http.StateNew:
		c.opened++
	case http.StateClosed, http.StateHijacked:
		c.closed++
	case http.StateActive, http.StateIdle:
	}
}

func (c *connCounter) counts() (int, int) {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.opened, c.closed
}

func TestExternalAuth_ServiceConnectionsAreNotSharedWithBackends(t *testing.T) {
	t.Parallel()

	counter := &connCounter{}
	server := httptest.NewUnstartedServer(respondStatus(http.StatusOK))
	server.Config.ConnState = counter.track
	server.Start()
	t.Cleanup(server.Close)

	handler := newHandlerWith(t, authConfig([]proxy.RouteFilter{externalAuth(server.URL)}, backendRule(nil, server.URL)))

	for range 3 {
		require.Equal(t, http.StatusOK, do(handler, guardedRequest(http.MethodGet, "/", nil)).Code)
	}

	opened, _ := counter.counts()
	assert.Equal(t, 2, opened)
}

func TestExternalAuth_ServiceConnectionsClosedWhenFilterRemoved(t *testing.T) {
	t.Parallel()

	counter := &connCounter{}
	auth := httptest.NewUnstartedServer(respondStatus(http.StatusOK))
	auth.Config.ConnState = counter.track
	auth.Start()
	t.Cleanup(auth.Close)

	backend := newRecordingServer(t, respondStatus(http.StatusOK))
	other := newRecordingServer(t, respondStatus(http.StatusOK))

	router := proxy.NewRouter()
	handler := proxy.NewHandler(router)
	router.SetHandler(handler)

	guarded := authConfig([]proxy.RouteFilter{externalAuth(auth.URL)}, backendRule(nil, backend.server.URL))
	require.NoError(t, router.UpdateConfig(guarded))
	require.Equal(t, http.StatusOK, do(handler, guardedRequest(http.MethodGet, "/", nil)).Code)

	stillGuarded := authConfig([]proxy.RouteFilter{externalAuth(auth.URL)}, backendRule(nil, other.server.URL))
	stillGuarded.Version = 2
	require.NoError(t, router.UpdateConfig(stillGuarded))

	time.Sleep(100 * time.Millisecond)

	_, closed := counter.counts()
	require.Zero(t, closed, "a push that keeps the filter must keep its connection")

	unguarded := &proxy.Config{Version: 3, Rules: []proxy.RouteRule{backendRule([]string{guardedHost}, other.server.URL)}}
	require.NoError(t, router.UpdateConfig(unguarded))

	assert.Eventually(t, func() bool {
		_, closed := counter.counts()

		return closed == 1
	}, 2*time.Second, 10*time.Millisecond)
}

// malformedH2AuthService is an authorization service over TLS and HTTP/2
// that answers every request 200 with a Connection header, which Go's own
// HTTP/2 server would strip. It returns its URL and CA.
func malformedH2AuthService(t *testing.T) (string, string) {
	t.Helper()

	donor := httptest.NewUnstartedServer(http.NotFoundHandler())
	donor.StartTLS()
	caPEM := caPEMFromTLSServer(t, donor)
	cert := donor.TLS.Certificates[0]
	donor.Close()

	tcp, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)

	listener := tls.NewListener(tcp, &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{cert}, NextProtos: []string{"h2"}})
	t.Cleanup(func() { _ = listener.Close() })

	go func() {
		for {
			conn, acceptErr := listener.Accept()
			if acceptErr != nil {
				return
			}

			go serveMalformedH2(conn)
		}
	}()

	return "https://" + tcp.Addr().String(), caPEM
}

func serveMalformedH2(conn net.Conn) {
	defer conn.Close()

	preface := make([]byte, len(http2.ClientPreface))

	_, err := io.ReadFull(conn, preface)
	if err != nil {
		return
	}

	framer := http2.NewFramer(conn, conn)
	if framer.WriteSettings() != nil {
		return
	}

	for {
		frame, readErr := framer.ReadFrame()
		if readErr != nil {
			return
		}

		if settings, ok := frame.(*http2.SettingsFrame); ok && !settings.IsAck() {
			_ = framer.WriteSettingsAck()

			continue
		}

		headers, ok := frame.(*http2.HeadersFrame)
		if !ok || !headers.StreamEnded() {
			continue
		}

		var block bytes.Buffer

		encoder := hpack.NewEncoder(&block)
		for _, field := range [][2]string{{":status", "200"}, {"connection", "x-private"}, {"x-private", "from-auth"}, {"x-user", "alice"}} {
			_ = encoder.WriteField(hpack.HeaderField{Name: field[0], Value: field[1]})
		}

		if framer.WriteHeaders(http2.HeadersFrameParam{
			StreamID: headers.StreamID, BlockFragment: block.Bytes(), EndHeaders: true, EndStream: true,
		}) != nil {
			return
		}
	}
}

// TestExternalAuth_HTTP2ConnectionHeaderIsNotRecognised pins what an HTTP/2
// answer carrying a Connection header does. RFC 9113 section 8.2.2 makes
// such a message malformed, so the rule on headers the Connection header
// names has no valid HTTP/2 input; Go's HTTP/2 client deletes the field
// before the proxy reads the answer, and a listed header it names is copied.
func TestExternalAuth_HTTP2ConnectionHeaderIsNotRecognised(t *testing.T) {
	t.Parallel()

	url, caPEM := malformedH2AuthService(t)
	backend := newRecordingServer(t, respondStatus(http.StatusOK))

	filter := tlsExternalAuth(url, &proxy.BackendTLSConfig{CABundlePEM: caPEM, ServerName: "example.com"})
	handler := newHandlerWith(t, authConfig([]proxy.RouteFilter{filter}, backendRule(nil, backend.server.URL)))

	require.Equal(t, http.StatusOK, do(handler, guardedRequest(http.MethodGet, "/", nil)).Code)
	assert.Equal(t, []string{"from-auth"}, backend.request(0).Header.Values("X-Private"))
	assert.Equal(t, "alice", backend.request(0).Header.Get("X-User"))
}
