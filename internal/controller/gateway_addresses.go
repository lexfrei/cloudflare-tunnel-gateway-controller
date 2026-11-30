package controller

import (
	"fmt"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

// specAddressAssignment is how a Gateway's spec.addresses fare against the one
// address a tunnel has: its cfargotunnel.com hostname, with the default
// routability.
type specAddressAssignment struct {
	requested int
	// unserved describes each entry the tunnel cannot serve.
	unserved []string
	// wrongValue reports that an unserved entry names another hostname.
	wrongValue bool
}

func assignSpecAddresses(gateway *gatewayv1.Gateway, tunnelHostname string) specAddressAssignment {
	assignment := specAddressAssignment{requested: len(gateway.Spec.Addresses)}
	served := false

	// Any type but Hostname refuses the Gateway before its status is written,
	// and a refused Gateway is NotAssigned without being judged here.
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

			continue
		}

		// GEP-5093 asks for one distinct status address per satisfied entry,
		// and the tunnel has one, so it satisfies only the first entry it fits.
		if served {
			assignment.unserved = append(assignment.unserved, "a repeated entry for "+tunnelHostname)

			continue
		}

		served = true
	}

	return assignment
}

// gatewayAddressesAssigned decides the AddressesAssigned condition for every
// write of the Gateway conditions. A refused Gateway has none assigned, even
// where it keeps its tunnel address: GEP-5093 (gateway-api v1.7.0, "Spec
// Semantics") does not let a retained address satisfy a spec entry.
func gatewayAddressesAssigned(
	gateway *gatewayv1.Gateway,
	refused bool,
	refusal, tunnelHostname string,
	now metav1.Time,
) *metav1.Condition {
	if refused {
		return new(addressesNotAssignedCondition(gateway.Generation, now, refusal))
	}

	return new(assignSpecAddresses(gateway, tunnelHostname).condition(gateway.Generation, now, tunnelHostname))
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
	return truncateMessage(fmt.Sprintf("spec.addresses requests %s, but this Gateway has one address, %s, "+
		"with the default routability; request that hostname once, without a routability, or with no value",
		strings.Join(a.unserved, ", "), tunnelHostname))
}

// condition is the Gateway's AddressesAssigned condition. Reasons are the
// vendored constants; GEP-5093 (gateway-api v1.7.0, "Full and Partially
// Accepted Address Entry Semantics") calls the True reason "Assigned", the
// API types "AddressesAssigned".
func (a specAddressAssignment) condition(generation int64, now metav1.Time, tunnelHostname string) metav1.Condition {
	switch {
	case a.noneServed():
		return addressesNotAssignedCondition(generation, now, a.unservedMessage(tunnelHostname))
	case len(a.unserved) > 0:
		return metav1.Condition{
			Type:               string(gatewayv1.GatewayConditionAddressesAssigned),
			Status:             metav1.ConditionFalse,
			ObservedGeneration: generation,
			LastTransitionTime: now,
			Reason:             string(gatewayv1.GatewayReasonAddressesPartiallyAssigned),
			Message:            a.unservedMessage(tunnelHostname),
		}
	default:
		return metav1.Condition{
			Type:               string(gatewayv1.GatewayConditionAddressesAssigned),
			Status:             metav1.ConditionTrue,
			ObservedGeneration: generation,
			LastTransitionTime: now,
			Reason:             string(gatewayv1.GatewayReasonAddressesAssigned),
			Message:            "Gateway is reachable at " + tunnelHostname,
		}
	}
}

func addressesNotAssignedCondition(generation int64, now metav1.Time, message string) metav1.Condition {
	return metav1.Condition{
		Type:               string(gatewayv1.GatewayConditionAddressesAssigned),
		Status:             metav1.ConditionFalse,
		ObservedGeneration: generation,
		LastTransitionTime: now,
		Reason:             string(gatewayv1.GatewayReasonAddressesNotAssigned),
		Message:            message,
	}
}
