package config

import (
	"context"

	"github.com/cockroachdb/errors"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/log"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/api/v1alpha1"
	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/logging"
	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/render"
	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/tunnel"
	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/tunnelownership"
)

// GatewayParametersRefKind is the Gateway.spec.infrastructure.parametersRef
// kind that opts a Gateway into a dedicated data plane.
const GatewayParametersRefKind = "GatewayConfig"

// Default Secret keys for the per-Gateway secrets, matching the chart's
// conventions for the shared proxy.
const (
	tunnelTokenSecretKey = "tunnel-token"
	authTokenSecretKey   = "auth-token"
	apiTokenSecretKey    = "api-token"
)

// ErrInvalidParameters classifies a Gateway whose
// infrastructure.parametersRef, or whose GatewayClass parametersRef chain,
// cannot be honoured for a DETERMINISTIC, user-fixable reason: unsupported
// group/kind, NotFound referents, a missing Secret key, an empty tunnelID, or
// a connector token that does not parse. The Gateway reconciler maps it onto
// Accepted=False with reason InvalidParameters, the condition shape the
// Gateway API recommends for this failure class.
// Transient infrastructure failures (apiserver timeouts, throttling) are
// deliberately NOT wrapped with this sentinel — they must keep their own
// identity so callers retry with backoff instead of blaming the user's spec.
var ErrInvalidParameters = errors.New("invalid Gateway spec.infrastructure.parametersRef")

var errNoDedicatedPlane = errors.New("no dedicated data plane")

// MarkInvalidParameters classifies err as ErrInvalidParameters without adding
// the sentinel's text, which names a Gateway's infrastructure ref, to its
// message. Both the standard library's errors.Is and cockroachdb's see the
// sentinel, where cockroachdb's errors.Mark is visible to cockroachdb only.
func MarkInvalidParameters(err error) error {
	return &invalidParametersError{cause: err}
}

// invalidParametersError is err classified as ErrInvalidParameters.
type invalidParametersError struct {
	cause error
}

func (e *invalidParametersError) Error() string {
	return e.cause.Error()
}

// Unwrap exposes both the cause and the sentinel.
func (e *invalidParametersError) Unwrap() []error {
	return []error{e.cause, ErrInvalidParameters}
}

// Cause exposes the cause to cockroachdb's single-cause traversal, which
// UnwrapAll, mark equality and the detail and redaction helpers use and which
// stops at a wrapper that has only the multi-error Unwrap.
func (e *invalidParametersError) Cause() error {
	return e.cause
}

// PerGatewayConfig is the resolution result for a Gateway opted into a
// dedicated data plane via infrastructure.parametersRef.
type PerGatewayConfig struct {
	// ResolvedConfig carries what the Cloudflare ingress sync needs: the API
	// token (override or class fallback) plus the tunnel identity PARSED from
	// the connector token — the tunnel always belongs to the token's account,
	// so AccountID is the token's account tag, never the class setting.
	ResolvedConfig

	// TunnelToken is the raw connector token handed to the rendered proxy
	// pods via their token Secret.
	TunnelToken string

	// TunnelTokenSecret names the token Secret (Gateway namespace) for watch
	// and rotation-hash purposes.
	TunnelTokenSecret types.NamespacedName

	// AuthToken optionally protects the per-Gateway proxy config API; the
	// controller authenticates its pushes with it. Empty = no auth.
	AuthToken string

	// GatewayConfig is the source object carrying the render knobs
	// (replicas, autoscaling, resources, image).
	GatewayConfig *v1alpha1.GatewayConfig

	// RestrictEgress is the class's restrictPerGatewayEgress.
	RestrictEgress bool
}

// DataPlaneRef returns the parametersRef a Gateway's data plane resolves
// from: the Gateway's own, or else the GatewayConfig its class names as the
// default. Nil means the shared data plane. The Gateway's own ref is returned
// unvalidated: an unsupported group/kind is still an opt-in attempt and must
// surface as InvalidParameters rather than fall back to the shared plane.
func DataPlaneRef(
	gateway *gatewayv1.Gateway,
	classConfig *v1alpha1.GatewayClassConfig,
) *gatewayv1.LocalParametersReference {
	if gateway.Spec.Infrastructure != nil && gateway.Spec.Infrastructure.ParametersRef != nil {
		return gateway.Spec.Infrastructure.ParametersRef
	}

	if classConfig == nil {
		return nil
	}

	name := classConfig.Spec.DefaultGatewayConfigName()
	if name == "" {
		return nil
	}

	return &gatewayv1.LocalParametersReference{
		Group: ParametersRefGroup, Kind: GatewayParametersRefKind, Name: name,
	}
}

// UsesDedicatedPlane reports whether the Gateway is served by a data plane of
// its own, through its parametersRef or its class's default.
func (r *Resolver) UsesDedicatedPlane(ctx context.Context, gateway *gatewayv1.Gateway) (bool, error) {
	ref, _, err := r.dataPlaneRef(ctx, gateway)

	return ref != nil, err
}

// dataPlaneRef is DataPlaneRef with the class read when the Gateway names no
// GatewayConfig itself; the bool reports that the ref is the class default.
func (r *Resolver) dataPlaneRef(
	ctx context.Context,
	gateway *gatewayv1.Gateway,
) (*gatewayv1.LocalParametersReference, bool, error) {
	if ref := DataPlaneRef(gateway, nil); ref != nil {
		return ref, false, nil
	}

	className := string(gateway.Spec.GatewayClassName)

	gatewayClass, err := r.readGatewayClass(ctx, className)
	if err != nil {
		return nil, false, classError(className, err)
	}

	classConfig, err := r.readClassConfig(ctx, gatewayClass.Spec.ParametersRef)
	if err != nil {
		return nil, false, classError(className, err)
	}

	ref := DataPlaneRef(gateway, classConfig)

	return ref, ref != nil, nil
}

// classRestrictsEgress reports the class's restrictPerGatewayEgress, refusing
// it as InvalidParameters when this controller cannot render the policy: a
// plane rendered without it would run with the open egress the class rules
// out. A class that cannot be read is classified as for the tunnel policy, so
// a GatewayClassConfig that is missing, perhaps mid-apply, is retried rather
// than refused.
func (r *Resolver) classRestrictsEgress(ctx context.Context, gateway *gatewayv1.Gateway) (bool, error) {
	className := string(gateway.Spec.GatewayClassName)

	gatewayClass, err := r.readGatewayClass(ctx, className)
	if err != nil {
		return false, tunnelPolicyError(className, err)
	}

	classConfig, err := r.readClassConfig(ctx, gatewayClass.Spec.ParametersRef)
	if err != nil {
		return false, tunnelPolicyError(className, err)
	}

	if !classConfig.Spec.RestrictPerGatewayEgress {
		return false, nil
	}

	// Kept short: the condition message is cut at its length limit, and the
	// GatewayClass, hence its config, is named on the Gateway already.
	if r.perGatewayEgressProblem != "" {
		return false, errors.Wrapf(ErrInvalidParameters,
			"restrictPerGatewayEgress is not enforced: %s; "+
				"a running data plane is not restricted by it and keeps its previous NetworkPolicy",
			r.perGatewayEgressProblem)
	}

	return true, nil
}

// ResolveForGateway resolves the per-Gateway data-plane configuration. A
// Gateway served by the shared plane (see DataPlaneRef) returns (nil, nil) — shared
// mode, byte-for-byte the pre-existing behaviour. Resolution failures caused
// by the referenced material classify as ErrInvalidParameters (see the
// sentinel's doc for the status mapping).
func (r *Resolver) ResolveForGateway(
	ctx context.Context,
	gateway *gatewayv1.Gateway,
) (*PerGatewayConfig, error) {
	base, err := r.resolveStatusConfig(ctx, gateway)
	if err != nil || base == nil {
		return base, err
	}

	authToken, err := r.readAuthToken(ctx, gateway, base.GatewayConfig)
	if err != nil {
		return nil, err
	}

	base.AuthToken = authToken

	return base, nil
}

// parseGatewayTunnelToken parses a per-Gateway connector token and checks that
// its account tag is a Cloudflare account ID. The tag is copied into Cloudflare
// API requests — the claim check and the tunnel-document write — and the
// tenant writes it, so anything else is refused before either request is made.
// Neither error quotes the token: it reaches the tenant-readable status.
func parseGatewayTunnelToken(token string, secretName types.NamespacedName) (*tunnel.Token, error) {
	parsed, err := tunnel.ParseTunnelToken(token)
	if err != nil {
		return nil, errors.Wrapf(ErrInvalidParameters,
			"tunnel token in secret %s/%s does not parse: %v", secretName.Namespace, secretName.Name, err)
	}

	if !tunnel.IsAccountTag(parsed.AccountTag) {
		return nil, errors.Wrapf(ErrInvalidParameters,
			"tunnel token in secret %s/%s has an account tag that is not a Cloudflare account ID",
			secretName.Namespace, secretName.Name)
	}

	return parsed, nil
}

// ResolveStatusConfigForGateway resolves everything the Gateway STATUS path
// needs — the ResolvedConfig (tunnel identity + API token), the source
// GatewayConfig, and the connector token — but NOT the config-API auth token.
// The auth token's Secret is generated by the infra reconciler, so reading it
// on the status path would fail transiently during the bootstrap window between
// opt-in and the Secret's creation, leaving the Gateway with NO status
// conditions until the Secret lands. Status reporting must not depend on a
// render-side Secret it never consumes. Returns (nil, nil) for shared mode,
// like ResolveForGateway.
func (r *Resolver) ResolveStatusConfigForGateway(
	ctx context.Context,
	gateway *gatewayv1.Gateway,
) (*PerGatewayConfig, error) {
	return r.resolveStatusConfig(ctx, gateway)
}

// resolveStatusConfig is the shared core: it resolves the ResolvedConfig and
// the connector token but leaves AuthToken empty. ResolveForGateway layers the
// auth-token read on top; ResolveStatusConfigForGateway returns it as-is.
func (r *Resolver) resolveStatusConfig(
	ctx context.Context,
	gateway *gatewayv1.Gateway,
) (*PerGatewayConfig, error) {
	ref, fromClass, err := r.dataPlaneRef(ctx, gateway)
	if err != nil || ref == nil {
		return nil, err
	}

	restrictEgress, err := r.classRestrictsEgress(ctx, gateway)
	if err != nil {
		return nil, err
	}

	gwConfig, err := r.getGatewayConfig(ctx, gateway, ref, fromClass)
	if err != nil {
		return nil, err
	}

	token, tokenSecretName, err := r.readTunnelToken(ctx, gateway.Namespace, gwConfig)
	if err != nil {
		return nil, err
	}

	parsed, err := parseGatewayTunnelToken(token, tokenSecretName)
	if err != nil {
		return nil, err
	}

	apiToken, err := r.resolveGatewayAPIToken(ctx, gateway, gwConfig)
	if err != nil {
		return nil, err
	}

	// A dedicated data plane is refused without an API credential. Its tunnel
	// claim can only be verified against Cloudflare, and serving the plane on
	// an unverifiable claim would let a fabricated token capture another
	// tenant's routes; unlike a transient Secret blip this never heals on its
	// own, so it is a deterministic spec problem, not a retry.
	if apiToken == "" {
		return nil, errors.Wrapf(ErrInvalidParameters,
			"per-Gateway data planes need a Cloudflare API credential to verify their tunnel claim, "+
				"and neither GatewayConfig %s/%s nor the GatewayClassConfig of class %q names one: "+
				"in no-API mode only the shared data plane is available, "+
				"or set GatewayConfig.spec.cloudflareCredentialsSecretRef",
			gwConfig.Namespace, gwConfig.Name, gateway.Spec.GatewayClassName)
	}

	return &PerGatewayConfig{
		APIToken: apiToken,
		// The tunnel lives in the token's account by construction.
		AccountID:         parsed.AccountTag,
		TunnelID:          parsed.TunnelID.String(),
		ConfigName:        "gatewayconfig:" + gwConfig.Namespace + "/" + gwConfig.Name,
		TunnelToken:       token,
		TunnelTokenSecret: tokenSecretName,
		GatewayConfig:     gwConfig,
		RestrictEgress:    restrictEgress,
	}, nil
}

// TunnelClaim is the tunnel a Gateway's connector token names, with
// Cloudflare's verdict on whether the token really holds it.
type TunnelClaim struct {
	TunnelID string
	Proof    tunnelownership.Proof
}

// ResolveTunnelClaimForGateway returns the tunnel this Gateway's connector
// token names and whether Cloudflare confirms the token holds it.
//
// The check uses the credential that will write the tunnel's configuration —
// the GatewayConfig's own, or the class chain's — so it proves exactly the
// access the controller is about to exercise on the tenant's behalf.
//
// Tunnel arbitration runs on every reconcile of every opted-in Gateway, so a
// credential that cannot be read must not drop the claim: that would let a
// competitor take the tunnel of a claimant still bootstrapping while a class
// credentials Secret is briefly unreadable. The claim is returned unproven
// instead, which keeps a holder that already advertises the tunnel and
// refuses a new one.
//
// Returns nil with no error when the Gateway is not opted in.
func (r *Resolver) ResolveTunnelClaimForGateway(
	ctx context.Context,
	gateway *gatewayv1.Gateway,
) (*TunnelClaim, error) {
	ref, fromClass, err := r.dataPlaneRef(ctx, gateway)
	if err != nil || ref == nil {
		return nil, err
	}

	gwConfig, err := r.getGatewayConfig(ctx, gateway, ref, fromClass)
	if err != nil {
		return nil, err
	}

	token, tokenSecretName, err := r.readTunnelToken(ctx, gateway.Namespace, gwConfig)
	if err != nil {
		return nil, err
	}

	parsed, err := parseGatewayTunnelToken(token, tokenSecretName)
	if err != nil {
		return nil, err
	}

	claim := &TunnelClaim{TunnelID: parsed.TunnelID.String(), Proof: tunnelownership.ProofUnknown}

	apiToken, err := r.resolveGatewayAPIToken(ctx, gateway, gwConfig)
	if err != nil {
		log.FromContext(ctx).V(logging.DebugV).Info("cannot verify a tunnel claim; its API credential is unreadable",
			"gateway", gateway.Namespace+"/"+gateway.Name, "tunnel", claim.TunnelID, "error", err.Error())

		return claim, nil
	}

	claim.Proof = r.claimVerifier.Verify(ctx, apiToken, parsed)

	return claim, nil
}

// GetGatewayConfig resolves and returns the GatewayConfig the Gateway's data
// plane is configured from (see DataPlaneRef), applying the same group/kind
// validation and ErrInvalidParameters classification as ResolveForGateway.
// Exposed for the infra reconciler, which must ensure the generated auth
// Secret exists BEFORE ResolveForGateway can read it.
func (r *Resolver) GetGatewayConfig(
	ctx context.Context,
	gateway *gatewayv1.Gateway,
) (*v1alpha1.GatewayConfig, error) {
	ref, fromClass, err := r.dataPlaneRef(ctx, gateway)
	if err != nil {
		return nil, err
	}

	if ref == nil {
		return nil, errors.Wrapf(errNoDedicatedPlane, "gateway %s/%s", gateway.Namespace, gateway.Name)
	}

	return r.getGatewayConfig(ctx, gateway, ref, fromClass)
}

// getGatewayConfig validates the parametersRef group/kind and fetches the
// referent from the Gateway's namespace (LocalParametersReference is
// namespace-local by spec).
func (r *Resolver) getGatewayConfig(
	ctx context.Context,
	gateway *gatewayv1.Gateway,
	ref *gatewayv1.LocalParametersReference,
	fromClass bool,
) (*v1alpha1.GatewayConfig, error) {
	if string(ref.Group) != ParametersRefGroup || string(ref.Kind) != GatewayParametersRefKind {
		return nil, errors.Wrapf(ErrInvalidParameters,
			"unsupported infrastructure parametersRef %s/%s (expected %s/%s)",
			ref.Group, ref.Kind, ParametersRefGroup, GatewayParametersRefKind)
	}

	gwConfig := &v1alpha1.GatewayConfig{}

	err := r.client.Get(ctx, types.NamespacedName{Name: ref.Name, Namespace: gateway.Namespace}, gwConfig)
	if err != nil {
		// Only a deterministic referent failure is the USER's parametersRef
		// being invalid; a transient apiserver error keeps its own identity so
		// callers retry with backoff instead of stamping InvalidParameters.
		if apierrors.IsNotFound(err) && fromClass {
			return nil, errors.Wrapf(ErrInvalidParameters,
				"GatewayConfig %s/%s, the default GatewayClass %q names for its Gateways: %v",
				gateway.Namespace, ref.Name, gateway.Spec.GatewayClassName, err)
		}

		if apierrors.IsNotFound(err) {
			return nil, errors.Wrapf(ErrInvalidParameters,
				"GatewayConfig %s/%s: %v", gateway.Namespace, ref.Name, err)
		}

		return nil, errors.Wrapf(err, "reading GatewayConfig %s/%s", gateway.Namespace, ref.Name)
	}

	return gwConfig, nil
}

// readTunnelToken fetches the connector token from the namespace-local Secret.
func (r *Resolver) readTunnelToken(
	ctx context.Context,
	namespace string,
	gwConfig *v1alpha1.GatewayConfig,
) (string, types.NamespacedName, error) {
	ref := gwConfig.Spec.TunnelTokenSecretRef
	secretName := types.NamespacedName{Name: ref.Name, Namespace: namespace}

	secret, err := r.getSecret(ctx, ref.Name, namespace)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return "", secretName, errors.Wrapf(ErrInvalidParameters,
				"tunnel token secret %s/%s: %v", namespace, ref.Name, err)
		}

		return "", secretName, errors.Wrapf(err, "reading tunnel token secret %s/%s", namespace, ref.Name)
	}

	key := ref.KeyOr(tunnelTokenSecretKey)

	token := secret.Data[key]
	if len(token) == 0 {
		return "", secretName, errors.Wrapf(ErrInvalidParameters,
			"tunnel token secret %s/%s has no %q key (or it is empty)", namespace, ref.Name, key)
	}

	return string(token), secretName, nil
}

// resolveGatewayAPIToken returns the Cloudflare API token for the Gateway's
// tunnel-document writes: the GatewayConfig-level override when set (read
// from the GatewayConfig's OWN namespace only), otherwise the token resolved
// from the Gateway's GatewayClass → GatewayClassConfig chain.
func (r *Resolver) resolveGatewayAPIToken(
	ctx context.Context,
	gateway *gatewayv1.Gateway,
	gwConfig *v1alpha1.GatewayConfig,
) (string, error) {
	if override := gwConfig.Spec.CloudflareCredentialsSecretRef; override != nil {
		return r.readCredentialOverride(ctx, gwConfig, override)
	}

	classResolved, err := r.ResolveFromGatewayClassName(ctx, string(gateway.Spec.GatewayClassName))
	if err != nil {
		// The class chain has classified the error and named the class; a
		// second classification here would blame the Gateway's own ref.
		return "", errors.Wrap(err, "resolving class credentials for per-Gateway data plane")
	}

	return classResolved.APIToken, nil
}

// readCredentialOverride fetches the GatewayConfig-level Cloudflare API
// token. The Secret is read from the GatewayConfig's OWN namespace only —
// the reference type carries no namespace by design (tenancy boundary).
func (r *Resolver) readCredentialOverride(
	ctx context.Context,
	gwConfig *v1alpha1.GatewayConfig,
	override *v1alpha1.LocalSecretReference,
) (string, error) {
	namespace := gwConfig.Namespace

	secret, err := r.getSecret(ctx, override.Name, namespace)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return "", errors.Wrapf(ErrInvalidParameters,
				"cloudflare credentials secret %s/%s: %v", namespace, override.Name, err)
		}

		return "", errors.Wrapf(err, "reading cloudflare credentials secret %s/%s", namespace, override.Name)
	}

	key := override.KeyOr(apiTokenSecretKey)

	token := secret.Data[key]
	if len(token) == 0 {
		return "", errors.Wrapf(ErrInvalidParameters,
			"cloudflare credentials secret %s/%s has no %q key (or it is empty)", namespace, override.Name, key)
	}

	return string(token), nil
}

// readAuthToken resolves the config-API bearer token. Push auth is NEVER
// optional: without an explicit authTokenSecretRef the token comes from the
// controller-generated Secret (render.GeneratedAuthSecretName), so a tenant
// data plane is never rendered or pushed to without authentication — an
// unauthenticated config API would accept PUT /config from any pod that can
// reach it. An absent explicit Secret is a user spec error
// (ErrInvalidParameters); an absent GENERATED Secret is the bootstrap window
// before the infra reconciler creates it — transient, so callers retry
// instead of stamping InvalidParameters on a healthy spec.
func (r *Resolver) readAuthToken(
	ctx context.Context,
	gateway *gatewayv1.Gateway,
	gwConfig *v1alpha1.GatewayConfig,
) (string, error) {
	namespace := gateway.Namespace

	name, key := render.GeneratedAuthSecretName(gateway), authTokenSecretKey
	generated := true

	if ref := gwConfig.Spec.AuthTokenSecretRef; ref != nil {
		name, key, generated = ref.Name, ref.KeyOr(authTokenSecretKey), false
	}

	secret, err := r.getSecret(ctx, name, namespace)
	if err != nil {
		if apierrors.IsNotFound(err) && generated {
			// Bootstrap window: keep the error's own identity for backoff.
			return "", errors.Wrapf(err,
				"generated auth token secret %s/%s not yet created", namespace, name)
		}

		if apierrors.IsNotFound(err) {
			return "", errors.Wrapf(ErrInvalidParameters,
				"auth token secret %s/%s: %v", namespace, name, err)
		}

		return "", errors.Wrapf(err, "reading auth token secret %s/%s", namespace, name)
	}

	token := secret.Data[key]
	if len(token) == 0 {
		return "", errors.Wrapf(ErrInvalidParameters,
			"auth token secret %s/%s has no %q key (or it is empty)", namespace, name, key)
	}

	return string(token), nil
}
