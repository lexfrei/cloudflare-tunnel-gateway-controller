//go:build e2e

package e2e

import (
	"context"
	"crypto/tls"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	pb "sigs.k8s.io/gateway-api-conformance-images/echo-basic/grpcechoserver"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"
)

// statusGRPCService is the gRPC service name whose methods land on the echo's
// /status/<code> handler, which answers a bare HTTP status.
const statusGRPCService = "status"

// TestGRPCRouteNonGRPCBackendAnswersGRPCStatus routes gRPC calls to a plain
// HTTP backend that answers 404 and 503 and asserts the client gets the
// gRPC-mapped Unimplemented and Unavailable through the real tunnel, not an
// opaque stream error. The echo's /status handler is reachable over h2 only
// on its HTTPS port, hence the BackendTLSPolicy.
func TestGRPCRouteNonGRPCBackendAnswersGRPCStatus(t *testing.T) {
	cfg := loadTestConfig(t)

	if reason := grpcRequiresHTTP2SkipReason(cfg.TunnelProtocol); reason != "" {
		t.Skip(reason)
	}

	k8sClient := newK8sClient(t, cfg.KubeContext)

	setupTestNamespace(t, k8sClient, cfg)
	setupGateway(t, k8sClient, cfg)

	const backendName = "grpc-plain-http"

	serviceFQDN := backendName + "." + cfg.TestNamespace + ".svc.cluster.local"
	caPEM, certPEM, keyPEM := generateBackendCA(t, serviceFQDN)

	deployHTTPSEchoBackend(t, k8sClient, cfg.TestNamespace, backendName, caPEM, certPEM, keyPEM)

	policy := buildBackendTLSPolicy(backendName, cfg.TestNamespace, serviceFQDN)
	createBackendTLSPolicy(t, k8sClient, policy)

	t.Cleanup(func() { _ = k8sClient.Delete(context.Background(), policy) })

	route := buildGRPCServiceRoute("grpc-plain-http-e2e", cfg, statusGRPCService, backendName)
	createGRPCRoute(t, k8sClient, route)

	t.Cleanup(func() { _ = k8sClient.Delete(context.Background(), route) })

	waitForGRPCRouteAccepted(t, k8sClient, route)

	conn, err := grpc.NewClient(
		cfg.TunnelHostname+":443",
		grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{MinVersion: tls.VersionTLS12})),
	)
	require.NoError(t, err, "failed to create gRPC client")

	t.Cleanup(func() { _ = conn.Close() })

	for _, tc := range []struct {
		httpStatus int
		want       codes.Code
	}{
		{httpStatus: 404, want: codes.Unimplemented},
		{httpStatus: 503, want: codes.Unavailable},
	} {
		t.Run(strconv.Itoa(tc.httpStatus), func(t *testing.T) {
			method := "/" + statusGRPCService + "/" + strconv.Itoa(tc.httpStatus)

			var last *status.Status

			pollErr := wait.PollUntilContextTimeout(context.Background(), 3*time.Second, 120*time.Second, true,
				func(pollCtx context.Context) (bool, error) {
					callCtx, cancel := context.WithTimeout(pollCtx, 10*time.Second)
					defer cancel()

					last = status.Convert(conn.Invoke(callCtx, method, &pb.EchoRequest{}, &pb.EchoResponse{}))
					// An unprogrammed route also answers Unimplemented, so
					// the code alone does not prove the backend was reached.
					if last.Code() != tc.want || !strings.Contains(last.Message(), "HTTP "+strconv.Itoa(tc.httpStatus)) {
						t.Logf("%s: got %v, waiting for %v", method, last, tc.want)

						return false, nil
					}

					return true, nil
				},
			)
			require.NoErrorf(t, pollErr, "%s never answered %v naming HTTP %d; last: %v",
				method, tc.want, tc.httpStatus, last)
			assert.NotContains(t, last.Message(), "unexpected HTTP status code",
				"grpc-go's own HTTP mapping means the proxy sent no grpc-status")
		})
	}
}

// buildGRPCServiceRoute matches every method of service and sends it to
// backend's port 8080.
func buildGRPCServiceRoute(name string, cfg testConfig, service, backend string) *gatewayv1.GRPCRoute {
	route := buildGRPCRoute(name, cfg, backend)
	exact := gatewayv1.GRPCMethodMatchExact
	route.Spec.Rules[0].Matches = []gatewayv1.GRPCRouteMatch{
		{Method: &gatewayv1.GRPCMethodMatch{Type: &exact, Service: &service}},
	}

	return route
}

// deployHTTPSEchoBackend runs the echo-basic image in HTTP mode with its HTTPS
// listener on 8443 (the only port the Service exposes), so a request for
// /status/<code> is answered with that bare HTTP status over h2.
func deployHTTPSEchoBackend(t *testing.T, k8sClient client.Client, namespace, name, caPEM, certPEM, keyPEM string) {
	t.Helper()
	ctx := context.Background()

	applyObject(ctx, t, k8sClient, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: name + "-cert", Namespace: namespace},
		StringData: map[string]string{"tls.crt": certPEM, "tls.key": keyPEM},
	})
	applyObject(ctx, t, k8sClient, &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: name + "-ca", Namespace: namespace},
		Data:       map[string]string{"ca.crt": caPEM},
	})

	replicas := int32(1)

	applyObject(ctx, t, k8sClient, &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: appsv1.DeploymentSpec{
			Replicas: &replicas,
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": name}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": name}},
				Spec: corev1.PodSpec{
					Volumes: []corev1.Volume{{
						Name:         "tls",
						VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: name + "-cert"}},
					}},
					Containers: []corev1.Container{{
						Name:  name,
						Image: echoBasicImage,
						Env: []corev1.EnvVar{
							{Name: "TLS_SERVER_CERT", Value: "/tls/tls.crt"},
							{Name: "TLS_SERVER_PRIVKEY", Value: "/tls/tls.key"},
						},
						VolumeMounts: []corev1.VolumeMount{{Name: "tls", MountPath: "/tls", ReadOnly: true}},
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{corev1.ResourceCPU: *mustParseQuantity("10m")},
						},
					}},
				},
			},
		},
	})

	applyObject(ctx, t, k8sClient, &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: corev1.ServiceSpec{
			Selector: map[string]string{"app": name},
			Ports: []corev1.ServicePort{
				{Name: "https", Port: 8080, TargetPort: intstr.FromInt32(8443), Protocol: corev1.ProtocolTCP},
			},
		},
	})

	waitForDeployment(ctx, t, k8sClient, namespace, name, 120*time.Second)
}
