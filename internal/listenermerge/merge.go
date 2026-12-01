// Package listenermerge produces the precedence-ordered, conflict-annotated
// merged view of a Gateway's own listeners plus the ListenerSets that have
// been authorised to attach to it.
//
// The view is the central data structure that the controller uses to:
//
//   - Set per-listener status conditions on Gateway.status.listeners and
//     ListenerSet.status.listeners (Accepted / Programmed / Conflicted).
//   - Compute Gateway.status.attachedListenerSets.
//   - Decide route-binding eligibility (a route bound to a conflicted listener
//     is rejected with NoMatchingListener).
//
// Precedence (per Gateway API spec §ListenerSet):
//
//  1. Gateway's own listeners.
//  2. ListenerSets ordered by creationTimestamp ascending (oldest first).
//  3. ListenerSets ordered alphabetically by "{namespace}/{name}" when the
//     timestamps tie.
//
// Conflict detection within the merged view:
//
//   - Hostname conflict: two listeners share the same (port, hostname) tuple.
//   - Protocol conflict: two listeners share the same port but disagree on
//     protocol.
//
// A ListenerSet entry that conflicts loses to the higher-precedence listener
// and is annotated with ConflictReason. Two of the Gateway's own listeners have
// no precedence between them: the spec says an implementation MUST NOT pick
// one conflicting Listener as the winner, so both are annotated. A Gateway
// listener whose protocol this controller does not serve takes no part in
// conflict detection: the spec says it SHOULD NOT be accepted and exempts it
// from the conflict rule, so it neither claims its port nor refuses another
// listener there. A ListenerSet entry with such a protocol still loses to an
// earlier claimant, but claims nothing either.
package listenermerge

import (
	"cmp"
	"slices"

	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/routebinding"
)

// ParentKind tags a merged listener with the kind of resource it originated
// from.
type ParentKind string

const (
	// ParentKindGateway means the listener is declared on the parent Gateway.
	ParentKindGateway ParentKind = "Gateway"
	// ParentKindListenerSet means the listener is declared on a ListenerSet
	// attached to the parent Gateway.
	ParentKindListenerSet ParentKind = "ListenerSet"
)

// MergedListener is one entry in the merged view.
type MergedListener struct {
	// ParentKind indicates whether this entry came from the Gateway or a
	// ListenerSet.
	ParentKind ParentKind

	// ListenerSet is non-nil when ParentKind == ParentKindListenerSet.
	ListenerSet *gatewayv1.ListenerSet

	// Index is the position of this listener within its parent resource's
	// spec.listeners slice.
	Index int

	// Name, Port, Protocol, Hostname, AllowedRoutes are copied from the source
	// listener for convenient read access without re-indexing the parent.
	Name          gatewayv1.SectionName
	Port          gatewayv1.PortNumber
	Protocol      gatewayv1.ProtocolType
	Hostname      *gatewayv1.Hostname
	AllowedRoutes *gatewayv1.AllowedRoutes

	// ConflictReason is empty when the listener is conflict-free. When set, it
	// carries the Gateway API condition reason (HostnameConflict /
	// ProtocolConflict) that explains why this listener is rejected.
	ConflictReason gatewayv1.ListenerConditionReason

	// ConflictMessage is a human-readable description, suitable for the
	// "message" field of the matching status condition. Empty when
	// ConflictReason is empty.
	ConflictMessage string

	// OverlappingTLS reports an HTTPS listener whose hostname can match a host
	// another HTTPS listener on the same port in the view matches.
	OverlappingTLS bool
}

// MergeResult is the output of Merge.
type MergeResult struct {
	// Listeners is the precedence-ordered, conflict-annotated merged view.
	Listeners []MergedListener
}

// Merge produces the merged listener view. listenerSets MAY be passed in any
// order; Merge sorts them per Gateway API precedence rules before walking
// them.
//
// The caller is responsible for restricting listenerSets to those that pass
// the parent Gateway's spec.allowedListeners filter — Merge does not enforce
// that filter itself. ListenerSets that fail the filter still carry status
// (Accepted=False / NotAllowed), but they don't contribute listeners to the
// merged view.
func Merge(gateway *gatewayv1.Gateway, listenerSets []*gatewayv1.ListenerSet) *MergeResult {
	return MergeRefusing(gateway, listenerSets, nil)
}

// MergeRefusing is Merge where refused, when not nil, names listeners refused
// for a property of their own, such as a hostname the hostname-ownership
// policy does not allow. A refused listener is treated like one whose
// protocol is not served: a Gateway listener takes no part in conflict
// detection, and a ListenerSet entry still loses to an earlier claimant but
// claims nothing.
func MergeRefusing(
	gateway *gatewayv1.Gateway,
	listenerSets []*gatewayv1.ListenerSet,
	refused func(*MergedListener) bool,
) *MergeResult {
	sorted := sortListenerSets(listenerSets)

	merged := make([]MergedListener, 0, estimateCapacity(gateway, sorted))
	merged = appendGatewayListeners(merged, gateway)

	for _, ls := range sorted {
		merged = appendListenerSetEntries(merged, ls)
	}

	claims := func(listener *MergedListener) bool {
		return ServableProtocol(listener.Protocol) && (refused == nil || !refused(listener))
	}

	annotateConflicts(merged, claims)
	annotateOverlappingTLS(merged)

	return &MergeResult{Listeners: merged}
}

func appendGatewayListeners(out []MergedListener, gateway *gatewayv1.Gateway) []MergedListener {
	if gateway == nil {
		return out
	}

	for i := range gateway.Spec.Listeners {
		listener := &gateway.Spec.Listeners[i]
		out = append(out, MergedListener{
			ParentKind:    ParentKindGateway,
			Index:         i,
			Name:          listener.Name,
			Port:          listener.Port,
			Protocol:      listener.Protocol,
			Hostname:      listener.Hostname,
			AllowedRoutes: listener.AllowedRoutes,
		})
	}

	return out
}

func appendListenerSetEntries(out []MergedListener, ls *gatewayv1.ListenerSet) []MergedListener {
	for i := range ls.Spec.Listeners {
		entry := &ls.Spec.Listeners[i]
		out = append(out, MergedListener{
			ParentKind:    ParentKindListenerSet,
			ListenerSet:   ls,
			Index:         i,
			Name:          entry.Name,
			Port:          entry.Port,
			Protocol:      entry.Protocol,
			Hostname:      entry.Hostname,
			AllowedRoutes: entry.AllowedRoutes,
		})
	}

	return out
}

func estimateCapacity(gateway *gatewayv1.Gateway, sets []*gatewayv1.ListenerSet) int {
	total := 0

	if gateway != nil {
		total += len(gateway.Spec.Listeners)
	}

	for _, ls := range sets {
		total += len(ls.Spec.Listeners)
	}

	return total
}

func sortListenerSets(in []*gatewayv1.ListenerSet) []*gatewayv1.ListenerSet {
	out := make([]*gatewayv1.ListenerSet, len(in))
	copy(out, in)

	slices.SortStableFunc(out, func(left, right *gatewayv1.ListenerSet) int {
		if c := left.CreationTimestamp.Compare(right.CreationTimestamp.Time); c != 0 {
			return c
		}

		if c := cmp.Compare(left.Namespace, right.Namespace); c != 0 {
			return c
		}

		return cmp.Compare(left.Name, right.Name)
	})

	return out
}

// annotateConflicts walks the merged view in precedence order and marks each
// listener with a conflict reason if an earlier listener has already claimed
// the same (port, hostname) tuple (HostnameConflict) or used a different
// protocol on the same port (ProtocolConflict).
//
// claims reports whether a listener may claim its port and hostname; one that
// may not is handled as described on MergeRefusing.
func annotateConflicts(merged []MergedListener, claims func(*MergedListener) bool) {
	// Protocols claimed on each port, each with its first claimant (index into
	// merged). The Gateway's own listeners all claim theirs up front: they
	// precede every ListenerSet entry, and no conflict among them has a winner,
	// so an entry is checked against every protocol the Gateway uses there.
	protoClaims := make(map[gatewayv1.PortNumber]map[gatewayv1.ProtocolType]int)
	claimProtocol := func(i int) {
		port := merged[i].Port
		if protoClaims[port] == nil {
			protoClaims[port] = make(map[gatewayv1.ProtocolType]int)
		}

		if _, ok := protoClaims[port][merged[i].Protocol]; !ok {
			protoClaims[port][merged[i].Protocol] = i
		}
	}

	for i := range merged {
		if merged[i].ParentKind == ParentKindGateway && claims(&merged[i]) {
			claimProtocol(i)
		}
	}

	// First claimant of each (port, hostname) — used to detect HostnameConflict.
	hostnameOwner := make(map[hostnameKey]int)

	for i := range merged {
		entry := &merged[i]

		// A Gateway listener whose protocol is not served is refused as
		// unsupported. The spec exempts it from the conflict rule, so it claims
		// nothing and refuses nothing.
		if entry.ParentKind == ParentKindGateway && !claims(entry) {
			continue
		}

		// Protocol-conflict has precedence over hostname-conflict per spec.
		if owner, ok := otherProtocolClaim(protoClaims[entry.Port], entry.Protocol); ok {
			markConflict(merged, owner, i, gatewayv1.ListenerReasonProtocolConflict, "protocol")

			continue
		}

		key := hostnameKey{port: entry.Port, hostname: hostnameValue(entry.Hostname)}

		if owner, taken := hostnameOwner[key]; taken {
			markConflict(merged, owner, i, gatewayv1.ListenerReasonHostnameConflict, "hostname")

			continue
		}

		// An unservable ListenerSet entry is refused as unsupported, so it
		// must not make a later servable entry on its port lose.
		if !claims(entry) {
			continue
		}

		claimProtocol(i)
		hostnameOwner[key] = i
	}
}

// ServableProtocol reports whether this controller has a data plane for the
// listener protocol. Only HTTP and HTTPS carry HTTPRoute / GRPCRoute through
// the in-process proxy; TCP, TLS, UDP, and any unrecognised protocol have none
// (Cloudflare Tunnel is HTTP-focused and terminates TLS at the edge).
func ServableProtocol(protocol gatewayv1.ProtocolType) bool {
	switch protocol {
	case gatewayv1.HTTPProtocolType, gatewayv1.HTTPSProtocolType:
		return true
	case gatewayv1.TCPProtocolType, gatewayv1.TLSProtocolType, gatewayv1.UDPProtocolType:
		return false
	default:
		// Any unrecognised protocol (e.g. the conformance suite's INVALID) has
		// no data plane here either.
		return false
	}
}

// otherProtocolClaim returns a claimant of a protocol on the port other than
// protocol, if any. Which one does not matter: every Gateway-owned listener on
// a mixed port reaches this check itself, and an entry is refused either way.
func otherProtocolClaim(claims map[gatewayv1.ProtocolType]int, protocol gatewayv1.ProtocolType) (int, bool) {
	for claimed, index := range claims {
		if claimed != protocol {
			return index, true
		}
	}

	return 0, false
}

// markConflict annotates merged[loser], which clashes with the earlier
// claimant merged[owner]. When both are the Gateway's own listeners the owner
// is annotated too, because neither may win.
func markConflict(merged []MergedListener, owner, loser int, reason gatewayv1.ListenerConditionReason, field string) {
	if merged[owner].ParentKind == ParentKindGateway && merged[loser].ParentKind == ParentKindGateway {
		message := "Listener conflicts on " + field + " with another listener of this Gateway on the same port"

		merged[loser].ConflictReason, merged[loser].ConflictMessage = reason, message
		if merged[owner].ConflictReason == "" {
			merged[owner].ConflictReason, merged[owner].ConflictMessage = reason, message
		}

		return
	}

	merged[loser].ConflictReason = reason
	merged[loser].ConflictMessage = "Listener conflicts on " + field + " with a higher-precedence listener on the same port"
}

// annotateOverlappingTLS flags every HTTPS listener whose hostname overlaps
// another's on the same port (ListenerConditionOverlappingTLSConfig).
// Certificate overlap, the clause's MAY half, is not detected. A conflicted
// listener admits nothing, and a TLS listener is not served here, so neither
// carries TLS config that could overlap.
func annotateOverlappingTLS(merged []MergedListener) {
	for i := range merged {
		if !servesTLS(&merged[i]) {
			continue
		}

		for j := i + 1; j < len(merged); j++ {
			if servesTLS(&merged[j]) && merged[i].Port == merged[j].Port &&
				routebinding.HostnamesOverlap(hostnameValue(merged[i].Hostname), hostnameValue(merged[j].Hostname)) {
				merged[i].OverlappingTLS = true
				merged[j].OverlappingTLS = true
			}
		}
	}
}

func servesTLS(listener *MergedListener) bool {
	return listener.Protocol == gatewayv1.HTTPSProtocolType && listener.ConflictReason == ""
}

type hostnameKey struct {
	port     gatewayv1.PortNumber
	hostname string
}

func hostnameValue(h *gatewayv1.Hostname) string {
	if h == nil {
		return ""
	}

	return string(*h)
}
