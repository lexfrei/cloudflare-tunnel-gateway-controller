package controller

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/cockroachdb/errors"
	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/config"
	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/ingress"
	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/proxy"
)

// routeAccessor provides type-agnostic access to Gateway API route fields
// needed for status updates. The obj field is used for Get/Update calls,
// while the accessor functions read from the populated object.
type routeAccessor struct {
	obj         client.Object
	parentRefs  func() []gatewayv1.ParentReference
	routeStatus func() *gatewayv1.RouteStatus
	generation  func() int64
	ruleCount   func() int
}

// routeStatusUpdateParams holds the common parameters for updating route status.
type routeStatusUpdateParams struct {
	k8sClient      client.Client
	controllerName string
	// acceptedOverride, when non-nil, downgrades an otherwise-Accepted route to
	// Accepted=False with this reason/message. The GRPCRoute reconciler sets it
	// for gRPC served over an explicit quic tunnel (cloudflared drops HTTP
	// trailers over QUIC, so grpc-status is lost). A sync error or a binding
	// rejection is a more specific problem and takes precedence, so the override
	// only applies when the route would otherwise be Accepted=True.
	acceptedOverride *acceptedConditionOverride
	// diagnostics are the converter's per-route findings about config that will
	// not be served exactly as written (e.g. unsupported filters). The status
	// writer turns them into an Accepted=False override (when
	// every rule is wholly unservable) or a PartiallyInvalid=True condition
	// (when only some rules/backends are affected and the route still serves).
	diagnostics []proxy.RouteDiagnostic
	// ruleCount is the number of rules in the route spec. It lets the status
	// writer tell "every rule is unservable" (Accepted=False) apart from "some
	// rules dropped" (PartiallyInvalid=True).
	ruleCount int
	// reconciledGeneration is the route's metadata.generation at the time this
	// reconcile read the spec and computed its conclusions. It is used to skip
	// the write when a newer reconcile has already advanced our entries past it
	// (see conditionsStaleBy); the writer still stamps observedGeneration
	// from the freshly-fetched generation.
	reconciledGeneration int64
}

// acceptedConditionOverride carries the reason/message used to downgrade an
// otherwise-Accepted route condition to Accepted=False.
type acceptedConditionOverride struct {
	reason  string
	message string
}

// routeParentStatusMaxCount is the CRD cap on RouteStatus.Parents
// (+kubebuilder:validation:MaxItems=32 in shared_types.go). Exceeding it makes
// the Status().Update fail validation, so on overflow we truncate only our own
// entries and never the ones owned by other controllers.
const routeParentStatusMaxCount = 32

// updateRouteStatusGeneric updates the status of a route with per-parent binding conditions.
// It fetches a fresh copy, builds parent status entries, and writes the update with retry.
func updateRouteStatusGeneric(
	ctx context.Context,
	params *routeStatusUpdateParams,
	routeKey types.NamespacedName,
	newAccessor func() routeAccessor,
	bindingInfo routeBindingInfo,
	failedRefs []ingress.BackendRefError,
	syncErr error,
) error {
	// Compute managed class names once outside the retry loop.
	// The set does not change between retries (conflict retries happen in milliseconds).
	// A failing list MUST propagate: with a nil set every parentRef would look
	// foreign, the write would wipe our own RouteParentStatus entries, and a
	// transient apiserver hiccup would masquerade as "this controller manages
	// nothing here". Requeue instead, exactly like a failing fresh Get.
	classNames, classErr := managedClassNames(ctx, params.k8sClient, params.controllerName)
	if classErr != nil {
		return errors.Wrap(classErr, "failed to get managed class names for route status update")
	}

	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		return updateRouteParentStatuses(
			ctx, params, routeKey, newAccessor(), classNames, bindingInfo, failedRefs, syncErr,
		)
	})

	return errors.Wrap(err, "failed to update route status after retries")
}

// updateRouteParentStatuses fetches a fresh route, builds parent statuses, and writes the update.
func updateRouteParentStatuses(
	ctx context.Context,
	params *routeStatusUpdateParams,
	routeKey types.NamespacedName,
	accessor routeAccessor,
	classNames map[string]bool,
	bindingInfo routeBindingInfo,
	failedRefs []ingress.BackendRefError,
	syncErr error,
) error {
	// A route deleted since the sync read it has no status left to write.
	if err := params.k8sClient.Get(ctx, routeKey, accessor.obj); err != nil {
		return errors.Wrap(client.IgnoreNotFound(err), "failed to get fresh route")
	}

	now := metav1.Now()
	routeStatus := accessor.routeStatus()
	priorParents := routeStatus.Parents

	// Gateway API requires updating only RouteParentStatus entries whose
	// controllerName matches ours, and MUST NOT touch entries owned by other
	// controllers co-managing this Route. Keep foreign entries verbatim and
	// rebuild only our own below. Mirrors the BackendTLSPolicy ancestor-status
	// writer (backendtlspolicy_controller.go updateStatus).
	foreignEntries, priorOwn, stale := partitionPriorParents(priorParents, params.controllerName, params.reconciledGeneration)
	if stale {
		// A newer reconcile already advanced our entry past the generation we
		// reconciled; skip the write and let that reconcile own the status
		// (Gateway API MUST NOT overwrite a condition stamped with a newer
		// observedGeneration).
		return nil
	}

	// ruleCount comes from the freshly-fetched spec so the diagnostic
	// aggregation can tell "every rule unservable" from "some rules dropped".
	params.ruleCount = accessor.ruleCount()

	ours := make([]gatewayv1.RouteParentStatus, 0, len(accessor.parentRefs()))

	for refIdx, ref := range accessor.parentRefs() {
		parentStatus, keepPrior := resolveParentRefStatus(
			ctx, params, accessor, ref, refIdx, classNames, now, bindingInfo, failedRefs, syncErr,
		)

		switch {
		case keepPrior:
			ours = append(ours, priorEntryFor(priorOwn, ref, accessor.obj.GetNamespace())...)
		case parentStatus != nil:
			parentStatus.Conditions = mergeOwnParentConditions(priorOwn, parentStatus)
			keepPriorResolvedRefs(priorOwn, parentStatus)
			ours = append(ours, *parentStatus)
		}
	}

	// Reserve the foreign controllers' slots first and truncate only our own
	// entries on overflow — other controllers' status MUST NOT be dropped.
	available := max(routeParentStatusMaxCount-len(foreignEntries), 0)
	if len(ours) > available {
		ours = ours[:available]
	}

	combined := ours
	combined = append(combined, foreignEntries...)

	if apiequality.Semantic.DeepEqual(priorParents, combined) {
		return nil
	}

	routeStatus.Parents = combined

	return updateStatusUnlessGone(ctx, params.k8sClient, accessor.obj, "route")
}

// updateStatusUnlessGone writes obj's status. obj being deleted since it was
// read is not an error: there is no status left to write and nothing to retry.
// Every other error, a conflict included, is returned as before.
func updateStatusUnlessGone(ctx context.Context, cli client.Client, obj client.Object, kind string) error {
	err := cli.Status().Update(ctx, obj)
	if apierrors.IsNotFound(err) {
		return nil
	}

	return errors.Wrap(err, "failed to update "+kind+" status")
}

// partitionPriorParents splits a route's currently-stored Parents into the
// foreign entries (owned by other controllers, copied verbatim) and this
// controller's own prior entries (kept below so the rebuilt entries can
// preserve each condition's LastTransitionTime when its Status is unchanged).
// It reports stale=true when a newer reconcile already advanced our own
// status past reconciledGeneration; the caller must then skip the write
// entirely rather than return a partial (nil, nil) partition.
func partitionPriorParents(
	priorParents []gatewayv1.RouteParentStatus,
	controllerName string,
	reconciledGeneration int64,
) ([]gatewayv1.RouteParentStatus, []gatewayv1.RouteParentStatus, bool) {
	foreign := make([]gatewayv1.RouteParentStatus, 0, len(priorParents))
	own := make([]gatewayv1.RouteParentStatus, 0, len(priorParents))

	for _, parent := range priorParents {
		if string(parent.ControllerName) != controllerName {
			foreign = append(foreign, parent)

			continue
		}

		if conditionsStaleBy(reconciledGeneration, isControllerOwnedRouteParentConditionType, parent.Conditions) {
			return nil, nil, true
		}

		own = append(own, parent)
	}

	return foreign, own, false
}

// mergeOwnParentConditions merges a freshly built parent entry's conditions
// over the prior entry for the SAME parentRef, if one exists, so an unchanged
// condition keeps its LastTransitionTime instead of being restamped every
// sync. A parentRef with no prior entry (new attachment) keeps its freshly
// stamped conditions untouched.
func mergeOwnParentConditions(priorOwn []gatewayv1.RouteParentStatus, desired *gatewayv1.RouteParentStatus) []metav1.Condition {
	for i := range priorOwn {
		if parentRefIdentityEqual(priorOwn[i].ParentRef, desired.ParentRef) {
			return preserveRouteParentConditionTransitions(priorOwn[i].Conditions, desired.Conditions)
		}
	}

	return desired.Conditions
}

// keepPriorResolvedRefs copies the prior entry's ResolvedRefs condition into
// a freshly built entry that carries none, which buildParentStatus leaves out
// only when a reference could not be evaluated.
func keepPriorResolvedRefs(priorOwn []gatewayv1.RouteParentStatus, desired *gatewayv1.RouteParentStatus) {
	conditionType := string(gatewayv1.RouteConditionResolvedRefs)
	if meta.FindStatusCondition(desired.Conditions, conditionType) != nil {
		return
	}

	for i := range priorOwn {
		if !parentRefIdentityEqual(priorOwn[i].ParentRef, desired.ParentRef) {
			continue
		}

		// Right after Accepted, where buildParentStatus puts it, so keeping
		// the condition does not reorder the entry.
		if prior := meta.FindStatusCondition(priorOwn[i].Conditions, conditionType); prior != nil {
			desired.Conditions = slices.Insert(desired.Conditions, 1, *prior)
		}

		return
	}
}

// refsUndecided reports whether a backend reference of the route could not be
// evaluated, by the ingress builder or by the proxy converter.
func refsUndecided(failedRefs []ingress.BackendRefError, diagnostics []proxy.RouteDiagnostic) bool {
	return slices.ContainsFunc(failedRefs, func(ref ingress.BackendRefError) bool { return ref.Undecided }) ||
		slices.ContainsFunc(diagnostics, func(diag proxy.RouteDiagnostic) bool {
			return diag.Target == proxy.DiagnosticResolvedRefs && diag.Reason == routeReasonRefsUndecided
		})
}

// parentRefIdentityEqual reports whether two parentRef entries, as normalized
// by buildParentStatus, refer to the same parent. Namespace is never nil in a
// built entry (buildParentStatus always resolves and sets it), but
// Group/Kind/SectionName/Port default to nil when the route omitted them.
func parentRefIdentityEqual(left, right gatewayv1.ParentReference) bool {
	return ptrValueEqual(left.Group, right.Group) &&
		ptrValueEqual(left.Kind, right.Kind) &&
		ptrValueEqual(left.Namespace, right.Namespace) &&
		left.Name == right.Name &&
		ptrValueEqual(left.SectionName, right.SectionName) &&
		ptrValueEqual(left.Port, right.Port)
}

// ptrValueEqual compares two pointers by pointed-to value, treating a nil on
// either side as equal only when the other side is also nil.
func ptrValueEqual[T comparable](left, right *T) bool {
	if left == nil || right == nil {
		return left == right
	}

	return *left == *right
}

// priorEntryFor returns this controller's existing entry for ref, if there is
// one, so a pass that cannot read the ref's Gateway leaves it as it was.
func priorEntryFor(priorOwn []gatewayv1.RouteParentStatus, ref gatewayv1.ParentReference, routeNamespace string) []gatewayv1.RouteParentStatus {
	normalized := statusParentRef(ref, routeNamespace)

	for i := range priorOwn {
		if parentRefIdentityEqual(priorOwn[i].ParentRef, normalized) {
			return priorOwn[i : i+1]
		}
	}

	return nil
}

// resolveParentRefStatus builds a RouteParentStatus for a single parentRef,
// or returns nil if the ref doesn't belong to a managed Gateway (directly or
// via a ListenerSet attached to one). keepPrior reports that the ref's Gateway
// could not be read: the status writer then keeps whatever entry the ref
// already has, since external-dns reads it and a read failure says nothing
// about the parent.
func resolveParentRefStatus(
	ctx context.Context,
	params *routeStatusUpdateParams,
	accessor routeAccessor,
	ref gatewayv1.ParentReference,
	refIdx int,
	classNames map[string]bool,
	now metav1.Time,
	bindingInfo routeBindingInfo,
	failedRefs []ingress.BackendRefError,
	syncErr error,
) (*gatewayv1.RouteParentStatus, bool) {
	managed, err := parentRefSelectsManagedGateway(ctx, params.k8sClient, ref, accessor.obj.GetNamespace(), classNames)
	if err != nil {
		return nil, true
	}

	if !managed {
		return nil, false
	}

	parentStatus := buildParentStatus(
		ref, accessor.obj.GetNamespace(), params.controllerName,
		accessor.generation(), now,
		bindingInfo, refIdx,
		failedRefs, syncErr,
		params.acceptedOverride,
		params.diagnostics, params.ruleCount,
	)

	return &parentStatus, false
}

// parentRefSelectsManagedGateway returns true when a route parentRef
// ultimately targets a Gateway managed by this controller — either directly
// (Kind=Gateway) or via a ListenerSet whose parent Gateway is managed. A ref
// whose Group is set to anything other than the Gateway API group, "" (the
// core group) included, returns false so a foreign-group name collision
// cannot poison the route's status.parents entries. A Gateway or ListenerSet
// that could not be read returns the error.
func parentRefSelectsManagedGateway(
	ctx context.Context,
	cli client.Client,
	ref gatewayv1.ParentReference,
	routeNamespace string,
	classNames map[string]bool,
) (bool, error) {
	gateway, found, err := lookupParentGatewayFromRef(ctx, cli, ref, routeNamespace)
	if err != nil || !found {
		return false, err
	}

	return classNames[string(gateway.Spec.GatewayClassName)], nil
}

// statusParentRef is the parentRef as a status entry records it: the route's
// own namespace filled in when the ref leaves it unset. The status writer
// matches prior entries by this form, so both build it here.
func statusParentRef(ref gatewayv1.ParentReference, routeNamespace string) gatewayv1.ParentReference {
	namespace := gatewayv1.Namespace(routeNamespace)
	if ref.Namespace != nil {
		namespace = *ref.Namespace
	}

	return gatewayv1.ParentReference{
		Group:       ref.Group,
		Kind:        ref.Kind,
		Namespace:   &namespace,
		Name:        ref.Name,
		Port:        ref.Port,
		SectionName: ref.SectionName,
	}
}

// buildParentStatus constructs a RouteParentStatus entry for a single parent
// ref. routeNamespace fills in the ref's namespace when it leaves it unset.
func buildParentStatus(
	ref gatewayv1.ParentReference,
	routeNamespace string,
	controllerName string,
	generation int64,
	now metav1.Time,
	bindingInfo routeBindingInfo,
	refIdx int,
	failedRefs []ingress.BackendRefError,
	syncErr error,
	acceptedOverride *acceptedConditionOverride,
	diagnostics []proxy.RouteDiagnostic,
	ruleCount int,
) gatewayv1.RouteParentStatus {
	diagnostics = diagnosticsForParent(diagnostics, bindingInfo, refIdx)

	// Derive the Accepted override and the optional PartiallyInvalid condition
	// from the converter diagnostics. A caller-supplied override (e.g. the
	// GRPCRoute reconciler's gRPC-over-quic case) is more specific, so it wins
	// over a diagnostic-derived whole-route override.
	diagOverride, partiallyInvalid := diagnosticConditions(diagnostics, ruleCount, generation, now)
	if acceptedOverride == nil {
		acceptedOverride = diagOverride
	}

	accepted := buildAcceptedCondition(generation, now, bindingInfo, refIdx, syncErr, acceptedOverride)

	conditions := []metav1.Condition{accepted}

	// A reference that could not be evaluated decides nothing: the writer
	// keeps the previous ResolvedRefs condition.
	if !refsUndecided(failedRefs, diagnostics) {
		conditions = append(conditions, buildResolvedRefsCondition(generation, now, failedRefs, diagnostics))
	}

	// PartiallyInvalid is only meaningful when the route is otherwise accepted —
	// the spec mandates it be set only to True, alongside Accepted=True. If the
	// whole route was rejected, the rejection already tells the full story.
	if partiallyInvalid != nil && accepted.Status == metav1.ConditionTrue {
		conditions = append(conditions, *partiallyInvalid)
	}

	// Same gating for the shadowed condition: only an accepted route can be
	// meaningfully "shadowed" — a rejected route is not programmed at all.
	if shadowed := buildShadowedCondition(diagnostics, generation, now); shadowed != nil &&
		accepted.Status == metav1.ConditionTrue {
		conditions = append(conditions, *shadowed)
	}

	// Same gating: a push failure or a shared tunnel is only meaningful for a
	// route that was otherwise accepted — a rejected route is not programmed.
	if pushed := buildDiagnosticCondition(diagnostics, proxy.DiagnosticProxyConfigPush,
		routeConditionProxyConfigPushed, metav1.ConditionFalse, proxyConfigPushedReason(diagnostics),
		generation, now); pushed != nil && accepted.Status == metav1.ConditionTrue {
		conditions = append(conditions, *pushed)
	}

	if shared := buildDiagnosticCondition(diagnostics, proxy.DiagnosticTunnelShared,
		routeConditionTunnelShared, metav1.ConditionTrue, tunnelSharedReason(diagnostics),
		generation, now); shared != nil && accepted.Status == metav1.ConditionTrue {
		conditions = append(conditions, *shared)
	}

	return gatewayv1.RouteParentStatus{
		ParentRef:      statusParentRef(ref, routeNamespace),
		ControllerName: gatewayv1.GatewayController(controllerName),
		Conditions:     conditions,
	}
}

// diagnosticsForParent keeps the diagnostics that apply to one parent entry.
// A diagnostic about a data plane (a push failure, a parent not evaluated, a
// shared tunnel, a shadowed rule) holds only for the parents that plane serves,
// so it is kept only when its partition serves this parent. A diagnostic about
// the route's own spec holds for every parent and is always kept.
func diagnosticsForParent(
	diagnostics []proxy.RouteDiagnostic,
	bindingInfo routeBindingInfo,
	refIdx int,
) []proxy.RouteDiagnostic {
	partition := bindingInfo.parentPartitions[refIdx]
	kept := make([]proxy.RouteDiagnostic, 0, len(diagnostics))

	for i := range diagnostics {
		if !dataPlaneDiagnostic(diagnostics[i].Target) || diagnostics[i].Partition == partition {
			kept = append(kept, diagnostics[i])
		}
	}

	return kept
}

// dataPlaneDiagnostic reports whether a diagnostic target describes one data
// plane rather than the route's spec.
func dataPlaneDiagnostic(target proxy.DiagnosticTarget) bool {
	switch target {
	case proxy.DiagnosticProxyConfigPush, proxy.DiagnosticTunnelShared, proxy.DiagnosticShadowed:
		return true
	case proxy.DiagnosticAccepted, proxy.DiagnosticResolvedRefs, proxy.DiagnosticEvent:
		return false
	}

	return false
}

// diagnosticConditions derives, from the converter's per-route Accepted-target
// diagnostics, either an Accepted=False override (when every
// rule of the route is wholly unservable) or a PartiallyInvalid=True condition
// (when only some rules or backend fractions are affected and the route still
// serves the rest). Returns (nil, nil) when there are no Accepted-target
// diagnostics. At most one of the two results is non-nil.
func diagnosticConditions(
	diagnostics []proxy.RouteDiagnostic,
	ruleCount int,
	generation int64,
	now metav1.Time,
) (*acceptedConditionOverride, *metav1.Condition) {
	var accepted []proxy.RouteDiagnostic

	wholeRuleIdx := make(map[int]struct{})

	for i := range diagnostics {
		diag := &diagnostics[i]
		if diag.Target != proxy.DiagnosticAccepted {
			continue
		}

		accepted = append(accepted, *diag)

		if diag.WholeRule {
			wholeRuleIdx[diag.RuleIndex] = struct{}{}
		}
	}

	if len(accepted) == 0 {
		return nil, nil
	}

	// Every rule wholly unservable → the route cannot be served at all.
	if ruleCount > 0 && len(wholeRuleIdx) >= ruleCount {
		return &acceptedConditionOverride{
			reason:  wholeRouteRejectionReason(accepted),
			message: droppedConfigMessage(accepted, false),
		}, nil
	}

	// Otherwise some rules/backends are dropped but the route still serves.
	return nil, &metav1.Condition{
		Type:               string(gatewayv1.RouteConditionPartiallyInvalid),
		Status:             metav1.ConditionTrue,
		ObservedGeneration: generation,
		LastTransitionTime: now,
		Reason:             string(gatewayv1.RouteReasonUnsupportedValue),
		Message:            droppedConfigMessage(accepted, true),
	}
}

// wholeRouteRejectionReason is IncompatibleFilters when that is the only cause
// behind the rejection, and UnsupportedValue otherwise.
func wholeRouteRejectionReason(accepted []proxy.RouteDiagnostic) string {
	for i := range accepted {
		if accepted[i].Reason != string(gatewayv1.RouteReasonIncompatibleFilters) {
			return string(gatewayv1.RouteReasonUnsupportedValue)
		}
	}

	return string(gatewayv1.RouteReasonIncompatibleFilters)
}

// buildShadowedCondition aggregates Shadowed-target diagnostics into one
// Status=True condition (present only when at least one pair is shadowed —
// absence IS the cleared state, since our parent-status entries are fully
// rebuilt each sync). Duplicate messages are deduplicated; order is preserved.
func buildShadowedCondition(
	diagnostics []proxy.RouteDiagnostic,
	generation int64,
	now metav1.Time,
) *metav1.Condition {
	return buildDiagnosticCondition(diagnostics, proxy.DiagnosticShadowed,
		routeConditionShadowed, metav1.ConditionTrue, routeReasonShadowed, generation, now)
}

// tunnelSharedReason picks the TunnelShared condition reason: across
// namespaces when any of the route's shares crosses one, since that is the
// share that crosses a tenant boundary, within one namespace otherwise.
func tunnelSharedReason(diagnostics []proxy.RouteDiagnostic) string {
	for i := range diagnostics {
		if diag := &diagnostics[i]; diag.Target == proxy.DiagnosticTunnelShared && diag.Reason == routeReasonTunnelSharedAcrossNamespaces {
			return routeReasonTunnelSharedAcrossNamespaces
		}
	}

	return routeReasonTunnelSharedWithinNamespace
}

// proxyConfigPushedReason names why ProxyConfigPushed is False: a failed push,
// unless every diagnostic behind it is a parent that could not be evaluated.
func proxyConfigPushedReason(diagnostics []proxy.RouteDiagnostic) string {
	for i := range diagnostics {
		if diag := &diagnostics[i]; diag.Target == proxy.DiagnosticProxyConfigPush && diag.Reason != routeReasonParentNotEvaluated {
			return routeReasonProxyConfigPushFailed
		}
	}

	return routeReasonParentNotEvaluated
}

// buildDiagnosticCondition aggregates the messages of all diagnostics with the
// given target into one condition (deduped, order-preserved). It returns nil
// when no diagnostic carries that target — absence IS the cleared state, since
// parent-status entries are fully rebuilt each sync. Shared by every
// informational route condition derived from a single diagnostic target
// (Shadowed, ProxyConfigPushed, TunnelShared).
func buildDiagnosticCondition(
	diagnostics []proxy.RouteDiagnostic,
	target proxy.DiagnosticTarget,
	conditionType string,
	status metav1.ConditionStatus,
	reason string,
	generation int64,
	now metav1.Time,
) *metav1.Condition {
	messages := make([]string, 0, len(diagnostics))
	seen := make(map[string]struct{})

	for i := range diagnostics {
		diag := &diagnostics[i]

		if diag.Target != target {
			continue
		}

		if _, ok := seen[diag.Message]; ok {
			continue
		}

		seen[diag.Message] = struct{}{}
		messages = append(messages, diag.Message)
	}

	if len(messages) == 0 {
		return nil
	}

	return &metav1.Condition{
		Type:               conditionType,
		Status:             status,
		ObservedGeneration: generation,
		LastTransitionTime: now,
		Reason:             reason,
		Message:            truncateConditionMessage(strings.Join(messages, " | ")),
	}
}

// conditionMessageMaxLength is metav1.Condition's Message MaxLength. A joined
// multi-pair message past it fails CRD validation for the WHOLE status
// update, losing Accepted/ResolvedRefs along with the diagnostic.
const conditionMessageMaxLength = 32768

// conditionTruncationMarker signals a cut message; its length is reserved from
// the cap so the marked result still fits.
const conditionTruncationMarker = "..."

// truncateConditionMessage caps a condition message at the metav1 limit.
func truncateConditionMessage(msg string) string {
	return truncateUTF8(msg, conditionMessageMaxLength)
}

// truncateUTF8 caps msg at maxLen bytes, marking the cut. The cut backs up to a
// rune boundary: condition messages carry multi-byte runes (3-byte em-dashes in
// shadow/diagnostic basis strings), and a raw byte slice through one yields
// invalid UTF-8 that the apiserver rejects — failing the WHOLE status update,
// the exact outcome this guard prevents. Shared by every condition-message
// writer (route diagnostics AND Gateway/GatewayClassConfig status) so the
// rune-safety cannot regress in one path while holding in another.
func truncateUTF8(msg string, maxLen int) string {
	if len(msg) <= maxLen {
		return msg
	}

	// Totality guard: a cap at or below the marker length has no room for any
	// content, so just return the marker (also avoids a negative slice index).
	// Unreachable with the real caps (256 / 32768); cheap insurance.
	if maxLen <= len(conditionTruncationMarker) {
		return conditionTruncationMarker
	}

	cut := maxLen - len(conditionTruncationMarker)
	for cut > 0 && !utf8.RuneStart(msg[cut]) {
		cut--
	}

	return msg[:cut] + conditionTruncationMarker
}

// droppedConfigMessage builds the human-facing condition message for a set of
// Accepted-target diagnostics. When partial is true the message starts with the
// "Dropped Rule" prefix the Gateway API spec mandates for the drop-rule
// PartiallyInvalid approach and lists the affected rule indices; the per-cause
// detail follows so the operator sees both which rules and why.
func droppedConfigMessage(diagnostics []proxy.RouteDiagnostic, partial bool) string {
	ruleIdx := make([]int, 0, len(diagnostics))
	seenIdx := make(map[int]struct{})

	details := make([]string, 0, len(diagnostics))
	seenMsg := make(map[string]struct{})

	for i := range diagnostics {
		diag := &diagnostics[i]

		if _, ok := seenIdx[diag.RuleIndex]; !ok {
			seenIdx[diag.RuleIndex] = struct{}{}

			ruleIdx = append(ruleIdx, diag.RuleIndex)
		}

		if _, ok := seenMsg[diag.Message]; !ok {
			seenMsg[diag.Message] = struct{}{}

			details = append(details, diag.Message)
		}
	}

	slices.Sort(ruleIdx)

	idxStrs := make([]string, 0, len(ruleIdx))
	for _, idx := range ruleIdx {
		idxStrs = append(idxStrs, strconv.Itoa(idx))
	}

	detail := strings.Join(details, " ")
	if !partial {
		return truncateConditionMessage(detail)
	}

	return truncateConditionMessage("Dropped Rule " + strings.Join(idxStrs, ", ") + ": " + detail)
}

// perParentSyncErr resolves the sync error for a single parentRef. The global
// syncErr (early-error path, before partitioning) applies to every parent,
// while a per-Gateway data-plane refusal overrides it for that parent only —
// so a healthy parent of a multi-parent route stays Accepted when a sibling
// parent's Gateway is refused.
// The first result reports whether the error is the parent's own.
func perParentSyncErr(bindingInfo routeBindingInfo, refIdx int, globalErr error) (bool, error) {
	gwKey, ok := bindingInfo.parentGateways[refIdx]
	if !ok {
		return false, globalErr
	}

	if perParent, present := bindingInfo.syncErrByGateway[gwKey]; present {
		return true, perParent
	}

	return false, globalErr
}

// syncErrRetried reports whether a parent's sync error is retried by the
// controller on its own, so the parent is not yet reconciled. A per-parent
// refusal says so by its type. The global error of a sync that failed before
// partitioning is retried unless it names an invalid configuration.
func syncErrRetried(err error, perParent bool) bool {
	if perParent {
		return errors.HasType(err, notYetReconciledError{})
	}

	return !errors.Is(err, config.ErrInvalidParameters)
}

func buildAcceptedCondition(
	generation int64,
	now metav1.Time,
	bindingInfo routeBindingInfo,
	refIdx int,
	syncErr error,
	override *acceptedConditionOverride,
) metav1.Condition {
	status := metav1.ConditionTrue
	reason := string(gatewayv1.RouteReasonAccepted)
	message := routeAcceptedMessage

	if bindingResult, hasBinding := bindingInfo.bindingResults[refIdx]; hasBinding && !bindingResult.Accepted {
		// A binding result that is not accepted outranks a sync error. A
		// rejection (e.g. HostnameNotPermitted) means the route never binds to
		// this parent, so it is never programmed regardless of tunnel health,
		// and its specific reason must not be masked by a generic Pending. A
		// parent that could not be evaluated is already Pending, and the sync
		// that recorded it is retried.
		status = metav1.ConditionFalse
		if bindingResult.Incomplete {
			status = metav1.ConditionUnknown
		}

		reason = string(bindingResult.Reason)
		message = bindingResult.Message
	} else if perParent, effectiveErr := perParentSyncErr(bindingInfo, refIdx, syncErr); effectiveErr != nil {
		status = metav1.ConditionFalse
		if syncErrRetried(effectiveErr, perParent) {
			status = metav1.ConditionUnknown
		}

		reason = string(gatewayv1.RouteReasonPending)
		// Bounded in practice (Cloudflare-API / sentinel strings), but route it
		// through the same cap as the diagnostic/shadowed paths for consistency
		// and to stay rune-safe under the metav1 Message limit regardless.
		message = truncateConditionMessage(effectiveErr.Error())
	} else if override != nil {
		// The route binds fine but cannot be served as written (e.g. gRPC over an
		// explicit quic tunnel). Lowest precedence: a binding rejection or sync
		// error above is the more specific problem.
		status = metav1.ConditionFalse
		reason = override.reason
		message = override.message
	}

	return metav1.Condition{
		Type:               string(gatewayv1.RouteConditionAccepted),
		Status:             status,
		ObservedGeneration: generation,
		LastTransitionTime: now,
		Reason:             reason,
		Message:            message,
	}
}

func buildResolvedRefsCondition(
	generation int64,
	now metav1.Time,
	failedRefs []ingress.BackendRefError,
	diagnostics []proxy.RouteDiagnostic,
) metav1.Condition {
	status := metav1.ConditionTrue
	reason := string(gatewayv1.RouteReasonResolvedRefs)
	message := resolvedRefsMessage

	switch {
	case len(failedRefs) > 0:
		// A hard unresolved backend reference (missing Service, bad kind/port,
		// unauthorized cross-namespace) is the most fundamental problem and
		// outranks softer converter diagnostics. Gateway API spec requires
		// specific reasons like InvalidKind, RefNotPermitted, BackendNotFound.
		status = metav1.ConditionFalse
		reason = failedRefs[0].Reason

		if reason == "" {
			reason = string(gatewayv1.RouteReasonRefNotPermitted)
		}

		message = buildFailedRefsMessage(failedRefs)
	default:
		// Otherwise fold in any ResolvedRefs-target converter diagnostic (e.g. a
		// backend declaring a TLS appProtocol with no BackendTLSPolicy, or an
		// unrecognised appProtocol). These reach the status only via the
		// converter — the ingress builder does not see them.
		if diag, ok := firstResolvedRefsDiagnostic(diagnostics); ok {
			status = metav1.ConditionFalse
			reason = diag.Reason

			if reason == "" {
				reason = string(gatewayv1.RouteReasonUnsupportedProtocol)
			}

			message = diag.Message
		}
	}

	return metav1.Condition{
		Type:               string(gatewayv1.RouteConditionResolvedRefs),
		Status:             status,
		ObservedGeneration: generation,
		LastTransitionTime: now,
		Reason:             reason,
		Message:            message,
	}
}

// firstResolvedRefsDiagnostic returns the first ResolvedRefs-target diagnostic,
// if any. The status writer surfaces it on the ResolvedRefs condition. A single
// condition carries one reason/message, so when a route has several ResolvedRefs
// problems (e.g. a dropped mirror and an unpoliced TLS appProtocol) only the
// first is surfaced on the condition — the rest remain in the converter logs.
// This mirrors the existing failedRefs[0] behaviour for the ingress-builder
// reasons; the Accepted/PartiallyInvalid path, by contrast, does aggregate all
// of its messages.
func firstResolvedRefsDiagnostic(diagnostics []proxy.RouteDiagnostic) (proxy.RouteDiagnostic, bool) {
	for i := range diagnostics {
		diag := &diagnostics[i]

		if diag.Target == proxy.DiagnosticResolvedRefs {
			return *diag, true
		}
	}

	return proxy.RouteDiagnostic{}, false
}

// Event reason / action tokens for a benign config override. Kubernetes Events
// require CamelCase machine-readable reason and action tokens distinct from the
// human-readable note.
// Dedicated condition type for a route whose (hostname, match) pairs are
// shadowed by a higher-precedence route (#474). Domain-prefixed: the Gateway
// API reserves the bare condition namespace, and the spec defines no
// route-to-route hostname ownership — same-hostname routes merge legally, so
// Accepted stays True and this condition is the observability surface.
const (
	routeConditionShadowed = "cf.k8s.lex.la/RouteShadowed"
	// routeReasonShadowed aliases the proxy's diagnostic reason so the two
	// declarations cannot drift — the shadow detector stamps it on the
	// diagnostic, the status writer mirrors it onto the condition.
	routeReasonShadowed = proxy.ReasonHostnameMatchShadowed
)

// Dedicated condition types for per-Gateway data-plane problems that leave the
// route Accepted (valid spec, tunnel document written) but unserved or
// un-isolated. Domain-prefixed for the same reason as RouteShadowed: the Gateway
// API reserves the bare condition namespace and defines no condition for these.
const (
	// routeConditionProxyConfigPushed is set False when the controller could not
	// push this route's config to its data plane for a SUSTAINED run of attempts
	// (#487) — the proxy serves 502 until the push recovers — or when a parent
	// of the route could not be evaluated, so the route serves only what its
	// other parents lend. It clears on the first sync without either (parent
	// status is rebuilt each sync).
	routeConditionProxyConfigPushed  = "cf.k8s.lex.la/ProxyConfigPushed"
	routeReasonProxyConfigPushFailed = "ProxyConfigPushFailed"
	// routeReasonParentNotEvaluated sets the same condition False when a parent
	// of the route could not be evaluated. The route serves only the hostnames
	// its other parents lend, and is left out of its data plane's config when
	// none lends one.
	routeReasonParentNotEvaluated = "ParentNotEvaluated"
	// routeReasonRefsUndecided marks a ResolvedRefs diagnostic derived from an
	// input that could not be read: a reference's ReferenceGrants, or a
	// backend's TLS, appProtocol or client-certificate settings. It never
	// reaches a condition: the status writer keeps the previous ResolvedRefs
	// verdict instead.
	routeReasonRefsUndecided = "RefsUndecided"
	// routeConditionTunnelShared is set True when this route's per-Gateway data
	// plane shares one Cloudflare Tunnel with another dedicated Gateway (#488).
	// Across namespaces that requires the operator's allowSharedTunnels opt-in,
	// since the claim is otherwise refused; within one namespace it is permitted.
	// Neither is isolation, so this surfaces the collapsed boundary instead of
	// leaving it only in a log line. The reason says which of the two it is.
	routeConditionTunnelShared              = "cf.k8s.lex.la/TunnelShared"
	routeReasonTunnelSharedAcrossNamespaces = "TunnelSharedAcrossNamespaces"
	routeReasonTunnelSharedWithinNamespace  = "TunnelSharedWithinNamespace"
)

const (
	eventReasonConfigOverridden = "ConfigOverridden"
	eventActionConvert          = "Convert"
	// eventReasonRouteShadowed marks the Warning Event mirror of the
	// RouteShadowed condition, so collision visibility also lands in
	// `kubectl events` and event-driven alerting.
	eventReasonRouteShadowed = "RouteShadowed"
	eventActionRouteSync     = "Sync"
	// eventReasonTunnelShared mirrors the TunnelShared condition as a Warning
	// Event so a tunnel share (#488) also surfaces in `kubectl events` and
	// event-driven alerting. The ProxyConfigPushed mirror takes its reason from
	// the condition (proxyConfigPushedReason).
	eventReasonTunnelShared = "TunnelShared"

	// Event reason / action tokens for the GRPCRoute edge-toggle breadcrumb (see
	// emitGRPCEdgeHint). The Cloudflare zone gRPC toggle is dashboard-only with no
	// API to read, so the controller cannot validate it; this Normal Event is the
	// only in-cluster signal an operator gets when the edge 403s application/grpc.
	eventReasonGRPCEdgeProxyingRequired = "GRPCEdgeProxyingRequired"
	eventActionVerifyEdgeConfig         = "VerifyEdgeConfig"
)

// emitDiagnosticEvents emits a Kubernetes Event for each Event-target
// diagnostic — benign overrides that applied successfully but ignored or
// superseded a hint (e.g. an appProtocol cleartext hint overridden by a
// BackendTLSPolicy, or a ResponseHeaderModifier that strips a WebSocket
// handshake header). These have no standard Gateway API condition, so an Event
// is the surface. Non-Event diagnostics are skipped — they drive conditions.
// A nil recorder is a no-op so reconcilers constructed without one (e.g. in
// unit tests) do not panic.
func emitDiagnosticEvents(recorder events.EventRecorder, route runtime.Object, diagnostics []proxy.RouteDiagnostic) {
	if recorder == nil {
		return
	}

	// A route living in several data-plane partitions converts once per
	// partition, so identical diagnostics can repeat; emit each distinct
	// (target, message) once per sync.
	seen := make(map[string]struct{}, len(diagnostics))

	for i := range diagnostics {
		diag := &diagnostics[i]

		dedupeKey := string(diag.Target) + "\x00" + diag.Message
		if _, duplicate := seen[dedupeKey]; duplicate {
			continue
		}

		seen[dedupeKey] = struct{}{}

		switch diag.Target {
		case proxy.DiagnosticEvent:
			eventType := diag.EventType
			if eventType != corev1.EventTypeWarning {
				eventType = corev1.EventTypeNormal
			}

			// Eventf treats the note as a format string. diag.Message is already
			// fully formatted (and may contain a literal %), so pass it as a "%s"
			// argument rather than as the format itself.
			recorder.Eventf(route, nil, eventType, eventReasonConfigOverridden, eventActionConvert, "%s", diag.Message)
		case proxy.DiagnosticShadowed:
			// Mirror the RouteShadowed condition as a Warning Event so the
			// collision also surfaces in `kubectl events` and event alerting.
			recorder.Eventf(route, nil, corev1.EventTypeWarning, eventReasonRouteShadowed, eventActionRouteSync, "%s", diag.Message)
		case proxy.DiagnosticProxyConfigPush:
			// Mirror the ProxyConfigPushed=False condition (#487).
			recorder.Eventf(route, nil, corev1.EventTypeWarning, proxyConfigPushedReason([]proxy.RouteDiagnostic{*diag}),
				eventActionRouteSync, "%s", diag.Message)
		case proxy.DiagnosticTunnelShared:
			// Mirror the TunnelShared=True condition (#488).
			recorder.Eventf(route, nil, corev1.EventTypeWarning, eventReasonTunnelShared, eventActionRouteSync, "%s", diag.Message)
		case proxy.DiagnosticAccepted, proxy.DiagnosticResolvedRefs:
			// Condition-driving targets; no Event surface.
		}
	}
}

func buildFailedRefsMessage(failedRefs []ingress.BackendRefError) string {
	var msgBuilder strings.Builder

	msgBuilder.WriteString("Backend references not permitted: ")

	for i := range failedRefs {
		if i > 0 {
			msgBuilder.WriteString(", ")
		}

		msgBuilder.WriteString(failedRefs[i].BackendNS + "/" + failedRefs[i].BackendName)
	}

	return msgBuilder.String()
}

// routeStatusEntry represents a single route that needs status update.
//
// Partial-failure isolation (#479) is per parent, not per route: the binding's
// syncErrByGateway carries each parent's data-plane refusal, so a
// multi-parent route reports Pending only on the refused parents.
// The global syncErr below covers the early-error path (sync failed before
// partitioning), where every parent goes Pending.
type routeStatusEntry struct {
	name        string
	namespace   string
	bindingInfo routeBindingInfo
	failedRefs  []ingress.BackendRefError
	diagnostics []proxy.RouteDiagnostic
	update      func(ctx context.Context, bindingInfo routeBindingInfo, failedRefs []ingress.BackendRefError, diagnostics []proxy.RouteDiagnostic, syncErr error) error
}

// updateRoutesStatus iterates over route entries and updates status for each.
// Returns the first error encountered (for requeue with backoff).
func updateRoutesStatus(
	ctx context.Context,
	logger interface{ Error(msg string, args ...any) },
	entries []routeStatusEntry,
	syncErr error,
) error {
	var firstErr error

	for i := range entries {
		entry := &entries[i]

		if err := entry.update(ctx, entry.bindingInfo, entry.failedRefs, entry.diagnostics, syncErr); err != nil {
			logger.Error("failed to update route status", "error", err, "route", entry.namespace+"/"+entry.name)

			if firstErr == nil {
				firstErr = err
			}
		}
	}

	return firstErr
}

// filterFailedRefs returns failed backend refs that belong to the specified route.
func filterFailedRefs(allFailedRefs []ingress.BackendRefError, routeNamespace, routeName string) []ingress.BackendRefError {
	var result []ingress.BackendRefError

	for i := range allFailedRefs {
		if allFailedRefs[i].RouteNamespace == routeNamespace && allFailedRefs[i].RouteName == routeName {
			result = append(result, allFailedRefs[i])
		}
	}

	return result
}

// filterDiagnostics returns converter diagnostics that belong to the specified route.
func filterDiagnostics(all []proxy.RouteDiagnostic, routeKind, routeNamespace, routeName string) []proxy.RouteDiagnostic {
	var result []proxy.RouteDiagnostic

	for i := range all {
		diag := &all[i]

		if diag.Kind == routeKind && diag.Namespace == routeNamespace && diag.Name == routeName {
			result = append(result, *diag)
		}
	}

	return result
}

func newHTTPRouteAccessor() routeAccessor {
	route := &gatewayv1.HTTPRoute{}

	return routeAccessor{
		obj:         route,
		parentRefs:  func() []gatewayv1.ParentReference { return route.Spec.ParentRefs },
		routeStatus: func() *gatewayv1.RouteStatus { return &route.Status.RouteStatus },
		generation:  func() int64 { return route.Generation },
		ruleCount:   func() int { return len(route.Spec.Rules) },
	}
}

func newGRPCRouteAccessor() routeAccessor {
	route := &gatewayv1.GRPCRoute{}

	return routeAccessor{
		obj:         route,
		parentRefs:  func() []gatewayv1.ParentReference { return route.Spec.ParentRefs },
		routeStatus: func() *gatewayv1.RouteStatus { return &route.Status.RouteStatus },
		generation:  func() int64 { return route.Generation },
		ruleCount:   func() int { return len(route.Spec.Rules) },
	}
}

// kindHTTPRouteDiag and kindGRPCRouteDiag are the RouteDiagnostic.Kind values.
const (
	kindHTTPRouteDiag = "HTTPRoute"
	kindGRPCRouteDiag = "GRPCRoute"
)

// holdsOwnParentStatus reports whether any status.parents entry was written by
// controllerName.
func holdsOwnParentStatus(parents []gatewayv1.RouteParentStatus, controllerName string) bool {
	return slices.ContainsFunc(parents, func(parent gatewayv1.RouteParentStatus) bool {
		return string(parent.ControllerName) == controllerName
	})
}

// requestsHoldingOwnStatus returns a request for every route carrying a
// status.parents entry written by controllerName.
func requestsHoldingOwnStatus(routes []Route, controllerName string) []reconcile.Request {
	var requests []reconcile.Request

	for _, route := range routes {
		if holdsOwnParentStatus(route.GetParentStatuses(), controllerName) {
			requests = append(requests, reconcile.Request{Namespace: route.GetNamespace(), Name: route.GetName()})
		}
	}

	return requests
}

// releaseOwnParentStatus removes controllerName's status.parents entries from a
// route that names no Gateway this controller manages. RouteParentStatus asks
// controllers to clean up their entries once they are no longer needed, and
// nothing else visits such a route again. A parent that cannot be read leaves
// the entries in place and returns the error, since a failed read says nothing
// about whether the route is still ours.
func releaseOwnParentStatus(
	ctx context.Context,
	cli client.Client,
	controllerName string,
	key types.NamespacedName,
	newAccessor func() routeAccessor,
) error {
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		accessor := newAccessor()
		if err := cli.Get(ctx, key, accessor.obj); err != nil {
			return errors.Wrap(client.IgnoreNotFound(err), "failed to get route")
		}

		routeStatus := accessor.routeStatus()
		if !holdsOwnParentStatus(routeStatus.Parents, controllerName) {
			return nil
		}

		ours, err := namesManagedGateway(ctx, cli, controllerName, accessor.parentRefs(), key.Namespace)
		if err != nil || ours {
			return err
		}

		routeStatus.Parents = slices.DeleteFunc(routeStatus.Parents, func(parent gatewayv1.RouteParentStatus) bool {
			return string(parent.ControllerName) == controllerName
		})

		return updateStatusUnlessGone(ctx, cli, accessor.obj, "route")
	})

	return errors.Wrap(err, "failed to release route parent status")
}

// namesManagedGateway reports whether any parentRef resolves to a Gateway
// managed by controllerName, returning the error of any parent that could not
// be read.
func namesManagedGateway(
	ctx context.Context,
	cli client.Client,
	controllerName string,
	parentRefs []gatewayv1.ParentReference,
	routeNamespace string,
) (bool, error) {
	for _, ref := range parentRefs {
		gateway, found, err := lookupParentGatewayFromRef(ctx, cli, ref, routeNamespace)
		if err != nil {
			return false, err
		}

		if !found {
			continue
		}

		managed, err := gatewayIsManaged(ctx, cli, controllerName, gateway)
		if err != nil || managed {
			return managed, err
		}
	}

	return false, nil
}

// parentRefAcceptedInStatus reports whether the route's status holds an
// Accepted=True entry written by controllerName for ref.
func parentRefAcceptedInStatus(
	parents []gatewayv1.RouteParentStatus,
	ref gatewayv1.ParentReference,
	routeNamespace, controllerName string,
) bool {
	want := statusParentRef(ref, routeNamespace)

	return slices.ContainsFunc(parents, func(parent gatewayv1.RouteParentStatus) bool {
		return string(parent.ControllerName) == controllerName &&
			parentRefIdentityEqual(parent.ParentRef, want) &&
			meta.IsStatusConditionTrue(parent.Conditions, string(gatewayv1.RouteConditionAccepted))
	})
}
