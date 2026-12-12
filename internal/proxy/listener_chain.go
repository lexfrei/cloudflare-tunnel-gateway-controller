package proxy

import (
	"context"
	"log/slog"
	"net/http"

	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

// listenerChainUnavailable is the answer of a listener whose chain the proxy
// will not run.
const listenerChainUnavailable = "listener filters cannot run"

// compiledChain is one listener's pre-routing filters, or the status that
// answers its requests instead.
type compiledChain struct {
	filters     []Filter
	unavailable int
}

// chainKey names a listener of a Gateway: the one a guard requires, and the
// one whose chain allowed a request.
type chainKey struct {
	gateway  string
	listener Listener
}

// routeInput is what routing reads from one request, fixed before any listener
// chain runs: the routing table, the owning listener per Gateway (from the
// host, port and scheme as the client sent them), and the listener whose chain
// allowed the request, if one did.
type routeInput struct {
	table   *routingTable
	hosts   *hostOwners
	allowed *chainKey
}

// compileListenerChains compiles cfg's chains, or none when cfg is not the
// shape the controller sends them in: one Gateway's listeners and rules that
// all carry listener data. A chain that does not compile answers 500 rather
// than being dropped, which would serve its listener unfiltered.
func compileListenerChains(cfg *Config, env filterEnv) (string, map[Listener]*compiledChain) {
	if len(cfg.ListenerChains) == 0 {
		return "", nil
	}

	if reason := untrustedChains(cfg); reason != "" {
		slog.Error("running no listener filter chain; guarded rules answer HTTP 500",
			"reason", reason, "version", cfg.Version)

		return "", nil
	}

	for gateway, chains := range cfg.ListenerChains {
		compiled := make(map[Listener]*compiledChain, len(chains))

		for idx := range chains {
			chain := &compiledChain{unavailable: chains[idx].UnavailableStatus}

			filters, err := compileFilters(chains[idx].Requests, env)
			if err != nil {
				slog.Error("listener filter chain failed to compile; its listener answers HTTP 500",
					"gateway", gateway, "listener", chains[idx].Listener, "version", cfg.Version, "error", err)

				chain.unavailable = http.StatusInternalServerError
			}

			chain.filters = filters
			compiled[normalizeListener(chains[idx].Listener)] = chain
		}

		return gateway, compiled
	}

	return "", nil
}

// untrustedChains names why cfg cannot carry listener chains, or returns "".
// Chains are only sound where one Gateway owns every request this proxy
// serves: otherwise a listener's chain would decide another Gateway's
// requests, and a rule without listener data escapes listener ownership. A
// chain for a Gateway whose listeners cfg does not carry never runs, since
// no request has an owner on that Gateway.
func untrustedChains(cfg *Config) string {
	if len(cfg.ListenerChains) != 1 || len(cfg.GatewayListeners) != 1 {
		return "listener chains or listeners of more than one Gateway"
	}

	for idx := range cfg.Rules {
		if len(cfg.Rules[idx].Listeners) == 0 {
			return "a rule without listener data"
		}
	}

	return ""
}

// runListenerChain runs the chain of the listener that owns req, before
// routing. It reports true when it answered the request: the chain cannot
// run, or a filter denied it. Otherwise it records the allowing listener in
// input.
func runListenerChain(writer http.ResponseWriter, req *http.Request, input *routeInput) bool {
	gateway := input.table.chainGateway
	if gateway == "" {
		return false
	}

	owner, known := input.hosts.owner(gateway)
	if !known {
		return false
	}

	chain, ok := input.table.chains[owner]
	if !ok {
		return false
	}

	if chain.unavailable != 0 {
		writeUnavailable(writer, req, chain.unavailable, listenerChainUnavailable)

		return true
	}

	if resp := ApplyRequestFilters(chain.filters, req); resp != nil {
		defer resp.Body.Close()

		writeRedirectResponse(writer, resp)

		return true
	}

	input.allowed = &chainKey{gateway: gateway, listener: owner}

	return false
}

// guardSatisfied reports whether a rule may answer with its own status: it
// carries no guard, or the chain of the listener it names allowed this
// request.
func guardSatisfied(guard *chainKey, input *routeInput) bool {
	return guard == nil || (input.allowed != nil && *input.allowed == *guard)
}

// collectListenerChainTransportKeys keeps the transports of every chain's
// authorization calls through a prune.
func collectListenerChainTransportKeys(keys map[string]bool, cfg *Config) {
	for _, chains := range cfg.ListenerChains {
		for idx := range chains {
			collectExternalAuthTransportKeys(keys, chains[idx].Requests)
		}
	}
}

// ConvertListenerChain converts a listener's pre-routing filters, declared in
// namespace, into the chain the proxy runs. It returns false when the proxy
// cannot run every filter as written; such a listener answers 500. A
// cross-namespace reference is checked by validator, which the caller binds
// to the kind that declares the listener.
func ConvertListenerChain(
	ctx context.Context,
	filters *gatewayv1.ListenerFilters,
	namespace, clusterDomain string,
	validator BackendRefValidator,
	protocols BackendProtocolResolver,
	tlsResolver BackendTLSResolver,
	clientCert *ClientCertConfig,
) ([]RouteFilter, bool) {
	requests := make([]RouteFilter, 0, len(filters.Requests))

	for idx := range filters.Requests {
		filter := &filters.Requests[idx]
		if filter.Type != gatewayv1.ListenerFilterExternalAuth {
			return nil, false
		}

		converted, closed := convertExternalAuthRuleFilter(ctx, filter.ExternalAuth, namespace, clusterDomain,
			validator, protocols, tlsResolver, clientCert, nil)
		if closed {
			return nil, false
		}

		requests = append(requests, *converted)
	}

	return requests, true
}
