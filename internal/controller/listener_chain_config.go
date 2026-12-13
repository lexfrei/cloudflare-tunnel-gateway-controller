package controller

import (
	"context"
	"net/http"
	"slices"
	"strings"

	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/logging"
	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/proxy"
	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/routebinding"
)

// listenerFilterPlan is what one data plane's config build needs to know
// about listener filters. chainGateway is the plane's Gateway when it is
// alone on its tunnel: only its accepted filtered listeners get chains.
type listenerFilterPlan struct {
	chainGateway *gatewayv1.Gateway
	// sealed are the routes this plane answers 500 for; see sealedRoute.
	sealed []sealedRoute
	// exclusive is the tunnel claims' verdict per Gateway. Every binding on
	// the serving path decides filtered listeners by it, never by status.
	exclusive map[string]bool
}

type listenerFilterPlanKey struct{}

func withListenerFilterPlan(ctx context.Context, plan *listenerFilterPlan) context.Context {
	return context.WithValue(ctx, listenerFilterPlanKey{}, plan)
}

// servingValidator makes v decide filtered listeners by the tunnel claims of
// ctx's plan; without a plan no Gateway counts as alone on its tunnel.
func servingValidator(ctx context.Context, v *routebinding.Validator) *routebinding.Validator {
	return v.WithExclusiveGateways(listenerFilterPlanFrom(ctx).exclusive)
}

func listenerFilterPlanFrom(ctx context.Context) *listenerFilterPlan {
	plan, _ := ctx.Value(listenerFilterPlanKey{}).(*listenerFilterPlan)
	if plan == nil {
		return &listenerFilterPlan{}
	}

	return plan
}

// applyListenerFilters guards every rule attached through a filtered listener
// and, on a chain Gateway's plane, adds the chains of its accepted filtered
// listeners. Guarding does not depend on the plane: a rule behind a filtered
// listener is sent as 500 everywhere and served only where its listener's
// chain allowed the request.
func (s *ProxySyncer) applyListenerFilters(ctx context.Context, cfg *proxy.Config, views *listenerViewCache) {
	guardFilteredRules(cfg, filteredListeners(ctx, s.k8sClient, cfg.Rules))

	plan := listenerFilterPlanFrom(ctx)
	s.sealRules(ctx, cfg, views, plan.sealed)

	gateway := plan.chainGateway
	if gateway == nil {
		return
	}

	key := gateway.Namespace + "/" + gateway.Name
	s.carryGatewayListeners(ctx, cfg, views, key)

	if chains := s.listenerChains(ctx, gateway); len(chains) > 0 {
		cfg.ListenerChains = map[string][]proxy.ListenerChain{key: chains}
	}
}

// carryGatewayListeners puts the Gateway's listeners into the config when no
// rule brought them, so listener isolation knows them.
func (s *ProxySyncer) carryGatewayListeners(ctx context.Context, cfg *proxy.Config, views *listenerViewCache, key string) {
	if _, carried := cfg.GatewayListeners[key]; carried {
		return
	}

	listeners, ok := programmedListeners(ctx, s.k8sClient, views, s.HostnameOwnership, key)
	if !ok {
		return
	}

	if cfg.GatewayListeners == nil {
		cfg.GatewayListeners = make(map[string][]proxy.Listener)
	}

	cfg.GatewayListeners[key] = listeners
}

// listenerChains converts the chain of every filtered listener of the
// Gateway, which the tunnel claims show alone on its tunnel, whose filters the
// proxy can run. A chain that cannot be built this sync answers 500.
func (s *ProxySyncer) listenerChains(ctx context.Context, gateway *gatewayv1.Gateway) []proxy.ListenerChain {
	key := gateway.Namespace + "/" + gateway.Name
	clientCert := s.gatewayCertLoader(ctx, client.ObjectKeyFromObject(gateway))

	var chains []proxy.ListenerChain

	for idx := range gateway.Spec.Listeners {
		listener := &gateway.Spec.Listeners[idx]
		if routebinding.UnsupportedListenerFilter(listener.Filters) != "" || !routebinding.ListenerFiltersSet(listener.Filters) {
			continue
		}

		chain := proxy.ListenerChain{Listener: proxyListener(listener.Hostname, listener.Port, listener.Protocol)}

		requests, ok := proxy.ConvertListenerChain(ctx, listener.Filters, gateway.Namespace, s.clusterDomain,
			s.gatewayBackendValidator, s.protocolResolver, s.tlsResolver, clientCert)
		if ok {
			chain.Requests = requests
		} else {
			logging.FromContext(ctx).Warn("listener filter chain cannot run; its listener answers HTTP 500",
				"gateway", key, "listener", listener.Name)

			chain.UnavailableStatus = http.StatusInternalServerError
		}

		chains = append(chains, chain)
	}

	return chains
}

// filteredListeners maps each Gateway the rules attach to onto its listeners
// that carry filters. A Gateway that cannot be read maps to every listener the
// rules attach through, so those rules are guarded, not sent out unguarded.
func filteredListeners(ctx context.Context, cli client.Client, rules []proxy.RouteRule) map[string][]proxy.Listener {
	out := make(map[string][]proxy.Listener)

	for idx := range rules {
		for key := range rules[idx].Listeners {
			if _, done := out[key]; done {
				continue
			}

			out[key] = nil

			namespace, name, _ := strings.Cut(key, "/")

			var gateway gatewayv1.Gateway
			if err := cli.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, &gateway); err != nil {
				out[key] = attachedListeners(rules, key)

				continue
			}

			for listenerIdx := range gateway.Spec.Listeners {
				listener := &gateway.Spec.Listeners[listenerIdx]
				if routebinding.ListenerFiltersSet(listener.Filters) {
					out[key] = append(out[key], proxyListener(listener.Hostname, listener.Port, listener.Protocol))
				}
			}
		}
	}

	return out
}

// guardFilteredRules splits each rule attached through a filtered listener:
// one guarded copy per filtered listener, attached through it alone, and one
// unguarded copy for the rule's other listeners. The copies keep the rule's
// precedence and provenance, and listener isolation keeps them disjoint.
func guardFilteredRules(cfg *proxy.Config, filtered map[string][]proxy.Listener) {
	rules := make([]proxy.RouteRule, 0, len(cfg.Rules))
	provenance := make([]proxy.RuleProvenance, 0, len(cfg.Provenance))

	for idx := range cfg.Rules {
		rule := cfg.Rules[idx]
		plain, guarded := splitByFilteredListener(&rule, filtered)

		var origin []proxy.RuleProvenance
		if idx < len(cfg.Provenance) {
			origin = []proxy.RuleProvenance{cfg.Provenance[idx]}
		}

		if plain != nil {
			rules = append(rules, *plain)
			provenance = append(provenance, origin...)
		}

		for guardIdx := range guarded {
			rules = append(rules, guarded[guardIdx])
			provenance = append(provenance, origin...)
		}
	}

	cfg.Rules = rules

	if len(cfg.Provenance) > 0 {
		cfg.Provenance = provenance
	}
}

// splitByFilteredListener returns the rule restricted to its unfiltered
// listeners (nil when it has none) and a guarded copy per filtered listener.
func splitByFilteredListener(rule *proxy.RouteRule, filtered map[string][]proxy.Listener) (*proxy.RouteRule, []proxy.RouteRule) {
	var guarded []proxy.RouteRule

	plainListeners := make(map[string][]proxy.Listener, len(rule.Listeners))

	for key, attached := range rule.Listeners {
		for _, listener := range attached {
			if !slices.Contains(filtered[key], listener) {
				plainListeners[key] = append(plainListeners[key], listener)

				continue
			}

			copied := *rule
			copied.Listeners = map[string][]proxy.Listener{key: {listener}}
			copied.Guard = &proxy.RuleGuard{Gateway: key, Listener: listener, Status: rule.UnavailableStatus}
			copied.UnavailableStatus = http.StatusInternalServerError
			guarded = append(guarded, copied)
		}
	}

	if len(guarded) == 0 {
		return rule, nil
	}

	if len(plainListeners) == 0 {
		return nil, guarded
	}

	plain := *rule
	plain.Listeners = plainListeners

	return &plain, guarded
}

// attachedListeners collects every listener of the Gateway key that a rule is
// attached through.
func attachedListeners(rules []proxy.RouteRule, key string) []proxy.Listener {
	var listeners []proxy.Listener

	for idx := range rules {
		for _, listener := range rules[idx].Listeners[key] {
			if !slices.Contains(listeners, listener) {
				listeners = append(listeners, listener)
			}
		}
	}

	return listeners
}
