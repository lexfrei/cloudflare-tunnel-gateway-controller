package routebinding

import (
	"cmp"
	"context"
	"fmt"
	"strings"

	"github.com/cockroachdb/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/logging"
)

const (
	defaultRejectionMessage = "Route not accepted"
	routeAcceptedMessage    = "Route accepted"
)

// RouteInfo contains information about a route for binding validation.
type RouteInfo struct {
	Name        string
	Namespace   string
	Hostnames   []gatewayv1.Hostname
	Kind        gatewayv1.Kind
	SectionName *gatewayv1.SectionName
	Port        *gatewayv1.PortNumber
}

// BindingResult represents the result of route-to-listener binding validation.
type BindingResult struct {
	Accepted bool
	// Incomplete is set when an entry the route might also bind to could not
	// be evaluated, so MatchedListeners may be missing it and the binding has
	// to be evaluated again.
	Incomplete       bool
	Reason           gatewayv1.RouteConditionReason
	Message          string
	MatchedListeners []gatewayv1.SectionName
	// RefusedListeners names the listeners that select the route but refuse
	// it for their pre-routing filters or for a hostname the
	// hostname-ownership policy does not allow. The route is not served through
	// them, but it is attached to them for AttachedRoutes, which follows
	// allowedRoutes and parentRefs whatever the listener's status.
	RefusedListeners []gatewayv1.SectionName
	// NeedExclusiveTunnel names the refused listeners whose filters the proxy
	// could run, refused only because their Gateway is not alone on its
	// tunnel.
	NeedExclusiveTunnel []gatewayv1.SectionName
}

// ValidateBinding validates whether a route can bind to a gateway's listeners.
// It returns a BindingResult indicating acceptance status, reason, and matched listeners.
// The error reports that no listener admits the route while one could not be
// evaluated, such as one whose namespace selector needs a namespace that cannot
// be read. When another listener admits the route, the result is Incomplete
// instead. A Gateway that RequestsFrontendValidation, or requests an
// UnsupportedAddressType, admits no route.
func (v *Validator) ValidateBinding(
	ctx context.Context,
	gateway *gatewayv1.Gateway,
	route *RouteInfo,
) (BindingResult, error) {
	if message, refused := GatewayRefused(gateway); refused {
		return BindingResult{
			Reason:  gatewayv1.RouteReasonNoMatchingParent,
			Message: message,
		}, nil
	}

	listeners := gateway.Spec.Listeners

	outcome, err := findMatchingEntries(
		"listener",
		len(listeners),
		func(i int) (gatewayv1.SectionName, gatewayv1.PortNumber) {
			return listeners[i].Name, listeners[i].Port
		},
		func(i int) (gatewayv1.RouteConditionReason, error) {
			return v.listenerAcceptsRoute(ctx, &listeners[i], gateway, route)
		},
		route.SectionName,
		route.Port,
	)
	v.logUnevaluatedListeners(ctx, route, "Gateway "+gateway.Namespace+"/"+gateway.Name, outcome.detail)

	if err != nil && len(outcome.matched) == 0 {
		return BindingResult{}, err
	}

	result := makeBindingResult(&outcome)
	result.Incomplete = err != nil

	return result, nil
}

// logUnevaluatedListeners logs the errors of listeners that could not be
// evaluated. They quote the Gateway's spec, which the route's authors may not
// be allowed to read, so they go to the controller log and not to route status.
func (v *Validator) logUnevaluatedListeners(ctx context.Context, route *RouteInfo, parent, detail string) {
	if detail == "" {
		return
	}

	name := route.Namespace + "/" + route.Name
	key := fmt.Sprintf("%s %s %s", route.Kind, name, parent)

	logging.FromContext(ctx).Log(ctx, v.repeats.Level(key, detail, v.unevaluatedLevel),
		"listeners could not be evaluated for a route", "route", name, "parent", parent, "detail", detail)
}

// entryMatch is what findMatchingEntries found. invalid names the entries
// that refused the route and why, for the status message, without their
// errors; logged collects the errors for the log and detail joins them.
type entryMatch struct {
	matched       []gatewayv1.SectionName
	refused       []gatewayv1.SectionName
	needExclusive []gatewayv1.SectionName
	reason        gatewayv1.RouteConditionReason
	invalid       []string
	logged        []string
	detail        string
}

// decidedRefusal reports an entry error that is a property of the entry
// itself, so the entry refuses the route instead of staying undecided.
func decidedRefusal(err error) bool {
	return errors.Is(err, errInvalidSelector) || errors.Is(err, errListenerFilters) ||
		errors.Is(err, errListenerFiltersNeedExclusiveTunnel) || errors.Is(err, errListenerHostnameNotPermitted)
}

// refuse records an entry that refused the route for a property of its own.
// A filters or hostname refusal is not logged: the listener's own status
// reports it.
func (m *entryMatch) refuse(entryKind string, name gatewayv1.SectionName, err error) {
	m.invalid = append(m.invalid, fmt.Sprintf("%s %q %s", entryKind, name, refusalPhrase(err)))

	if errors.Is(err, errListenerFiltersNeedExclusiveTunnel) {
		m.needExclusive = append(m.needExclusive, name)
	}

	if errors.Is(err, errListenerFilters) || errors.Is(err, errListenerFiltersNeedExclusiveTunnel) ||
		errors.Is(err, errListenerHostnameNotPermitted) {
		m.refused = append(m.refused, name)

		return
	}

	m.logged = append(m.logged, fmt.Sprintf("%s %q: %v", entryKind, name, err))
}

// makeBindingResult turns an entryMatch into a public BindingResult, applying
// the standard Accepted=True/Reason=Accepted treatment when at least one
// entry matched.
func makeBindingResult(outcome *entryMatch) BindingResult {
	if len(outcome.matched) == 0 {
		var message strings.Builder

		message.WriteString(getReasonMessage(outcome.reason))

		for _, name := range outcome.invalid {
			message.WriteString("; " + name)
		}

		return BindingResult{
			Accepted:            false,
			Reason:              outcome.reason,
			Message:             message.String(),
			RefusedListeners:    outcome.refused,
			NeedExclusiveTunnel: outcome.needExclusive,
		}
	}

	return BindingResult{
		Accepted:            true,
		Reason:              gatewayv1.RouteReasonAccepted,
		Message:             routeAcceptedMessage,
		MatchedListeners:    outcome.matched,
		RefusedListeners:    outcome.refused,
		NeedExclusiveTunnel: outcome.needExclusive,
	}
}

// findMatchingEntries is the shared section/port match + accept iteration used
// by both Gateway listener binding and ListenerSet entry binding. The accept
// callback returns the per-entry route condition reason; entries with reason
// == Accepted are collected into the matched-section list. When no entry
// matches, the last observed non-accepted reason is the rejection reason, and
// NoMatchingParent is reserved for a sectionName or port that no entry has.
//
// An entry with an unparseable namespace selector admits nothing. Its error
// is returned in detail, and, when no entry matched, its name and cause in
// invalid. An entry that would admit the route but for its pre-routing
// filters or a hostname the policy does not allow is refused the same way,
// without a log entry, and is also listed in refused. Neither stops the
// loop: a sibling entry may still admit the route.
// Any other evaluation error, such as a failed namespace read, leaves that
// entry undecided: it is added to detail, the loop goes on, and the first
// such error is returned with whatever the other entries matched.
func findMatchingEntries(
	entryKind string,
	count int,
	nameAndPort func(int) (gatewayv1.SectionName, gatewayv1.PortNumber),
	accept func(int) (gatewayv1.RouteConditionReason, error),
	routeSectionName *gatewayv1.SectionName,
	routePort *gatewayv1.PortNumber,
) (entryMatch, error) {
	if count == 0 {
		return entryMatch{reason: gatewayv1.RouteReasonNoMatchingParent}, nil
	}

	var (
		outcome             entryMatch
		lastRejectionReason gatewayv1.RouteConditionReason
		readErr             error
	)

	for i := range count {
		name, port := nameAndPort(i)

		if (routeSectionName != nil && *routeSectionName != name) || (routePort != nil && *routePort != port) {
			continue
		}

		reason, err := accept(i)
		if err != nil && !decidedRefusal(err) {
			err = fmt.Errorf("%s %q: %w", entryKind, name, err)
			outcome.logged = append(outcome.logged, err.Error())

			if readErr == nil {
				readErr = err
			}

			continue
		}

		if err != nil {
			reason = gatewayv1.RouteReasonNotAllowedByListeners

			outcome.refuse(entryKind, name, err)
		}

		if reason == gatewayv1.RouteReasonAccepted {
			outcome.matched = append(outcome.matched, name)
		} else {
			lastRejectionReason = reason
		}
	}

	outcome.detail = strings.Join(outcome.logged, "; ")

	if len(outcome.matched) > 0 {
		return outcome, readErr
	}

	outcome.reason = cmp.Or(lastRejectionReason, gatewayv1.RouteReasonNoMatchingParent)

	return outcome, readErr
}

// listenerAcceptsRoute checks if a single listener accepts the route.
// Returns RouteReasonAccepted if accepted, or rejection reason otherwise.
func (v *Validator) listenerAcceptsRoute(
	ctx context.Context,
	listener *gatewayv1.Listener,
	gateway *gatewayv1.Gateway,
	route *RouteInfo,
) (gatewayv1.RouteConditionReason, error) {
	filters := listenerFilterRule{exclusive: v.filteredListenerMayRun(gateway, listener.Name)}

	return v.evaluateListenerBinding(
		ctx, listener.Hostname, listener.AllowedRoutes, listener.Protocol, listener.Filters, filters,
		gateway.Namespace, route,
	)
}

// filteredListenerMayRun decides whether a Gateway listener's servable filters
// let it admit routes: by the tunnel claims when the validator has them, by
// the Gateway's status otherwise.
func (v *Validator) filteredListenerMayRun(gateway *gatewayv1.Gateway, name gatewayv1.SectionName) bool {
	if v != nil && v.claims != nil {
		return (*v.claims)[gateway.Namespace+"/"+gateway.Name]
	}

	return FilteredListenerAccepted(gateway, name)
}

// FilteredListenerAccepted reports whether the Gateway's current status accepts
// the named listener: Accepted=True observed at the Gateway's generation. The
// Gateway reconciler writes that verdict from the tunnel claims, and the
// passes that only report status (attachedRoutes, ListenerSets) read it here.
// A status not yet written for this generation accepts nothing. Tunnel claims
// decide serving; status reports it.
func FilteredListenerAccepted(gateway *gatewayv1.Gateway, name gatewayv1.SectionName) bool {
	for idx := range gateway.Status.Listeners {
		status := &gateway.Status.Listeners[idx]
		if status.Name != name {
			continue
		}

		for _, condition := range status.Conditions {
			if condition.Type == string(gatewayv1.ListenerConditionAccepted) {
				return condition.Status == metav1.ConditionTrue && condition.ObservedGeneration == gateway.Generation
			}
		}
	}

	return false
}

// listenerFilterRule says when a listener's pre-routing filters may run: never
// on a ListenerSet entry, and on a Gateway listener only when its Gateway is
// alone on its tunnel, by the tunnel claims on the serving path and by the
// Gateway's status elsewhere.
type listenerFilterRule struct {
	entry     bool
	exclusive bool
}

// check returns the refusal for filters under the rule, or nil when the
// listener may run them.
func (rule listenerFilterRule) check(filters *gatewayv1.ListenerFilters) error {
	switch {
	case !ListenerFiltersSet(filters):
		return nil
	case rule.entry || UnsupportedListenerFilter(filters) != "":
		return errListenerFilters
	case !rule.exclusive:
		return errListenerFiltersNeedExclusiveTunnel
	default:
		return nil
	}
}

// evaluateListenerBinding is the shared listener-vs-route check used by both
// Gateway listeners and ListenerSet entries. The two carry different concrete
// types (Listener vs ListenerEntry) but only the same set of fields matter
// for binding: hostname, allowedRoutes, protocol, and filters.
func (v *Validator) evaluateListenerBinding(
	ctx context.Context,
	listenerHostname *gatewayv1.Hostname,
	allowedRoutes *gatewayv1.AllowedRoutes,
	protocol gatewayv1.ProtocolType,
	filters *gatewayv1.ListenerFilters,
	filterRule listenerFilterRule,
	parentNamespace string,
	route *RouteInfo,
) (gatewayv1.RouteConditionReason, error) {
	if !HostnamesIntersect(listenerHostname, route.Hostnames) {
		return gatewayv1.RouteReasonNoMatchingListenerHostname, nil
	}

	allowed, err := v.IsNamespaceAllowed(ctx, allowedRoutes, parentNamespace, route.Namespace)
	if err != nil {
		return "", err
	}

	if !allowed {
		return gatewayv1.RouteReasonNotAllowedByListeners, nil
	}

	if !IsRouteKindAllowed(allowedRoutes, protocol, route.Kind) {
		return gatewayv1.RouteReasonNotAllowedByListeners, nil
	}

	// Checked last: only a route the listener selects is attached to it and
	// refused. The hostname comes before the filters so that a listener the
	// policy does not allow is always reported, and handled, as such.
	verdict, err := v.ListenerHostnameVerdict(ctx, parentNamespace, listenerHostname)
	if err != nil {
		return "", err
	}

	if !verdict.Allowed {
		return "", errListenerHostnameNotPermitted
	}

	err = filterRule.check(filters)
	if err != nil {
		return "", err
	}

	return gatewayv1.RouteReasonAccepted, nil
}

// refusalPhrase says why a listener refused every route, for route status.
// It names the cause and never quotes the listener's spec.
func refusalPhrase(err error) string {
	if errors.Is(err, errListenerFilters) {
		return "sets pre-routing filters, which this controller does not support"
	}

	if errors.Is(err, errListenerFiltersNeedExclusiveTunnel) {
		return "sets pre-routing filters, which run only on a Gateway alone on a dedicated tunnel"
	}

	if errors.Is(err, errListenerHostnameNotPermitted) {
		return "has a hostname outside its namespace's allowed hostname suffix"
	}

	return "has an invalid allowedRoutes selector"
}

// getReasonMessage returns a human-readable message for a route condition reason.
func getReasonMessage(reason gatewayv1.RouteConditionReason) string {
	switch reason {
	case gatewayv1.RouteReasonNoMatchingListenerHostname:
		return "No listener hostname matches route hostnames"
	case gatewayv1.RouteReasonNotAllowedByListeners:
		return "Route not allowed by listener allowedRoutes policy"
	case gatewayv1.RouteReasonNoMatchingParent:
		return "No matching listener found"
	case gatewayv1.RouteReasonAccepted,
		gatewayv1.RouteReasonPending,
		gatewayv1.RouteReasonUnsupportedValue,
		gatewayv1.RouteReasonIncompatibleFilters,
		gatewayv1.RouteReasonResolvedRefs,
		gatewayv1.RouteReasonRefNotPermitted,
		gatewayv1.RouteReasonInvalidKind,
		gatewayv1.RouteReasonBackendNotFound,
		gatewayv1.RouteReasonUnsupportedProtocol:
		return defaultRejectionMessage
	}

	return defaultRejectionMessage
}
