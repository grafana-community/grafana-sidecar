// Package e2e tests the container image with a real Kubernetes API server and a
// real Grafana. It is a module of its own to keep its dependencies away from
// the sidecar.
package e2e

import (
	"bytes"
	"cmp"
	"context"
	"embed"
	"io"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/k3s"
	"github.com/testcontainers/testcontainers-go/network"
	"github.com/testcontainers/testcontainers-go/wait"
	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
)

const (
	namespace = "default"

	sidecarPort = "8080/tcp"
	grafanaPort = "3000/tcp"

	provisioningPath = "/etc/grafana/provisioning"
	dashboardsPath   = "/tmp/dashboards"

	// Grafana reads the password from the file, and so does the sidecar.
	adminPasswordPath = "/admin-password"
	adminPassword     = "$__file{" + adminPasswordPath + "}"
)

//go:embed testdata
var testdata embed.FS

func readFile(t *testing.T, name string) string {
	t.Helper()

	raw, err := testdata.ReadFile("testdata/" + name)
	require.NoError(t, err)

	return string(raw)
}

func file(path, content string) testcontainers.ContainerFile {
	return testcontainers.ContainerFile{Reader: strings.NewReader(content), ContainerFilePath: path, FileMode: 0o644}
}

// kubeFiles returns new readers, because every container consumes them.
func kubeFiles(files map[string]string, names ...string) testcontainers.CustomizeRequestOption {
	result := make([]testcontainers.ContainerFile, 0, len(names))
	for _, name := range names {
		result = append(result, file("/kube/"+name, files[name]))
	}

	return testcontainers.WithFiles(result...)
}

// pod is what a pod with the sidecar and Grafana would be. A container that
// does nothing owns the network, so that the others can be restarted.
type pod struct {
	client  kubernetes.Interface
	sidecar testcontainers.Container
	// sidecarURL and grafanaURL are reachable from the test.
	sidecarURL, grafanaURL string
}

func image() string {
	return cmp.Or(os.Getenv("IMAGE"), "ghcr.io/grafana-community/grafana-sidecar:dev-"+runtime.GOARCH)
}

func run(t *testing.T, image string, opts ...testcontainers.ContainerCustomizer) testcontainers.Container {
	t.Helper()

	ctr, err := testcontainers.Run(t.Context(), image, opts...)
	testcontainers.CleanupContainer(t, ctr)
	require.NoError(t, err)

	return ctr
}

func logOnFailure(t *testing.T, name string, ctr testcontainers.Container) {
	t.Helper()
	t.Cleanup(func() {
		if !t.Failed() {
			return
		}

		// The context of the test is done already.
		logs, err := ctr.Logs(context.Background())
		if err != nil {
			t.Logf("no logs of %s: %v", name, err)
			return
		}

		raw, _ := io.ReadAll(logs)
		lines := bytes.Split(raw, []byte("\n"))
		t.Logf("logs of %s:\n%s", name, bytes.Join(lines[max(0, len(lines)-60):], []byte("\n")))
	})
}

// startCluster runs only the control plane of Kubernetes. No pods are needed. It
// returns the files that containers need to use it.
func startCluster(t *testing.T, nw *testcontainers.DockerNetwork) (kubernetes.Interface, map[string]string) {
	t.Helper()

	cluster, err := k3s.Run(t.Context(), cmp.Or(os.Getenv("K3S_IMAGE"), "rancher/k3s:v1.36.2-k3s1"),
		network.WithNetwork([]string{"k3s"}, nw),
		testcontainers.WithCmdArgs("--disable-agent", "--disable=coredns,local-storage,metrics-server,servicelb",
			"--tls-san=k3s"),
		// k3s serves this folder to everybody.
		testcontainers.WithFiles(file("/var/lib/rancher/k3s/server/static/e2e/download.json", readFile(t, "download.json"))),
		testcontainers.WithWaitStrategy(
			wait.ForExec([]string{"kubectl", "get", "serviceaccount", "default"}).WithStartupTimeout(2*time.Minute)),
	)
	testcontainers.CleanupContainer(t, cluster)
	require.NoError(t, err)

	raw, err := cluster.GetKubeConfig(t.Context())
	require.NoError(t, err)

	kubeconfig, err := clientcmd.Load(raw)
	require.NoError(t, err)

	restConfig, err := clientcmd.NewDefaultClientConfig(*kubeconfig, nil).ClientConfig()
	require.NoError(t, err)

	client, err := kubernetes.NewForConfig(restConfig)
	require.NoError(t, err)

	for _, c := range kubeconfig.Clusters {
		c.Server = "https://k3s:6443"
	}

	raw, err = clientcmd.Write(*kubeconfig)
	require.NoError(t, err)

	accounts := client.CoreV1().ServiceAccounts(namespace)

	_, err = accounts.Create(t.Context(),
		&corev1.ServiceAccount{Name: "grafana"}, metav1.CreateOptions{})
	require.NoError(t, err)

	token := func(audiences ...string) string {
		request := &authenticationv1.TokenRequest{Spec: authenticationv1.TokenRequestSpec{Audiences: audiences}}
		response, err := accounts.CreateToken(t.Context(), "grafana", request, metav1.CreateOptions{})
		require.NoError(t, err)

		return response.Status.Token
	}

	return client, map[string]string{
		"kubeconfig": string(raw),
		// What the projected volumes of a pod would contain.
		"token":     token("grafana"),
		"api-token": token(),
		"ca.crt":    string(restConfig.CAData),
	}
}

func startPod(t *testing.T) *pod {
	t.Helper()

	nw, err := network.New(t.Context())
	testcontainers.CleanupNetwork(t, nw)
	require.NoError(t, err)

	client, files := startCluster(t, nw)
	p := &pod{client: client}

	createObjects(t, client)

	suffix := strings.ToLower(nw.Name)
	volumes := testcontainers.WithMounts(
		testcontainers.VolumeMount("provisioning-"+suffix, provisioningPath),
		testcontainers.VolumeMount("dashboards-"+suffix, dashboardsPath),
	)

	grafanaImage := cmp.Or(os.Getenv("GRAFANA_IMAGE"), "grafana/grafana:13.4.1")

	// The image of the sidecar has no shell.
	sandbox := run(t, grafanaImage, volumes, network.WithNetwork([]string{"pod"}, nw),
		testcontainers.WithExposedPorts(sidecarPort, grafanaPort),
		testcontainers.WithConfigModifier(func(c *container.Config) { c.User = "0" }),
		testcontainers.WithEntrypoint("sh", "-c"),
		testcontainers.WithFiles(file("/provider.yaml", readFile(t, "provider.yaml"))),
		testcontainers.WithCmd("cd "+provisioningPath+" && mkdir -p dashboards datasources alerting && "+
			"cp /provider.yaml dashboards/ && chown -R 65532:65532 . "+dashboardsPath+" && echo prepared && exec sleep 3600"),
		testcontainers.WithWaitStrategy(wait.ForLog("prepared")),
	)

	inPod := func(readOnly bool) testcontainers.CustomizeRequestOption {
		return testcontainers.WithHostConfigModifier(func(c *container.HostConfig) {
			c.NetworkMode = container.NetworkMode("container:" + sandbox.GetContainerID())
			c.CapDrop = []string{"ALL"}
			c.ReadonlyRootfs = readOnly
		})
	}

	p.sidecarURL, err = sandbox.PortEndpoint(t.Context(), sidecarPort, "http")
	require.NoError(t, err)
	p.grafanaURL, err = sandbox.PortEndpoint(t.Context(), grafanaPort, "http")
	require.NoError(t, err)

	sidecar := func(opts ...testcontainers.ContainerCustomizer) testcontainers.Container {
		return run(t, image(), append([]testcontainers.ContainerCustomizer{
			volumes, inPod(false),
			testcontainers.WithEnv(map[string]string{"KUBECONFIG": "/kube/kubeconfig", "POD_NAMESPACE": namespace, "GF_SECURITY_ADMIN_PASSWORD": adminPassword}),
			kubeFiles(files, "kubeconfig", "token"),
			testcontainers.WithFiles(file("/config.yaml", readFile(t, "config.yaml")), file(adminPasswordPath, "secret\n")),
			testcontainers.WithCmd("--config.file=/config.yaml", "--log.format=logfmt"),
		}, opts...)...)
	}

	// Without native sidecars, an init container has to write the files. It
	// can't wait for Grafana, although the configuration also needs its API.
	once := sidecar(testcontainers.WithCmdArgs("--once"), testcontainers.WithWaitStrategy(wait.ForExit()))
	logOnFailure(t, "init container", once)

	state, err := once.State(t.Context())
	require.NoError(t, err)
	require.Zero(t, state.ExitCode, "the init container failed")

	// Only this has to be reloaded later.
	createConfigMap(t, client, configMap("between", "grafana_dashboard_file", "between.json", dashboard("between")))

	p.sidecar = sidecar()
	logOnFailure(t, "sidecar", p.sidecar)

	// Grafana may only start when all files are in place.
	p.waitReady(t)

	grafana := run(t, grafanaImage, volumes, inPod(false),
		kubeFiles(files, "api-token", "ca.crt"),
		testcontainers.WithFiles(file(adminPasswordPath, "secret\n")),
		testcontainers.WithEnv(map[string]string{
			"GF_SECURITY_ADMIN_PASSWORD":             adminPassword,
			"GF_AUTH_JWT_ENABLED":                    "true",
			"GF_AUTH_JWT_HEADER_NAME":                "X-JWT-Assertion",
			"GF_AUTH_JWT_USERNAME_CLAIM":             "sub",
			"GF_AUTH_JWT_AUTO_SIGN_UP":               "true",
			"GF_AUTH_JWT_JWK_SET_URL":                "https://k3s:6443/openid/v1/jwks",
			"GF_AUTH_JWT_JWK_SET_BEARER_TOKEN_FILE":  "/kube/api-token",
			"GF_AUTH_JWT_TLS_CLIENT_CA":              "/kube/ca.crt",
			"GF_AUTH_JWT_EXPECT_CLAIMS":              `{"aud": ["grafana"]}`,
			"GF_AUTH_JWT_ROLE_ATTRIBUTE_PATH":        "sub == 'system:serviceaccount:default:grafana' && 'GrafanaAdmin'",
			"GF_AUTH_JWT_ROLE_ATTRIBUTE_STRICT":      "true",
			"GF_AUTH_JWT_ALLOW_ASSIGN_GRAFANA_ADMIN": "true",
			// Gives the sidecar access to all organizations.
			"GF_AUTH_JWT_ORG_ATTRIBUTE_PATH":        "aud",
			"GF_AUTH_JWT_ORG_MAPPING":               "grafana:*:Admin",
			"GF_ANALYTICS_REPORTING_ENABLED":        "false",
			"GF_ANALYTICS_CHECK_FOR_UPDATES":        "false",
			"GF_ANALYTICS_CHECK_FOR_PLUGIN_UPDATES": "false",
			"GF_PLUGINS_PREINSTALL_DISABLED":        "true",
		}),
	)
	logOnFailure(t, "grafana", grafana)

	return p
}

func (p *pod) waitReady(t *testing.T) {
	t.Helper()
	require.Eventually(t, func() bool {
		status, _ := request(t, http.MethodGet, p.sidecarURL+"/readyz", "")
		return status == http.StatusOK
	}, time.Minute, 200*time.Millisecond, "the sidecar is not ready")
}

// request returns the status 0 if there is no response.
func request(t *testing.T, method, address, body string) (int, string) {
	t.Helper()

	req, err := http.NewRequestWithContext(t.Context(), method, address, strings.NewReader(body))
	require.NoError(t, err)

	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}

	req.URL.User = nil
	req.SetBasicAuth("admin", "secret")

	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, err.Error()
	}

	defer func() { _ = res.Body.Close() }()

	raw, err := io.ReadAll(res.Body)
	if err != nil {
		return 0, err.Error()
	}

	return res.StatusCode, string(raw)
}

// grafana requests a path of the Grafana API.
func (p *pod) grafana(t *testing.T, path string) (int, string) {
	t.Helper()

	address, err := url.JoinPath(p.grafanaURL, path)
	require.NoError(t, err)

	return request(t, http.MethodGet, address, "")
}
