package controller

import (
	"context"
	"sync"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/logging"
)

const (
	eventReasonPerGatewayEgressUnrestricted = "PerGatewayEgressUnrestricted"
	eventActionAdviseEgress                 = "AdviseEgress"
)

// EgressAdvisory remembers the classes already told that their dedicated
// planes have open egress while the shared proxy's is restricted.
type EgressAdvisory struct {
	mu sync.Mutex
	// A class is removed when it is seen restricting egress; one deleted
	// while open keeps its entry until the controller restarts.
	advised map[string]struct{}
}

// first records the class's state and reports whether it has just become
// due for the advisory.
func (a *EgressAdvisory) first(className string, open bool) bool {
	a.mu.Lock()
	defer a.mu.Unlock()

	if !open {
		delete(a.advised, className)

		return false
	}

	if _, done := a.advised[className]; done {
		return false
	}

	if a.advised == nil {
		a.advised = map[string]struct{}{}
	}

	a.advised[className] = struct{}{}

	return true
}

// adviseOnEgress warns, once per class per process, that the shared proxy's
// egress restriction does not reach this class's dedicated data planes.
func (r *GatewayInfraReconciler) adviseOnEgress(ctx context.Context, gateway *gatewayv1.Gateway, restrictEgress bool) {
	if r.EgressAdvisory == nil {
		return
	}

	className := string(gateway.Spec.GatewayClassName)
	if !r.EgressAdvisory.first(className, !restrictEgress) {
		return
	}

	message := "GatewayClass \"" + className + "\": the shared proxy has restricted egress " +
		"(chart value proxy.networkPolicy.egressRestricted), but the dedicated data planes of this class do not; " +
		"set restrictPerGatewayEgress on its GatewayClassConfig to restrict them. " +
		"This is advisory and is repeated once after each controller restart"

	logging.FromContext(ctx).Warn(message, "gatewayClass", className, "gateway", gateway.Namespace+"/"+gateway.Name)

	if r.Recorder == nil {
		return
	}

	var gatewayClass gatewayv1.GatewayClass
	if err := r.Get(ctx, types.NamespacedName{Name: className}, &gatewayClass); err != nil {
		logging.FromContext(ctx).Debug("GatewayClass unreadable, egress advisory left to the log",
			"gatewayClass", className, "error", err)

		return
	}

	r.Recorder.Eventf(&gatewayClass, nil, corev1.EventTypeWarning,
		eventReasonPerGatewayEgressUnrestricted, eventActionAdviseEgress, "%s", message)
}
