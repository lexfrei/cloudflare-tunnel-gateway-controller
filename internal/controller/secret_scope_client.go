package controller

import (
	"context"
	"fmt"
	"net/http"

	"github.com/cockroachdb/errors"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const secretsResource = "secrets"

// newSecretScopeClientFunc returns the manager's client constructor when the
// Secret cache is scoped to an explicit namespace set. It wraps the default
// client and answers a Secret read in a namespace outside that set with a
// NotFound of its own, before the cache is consulted: every Secret consumer in
// this controller classifies NotFound as a verdict on the reference (listener
// ResolvedRefs=False, InvalidParameters, a refused client-cert ref) and
// anything else as transient — and a transient error on one Gateway's Secret
// would stall its whole partition's config push and requeue forever, while
// nothing an operator does short of listing the namespace can ever heal it.
// Within this installation's visibility the Secret genuinely does not exist.
// The refusal is a secretOutOfScopeError, whose message names the namespace and
// the remedy; the consumers pass that text through to status. The set is the
// one the cache is built from, so the two cannot disagree, and the cache still
// fails closed on its own for a read that ever got past the wrapper.
func newSecretScopeClientFunc(namespaces map[string]cache.Config) func(*rest.Config, client.Options) (client.Client, error) {
	return func(config *rest.Config, options client.Options) (client.Client, error) {
		inner, err := client.New(config, options)
		if err != nil {
			return nil, err //nolint:wrapcheck // the manager reports its client constructor's error as-is
		}

		return &secretScopeClient{Client: inner, namespaces: namespaces}, nil
	}
}

// secretScopeClient refuses Secret reads outside the scoped cache's namespace
// set (see newSecretScopeClientFunc). Only the Secret cache is namespace-
// scoped, so only Secret reads are checked; every other kind, and a Secret
// list across all namespaces (which the cache itself restricts to its set),
// passes through.
type secretScopeClient struct {
	client.Client

	namespaces map[string]cache.Config
}

func (c *secretScopeClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, isSecret := obj.(*corev1.Secret); isSecret && !c.inScope(key.Namespace) {
		return newSecretOutOfScopeError(key.Namespace, key.Name)
	}

	return c.Client.Get(ctx, key, obj, opts...) //nolint:wrapcheck // transparent pass-through
}

func (c *secretScopeClient) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if _, isSecrets := list.(*corev1.SecretList); isSecrets {
		listOpts := client.ListOptions{}
		listOpts.ApplyOptions(opts)

		if listOpts.Namespace != "" && !c.inScope(listOpts.Namespace) {
			return newSecretOutOfScopeError(listOpts.Namespace, "")
		}
	}

	return c.Client.List(ctx, list, opts...) //nolint:wrapcheck // transparent pass-through
}

func (c *secretScopeClient) inScope(namespace string) bool {
	_, ok := c.namespaces[namespace]

	return ok
}

// secretOutOfScopeError is the NotFound StatusError the wrapper returns for a
// Secret outside the cache's namespace set. It is its own type so a consumer
// can tell it from an ordinary NotFound without matching text.
type secretOutOfScopeError struct {
	*apierrors.StatusError
}

func newSecretOutOfScopeError(namespace, name string) error {
	what := secretsResource
	if name != "" {
		what = fmt.Sprintf("secret %q", name)
	}

	return &secretOutOfScopeError{StatusError: &apierrors.StatusError{ErrStatus: metav1.Status{
		Status: metav1.StatusFailure,
		Code:   http.StatusNotFound,
		Reason: metav1.StatusReasonNotFound,
		Message: fmt.Sprintf(
			"%s not readable: namespace %q is outside the controller's scoped Secret cache (--secret-namespaces); "+
				"list it in perGatewayDataPlanes.extraSecretNamespaces to admit it",
			what, namespace),
		Details: &metav1.StatusDetails{Kind: secretsResource, Name: name},
	}}}
}

// secretNotFoundMessage is the text a consumer writes for a NotFound Secret
// read: the wrapper's own message (with the remedy) when the read was refused
// for being outside the scoped cache, fallback otherwise.
func secretNotFoundMessage(err error, fallback string) string {
	var outOfScope *secretOutOfScopeError
	if errors.As(err, &outOfScope) {
		return outOfScope.Error()
	}

	return fallback
}
