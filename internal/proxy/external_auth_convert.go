package proxy

import (
	"context"

	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

// ExternalAuthFilter converts an HTTP ExternalAuth filter into the proxy's
// form. Its backendRef is a Service, in namespace unless the reference names
// another; a BackendTLSPolicy on that Service makes the call TLS. The caller
// has already checked that the reference resolves and is permitted.
func ExternalAuthFilter(
	ctx context.Context,
	auth *gatewayv1.HTTPExternalAuthFilter,
	namespace, clusterDomain string,
	tlsResolver BackendTLSResolver,
) RouteFilter {
	ref := auth.BackendRef
	if ref.Namespace != nil {
		namespace = string(*ref.Namespace)
	}

	var port int32
	if ref.Port != nil {
		port = *ref.Port
	}

	var tlsCfg *BackendTLSConfig
	if tlsResolver != nil {
		tlsCfg = tlsResolver(ctx, namespace, string(ref.Name), port, true)
	}

	cfg := &ExternalAuthConfig{URL: buildServiceURL(string(ref.Name), namespace, port, clusterDomain), TLS: tlsCfg}
	if tlsCfg != nil {
		cfg.URL = forceHTTPSScheme(cfg.URL)
	}

	if httpCfg := auth.HTTPAuthConfig; httpCfg != nil {
		cfg.Path = httpCfg.Path
		cfg.AllowedRequestHeaders = httpCfg.AllowedRequestHeaders
		cfg.AllowedResponseHeaders = httpCfg.AllowedResponseHeaders
	}

	if auth.ForwardBody != nil && auth.ForwardBody.MaxSize > 0 {
		cfg.ForwardBodyMaxSize = int64(auth.ForwardBody.MaxSize)

		return RouteFilter{Type: FilterExternalAuthForwardBody, ExternalAuth: cfg}
	}

	return RouteFilter{Type: FilterExternalAuth, ExternalAuth: cfg}
}
