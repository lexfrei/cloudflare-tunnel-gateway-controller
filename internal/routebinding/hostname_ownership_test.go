package routebinding

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/hostnameownership"
)

const ownershipLabel = "cf.k8s.lex.la/hostname-suffix"

var errNamespaceRead = errors.New("namespace read failed")

func ownershipPolicy(t *testing.T) *hostnameownership.Policy {
	t.Helper()

	policy, err := hostnameownership.New(ownershipLabel, "")
	require.NoError(t, err)

	return policy
}

func labelledNamespace(name, suffix string) *corev1.Namespace {
	return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{ownershipLabel: suffix}}}
}

func ownershipGateway(hostname gatewayv1.Hostname) *gatewayv1.Gateway {
	fromAll := gatewayv1.NamespacesFromAll
	listener := gatewayv1.Listener{
		Name: "web", Port: 80, Protocol: gatewayv1.HTTPProtocolType,
		AllowedRoutes: &gatewayv1.AllowedRoutes{Namespaces: &gatewayv1.RouteNamespaces{From: &fromAll}},
	}

	if hostname != "" {
		listener.Hostname = &hostname
	}

	return &gatewayv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{Name: "gw", Namespace: "team-a"},
		Spec:       gatewayv1.GatewaySpec{Listeners: []gatewayv1.Listener{listener}},
	}
}

// TestValidateBinding_ListenerHostnameOwnership pins that, with the
// hostname-ownership policy set, a Gateway listener whose hostname is outside
// its namespace's suffix admits no route, and that the other cases bind as
// before.
func TestValidateBinding_ListenerHostnameOwnership(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name      string
		hostname  gatewayv1.Hostname
		namespace client.Object
		policy    bool
		accepted  bool
	}{
		{
			name: "hostname inside the suffix", hostname: "app.team-a.example.com",
			namespace: labelledNamespace("team-a", "team-a.example.com"), policy: true, accepted: true,
		},
		{
			name: "hostname outside the suffix", hostname: "app.team-b.example.com",
			namespace: labelledNamespace("team-a", "team-a.example.com"), policy: true,
		},
		{
			name: "hostname in an unlabelled namespace", hostname: "app.team-a.example.com",
			namespace: &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "team-a"}}, policy: true,
		},
		{
			name: "no hostname", namespace: &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "team-a"}},
			policy: true, accepted: true,
		},
		{
			name: "policy off", hostname: "app.team-b.example.com",
			namespace: labelledNamespace("team-a", "team-a.example.com"), accepted: true,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			validator := NewValidator(setupFakeClient(tt.namespace))
			if tt.policy {
				validator = validator.WithListenerHostnamePolicy(ownershipPolicy(t))
			}

			result, err := validator.ValidateBinding(context.Background(), ownershipGateway(tt.hostname),
				&RouteInfo{Namespace: "team-a", Kind: KindHTTPRoute})
			require.NoError(t, err)
			assert.Equal(t, tt.accepted, result.Accepted)

			if !tt.accepted {
				assert.Equal(t, gatewayv1.RouteReasonNotAllowedByListeners, result.Reason)
				assert.Equal(t, []gatewayv1.SectionName{"web"}, result.RefusedListeners)
				assert.Contains(t, result.Message, `listener "web"`)
				assert.Contains(t, result.Message, "allowed hostname suffix")
			}
		})
	}
}

// TestValidateBindingForListenerSet_EntryHostnameOwnership pins that an entry
// is judged by its ListenerSet's namespace, not the parent Gateway's.
func TestValidateBindingForListenerSet_EntryHostnameOwnership(t *testing.T) {
	t.Parallel()

	fromAll := gatewayv1.NamespacesFromAll
	allowAll := &gatewayv1.AllowedRoutes{Namespaces: &gatewayv1.RouteNamespaces{From: &fromAll}}
	foreign := gatewayv1.Hostname("app.team-b.example.com")
	own := gatewayv1.Hostname("app.team-a.example.com")

	listenerSet := &gatewayv1.ListenerSet{
		ObjectMeta: metav1.ObjectMeta{Name: "ls", Namespace: "team-a"},
		Spec: gatewayv1.ListenerSetSpec{
			ParentRef: gatewayv1.ParentGatewayReference{Name: "gw", Namespace: new(gatewayv1.Namespace("infra"))},
			Listeners: []gatewayv1.ListenerEntry{
				{Name: "foreign", Port: 80, Protocol: gatewayv1.HTTPProtocolType, Hostname: &foreign, AllowedRoutes: allowAll},
				{Name: "own", Port: 80, Protocol: gatewayv1.HTTPProtocolType, Hostname: &own, AllowedRoutes: allowAll},
			},
		},
	}

	validator := NewValidator(setupFakeClient(
		labelledNamespace("team-a", "team-a.example.com"),
		labelledNamespace("infra", "example.com"),
	)).WithListenerHostnamePolicy(ownershipPolicy(t))

	result, err := validator.ValidateBindingForListenerSet(context.Background(), listenerSet,
		&RouteInfo{Namespace: "team-a", Kind: KindHTTPRoute, Hostnames: []gatewayv1.Hostname{"app.team-a.example.com", "app.team-b.example.com"}})
	require.NoError(t, err)
	assert.True(t, result.Accepted)
	assert.Equal(t, []gatewayv1.SectionName{"own"}, result.MatchedListeners)
	assert.Equal(t, []gatewayv1.SectionName{"foreign"}, result.RefusedListeners)
}

// TestValidateBindingForListenerSet_EntryJudgedByDeclaringNamespaceNotRoute
// pins that an entry is judged by its ListenerSet's namespace even when the
// route's own namespace would allow the hostname.
func TestValidateBindingForListenerSet_EntryJudgedByDeclaringNamespaceNotRoute(t *testing.T) {
	t.Parallel()

	fromAll := gatewayv1.NamespacesFromAll
	allowAll := &gatewayv1.AllowedRoutes{Namespaces: &gatewayv1.RouteNamespaces{From: &fromAll}}
	hostname := gatewayv1.Hostname("app.team-b.example.com")

	listenerSet := &gatewayv1.ListenerSet{
		ObjectMeta: metav1.ObjectMeta{Name: "ls", Namespace: "team-a"},
		Spec: gatewayv1.ListenerSetSpec{
			ParentRef: gatewayv1.ParentGatewayReference{Name: "gw", Namespace: new(gatewayv1.Namespace("infra"))},
			Listeners: []gatewayv1.ListenerEntry{
				{Name: "entry", Port: 80, Protocol: gatewayv1.HTTPProtocolType, Hostname: &hostname, AllowedRoutes: allowAll},
			},
		},
	}

	validator := NewValidator(setupFakeClient(
		labelledNamespace("team-a", "team-a.example.com"),
		labelledNamespace("team-b", "team-b.example.com"),
		labelledNamespace("infra", "example.com"),
	)).WithListenerHostnamePolicy(ownershipPolicy(t))

	result, err := validator.ValidateBindingForListenerSet(context.Background(), listenerSet,
		&RouteInfo{Namespace: "team-b", Kind: KindHTTPRoute, Hostnames: []gatewayv1.Hostname{hostname}})
	require.NoError(t, err)
	assert.False(t, result.Accepted)
	assert.Equal(t, gatewayv1.RouteReasonNotAllowedByListeners, result.Reason)
	assert.Equal(t, []gatewayv1.SectionName{"entry"}, result.RefusedListeners)
}

// TestValidateBinding_HostnameRefusalReportedOverFilters pins that a listener
// both carrying pre-routing filters and declaring a hostname outside its
// namespace's suffix is reported for the hostname, on a Gateway and on a
// ListenerSet entry.
func TestValidateBinding_HostnameRefusalReportedOverFilters(t *testing.T) {
	t.Parallel()

	filters := &gatewayv1.ListenerFilters{Requests: []gatewayv1.ListenerFilter{{Type: gatewayv1.ListenerFilterExternalAuth}}}
	route := &RouteInfo{Namespace: "team-a", Kind: KindHTTPRoute}
	newValidator := func() *Validator {
		return NewValidator(setupFakeClient(
			labelledNamespace("team-a", "team-a.example.com"),
			labelledNamespace("infra", "example.com"),
		)).WithListenerHostnamePolicy(ownershipPolicy(t))
	}

	t.Run("Gateway listener", func(t *testing.T) {
		t.Parallel()

		gateway := ownershipGateway("app.team-b.example.com")
		gateway.Spec.Listeners[0].Filters = filters

		result, err := newValidator().ValidateBinding(context.Background(), gateway, route)
		require.NoError(t, err)
		assert.False(t, result.Accepted)
		assert.Equal(t, []gatewayv1.SectionName{"web"}, result.RefusedListeners)
		assert.Contains(t, result.Message, "allowed hostname suffix")
		assert.NotContains(t, result.Message, "pre-routing filters")
	})

	t.Run("ListenerSet entry", func(t *testing.T) {
		t.Parallel()

		fromAll := gatewayv1.NamespacesFromAll
		hostname := gatewayv1.Hostname("app.team-b.example.com")
		listenerSet := &gatewayv1.ListenerSet{
			ObjectMeta: metav1.ObjectMeta{Name: "ls", Namespace: "team-a"},
			Spec: gatewayv1.ListenerSetSpec{
				ParentRef: gatewayv1.ParentGatewayReference{Name: "gw", Namespace: new(gatewayv1.Namespace("infra"))},
				Listeners: []gatewayv1.ListenerEntry{{
					Name: "entry", Port: 80, Protocol: gatewayv1.HTTPProtocolType, Hostname: &hostname, Filters: filters,
					AllowedRoutes: &gatewayv1.AllowedRoutes{Namespaces: &gatewayv1.RouteNamespaces{From: &fromAll}},
				}},
			},
		}

		result, err := newValidator().ValidateBindingForListenerSet(context.Background(), listenerSet, route)
		require.NoError(t, err)
		assert.False(t, result.Accepted)
		assert.Equal(t, []gatewayv1.SectionName{"entry"}, result.RefusedListeners)
		assert.Contains(t, result.Message, "allowed hostname suffix")
		assert.NotContains(t, result.Message, "pre-routing filters")
	})
}

// TestValidateBinding_ListenerHostnameOwnershipUnreadableNamespace pins that a
// namespace that cannot be read leaves the listener undecided instead of
// admitting or refusing the route.
func TestValidateBinding_ListenerHostnameOwnershipUnreadableNamespace(t *testing.T) {
	t.Parallel()

	cli := failingNamespaceClient(errNamespaceRead)

	validator := NewValidator(cli).WithListenerHostnamePolicy(ownershipPolicy(t))

	_, err := validator.ValidateBinding(context.Background(), ownershipGateway("app.team-a.example.com"),
		&RouteInfo{Namespace: "team-a", Kind: KindHTTPRoute})
	require.ErrorIs(t, err, errNamespaceRead)
}
