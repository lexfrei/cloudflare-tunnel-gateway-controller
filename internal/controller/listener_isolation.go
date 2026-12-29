package controller

import (
	"context"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/hostnameownership"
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
	policy *hostnameownership.Policy,
	rules []proxy.RouteRule,
) map[string][]proxy.Listener {
	out := make(map[string][]proxy.Listener)
	unreadable := make(map[string]bool)

	for idx := range rules {
		for key := range rules[idx].Listeners {
			if _, done := out[key]; done || unreadable[key] {
				continue
			}

			listeners, ok := programmedListeners(ctx, cli, views, policy, key)
			if !ok {
				unreadable[key] = true

				continue
			}

			out[key] = listeners
		}
	}

	return out
}

// addManagedGatewayListeners ensures every Gateway managed by controllerName
// contributes its programmed listeners to out, even when no route attaches to it.
func addManagedGatewayListeners(
	ctx context.Context,
	cli client.Client,
	views *listenerViewCache,
	policy *hostnameownership.Policy,
	controllerName string,
	out map[string][]proxy.Listener,
) map[string][]proxy.Listener {
	if controllerName == "" {
		return out
	}

	var gwList gatewayv1.GatewayList
	if err := cli.List(ctx, &gwList); err != nil {
		// A Gateway this cannot see is a Gateway whose listeners are missing from
		// the config: the build is recorded as incomplete and not pushed, so the
		// plane keeps the config it has until the read works again.
		noteListenerReadError(ctx, err)

		return out
	}

	for idx := range gwList.Items {
		gateway := &gwList.Items[idx]
		key := gateway.Namespace + "/" + gateway.Name

		if _, done := out[key]; done {
			continue
		}

		var gatewayClass gatewayv1.GatewayClass
		if err := cli.Get(ctx, client.ObjectKey{Name: string(gateway.Spec.GatewayClassName)}, &gatewayClass); err != nil {
			noteListenerReadError(ctx, err)

			continue
		}

		if string(gatewayClass.Spec.ControllerName) != controllerName {
			continue
		}

		listeners, ok := programmedListeners(ctx, cli, views, policy, key)
		if !ok {
			continue
		}

		if out == nil {
			out = make(map[string][]proxy.Listener)
		}

		out[key] = listeners
	}

	return out
}

func programmedListeners(
	ctx context.Context,
	cli client.Client,
	views *listenerViewCache,
	policy *hostnameownership.Policy,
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

	ownership := routebinding.NewValidator(cli).WithListenerHostnamePolicy(policy)

	var listeners []proxy.Listener

	for idx := range view.merged.Listeners {
		listener := &view.merged.Listeners[idx]
		value := proxyListener(listener.Hostname, listener.Port, listener.Protocol)

		if !ownsHosts(listener) || slices.Contains(listeners, value) {
			continue
		}

		// A listener the hostname-ownership policy refuses owns no host, and
		// so does one whose namespace cannot be read to judge it. Unlike the
		// unreadable-ListenerSets case above, dropping one listener is enough:
		// the routes attached through it are undecided and left out anyway,
		// and the Gateway's other listeners keep their isolation.
		verdict, err := ownership.ListenerHostnameVerdict(ctx, declaringNamespace(listener, &gateway), listener.Hostname)
		if err != nil {
			logging.FromContext(ctx).Debug("listener namespace unreadable, the listener owns no host in this config",
				"gateway", key, "listener", listener.Name, "error", err)

			continue
		}

		if verdict.Allowed {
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

// declaringNamespace is the namespace of the object that declares a merged
// listener: its ListenerSet's for an entry, the Gateway's otherwise.
func declaringNamespace(listener *listenermerge.MergedListener, gateway *gatewayv1.Gateway) string {
	if listener.ParentKind == listenermerge.ParentKindListenerSet && listener.ListenerSet != nil {
		return listener.ListenerSet.Namespace
	}

	return gateway.Namespace
}

// restrictListenerMembership keeps the listeners of the Gateways on this
// plane's tunnel and drops the rest. A Gateway on the tunnel the config does
// not carry yet is read here, so a Gateway with no routes still contributes:
// the edge spreads a tunnel's requests over all its connectors, so every
// plane on that tunnel answers through all of them.
func restrictListenerMembership(
	ctx context.Context,
	cli client.Client,
	views *listenerViewCache,
	policy *hostnameownership.Policy,
	tunnelGateways []string,
	listenersByGateway map[string][]proxy.Listener,
) map[string][]proxy.Listener {
	if len(tunnelGateways) == 0 {
		return listenersByGateway
	}

	out := make(map[string][]proxy.Listener, len(tunnelGateways))

	for _, key := range tunnelGateways {
		if listeners, ok := listenersByGateway[key]; ok {
			out[key] = listeners

			continue
		}

		listeners, ok := programmedListeners(ctx, cli, views, policy, key)
		if !ok {
			continue
		}

		out[key] = listeners
	}

	return out
}
