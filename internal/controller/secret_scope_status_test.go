package controller

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/api/v1alpha1"
)

// The three tests below pin that a Secret read refused by the scoped cache
// reaches the operator's eyes with its remedy. Each consumer treats NotFound as
// a verdict on the reference and writes its own text, so without the
// pass-through an operator sees "not found" for a Secret that exists and has
// to guess that the namespace is missing from
// perGatewayDataPlanes.extraSecretNamespaces.

const scopeRemedy = "extraSecretNamespaces"

// TestGatewayReconciler_ListenerCertRefOutsideSecretScope pins the listener
// condition for a certificateRef in a namespace the controller may not read.
func TestGatewayReconciler_ListenerCertRefOutsideSecretScope(t *testing.T) {
	t.Parallel()

	fakeClient := setupGatewayFakeClient(&corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "tls-cert", Namespace: "tenant"},
		Type:       corev1.SecretTypeTLS,
	})
	reconciler := &GatewayReconciler{
		Client: &secretScopeClient{Client: fakeClient, namespaces: scopedNamespaces("cf-system")},
		Scheme: fakeClient.Scheme(),
	}

	gateway := &gatewayv1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: "gw", Namespace: "tenant"}}
	listener := &gatewayv1.Listener{
		Name:     "https",
		Port:     443,
		Protocol: gatewayv1.HTTPSProtocolType,
		TLS: &gatewayv1.ListenerTLSConfig{
			CertificateRefs: []gatewayv1.SecretObjectReference{{Name: "tls-cert"}},
		},
	}

	status, reason, message, err := reconciler.validateTLSCertificateRefs(context.Background(), gateway, listener)
	require.NoError(t, err)
	assert.Equal(t, metav1.ConditionFalse, status)
	assert.Equal(t, string(gatewayv1.ListenerReasonInvalidCertificateRef), reason)
	assert.Contains(t, message, scopeRemedy, "the listener condition must name the remedy")
	assert.Contains(t, message, "tenant", "and the namespace it applies to")
}

// TestGatewayClassConfigReconciler_CredentialsSecretOutsideSecretScope pins
// the SecretsResolved message for credentials kept in an unlisted namespace.
func TestGatewayClassConfigReconciler_CredentialsSecretOutsideSecretScope(t *testing.T) {
	t.Parallel()

	fakeClient := setupGatewayFakeClient()
	reconciler := &GatewayClassConfigReconciler{
		Client:           &secretScopeClient{Client: fakeClient, namespaces: scopedNamespaces("cf-system")},
		Scheme:           fakeClient.Scheme(),
		DefaultNamespace: "cf-system",
	}

	config := &v1alpha1.GatewayClassConfig{
		Spec: v1alpha1.GatewayClassConfigSpec{
			CloudflareCredentialsSecretRef: &v1alpha1.SecretReference{Name: "cf-creds", Namespace: "creds"},
		},
	}

	ok, problems := reconciler.validateCredentialsSecret(context.Background(), config)
	assert.False(t, ok)
	require.Len(t, problems, 1)
	assert.Contains(t, problems[0], scopeRemedy)
	assert.Contains(t, problems[0], "creds")
}

// TestLoadGatewayClientCertPEM_OutsideSecretScope pins the Gateway ResolvedRefs
// message for a client certificate in an unlisted namespace, and that the
// sentinel still matches so the status path keeps classifying it a verdict on
// the reference rather than a transient failure.
func TestLoadGatewayClientCertPEM_OutsideSecretScope(t *testing.T) {
	t.Parallel()

	cli := &secretScopeClient{
		Client:     fake.NewClientBuilder().WithScheme(newClientCertScheme(t)).Build(),
		namespaces: scopedNamespaces("cf-system"),
	}
	gateway := gatewayWithClientCertRef("tenant", "gw", "client-cert", nil)

	_, _, err := loadGatewayClientCertPEM(context.Background(), cli, gateway, alwaysAllowGrant)
	require.Error(t, err)
	require.ErrorIs(t, err, errGatewayClientCertSecretNotFound)
	assert.NotErrorIs(t, err, errGatewayClientCertTransientError)
	assert.Contains(t, err.Error(), scopeRemedy)

	condition := buildClientCertResolvedRefsCondition(1, metav1.Now(), err)
	require.NotNil(t, condition)
	assert.Equal(t, metav1.ConditionFalse, condition.Status)
	assert.Contains(t, condition.Message, scopeRemedy)
}

// TestValidateListenerSetSecretExists_OutsideSecretScope pins the ListenerSet
// listener condition for a certificateRef in a namespace the controller may
// not read: the message names the remedy and the namespace.
func TestValidateListenerSetSecretExists_OutsideSecretScope(t *testing.T) {
	t.Parallel()

	fakeClient := setupGatewayFakeClient(&corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "tls-cert", Namespace: "tenant"},
		Type:       corev1.SecretTypeTLS,
	})
	cli := &secretScopeClient{Client: fakeClient, namespaces: scopedNamespaces("cf-system")}

	check, err := validateListenerSetSecretExists(
		context.Background(), cli, "tenant", gatewayv1.SecretObjectReference{Name: "tls-cert"})
	require.NoError(t, err)
	assert.Equal(t, metav1.ConditionFalse, check.Status)
	assert.Equal(t, string(gatewayv1.ListenerReasonInvalidCertificateRef), check.Reason)
	assert.Contains(t, check.Message, scopeRemedy, "the listener condition must name the remedy")
	assert.Contains(t, check.Message, "tenant", "and the namespace it applies to")
}
