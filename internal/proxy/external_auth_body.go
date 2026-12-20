package proxy

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strings"

	"github.com/cockroachdb/errors"
	"google.golang.org/grpc/codes"

	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/routebinding"
)

var errBodyTooLarge = errors.New("request body exceeds the limit")

type bodyRead struct {
	data []byte
	err  error
}

// readBodyWithin reads body to its end, at most limit bytes, before ctx
// ends. A longer body returns errBodyTooLarge with the first limit+1 bytes.
// When ctx ends first, body is closed to interrupt the read, and the read has
// returned when this does. That relies on Close interrupting a pending Read,
// which both tunnel transports do: an HTTP/2 stream's body is a pipe that
// Close breaks (golang.org/x/net/http2 requestBody.Close), and a QUIC
// stream's body cancels its read side on Close (cloudflared connection
// nopCloserReadWriter); TestVendoredRequestBodyCloseInterruptsRead pins both.
// net/http's own HTTP/1.1 server body does not: its Close waits for the Read,
// so in standalone mode the server's read timeout bounds the wait instead.
func readBodyWithin(ctx context.Context, body io.ReadCloser, limit int64) ([]byte, error) {
	done := make(chan bodyRead, 1)

	go func() {
		data, err := io.ReadAll(io.LimitReader(body, limit+1))
		done <- bodyRead{data: data, err: err}
	}()

	select {
	case read := <-done:
		return finishBodyRead(read, limit)
	case <-ctx.Done():
		_ = body.Close()
		read := <-done

		return read.data, errors.WithStack(ctx.Err())
	}
}

func finishBodyRead(read bodyRead, limit int64) ([]byte, error) {
	if read.err != nil {
		return read.data, errors.Wrap(read.err, "read request body")
	}

	if int64(len(read.data)) > limit {
		return read.data, errBodyTooLarge
	}

	return read.data, nil
}

var errForwardBodyLimit = errors.New("externalAuth forwardBodyMaxSize does not fit the filter type")

// validateForwardBody refuses a body limit on the plain type, and on the
// forwarding type one that is not between 1 and the proxy's buffer.
func validateForwardBody(filterType RouteFilterType, cfg *ExternalAuthConfig) error {
	if cfg == nil {
		return nil
	}

	forwards := filterType == FilterExternalAuthForwardBody
	if forwards != (cfg.ForwardBodyMaxSize > 0) || cfg.ForwardBodyMaxSize > routebinding.MaxExternalAuthForwardBody {
		return errors.Wrapf(errForwardBodyLimit, "%s with %d", filterType, cfg.ForwardBodyMaxSize)
	}

	return nil
}

// forwardedBody reads the body the filter forwards, and puts it back on req
// for the backend. It returns the response that ends the request instead
// when the body cannot be forwarded.
func (f *externalAuthFilter) forwardedBody(ctx context.Context, req *http.Request) ([]byte, *http.Response) {
	// Upgrade headers exempt nothing: the client sets them, and a WebSocket
	// handshake reaches the filter without a body anyway.
	if f.maxBody == 0 {
		return nil, nil
	}

	// A gRPC body is a stream; authorizing without it would quietly drop the
	// part of the policy that asked for it.
	if isGRPCRequest(req) {
		f.record(req, externalAuthRejected)

		return nil, grpcStatusResponse(codes.PermissionDenied, "external authorization cannot forward a gRPC request body")
	}

	if req.Body == nil || req.Body == http.NoBody {
		return nil, nil
	}

	body, err := readBodyWithin(ctx, req.Body, f.maxBody)

	switch {
	case err == nil:
		req.Body = io.NopCloser(bytes.NewReader(body))
		req.ContentLength = int64(len(body))

		return body, nil
	case req.Context().Err() != nil:
		return nil, externalAuthFailure(req)
	case errors.Is(err, errBodyTooLarge):
		f.record(req, externalAuthRejected)

		return nil, plainResponse(http.StatusRequestEntityTooLarge, "request body too large\n")
	case errors.Is(err, context.DeadlineExceeded):
		f.record(req, externalAuthRejected)

		return nil, plainResponse(http.StatusRequestTimeout, "request body not received in time\n")
	default:
		f.record(req, externalAuthRejected)

		return nil, plainResponse(http.StatusBadRequest, "request body could not be read\n")
	}
}

func plainResponse(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header: http.Header{
			headerContentType:        {"text/plain; charset=utf-8"},
			"X-Content-Type-Options": {"nosniff"},
		},
		Body: io.NopCloser(strings.NewReader(body)),
	}
}
