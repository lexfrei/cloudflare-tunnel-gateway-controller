package controller

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

const addressesTestTunnelHostname = "12345678-1234-1234-1234-123456789abc.cfargotunnel.com"

func reconcileAddressGateway(t *testing.T, addresses ...gatewayv1.GatewaySpecAddress) gatewayv1.Gateway {
	t.Helper()

	return reconcileSelectorGatewayWith(t, gatewayv1.GatewaySpec{
		Listeners: []gatewayv1.Listener{{Name: "http", Port: 80, Protocol: gatewayv1.HTTPProtocolType}},
		Addresses: addresses,
	}, nil)
}

func requireGatewayCondition(t *testing.T, gateway *gatewayv1.Gateway, conditionType gatewayv1.GatewayConditionType) metav1.Condition {
	t.Helper()

	condition := findCondition(gateway.Status.Conditions, string(conditionType))
	require.NotNil(t, condition, conditionType)

	return *condition
}

// TestGatewayStatus_SpecAddresses pins how a Gateway reports spec.addresses.
// A tunnel is reachable only at its cfargotunnel.com hostname: a Hostname
// request for that name, or with no value, is served; a Hostname request for
// any other name is accepted but not programmed (AddressNotUsable), as is one
// asking for a routability other than the default (AddressNotAssigned); any
// other address type is not accepted (UnsupportedAddress).
func TestGatewayStatus_SpecAddresses(t *testing.T) {
	t.Parallel()

	hostname := new(gatewayv1.HostnameAddressType)

	tests := []struct {
		name           string
		addresses      []gatewayv1.GatewaySpecAddress
		wantAccepted   metav1.ConditionStatus
		acceptedReason gatewayv1.GatewayConditionReason
		wantProgrammed metav1.ConditionStatus
		programReason  gatewayv1.GatewayConditionReason
		wantAssigned   metav1.ConditionStatus
		assignedReason gatewayv1.GatewayConditionReason
	}{
		{
			name: "no addresses", wantAccepted: metav1.ConditionTrue, acceptedReason: gatewayv1.GatewayReasonAccepted,
			wantProgrammed: metav1.ConditionTrue, programReason: gatewayv1.GatewayReasonProgrammed,
			wantAssigned: metav1.ConditionTrue, assignedReason: gatewayv1.GatewayReasonAddressesAssigned,
		},
		{
			name:         "the tunnel hostname",
			addresses:    []gatewayv1.GatewaySpecAddress{{Type: hostname, Value: addressesTestTunnelHostname}},
			wantAccepted: metav1.ConditionTrue, acceptedReason: gatewayv1.GatewayReasonAccepted,
			wantProgrammed: metav1.ConditionTrue, programReason: gatewayv1.GatewayReasonProgrammed,
			wantAssigned: metav1.ConditionTrue, assignedReason: gatewayv1.GatewayReasonAddressesAssigned,
		},
		{
			name:         "a hostname without a value",
			addresses:    []gatewayv1.GatewaySpecAddress{{Type: hostname}},
			wantAccepted: metav1.ConditionTrue, acceptedReason: gatewayv1.GatewayReasonAccepted,
			wantProgrammed: metav1.ConditionTrue, programReason: gatewayv1.GatewayReasonProgrammed,
			wantAssigned: metav1.ConditionTrue, assignedReason: gatewayv1.GatewayReasonAddressesAssigned,
		},
		{
			name:         "another hostname",
			addresses:    []gatewayv1.GatewaySpecAddress{{Type: hostname, Value: "gateway.example.com"}},
			wantAccepted: metav1.ConditionTrue, acceptedReason: gatewayv1.GatewayReasonAccepted,
			wantProgrammed: metav1.ConditionFalse, programReason: gatewayv1.GatewayReasonAddressNotUsable,
			wantAssigned: metav1.ConditionFalse, assignedReason: gatewayv1.GatewayReasonAddressesNotAssigned,
		},
		{
			name:         "a hostname requesting Cluster routability",
			addresses:    []gatewayv1.GatewaySpecAddress{{Type: hostname, Routability: gatewayv1.GatewayAddressRoutabilityCluster}},
			wantAccepted: metav1.ConditionTrue, acceptedReason: gatewayv1.GatewayReasonAccepted,
			wantProgrammed: metav1.ConditionFalse, programReason: gatewayv1.GatewayReasonAddressNotAssigned,
			wantAssigned: metav1.ConditionFalse, assignedReason: gatewayv1.GatewayReasonAddressesNotAssigned,
		},
		{
			name: "the tunnel hostname requesting an implementation-specific routability",
			addresses: []gatewayv1.GatewaySpecAddress{
				{Type: hostname, Value: addressesTestTunnelHostname, Routability: "example.com/CorpWan"},
			},
			wantAccepted: metav1.ConditionTrue, acceptedReason: gatewayv1.GatewayReasonAccepted,
			wantProgrammed: metav1.ConditionFalse, programReason: gatewayv1.GatewayReasonAddressNotAssigned,
			wantAssigned: metav1.ConditionFalse, assignedReason: gatewayv1.GatewayReasonAddressesNotAssigned,
		},
		{
			name:         "a hostname requesting the default routability",
			addresses:    []gatewayv1.GatewaySpecAddress{{Type: hostname, Routability: gatewayv1.GatewayAddressRoutabilityDefault}},
			wantAccepted: metav1.ConditionTrue, acceptedReason: gatewayv1.GatewayReasonAccepted,
			wantProgrammed: metav1.ConditionTrue, programReason: gatewayv1.GatewayReasonProgrammed,
			wantAssigned: metav1.ConditionTrue, assignedReason: gatewayv1.GatewayReasonAddressesAssigned,
		},
		{
			name: "another hostname and an unservable routability",
			addresses: []gatewayv1.GatewaySpecAddress{
				{Type: hostname, Value: "gateway.example.com"},
				{Type: hostname, Routability: gatewayv1.GatewayAddressRoutabilityCluster},
			},
			wantAccepted: metav1.ConditionTrue, acceptedReason: gatewayv1.GatewayReasonAccepted,
			wantProgrammed: metav1.ConditionFalse, programReason: gatewayv1.GatewayReasonAddressNotUsable,
			wantAssigned: metav1.ConditionFalse, assignedReason: gatewayv1.GatewayReasonAddressesNotAssigned,
		},
		{
			name:         "two entries the tunnel hostname could serve",
			addresses:    []gatewayv1.GatewaySpecAddress{{Type: hostname}, {Type: hostname}},
			wantAccepted: metav1.ConditionTrue, acceptedReason: gatewayv1.GatewayReasonAccepted,
			wantProgrammed: metav1.ConditionTrue, programReason: gatewayv1.GatewayReasonProgrammed,
			wantAssigned: metav1.ConditionFalse, assignedReason: gatewayv1.GatewayReasonAddressesPartiallyAssigned,
		},
		{
			name: "one entry served and one not",
			addresses: []gatewayv1.GatewaySpecAddress{
				{Type: hostname}, {Type: hostname, Value: "gateway.example.com"},
			},
			wantAccepted: metav1.ConditionTrue, acceptedReason: gatewayv1.GatewayReasonAccepted,
			wantProgrammed: metav1.ConditionTrue, programReason: gatewayv1.GatewayReasonProgrammed,
			wantAssigned: metav1.ConditionFalse, assignedReason: gatewayv1.GatewayReasonAddressesPartiallyAssigned,
		},
		{
			name:         "an IP address",
			addresses:    []gatewayv1.GatewaySpecAddress{{Type: new(gatewayv1.IPAddressType), Value: "192.0.2.1"}},
			wantAccepted: metav1.ConditionFalse, acceptedReason: gatewayv1.GatewayReasonUnsupportedAddress,
			wantProgrammed: metav1.ConditionFalse, programReason: gatewayv1.GatewayReasonInvalid,
			wantAssigned: metav1.ConditionFalse, assignedReason: gatewayv1.GatewayReasonAddressesNotAssigned,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			updated := reconcileAddressGateway(t, tt.addresses...)

			accepted := requireGatewayCondition(t, &updated, gatewayv1.GatewayConditionAccepted)
			assert.Equal(t, tt.wantAccepted, accepted.Status)
			assert.Equal(t, string(tt.acceptedReason), accepted.Reason)

			programmed := requireGatewayCondition(t, &updated, gatewayv1.GatewayConditionProgrammed)
			assert.Equal(t, tt.wantProgrammed, programmed.Status)
			assert.Equal(t, string(tt.programReason), programmed.Reason)

			assigned := requireGatewayCondition(t, &updated, gatewayv1.GatewayConditionAddressesAssigned)
			assert.Equal(t, tt.wantAssigned, assigned.Status)
			assert.Equal(t, string(tt.assignedReason), assigned.Reason)
			assert.Equal(t, updated.Generation, assigned.ObservedGeneration)
		})
	}
}

// TestGatewayStatus_UnusableHostnameIsPrescriptive pins the AddressNotUsable
// message: it names the requested hostname and the one the Gateway is served
// at, and the Gateway keeps advertising the tunnel hostname it still serves.
func TestGatewayStatus_UnusableHostnameIsPrescriptive(t *testing.T) {
	t.Parallel()

	updated := reconcileAddressGateway(t,
		gatewayv1.GatewaySpecAddress{Type: new(gatewayv1.HostnameAddressType), Value: "gateway.example.com"})

	programmed := requireGatewayCondition(t, &updated, gatewayv1.GatewayConditionProgrammed)
	assert.Contains(t, programmed.Message, "gateway.example.com")
	assert.Contains(t, programmed.Message, addressesTestTunnelHostname)

	require.Len(t, updated.Status.Addresses, 1)
	assert.Equal(t, addressesTestTunnelHostname, updated.Status.Addresses[0].Value)
}

// TestGatewayStatus_UnservableRoutabilityIsPrescriptive pins the message for
// an entry whose routability the tunnel cannot provide: it names the entry and
// the address the Gateway is served at.
func TestGatewayStatus_UnservableRoutabilityIsPrescriptive(t *testing.T) {
	t.Parallel()

	updated := reconcileAddressGateway(t, gatewayv1.GatewaySpecAddress{
		Type: new(gatewayv1.HostnameAddressType), Routability: gatewayv1.GatewayAddressRoutabilityCluster,
	})

	programmed := requireGatewayCondition(t, &updated, gatewayv1.GatewayConditionProgrammed)
	assert.Contains(t, programmed.Message, `routability "Cluster"`)
	assert.Contains(t, programmed.Message, addressesTestTunnelHostname)
}

// TestGatewayStatus_PartialAssignmentNamesUnservedEntries pins that a partly
// served spec.addresses reports which entries were left out.
func TestGatewayStatus_PartialAssignmentNamesUnservedEntries(t *testing.T) {
	t.Parallel()

	hostname := new(gatewayv1.HostnameAddressType)
	updated := reconcileAddressGateway(t,
		gatewayv1.GatewaySpecAddress{Type: hostname},
		gatewayv1.GatewaySpecAddress{Type: hostname, Value: "gateway.example.com"})

	assigned := requireGatewayCondition(t, &updated, gatewayv1.GatewayConditionAddressesAssigned)
	assert.Contains(t, assigned.Message, "gateway.example.com")

	require.Len(t, updated.Status.Addresses, 1)
	assert.Equal(t, addressesTestTunnelHostname, updated.Status.Addresses[0].Value)
}

// TestGatewayStatusStale_AddressesAssigned pins that AddressesAssigned is one
// of the conditions whose newer generation stops an older reconcile's write.
func TestGatewayStatusStale_AddressesAssigned(t *testing.T) {
	t.Parallel()

	gateway := &gatewayv1.Gateway{Status: gatewayv1.GatewayStatus{Conditions: []metav1.Condition{{
		Type: string(gatewayv1.GatewayConditionAddressesAssigned), ObservedGeneration: 2,
	}}}}

	assert.True(t, gatewayStatusStale(1, gateway))
}

// TestGatewayStatus_RepeatedEntryRemedy pins that a repeated entry is told to
// ask for the tunnel hostname once: the tunnel has one address to give.
func TestGatewayStatus_RepeatedEntryRemedy(t *testing.T) {
	t.Parallel()

	hostname := new(gatewayv1.HostnameAddressType)
	updated := reconcileAddressGateway(t, gatewayv1.GatewaySpecAddress{Type: hostname}, gatewayv1.GatewaySpecAddress{Type: hostname})

	assigned := requireGatewayCondition(t, &updated, gatewayv1.GatewayConditionAddressesAssigned)
	assert.Contains(t, assigned.Message, "once")
}

// TestGatewayStatus_InvalidListenersWithListenerSetKeepAddresses pins the one
// Accepted=False Gateway that still serves: its own listeners are invalid but
// an attached ListenerSet's entries are served as its listeners, so its
// addresses are judged as on any served Gateway.
func TestGatewayStatus_InvalidListenersWithListenerSetKeepAddresses(t *testing.T) {
	t.Parallel()

	fromSame := gatewayv1.NamespacesFromSame
	host := gatewayv1.Hostname("ok.example.com")

	objects := perGatewayStatusFixtures(t)
	for _, obj := range objects {
		if gateway, ok := obj.(*gatewayv1.Gateway); ok {
			gateway.Generation = 1
			gateway.Spec.Infrastructure = nil
			gateway.Spec.Listeners = []gatewayv1.Listener{{Name: "tcp", Port: 9000, Protocol: gatewayv1.TCPProtocolType}}
			gateway.Spec.AllowedListeners = &gatewayv1.AllowedListeners{
				Namespaces: &gatewayv1.ListenerNamespaces{From: &fromSame},
			}
		}
	}

	objects = append(objects, &gatewayv1.ListenerSet{
		ObjectMeta: metav1.ObjectMeta{Name: "ls", Namespace: "default", Generation: 1},
		Spec: gatewayv1.ListenerSetSpec{
			ParentRef: gatewayv1.ParentGatewayReference{Name: "pg-gateway"},
			Listeners: []gatewayv1.ListenerEntry{
				{Name: "http", Port: 80, Protocol: gatewayv1.HTTPProtocolType, Hostname: &host},
			},
		},
	})

	updated := reconcilePGGateway(t, setupGatewayFakeClient(objects...))

	accepted := requireGatewayCondition(t, &updated, gatewayv1.GatewayConditionAccepted)
	require.Equal(t, metav1.ConditionFalse, accepted.Status)
	require.NotNil(t, updated.Status.AttachedListenerSets)
	require.Equal(t, int32(1), *updated.Status.AttachedListenerSets)

	assigned := requireGatewayCondition(t, &updated, gatewayv1.GatewayConditionAddressesAssigned)
	assert.Equal(t, metav1.ConditionTrue, assigned.Status)
}
