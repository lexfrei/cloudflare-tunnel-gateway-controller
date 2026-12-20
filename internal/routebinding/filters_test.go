package routebinding

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

func servableAuth() *gatewayv1.HTTPExternalAuthFilter {
	return &gatewayv1.HTTPExternalAuthFilter{
		ExternalAuthProtocol: gatewayv1.HTTPRouteExternalAuthHTTPProtocol,
		BackendRef:           gatewayv1.BackendObjectReference{Name: "authz", Port: new(gatewayv1.PortNumber(8080))},
	}
}

func authFilters(auth *gatewayv1.HTTPExternalAuthFilter) *gatewayv1.ListenerFilters {
	return &gatewayv1.ListenerFilters{Requests: []gatewayv1.ListenerFilter{
		{Type: gatewayv1.ListenerFilterExternalAuth, ExternalAuth: auth},
	}}
}

type listenerVerdict struct {
	name       gatewayv1.SectionName
	accepted   metav1.ConditionStatus
	generation int64
}

func TestUnsupportedListenerFilter(t *testing.T) {
	t.Parallel()

	with := func(mutate func(*gatewayv1.HTTPExternalAuthFilter)) *gatewayv1.ListenerFilters {
		auth := servableAuth()
		mutate(auth)

		return authFilters(auth)
	}

	tests := []struct {
		name        string
		filters     *gatewayv1.ListenerFilters
		unsupported bool
	}{
		{name: "none", filters: nil},
		{name: "HTTP ExternalAuth", filters: authFilters(servableAuth())},
		{name: "ExtensionRef", unsupported: true, filters: &gatewayv1.ListenerFilters{Requests: []gatewayv1.ListenerFilter{{
			Type: gatewayv1.ListenerFilterExtensionRef, ExtensionRef: &gatewayv1.LocalObjectReference{Name: "p"},
		}}}},
		{name: "ExternalAuth without configuration", unsupported: true, filters: authFilters(nil)},
		{name: "GRPC protocol", unsupported: true, filters: with(func(auth *gatewayv1.HTTPExternalAuthFilter) {
			auth.ExternalAuthProtocol = gatewayv1.HTTPRouteExternalAuthGRPCProtocol
		})},
		{name: "forwarded body at the limit", filters: with(func(auth *gatewayv1.HTTPExternalAuthFilter) {
			auth.ForwardBody = &gatewayv1.ForwardBodyConfig{MaxSize: MaxExternalAuthForwardBody}
		})},
		{name: "forwarded body over the limit", unsupported: true, filters: with(func(auth *gatewayv1.HTTPExternalAuthFilter) {
			auth.ForwardBody = &gatewayv1.ForwardBodyConfig{MaxSize: MaxExternalAuthForwardBody + 1}
		})},
		{name: "backendRef kind not Service", unsupported: true, filters: with(func(auth *gatewayv1.HTTPExternalAuthFilter) {
			auth.BackendRef.Kind = new(gatewayv1.Kind("ServiceImport"))
		})},
		{name: "backendRef without port", unsupported: true, filters: with(func(auth *gatewayv1.HTTPExternalAuthFilter) {
			auth.BackendRef.Port = nil
		})},
		{name: "path with a dot segment", unsupported: true, filters: with(func(auth *gatewayv1.HTTPExternalAuthFilter) {
			auth.HTTPAuthConfig = &gatewayv1.HTTPAuthConfig{Path: "/check/../admin"}
		})},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, tt.unsupported, UnsupportedListenerFilter(tt.filters) != "")
		})
	}
}

// TestValidateBinding_FilteredListenerNeedsAcceptedStatus pins that a Gateway
// listener with servable filters admits routes only while the Gateway's own
// status accepts it at the current generation, and that every other refusal
// keeps its own kind.
func TestValidateBinding_FilteredListenerNeedsAcceptedStatus(t *testing.T) {
	t.Parallel()

	gatewayWith := func(filters *gatewayv1.ListenerFilters, status *listenerVerdict) *gatewayv1.Gateway {
		gateway := &gatewayv1.Gateway{
			ObjectMeta: metav1.ObjectMeta{Name: "gw", Namespace: "apps", Generation: 2},
			Spec: gatewayv1.GatewaySpec{Listeners: []gatewayv1.Listener{
				{Name: "filtered", Port: 80, Protocol: gatewayv1.HTTPProtocolType, Filters: filters},
			}},
		}

		if status != nil {
			gateway.Status.Listeners = []gatewayv1.ListenerStatus{{Name: status.name, Conditions: []metav1.Condition{{
				Type: string(gatewayv1.ListenerConditionAccepted), Status: status.accepted, ObservedGeneration: status.generation,
			}}}}
		}

		return gateway
	}

	route := &RouteInfo{Namespace: "apps", Kind: KindHTTPRoute}
	extensionRef := &gatewayv1.ListenerFilters{Requests: []gatewayv1.ListenerFilter{{
		Type: gatewayv1.ListenerFilterExtensionRef, ExtensionRef: &gatewayv1.LocalObjectReference{Name: "p"},
	}}}

	accepted := &listenerVerdict{name: "filtered", accepted: metav1.ConditionTrue, generation: 2}

	tests := []struct {
		name          string
		filters       *gatewayv1.ListenerFilters
		status        *listenerVerdict
		accepted      bool
		needExclusive bool
	}{
		{name: "servable, no status yet", filters: authFilters(servableAuth()), needExclusive: true},
		{
			name: "servable, status refuses", filters: authFilters(servableAuth()),
			status: &listenerVerdict{name: "filtered", accepted: metav1.ConditionFalse, generation: 2}, needExclusive: true,
		},
		{
			name: "servable, status of an older generation", filters: authFilters(servableAuth()),
			status: &listenerVerdict{name: "filtered", accepted: metav1.ConditionTrue, generation: 1}, needExclusive: true,
		},
		{
			name: "servable, status of another listener", filters: authFilters(servableAuth()),
			status: &listenerVerdict{name: "other", accepted: metav1.ConditionTrue, generation: 2}, needExclusive: true,
		},
		{name: "servable, status accepts", filters: authFilters(servableAuth()), status: accepted, accepted: true},
		{name: "unsupported, status accepts", filters: extensionRef, status: accepted},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			result, err := NewValidator(setupFakeClient()).ValidateBinding(context.Background(), gatewayWith(tt.filters, tt.status), route)
			require.NoError(t, err)
			assert.Equal(t, tt.accepted, result.Accepted)

			if tt.accepted {
				assert.Equal(t, []gatewayv1.SectionName{"filtered"}, result.MatchedListeners)

				return
			}

			assert.Equal(t, []gatewayv1.SectionName{"filtered"}, result.RefusedListeners)

			if tt.needExclusive {
				assert.Equal(t, []gatewayv1.SectionName{"filtered"}, result.NeedExclusiveTunnel)
				assert.Contains(t, result.Message, "dedicated tunnel")
			} else {
				assert.Empty(t, result.NeedExclusiveTunnel)
			}
		})
	}
}

// TestValidateBindingForListenerSet_FilteredEntryRefused pins that a
// ListenerSet entry with filters admits no route, servable or not.
func TestValidateBindingForListenerSet_FilteredEntryRefused(t *testing.T) {
	t.Parallel()

	listenerSet := &gatewayv1.ListenerSet{
		ObjectMeta: metav1.ObjectMeta{Name: "ls", Namespace: "apps"},
		Spec: gatewayv1.ListenerSetSpec{
			ParentRef: gatewayv1.ParentGatewayReference{Name: "gw"},
			Listeners: []gatewayv1.ListenerEntry{
				{Name: "entry", Port: 80, Protocol: gatewayv1.HTTPProtocolType, Filters: authFilters(servableAuth())},
			},
		},
	}

	result, err := NewValidator(setupFakeClient()).ValidateBindingForListenerSet(context.Background(), listenerSet,
		&RouteInfo{Namespace: "apps", Kind: KindHTTPRoute})
	require.NoError(t, err)
	assert.False(t, result.Accepted)
	assert.Equal(t, []gatewayv1.SectionName{"entry"}, result.RefusedListeners)
	assert.Empty(t, result.NeedExclusiveTunnel)
	assert.Contains(t, result.Message, "filters")
}

// TestValidateBinding_HostnameRefusalIsNotAnExclusiveTunnelRefusal pins that
// a filtered listener the hostname-ownership policy refuses is never listed
// as needing an exclusive tunnel, so nothing is ever programmed for it.
func TestValidateBinding_HostnameRefusalIsNotAnExclusiveTunnelRefusal(t *testing.T) {
	t.Parallel()

	gateway := ownershipGateway("app.team-b.example.com")
	gateway.Spec.Listeners[0].Filters = authFilters(servableAuth())

	validator := NewValidator(setupFakeClient(labelledNamespace("team-a", "team-a.example.com"))).
		WithListenerHostnamePolicy(ownershipPolicy(t))

	result, err := validator.ValidateBinding(context.Background(), gateway, &RouteInfo{Namespace: "team-a", Kind: KindHTTPRoute})
	require.NoError(t, err)
	assert.False(t, result.Accepted)
	assert.Equal(t, []gatewayv1.SectionName{"web"}, result.RefusedListeners)
	assert.Empty(t, result.NeedExclusiveTunnel)
}

// TestValidateBinding_ClaimsDecideOverStatus pins the serving path: given the
// set of Gateways the tunnel claims show alone on their tunnel, a filtered
// listener binds by that set alone, whatever the Gateway's status says.
func TestValidateBinding_ClaimsDecideOverStatus(t *testing.T) {
	t.Parallel()

	route := &RouteInfo{Namespace: "apps", Kind: KindHTTPRoute}
	gatewayWith := func(status metav1.ConditionStatus, observed int64) *gatewayv1.Gateway {
		return &gatewayv1.Gateway{
			ObjectMeta: metav1.ObjectMeta{Name: "gw", Namespace: "apps", Generation: 2},
			Spec: gatewayv1.GatewaySpec{Listeners: []gatewayv1.Listener{
				{Name: "filtered", Port: 80, Protocol: gatewayv1.HTTPProtocolType, Filters: authFilters(servableAuth())},
			}},
			Status: gatewayv1.GatewayStatus{Listeners: []gatewayv1.ListenerStatus{{Name: "filtered", Conditions: []metav1.Condition{{
				Type: string(gatewayv1.ListenerConditionAccepted), Status: status, ObservedGeneration: observed,
			}}}}},
		}
	}

	tests := []struct {
		name      string
		gateway   *gatewayv1.Gateway
		exclusive map[string]bool
		accepted  bool
	}{
		{
			name: "claims exclusive, status refuses", gateway: gatewayWith(metav1.ConditionFalse, 2),
			exclusive: map[string]bool{"apps/gw": true}, accepted: true,
		},
		{
			name: "claims exclusive, status of an older generation", gateway: gatewayWith(metav1.ConditionTrue, 1),
			exclusive: map[string]bool{"apps/gw": true}, accepted: true,
		},
		{
			name: "claims not exclusive, status accepts", gateway: gatewayWith(metav1.ConditionTrue, 2),
			exclusive: map[string]bool{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			result, err := NewValidator(setupFakeClient()).WithExclusiveGateways(tt.exclusive).ValidateBinding(context.Background(), tt.gateway, route)
			require.NoError(t, err)
			assert.Equal(t, tt.accepted, result.Accepted)
		})
	}
}

// TestUnsupportedExternalAuth_ControlResponseHeaders pins the HTTPAuthConfig
// rule that configuration listing a control header in allowedResponseHeaders
// is rejected, whatever the case of the name.
func TestUnsupportedExternalAuth_ControlResponseHeaders(t *testing.T) {
	t.Parallel()

	withResponseHeaders := func(names ...string) *gatewayv1.HTTPExternalAuthFilter {
		auth := servableAuth()
		auth.HTTPAuthConfig = &gatewayv1.HTTPAuthConfig{AllowedResponseHeaders: names}

		return auth
	}

	for _, name := range []string{
		"Content-Length", "transfer-encoding", "TE", "te", "CONNECTION", "Keep-Alive", "upgrade",
		"Proxy-Connection", "trailer", "HTTP2-Settings", "expect", "Host", "authority", ":authority",
		":AUTHORITY", "Proxy-Authenticate", "proxy-authorization",
	} {
		t.Run("rejects "+name, func(t *testing.T) {
			t.Parallel()

			refusal := UnsupportedExternalAuth(withResponseHeaders("X-User", name))
			require.NotNil(t, refusal)
			assert.Equal(t, ExternalAuthRefusalAccepted, refusal.Target)
			assert.Equal(t, gatewayv1.RouteReasonUnsupportedValue, refusal.Reason)
			assert.Contains(t, refusal.Detail, name)
			assert.NotEmpty(t, UnsupportedListenerFilter(authFilters(withResponseHeaders(name))))
		})
	}

	for _, names := range [][]string{nil, {}, {"X-User", "X-Auth-Groups"}, {"Authorization"}, {"Hostname"}, {"Content-Type"}} {
		t.Run("accepts "+strings.Join(names, ","), func(t *testing.T) {
			t.Parallel()

			assert.Nil(t, UnsupportedExternalAuth(withResponseHeaders(names...)))
		})
	}
}

// TestUnsupportedExternalAuth_ForwardBodyLimit pins that a forwarded body is
// accepted up to the proxy's buffer and refused, naming that buffer, above it.
func TestUnsupportedExternalAuth_ForwardBodyLimit(t *testing.T) {
	t.Parallel()

	withMaxSize := func(size int32) *gatewayv1.HTTPExternalAuthFilter {
		auth := servableAuth()
		auth.ForwardBody = &gatewayv1.ForwardBodyConfig{MaxSize: size}

		return auth
	}

	for _, size := range []int32{0, 1, 1024, 65536} {
		assert.Nil(t, UnsupportedExternalAuth(withMaxSize(size)), size)
	}

	for _, size := range []int32{65537, 1 << 30} {
		refusal := UnsupportedExternalAuth(withMaxSize(size))
		require.NotNil(t, refusal, size)
		assert.Equal(t, ExternalAuthRefusalAccepted, refusal.Target)
		assert.Equal(t, gatewayv1.RouteReasonUnsupportedValue, refusal.Reason)
		assert.Contains(t, refusal.Detail, "65536")
	}
}
