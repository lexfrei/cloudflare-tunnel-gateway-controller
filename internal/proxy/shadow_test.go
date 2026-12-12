package proxy_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/proxy"
)

var (
	shadowT0 = metav1.NewTime(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	shadowT1 = metav1.NewTime(time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC))
)

// prov is a shorthand RuleProvenance constructor for the table tests.
func prov(kind, namespace, name string, ts metav1.Time, ruleIdx int) proxy.RuleProvenance {
	return proxy.RuleProvenance{
		Kind:              kind,
		Namespace:         namespace,
		Name:              name,
		CreationTimestamp: ts,
		RuleIndex:         ruleIdx,
	}
}

func pathPrefixMatch(value string) proxy.RouteMatch {
	return proxy.RouteMatch{Path: &proxy.PathMatch{Type: proxy.PathMatchPathPrefix, Value: value}}
}

func pathExactMatch(value string) proxy.RouteMatch {
	return proxy.RouteMatch{Path: &proxy.PathMatch{Type: proxy.PathMatchExact, Value: value}}
}

// TestDetectShadowedRules_ExactDuplicateAcrossRoutes pins the core contract:
// an identical (hostname, match) pair claimed by a lower-precedence route is
// flagged on the LOSER with the winner's identity and the precedence basis.
func TestDetectShadowedRules_ExactDuplicateAcrossRoutes(t *testing.T) {
	t.Parallel()

	cfg := &proxy.Config{
		Rules: []proxy.RouteRule{
			{Hostnames: []string{"app.example.com"}, Matches: []proxy.RouteMatch{pathPrefixMatch("/")}},
			{Hostnames: []string{"app.example.com"}, Matches: []proxy.RouteMatch{pathPrefixMatch("/")}},
		},
		Provenance: []proxy.RuleProvenance{
			prov("HTTPRoute", "team-a", "app", shadowT0, 0),
			prov("HTTPRoute", "team-b", "intruder", shadowT1, 0),
		},
	}

	diags := proxy.DetectShadowedRules(cfg)
	require.Len(t, diags, 1)

	diag := diags[0]
	assert.Equal(t, proxy.DiagnosticShadowed, diag.Target)
	assert.Equal(t, "team-b", diag.Namespace, "the diagnostic must land on the losing route")
	assert.Equal(t, "intruder", diag.Name)
	assert.Equal(t, 0, diag.RuleIndex)
	assert.False(t, diag.WholeRule)
	assert.Contains(t, diag.Message, "HTTPRoute team-a/app")
	assert.Contains(t, diag.Message, "older creationTimestamp")
	assert.Contains(t, diag.Message, "app.example.com")
}

func TestDetectShadowedRules_EquivalentPathSpellingsCollide(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		winner proxy.RouteMatch
		loser  proxy.RouteMatch
		want   int
	}{
		{name: "escaped unreserved character", winner: pathPrefixMatch("/app"), loser: pathPrefixMatch("/%61pp"), want: 1},
		{name: "escaped reserved character", winner: pathExactMatch("/users/@me"), loser: pathExactMatch("/users/%40me"), want: 1},
		{name: "hex case", winner: pathExactMatch("/caf%C3%A9"), loser: pathExactMatch("/caf%c3%a9"), want: 1},
		{name: "escaped slash is a different path", winner: pathExactMatch("/a/b"), loser: pathExactMatch("/a%2Fb"), want: 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			cfg := &proxy.Config{
				Rules: []proxy.RouteRule{
					{Hostnames: []string{"app.example.com"}, Matches: []proxy.RouteMatch{tt.winner}},
					{Hostnames: []string{"app.example.com"}, Matches: []proxy.RouteMatch{tt.loser}},
				},
				Provenance: []proxy.RuleProvenance{
					prov("HTTPRoute", "team-a", "app", shadowT0, 0),
					prov("HTTPRoute", "team-b", "other", shadowT1, 0),
				},
			}

			diags := proxy.DetectShadowedRules(cfg)
			require.Len(t, diags, tt.want)

			if tt.want > 0 {
				assert.Equal(t, "team-b", diags[0].Namespace)
			}
		})
	}
}

// TestDetectShadowedRules_DuplicateMatchesEmitOneDiagnostic pins that a losing
// rule with duplicate (hostname, match) claims — two identical matches in one
// rule, which the CRD list-map-key dedup does NOT catch for path-only matches —
// produces a SINGLE diagnostic, not one per duplicate claim. Otherwise the
// controller writes redundant Shadowed conditions/Events for one rule.
func TestDetectShadowedRules_DuplicateMatchesEmitOneDiagnostic(t *testing.T) {
	t.Parallel()

	cfg := &proxy.Config{
		Rules: []proxy.RouteRule{
			{Hostnames: []string{"app.example.com"}, Matches: []proxy.RouteMatch{pathPrefixMatch("/")}},
			{Hostnames: []string{"app.example.com"}, Matches: []proxy.RouteMatch{pathPrefixMatch("/"), pathPrefixMatch("/")}},
		},
		Provenance: []proxy.RuleProvenance{
			prov("HTTPRoute", "team-a", "app", shadowT0, 0),
			prov("HTTPRoute", "team-b", "intruder", shadowT1, 0),
		},
	}

	diags := proxy.DetectShadowedRules(cfg)
	require.Len(t, diags, 1, "duplicate claims within one losing rule must collapse to a single diagnostic")
	assert.Equal(t, "team-b", diags[0].Namespace)
	assert.Equal(t, "intruder", diags[0].Name)
}

// TestDetectShadowedRules_TimestampTieUsesNamespaceName pins the second
// precedence criterion: equal creationTimestamps fall back to alphabetical
// {namespace}/{name}.
func TestDetectShadowedRules_TimestampTieUsesNamespaceName(t *testing.T) {
	t.Parallel()

	cfg := &proxy.Config{
		Rules: []proxy.RouteRule{
			{Hostnames: []string{"app.example.com"}, Matches: []proxy.RouteMatch{pathExactMatch("/v1")}},
			{Hostnames: []string{"app.example.com"}, Matches: []proxy.RouteMatch{pathExactMatch("/v1")}},
		},
		Provenance: []proxy.RuleProvenance{
			prov("HTTPRoute", "team-a", "app", shadowT0, 0),
			prov("HTTPRoute", "team-b", "app", shadowT0, 0),
		},
	}

	diags := proxy.DetectShadowedRules(cfg)
	require.Len(t, diags, 1)
	assert.Equal(t, "team-b", diags[0].Namespace)
	assert.Contains(t, diags[0].Message, "alphabetical {namespace}/{name}")
}

// TestDetectShadowedRules_TimestampTieComparesNamespaceFieldWise pins that the
// {namespace}/{name} reconstruction compares namespace and name as SEPARATE
// fields, exactly like sortRoutesByPrecedence (which decides the real flatIdx).
// A concatenated "namespace/name" compare diverges here: '-' (0x2D) sorts below
// '/' (0x2F), so namespace "a" beats "a-b" field-wise (the prefix is shorter)
// yet "a/app" > "a-b/app" as concatenated strings. The winner holds the lower
// flatIdx by the field-wise rule, so the basis must read as the alphabetical
// precedence, not fall through to "earlier position in the generated config".
func TestDetectShadowedRules_TimestampTieComparesNamespaceFieldWise(t *testing.T) {
	t.Parallel()

	cfg := &proxy.Config{
		Rules: []proxy.RouteRule{
			{Hostnames: []string{"app.example.com"}, Matches: []proxy.RouteMatch{pathExactMatch("/v1")}},
			{Hostnames: []string{"app.example.com"}, Matches: []proxy.RouteMatch{pathExactMatch("/v1")}},
		},
		Provenance: []proxy.RuleProvenance{
			prov("HTTPRoute", "a", "app", shadowT0, 0),
			prov("HTTPRoute", "a-b", "app", shadowT0, 0),
		},
	}

	diags := proxy.DetectShadowedRules(cfg)
	require.Len(t, diags, 1)
	assert.Equal(t, "a-b", diags[0].Namespace, "the diagnostic lands on the field-wise loser")
	assert.Contains(t, diags[0].Message, "alphabetical {namespace}/{name}")
}

// TestDetectShadowedRules_FlatIndexTieReportsConfigOrder pins that when the
// winner is decided purely by flattened index — same kind, same timestamp, and
// the winner sorts alphabetically AFTER the loser — the basis is reported as
// the generated-config order, NOT the cross-kind "HTTPRoute precede GRPCRoute"
// reason (both routes are HTTPRoutes; that text would be a lie).
func TestDetectShadowedRules_FlatIndexTieReportsConfigOrder(t *testing.T) {
	t.Parallel()

	cfg := &proxy.Config{
		Rules: []proxy.RouteRule{
			{Hostnames: []string{"app.example.com"}, Matches: []proxy.RouteMatch{pathExactMatch("/v1")}},
			{Hostnames: []string{"app.example.com"}, Matches: []proxy.RouteMatch{pathExactMatch("/v1")}},
		},
		Provenance: []proxy.RuleProvenance{
			// Winner sorts alphabetically AFTER the loser, yet holds the lower
			// flattened index, so beats() awards it the pair on flatIdx alone.
			prov("HTTPRoute", "team-z", "app", shadowT0, 0),
			prov("HTTPRoute", "team-a", "app", shadowT0, 0),
		},
	}

	diags := proxy.DetectShadowedRules(cfg)
	require.Len(t, diags, 1)
	assert.Equal(t, "team-a", diags[0].Namespace, "the loser is the higher-flatIdx route")
	assert.Contains(t, diags[0].Message, "earlier position in the generated configuration order")
	assert.NotContains(t, diags[0].Message, "HTTPRoute rules precede GRPCRoute",
		"both routes are HTTPRoutes — the cross-kind reason must not be reported")
}

// TestDetectShadowedRules_NoFalsePositives pins the deliberately-out-of-scope
// cases: same-route duplicates (within-route first-wins is spec'd separately),
// different hostnames, prefix-vs-exact on the same path value, and
// wildcard-vs-exact hostnames. None of these is the deterministic zero-traffic
// collision the condition exists for.
func TestDetectShadowedRules_NoFalsePositives(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		cfg  *proxy.Config
	}{
		{
			name: "same route duplicate pair",
			cfg: &proxy.Config{
				Rules: []proxy.RouteRule{
					{Hostnames: []string{"a.example.com"}, Matches: []proxy.RouteMatch{pathPrefixMatch("/")}},
					{Hostnames: []string{"a.example.com"}, Matches: []proxy.RouteMatch{pathPrefixMatch("/")}},
				},
				Provenance: []proxy.RuleProvenance{
					prov("HTTPRoute", "ns", "same", shadowT0, 0),
					prov("HTTPRoute", "ns", "same", shadowT0, 1),
				},
			},
		},
		{
			name: "different hostnames",
			cfg: &proxy.Config{
				Rules: []proxy.RouteRule{
					{Hostnames: []string{"a.example.com"}, Matches: []proxy.RouteMatch{pathPrefixMatch("/")}},
					{Hostnames: []string{"b.example.com"}, Matches: []proxy.RouteMatch{pathPrefixMatch("/")}},
				},
				Provenance: []proxy.RuleProvenance{
					prov("HTTPRoute", "ns", "one", shadowT0, 0),
					prov("HTTPRoute", "ns", "two", shadowT1, 0),
				},
			},
		},
		{
			name: "prefix versus exact on the same path",
			cfg: &proxy.Config{
				Rules: []proxy.RouteRule{
					{Hostnames: []string{"a.example.com"}, Matches: []proxy.RouteMatch{pathExactMatch("/v1")}},
					{Hostnames: []string{"a.example.com"}, Matches: []proxy.RouteMatch{pathPrefixMatch("/v1")}},
				},
				Provenance: []proxy.RuleProvenance{
					prov("HTTPRoute", "ns", "one", shadowT0, 0),
					prov("HTTPRoute", "ns", "two", shadowT1, 0),
				},
			},
		},
		{
			name: "wildcard versus exact hostname",
			cfg: &proxy.Config{
				Rules: []proxy.RouteRule{
					{Hostnames: []string{"*.example.com"}, Matches: []proxy.RouteMatch{pathPrefixMatch("/")}},
					{Hostnames: []string{"app.example.com"}, Matches: []proxy.RouteMatch{pathPrefixMatch("/")}},
				},
				Provenance: []proxy.RuleProvenance{
					prov("HTTPRoute", "ns", "wild", shadowT0, 0),
					prov("HTTPRoute", "ns", "exact", shadowT1, 0),
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			assert.Empty(t, proxy.DetectShadowedRules(tt.cfg))
		})
	}
}

// TestDetectShadowedRules_CatchAllPair pins that two rules with NO hostnames
// and NO matches (the catch-all bucket) collide on the empty key — the second
// one deterministically receives zero traffic.
func TestDetectShadowedRules_CatchAllPair(t *testing.T) {
	t.Parallel()

	cfg := &proxy.Config{
		Rules: []proxy.RouteRule{
			{},
			{},
		},
		Provenance: []proxy.RuleProvenance{
			prov("HTTPRoute", "ns", "first", shadowT0, 0),
			prov("HTTPRoute", "ns", "second", shadowT1, 0),
		},
	}

	diags := proxy.DetectShadowedRules(cfg)
	require.Len(t, diags, 1)
	assert.Equal(t, "second", diags[0].Name)
}

// TestDetectShadowedRules_EmptyMatchCollidesWithNoMatches pins that a rule
// with no matches and a rule whose only match is empty claim the same pair:
// both match every request on the hostname.
func TestDetectShadowedRules_EmptyMatchCollidesWithNoMatches(t *testing.T) {
	t.Parallel()

	cfg := &proxy.Config{
		Rules: []proxy.RouteRule{
			{Hostnames: []string{"grpc.example.com"}},
			{Hostnames: []string{"grpc.example.com"}, Matches: []proxy.RouteMatch{{}}},
		},
		Provenance: []proxy.RuleProvenance{
			prov("GRPCRoute", "ns", "first", shadowT0, 0),
			prov("GRPCRoute", "ns", "second", shadowT1, 0),
		},
	}

	diags := proxy.DetectShadowedRules(cfg)
	require.Len(t, diags, 1)
	assert.Equal(t, "second", diags[0].Name)
}

// TestDetectShadowedRules_EmptyMatchCollidesWithPathPrefixRoot pins that a
// match without a path claims the same pair as an explicit PathPrefix "/",
// the spec default it ranks as.
func TestDetectShadowedRules_EmptyMatchCollidesWithPathPrefixRoot(t *testing.T) {
	t.Parallel()

	cfg := &proxy.Config{
		Rules: []proxy.RouteRule{
			{Hostnames: []string{"app.example.com"}, Matches: []proxy.RouteMatch{pathPrefixMatch("/")}},
			{Hostnames: []string{"app.example.com"}, Matches: []proxy.RouteMatch{{}}},
		},
		Provenance: []proxy.RuleProvenance{
			prov("HTTPRoute", "ns", "first", shadowT0, 0),
			prov("HTTPRoute", "ns", "second", shadowT1, 0),
		},
	}

	diags := proxy.DetectShadowedRules(cfg)
	require.Len(t, diags, 1)
	assert.Equal(t, "second", diags[0].Name)
}

// TestDetectShadowedRules_PartialShadowEmitsPerPair pins granularity: a rule
// with two ORed matches where only one collides yields exactly one diagnostic
// (for the shadowed pair), because the other match still serves traffic.
func TestDetectShadowedRules_PartialShadowEmitsPerPair(t *testing.T) {
	t.Parallel()

	cfg := &proxy.Config{
		Rules: []proxy.RouteRule{
			{Hostnames: []string{"a.example.com"}, Matches: []proxy.RouteMatch{pathExactMatch("/v1")}},
			{Hostnames: []string{"a.example.com"}, Matches: []proxy.RouteMatch{pathExactMatch("/v1"), pathExactMatch("/v2")}},
		},
		Provenance: []proxy.RuleProvenance{
			prov("HTTPRoute", "ns", "winner", shadowT0, 0),
			prov("HTTPRoute", "ns", "loser", shadowT1, 0),
		},
	}

	diags := proxy.DetectShadowedRules(cfg)
	require.Len(t, diags, 1)
	assert.Contains(t, diags[0].Message, "/v1")
	assert.NotContains(t, diags[0].Message, "/v2")
}

// TestDetectShadowedRules_OtherArmDoesNotLiftTheCollidingMatch pins winner
// attribution against the router's per-match ordering: a newer route B
// [prefix /, exact /admin] does not outrank an older route A [prefix /] on
// "prefix /", because B's exact arm ranks only itself. The pair goes to A by
// age, so the diagnostic lands on B, and the router agrees.
func TestDetectShadowedRules_OtherArmDoesNotLiftTheCollidingMatch(t *testing.T) {
	t.Parallel()

	cfg := &proxy.Config{
		Rules: []proxy.RouteRule{
			{
				Hostnames: []string{"app.example.com"}, Matches: []proxy.RouteMatch{pathPrefixMatch("/")},
				Backends: []proxy.BackendRef{{URL: "http://older:80", Weight: 1}},
			},
			{Hostnames: []string{"app.example.com"}, Matches: []proxy.RouteMatch{
				pathPrefixMatch("/"), pathExactMatch("/admin"),
			}, Backends: []proxy.BackendRef{{URL: "http://newer:80", Weight: 1}}},
		},
		Provenance: []proxy.RuleProvenance{
			prov("HTTPRoute", "team-a", "older", shadowT0, 0),
			prov("HTTPRoute", "team-b", "newer", shadowT1, 0),
		},
	}

	diags := proxy.DetectShadowedRules(cfg)
	require.Len(t, diags, 1)
	assert.Equal(t, "newer", diags[0].Name)
	assert.Equal(t, "team-b", diags[0].Namespace)
	assert.Contains(t, diags[0].Message, "HTTPRoute team-a/older rule 0 (older creationTimestamp)")

	router := proxy.NewRouter()
	require.NoError(t, router.UpdateConfig(cfg))

	for path, want := range map[string]string{"/": "http://older:80", "/admin": "http://newer:80"} {
		result := routeHost(router, "app.example.com", path)
		require.NotNil(t, result, path)
		assert.Equal(t, want, result.Rule.Backends[0].URL, path)
	}
}

func grpcExactPathMatch(service, method string) proxy.RouteMatch {
	match := pathExactMatch("/" + service + "/" + method)
	match.GRPCMethod = &proxy.GRPCMethodName{Service: service, Method: method}

	return match
}

// TestDetectShadowedRules_GRPCMatchOutranksSameHTTPPath pins the one case
// where equal pairs differ in rank: a GRPCRoute method match ranks above an
// HTTPRoute match on the same path, so the newer gRPC rule serves the pair
// and the older HTTP rule carries the diagnostic, as the router does.
func TestDetectShadowedRules_GRPCMatchOutranksSameHTTPPath(t *testing.T) {
	t.Parallel()

	cfg := &proxy.Config{
		Rules: []proxy.RouteRule{
			{
				Hostnames: []string{"app.example.com"}, Matches: []proxy.RouteMatch{pathExactMatch("/foo.Bar/Get")},
				Backends: []proxy.BackendRef{{URL: "http://http:80", Weight: 1}},
			},
			{
				Hostnames: []string{"app.example.com"}, Matches: []proxy.RouteMatch{grpcExactPathMatch("foo.Bar", "Get")},
				Backends: []proxy.BackendRef{{URL: "http://grpc:80", Weight: 1}},
			},
		},
		Provenance: []proxy.RuleProvenance{
			prov("HTTPRoute", "ns", "http", shadowT0, 0),
			prov("GRPCRoute", "ns", "grpc", shadowT1, 0),
		},
	}

	diags := proxy.DetectShadowedRules(cfg)
	require.Len(t, diags, 1)
	assert.Equal(t, "HTTPRoute", diags[0].Kind)
	assert.Contains(t, diags[0].Message, "GRPCRoute ns/grpc rule 0 (higher match specificity")

	router := proxy.NewRouter()
	require.NoError(t, router.UpdateConfig(cfg))

	result := routeHost(router, "app.example.com", "/foo.Bar/Get")
	require.NotNil(t, result)
	assert.Equal(t, "http://grpc:80", result.Rule.Backends[0].URL)
}

// TestDetectShadowedRules_GRPCRankGapBetweenGRPCRoutes pins the rank-gap
// reason as kind-neutral: two GRPCRoute regex matches can generate the same
// path while naming a service differently, so a rank gap does not imply an
// HTTPRoute on the losing side.
func TestDetectShadowedRules_GRPCRankGapBetweenGRPCRoutes(t *testing.T) {
	t.Parallel()

	path := &proxy.PathMatch{Type: proxy.PathMatchRegularExpression, Value: "^/(?:[^/]+)/(?:Foo)$"}
	cfg := &proxy.Config{
		Rules: []proxy.RouteRule{
			{Hostnames: []string{"app.example.com"}, Matches: []proxy.RouteMatch{
				{Path: path, GRPCMethod: &proxy.GRPCMethodName{Method: "Foo"}},
			}},
			{Hostnames: []string{"app.example.com"}, Matches: []proxy.RouteMatch{
				{Path: path, GRPCMethod: &proxy.GRPCMethodName{Service: "[^/]+", Method: "Foo"}},
			}},
		},
		Provenance: []proxy.RuleProvenance{
			prov("GRPCRoute", "ns", "method-only", shadowT0, 0),
			prov("GRPCRoute", "ns", "with-service", shadowT1, 0),
		},
	}

	diags := proxy.DetectShadowedRules(cfg)
	require.Len(t, diags, 1)
	assert.Equal(t, "method-only", diags[0].Name)
	assert.Contains(t, diags[0].Message, "higher match specificity")
	assert.NotContains(t, diags[0].Message, "HTTPRoute")
}

// TestDetectShadowedRules_ThreeWayCollisionNamesTheFinalWinner pins winner
// attribution under ≥3 claimants on one pair: every loser's message must name
// the route the router ACTUALLY serves ("matching requests are served by that
// route"), which is only known after all claimants are seen. The last claimant
// outranks the first two, so the second must not be reported as losing to the
// first, which itself serves zero traffic on the pair.
func TestDetectShadowedRules_ThreeWayCollisionNamesTheFinalWinner(t *testing.T) {
	t.Parallel()

	cfg := &proxy.Config{
		Rules: []proxy.RouteRule{
			{Hostnames: []string{"app.example.com"}, Matches: []proxy.RouteMatch{pathExactMatch("/foo.Bar/Get")}},
			{Hostnames: []string{"app.example.com"}, Matches: []proxy.RouteMatch{pathExactMatch("/foo.Bar/Get")}},
			{Hostnames: []string{"app.example.com"}, Matches: []proxy.RouteMatch{grpcExactPathMatch("foo.Bar", "Get")}},
		},
		Provenance: []proxy.RuleProvenance{
			prov("HTTPRoute", "ns", "first", shadowT0, 0),
			prov("HTTPRoute", "ns", "second", shadowT1, 0),
			prov("GRPCRoute", "ns", "winner", shadowT1, 0),
		},
	}

	diags := proxy.DetectShadowedRules(cfg)

	byLoser := make(map[string]string)
	for _, diag := range diags {
		byLoser[diag.Name] = diag.Message
	}

	require.Contains(t, byLoser, "first")
	require.Contains(t, byLoser, "second")
	assert.NotContains(t, byLoser, "winner", "the final winner must not be flagged")

	assert.Contains(t, byLoser["second"], "GRPCRoute ns/winner",
		"the loser's message must name the route that actually serves the pair")
	assert.NotContains(t, byLoser["second"], "HTTPRoute ns/first",
		"naming an intermediate claimant that serves zero traffic misleads the operator")
	assert.Contains(t, byLoser["first"], "GRPCRoute ns/winner")
}

// TestDetectShadowedRules_MultiHostnameCrossProduct pins the (hostname × match)
// cross-product in ruleShadowKeys: a rule listing two hostnames collides with a
// lower-precedence rule on EACH shared hostname independently. Two hostnames
// both shadowed → two diagnostics.
func TestDetectShadowedRules_MultiHostnameCrossProduct(t *testing.T) {
	t.Parallel()

	cfg := &proxy.Config{
		Rules: []proxy.RouteRule{
			{Hostnames: []string{"a.example.com", "b.example.com"}, Matches: []proxy.RouteMatch{pathExactMatch("/v1")}},
			{Hostnames: []string{"a.example.com", "b.example.com"}, Matches: []proxy.RouteMatch{pathExactMatch("/v1")}},
		},
		Provenance: []proxy.RuleProvenance{
			prov("HTTPRoute", "ns", "winner", shadowT0, 0),
			prov("HTTPRoute", "ns", "loser", shadowT1, 0),
		},
	}

	diags := proxy.DetectShadowedRules(cfg)
	require.Len(t, diags, 2, "each shadowed hostname yields its own diagnostic")

	joined := diags[0].Message + " " + diags[1].Message
	assert.Contains(t, joined, "a.example.com")
	assert.Contains(t, joined, "b.example.com")
}

// TestDetectShadowedRules_WildcardVsWildcardCollides pins a positive
// wildcard-vs-wildcard case: two rules claiming the SAME wildcard pattern
// collide (the pattern is the bucket key), unlike wildcard-vs-exact which does
// not.
func TestDetectShadowedRules_WildcardVsWildcardCollides(t *testing.T) {
	t.Parallel()

	cfg := &proxy.Config{
		Rules: []proxy.RouteRule{
			{Hostnames: []string{"*.example.com"}, Matches: []proxy.RouteMatch{pathPrefixMatch("/")}},
			{Hostnames: []string{"*.example.com"}, Matches: []proxy.RouteMatch{pathPrefixMatch("/")}},
		},
		Provenance: []proxy.RuleProvenance{
			prov("HTTPRoute", "ns", "winner", shadowT0, 0),
			prov("HTTPRoute", "ns", "loser", shadowT1, 0),
		},
	}

	diags := proxy.DetectShadowedRules(cfg)
	require.Len(t, diags, 1)
	assert.Equal(t, "loser", diags[0].Name)
}

// TestDetectShadowedRules_HeaderOrderNormalized pins the canonical match key:
// the same header set listed in a different order is the SAME match and must
// collide.
func TestDetectShadowedRules_HeaderOrderNormalized(t *testing.T) {
	t.Parallel()

	matchAB := proxy.RouteMatch{
		Path: &proxy.PathMatch{Type: proxy.PathMatchPathPrefix, Value: "/"},
		Headers: []proxy.HeaderMatch{
			{Type: proxy.HeaderMatchExact, Name: "X-A", Value: "1"},
			{Type: proxy.HeaderMatchExact, Name: "X-B", Value: "2"},
		},
	}
	matchBA := proxy.RouteMatch{
		Path: &proxy.PathMatch{Type: proxy.PathMatchPathPrefix, Value: "/"},
		Headers: []proxy.HeaderMatch{
			{Type: proxy.HeaderMatchExact, Name: "x-b", Value: "2"},
			{Type: proxy.HeaderMatchExact, Name: "x-a", Value: "1"},
		},
	}

	cfg := &proxy.Config{
		Rules: []proxy.RouteRule{
			{Hostnames: []string{"a.example.com"}, Matches: []proxy.RouteMatch{matchAB}},
			{Hostnames: []string{"a.example.com"}, Matches: []proxy.RouteMatch{matchBA}},
		},
		Provenance: []proxy.RuleProvenance{
			prov("HTTPRoute", "ns", "winner", shadowT0, 0),
			prov("HTTPRoute", "ns", "loser", shadowT1, 0),
		},
	}

	diags := proxy.DetectShadowedRules(cfg)
	assert.Len(t, diags, 1, "header order and name case must not defeat the collision detection")
}

// TestDetectShadowedRules_QueryParamOrderNormalized mirrors the header-order
// test for query params: two matches differing only in query-param ORDER claim
// the same key, so the lower-precedence one is still detected as shadowed.
func TestDetectShadowedRules_QueryParamOrderNormalized(t *testing.T) {
	t.Parallel()

	matchAB := proxy.RouteMatch{
		Path: &proxy.PathMatch{Type: proxy.PathMatchPathPrefix, Value: "/"},
		QueryParams: []proxy.QueryParamMatch{
			{Type: proxy.QueryParamMatchExact, Name: "a", Value: "1"},
			{Type: proxy.QueryParamMatchExact, Name: "b", Value: "2"},
		},
	}
	matchBA := proxy.RouteMatch{
		Path: &proxy.PathMatch{Type: proxy.PathMatchPathPrefix, Value: "/"},
		QueryParams: []proxy.QueryParamMatch{
			{Type: proxy.QueryParamMatchExact, Name: "b", Value: "2"},
			{Type: proxy.QueryParamMatchExact, Name: "a", Value: "1"},
		},
	}

	cfg := &proxy.Config{
		Rules: []proxy.RouteRule{
			{Hostnames: []string{"a.example.com"}, Matches: []proxy.RouteMatch{matchAB}},
			{Hostnames: []string{"a.example.com"}, Matches: []proxy.RouteMatch{matchBA}},
		},
		Provenance: []proxy.RuleProvenance{
			prov("HTTPRoute", "ns", "winner", shadowT0, 0),
			prov("HTTPRoute", "ns", "loser", shadowT1, 0),
		},
	}

	diags := proxy.DetectShadowedRules(cfg)
	assert.Len(t, diags, 1, "query-param order must not defeat the collision detection")
}

// TestDetectShadowedRules_CrossKindBasis pins the honest basis label for the
// only remaining tie: an HTTPRoute rule beats an equal-precedence GRPCRoute
// rule purely because HTTP rules precede gRPC rules in the generated config.
func TestDetectShadowedRules_CrossKindBasis(t *testing.T) {
	t.Parallel()

	cfg := &proxy.Config{
		Rules: []proxy.RouteRule{
			{Hostnames: []string{"grpc.example.com"}, Matches: []proxy.RouteMatch{pathExactMatch("/pkg.Svc/Method")}},
			{Hostnames: []string{"grpc.example.com"}, Matches: []proxy.RouteMatch{pathExactMatch("/pkg.Svc/Method")}},
		},
		Provenance: []proxy.RuleProvenance{
			// Same timestamp; the HTTPRoute sorts alphabetically AFTER the
			// GRPCRoute, so neither timestamp nor name explains the win — only
			// the HTTP-before-gRPC flattening order does.
			prov("HTTPRoute", "ns", "zz-http", shadowT0, 0),
			prov("GRPCRoute", "ns", "aa-grpc", shadowT0, 0),
		},
	}

	diags := proxy.DetectShadowedRules(cfg)
	require.Len(t, diags, 1)
	assert.Equal(t, "aa-grpc", diags[0].Name)
	assert.Contains(t, diags[0].Message, "HTTPRoute rules precede GRPCRoute rules")
}

// TestDetectShadowedRules_CrossKindOlderHTTPReportsKindOrder pins that a
// cross-kind win is attributed to the flattening order even when the HTTP
// winner is OLDER than the gRPC loser. HTTP rules always precede gRPC rules in
// the generated config, so the HTTPRoute wins regardless of timestamp —
// reporting "older creationTimestamp" would name a cause that did not decide
// it (the win is identical if the HTTP route were newer).
func TestDetectShadowedRules_CrossKindOlderHTTPReportsKindOrder(t *testing.T) {
	t.Parallel()

	cfg := &proxy.Config{
		Rules: []proxy.RouteRule{
			{Hostnames: []string{"grpc.example.com"}, Matches: []proxy.RouteMatch{pathExactMatch("/pkg.Svc/Method")}},
			{Hostnames: []string{"grpc.example.com"}, Matches: []proxy.RouteMatch{pathExactMatch("/pkg.Svc/Method")}},
		},
		Provenance: []proxy.RuleProvenance{
			// HTTP winner is OLDER than the gRPC loser; the win is still by
			// flattening order, not timestamp.
			prov("HTTPRoute", "ns", "http", shadowT0, 0),
			prov("GRPCRoute", "ns", "grpc", shadowT1, 0),
		},
	}

	diags := proxy.DetectShadowedRules(cfg)
	require.Len(t, diags, 1)
	assert.Equal(t, "grpc", diags[0].Name)
	assert.Contains(t, diags[0].Message, "HTTPRoute rules precede GRPCRoute rules")
	assert.NotContains(t, diags[0].Message, "older creationTimestamp",
		"the cross-kind win is by flattening order, not the (coincidentally older) timestamp")
}

// TestDetectShadowedRules_UnavailableRuleStillClaims pins that a fail-closed
// rule (UnavailableStatus != 0) still claims its keys: it matches requests and
// answers them (with an error), so a later identical rule is still shadowed.
func TestDetectShadowedRules_UnavailableRuleStillClaims(t *testing.T) {
	t.Parallel()

	cfg := &proxy.Config{
		Rules: []proxy.RouteRule{
			{Hostnames: []string{"a.example.com"}, Matches: []proxy.RouteMatch{pathPrefixMatch("/")}, UnavailableStatus: 500},
			{Hostnames: []string{"a.example.com"}, Matches: []proxy.RouteMatch{pathPrefixMatch("/")}},
		},
		Provenance: []proxy.RuleProvenance{
			prov("HTTPRoute", "ns", "broken-winner", shadowT0, 0),
			prov("HTTPRoute", "ns", "loser", shadowT1, 0),
		},
	}

	diags := proxy.DetectShadowedRules(cfg)
	require.Len(t, diags, 1)
	assert.Equal(t, "loser", diags[0].Name)
}

// TestDetectShadowedRules_NoProvenanceNoPanic pins defensive behaviour: a
// config without provenance (e.g. hand-built in tests) yields no diagnostics
// instead of panicking on the parallel-slice access.
func TestDetectShadowedRules_NoProvenanceNoPanic(t *testing.T) {
	t.Parallel()

	cfg := &proxy.Config{
		Rules: []proxy.RouteRule{
			{Hostnames: []string{"a.example.com"}, Matches: []proxy.RouteMatch{pathPrefixMatch("/")}},
			{Hostnames: []string{"a.example.com"}, Matches: []proxy.RouteMatch{pathPrefixMatch("/")}},
		},
	}

	assert.Empty(t, proxy.DetectShadowedRules(cfg))
}

// TestDetectShadowedRules_DeclaredHostnameDecides pins the shadow winner to
// the router's order when two routes narrowed to the same hostname declared
// hostnames of different specificity: the newer route declaring the exact
// hostname wins, and the older one narrowed from a wildcard is the loser.
func TestDetectShadowedRules_DeclaredHostnameDecides(t *testing.T) {
	t.Parallel()

	cfg := &proxy.Config{
		Rules: []proxy.RouteRule{
			{
				Hostnames:         []string{"app.example.com"},
				DeclaredHostnames: map[string]string{"app.example.com": "*.example.com"},
				Matches:           []proxy.RouteMatch{pathPrefixMatch("/")},
			},
			{Hostnames: []string{"app.example.com"}, Matches: []proxy.RouteMatch{pathPrefixMatch("/")}},
		},
		Provenance: []proxy.RuleProvenance{
			prov("HTTPRoute", "team-a", "wildcard", shadowT0, 0),
			prov("HTTPRoute", "team-b", "exact", shadowT1, 0),
		},
	}

	diags := proxy.DetectShadowedRules(cfg)
	require.Len(t, diags, 1)
	assert.Equal(t, "wildcard", diags[0].Name, "the diagnostic must land on the route that declared the wildcard")
	assert.Contains(t, diags[0].Message, "HTTPRoute team-b/exact")
	assert.Contains(t, diags[0].Message, "more specific declared hostname")
}
