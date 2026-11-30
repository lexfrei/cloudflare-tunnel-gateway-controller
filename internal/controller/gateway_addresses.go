package controller

import (
	"fmt"
	"strings"

	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

// specAddressAssignment is how a Gateway's spec.addresses fare against the one
// address a tunnel has: its cfargotunnel.com hostname, with the default
// routability. Only Hostname entries are judged here; any other type refuses
// the Gateway before its status is written.
type specAddressAssignment struct {
	requested int
	// unserved describes each entry the tunnel cannot serve.
	unserved []string
	// wrongValue reports that an unserved entry names another hostname.
	wrongValue bool
}

func assignSpecAddresses(gateway *gatewayv1.Gateway, tunnelHostname string) specAddressAssignment {
	assignment := specAddressAssignment{requested: len(gateway.Spec.Addresses)}

	for _, address := range gateway.Spec.Addresses {
		// An empty value asks the implementation to assign one, and the tunnel
		// hostname is what it assigns.
		if address.Value != "" && address.Value != tunnelHostname {
			assignment.wrongValue = true
			assignment.unserved = append(assignment.unserved, fmt.Sprintf("hostname %q", address.Value))

			continue
		}

		// GEP-5093 (gateway-api v1.7.0, "Spec Semantics"): an implementation
		// MUST NOT satisfy a Cluster or prefixed entry with an address of a
		// different routability, and the tunnel hostname resolves to the
		// Cloudflare edge, which is neither.
		if address.Routability != gatewayv1.GatewayAddressRoutabilityDefault {
			assignment.unserved = append(assignment.unserved,
				fmt.Sprintf("a hostname with routability %q", address.Routability))
		}
	}

	return assignment
}

func (a specAddressAssignment) noneServed() bool {
	return a.requested > 0 && len(a.unserved) == a.requested
}

// programmedReason is AddressNotUsable when a requested hostname cannot be
// used, and AddressNotAssigned, GEP-5093's reason, when only routability is.
func (a specAddressAssignment) programmedReason() string {
	if a.wrongValue {
		return string(gatewayv1.GatewayReasonAddressNotUsable)
	}

	return string(gatewayv1.GatewayReasonAddressNotAssigned)
}

func (a specAddressAssignment) unservedMessage(tunnelHostname string) string {
	return truncateMessage(fmt.Sprintf("spec.addresses requests %s, but this Gateway is reachable only at %s "+
		"with the default routability; request that hostname without a routability, or leave both empty",
		strings.Join(a.unserved, ", "), tunnelHostname))
}
