//go:build envtest

package controller

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	certificatesv1 "k8s.io/api/certificates/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
	gatewayv1beta1 "sigs.k8s.io/gateway-api/apis/v1beta1"

	"github.com/lexfrei/cloudflare-tunnel-gateway-controller/api/v1alpha1"
)

var (
	testEnv      *envtest.Environment
	envK8sClient client.Client
	envCfg       *rest.Config
	envScheme    *runtime.Scheme
)

func TestMain(m *testing.M) {
	// Find the CRD path relative to test file location.
	crdPath := filepath.Join("..", "..", "charts", "cloudflare-tunnel-gateway-controller", "crds")

	testEnv = &envtest.Environment{
		CRDDirectoryPaths: []string{
			crdPath,
			filepath.Join(gatewayAPIModuleDir(), "config", "crd", "standard"),
		},
		ErrorIfCRDPathMissing: true,
	}

	var err error

	envCfg, err = testEnv.Start()
	if err != nil {
		panic(err)
	}

	// Build scheme with all required types.
	envScheme = runtime.NewScheme()

	if err := gatewayv1.Install(envScheme); err != nil {
		panic(err)
	}

	if err := gatewayv1beta1.Install(envScheme); err != nil {
		panic(err)
	}

	if err := v1alpha1.AddToScheme(envScheme); err != nil {
		panic(err)
	}

	if err := corev1.AddToScheme(envScheme); err != nil {
		panic(err)
	}

	if err := appsv1.AddToScheme(envScheme); err != nil {
		panic(err)
	}

	if err := autoscalingv2.AddToScheme(envScheme); err != nil {
		panic(err)
	}

	if err := networkingv1.AddToScheme(envScheme); err != nil {
		panic(err)
	}

	if err := certificatesv1.AddToScheme(envScheme); err != nil {
		panic(err)
	}

	envK8sClient, err = client.New(envCfg, client.Options{Scheme: envScheme})
	if err != nil {
		panic(err)
	}

	code := m.Run()

	if err := testEnv.Stop(); err != nil {
		panic(err)
	}

	os.Exit(code)
}

// gatewayAPIModuleDir returns the module cache directory of the
// sigs.k8s.io/gateway-api version go.mod requires. vendor/ holds only its Go
// packages, not the CRD manifests, so the module is downloaded; go mod
// download checks it against go.sum, and a bump of the module moves the CRDs
// with it.
func gatewayAPIModuleDir() string {
	cmd := exec.CommandContext(context.Background(), "go", "mod", "download", "-json", "sigs.k8s.io/gateway-api")
	cmd.Stderr = os.Stderr

	out, err := cmd.Output()
	if err != nil {
		panic(err)
	}

	var mod struct {
		Dir string `json:"dir"` // encoding/json matches the "Dir" key case-insensitively
	}

	err = json.Unmarshal(out, &mod)
	if err != nil {
		panic(err)
	}

	if mod.Dir == "" {
		panic("go mod download reported no directory for sigs.k8s.io/gateway-api")
	}

	return mod.Dir
}
