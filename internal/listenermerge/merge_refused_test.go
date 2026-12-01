package listenermerge_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/listenermerge"
)

// refuseNamespace refuses every listener declared in namespace: a ListenerSet
// entry by its ListenerSet's namespace, a Gateway listener by the Gateway's.
func refuseNamespace(gateway *gatewayv1.Gateway, namespace string) func(*listenermerge.MergedListener) bool {
	return func(listener *listenermerge.MergedListener) bool {
		if listener.ListenerSet != nil {
			return listener.ListenerSet.Namespace == namespace
		}

		return gateway.Namespace == namespace
	}
}

func conflictReasons(res *listenermerge.MergeResult) map[gatewayv1.SectionName]gatewayv1.ListenerConditionReason {
	reasons := map[gatewayv1.SectionName]gatewayv1.ListenerConditionReason{}
	for _, listener := range res.Listeners {
		reasons[listener.Name] = listener.ConflictReason
	}

	return reasons
}

// TestMergeRefusing_RefusedEntryClaimsNothing pins that a refused ListenerSet
// entry, like an unservable one, makes no later entry lose: an older refused
// entry does not take the hostname from a newer allowed one.
func TestMergeRefusing_RefusedEntryClaimsNothing(t *testing.T) {
	t.Parallel()

	gw := &gatewayv1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: "gw", Namespace: "infra"}}
	older := newListenerSet("older", "team-b", "2026-01-01T00:00:00Z", []gatewayv1.ListenerEntry{
		{Name: "refused", Port: 8080, Protocol: gatewayv1.HTTPProtocolType, Hostname: hostnamePtr("app.team-a.example.com")},
	})
	newer := newListenerSet("newer", "team-a", "2026-01-02T00:00:00Z", []gatewayv1.ListenerEntry{
		{Name: "allowed", Port: 8080, Protocol: gatewayv1.HTTPProtocolType, Hostname: hostnamePtr("app.team-a.example.com")},
	})

	res := listenermerge.MergeRefusing(gw, []*gatewayv1.ListenerSet{newer, older}, refuseNamespace(gw, "team-b"))
	require.Len(t, res.Listeners, 2)

	reasons := conflictReasons(res)
	assert.Empty(t, reasons["allowed"], "a refused entry must not make an allowed one lose")

	unrefused := conflictReasons(listenermerge.Merge(gw, []*gatewayv1.ListenerSet{newer, older}))
	assert.Equal(t, gatewayv1.ListenerReasonHostnameConflict, unrefused["allowed"], "without the refusal the older entry wins")
}

// TestMergeRefusing_RefusedGatewayListenerClaimsNothing pins that a refused
// Gateway listener takes no part in conflict detection: it neither claims its
// hostname or protocol nor makes an entry lose.
func TestMergeRefusing_RefusedGatewayListenerClaimsNothing(t *testing.T) {
	t.Parallel()

	gw := &gatewayv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{Name: "gw", Namespace: "infra"},
		Spec: gatewayv1.GatewaySpec{Listeners: []gatewayv1.Listener{
			{Name: "gw-web", Port: 8080, Protocol: gatewayv1.HTTPProtocolType, Hostname: hostnamePtr("app.example.com")},
		}},
	}
	sameHost := newListenerSet("same-host", "team-a", "2026-01-01T00:00:00Z", []gatewayv1.ListenerEntry{
		{Name: "entry-web", Port: 8080, Protocol: gatewayv1.HTTPProtocolType, Hostname: hostnamePtr("app.example.com")},
	})
	otherProto := newListenerSet("other-proto", "team-a", "2026-01-02T00:00:00Z", []gatewayv1.ListenerEntry{
		{Name: "entry-https", Port: 8080, Protocol: gatewayv1.HTTPSProtocolType, Hostname: hostnamePtr("b.example.com")},
	})

	res := listenermerge.MergeRefusing(gw, []*gatewayv1.ListenerSet{sameHost, otherProto}, refuseNamespace(gw, "infra"))

	reasons := conflictReasons(res)
	assert.Empty(t, reasons["gw-web"])
	assert.Empty(t, reasons["entry-web"], "a refused Gateway listener must not claim its hostname")
	assert.Equal(t, gatewayv1.ListenerReasonProtocolConflict, reasons["entry-https"],
		"the allowed entry claims HTTP on the port, so a later HTTPS entry still conflicts")
}
