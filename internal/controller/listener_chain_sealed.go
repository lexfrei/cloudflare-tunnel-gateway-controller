package controller

import (
	"context"
	"net/http"
	"strings"

	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/proxy"
	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/routebinding"
)

// sealedRoute is a route refused through filtered listeners of a Gateway
// that has a data plane but is not alone on its tunnel. Its matches through
// those listeners answer 500, so a request meant for it never reaches a less
// specific route of another Gateway on the same tunnel.
type sealedRoute struct {
	gateway   string
	listeners []gatewayv1.SectionName
	http      *gatewayv1.HTTPRoute
	grpc      *gatewayv1.GRPCRoute
}

// sealedRoutes collects, per Gateway, the routes to seal: those whose binding
// on a Gateway with an unrejected dedicated plane, not alone on its tunnel,
// was refused only for that, and whose own hostnames hostnamesAllowed
// accepts. A route the hostname-ownership policy refuses is never sealed, so
// a sealed rule only ever covers hostnames its namespace may use.
func sealedRoutes(
	httpResult *httpRouteResult,
	grpcResult *grpcRouteResult,
	infra *infraGateways,
	hostnamesAllowed func(namespace string, hostnames []gatewayv1.Hostname) bool,
) map[string][]sealedRoute {
	out := make(map[string][]sealedRoute)

	collect := func(namespace, name string, hostnames []gatewayv1.Hostname, bindings map[string]routeBindingInfo,
		seal func(gateway string, listeners []gatewayv1.SectionName) sealedRoute,
	) {
		binding := bindings[namespace+"/"+name]

		for refIdx, result := range binding.bindingResults {
			gateway := binding.parentGateways[refIdx]
			if len(result.NeedExclusiveTunnel) == 0 || !infra.isResolved(gateway) || infra.exclusive[gateway] {
				continue
			}

			if !hostnamesAllowed(namespace, hostnames) {
				return
			}

			out[gateway] = append(out[gateway], seal(gateway, result.NeedExclusiveTunnel))
		}
	}

	for _, routes := range [][]gatewayv1.HTTPRoute{httpResult.accepted, httpResult.rejected} {
		for idx := range routes {
			route := &routes[idx]
			collect(route.Namespace, route.Name, route.Spec.Hostnames, httpResult.bindings,
				func(gateway string, listeners []gatewayv1.SectionName) sealedRoute {
					return sealedRoute{gateway: gateway, listeners: listeners, http: route}
				})
		}
	}

	for _, routes := range [][]gatewayv1.GRPCRoute{grpcResult.accepted, grpcResult.rejected} {
		for idx := range routes {
			route := &routes[idx]
			collect(route.Namespace, route.Name, route.Spec.Hostnames, grpcResult.bindings,
				func(gateway string, listeners []gatewayv1.SectionName) sealedRoute {
					return sealedRoute{gateway: gateway, listeners: listeners, grpc: route}
				})
		}
	}

	return out
}

// sealRules converts the sealed routes into rules that answer 500 through the
// listeners they were refused on, with the hostnames binding through those
// listeners would have given them, and carries their Gateways' listeners so
// listener isolation applies to them.
func (s *ProxySyncer) sealRules(ctx context.Context, cfg *proxy.Config, views *listenerViewCache, sealed []sealedRoute) {
	for idx := range sealed {
		gateway, ok := s.sealedGateway(ctx, sealed[idx].gateway)
		if !ok {
			continue
		}

		for _, section := range sealed[idx].listeners {
			listener := specListener(gateway, section)
			if listener == nil {
				continue
			}

			rules := s.convertSealed(ctx, &sealed[idx], listener)
			value := proxyListener(listener.Hostname, listener.Port, listener.Protocol)

			for ruleIdx := range rules.Rules {
				rule := &rules.Rules[ruleIdx]
				rule.Listeners = map[string][]proxy.Listener{sealed[idx].gateway: {value}}
				rule.Filters, rule.Backends, rule.Guard = nil, []proxy.BackendRef{}, nil
				rule.UnavailableStatus = http.StatusInternalServerError
			}

			cfg.Rules = append(cfg.Rules, rules.Rules...)
			cfg.Provenance = append(cfg.Provenance, rules.Provenance...)
		}

		s.carryGatewayListeners(ctx, cfg, views, sealed[idx].gateway)
	}
}

// convertSealed converts a sealed route narrowed to listener's hostname. Its
// diagnostics are dropped: the route is not served, and its status already
// says why.
func (s *ProxySyncer) convertSealed(ctx context.Context, sealed *sealedRoute, listener *gatewayv1.Listener) *proxy.Config {
	narrowed := func(hostnames []gatewayv1.Hostname) ([]gatewayv1.Hostname, bool) {
		effective := routebinding.EffectiveListenerHostnames(listener.Hostname, hostnames)

		// No intersection must not turn into no hostnames, which is every host.
		return effective, len(hostnames) == 0 || len(effective) > 0
	}

	if sealed.http != nil {
		route := sealed.http.DeepCopy()

		hostnames, ok := narrowed(route.Spec.Hostnames)
		if !ok {
			return &proxy.Config{}
		}

		route.Spec.Hostnames = hostnames
		cfg := proxy.ConvertHTTPRoutes(ctx, []*gatewayv1.HTTPRoute{route}, s.clusterDomain, nil, nil, nil, nil)
		attachDeclaredHostnames(cfg, declaredRouteHostnames{client.ObjectKeyFromObject(route): sealed.http.Spec.Hostnames})

		return cfg
	}

	route := sealed.grpc.DeepCopy()

	hostnames, ok := narrowed(route.Spec.Hostnames)
	if !ok {
		return &proxy.Config{}
	}

	route.Spec.Hostnames = hostnames
	cfg := proxy.ConvertGRPCRoutes(ctx, []*gatewayv1.GRPCRoute{route}, s.clusterDomain, nil, nil, nil, nil)
	attachDeclaredHostnames(cfg, declaredRouteHostnames{client.ObjectKeyFromObject(route): sealed.grpc.Spec.Hostnames})

	return cfg
}

func (s *ProxySyncer) sealedGateway(ctx context.Context, key string) (*gatewayv1.Gateway, bool) {
	namespace, name, _ := strings.Cut(key, "/")

	var gateway gatewayv1.Gateway
	if err := s.k8sClient.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, &gateway); err != nil {
		return nil, false
	}

	return &gateway, true
}

func specListener(gateway *gatewayv1.Gateway, name gatewayv1.SectionName) *gatewayv1.Listener {
	for idx := range gateway.Spec.Listeners {
		if gateway.Spec.Listeners[idx].Name == name {
			return &gateway.Spec.Listeners[idx]
		}
	}

	return nil
}
