package routebinding

import (
	"github.com/cockroachdb/errors"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

// errListenerFilters marks a listener whose pre-routing filters the proxy
// cannot run: a property of the listener, so a decided refusal.
var errListenerFilters = errors.New("pre-routing listener filters are not supported")

// ListenerFiltersSet reports whether a listener carries pre-routing request
// filters. The proxy runs none of them, and serving the listener anyway would
// skip them (an ExternalAuth filter would admit every request), so such a
// listener admits no route.
func ListenerFiltersSet(filters *gatewayv1.ListenerFilters) bool {
	return filters != nil && len(filters.Requests) > 0
}
