package proxy_test

import (
	"net/http"
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/proxy"
)

// declaredRule is one rule served under hostnames, narrowed from the
// hostnames in declared, answered by backend.
func declaredRule(backend string, hostnames []string, declared map[string]string, matches ...proxy.RouteMatch) proxy.RouteRule {
	return proxy.RouteRule{
		Hostnames:         hostnames,
		DeclaredHostnames: declared,
		Matches:           matches,
		Backends:          []proxy.BackendRef{{URL: "http://" + backend + ".ns.svc:8080", Weight: 1}},
	}
}

func prefixMatch(value string, headers ...string) proxy.RouteMatch {
	match := proxy.RouteMatch{Path: &proxy.PathMatch{Type: proxy.PathMatchPathPrefix, Value: value}}
	for _, name := range headers {
		match.Headers = append(match.Headers, proxy.HeaderMatch{Type: proxy.HeaderMatchExact, Name: name, Value: name[len(name)-1:]})
	}

	return match
}

func hostRequest(host, path string, headers ...string) *http.Request {
	header := http.Header{}
	for _, name := range headers {
		header.Set(name, name[len(name)-1:])
	}

	return &http.Request{Method: http.MethodGet, Host: host, URL: &url.URL{Path: path}, Header: header}
}

// TestRouter_DeclaredHostnamePrecedence replays the cases of the
// *MultipleRoutesAttachmentSameHostnameIntersection conformance tests: two
// routes narrowed to the same served hostname, the older one (lower rule
// index) declaring the broader hostname. The route that declared the more
// specific hostname wins even against a longer path.
func TestRouter_DeclaredHostnamePrecedence(t *testing.T) {
	t.Parallel()

	const host = "abc.example.com"

	exactServed := []string{host}
	wildServed := []string{"*.example.com"}

	tests := []struct {
		name  string
		rules []proxy.RouteRule
		req   *http.Request
		want  string
	}{
		{
			name: "declared exact beats declared wildcard narrowed to the same exact host",
			rules: []proxy.RouteRule{
				declaredRule("v1", exactServed, map[string]string{host: "*.example.com"}),
				declaredRule("v2", exactServed, nil),
			},
			req:  hostRequest(host, "/"),
			want: "v2",
		},
		{
			name: "declared exact beats a declared wildcard with a longer prefix",
			rules: []proxy.RouteRule{
				declaredRule("v1", exactServed, map[string]string{host: "*.example.com"}, prefixMatch("/path/prefix")),
				declaredRule("v2", exactServed, nil, prefixMatch("/path")),
			},
			req:  hostRequest(host, "/path/prefix/longer"),
			want: "v2",
		},
		{
			name: "declared exact with headers wins when its headers match",
			rules: []proxy.RouteRule{
				declaredRule("v1", exactServed, map[string]string{host: "*.example.com"}, prefixMatch("/path/prefix", "Header-B")),
				declaredRule("v2", exactServed, nil, prefixMatch("/path", "Header-A")),
			},
			req:  hostRequest(host, "/path/prefix/longer", "Header-A", "Header-B"),
			want: "v2",
		},
		{
			name: "unmatched traffic falls through to the declared wildcard",
			rules: []proxy.RouteRule{
				declaredRule("v1", exactServed, map[string]string{host: "*.example.com"}, prefixMatch("/path/prefix", "Header-B")),
				declaredRule("v2", exactServed, nil, prefixMatch("/path", "Header-A")),
			},
			req:  hostRequest(host, "/path/prefix/longer", "Header-B"),
			want: "v1",
		},
		{
			name: "longer declared wildcard beats shorter one narrowed to the same wildcard",
			rules: []proxy.RouteRule{
				declaredRule("v1", wildServed, map[string]string{"*.example.com": "*.com"}),
				declaredRule("v2", wildServed, nil),
			},
			req:  hostRequest(host, "/"),
			want: "v2",
		},
		{
			name: "longer declared wildcard beats a shorter one with a longer prefix",
			rules: []proxy.RouteRule{
				declaredRule("v1", wildServed, map[string]string{"*.example.com": "*.com"}, prefixMatch("/path/prefix")),
				declaredRule("v2", wildServed, nil, prefixMatch("/path")),
			},
			req:  hostRequest(host, "/path/prefix/longer"),
			want: "v2",
		},
		{
			name: "a route declaring no hostnames loses to one declaring a wildcard",
			rules: []proxy.RouteRule{
				declaredRule("v1", exactServed, map[string]string{host: ""}, prefixMatch("/path/prefix")),
				declaredRule("v2", exactServed, map[string]string{host: "*.example.com"}, prefixMatch("/path")),
			},
			req:  hostRequest(host, "/path/prefix/longer"),
			want: "v2",
		},
		{
			name: "equal declared hostnames leave the match rank in charge",
			rules: []proxy.RouteRule{
				declaredRule("v1", exactServed, map[string]string{host: "*.example.com"}, prefixMatch("/path")),
				declaredRule("v2", exactServed, map[string]string{host: "*.example.com"}, prefixMatch("/path/prefix")),
			},
			req:  hostRequest(host, "/path/prefix/longer"),
			want: "v2",
		},
		{
			name: "without declared hostnames the served hostname decides, as before",
			rules: []proxy.RouteRule{
				declaredRule("v1", exactServed, nil),
				declaredRule("v2", exactServed, nil),
			},
			req:  hostRequest(host, "/"),
			want: "v1",
		},
		{
			name: "each served hostname of a rule ranks by its own declared hostname",
			rules: []proxy.RouteRule{
				declaredRule("v1", []string{host, "*.example.com"}, map[string]string{host: "*.example.com"}),
				declaredRule("v2", wildServed, map[string]string{"*.example.com": "*.com"}),
			},
			req:  hostRequest("xyz.example.com", "/"),
			want: "v1",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			router := proxy.NewRouter()
			require.NoError(t, router.UpdateConfig(&proxy.Config{Version: 1, Rules: tt.rules}))

			result := router.Route(tt.req)
			require.NotNil(t, result)
			assert.Contains(t, result.Rule.Backends[0].URL, "://"+tt.want+".")
		})
	}
}
