package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"sort"
	"strings"

	"github.com/cockroachdb/errors"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/logging"
)

// tokenRevisionAnnotation is stamped onto the proxy Deployment's pod
// template every time the tunnel-token Secret changes. Its value is the
// hex SHA-256 of the Secret's data map; toggling it forces the Deployment
// controller to roll the pods because the pod template hash changes.
// The same key on the Deployment's own metadata records the revision the
// running pods were started with, so first sight needs no roll.
//
// The annotation is namespaced to this project so it cannot collide with
// any Stakater Reloader / kustomize / external-restart tool the operator
// might also be running on the same Deployment.
//
//nolint:gosec // G101: this is an annotation key, not a credential.
const tokenRevisionAnnotation = "cf.k8s.lex.la/tunnel-token-revision"

// Static sentinels for config-parse failures so err113 stays happy and
// callers can `errors.Is` on them.
var (
	errEmptyProxyTokenSecret       = errors.New("--proxy-token-secret must not be empty")
	errInvalidProxyTokenSecret     = errors.New("--proxy-token-secret must be in `<namespace>/<name>` format")
	errInvalidProxyDeploymentLabel = errors.New("--proxy-deployment-label must be in `key=value` format")
)

// ProxySecretReconciler watches the tunnel-token Secret named in
// --proxy-token-secret. On any change to the Secret it patches the proxy
// Deployment(s)' pod template with a fresh revision annotation, which
// triggers a native rolling restart so cloudflared picks up the rotated
// credential.
//
// This closes the gap left by ESO / External Secrets Operator rotating
// the source Secret out-of-band: Kubernetes does NOT restart pods on
// Secret data change by itself; the env-from-secretKeyRef stays at the
// stale value until something bumps the pod template. Issue #114.
//
// When ProxyTokenSecret is empty (no --proxy-token-secret flag), the
// reconciler skips registration entirely.
type ProxySecretReconciler struct {
	Client client.Client

	// TokenSecretNamespace is the namespace of the tunnel-token Secret.
	TokenSecretNamespace string

	// TokenSecretName is the name of the tunnel-token Secret.
	TokenSecretName string

	// DeploymentLabelKey / DeploymentLabelValue select the proxy
	// Deployment(s) to roll on Secret change. When unset, defaults to
	// `app.kubernetes.io/component=proxy`.
	DeploymentLabelKey   string
	DeploymentLabelValue string

	// DeploymentName, when set, restricts the roll to the one Deployment of
	// that name (--proxy-deployment-name; the chart passes its own proxy's when per-Gateway planes are off).
	// The label selector alone matches EVERY release's proxy sharing the
	// namespace, and under the namespace-scoped RBAC patching a
	// foreign release's is Forbidden — identifying our own target by name
	// means foreign Deployments are never touched at all, and every patch
	// failure on the one that IS ours (including Forbidden, e.g. an admission
	// denial) propagates for retry rather than being mistaken for someone
	// else's. Empty keeps the label-only behaviour for hand-built installs.
	DeploymentName string
}

// NewProxySecretReconciler parses the controller config's
// `<namespace>/<name>` token-secret reference and optional
// `key=value` deployment label. Caller MUST ensure proxyTokenSecret is
// non-empty before invoking; empty is treated as a programmer error,
// not a runtime "watcher disabled" path (the manager's wiring layer
// filters that case out before getting here).
func NewProxySecretReconciler(c client.Client, proxyTokenSecret, proxyDeploymentLabel string) (*ProxySecretReconciler, error) {
	proxyTokenSecret = strings.TrimSpace(proxyTokenSecret)
	if proxyTokenSecret == "" {
		return nil, errEmptyProxyTokenSecret
	}

	parts := strings.SplitN(proxyTokenSecret, "/", 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return nil, fmt.Errorf("%w: got %q", errInvalidProxyTokenSecret, proxyTokenSecret)
	}

	labelKey := "app.kubernetes.io/component"
	labelValue := "proxy"

	if trimmed := strings.TrimSpace(proxyDeploymentLabel); trimmed != "" {
		labelParts := strings.SplitN(trimmed, "=", 2)
		if len(labelParts) != 2 || labelParts[0] == "" || labelParts[1] == "" {
			return nil, fmt.Errorf("%w: got %q", errInvalidProxyDeploymentLabel, proxyDeploymentLabel)
		}

		labelKey = labelParts[0]
		labelValue = labelParts[1]
	}

	return &ProxySecretReconciler{
		Client:               c,
		TokenSecretNamespace: parts[0],
		TokenSecretName:      parts[1],
		DeploymentLabelKey:   labelKey,
		DeploymentLabelValue: labelValue,
	}, nil
}

// Reconcile fires on any change to the watched tunnel-token Secret. It
// hashes the Secret's data map and hands that hash to patchRevision for
// every matching proxy Deployment. An unchanged hash writes nothing, so
// there is no spurious rollout on benign Secret events (e.g.
// resourceVersion-only churn from a metadata controller).
func (r *ProxySecretReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := logging.Component(ctx, "proxy-secret-reconciler")
	ctx = logging.WithLogger(ctx, logger)

	var secret corev1.Secret
	if err := r.Client.Get(ctx, req.NamespacedName, &secret); err != nil {
		if apierrors.IsNotFound(err) {
			// Secret was deleted; nothing to propagate. The proxy will
			// fail open on its next restart anyway -- we don't preemptively
			// scramble the Deployment annotation.
			return ctrl.Result{}, nil
		}

		return ctrl.Result{}, errors.Wrap(err, "fetch tunnel-token Secret")
	}

	revision := hashSecretData(secret.Data)

	var deployments appsv1.DeploymentList

	listOpts := []client.ListOption{
		client.InNamespace(secret.Namespace),
		client.MatchingLabels{r.DeploymentLabelKey: r.DeploymentLabelValue},
	}

	if err := r.Client.List(ctx, &deployments, listOpts...); err != nil {
		return ctrl.Result{}, errors.Wrap(err, "list proxy Deployments")
	}

	patched, foundTarget, err := r.rollDeployments(ctx, logger, deployments.Items, revision)
	if err != nil {
		return ctrl.Result{}, err
	}

	if r.DeploymentName != "" && !foundTarget {
		logger.Warn("no proxy Deployment matches --proxy-deployment-name; the rotated tunnel token will not reach the proxy",
			"deployment", secret.Namespace+"/"+r.DeploymentName,
			"label", r.DeploymentLabelKey+"="+r.DeploymentLabelValue)
	}

	logger.Info("proxy tunnel-token Secret reconciled",
		"secret", req.String(),
		"revision", revision,
		"deployments_patched", patched,
	)

	return ctrl.Result{}, nil
}

// rollDeployments records revision on each of this release's proxy
// Deployments among items and reports how many it patched and whether the
// --proxy-deployment-name target (any Deployment, when unset) was among them.
// A failed patch does not stop the others: the error joins every failure.
func (r *ProxySecretReconciler) rollDeployments(
	ctx context.Context,
	logger *slog.Logger,
	items []appsv1.Deployment,
	revision string,
) (int, bool, error) {
	patched := 0
	foundTarget := false

	var failures []error

	for idx := range items {
		dep := &items[idx]
		if controlledByGateway(dep) {
			continue
		}

		// Another release's proxy in the same namespace matches the generic
		// label too; when our own target is named, foreign Deployments are
		// not ours to roll — their release's controller does that — and under
		// the namespace-scoped RBAC patching them is Forbidden
		// anyway. Skipping BY NAME (not by swallowing Forbidden) keeps every
		// patch failure on our own Deployment — an admission denial or a
		// temporarily lost permission included — propagating for retry.
		if r.DeploymentName != "" && dep.Name != r.DeploymentName {
			logger.Debug("skipping a proxy Deployment that is not this release's --proxy-deployment-name target",
				"deployment", dep.Namespace+"/"+dep.Name)

			continue
		}

		foundTarget = true

		// One Deployment's failure must not keep the rotated token from the
		// others: attempt every one and return the failures joined, so the
		// reconcile still retries.
		if err := r.patchRevision(ctx, dep, revision); err != nil {
			failures = append(failures, errors.Wrapf(err, "patch Deployment %s/%s", dep.Namespace, dep.Name))

			continue
		}

		patched++
	}

	return patched, foundTarget, errors.Join(failures...)
}

// patchRevision records revision on the Deployment metadata and, when
// the pods were started with a different one, on the pod template too,
// which rolls them. The last known revision is the pod template's, else
// the metadata's. With neither set the Deployment has never been seen:
// its pods started with the Secret as it is now, so only the metadata is
// written. If the known revision already matches the call is skipped --
// a server-side apply with an identical patch body still bumps the
// Deployment's generation in some Kubernetes versions, which would
// spuriously roll the pods.
func (r *ProxySecretReconciler) patchRevision(ctx context.Context, dep *appsv1.Deployment, revision string) error {
	known := dep.Spec.Template.Annotations[tokenRevisionAnnotation]
	if known == "" {
		known = dep.Annotations[tokenRevisionAnnotation]
	}

	if known == revision {
		return nil
	}

	patch := client.MergeFrom(dep.DeepCopy())

	if dep.Annotations == nil {
		dep.Annotations = map[string]string{}
	}

	dep.Annotations[tokenRevisionAnnotation] = revision

	if known != "" {
		if dep.Spec.Template.Annotations == nil {
			dep.Spec.Template.Annotations = map[string]string{}
		}

		dep.Spec.Template.Annotations[tokenRevisionAnnotation] = revision
	}

	if err := r.Client.Patch(ctx, dep, patch); err != nil {
		return errors.Wrap(err, "merge-patch Deployment annotation")
	}

	return nil
}

// SetupWithManager registers the watcher with the manager. The
// predicate filters EVERY non-target Secret event out before it
// enqueues a Reconcile request -- the controller is per-Secret, so
// any other Secret churn in the cluster is irrelevant. A proxy
// Deployment with no revision recorded on it, whether new or replaced
// without its annotations, enqueues the same Secret, so its revision is
// recorded before the next rotation.
func (r *ProxySecretReconciler) SetupWithManager(mgr ctrl.Manager) error {
	toTokenSecret := handler.EnqueueRequestsFromMapFunc(func(context.Context, client.Object) []reconcile.Request {
		return []reconcile.Request{{NamespacedName: r.TokenSecretKey()}}
	})

	if err := ctrl.NewControllerManagedBy(mgr).
		Named("proxy-secret-reconciler").
		For(&corev1.Secret{}, builder.WithPredicates(r.matchesTokenSecret())).
		Watches(&appsv1.Deployment{}, toTokenSecret, builder.WithPredicates(r.matchesUnrecordedProxyDeployment())).
		Complete(r); err != nil {
		return errors.Wrap(err, "setup proxy secret reconciler")
	}

	return nil
}

func (r *ProxySecretReconciler) matchesTokenSecret() predicate.Predicate {
	matches := func(obj client.Object) bool {
		return obj.GetNamespace() == r.TokenSecretNamespace && obj.GetName() == r.TokenSecretName
	}

	return predicate.Funcs{
		CreateFunc:  func(e event.CreateEvent) bool { return matches(e.Object) },
		UpdateFunc:  func(e event.UpdateEvent) bool { return matches(e.ObjectNew) },
		DeleteFunc:  func(e event.DeleteEvent) bool { return matches(e.Object) },
		GenericFunc: func(e event.GenericEvent) bool { return matches(e.Object) },
	}
}

func (r *ProxySecretReconciler) matchesUnrecordedProxyDeployment() predicate.Predicate {
	matches := func(obj client.Object) bool {
		dep, ok := obj.(*appsv1.Deployment)
		if !ok || dep.Namespace != r.TokenSecretNamespace || dep.Labels[r.DeploymentLabelKey] != r.DeploymentLabelValue ||
			controlledByGateway(dep) {
			return false
		}

		return dep.Annotations[tokenRevisionAnnotation] == "" &&
			dep.Spec.Template.Annotations[tokenRevisionAnnotation] == ""
	}

	return predicate.Funcs{
		CreateFunc:  func(e event.CreateEvent) bool { return matches(e.Object) },
		UpdateFunc:  func(e event.UpdateEvent) bool { return matches(e.ObjectNew) },
		DeleteFunc:  func(event.DeleteEvent) bool { return false },
		GenericFunc: func(event.GenericEvent) bool { return false },
	}
}

// controlledByGateway reports whether a Deployment is a per-Gateway data
// plane. Those carry the proxy label too, but they read the token Secret
// their GatewayConfig names and the Gateway infra reconciler rolls them on its
// change, so the shared token must not.
func controlledByGateway(obj metav1.Object) bool {
	owner := metav1.GetControllerOf(obj)
	if owner == nil || owner.Kind != kindGateway {
		return false
	}

	gv, err := schema.ParseGroupVersion(owner.APIVersion)

	return err == nil && gv.Group == gatewayv1.GroupName
}

// TokenSecretKey returns the NamespacedName of the watched Secret;
// exposed for tests so they can synthesise reconcile requests without
// reaching into the struct directly.
func (r *ProxySecretReconciler) TokenSecretKey() types.NamespacedName {
	return types.NamespacedName{Namespace: r.TokenSecretNamespace, Name: r.TokenSecretName}
}

// hashSecretData returns the hex SHA-256 of the Secret's data map,
// computed in a key-sorted order so the result is deterministic and
// independent of map iteration order. Used as the value of the
// pod-template revision annotation.
func hashSecretData(data map[string][]byte) string {
	keys := make([]string, 0, len(data))
	for k := range data {
		keys = append(keys, k)
	}

	sort.Strings(keys)

	hasher := sha256.New()
	for _, k := range keys {
		_, _ = fmt.Fprintf(hasher, "%s=", k)
		_, _ = hasher.Write(data[k])
		_, _ = hasher.Write([]byte{0})
	}

	return hex.EncodeToString(hasher.Sum(nil))
}
