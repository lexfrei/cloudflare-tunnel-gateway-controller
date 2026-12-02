package controller

import (
	"context"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cockroachdb/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/cfmetrics"
	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/config"
	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/tunnelownership"
)

// gatewayRefusal is one way a Gateway ends up Accepted=False: a configuration
// error its producer builds, or, with a nil err, every own listener invalid.
type gatewayRefusal struct {
	name string
	err  error
}

// gatewayRefusals lists every way a Gateway is refused.
// TestGatewayRefusalsCoverEveryProducer pins the configuration errors to their
// call sites.
func gatewayRefusals() []gatewayRefusal {
	return []gatewayRefusal{
		{name: "frontend validation", err: errFrontendValidationRefused},
		{name: "unsupported address", err: errors.Mark(errors.New("unsupported"), errUnsupportedAddress)},
		{name: "invalid parameters", err: config.MarkInvalidParameters(errors.New("bad parametersRef"))},
		{name: "class conflict", err: config.MarkInvalidParameters(errors.Mark(errors.New("conflict"), errClassConfigConflict))},
		{name: "tunnel policy", err: config.MarkInvalidParameters(errors.New("bad tunnel policy"))},
		{name: "data-plane quota", err: dataPlaneQuotaError(1, false)},
		{name: "tunnel claim", err: tunnelRefusalError(tunnelownership.Rejection{TunnelID: "contested"})},
		{name: "per-Gateway planes disabled", err: planesDisabledError()},
		{name: "data-plane decision", err: config.MarkInvalidParameters(errors.New("unresolvable data plane"))},
		{name: "listeners not valid"},
	}
}

const configErrorTestTunnelHostname = "550e8400-e29b-41d4-a716-446655440000" + cfArgotunnelSuffix

// TestGatewayRefusal_AddressesAssigned walks every refusal × spec.addresses
// shape × data plane × prior address: a refused Gateway has no address assigned,
// whichever refusal ran. GEP-5093 (gateway-api v1.7.0, "Spec Semantics"): a
// retained address MUST NOT count as satisfaction of a spec entry.
func TestGatewayRefusal_AddressesAssigned(t *testing.T) {
	t.Parallel()

	hostname := new(gatewayv1.HostnameAddressType)
	ip := new(gatewayv1.IPAddressType)

	shapes := []struct {
		name      string
		addresses []gatewayv1.GatewaySpecAddress
	}{
		{name: "none"},
		{name: "hostname the tunnel serves", addresses: []gatewayv1.GatewaySpecAddress{{Type: hostname}}},
		{name: "hostname not matching", addresses: []gatewayv1.GatewaySpecAddress{{Type: hostname, Value: "gateway.example.com"}}},
		{name: "IP address", addresses: []gatewayv1.GatewaySpecAddress{{Type: ip}}},
		{name: "mixed", addresses: []gatewayv1.GatewaySpecAddress{{Type: hostname}, {Type: ip}}},
	}

	for _, refusal := range gatewayRefusals() {
		for _, shape := range shapes {
			for _, dedicated := range []bool{false, true} {
				for _, priorAddress := range []bool{false, true} {
					name := fmt.Sprintf("%s/%s/dedicated=%t/prior address=%t",
						refusal.name, shape.name, dedicated, priorAddress)

					t.Run(name, func(t *testing.T) {
						t.Parallel()

						updated := refuseGatewayFor(t, refusal.err, shape.addresses, dedicated, priorAddress)

						if refusal.err != nil {
							retained := priorAddress && (dedicated || errors.Is(refusal.err, errClassConfigConflict))
							assert.Equal(t, retained, len(updated.Status.Addresses) == 1, "address retained")
						}

						accepted := findCondition(updated.Status.Conditions, string(gatewayv1.GatewayConditionAccepted))
						require.NotNil(t, accepted)
						require.Equal(t, metav1.ConditionFalse, accepted.Status, "the Gateway must be refused")

						assigned := findCondition(updated.Status.Conditions, string(gatewayv1.GatewayConditionAddressesAssigned))
						require.NotNil(t, assigned)
						assert.Equal(t, metav1.ConditionFalse, assigned.Status)
						assert.Equal(t, string(gatewayv1.GatewayReasonAddressesNotAssigned), assigned.Reason)
						assert.Equal(t, updated.Generation, assigned.ObservedGeneration)
					})
				}
			}
		}
	}
}

// refuseGatewayFor writes the status of a refused Gateway: through
// setConfigErrorStatus for a configuration error, or by reconciling a Gateway
// whose only listener is invalid when configErr is nil.
func refuseGatewayFor(
	t *testing.T,
	configErr error,
	addresses []gatewayv1.GatewaySpecAddress,
	dedicated, priorAddress bool,
) gatewayv1.Gateway {
	t.Helper()

	objects := perGatewayStatusFixtures(t)

	var gateway *gatewayv1.Gateway

	for _, obj := range objects {
		if candidate, ok := obj.(*gatewayv1.Gateway); ok {
			gateway = candidate
		}
	}

	require.NotNil(t, gateway)

	gateway.Generation = 3
	gateway.Spec.Addresses = addresses

	if !dedicated {
		gateway.Spec.Infrastructure = nil
	}

	if priorAddress {
		gateway.Status.Addresses = []gatewayv1.GatewayStatusAddress{
			{Type: new(gatewayv1.HostnameAddressType), Value: configErrorTestTunnelHostname},
		}
	}

	if configErr == nil {
		gateway.Spec.Listeners = []gatewayv1.Listener{{Name: "tcp", Port: 9000, Protocol: gatewayv1.TCPProtocolType}}
	}

	fakeClient := setupGatewayFakeClient(objects...)
	reconciler := &GatewayReconciler{
		Client:         fakeClient,
		Scheme:         fakeClient.Scheme(),
		ControllerName: "test-controller",
		ConfigResolver: config.NewResolver(fakeClient, "default", cfmetrics.NewNoopCollector(), verifiedClaims()),
		ProxyImage:     "ghcr.io/example/proxy:v1.2.3",
	}

	ctx := context.Background()
	key := types.NamespacedName{Name: gateway.Name, Namespace: gateway.Namespace}

	if configErr != nil {
		require.NoError(t, reconciler.setConfigErrorStatus(ctx, gateway, configErr))
	} else {
		_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: key})
		require.NoError(t, err)
	}

	var updated gatewayv1.Gateway
	require.NoError(t, fakeClient.Get(ctx, key, &updated))

	return updated
}

// TestGatewayRefusalsCoverEveryProducer counts the GatewayReconciler call sites
// that write a configuration error, so a new refusal fails here until it has a
// row in gatewayRefusals. handleResolveError forwards to setConfigErrorStatus,
// so its own call there is not a producer.
func TestGatewayRefusalsCoverEveryProducer(t *testing.T) {
	t.Parallel()

	producers := 0

	for _, fn := range controllerFuncDecls(t) {
		if !receiverIs(fn, "GatewayReconciler") || fn.Name.Name == "handleResolveError" {
			continue
		}

		ast.Inspect(fn, func(node ast.Node) bool {
			if name, ok := calledName(node); ok && (name == "setConfigErrorStatus" || name == "handleResolveError") {
				producers++
			}

			return true
		})
	}

	configErrors := 0

	for _, refusal := range gatewayRefusals() {
		if refusal.err != nil {
			configErrors++
		}
	}

	assert.Equal(t, producers, configErrors,
		"a GatewayReconciler call site writes a configuration error without a row in gatewayRefusals")
}

// TestGatewayConditionsDecideAddressesAssignedOnce pins the structure that keeps
// AddressesAssigned in step with Accepted: every write of the Gateway conditions
// takes its AddressesAssigned from gatewayAddressesAssigned, and a Gateway
// Accepted condition is built only by the two functions whose verdict feeds it.
// A new producer of Accepted fails here until it is wired the same way.
func TestGatewayConditionsDecideAddressesAssignedOnce(t *testing.T) {
	t.Parallel()

	acceptedBuilders := map[string]bool{}
	writes := 0

	for _, fn := range controllerFuncDecls(t) {
		ast.Inspect(fn, func(node ast.Node) bool {
			switch typed := node.(type) {
			case *ast.CallExpr:
				if name, ok := calledName(typed); ok && name == "applyGatewayConditions" {
					writes++

					require.Len(t, typed.Args, 4, "applyGatewayConditions in %s", fn.Name.Name)

					arg, isCall := typed.Args[2].(*ast.CallExpr)
					argName, named := calledName(arg)
					assert.True(t, isCall && named && argName == "gatewayAddressesAssigned",
						"%s writes Gateway conditions with an AddressesAssigned not from gatewayAddressesAssigned", fn.Name.Name)
				}
			case *ast.KeyValueExpr:
				if key, isIdent := typed.Key.(*ast.Ident); isIdent && key.Name == "Type" &&
					strings.Contains(exprString(typed.Value), "GatewayConditionAccepted") {
					acceptedBuilders[fn.Name.Name] = true
				}
			}

			return true
		})
	}

	assert.Equal(t, 2, writes, "every write of the Gateway conditions must be checked here")
	assert.Equal(t, map[string]bool{"gatewayAcceptedCondition": true, "configErrorGatewayConditions": true}, acceptedBuilders,
		"a new builder of the Gateway Accepted condition must feed its verdict to gatewayAddressesAssigned")
}

func controllerFuncDecls(t *testing.T) []*ast.FuncDecl {
	t.Helper()

	files, err := filepath.Glob("*.go")
	require.NoError(t, err)

	fset := token.NewFileSet()

	var decls []*ast.FuncDecl

	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}

		src, readErr := os.ReadFile(file)
		require.NoError(t, readErr)

		parsed, parseErr := parser.ParseFile(fset, file, src, 0)
		require.NoError(t, parseErr)

		for _, decl := range parsed.Decls {
			if fn, ok := decl.(*ast.FuncDecl); ok {
				decls = append(decls, fn)
			}
		}
	}

	return decls
}

// calledName is the name of the function or method node calls.
func calledName(node ast.Node) (string, bool) {
	call, ok := node.(*ast.CallExpr)
	if !ok {
		return "", false
	}

	switch fun := call.Fun.(type) {
	case *ast.Ident:
		return fun.Name, true
	case *ast.SelectorExpr:
		return fun.Sel.Name, true
	default:
		return "", false
	}
}

func exprString(expr ast.Expr) string {
	var b strings.Builder

	ast.Inspect(expr, func(node ast.Node) bool {
		if ident, ok := node.(*ast.Ident); ok {
			b.WriteString(ident.Name + ".")
		}

		return true
	})

	return b.String()
}

func receiverIs(fn *ast.FuncDecl, typeName string) bool {
	if fn.Recv == nil || len(fn.Recv.List) == 0 {
		return false
	}

	star, ok := fn.Recv.List[0].Type.(*ast.StarExpr)
	if !ok {
		return false
	}

	ident, ok := star.X.(*ast.Ident)

	return ok && ident.Name == typeName
}
