package proxy

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// schemeChangingFilter stands in for a chain filter that rewrites what
// listener selection reads.
type schemeChangingFilter struct{}

func (schemeChangingFilter) ProcessRequest(req *http.Request) *http.Response {
	req.Header.Set(headerXFProto, schemeHTTPS)
	req.Header.Set("Host", "other.example.com")
	req.Host = "other.example.com"

	return nil
}

func (schemeChangingFilter) ProcessResponse(*http.Response) {}

// TestListenerChain_OwnerNotRecomputedAfterChain pins that the listener that
// owns a request is chosen once, from what the client sent, before the chain
// runs: a chain that changes the scheme or the host does not move the request
// to another listener, so the guard of the original listener still holds.
func TestListenerChain_OwnerNotRecomputedAfterChain(t *testing.T) {
	t.Parallel()

	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(backend.Close)

	plain := Listener{Hostname: "app.example.com", Port: 80, Scheme: schemeHTTP}
	rule := RouteRule{
		Listeners:         map[string][]Listener{"apps/gw": {plain}},
		Backends:          []BackendRef{{URL: backend.URL, Weight: 1}},
		UnavailableStatus: http.StatusInternalServerError,
		Guard:             &RuleGuard{Gateway: "apps/gw", Listener: plain},
	}

	router := NewRouter()
	handler := NewHandler(router)
	router.SetHandler(handler)
	require.NoError(t, router.UpdateConfig(&Config{
		Version:          1,
		Rules:            []RouteRule{rule},
		GatewayListeners: map[string][]Listener{"apps/gw": {plain}},
		ListenerChains:   map[string][]ListenerChain{"apps/gw": {{Listener: plain}}},
	}))

	router.table.Load().chains[plain].filters = []Filter{schemeChangingFilter{}}

	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://app.example.com/", nil))

	assert.Equal(t, http.StatusOK, recorder.Code)
}
