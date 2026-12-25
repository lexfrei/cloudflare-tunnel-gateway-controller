package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// SecretReference is a reference to a Kubernetes Secret.
type SecretReference struct {
	// Name of the Secret.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`

	// Namespace of the Secret. Defaults to the namespace the controller runs in.
	// +optional
	Namespace string `json:"namespace,omitempty"`

	// Key in the Secret. Defaults to "api-token".
	// +optional
	Key string `json:"key,omitempty"`
}

// GatewayClassConfigSpec defines the desired state of GatewayClassConfig.
type GatewayClassConfigSpec struct {
	// CloudflareCredentialsSecretRef references a Secret containing Cloudflare API credentials.
	// The Secret must hold a valid Cloudflare API token under the key named by
	// Key, which defaults to "api-token".
	//
	// Optional. Without it the controller runs in no-API mode and makes no
	// Cloudflare API calls for the shared data plane; see
	// https://cf.k8s.lex.la/latest/configuration/gatewayclassconfig/#no-api-mode.
	// +optional
	CloudflareCredentialsSecretRef *SecretReference `json:"cloudflareCredentialsSecretRef,omitempty"`

	// AccountID is the Cloudflare account ID. Optional - if not specified, it will be
	// read from the credentials secret ("account-id" key) or auto-detected if the API token
	// has access to only one account. Ignored when CloudflareCredentialsSecretRef
	// is unset (no-API mode): no API call needs an account.
	//
	// When set, must be a 32-character lowercase hexadecimal string -- the format
	// Cloudflare uses for account IDs. Validated server-side via a CRD-level CEL
	// rule (Kubernetes >= 1.25) so an invalid value is rejected at admission time,
	// before the controller has to reconcile it. Empty string passes through
	// because the field is optional.
	// +optional
	// +kubebuilder:validation:XValidation:rule="self == '' || self.matches('^[a-f0-9]{32}$')",message="accountID must be a 32-character lowercase hexadecimal string (Cloudflare account ID format)"
	AccountID string `json:"accountId,omitempty"`

	// TunnelID is the Cloudflare Tunnel UUID.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Pattern=`^[a-f0-9]{8}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{12}$`
	TunnelID string `json:"tunnelID"` //nolint:tagliatelle // Cloudflare API uses tunnelID

	// AllowSharedTunnels permits a Gateway with a dedicated data plane to serve
	// a Cloudflare Tunnel that another namespace's Gateway, or this
	// GatewayClass itself, already serves.
	//
	// Off by default, because holding a tunnel's connector token proves access
	// to the tunnel, not a right to the routes another namespace serves on it,
	// and one token can end up in two namespaces. Sharing a tunnel merges both
	// parties' routes into one ingress document and pushes the union to both
	// parties' proxies. With this off, such a Gateway is refused with
	// Accepted=False/InvalidParameters and none of its routes are programmed.
	// A claim Cloudflare does not confirm is refused either way.
	//
	// Turn it on only where every party on a shared tunnel is trusted to see
	// the others' routes — a single-tenant cluster, or a migration from the
	// shared plane to dedicated ones. It lives here, on the cluster-scoped
	// GatewayClassConfig, precisely so a tenant cannot grant it to themselves.
	// +optional
	AllowSharedTunnels bool `json:"allowSharedTunnels,omitempty"`

	// MaxDataPlanesPerNamespace limits how many Gateways in one namespace may
	// each have a dedicated data plane.
	//
	// Every opted-in Gateway renders a proxy Deployment, a headless Service, a
	// NetworkPolicy and an optional HPA into its own namespace, and registers a
	// connector on its tunnel. A tenant able to create Gateways and
	// GatewayConfigs can otherwise multiply that as far as they like. Past the
	// cap the newest Gateways are refused with
	// Accepted=False/DataPlaneQuotaExceeded and their planes are not rendered.
	// Oldest first (creation timestamp, then UID), so a Gateway created now
	// takes a free slot or is refused and never evicts one already serving. Two
	// things do evict, tearing down a running plane on the next reconcile:
	// lowering the cap below what a namespace already holds, and an OLDER
	// Gateway opting in later, since the order is by creation timestamp rather
	// than by when the plane was asked for.
	//
	// Counted per namespace over every Gateway with a dedicated data plane,
	// whether it carries spec.infrastructure.parametersRef or gets one from
	// PerGatewayDataPlanes, including ones already refused for
	// something else and ones whose configuration does not currently resolve.
	// Counting only the ones that resolve would let a tenant make a token
	// unreadable to slip another Gateway under the cap.
	//
	// Omitting the field means unlimited, which is what an upgrade that does not
	// set it gets. 0 is rejected rather than accepted as a second spelling of
	// unlimited: it is what an operator writes for "no dedicated planes here",
	// and granting the opposite would fail open. It lives here, on the
	// cluster-scoped GatewayClassConfig, so a tenant cannot raise it.
	// +optional
	// +kubebuilder:validation:Minimum=1
	MaxDataPlanesPerNamespace *int32 `json:"maxDataPlanesPerNamespace,omitempty"`

	// RestrictPerGatewayEgress narrows the egress of the per-Gateway data
	// planes of this class, and only those: the shared proxy's egress is set
	// by the chart value proxy.networkPolicy.egressRestricted, which this
	// field neither reads nor changes. The planes get the rules that value
	// gives the shared proxy: DNS on port 53, the controller's Cloudflare IP
	// ranges on TCP 443 and TCP and UDP 7844, and TCP to pods in any
	// namespace.
	//
	// Backends and authorization services outside the cluster stop being
	// reachable from these planes. NetworkPolicies are additive, so a tenant
	// allowed to create NetworkPolicies in its namespace can open egress for
	// its own plane again.
	//
	// While the controller cannot render the policy, because it runs with
	// --render-network-policy=false or has no usable Cloudflare IP ranges, turning
	// this on restricts nothing: the class's Gateways with a dedicated data
	// plane are refused with Accepted=False/InvalidParameters, no new plane is
	// rendered, and a plane already running keeps the NetworkPolicy it had,
	// so one rendered before the field was set stays unrestricted.
	// Check the Gateways' Accepted condition after turning it on. It lives
	// here, on the cluster-scoped GatewayClassConfig, so a tenant cannot
	// switch it off.
	// +optional
	RestrictPerGatewayEgress bool `json:"restrictPerGatewayEgress,omitempty"`

	// PerGatewayDataPlanes makes a dedicated data plane the default for every
	// Gateway of this class. Omitted, a Gateway without
	// spec.infrastructure.parametersRef is served by the shared data plane.
	// +optional
	PerGatewayDataPlanes *PerGatewayDataPlanes `json:"perGatewayDataPlanes,omitempty"`
}

// PerGatewayDataPlanes configures the dedicated data plane a Gateway of the
// class gets when it names no GatewayConfig itself.
type PerGatewayDataPlanes struct {
	// DefaultGatewayConfigName gives every Gateway of the class without
	// spec.infrastructure.parametersRef a dedicated data plane, configured as
	// if it referenced the GatewayConfig of this name in the Gateway's own
	// namespace. Its connector token decides the tunnel, so Gateways in one
	// namespace share a tunnel unless one names its own GatewayConfig.
	//
	// A Gateway whose namespace has no GatewayConfig of this name is refused
	// with Accepted=False/InvalidParameters rather than served by the shared
	// data plane. A Gateway's own parametersRef replaces this default; the
	// two are never merged. Tunnel arbitration, AllowSharedTunnels and
	// MaxDataPlanesPerNamespace apply to these Gateways as to any other with
	// a dedicated data plane.
	//
	// A controller that runs with dedicated data planes disabled refuses
	// every Gateway of such a class with
	// Accepted=False/PerGatewayDataPlanesDisabled, whether or not the
	// GatewayConfig exists.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	DefaultGatewayConfigName string `json:"defaultGatewayConfigName,omitempty"`
}

// DefaultGatewayConfigName returns the class's default GatewayConfig name, or
// "" when the class keeps the shared data plane as its default.
func (s *GatewayClassConfigSpec) DefaultGatewayConfigName() string {
	if s.PerGatewayDataPlanes == nil {
		return ""
	}

	return s.PerGatewayDataPlanes.DefaultGatewayConfigName
}

// GatewayClassConfigStatus defines the observed state of GatewayClassConfig.
type GatewayClassConfigStatus struct {
	// Conditions describe the current state of the GatewayClassConfig.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster,shortName=gcconfig
// +kubebuilder:printcolumn:name="Tunnel ID",type=string,JSONPath=`.spec.tunnelID`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// GatewayClassConfig is the Schema for the gatewayclassconfigs API.
// It provides configuration for Cloudflare Tunnel Gateway API implementation.
type GatewayClassConfig struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   GatewayClassConfigSpec   `json:"spec,omitempty"`
	Status GatewayClassConfigStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// GatewayClassConfigList contains a list of GatewayClassConfig.
type GatewayClassConfigList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`

	Items []GatewayClassConfig `json:"items"`
}

// GetAPITokenKey returns the key for API token in the secret.
func (r *SecretReference) GetAPITokenKey() string {
	if r.Key == "" {
		return "api-token"
	}

	return r.Key
}
