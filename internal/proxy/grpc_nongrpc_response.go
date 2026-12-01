package proxy

import (
	"fmt"
	"net/http"
	"strconv"

	"google.golang.org/grpc/codes"
)

// grpcCodeForHTTPStatus is the table of
// https://github.com/grpc/grpc/blob/72a06098a22567a5229a0586e35d1bb7ef70b43f/doc/http-grpc-status-mapping.md.
func grpcCodeForHTTPStatus(status int) codes.Code {
	switch status {
	case http.StatusBadRequest:
		return codes.Internal
	case http.StatusUnauthorized:
		return codes.Unauthenticated
	case http.StatusForbidden:
		return codes.PermissionDenied
	case http.StatusNotFound:
		return codes.Unimplemented
	case http.StatusTooManyRequests, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return codes.Unavailable
	default:
		return codes.Unknown
	}
}

// grpcContentType is the Content-Type of a response the proxy answers as gRPC.
const grpcContentType = "application/grpc"

// countedWriterKey carries the request's *countingResponseWriter to
// ModifyResponse, which has no access to the writer.
type countedWriterKey struct{}

// isGRPCResponse reports whether a backend answered as a gRPC server. A
// grpc-status header counts whatever the content type: the mapping document
// requires a provided grpc-status to be used.
func isGRPCResponse(resp *http.Response) bool {
	return isGRPCContentType(resp.Header.Get("Content-Type")) || resp.Header.Get("Grpc-Status") != ""
}

// replaceWithGRPCStatus turns a backend's non-gRPC answer to a gRPC request
// into an empty gRPC response with the status in its trailers. Without a
// grpc-status the client has to guess a code from the HTTP status, and behind
// the tunnel it can see only a stream error, so the proxy, the last hop that
// still knows the status, maps it. The backend's body is not forwarded.
func replaceWithGRPCStatus(resp *http.Response) {
	backendStatus := resp.StatusCode

	// Not drained: a short body that stays open would hold the call.
	_ = resp.Body.Close()

	if counted, ok := resp.Request.Context().Value(countedWriterKey{}).(*countingResponseWriter); ok {
		counted.backendStatus.Store(int32(backendStatus)) //nolint:gosec // HTTP status fits in int32
	}

	resp.StatusCode = http.StatusOK
	resp.Status = "200 OK"
	resp.Header = http.Header{"Content-Type": {grpcContentType}}
	resp.Body = http.NoBody
	resp.ContentLength = 0
	resp.Trailer = http.Header{
		"Grpc-Status":  {strconv.Itoa(int(grpcCodeForHTTPStatus(backendStatus)))},
		"Grpc-Message": {fmt.Sprintf("backend answered HTTP %d instead of gRPC", backendStatus)},
	}
}
