package proxy

import (
	"slices"
	"strings"
)

// noListenerHostname names the owner of a request no listener of a Gateway
// matches. It is not a valid hostname, so no rule is attached through it.
const noListenerHostname = "\x00"

// exactHostnameSpecificity outranks every wildcard: a DNS name has at most
// 127 labels.
const exactHostnameSpecificity = 128

// listenerKey names one listener by the host it owns and the port and scheme
// it is bound to: an exact hostname, a wildcard's suffix (".example.com"), or
// "" for a listener that names no host. A listener with a zero port or an
// empty scheme is stored under 0 or "" and found for every request.
type listenerKey struct {
	name   string
	port   int32
	scheme string
}

// listenerOwners holds, per Gateway, its listeners ordered most specific
// hostname first, plus an index of every Gateway's listeners across all of
// them, so maxOwnerSpecificity costs one lookup per label of the request host
// whatever the number of Gateways.
type listenerOwners struct {
	gateways map[string][]Listener
	index    map[listenerKey]struct{}
}

func compileListenerOwners(gateways map[string][]Listener) *listenerOwners {
	if len(gateways) == 0 {
		return nil
	}

	owners := &listenerOwners{
		gateways: make(map[string][]Listener, len(gateways)),
		index:    make(map[listenerKey]struct{}),
	}

	for gateway, listeners := range gateways {
		ordered := make([]Listener, 0, len(listeners))
		for _, listener := range listeners {
			norm := normalizeListener(listener)
			ordered = append(ordered, norm)

			switch {
			case norm.Hostname == "":
				owners.index[listenerKey{port: norm.Port, scheme: norm.Scheme}] = struct{}{}
			case strings.HasPrefix(norm.Hostname, "*."):
				owners.index[listenerKey{name: norm.Hostname[1:], port: norm.Port, scheme: norm.Scheme}] = struct{}{}
			default:
				owners.index[listenerKey{name: norm.Hostname, port: norm.Port, scheme: norm.Scheme}] = struct{}{}
			}
		}

		slices.SortStableFunc(ordered, func(a, b Listener) int {
			return listenerSpecificity(b.Hostname) - listenerSpecificity(a.Hostname)
		})

		owners.gateways[gateway] = ordered
	}

	return owners
}

func normalizeListener(listener Listener) Listener {
	listener.Hostname = strings.ToLower(listener.Hostname)

	return listener
}

// listenerSpecificity orders listener hostnames that match a common host: an
// exact hostname beats any wildcard, a wildcard with more labels beats one
// with fewer, and any hostname beats none.
func listenerSpecificity(hostname string) int {
	switch {
	case hostname == "":
		return 0
	case strings.HasPrefix(hostname, "*."):
		return 1 + strings.Count(hostname, ".")
	default:
		return exactHostnameSpecificity
	}
}

func listenerMatches(listener Listener, host string, port int32, scheme string) bool {
	if listener.Port != 0 && listener.Port != port {
		return false
	}

	if listener.Scheme != "" && listener.Scheme != scheme {
		return false
	}

	switch {
	case listener.Hostname == "":
		return true
	case strings.HasPrefix(listener.Hostname, "*."):
		return matchesWildcard(host, listener.Hostname[1:])
	default:
		return listener.Hostname == host
	}
}

// hostOwners resolves the owning listener of one request host, port and
// scheme per Gateway, remembering each answer for the rest of the lookup.
type hostOwners struct {
	owners *listenerOwners
	host   string
	port   int32
	scheme string
	memo   map[string]Listener
	// mostSpecific caches the highest listenerSpecificity among the owning
	// listeners of all Gateways, or -1 when none of them matches the request.
	mostSpecific   int
	specificitySet bool
}

// owner returns the listener of gateway that owns the request, and false
// when the config carries no listeners for gateway.
func (h *hostOwners) owner(gateway string) (Listener, bool) {
	if owner, ok := h.memo[gateway]; ok {
		return owner, true
	}

	if h.owners == nil {
		return Listener{}, false
	}

	listeners, ok := h.owners.gateways[gateway]
	if !ok {
		return Listener{}, false
	}

	owner := Listener{Hostname: noListenerHostname}

	for _, listener := range listeners {
		if listenerMatches(listener, h.host, h.port, h.scheme) {
			owner = listener

			break
		}
	}

	if h.memo == nil {
		h.memo = make(map[string]Listener)
	}

	h.memo[gateway] = owner

	return owner, true
}

// anyListenerMatches reports whether a listener owning name matches the
// request: one bound to its port and scheme, or to the port and scheme of no
// particular request (0 and ""), which a listener takes to mean any.
func (o *listenerOwners) anyListenerMatches(name string, port int32, scheme string) bool {
	for _, boundPort := range [...]int32{port, 0} {
		for _, boundScheme := range [...]string{scheme, ""} {
			if _, ok := o.index[listenerKey{name: name, port: boundPort, scheme: boundScheme}]; ok {
				return true
			}
		}
	}

	return false
}

// maxOwnerSpecificity returns the specificity of the most specific listener
// any Gateway in owners gives the request, or -1 when no listener matches it.
func (h *hostOwners) maxOwnerSpecificity() int {
	if h.specificitySet {
		return h.mostSpecific
	}

	h.mostSpecific = h.owners.maxSpecificity(h.host, h.port, h.scheme)
	h.specificitySet = true

	return h.mostSpecific
}

func (o *listenerOwners) maxSpecificity(host string, port int32, scheme string) int {
	if o == nil {
		return -1
	}

	if o.anyListenerMatches(host, port, scheme) {
		return exactHostnameSpecificity
	}

	for rest := host; ; {
		dot := strings.IndexByte(rest, '.')
		if dot < 0 {
			break
		}

		suffix := rest[dot:]
		if o.anyListenerMatches(suffix, port, scheme) {
			return 1 + strings.Count(suffix, ".")
		}

		rest = rest[dot+1:]
	}

	if o.anyListenerMatches("", port, scheme) {
		return 0
	}

	return -1
}

// isolationAllows reports whether a rule may answer the request. The Gateways
// a data plane serves are one merged set of listeners: a request belongs to
// the most specific listener matching its host, port and scheme across all of
// them, and a rule answers only when one of its Gateways gives the request to
// a listener the rule is attached through that is that specific. A rule
// without listener data, or attached to a Gateway the config carries no
// listeners for, is not isolated.
func (c *compiledRule) isolationAllows(hosts *hostOwners) bool {
	if len(c.listeners) == 0 {
		return true
	}

	for gateway, attached := range c.listeners {
		owner, known := hosts.owner(gateway)
		if !known {
			return true
		}

		if owner.Hostname == noListenerHostname {
			continue
		}

		if _, ok := attached[owner]; !ok {
			continue
		}

		spec := listenerSpecificity(owner.Hostname)
		if spec == exactHostnameSpecificity || spec == hosts.maxOwnerSpecificity() {
			return true
		}
	}

	return false
}

func compileRuleListeners(listeners map[string][]Listener) map[string]map[Listener]struct{} {
	if len(listeners) == 0 {
		return nil
	}

	out := make(map[string]map[Listener]struct{}, len(listeners))

	for gateway, attached := range listeners {
		set := make(map[Listener]struct{}, len(attached))
		for _, listener := range attached {
			set[normalizeListener(listener)] = struct{}{}
		}

		out[gateway] = set
	}

	return out
}
