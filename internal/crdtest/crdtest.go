// Package crdtest gives tests a real Kubernetes API server (envtest) with the generated CRDs of
// api/v1alpha1 installed. One server runs per test process, started by the first New; every test
// gets a namespace of its own. The server binaries come from KUBEBUILDER_ASSETS, which the mise
// test tasks set through setup-envtest; without it a test fails, it never skips.
//
// A package that uses New has a TestMain that calls Run, which stops the server at the end:
//
//	func TestMain(m *testing.M) { os.Exit(crdtest.Run(m)) }
package crdtest

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8sscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	"github.com/szymonrychu/any-agents-matrix-connector/api/v1alpha1"
)

const assetsEnv = "KUBEBUILDER_ASSETS"

var (
	startOnce sync.Once
	env       *envtest.Environment
	startErr  error
)

// Cluster is a test's view of the API server.
type Cluster struct {
	// Config reaches the API server as an administrator.
	Config *rest.Config
	// Client reads and writes all kinds of api/v1alpha1 and the core kinds.
	Client client.Client
	// Namespace is empty and belongs to this test alone.
	Namespace string
}

// Run runs the tests of the package and then stops the API server, if a test started one.
func Run(m *testing.M) int { return Stop(m.Run()) }

// Stop stops the API server, if a test started one, and returns code, or 1 when the server did
// not stop. A TestMain that runs the tests more than once calls it after the last run.
func Stop(code int) int {
	if env != nil {
		if err := env.Stop(); err != nil && code == 0 {
			fmt.Println("crdtest: stopping the API server:", err)
			code = 1
		}
	}
	return code
}

// New starts the API server on first use and returns a cluster with a namespace of its own.
func New(t testing.TB) *Cluster {
	t.Helper()
	startOnce.Do(func() { startErr = start() })
	if startErr != nil {
		t.Fatal(startErr)
	}
	s := runtime.NewScheme()
	if err := errors.Join(k8sscheme.AddToScheme(s), v1alpha1.AddToScheme(s)); err != nil {
		t.Fatal(err)
	}
	c, err := client.New(env.Config, client.Options{Scheme: s})
	if err != nil {
		t.Fatal(err)
	}
	ns := "t-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	if err := c.Create(t.Context(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}); err != nil {
		t.Fatal(err)
	}
	return &Cluster{Config: env.Config, Client: c, Namespace: ns}
}

// Kubeconfig writes a kubeconfig file of the API server, as an administrator, into a directory of
// the test and returns its path. A process under test takes it through KUBECONFIG.
func (c *Cluster) Kubeconfig(t testing.TB) string { return c.KubeconfigVia(t, c.Config.Host) }

// KubeconfigVia is Kubeconfig for another address of the same API server, such as a proxy of the test.
func (c *Cluster) KubeconfigVia(t testing.TB, host string) string {
	t.Helper()
	cfg := clientcmdapi.NewConfig()
	cfg.Clusters["envtest"] = &clientcmdapi.Cluster{Server: host, CertificateAuthorityData: c.Config.CAData}
	cfg.AuthInfos["admin"] = &clientcmdapi.AuthInfo{ClientCertificateData: c.Config.CertData, ClientKeyData: c.Config.KeyData}
	cfg.Contexts["envtest"] = &clientcmdapi.Context{Cluster: "envtest", AuthInfo: "admin", Namespace: c.Namespace}
	cfg.CurrentContext = "envtest"
	path := filepath.Join(t.TempDir(), "kubeconfig")
	if err := clientcmd.WriteToFile(*cfg, path); err != nil {
		t.Fatal(err)
	}
	return path
}

// CRDDir is the directory of the generated CRDs, found from this source file.
func CRDDir() string {
	_, file, _, _ := goruntime.Caller(0)
	return filepath.Join(filepath.Dir(file), "..", "..", "charts", "any-agents-matrix-connector-crds", "templates")
}

func start() error {
	if os.Getenv(assetsEnv) == "" {
		return errors.New(assetsEnv + " is not set: run the tests with mise run test (it installs the API server binaries through setup-envtest)")
	}
	e := newEnvironment()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := e.Start(); done <- err }()
	select {
	case err := <-done:
		if err != nil {
			_ = e.Stop()
			return fmt.Errorf("starting the API server: %w", err)
		}
	case <-ctx.Done():
		return errors.New("starting the API server took more than 2 minutes")
	}
	env = e
	return nil
}

// newEnvironment is the API server the tests start. UseExistingCluster is set to false on purpose:
// left nil, the USE_EXISTING_CLUSTER variable of the shell would turn it on, and the tests would
// install and delete the CRDs in a real cluster.
func newEnvironment() *envtest.Environment {
	useExisting := false
	return &envtest.Environment{
		UseExistingCluster:    &useExisting,
		CRDDirectoryPaths:     []string{CRDDir()},
		ErrorIfCRDPathMissing: true,
		CRDInstallOptions:     envtest.CRDInstallOptions{MaxTime: 60 * time.Second},
	}
}
