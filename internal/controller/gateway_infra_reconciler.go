package controller

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"maps"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/cockroachdb/errors"
	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/api/v1alpha1"
	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/config"
	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/configtls"
	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/render"
	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/routebinding"
	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/tunnelownership"
)

// Event reasons emitted by the infra reconciler.
const (
	eventReasonProxyProvisioned = "ProxyProvisioned"
	eventReasonRenderFailed     = "RenderFailed"
	eventActionRender           = "Render"
)

// Generated config-API auth Secret parameters.
const (
	generatedAuthTokenKey   = "auth-token"
	generatedAuthTokenBytes = 32
)

// errRefusedAdoption is returned when a rendered resource's name collides with
// an existing object this Gateway does not own.
var errRefusedAdoption = errors.New("refusing to adopt an existing object not owned by this Gateway")

// GatewayInfraReconciler owns the per-Gateway data plane: for every managed
// Gateway carrying infrastructure.parametersRef it renders and keeps in sync
// a dedicated proxy Deployment and headless config Service (and, when
// autoscaling is configured, an HPA). Resources are controller-owned via
// ownerReferences, so Gateway deletion garbage-collects them; opting back out
// (removing the parametersRef) is cleaned up explicitly because the owner
// stays alive.
//
// This reconciler writes NO Gateway status — GatewayReconciler stays the
// single status writer (two writers would race on conditions). Its failure
// surface is Kubernetes Events plus the absence of rendered resources, which
// GatewayReconciler folds into Programmed=False.
type GatewayInfraReconciler struct {
	client.Client

	Scheme         *runtime.Scheme
	ControllerName string
	ConfigResolver *config.Resolver
	// Recorder emits provisioning/failure Events. Nil is a no-op (unit tests).
	Recorder events.EventRecorder
	// RenderDefaults carries the Helm-wired defaults (proxy image, tunnel
	// protocol) for rendered data planes.
	RenderDefaults render.Defaults
	// ControllerNamespace is this controller's own namespace — the only
	// namespace that pushes config to a per-Gateway proxy. The rendered
	// NetworkPolicy admits the config-API port from here.
	ControllerNamespace string
	// MonitoringNamespaceSelector, when set, additionally admits the config-API
	// port (which also serves /metrics) from matching namespaces. Nil = the
	// controller pod only.
	MonitoringNamespaceSelector *metav1.LabelSelector
	// ControllerPodSelector names this controller's own pods in the rendered
	// policy, AND'd with the controller namespace. Nil admits that namespace
	// whole, which is what a chart older than the flag produces.
	ControllerPodSelector *metav1.LabelSelector
	// RenderNetworkPolicy gates the per-Gateway config-API NetworkPolicy. Wired
	// from the chart's proxy.networkPolicy.enabled (default true). Set false on
	// clusters where a strict CNI would block the node-sourced kubelet probes
	// the namespaceSelector ingress rule cannot match — opting out makes the
	// documented strict-CNI escape hatch real for per-Gateway planes too, not
	// only the shared proxy. When false a previously-rendered (owned) policy is
	// deleted.
	RenderNetworkPolicy bool
	// CloudflareIPRanges are the edge peers of the restricted egress policy a
	// class's restrictPerGatewayEgress asks for.
	CloudflareIPRanges []netip.Prefix
	// EgressAdvisory is set while the shared proxy runs with restricted
	// egress; dedicated planes of a class that does not restrict them then get
	// a one-off advisory. Nil emits none.
	EgressAdvisory *EgressAdvisory
	// TriggerRouteSync runs a full route sync (cache + push to every
	// partition). It is invoked when a data plane's spec is created or changed
	// so the new partition's config is built and delivered — a per-Gateway
	// proxy needs an initial config push to pass /readyz, and route reconciles
	// are route-event-driven, so a data plane with no routes would otherwise
	// never be synced. In production it is routeSyncRetrier.Sync, which owns
	// the retry of a sync that failed or asked for a requeue. Nil is a no-op
	// (unit tests without the route syncer wired).
	TriggerRouteSync func(context.Context) (ctrl.Result, error)
	// ConfigAuthority issues the planes' config API certificates. Nil renders
	// the plaintext config API.
	ConfigAuthority *configtls.Authority
	// ClusterDomain completes the config Service name a plane's certificate
	// carries; it must match the domain the route syncer pushes to.
	ClusterDomain string
	// now overrides the clock for certificate checks (tests). Nil is
	// time.Now.
	now func() time.Time
}

func (r *GatewayInfraReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var gateway gatewayv1.Gateway
	if err := r.Get(ctx, req.NamespacedName, &gateway); err != nil {
		if apierrors.IsNotFound(err) {
			// Gateway gone: ownerRef GC collects the rendered resources.
			return ctrl.Result{}, nil
		}

		return ctrl.Result{}, errors.Wrap(err, "failed to get gateway")
	}

	switch state, err := classifyGatewayClass(ctx, r.Client, &gateway, r.ControllerName); {
	case err != nil:
		// Transient GatewayClass read failure — back off and retry; never tear
		// down a running plane on an unreadable class.
		return ctrl.Result{}, errors.Wrap(err, "classifying gateway class")
	case state == gatewayClassForeign:
		// Reassigned to ANOTHER controller's class. ownerRef GC won't fire (the
		// Gateway is alive), so tear down the plane we own. cleanupRendered only
		// deletes objects carrying this Gateway's controller ownerReference.
		return ctrl.Result{}, r.cleanupRendered(ctx, &gateway)
	case state == gatewayClassUnknown:
		// GatewayClass missing (perhaps mid-creation) — not proof of foreign
		// ownership, so leave any running plane alone rather than tear it down.
		return ctrl.Result{}, nil
	}

	if !gateway.DeletionTimestamp.IsZero() {
		// ownerRef GC handles the rendered resources.
		return ctrl.Result{}, nil
	}

	if done, err := r.settleUndedicated(ctx, &gateway); done {
		return ctrl.Result{}, err
	}

	// A refused plane is removed rather than merely left unconfigured, whether
	// the refusal is a contested tunnel, the namespace's cap, or a Gateway
	// refused as a whole.
	//
	// This matters for a SHARED token, where both parties hold the same
	// credentials and both connectors really do register: the edge
	// load-balances across them, so a configless survivor would answer a share
	// of the incumbent's requests with 404s. A FORGED token cannot register at
	// all — registration authenticates on the account tag and tunnel secret,
	// not the UUID — so there the removal is hygiene rather than protection.
	refused, err := r.dedicatedPlaneRefused(ctx, &gateway)
	if err != nil {
		// Never tear down a running plane because arbitration could not be
		// computed: an unreadable class or a listing blip says nothing about
		// who owns the tunnel. A deterministic class problem is permanent
		// rather than transient, so stop retrying it here and let the Gateway
		// reconciler carry the report — this one writes no status.
		if errors.Is(err, config.ErrInvalidParameters) {
			r.event(&gateway, corev1.EventTypeWarning, eventReasonRenderFailed, err.Error())

			return ctrl.Result{}, nil
		}

		return ctrl.Result{}, err
	}

	if refused {
		return ctrl.Result{}, r.cleanupRendered(ctx, &gateway)
	}

	// The generated auth Secret must exist BEFORE ResolveForGateway can read
	// it (the resolver returns a transient error otherwise), so this
	// controller — the Secret's owner — ensures it first. Bootstrapping it
	// here, not in the resolver, keeps the resolver read-only for its other
	// callers (route syncer, status writer).
	gwConfig, err := r.ConfigResolver.GetGatewayConfig(ctx, &gateway)
	if err != nil {
		return r.handleResolveError(ctx, &gateway, err)
	}

	if err := r.ensureGeneratedAuthSecret(ctx, &gateway, gwConfig); err != nil {
		r.event(&gateway, corev1.EventTypeWarning, eventReasonRenderFailed, err.Error())

		return ctrl.Result{}, err
	}

	perGateway, err := r.ConfigResolver.ResolveForGateway(ctx, &gateway)
	if err != nil {
		return r.handleResolveError(ctx, &gateway, err)
	}

	r.adviseOnEgress(ctx, &gateway, perGateway.RestrictEgress)

	return r.renderWithConfigTLS(ctx, &gateway, perGateway)
}

// settleUndedicated finishes the reconcile of a Gateway the shared plane
// serves, or whose plane cannot be decided; done is false only for a Gateway
// with a dedicated data plane.
func (r *GatewayInfraReconciler) settleUndedicated(ctx context.Context, gateway *gatewayv1.Gateway) (bool, error) {
	dedicated, err := r.ConfigResolver.UsesDedicatedPlane(ctx, gateway)

	switch {
	case errors.Is(err, config.ErrInvalidParameters):
		// Only a Gateway without its own parametersRef reads its class here. A
		// broken class says nothing about whether it keeps a plane, so a
		// running one is left alone, and the class error is the Gateway
		// reconciler's to report.
		return true, nil
	case err != nil:
		return true, errors.Wrap(err, "deciding the gateway's data plane")
	case !dedicated:
		// Shared mode. Clean up anything a previous opt-in rendered — the
		// Gateway is alive, so ownerRef GC alone cannot.
		return true, r.cleanupRendered(ctx, gateway)
	}

	return false, nil
}

// renderWithConfigTLS secures the plane's config API certificate, when config
// API TLS is on, and applies the render. A TLS plane is requeued so its
// renewal is checked even when nothing else touches it.
func (r *GatewayInfraReconciler) renderWithConfigTLS(
	ctx context.Context,
	gateway *gatewayv1.Gateway,
	perGateway *config.PerGatewayConfig,
) (ctrl.Result, error) {
	// A plane that will not render gets no certificate either.
	if r.noProxyImage(ctx, gateway, perGateway) {
		return ctrl.Result{}, nil
	}

	configTLSSecret, err := r.ensureConfigTLSSecret(ctx, gateway)
	if errors.Is(err, errConfigTLSSlotPending) {
		return ctrl.Result{RequeueAfter: configTLSPendingRequeue}, nil
	}

	if err != nil {
		r.event(gateway, corev1.EventTypeWarning, eventReasonRenderFailed, err.Error())

		return ctrl.Result{}, err
	}

	var result ctrl.Result
	if configTLSSecret != "" {
		result.RequeueAfter = configTLSRecheckInterval
	}

	return result, r.applyRendered(ctx, gateway, perGateway, configTLSSecret)
}

// handleResolveError maps a resolution failure onto the right outcome: a
// deterministic ErrInvalidParameters renders nothing and surfaces an Event
// (the GatewayConfig/Secret watches re-trigger on heal, and GatewayReconciler
// stamps InvalidParameters on the status); a transient error propagates for
// backoff.
//
// Deliberately, neither path deletes already-rendered resources: a Gateway
// whose config breaks AFTER a healthy render keeps its last-good data plane
// running (fail-closed-keep-last-state) rather than tearing down a serving
// proxy on a transient blip or a mid-edit invalid spec. Cleanup happens only
// on an explicit opt-out (parametersRef removed) or Gateway deletion.
func (r *GatewayInfraReconciler) handleResolveError(
	ctx context.Context,
	gateway *gatewayv1.Gateway,
	err error,
) (ctrl.Result, error) {
	if errors.Is(err, config.ErrInvalidParameters) {
		log.FromContext(ctx).Info("per-gateway data plane not rendered: invalid parametersRef", "error", err.Error())
		r.event(gateway, corev1.EventTypeWarning, eventReasonRenderFailed, err.Error())

		return ctrl.Result{}, nil
	}

	return ctrl.Result{}, errors.Wrap(err, "failed to resolve per-gateway config")
}

// ensureGeneratedAuthSecret guarantees a config-API auth Secret exists for a
// Gateway whose GatewayConfig declares no explicit authTokenSecretRef. It is
// CREATE-ONLY: the token is generated once and never rotated on subsequent
// reconciles (a fresh token every reconcile would roll the proxy pods
// endlessly). The Secret is controller-owned so Gateway deletion GCs it.
func (r *GatewayInfraReconciler) ensureGeneratedAuthSecret(
	ctx context.Context,
	gateway *gatewayv1.Gateway,
	gwConfig *v1alpha1.GatewayConfig,
) error {
	if gwConfig.Spec.AuthTokenSecretRef != nil {
		return nil // tenant supplied its own token Secret
	}

	name := render.GeneratedAuthSecretName(gateway)
	key := types.NamespacedName{Name: name, Namespace: gateway.Namespace}

	var existing corev1.Secret
	if err := r.Get(ctx, key, &existing); err == nil {
		// Never adopt a Secret at our deterministic name that we do not own:
		// wiring the data plane's push auth to unverified material would break
		// the same never-adopt invariant the apply paths enforce.
		if err := assertAdoptable(&existing, gateway); err != nil {
			return err
		}

		// Owned: reuse as-is and never write to it. The controller holds only
		// secrets create (no update/delete) by deliberate least privilege, and
		// the create-once token is never rotated (a fresh token every reconcile
		// would roll the proxy pods endlessly). An owned Secret with an empty
		// token can only arise from external mutation; it fails closed
		// downstream (readAuthToken returns ErrInvalidParameters -> the data
		// plane is not rendered, a RenderFailed Event is surfaced) and heals
		// when the Secret is deleted — the create path below regenerates it.
		return nil
	} else if !apierrors.IsNotFound(err) {
		return errors.Wrapf(err, "checking generated auth secret %s", key)
	}

	token, err := generateAuthToken()
	if err != nil {
		return errors.Wrap(err, "generating config-api auth token")
	}

	secret := &corev1.Secret{
		Name: name, Namespace: gateway.Namespace,
		Labels: render.ResourceLabels(gateway), Annotations: render.ResourceAnnotations(gateway),
		Data: map[string][]byte{generatedAuthTokenKey: []byte(token)},
	}

	if err := controllerutil.SetControllerReference(gateway, secret, r.Scheme); err != nil {
		return errors.Wrap(err, "setting owner on generated auth secret")
	}

	if err := r.Create(ctx, secret); err != nil {
		if !apierrors.IsAlreadyExists(err) {
			return errors.Wrapf(err, "creating generated auth secret %s", key)
		}

		// Lost the create race: a Secret landed at our name between the Get
		// above and this Create. Re-read and re-assert ownership rather than
		// proceed — swallowing AlreadyExists here would wire the data plane's
		// push auth to whatever material the racer wrote, the exact never-adopt
		// hole the Get path guards against.
		if err := r.Get(ctx, key, &existing); err != nil {
			return errors.Wrapf(err, "re-reading generated auth secret after create race %s", key)
		}

		return assertAdoptable(&existing, gateway)
	}

	return nil
}

// generateAuthToken returns a 32-byte cryptographically-random bearer token,
// hex-encoded.
func generateAuthToken() (string, error) {
	buf := make([]byte, generatedAuthTokenBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", errors.Wrap(err, "reading random bytes")
	}

	return hex.EncodeToString(buf), nil
}

// event emits via the recorder when one is wired; no-op otherwise.
func (r *GatewayInfraReconciler) event(gateway *gatewayv1.Gateway, eventType, reason, message string) {
	if r.Recorder == nil {
		return
	}

	r.Recorder.Eventf(gateway, nil, eventType, reason, eventActionRender, "%s", message)
}

// noProxyImage is the misconfiguration guard for a render with no
// controller-level --proxy-image and no per-Gateway image override: the
// Deployment would carry an empty image the apiserver rejects on every
// reconcile. It renders nothing and surfaces the problem instead (manual
// installs without the flag).
func (r *GatewayInfraReconciler) noProxyImage(
	ctx context.Context, gateway *gatewayv1.Gateway, perGateway *config.PerGatewayConfig,
) bool {
	if perGateway.GatewayConfig.Spec.Image != "" || r.RenderDefaults.ProxyImage != "" {
		return false
	}

	message := "per-gateway data plane not rendered: no proxy image configured — " +
		"set the controller's --proxy-image flag or GatewayConfig.spec.image"
	log.FromContext(ctx).Info(message)
	r.event(gateway, corev1.EventTypeWarning, eventReasonRenderFailed, message)

	return true
}

// applyPlaneObjects applies the plane's Deployment, Service, autoscaler and
// NetworkPolicy, and returns what happened to the Deployment. A plane whose
// class restricts egress gets its policy first, so it never runs without it.
func (r *GatewayInfraReconciler) applyPlaneObjects(
	ctx context.Context,
	gateway *gatewayv1.Gateway,
	input *render.Input,
	restrictEgress bool,
) (controllerutil.OperationResult, error) {
	var deploymentOp controllerutil.OperationResult

	steps := []func() error{
		func() error {
			op, err := r.applyDeployment(ctx, gateway, input)
			deploymentOp = op

			return err
		},
		func() error {
			_, err := r.applyService(ctx, gateway, input)

			return err
		},
		func() error {
			_, err := r.applyAutoscaler(ctx, gateway, input)

			return err
		},
	}

	policy := func() error {
		_, err := r.applyNetworkPolicy(ctx, gateway, restrictEgress)

		return err
	}
	if restrictEgress {
		steps = append([]func() error{policy}, steps...)
	} else {
		steps = append(steps, policy)
	}

	for _, step := range steps {
		if err := step(); err != nil {
			r.event(gateway, corev1.EventTypeWarning, eventReasonRenderFailed, err.Error())

			return deploymentOp, err
		}
	}

	return deploymentOp, nil
}

// applyRendered creates or updates the per-Gateway resources to match the
// rendered desired state.
func (r *GatewayInfraReconciler) applyRendered(
	ctx context.Context,
	gateway *gatewayv1.Gateway,
	perGateway *config.PerGatewayConfig,
	configTLSSecret string,
) error {
	input := render.Input{
		Gateway:             gateway,
		Config:              perGateway.GatewayConfig,
		TunnelToken:         perGateway.TunnelToken,
		AuthToken:           perGateway.AuthToken,
		Defaults:            r.RenderDefaults,
		ConfigTLSSecretName: configTLSSecret,
	}

	deploymentOp, err := r.applyPlaneObjects(ctx, gateway, &input, perGateway.RestrictEgress)
	if err != nil {
		return err
	}

	if deploymentOp == controllerutil.OperationResultCreated {
		r.event(gateway, corev1.EventTypeNormal, eventReasonProxyProvisioned,
			"dedicated proxy data plane provisioned for this Gateway")
	}

	// Trigger a full route sync whenever the data plane's SPEC changed (Created
	// OR Updated), not just on creation. No route controller watches
	// GatewayConfig, so a config edit that rotates the connector or push-auth
	// token re-renders the Deployment (new token hash / env secret ref) but
	// would otherwise leave the Cloudflare document and the proxy push on the
	// OLD tunnel/token until an unrelated route or Secret event. A
	// readiness-only reconcile returns None and does not re-sync, so this does
	// not fire on every Deployment status flip. Best-effort: the route sync
	// retrier runs a failed sync again; never fail the render over it.
	//
	// This is a FULL (not partition-scoped) sync run synchronously inside this
	// Reconcile, so on a many-route cluster a per-Gateway spec change couples
	// this reconcile's latency to the total route-sync cost. Acceptable while
	// per-Gateway spec edits are rare; partition-scope the sync to this
	// Gateway's data plane if that coupling becomes a latency concern at scale.
	if deploymentOp != controllerutil.OperationResultNone && r.TriggerRouteSync != nil {
		if _, err := r.TriggerRouteSync(ctx); err != nil {
			log.FromContext(ctx).Error(err, "route sync after data-plane render failed; retrying")
		}
	}

	return nil
}

// managedAnnotationsKey records which annotation keys THIS controller rendered
// onto an object, so a subsequent reconcile can drop ones the tenant removed
// without clobbering annotations set by other actors.
const managedAnnotationsKey = "cf.k8s.lex.la/managed-annotations"

// mergeManagedAnnotations overlays the desired (controller-rendered)
// annotations onto the existing ones WITHOUT replacing the whole map. A flat
// replace wipes annotations other controllers own — notably
// deployment.kubernetes.io/revision, which kube-controller-manager re-adds on
// every Deployment sync, producing an endless write ping-pong. Keys this
// controller previously rendered (tracked in managedAnnotationsKey) but no
// longer desires are removed; foreign keys are preserved.
func mergeManagedAnnotations(existing, desired map[string]string) map[string]string {
	result := make(map[string]string, len(existing)+len(desired))
	maps.Copy(result, existing)

	for key := range strings.SplitSeq(existing[managedAnnotationsKey], ",") {
		if key == "" {
			continue
		}

		if _, stillDesired := desired[key]; !stillDesired {
			delete(result, key)
		}
	}

	managed := make([]string, 0, len(desired))

	for key, value := range desired {
		result[key] = value
		managed = append(managed, key)
	}

	slices.Sort(managed)

	if len(managed) == 0 {
		delete(result, managedAnnotationsKey)
	} else {
		result[managedAnnotationsKey] = strings.Join(managed, ",")
	}

	return result
}

// assertAdoptable guards against silently adopting (and later GC-deleting) a
// user-created object that happens to share a rendered resource's name: a
// CreateOrUpdate mutate runs on an existing object with a populated
// ResourceVersion, and SetControllerReference would adopt it unless it
// already has a DIFFERENT controller. An existing object NOT owned by this
// Gateway is refused.
func assertAdoptable(existing client.Object, gateway *gatewayv1.Gateway) error {
	if existing.GetResourceVersion() == "" {
		return nil // being created
	}

	owner := metav1.GetControllerOf(existing)
	if owner != nil && owner.UID == gateway.UID {
		return nil // already ours
	}

	// A controller owner that is a Gateway (this API group) of THIS name but a
	// different UID is a stale render from a previous incarnation — the Gateway
	// was deleted and re-created with the same name before GC removed the old
	// objects. The remediation is to delete the orphan so a fresh one renders,
	// NOT to rename it (it carries our generated name, not a name the operator
	// picked). Match the API group too: a foreign CRD also kinded "Gateway" in
	// another group is a genuinely foreign object, so it gets the rename hint.
	if owner != nil && owner.APIVersion == gatewayv1.GroupVersion.String() &&
		owner.Kind == kindGateway && owner.Name == gateway.Name {
		return errors.Wrapf(errRefusedAdoption,
			"%T %s/%s is owned by a previous Gateway of the same name (UID %s); "+
				"delete the orphaned object so this Gateway can render a fresh one",
			existing, existing.GetNamespace(), existing.GetName(), owner.UID)
	}

	return errors.Wrapf(errRefusedAdoption, "%T %s/%s (rename the conflicting object or the Gateway)",
		existing, existing.GetNamespace(), existing.GetName())
}

// ownership: when the render leaves replicas nil (autoscaling mode), the
// existing count — set by the HPA — is preserved instead of being reset.
func (r *GatewayInfraReconciler) applyDeployment(
	ctx context.Context,
	gateway *gatewayv1.Gateway,
	input *render.Input,
) (controllerutil.OperationResult, error) {
	desired := render.ProxyDeployment(input)

	existing := &appsv1.Deployment{
		Name: desired.Name, Namespace: desired.Namespace,
	}

	operation, err := controllerutil.CreateOrUpdate(ctx, r.Client, existing, func() error {
		if err := assertAdoptable(existing, gateway); err != nil {
			return err
		}

		hpaOwnedReplicas := existing.Spec.Replicas

		existing.Labels = desired.Labels
		existing.Annotations = mergeManagedAnnotations(existing.Annotations, desired.Annotations)
		existing.Spec = desired.Spec

		if desired.Spec.Replicas == nil {
			// Autoscaling mode: keep whatever the HPA decided. A nil value on
			// update would be re-defaulted to 1 by the apiserver and fight the
			// autoscaler on every reconcile.
			existing.Spec.Replicas = hpaOwnedReplicas
		}

		return controllerutil.SetControllerReference(gateway, existing, r.Scheme)
	})
	if err != nil {
		return operation, errors.Wrap(err, "failed to apply per-gateway proxy deployment")
	}

	return operation, nil
}

// applyService renders and applies the headless config Service, preserving
// the immutable clusterIP fields on update.
func (r *GatewayInfraReconciler) applyService(
	ctx context.Context,
	gateway *gatewayv1.Gateway,
	input *render.Input,
) (controllerutil.OperationResult, error) {
	desired := render.ConfigService(input)

	existing := &corev1.Service{
		Name: desired.Name, Namespace: desired.Namespace,
	}

	operation, err := controllerutil.CreateOrUpdate(ctx, r.Client, existing, func() error {
		if err := assertAdoptable(existing, gateway); err != nil {
			return err
		}

		existing.Labels = desired.Labels
		existing.Annotations = mergeManagedAnnotations(existing.Annotations, desired.Annotations)
		existing.Spec.Type = desired.Spec.Type
		existing.Spec.Selector = desired.Spec.Selector
		existing.Spec.Ports = desired.Spec.Ports
		existing.Spec.PublishNotReadyAddresses = desired.Spec.PublishNotReadyAddresses

		if existing.Spec.ClusterIP == "" {
			// Only settable on create; immutable afterwards.
			existing.Spec.ClusterIP = desired.Spec.ClusterIP
		}

		return controllerutil.SetControllerReference(gateway, existing, r.Scheme)
	})
	if err != nil {
		return operation, errors.Wrap(err, "failed to apply per-gateway config service")
	}

	return operation, nil
}

// applyNetworkPolicy renders and applies the NetworkPolicy that locks the
// proxy's config-API port to the controller (+ monitoring) namespaces —
// network-layer defense-in-depth on top of the bearer token — and, when the
// class restricts egress, the proxy's egress too.
func (r *GatewayInfraReconciler) applyNetworkPolicy(
	ctx context.Context,
	gateway *gatewayv1.Gateway,
	restrictEgress bool,
) (controllerutil.OperationResult, error) {
	// Opted out (chart proxy.networkPolicy.enabled: false): render nothing and
	// delete any policy we previously rendered, mirroring the HPA opt-out. The
	// name matches DeploymentName like every other rendered object.
	if !r.RenderNetworkPolicy {
		return controllerutil.OperationResultNone, r.deleteIfOwned(ctx, gateway, &networkingv1.NetworkPolicy{
			Name: render.NetworkPolicyName(gateway), Namespace: gateway.Namespace,
		})
	}

	desired := render.ProxyNetworkPolicy(&render.NetworkPolicyInput{
		Gateway:                     gateway,
		ControllerNamespace:         r.ControllerNamespace,
		MonitoringNamespaceSelector: r.MonitoringNamespaceSelector,
		ControllerPodSelector:       r.ControllerPodSelector,
		ConfigAPIPort:               r.RenderDefaults.ConfigAPIPort,
		RestrictEgress:              restrictEgress,
		CloudflareIPRanges:          r.CloudflareIPRanges,
	})

	existing := &networkingv1.NetworkPolicy{
		Name: desired.Name, Namespace: desired.Namespace,
	}

	operation, err := controllerutil.CreateOrUpdate(ctx, r.Client, existing, func() error {
		if err := assertAdoptable(existing, gateway); err != nil {
			return err
		}

		existing.Labels = desired.Labels
		existing.Annotations = mergeManagedAnnotations(existing.Annotations, desired.Annotations)
		existing.Spec = desired.Spec

		return controllerutil.SetControllerReference(gateway, existing, r.Scheme)
	})
	if err != nil {
		return operation, errors.Wrap(err, "failed to apply per-gateway network policy")
	}

	return operation, nil
}

// applyAutoscaler renders and applies the HPA when autoscaling is set, and
// deletes a previously-rendered (owned) HPA when it is not.
func (r *GatewayInfraReconciler) applyAutoscaler(
	ctx context.Context,
	gateway *gatewayv1.Gateway,
	input *render.Input,
) (controllerutil.OperationResult, error) {
	desired := render.Autoscaler(input)
	if desired == nil {
		return controllerutil.OperationResultNone, r.deleteIfOwned(ctx, gateway, &autoscalingv2.HorizontalPodAutoscaler{
			Name: render.DeploymentName(gateway), Namespace: gateway.Namespace,
		})
	}

	existing := &autoscalingv2.HorizontalPodAutoscaler{
		Name: desired.Name, Namespace: desired.Namespace,
	}

	operation, err := controllerutil.CreateOrUpdate(ctx, r.Client, existing, func() error {
		if err := assertAdoptable(existing, gateway); err != nil {
			return err
		}

		existing.Labels = desired.Labels
		existing.Annotations = mergeManagedAnnotations(existing.Annotations, desired.Annotations)
		existing.Spec = desired.Spec

		return controllerutil.SetControllerReference(gateway, existing, r.Scheme)
	})
	if err != nil {
		return operation, errors.Wrap(err, "failed to apply per-gateway autoscaler")
	}

	return operation, nil
}

// cleanupRendered removes the per-Gateway resources after an opt-out. Missing
// objects are fine; objects NOT owned by this Gateway are left untouched so a
// name collision with user resources cannot turn into a deletion.
//
// The generated auth Secret is DELIBERATELY not deleted here: the controller's
// RBAC grants create-but-not-delete on Secrets (least privilege), so it CANNOT
// delete it even if it wanted to. The Secret is ownerRef'd to the Gateway, so
// Gateway deletion GCs it. A stale auth Secret on an opted-out-but-alive
// Gateway is harmless — if the Gateway opts back in, ensureGeneratedAuthSecret
// reuses it. The one case this leaves behind a longer-lived orphan is a
// CONFIRMED-foreign GatewayClass reassignment (cleanupRendered is also the
// teardown path there): the Gateway now belongs to another controller and is
// unlikely to opt back in, so its auth Secret lingers until the Gateway itself
// is deleted (ownerRef GC). That is an accepted trade-off of the create-only
// Secret RBAC — a 32-byte token, unreadable without the namespace's RBAC, and
// never reachable by the foreign controller.
func (r *GatewayInfraReconciler) cleanupRendered(ctx context.Context, gateway *gatewayv1.Gateway) error {
	objects := []client.Object{
		&appsv1.Deployment{
			Name: render.DeploymentName(gateway), Namespace: gateway.Namespace,
		},
		&corev1.Service{
			Name: render.ConfigServiceName(gateway), Namespace: gateway.Namespace,
		},
		&autoscalingv2.HorizontalPodAutoscaler{
			Name: render.DeploymentName(gateway), Namespace: gateway.Namespace,
		},
		&networkingv1.NetworkPolicy{
			Name: render.NetworkPolicyName(gateway), Namespace: gateway.Namespace,
		},
	}

	for _, obj := range objects {
		if err := r.deleteIfOwned(ctx, gateway, obj); err != nil {
			return err
		}
	}

	return nil
}

// deleteIfOwned deletes obj only when it exists AND is controller-owned by
// the Gateway. CONTRACT: opt-out cleanup is not guaranteed to converge to zero
// — if the ownerRef has been stripped (by a tenant or a foreign controller),
// the object is left as an orphan rather than deleted. This is deliberate:
// "never delete what we cannot prove we own" outranks "always clean up", so a
// name collision or a re-parented object can never turn opt-out into the
// deletion of a resource this controller no longer owns. An operator who wants
// the orphan gone deletes it by hand.
func (r *GatewayInfraReconciler) deleteIfOwned(
	ctx context.Context,
	gateway *gatewayv1.Gateway,
	obj client.Object,
) error {
	key := types.NamespacedName{Name: obj.GetName(), Namespace: obj.GetNamespace()}

	if err := r.Get(ctx, key, obj); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}

		return errors.Wrapf(err, "failed to get %T %s for cleanup", obj, key)
	}

	owner := metav1.GetControllerOf(obj)
	if owner == nil || owner.UID != gateway.UID {
		return nil
	}

	if err := r.Delete(ctx, obj); err != nil && !apierrors.IsNotFound(err) {
		return errors.Wrapf(err, "failed to delete %T %s on data-plane opt-out", obj, key)
	}

	return nil
}

// SetupWithManager registers the reconciler: the Gateway itself, ownership of
// the rendered resources (drift heal), and the per-Gateway inputs
// (GatewayConfig, token/auth Secrets) whose changes must re-render.
func (r *GatewayInfraReconciler) SetupWithManager(mgr ctrl.Manager) error {
	//nolint:wrapcheck // controller-runtime builder pattern
	return ctrl.NewControllerManagedBy(mgr).
		// controller-runtime derives controller names from the For type;
		// GatewayReconciler already owns the implicit "gateway" name, so this
		// second Gateway-typed controller MUST carry an explicit name or
		// manager startup fails with a duplicate-name error.
		Named("gateway-infra").
		For(&gatewayv1.Gateway{}).
		Owns(&appsv1.Deployment{}).
		Owns(&corev1.Service{}).
		Owns(&autoscalingv2.HorizontalPodAutoscaler{}).
		Owns(&networkingv1.NetworkPolicy{}).
		// The cap and the class tunnel both live on the GatewayClassConfig, and
		// both decide whether a plane may exist. A change to either produces no
		// Gateway event at all, so without this watch nothing re-renders until
		// something unrelated writes a Gateway — an operator lowering the cap
		// would leave the planes above it running indefinitely.
		//
		// Freeing a slot by DELETING a sibling is covered by the Gateway watch
		// below. Not by the refused Gateway's requeue: that RequeueAfter goes
		// into the Gateway controller's queue and enqueues nothing here.
		Watches(
			&v1alpha1.GatewayClassConfig{},
			handler.EnqueueRequestsFromMapFunc(r.classConfigInfraGateways),
			builder.WithPredicates(classConfigWatchPredicates()...),
		).
		Watches(
			&gatewayv1.GatewayClass{},
			handler.EnqueueRequestsFromMapFunc(r.gatewayClassInfraGateways),
			builder.WithPredicates(predicate.GenerationChangedPredicate{}),
		).
		Watches(
			&v1alpha1.GatewayConfig{},
			handler.EnqueueRequestsFromMapFunc(r.namespaceInfraGateways),
		).
		// A sibling opting in changes who holds a slot: ordering is oldest
		// first, so a Gateway joining with an older creationTimestamp displaces
		// the current newest holder. That Gateway is not the one written, so
		// For() never sees it, and its plane would keep running past the cap
		// until unrelated churn or the informer's 10h resync. Generation-gated:
		// the opt-in is a spec change, a deletion frees a slot and passes too,
		// and our own status writes do not bump it.
		Watches(
			&gatewayv1.Gateway{},
			handler.EnqueueRequestsFromMapFunc(r.namespaceInfraGateways),
			builder.WithPredicates(predicate.GenerationChangedPredicate{}),
		).
		// The Secret watch is deliberately unfiltered: tenant token/auth
		// Secrets carry no identifying label this controller could predicate
		// on, and rotation must roll the rendered pods. The cost is bounded
		// by the mapper, not a predicate — every Secret write runs one
		// cache-served namespace List and enqueues nothing unless the
		// namespace holds an opted-in Gateway of this controller's classes.
		Watches(
			&corev1.Secret{},
			handler.EnqueueRequestsFromMapFunc(r.namespaceInfraGateways),
		).
		Complete(r)
}

// namespaceInfraGateways enqueues every opted-in Gateway in the event
// object's namespace. GatewayConfig and the per-Gateway Secrets are
// namespace-local to their Gateway by construction, so the namespace bound
// keeps the fan-out tight without per-object reference bookkeeping.
func (r *GatewayInfraReconciler) namespaceInfraGateways(
	ctx context.Context,
	obj client.Object,
) []reconcile.Request {
	return optedInGatewaysInNamespace(ctx, r.Client, r.ControllerName, obj.GetNamespace())
}

// optedInGatewaysInNamespace lists the Gateways of this controller's classes in
// one namespace that ask for a dedicated data plane. Shared by both
// Gateway-typed controllers: they enqueue the same set for the same reasons,
// and a second copy would be free to drift into disagreeing about who a
// namespace-scoped event affects.
func optedInGatewaysInNamespace(
	ctx context.Context,
	cli client.Client,
	controllerName string,
	namespace string,
) []reconcile.Request {
	var gateways gatewayv1.GatewayList
	if err := cli.List(ctx, &gateways, client.InNamespace(namespace)); err != nil {
		log.FromContext(ctx).Error(err, "listing Gateways to map a watched object; re-render trigger dropped",
			"namespace", namespace)

		return nil
	}

	if len(gateways.Items) == 0 {
		return nil
	}

	// A Gateway without its own parametersRef may still have a plane through
	// its class's default, so the classes are read for any candidate.
	classConfigs, err := managedClassConfigs(ctx, cli, controllerName)
	if err != nil {
		log.FromContext(ctx).Error(err,
			"listing GatewayClasses to map a watched object; re-render trigger dropped",
			"namespace", namespace)

		return nil
	}

	requests := make([]reconcile.Request, 0)

	for i := range gateways.Items {
		gateway := &gateways.Items[i]
		if _, dedicated := usesDedicatedPlane(gateway, classConfigs); !dedicated {
			continue
		}

		requests = append(requests, reconcile.Request{
			Name: gateway.Name, Namespace: gateway.Namespace,
		})
	}

	return requests
}

// classConfigWatchPredicates gates both Gateway-typed controllers'
// GatewayClassConfig watches. Everything they read from it lives in spec, so a
// status write has nothing to change.
func classConfigWatchPredicates() []predicate.Predicate {
	return []predicate.Predicate{predicate.GenerationChangedPredicate{}}
}

// classConfigInfraGateways enqueues every managed Gateway when a
// GatewayClassConfig referenced by one of this controller's classes changes,
// the same gate GatewayReconciler applies to this watch. Gateways on the
// shared plane are included: the class default can give them a plane or take
// it away.
func (r *GatewayInfraReconciler) classConfigInfraGateways(
	ctx context.Context,
	obj client.Object,
) []reconcile.Request {
	classConfig, ok := obj.(*v1alpha1.GatewayClassConfig)
	if !ok {
		return nil
	}

	mapper := &ConfigMapper{Client: r.Client, ControllerName: r.ControllerName}
	if !mapper.isConfigForOurClass(ctx, classConfig) {
		return nil
	}

	dedicated, err := managedInfraGateways(ctx, r.Client, r.ControllerName)
	if err != nil {
		log.FromContext(ctx).Error(err, "listing managed Gateways for a GatewayClassConfig change; re-render trigger dropped")

		return nil
	}

	shared, err := managedGateways(ctx, r.Client, r.ControllerName, false)
	if err != nil {
		log.FromContext(ctx).Error(err, "listing managed Gateways for a GatewayClassConfig change; re-render trigger dropped")

		return nil
	}

	gateways := slices.Concat(dedicated, shared)

	requests := make([]reconcile.Request, 0, len(gateways))
	for _, gateway := range gateways {
		requests = append(requests, reconcile.Request{Name: gateway.Name, Namespace: gateway.Namespace})
	}

	return requests
}

// gatewayClassInfraGateways enqueues every Gateway of a changed GatewayClass,
// whatever its controller: a new parametersRef can give its Gateways a plane or
// take it away, and a class handed to another controller leaves planes here to
// tear down.
func (r *GatewayInfraReconciler) gatewayClassInfraGateways(ctx context.Context, obj client.Object) []reconcile.Request {
	var gateways gatewayv1.GatewayList
	if err := r.List(ctx, &gateways); err != nil {
		log.FromContext(ctx).Error(err, "listing Gateways for a GatewayClass change; re-render trigger dropped")

		return nil
	}

	requests := make([]reconcile.Request, 0)

	for i := range gateways.Items {
		if string(gateways.Items[i].Spec.GatewayClassName) == obj.GetName() {
			requests = append(requests, reconcile.Request{
				Name: gateways.Items[i].Name, Namespace: gateways.Items[i].Namespace,
			})
		}
	}

	return requests
}

// dedicatedPlaneRefused reports whether this Gateway may not have a dedicated
// data plane: because it is refused as a whole (routebinding.GatewayRefused),
// because it claims a tunnel belonging to another namespace or to the
// GatewayClass, because Cloudflare does not confirm its claim, or because its
// namespace already holds as many planes as the operator allows.
//
// These run the same decision over the same shared claim set as the route
// partitioner and the Gateway reconciler, so all three agree on the same
// inputs; a lapsed Cloudflare confirmation reaches this layer through the
// Gateway status the Gateway reconciler writes on its requeue. An error here
// means the plane may be neither rendered nor removed: the verdict is unknown,
// or the managed classes disagree. The caller leaves any running plane alone.
func (r *GatewayInfraReconciler) dedicatedPlaneRefused(
	ctx context.Context,
	gateway *gatewayv1.Gateway,
) (bool, error) {
	if _, refused := routebinding.GatewayRefused(gateway); refused {
		return true, nil
	}

	// Reads the policy from THIS Gateway's class, while SyncAllRoutes reads it
	// from the first managed class. Why that is not a divergence is in
	// applyPlaneRefusals.
	policy, err := r.ConfigResolver.ResolveTunnelPolicyForGatewayClass(ctx, string(gateway.Spec.GatewayClassName))
	if err != nil {
		return false, errors.Wrap(err, "resolving tunnel policy for arbitration")
	}

	// Tunnel ownership is settled first, matching the order the Gateway
	// reconciler reports refusals in. The outcome here is the same either way
	// (both refusals tear the plane down and this layer writes no status), but
	// two layers deciding the same two things in opposite orders invites a
	// reader to look for a difference that is not there.
	//
	// allowSharedTunnels waives the contest between namespaces, never the
	// proof of a claim and never the capacity limit.
	classTunnel := canonicalTunnelID(policy.TunnelID)

	// One listing feeds both rules, so they judge the same Gateways.
	gateways, err := managedInfraGateways(ctx, r.Client, r.ControllerName)
	if err != nil {
		return false, errors.Wrap(err, "listing managed Gateways")
	}

	claims := collectTunnelClaims(ctx, gateways, r.ConfigResolver, classTunnel)

	rejections := tunnelownership.Arbitrate(classTunnel, policy.AllowSharedTunnels, claims)
	if _, refused := rejections[gateway.Namespace+"/"+gateway.Name]; refused {
		return true, nil
	}

	if overDataPlaneQuota(gateway, policy.MaxDataPlanesPerNamespace, gateways) {
		return true, nil
	}

	// Checked after the refusals, which remove a plane whatever the classes
	// say. A plane rendered now would never receive a config while route sync
	// programs nothing; the error is marked ErrInvalidParameters, so the caller
	// renders nothing, keeps a running plane and stops retrying.
	if err := managedClassConfigConflict(ctx, r.Client, r.ControllerName); err != nil {
		return false, err
	}

	return false, nil
}

// overDataPlaneQuota reports whether this Gateway's namespace already holds as
// many dedicated data planes as the operator allows.
//
// Refusing here removes the plane rather than leaving it unconfigured: a
// surviving pod keeps a cloudflared connector registered on its tunnel and
// keeps consuming the cluster capacity the cap exists to bound.
func overDataPlaneQuota(gateway *gatewayv1.Gateway, capacity *int32, gateways []*gatewayv1.Gateway) bool {
	return overQuotaGateways(capacity, collectDataPlaneClaims(gateways))[gateway.Namespace+"/"+gateway.Name]
}
