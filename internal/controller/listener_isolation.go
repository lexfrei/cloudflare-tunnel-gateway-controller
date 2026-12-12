package controller

import (
	"context"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/listenermerge"
	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/logging"
	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/proxy"
	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/routebinding"
)

// attachRuleListeners stamps every rule of cfg with the listeners its route
// is attached through, which the proxy needs for listener isolation.
func attachRuleListeners(cfg *proxy.Config, attached routeListeners) {
	for idx := range cfg.Rules {
		if idx >= len(cfg.Provenance) {
			return
		}

		route := types.NamespacedName{Namespace: cfg.Provenance[idx].Namespace, Name: cfg.Provenance[idx].Name}

		if listeners, ok := attached[route]; ok {
			cfg.Rules[idx].Listeners = listeners
		}
	}
}

// gatewayListeners returns, for every Gateway a rule is attached to, its
// programmed listeners, ListenerSet entries included. A Gateway that cannot
// be read is left out, and the proxy then does not isolate rules by that
// Gateway.
func gatewayListeners(
	ctx context.Context,
	cli client.Client,
	views *listenerViewCache,
	rules []proxy.RouteRule,
) map[string][]proxy.Listener {
	out := make(map[string][]proxy.Listener)
	unreadable := make(map[string]bool)

	for idx := range rules {
		for key := range rules[idx].Listeners {
			if _, done := out[key]; done || unreadable[key] {
				continue
			}

			listeners, ok := programmedListeners(ctx, cli, views, key)
			if !ok {
				unreadable[key] = true

				continue
			}

			out[key] = listeners
		}
	}

	return out
}

func programmedListeners(
	ctx context.Context,
	cli client.Client,
	views *listenerViewCache,
	key string,
) ([]proxy.Listener, bool) {
	namespace, name, _ := strings.Cut(key, "/")

	var gateway gatewayv1.Gateway
	if err := cli.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, &gateway); err != nil {
		logging.FromContext(ctx).Debug("Gateway unreadable, its listeners are not isolated in this config",
			"gateway", key, "error", err)

		return nil, false
	}

	view, err := views.orNew(cli).forGateway(ctx, &gateway)
	if err != nil {
		// Without the ListenerSet entries an entry's route would lose its hosts
		// to the Gateway's wildcard, so leave the Gateway unisolated instead.
		logging.FromContext(ctx).Debug("ListenerSets unreadable, Gateway's listeners are not isolated in this config",
			"gateway", key, "error", err)

		return nil, false
	}

	var listeners []proxy.Listener

	for idx := range view.merged.Listeners {
		listener := &view.merged.Listeners[idx]
		value := proxyListener(listener.Hostname, listener.Port, listener.Protocol)

		if ownsHosts(listener) && !slices.Contains(listeners, value) {
			listeners = append(listeners, value)
		}
	}

	return listeners, true
}

// ownsHosts reports whether a merged listener owns its hosts for listener
// isolation. A conflicted listener, one whose protocol has no data plane here
// and one whose namespace selector does not parse are not Accepted and own
// nothing. A listener refused for its pre-routing filters admits no route but
// keeps its hosts, so a sibling's routes cannot serve them without the filter.
func ownsHosts(listener *listenermerge.MergedListener) bool {
	return listener.ConflictReason == "" &&
		listenermerge.ServableProtocol(listener.Protocol) &&
		!routebinding.NamespaceSelectorInvalid(listener.AllowedRoutes)
}

// declaredRouteHostnames is, per route, the hostnames it declares before
// they are narrowed to the listeners it binds to.
type declaredRouteHostnames map[types.NamespacedName][]gatewayv1.Hostname

func declaredHostnamesOf[R client.Object](routes []R, hostnames func(R) []gatewayv1.Hostname) declaredRouteHostnames {
	out := make(declaredRouteHostnames, len(routes))
	for _, route := range routes {
		out[client.ObjectKeyFromObject(route)] = hostnames(route)
	}

	return out
}

// attachDeclaredHostnames stamps every rule of cfg with the declared hostname
// each served hostname was narrowed from, where the two differ, so the proxy
// ranks routes sharing a served hostname by what they declared.
func attachDeclaredHostnames(cfg *proxy.Config, declared declaredRouteHostnames) {
	for idx := range cfg.Rules {
		if idx >= len(cfg.Provenance) {
			return
		}

		rule := &cfg.Rules[idx]
		hostnames := declared[types.NamespacedName{Namespace: cfg.Provenance[idx].Namespace, Name: cfg.Provenance[idx].Name}]

		for _, served := range rule.Hostnames {
			origin := string(routebinding.DeclaredHostnameFor(gatewayv1.Hostname(served), hostnames))
			if origin == served {
				continue
			}

			if rule.DeclaredHostnames == nil {
				rule.DeclaredHostnames = make(map[string]string, len(rule.Hostnames))
			}

			rule.DeclaredHostnames[served] = origin
		}
	}
}
