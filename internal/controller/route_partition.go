package controller

import (
	"context"
	"maps"
	"slices"
	"strings"

	"github.com/cockroachdb/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/config"
	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/logging"
	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/routebinding"
	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/tunnelownership"
)

// sharedPartitionKey identifies the chart-deployed shared data plane (one
// proxy pool + the class tunnel serving every non-opted-in Gateway).
const sharedPartitionKey = "shared"

// routePartition is one data-plane partition: the shared plane, or one
// Gateway's dedicated proxy + tunnel. Partition membership IS the isolation
// guarantee — a partition's routes are the only routes its tunnel document
// and its proxy config ever see.
type routePartition struct {
	// Key is sharedPartitionKey or the infra Gateway's "namespace/name".
	Key string
	// Gateway is the opted-in Gateway; nil for the shared partition.
	Gateway *gatewayv1.Gateway
	// PerGateway carries the resolved tunnel identity, connector token, and
	// push auth for the dedicated plane; nil for the shared partition.
	PerGateway *config.PerGatewayConfig
	// Exclusive is set for a dedicated plane whose Gateway is alone on its
	// tunnel: only such a plane runs listener filter chains.
	Exclusive bool
	// ExclusiveGateways is the tunnel claims' verdict for every dedicated
	// Gateway, shared read-only by all partitions: it decides which filtered
	// listeners admit routes when the plane's config is built.
	ExclusiveGateways map[string]bool
	// Sealed are the routes this plane answers 500 for, of every Gateway on
	// its tunnel; see sealedRoute.
	Sealed []sealedRoute
	// TunnelGateways names every Gateway on this plane's tunnel, sorted,
	// including Gateways with no routes and so no partition of their own.
	// Listener isolation follows the same grouping the edge applies to a
	// tunnel's routes: a plane on a tunnel answers through that tunnel's
	// Gateways' listeners, not only the opted-in Gateway's.
	TunnelGateways []string

	HTTPRoutes []gatewayv1.HTTPRoute
	GRPCRoutes []gatewayv1.GRPCRoute

	// CertParents names, per route, the Gateways that may supply its backend
	// client certificate in this partition.
	CertParents clientCertParents
}

// clientCertParents maps a route key ("namespace/name") to the Gateway keys a
// partition may take the route's backend client certificate from: Gateways
// the route is accepted on whose data plane serves the partition. The two
// route kinds are kept apart because an HTTPRoute and a GRPCRoute may share a
// name. The same set decides which Gateways lend the route its hostnames on
// that plane, so narrowing it for certificates narrows what the plane serves.
type clientCertParents struct {
	http map[string]map[string]bool
	grpc map[string]map[string]bool
}

// addGatewayKeys allocates any nil map it needs, so callers pass a zero value.
func addGatewayKeys(parents map[string]map[string]bool, routeKey string, gatewayKeys ...string) map[string]map[string]bool {
	if parents == nil {
		parents = make(map[string]map[string]bool)
	}

	if parents[routeKey] == nil {
		parents[routeKey] = make(map[string]bool, len(gatewayKeys))
	}

	for _, gatewayKey := range gatewayKeys {
		parents[routeKey][gatewayKey] = true
	}

	return parents
}

// merge returns the union of both parent sets. Neither input is modified.
func (p clientCertParents) merge(other clientCertParents) clientCertParents {
	out := clientCertParents{}

	for _, source := range []clientCertParents{p, other} {
		for routeKey, gateways := range source.http {
			out.http = addGatewayKeys(out.http, routeKey, slices.Collect(maps.Keys(gateways))...)
		}

		for routeKey, gateways := range source.grpc {
			out.grpc = addGatewayKeys(out.grpc, routeKey, slices.Collect(maps.Keys(gateways))...)
		}
	}

	return out
}

// infraGateway pairs an opted-in Gateway with its resolved per-Gateway
// config.
type infraGateway struct {
	gateway    gatewayv1.Gateway
	perGateway *config.PerGatewayConfig
}

// infraGateways is the per-sync view of opted-in Gateways: resolved holds the
// data planes that can be served; broken holds the Gateways that OPTED IN but
// whose configuration did not resolve. The distinction is load-bearing:
// resolved Gateways get their own partitions, broken ones FAIL CLOSED — their
// routes belong to no partition at all, and in particular never fall back to
// the shared plane (that fallback would be a cross-tenant leak).
type infraGateways struct {
	resolved map[string]*infraGateway
	broken   map[string]bool
	// rejected holds the Gateways refused by the tunnel-ownership rule,
	// mapped to the reason the Gateway reconciler puts in status. Like
	// broken they contribute no partition; unlike broken their config
	// resolved fine — they just claimed a tunnel that is not theirs.
	rejected map[string]tunnelownership.Rejection
	// refused holds the Gateways refused as a whole (spec.tls.frontend, an
	// unsupported address type). They contribute no partition, and unlike
	// broken their plane is removed, not kept.
	refused map[string]bool
	// overQuota holds the Gateways refused because their namespace is at the
	// operator's dedicated data-plane cap, mapped to that cap so the route
	// status can quote it. Like rejected they contribute no partition.
	overQuota map[string]int32
	// transient is the subset of broken whose resolve failure was retryable
	// (an apiserver blip, not a deterministic config error). These fail closed
	// like any broken Gateway, but their push cache must be RETAINED and the
	// reconcile requeued so a newly-joined pod is not stranded configless until
	// an unrelated event.
	transient map[string]bool
	// exclusive names the Gateways alone on their tunnel, by
	// tunnelownership.Exclusive over the claims the refusals judged. Only
	// their planes run listener filter chains.
	exclusive map[string]bool
	// listed is the managedInfraGateways listing this view was built from.
	// The plane refusals derive their claim sets from it, so they judge the
	// same Gateways the partitioner does.
	listed []*gatewayv1.Gateway
}

// isBroken reports whether the Gateway key opted in but failed to resolve.
// Nil-safe (a nil view has no infra Gateways at all).
func (g *infraGateways) isBroken(key string) bool {
	return g != nil && g.broken[key]
}

// isTransient reports whether the Gateway key failed to resolve for a
// retryable reason. Nil-safe.
func (g *infraGateways) isTransient(key string) bool {
	return g != nil && g.transient[key]
}

// isRefused reports whether the Gateway key opted in and is refused as a
// whole. Nil-safe.
func (g *infraGateways) isRefused(key string) bool {
	return g != nil && g.refused[key]
}

// keepsLastPlane reports whether the Gateway key opted in and failed to
// resolve for a reason other than a refusal. The infra reconciler leaves such a
// Gateway's last-good plane running, where a refused one has its plane removed.
func (g *infraGateways) keepsLastPlane(key string) bool {
	_, rejected := g.tunnelRejection(key)
	_, overQuota := g.quotaRefusal(key)

	return g.isBroken(key) && !rejected && !overQuota && !g.isRefused(key)
}

// applyTunnelOwnership drops every Gateway whose token claims a tunnel it does
// not own, recording why in rejected so the Gateway reconciler can say so in
// status. A dropped Gateway leaves resolved entirely: it contributes no
// partition, so it is neither sent another tenant's routes nor allowed to put
// its own into another tenant's tunnel document.
//
// The claim set is built by collectTunnelClaims and shared with every other
// layer that arbitrates: feeding the same function different inputs is how two
// layers reach different verdicts, and this one deciding "no conflict" while
// the status layer decides "refused" is the unsafe direction.
func applyTunnelOwnership(
	infra *infraGateways,
	sharedTunnelID string,
	allowSharedTunnels bool,
	claims []tunnelownership.Claim,
) {
	// Not gated on resolved being non-empty: a Gateway whose token Secret is
	// gone resolves to nothing yet still claims through its advertised
	// address, and recording that refusal is what lets its routes say the
	// tunnel was refused instead of the generic broken-data-plane sentence.
	if infra == nil || len(claims) == 0 {
		return
	}

	// allowSharedTunnels opts every party on a shared tunnel into seeing the
	// others' routes, so it waives the contest — but not the proof: a claim
	// Cloudflare does not confirm is refused either way.
	rejections := tunnelownership.Arbitrate(sharedTunnelID, allowSharedTunnels, claims)
	infra.exclusive = tunnelownership.Exclusive(sharedTunnelID, claims, rejections)

	if len(rejections) == 0 {
		return
	}

	if infra.rejected == nil {
		infra.rejected = make(map[string]tunnelownership.Rejection, len(rejections))
	}

	if infra.broken == nil {
		infra.broken = make(map[string]bool, len(rejections))
	}

	for key, rejection := range rejections {
		infra.rejected[key] = rejection
		delete(infra.resolved, key)

		// Also mark it broken so every fail-closed path already keyed on that
		// set applies unchanged — in particular partitionGatewaysFor, which would
		// otherwise let the rejected Gateway's routes fall back to the SHARED
		// partition and hand them to the plane this rule exists to protect.
		// A rejection is a decision, not a blip: clear any transient mark so
		// the push cache is not retained for a plane that will keep being
		// refused, and so gatewayPlaneError (which checks rejected first)
		// cannot report a refused claim for what was really an apiserver
		// hiccup.
		infra.broken[key] = true
		delete(infra.transient, key)
	}
}

// applyDataPlaneQuota drops every Gateway whose namespace already holds as many
// dedicated data planes as the operator allows, recording which so the routes
// bound to it can say the cap was the reason.
//
// Like a refused tunnel claim, a dropped Gateway leaves resolved entirely and is
// marked broken, so every fail-closed path keyed on that set applies unchanged —
// in particular partitionGatewaysFor, which would otherwise let the refused
// Gateway's routes fall back to the SHARED partition and hand a tenant's
// hostnames to the plane serving everyone else.
func applyDataPlaneQuota(infra *infraGateways, capacity *int32, claims []dataPlaneClaim) {
	if infra == nil {
		return
	}

	overQuota := overQuotaGateways(capacity, claims)
	if len(overQuota) == 0 {
		return
	}

	if infra.overQuota == nil {
		infra.overQuota = make(map[string]int32, len(overQuota))
	}

	if infra.broken == nil {
		infra.broken = make(map[string]bool, len(overQuota))
	}

	for key := range overQuota {
		// A Gateway already failing for its own reason keeps that reason. Its
		// Accepted condition reports the config error, never the cap, and a
		// route pointing the tenant at that condition for a quota message would
		// send them to free a slot that changes nothing. It still COUNTS
		// towards the cap — the claim set is built from every opted-in Gateway
		// — this only decides what its own routes say.
		if _, resolved := infra.resolved[key]; !resolved {
			continue
		}

		infra.overQuota[key] = *capacity
		delete(infra.resolved, key)

		infra.broken[key] = true
	}
}

// quotaRefusal reports the cap recorded against the Gateway key, if any.
// Nil-safe.
func (g *infraGateways) quotaRefusal(key string) (int32, bool) {
	if g == nil {
		return 0, false
	}

	capacity, ok := g.overQuota[key]

	return capacity, ok
}

// tunnelRejection reports the refusal recorded for the Gateway key, if any.
// Nil-safe.
func (g *infraGateways) tunnelRejection(key string) (tunnelownership.Rejection, bool) {
	if g == nil {
		return tunnelownership.Rejection{}, false
	}

	rejection, ok := g.rejected[key]

	return rejection, ok
}

// rejectionHolderSuffix qualifies a refusal for a TENANT-visible surface.
//
// It deliberately never names the holding Gateway. The refused tenant reads
// their own Gateway and route status, so naming the holder would hand them the
// namespace and name of a neighbour — the same cross-namespace disclosure this
// rule exists to prevent, in miniature. The operator gets both sides in the
// controller log, which tenants cannot read.
//
// The class tunnel is exempt: it is the operator's, its ID is already
// published in every Gateway's status for external-dns, and saying so is what
// makes the message actionable.
func rejectionHolderSuffix(rejection tunnelownership.Rejection) string {
	if rejection.IsClassTunnel {
		return " (it is the GatewayClass tunnel)"
	}

	return " (it is already in use)"
}

// unprovenClaimRouteMessage is the route-status twin of tunnelRejectionMessage
// for a claim Cloudflare did not confirm.
func unprovenClaimRouteMessage(rejection tunnelownership.Rejection) string {
	const tail = "; the route is not programmed (see the Gateway's Accepted condition)"

	if rejection.Proof == tunnelownership.ProofUnknown {
		return "the Gateway's claim on tunnel " + rejection.TunnelID +
			" could not be checked with Cloudflare and is retried" + tail
	}

	return "Cloudflare did not confirm the Gateway's claim on tunnel " + rejection.TunnelID + tail
}

// transientKeys returns the sorted Gateway keys whose resolve failure was
// transient (retryable). Nil-safe.
func (g *infraGateways) transientKeys() []string {
	if g == nil {
		return nil
	}

	keys := make([]string, 0, len(g.transient))
	for key := range g.transient {
		keys = append(keys, key)
	}

	slices.Sort(keys)

	return keys
}

// isResolved reports whether the key is a Gateway that opted in and resolved
// to its own data plane (and therefore its own partition). Nil-safe.
func (g *infraGateways) isResolved(key string) bool {
	if g == nil {
		return false
	}

	_, ok := g.resolved[key]

	return ok
}

// managedInfraGateways lists every Gateway on a GatewayClass this controller
// owns that has opted into a dedicated data plane.
//
// It exists so the partitioner and the claim collector cannot disagree on which
// Gateways are in scope. A Gateway one of them sees and the other does not is
// how the layers reach different verdicts about the same tunnel: arbitration
// that never hears a claim cannot refuse it, and a partition built without it
// serves its routes anyway.
//
// A Gateway being deleted stays listed until it is gone. Its plane is removed
// by owner GC, which under the default background propagation starts only once
// the object is gone, so dropping it at DeletionTimestamp would release its
// tunnel and its slot while a finalizer keeps its connector serving, and
// partitionGatewaysFor would send its routes to the shared partition.
func managedInfraGateways(
	ctx context.Context,
	cli client.Client,
	controllerName string,
) ([]*gatewayv1.Gateway, error) {
	return managedGateways(ctx, cli, controllerName, true)
}

// managedGateways lists the managed Gateways with a dedicated data plane,
// through their own parametersRef or their class's default (infra), or the
// ones served from the shared plane (!infra).
func managedGateways(
	ctx context.Context,
	cli client.Client,
	controllerName string,
	infra bool,
) ([]*gatewayv1.Gateway, error) {
	classConfigs, err := managedClassConfigs(ctx, cli, controllerName)
	if err != nil {
		return nil, errors.Wrap(err, "listing managed gateway classes")
	}

	var gateways gatewayv1.GatewayList
	if err := cli.List(ctx, &gateways); err != nil {
		return nil, errors.Wrap(err, "listing gateways")
	}

	out := make([]*gatewayv1.Gateway, 0, len(gateways.Items))

	for i := range gateways.Items {
		gateway := &gateways.Items[i]
		if managed, dedicated := usesDedicatedPlane(gateway, classConfigs); managed && dedicated == infra {
			out = append(out, gateway)
		}
	}

	return out, nil
}

// resolveInfraGateways returns the per-sync view of every managed Gateway
// opted into a dedicated data plane, keyed "namespace/name". A Gateway whose
// parametersRef does not resolve lands in the broken set (not an error): its
// routes then belong to no partition — deliberately not served anywhere,
// fail closed — and the Gateway reconciler surfaces InvalidParameters on its
// status.
func (s *RouteSyncer) resolveInfraGateways(ctx context.Context) (*infraGateways, error) {
	gateways, err := managedInfraGateways(ctx, s.Client, s.ControllerName)
	if err != nil {
		return nil, err
	}

	logger := logging.FromContext(ctx)
	out := &infraGateways{
		resolved:  make(map[string]*infraGateway),
		broken:    make(map[string]bool),
		transient: make(map[string]bool),
		listed:    gateways,
	}

	// Per-Gateway data planes disabled for the installation: every opted-in
	// Gateway is refused as a whole, BEFORE any resolve — resolving would read
	// the Gateway's connector-token Secret, which the scoped Secret cache
	// cannot see, and fail noisily on every sync. Refused, not broken: the
	// verdict is deterministic (the Gateway reconciler carries it as
	// Accepted=False/PerGatewayDataPlanesDisabled), and refused routes are
	// served from no partition rather than falling back to the shared plane.
	if s.PerGatewayPlanesDisabled {
		out.refused = make(map[string]bool, len(gateways))
		for _, gateway := range gateways {
			out.refused[gateway.Namespace+"/"+gateway.Name] = true
		}

		return out, nil
	}

	for _, gateway := range gateways {
		key := gateway.Namespace + "/" + gateway.Name

		perGateway, resolveErr := s.ConfigResolver.ResolveForGateway(ctx, gateway)
		if resolveErr != nil || perGateway == nil {
			// DELIBERATE: transient resolve failures land in broken alongside
			// deterministic ErrInvalidParameters ones. For an isolation
			// feature, fail-closed is the right bias — serving a tenant's
			// routes from a possibly-wrong plane during a blip is worse than
			// briefly not programming route CHANGES (the running data plane
			// keeps its last pushed config either way). The Gateway
			// reconciler still distinguishes the classes for status.
			logger.Warn("per-gateway configuration did not resolve; failing the gateway's routes closed",
				"gateway", key, "error", resolveErr)

			out.broken[key] = true

			// A retryable (non-deterministic) failure is a blip, not a config
			// error: mark it transient so the push cache is retained and the
			// reconcile requeues. A deterministic ErrInvalidParameters (or a
			// nil perGateway with no error) stays evict-and-wait-for-status.
			if resolveErr != nil && !errors.Is(resolveErr, config.ErrInvalidParameters) {
				out.transient[key] = true
			}

			continue
		}

		out.resolved[key] = &infraGateway{
			gateway:    *gateway,
			perGateway: perGateway,
		}
	}

	return out, nil
}

// partitionRoutes assigns every ACCEPTED route to its data-plane
// partition(s): the partition of each opted-in Gateway it is accepted on,
// plus the shared partition when it is accepted on at least one non-opted-in
// Gateway. A multi-parent route appears in each relevant partition. The
// shared partition always exists (the shared plane must converge to an empty
// config when no routes remain) and comes first; infra partitions follow in
// sorted key order for deterministic output.
func partitionRoutes(
	httpResult *httpRouteResult,
	grpcResult *grpcRouteResult,
	infra *infraGateways,
) []routePartition {
	byKey := emptyPartitions(infra)

	for i := range httpResult.accepted {
		route := &httpResult.accepted[i]
		routeKey := route.Namespace + "/" + route.Name

		for key, gateways := range partitionGatewaysFor(httpResult.bindings[routeKey], infra) {
			partition := byKey[key]
			partition.HTTPRoutes = append(partition.HTTPRoutes, httpResult.accepted[i])
			partition.CertParents.http = addGatewayKeys(partition.CertParents.http, routeKey, gateways...)
		}
	}

	for i := range grpcResult.accepted {
		route := &grpcResult.accepted[i]
		routeKey := route.Namespace + "/" + route.Name

		for key, gateways := range partitionGatewaysFor(grpcResult.bindings[routeKey], infra) {
			partition := byKey[key]
			partition.GRPCRoutes = append(partition.GRPCRoutes, grpcResult.accepted[i])
			partition.CertParents.grpc = addGatewayKeys(partition.CertParents.grpc, routeKey, gateways...)
		}
	}

	keys := make([]string, 0, len(byKey))

	for key := range byKey {
		if key != sharedPartitionKey {
			keys = append(keys, key)
		}
	}

	slices.Sort(keys)

	partitions := make([]routePartition, 0, len(byKey))
	partitions = append(partitions, *byKey[sharedPartitionKey])

	for _, key := range keys {
		partitions = append(partitions, *byKey[key])
	}

	return partitions
}

// partitionGatewaysFor maps a route's accepted Gateways onto partition keys:
// every RESOLVED infra Gateway contributes its own key; a BROKEN or REFUSED
// infra Gateway contributes nothing at all (fail closed — falling back to shared
// would leak the tenant's hostnames into another data plane); any accepted
// non-infra Gateway contributes the shared key (once). Each key maps to the
// Gateways that contributed it, which are the ones that partition serves.
func partitionGatewaysFor(binding routeBindingInfo, infra *infraGateways) map[string][]string {
	byPartition := make(map[string][]string, len(binding.acceptedGateways))

	for gatewayKey := range binding.acceptedGateways {
		switch {
		case infra.isResolved(gatewayKey):
			byPartition[gatewayKey] = append(byPartition[gatewayKey], gatewayKey)
		case infra.isBroken(gatewayKey), infra.isRefused(gatewayKey):
			// Opted in but unresolvable or refused: serve nowhere.
		default:
			byPartition[sharedPartitionKey] = append(byPartition[sharedPartitionKey], gatewayKey)
		}
	}

	return byPartition
}

// routeUnion accumulates the routes, deduplicated by namespace/name, and the
// certificate parents of every partition on one tunnel.
type routeUnion struct {
	http     []gatewayv1.HTTPRoute
	grpc     []gatewayv1.GRPCRoute
	seenHTTP map[string]bool
	seenGRPC map[string]bool
	parents  clientCertParents
	sealed   []sealedRoute
}

func (union *routeUnion) add(partition *routePartition) {
	union.sealed = append(union.sealed, partition.Sealed...)

	for routeIdx := range partition.HTTPRoutes {
		key := partition.HTTPRoutes[routeIdx].Namespace + "/" + partition.HTTPRoutes[routeIdx].Name
		if union.seenHTTP[key] {
			continue
		}

		union.seenHTTP[key] = true

		union.http = append(union.http, partition.HTTPRoutes[routeIdx])
	}

	for routeIdx := range partition.GRPCRoutes {
		key := partition.GRPCRoutes[routeIdx].Namespace + "/" + partition.GRPCRoutes[routeIdx].Name
		if union.seenGRPC[key] {
			continue
		}

		union.seenGRPC[key] = true

		union.grpc = append(union.grpc, partition.GRPCRoutes[routeIdx])
	}

	union.parents = union.parents.merge(partition.CertParents)
}

// unionPartitionRoutes rewrites each partition's route set to the UNION of
// all partitions sharing its tunnel. Cloudflare load-balances a tunnel's
// requests across ALL its connectors, so every data plane on one tunnel must
// know every route of that tunnel — otherwise a request landing on the
// "wrong" plane's connector 404s nondeterministically. Partitions on
// distinct tunnels keep their disjoint configs: that distinctness IS the
// isolation, and merging only happens when the operator already chose to
// share a tunnel.
func unionPartitionRoutes(partitions []routePartition, sharedTunnelID string) []routePartition {
	tunnelOf := func(partition *routePartition) string {
		if partition.PerGateway != nil {
			return partition.PerGateway.TunnelID
		}

		return sharedTunnelID
	}

	unions := make(map[string]*routeUnion)

	for i := range partitions {
		partition := &partitions[i]
		tunnelID := tunnelOf(partition)

		union, ok := unions[tunnelID]
		if !ok {
			union = &routeUnion{seenHTTP: make(map[string]bool), seenGRPC: make(map[string]bool)}
			unions[tunnelID] = union
		}

		union.add(partition)
	}

	out := make([]routePartition, len(partitions))

	// Every partition on the same tunnel shares ONE union slice (read-only):
	// the merged route set is identical for all of them. Treat these slices as
	// immutable downstream — an in-place sort or filter would mutate every
	// sibling partition's view. Copy before mutating if you ever need to.
	for i := range partitions {
		out[i] = partitions[i]
		union := unions[tunnelOf(&partitions[i])]
		out[i].HTTPRoutes = union.http
		out[i].GRPCRoutes = union.grpc
		out[i].CertParents = union.parents
		out[i].Sealed = union.sealed
	}

	return out
}

// partitionDisplay renders partition keys for logs.
func partitionDisplay(partitions []routePartition) string {
	keys := make([]string, 0, len(partitions))
	for i := range partitions {
		keys = append(keys, partitions[i].Key)
	}

	return strings.Join(keys, ",")
}

// applyGatewayRefusals drops every opted-in Gateway refused as a whole
// (routebinding.GatewayRefused) and records it in refused. Such a Gateway
// admits no route and the infra reconciler removes its plane, so it gets no
// partition. Recorded rather than only dropped: a route still bound to it,
// when the refusal lands between route binding and this listing, must be
// served nowhere instead of falling back to the shared plane.
func applyGatewayRefusals(infra *infraGateways) {
	for _, gateway := range infra.listed {
		if _, refused := routebinding.GatewayRefused(gateway); !refused {
			continue
		}

		key := gateway.Namespace + "/" + gateway.Name

		if infra.refused == nil {
			infra.refused = make(map[string]bool)
		}

		infra.refused[key] = true
		delete(infra.resolved, key)
		delete(infra.transient, key)
	}
}

// listenerFilterPlan is what this plane's config build needs about listener
// filters: the tunnel claims for every binding, the plane's own Gateway as the
// chain Gateway when it is alone on its tunnel, and the sealed routes.
func (partition *routePartition) listenerFilterPlan() *listenerFilterPlan {
	plan := &listenerFilterPlan{sealed: partition.Sealed, exclusive: partition.ExclusiveGateways}
	if partition.Exclusive {
		plan.chainGateway = partition.Gateway
	}

	return plan
}

// emptyPartitions returns the shared partition and one per resolved dedicated
// Gateway, keyed like partitionRoutes, with no routes yet.
func emptyPartitions(infra *infraGateways) map[string]*routePartition {
	var exclusive map[string]bool
	if infra != nil {
		exclusive = infra.exclusive
	}

	byKey := map[string]*routePartition{
		sharedPartitionKey: {Key: sharedPartitionKey, ExclusiveGateways: exclusive},
	}

	if infra == nil {
		return byKey
	}

	for key, entry := range infra.resolved {
		byKey[key] = &routePartition{
			Key:               key,
			Gateway:           &entry.gateway,
			PerGateway:        entry.perGateway,
			Exclusive:         infra.exclusive[key],
			ExclusiveGateways: exclusive,
		}
	}

	return byKey
}

// tunnelGatewayKeys groups every opted-in Gateway by the tunnel it resolves
// to. It is built from the Gateways rather than from the partitions so that
// membership does not depend on a partition existing: emptyPartitions seeds
// one per resolved Gateway today, but a Gateway with no routes has to count
// on its tunnel whatever the partitioner does.
func tunnelGatewayKeys(infra *infraGateways) map[string][]string {
	out := make(map[string][]string)

	if infra == nil {
		return out
	}

	for key, gateway := range infra.resolved {
		if gateway == nil || gateway.perGateway == nil {
			continue
		}

		tunnel := gateway.perGateway.TunnelID
		out[tunnel] = append(out[tunnel], key)
	}

	for tunnel := range out {
		slices.Sort(out[tunnel])
	}

	return out
}

// tunnelIDOf is the tunnel a partition is served on: its own for a dedicated
// plane, the shared tunnel for the shared one.
func tunnelIDOf(partition *routePartition, shared *config.ResolvedConfig) string {
	if partition.PerGateway != nil {
		return partition.PerGateway.TunnelID
	}

	if shared == nil {
		return ""
	}

	return shared.TunnelID
}
