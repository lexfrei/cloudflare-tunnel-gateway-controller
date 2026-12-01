package controller

import (
	"context"
	"fmt"
	"time"

	"github.com/cockroachdb/errors"
	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/api/v1alpha1"
	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/internal/logging"
)

const (
	// ConditionTypeValid indicates whether the GatewayClassConfig is valid.
	ConditionTypeValid = "Valid"

	// ConditionTypeSecretsResolved indicates whether all referenced secrets exist.
	ConditionTypeSecretsResolved = "SecretsResolved"

	// configValidationRequeueDelay is the delay before re-validating config.
	configValidationRequeueDelay = 5 * time.Minute
)

// GatewayClassConfigReconciler reconciles GatewayClassConfig resources.
// It validates the configuration and updates status conditions.
type GatewayClassConfigReconciler struct {
	client.Client

	Scheme           *runtime.Scheme
	DefaultNamespace string
}

func (r *GatewayClassConfigReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	var config v1alpha1.GatewayClassConfig

	err := r.Get(ctx, req.NamespacedName, &config)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}

		return ctrl.Result{}, errors.Wrap(err, "failed to get GatewayClassConfig")
	}

	logger.V(logging.DebugV).Info("validating GatewayClassConfig", "name", config.Name)

	// Update status with retry to handle concurrent modifications
	configKey := req.NamespacedName

	err = retry.RetryOnConflict(retry.DefaultRetry, func() error {
		// Get fresh copy to avoid conflict errors
		var freshConfig v1alpha1.GatewayClassConfig
		// A GatewayClassConfig deleted since the reconcile read it has no
		// status to write.
		if err := r.Get(ctx, configKey, &freshConfig); err != nil {
			return errors.Wrap(client.IgnoreNotFound(err), "failed to get fresh GatewayClassConfig")
		}

		// Skip if a newer reconcile already advanced this config's status past
		// the generation we observed (observedGeneration regression guard).
		if statusGenerationStale(config.Generation, freshConfig.Status.Conditions) {
			return nil
		}

		// Validate secrets and collect conditions, merged over the stored
		// conditions so an unchanged condition keeps its LastTransitionTime
		// (metav1.Condition's contract: the timestamp marks the last STATUS
		// transition, not the last reconcile). This CRD has no other status
		// writer, so every stored condition belongs to this controller and a
		// type no longer emitted is dropped rather than kept.
		conditions := preserveOwnedConditionTransitions(
			freshConfig.Status.Conditions, r.validateConfig(ctx, &freshConfig),
		)
		if apiequality.Semantic.DeepEqual(freshConfig.Status.Conditions, conditions) {
			return nil
		}

		freshConfig.Status.Conditions = conditions

		return updateStatusUnlessGone(ctx, r.Client, &freshConfig, "GatewayClassConfig")
	})
	if err != nil {
		return ctrl.Result{}, errors.Wrap(err, "failed to update GatewayClassConfig status after retries")
	}

	// Requeue periodically to re-validate (secrets might be created/deleted)
	return ctrl.Result{RequeueAfter: configValidationRequeueDelay, Priority: new(priorityGatewayClassConfig)}, nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *GatewayClassConfigReconciler) SetupWithManager(mgr ctrl.Manager) error {
	//nolint:wrapcheck // controller-runtime builder pattern
	return ctrl.NewControllerManagedBy(mgr).
		For(&v1alpha1.GatewayClassConfig{}).
		// Watch Secrets to re-validate when they change
		Watches(
			&corev1.Secret{},
			handler.EnqueueRequestsFromMapFunc(r.secretToConfigs),
		).
		Complete(r)
}

func (r *GatewayClassConfigReconciler) validateConfig(
	ctx context.Context,
	config *v1alpha1.GatewayClassConfig,
) []metav1.Condition {
	now := metav1.Now()

	// Validate credentials secret. In v3 this is the only spec-level
	// validation the controller performs — the legacy tunnel-token check
	// is gone since the proxy receives its token directly from chart values.
	credResolved, validationErrors := r.validateCredentialsSecret(ctx, config)

	return []metav1.Condition{
		r.buildSecretsCondition(credResolved, config.Generation, now),
		r.buildValidCondition(validationErrors, config.Generation, now),
	}
}

func (r *GatewayClassConfigReconciler) validateCredentialsSecret(
	ctx context.Context,
	config *v1alpha1.GatewayClassConfig,
) (bool, []string) {
	credRef := config.Spec.CloudflareCredentialsSecretRef
	if credRef == nil {
		// No-API mode: nothing is referenced, so there is nothing to resolve
		// or to fail — the config is valid without a credentials Secret.
		return true, nil
	}

	credNamespace := credRef.Namespace
	if credNamespace == "" {
		credNamespace = r.DefaultNamespace
	}

	credSecret := &corev1.Secret{}

	credErr := r.Get(ctx, types.NamespacedName{Name: credRef.Name, Namespace: credNamespace}, credSecret)
	if credErr != nil {
		var errs []string
		if apierrors.IsNotFound(credErr) {
			errs = append(errs, secretNotFoundMessage(credErr,
				fmt.Sprintf("credentials secret '%s' not found in namespace '%s'", credRef.Name, credNamespace)))
		} else {
			errs = append(errs, "failed to get credentials secret: "+credErr.Error())
		}

		return false, errs
	}

	// Check for required key
	apiTokenKey := credRef.GetAPITokenKey()
	if _, ok := credSecret.Data[apiTokenKey]; !ok {
		return false, []string{fmt.Sprintf("credentials secret missing key '%s'", apiTokenKey)}
	}

	return true, nil
}

func (r *GatewayClassConfigReconciler) buildSecretsCondition(
	resolved bool,
	generation int64,
	now metav1.Time,
) metav1.Condition {
	if resolved {
		return metav1.Condition{
			Type:               ConditionTypeSecretsResolved,
			Status:             metav1.ConditionTrue,
			ObservedGeneration: generation,
			LastTransitionTime: now,
			Reason:             "SecretsFound",
			Message:            "All referenced secrets exist and contain required keys",
		}
	}

	return metav1.Condition{
		Type:               ConditionTypeSecretsResolved,
		Status:             metav1.ConditionFalse,
		ObservedGeneration: generation,
		LastTransitionTime: now,
		Reason:             "SecretsMissing",
		Message:            "One or more referenced secrets are missing or invalid",
	}
}

func (r *GatewayClassConfigReconciler) buildValidCondition(
	validationErrors []string,
	generation int64,
	now metav1.Time,
) metav1.Condition {
	if len(validationErrors) == 0 {
		return metav1.Condition{
			Type:               ConditionTypeValid,
			Status:             metav1.ConditionTrue,
			ObservedGeneration: generation,
			LastTransitionTime: now,
			Reason:             "Valid",
			Message:            "Configuration is valid",
		}
	}

	// Build error message
	errMsg := validationErrors[0]
	if len(validationErrors) > 1 {
		errMsg = fmt.Sprintf("%s (and %d more errors)", errMsg, len(validationErrors)-1)
	}

	errMsg = truncateMessage(errMsg)

	return metav1.Condition{
		Type:               ConditionTypeValid,
		Status:             metav1.ConditionFalse,
		ObservedGeneration: generation,
		LastTransitionTime: now,
		Reason:             "Invalid",
		Message:            errMsg,
	}
}

func (r *GatewayClassConfigReconciler) secretToConfigs(
	ctx context.Context,
	obj client.Object,
) []reconcile.Request {
	secret, ok := obj.(*corev1.Secret)
	if !ok {
		return nil
	}

	// List all GatewayClassConfigs and check if any reference this secret
	var configList v1alpha1.GatewayClassConfigList

	err := r.List(ctx, &configList)
	if err != nil {
		return nil
	}

	var requests []reconcile.Request

	for i := range configList.Items {
		cfg := &configList.Items[i]

		if SecretMatchesConfig(secret, cfg) {
			requests = append(requests, reconcile.Request{
				Name: cfg.Name,
			})
		}
	}

	return requests
}
