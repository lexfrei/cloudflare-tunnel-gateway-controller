package proxy

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/textproto"
	"net/url"
	"strconv"
	"strings"
	"sync"

	"github.com/cockroachdb/errors"
)

// backendProtocolExternalAuth keys the authorization client's own transport
// in the pool, apart from any backend on the same address. A pushed config
// cannot name it: Config.Validate accepts only the known protocols.
const backendProtocolExternalAuth BackendProtocol = "external-auth"

// externalAuthHeaderLimit is the authorization transport's
// MaxResponseHeaderBytes and so the most a headerRecorder ever keeps.
const externalAuthHeaderLimit = 32 << 10

const http2Proto = "h2"

var errExternalAuthHeaderBlock = errors.New("authorization answer's header block was not recovered")

// newExternalAuthTransport is the backend transport for the same TLS policy
// with every connection wrapped in a headerRecorder. The TLS dial reuses the
// transport's own TLSClientConfig, so the service at host is verified
// exactly as a backend under that policy is.
func newExternalAuthTransport(host string, backendTLS *BackendTLSConfig) http.RoundTripper {
	transport, ok := newTransport(BackendProtocolHTTP, backendTLS, 0).(*http.Transport)
	if !ok {
		return transport
	}

	dial := transport.DialContext
	transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := dial(ctx, network, addr)
		if err != nil {
			return nil, err
		}

		return &headerRecorder{Conn: conn}, nil
	}
	service := &url.URL{Host: host}

	port := service.Port()
	if port == "" {
		port = "443"
	}

	serviceAddr := net.JoinHostPort(service.Hostname(), port)
	transport.DialTLSContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		return dialRecordedTLS(ctx, transport, dial, network, addr, addr == serviceAddr)
	}
	transport.MaxResponseHeaderBytes = externalAuthHeaderLimit

	return transport
}

// dialRecordedTLS does what the transport does for an https URL without a
// custom dialer, with the recorder above TLS so it sees plaintext. A custom
// TLS dialer makes the transport skip its TLSHandshakeTimeout, so it is
// applied here. The transport also dials an https proxy through it; like
// the transport's own dial, that hop offers only HTTP/1.1, which CONNECT
// needs.
func dialRecordedTLS(
	ctx context.Context,
	transport *http.Transport,
	dial func(context.Context, string, string) (net.Conn, error),
	network, addr string,
	toService bool,
) (net.Conn, error) {
	raw, err := dial(ctx, network, addr)
	if err != nil {
		return nil, err
	}

	cfg := transport.TLSClientConfig.Clone()
	if cfg == nil {
		cfg = &tls.Config{MinVersion: tls.VersionTLS12}
	}

	if cfg.ServerName == "" {
		cfg.ServerName, _, _ = net.SplitHostPort(addr)
	}

	if !toService {
		cfg.NextProtos = nil
	}

	if transport.TLSHandshakeTimeout > 0 {
		var cancel context.CancelFunc

		ctx, cancel = context.WithTimeout(ctx, transport.TLSHandshakeTimeout)
		defer cancel()
	}

	conn := tls.Client(raw, cfg)

	err = conn.HandshakeContext(ctx)
	if err != nil {
		_ = raw.Close()

		return nil, errors.Wrap(err, "authorization service TLS handshake")
	}

	// HTTP/2 has no Connection header to recover, and recording would copy
	// its frames.
	if conn.ConnectionState().NegotiatedProtocol == http2Proto {
		return conn, nil
	}

	return &tlsHeaderRecorder{headerRecorder: &headerRecorder{Conn: conn}, tls: conn}, nil
}

// tlsHeaderRecorder exposes the TLS state, from which the transport learns
// the negotiated protocol.
type tlsHeaderRecorder struct {
	*headerRecorder

	tls *tls.Conn
}

func (r *tlsHeaderRecorder) ConnectionState() tls.ConnectionState {
	return r.tls.ConnectionState()
}

type recorderState uint8

const (
	recorderReading recorderState = iota
	recorderDone
	recorderOverflow
)

// headerRecorder keeps the header block of the last final response read
// through an HTTP/1 connection. Go's client deletes a response's whole
// Connection header when it carries "close" (net/http shouldClose), and the
// names it nominates with it; the block is where they are read back from.
// A connection serves one request at a time and every response follows its
// request, so each Write starts a new block.
type headerRecorder struct {
	net.Conn

	mu    sync.Mutex
	block []byte
	line  int
	state recorderState
}

func (r *headerRecorder) Write(payload []byte) (int, error) {
	r.mu.Lock()
	r.block, r.line, r.state = r.block[:0], 0, recorderReading
	r.mu.Unlock()

	return r.Conn.Write(payload) //nolint:wrapcheck // a net.Conn passes its error through unchanged
}

func (r *headerRecorder) Read(payload []byte) (int, error) {
	n, err := r.Conn.Read(payload)
	if n > 0 {
		r.observe(payload[:n])
	}

	return n, err //nolint:wrapcheck // a net.Conn passes its error through unchanged
}

// observe appends chunk up to the blank line that ends a final response's
// header block; once that line is seen, the body passes through uncopied.
func (r *headerRecorder) observe(chunk []byte) {
	r.mu.Lock()
	defer r.mu.Unlock()

	for r.state == recorderReading && len(chunk) > 0 {
		end := bytes.IndexByte(chunk, '\n')
		if end < 0 {
			r.keep(chunk)

			return
		}

		r.keep(chunk[:end+1])
		chunk = chunk[end+1:]

		if r.state != recorderReading {
			return
		}

		if line := bytes.TrimSuffix(r.block[r.line:len(r.block)-1], []byte("\r")); len(line) > 0 {
			r.line = len(r.block)

			continue
		}

		// Go's client reads past 1xx answers but 101, as here.
		if code := statusCode(r.block); code >= 100 && code < 200 && code != http.StatusSwitchingProtocols {
			r.block, r.line = r.block[:0], 0

			continue
		}

		r.state = recorderDone
	}
}

func (r *headerRecorder) keep(part []byte) {
	if len(r.block)+len(part) > externalAuthHeaderLimit {
		r.state = recorderOverflow

		return
	}

	r.block = append(r.block, part...)
}

// connection returns the Connection values of the recorded block, which must
// be an HTTP/1 response with the given status.
func (r *headerRecorder) connection(status int) ([]string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.state != recorderDone || statusCode(r.block) != status || !bytes.HasPrefix(r.block, []byte("HTTP/1.")) {
		return nil, errExternalAuthHeaderBlock
	}

	reader := textproto.NewReader(bufio.NewReader(bytes.NewReader(r.block)))

	_, err := reader.ReadLine()
	if err != nil {
		return nil, errors.Wrap(err, "read recorded status line")
	}

	header, err := reader.ReadMIMEHeader()
	if err != nil {
		return nil, errors.Wrap(err, "read recorded header block")
	}

	return header.Values(headerConnection), nil
}

// statusCode reads the status code of the status line block starts with, or
// returns 0.
func statusCode(block []byte) int {
	line, _, _ := bytes.Cut(block, []byte("\n"))
	_, rest, _ := strings.Cut(string(line), " ")
	code, _, _ := strings.Cut(rest, " ")

	parsed, err := strconv.Atoi(strings.TrimSuffix(code, "\r"))
	if err != nil || len(code) < 3 {
		return 0
	}

	return parsed
}

// withConnTrace returns ctx with a trace that keeps the connection a request
// was last sent on, and the function that reads it once the request is done.
func withConnTrace(ctx context.Context) (context.Context, func() net.Conn) {
	var conn net.Conn

	traced := httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) { conn = info.Conn },
	})

	return traced, func() net.Conn { return conn }
}

// restoreConnection puts back the Connection header Go's HTTP/1.1 client
// removed from resp because it carried "close". When the header cannot be
// recovered the answer is unusable: what it nominated is unknown.
func restoreConnection(resp *http.Response, conn net.Conn) error {
	if !resp.Close || resp.ProtoMajor != 1 || !resp.ProtoAtLeast(1, 1) || resp.Header[headerConnection] != nil {
		return nil
	}

	var recorder *headerRecorder

	switch typed := conn.(type) {
	case *headerRecorder:
		recorder = typed
	case *tlsHeaderRecorder:
		recorder = typed.headerRecorder
	default:
		return errExternalAuthHeaderBlock
	}

	values, err := recorder.connection(resp.StatusCode)
	if err != nil {
		return err
	}

	if len(values) > 0 {
		resp.Header[headerConnection] = values
	}

	return nil
}
