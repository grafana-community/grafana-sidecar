package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// cluster is a Kubernetes API server with ConfigMaps in the namespace default.
type cluster struct {
	mu      sync.Mutex
	version int
	// data has the content of a single key by the name of the ConfigMap, which
	// is also its label.
	data map[string]string
	// events has the names of the ConfigMaps with an event.
	events []string
}

func (c *cluster) set(name, content string) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.version++
	c.data[name] = content
}

func (c *cluster) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	defer c.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")

	path, isConfigMap := strings.CutPrefix(r.URL.Path, "/api/v1/namespaces/default/configmaps")
	name := strings.TrimPrefix(path, "/")

	var response any

	switch content, ok := c.data[name]; {
	case r.Method == http.MethodPost && r.URL.Path == "/api/v1/namespaces/default/events":
		var event struct{ InvolvedObject struct{ Name string } }

		_ = json.NewDecoder(r.Body).Decode(&event)
		c.events = append(c.events, event.InvolvedObject.Name)
		response = map[string]any{"kind": "Event", "apiVersion": "v1"}
	case isConfigMap && name == "":
		items := []any{}

		for name := range c.data {
			if r.URL.Query().Get("labelSelector") == name {
				items = append(items, map[string]any{"metadata": map[string]string{
					"name": name, "namespace": "default", "resourceVersion": strconv.Itoa(c.version),
				}})
			}
		}

		response = map[string]any{"kind": "PartialObjectMetadataList", "apiVersion": "meta.k8s.io/v1", "items": items}
	case isConfigMap && ok:
		response = map[string]any{"kind": "ConfigMap", "apiVersion": "v1", "data": map[string]string{"x.json": content}}
	case strings.HasSuffix(r.URL.Path, "/secrets"):
		response = map[string]any{"kind": "PartialObjectMetadataList", "apiVersion": "meta.k8s.io/v1", "items": []any{}}
	default:
		w.WriteHeader(http.StatusNotFound)

		response = map[string]any{"kind": "Status", "apiVersion": "v1", "status": "Failure", "code": http.StatusNotFound}
	}

	_ = json.NewEncoder(w).Encode(response)
}

// setup returns the cluster, the folder for dashboards and the path of a
// configuration with a provisioner for files and one for the API.
func setup(t *testing.T, grafanaURL string) (c *cluster, folder, configFile string) {
	t.Helper()

	c = &cluster{data: map[string]string{}}

	server := httptest.NewServer(c)
	t.Cleanup(server.Close)

	folder = t.TempDir()
	configFile = filepath.Join(t.TempDir(), "config.yaml")
	kubeconfig := filepath.Join(t.TempDir(), "kubeconfig")

	require.NoError(t, os.WriteFile(kubeconfig, fmt.Appendf(nil, `{apiVersion: v1, kind: Config, current-context: x,
		contexts: [{name: x, context: {cluster: x}}], clusters: [{name: x, cluster: {server: %q}}]}`, server.URL), 0o600))
	require.NoError(t, os.WriteFile(configFile, fmt.Appendf(nil, `
grafana: {url: %q}
sync: {debounce: 10ms}
provisioners:
  - {type: dashboards, target: files, folder: %q, labelSelector: files, resource: configmap, method: poll, pollInterval: 1s}
  - {type: dashboards, name: api, labelSelector: api, resource: configmap, method: poll, pollInterval: 1s}
  - {type: repositories, method: poll, pollInterval: 1s}
`, grafanaURL, folder), 0o600))

	t.Setenv("KUBECONFIG", kubeconfig)
	t.Setenv("POD_NAMESPACE", "default")

	return c, folder, configFile
}

func assertFile(t *testing.T, want string, path ...string) {
	t.Helper()

	raw, err := os.ReadFile(filepath.Join(path...))
	require.NoError(t, err)
	assert.Equal(t, want, string(raw))
}

func TestFlags(t *testing.T) {
	_, _, configFile := setup(t, "http://localhost:3000")
	file := "--config.file=" + configFile

	var out bytes.Buffer

	require.NoError(t, run(t.Context(), []string{"--version"}, &out))
	assert.Contains(t, out.String(), "dev")

	for _, format := range []string{"json", "logfmt"} {
		out.Reset()
		require.NoError(t, run(t.Context(), []string{file, "--config.check", "--log.format=" + format}, &out))
		assert.Contains(t, out.String(), "Configuration is valid")
	}

	require.ErrorIs(t, run(t.Context(), []string{"-h"}, io.Discard), flag.ErrHelp)

	for want, args := range map[string][]string{
		"flag provided but not defined": {"--unknown"},
		`unexpected argument "once"`:    {"once"},
		`unknown log level "loud"`:      {"--log.level=loud"},
		`unknown log format "xml"`:      {"--log.format=xml"},
		"no such file or directory":     {"--config.check", "--config.file=/does/not/exist"},
	} {
		require.ErrorContains(t, run(t.Context(), args, io.Discard), want)
	}

	t.Setenv("KUBECONFIG", "/does/not/exist")
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	require.ErrorContains(t, run(t.Context(), []string{file, "--once"}, io.Discard), "Kubernetes client configuration")
}

// TestHandover runs the init container and then the normal one, like on
// clusters without native sidecars.
func TestHandover(t *testing.T) {
	var (
		mu       sync.Mutex
		requests = map[string]int{}
	)

	// This Grafana serves none of the kinds.
	grafana := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()

		requests[r.URL.Path]++

		if strings.HasPrefix(r.URL.Path, "/apis/") {
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(grafana.Close)

	count := func(path string) int {
		mu.Lock()
		defer mu.Unlock()

		return requests[path]
	}

	const reload = "/api/admin/provisioning/dashboards/reload"

	c, folder, configFile := setup(t, grafana.URL)
	c.set("files", "1")
	c.set("api", `{"title": "API"}`)

	var out bytes.Buffer

	require.NoError(t, run(t.Context(), []string{"--config.file=" + configFile, "--once"}, &out))
	assertFile(t, "1", folder, "x.json")
	assert.Empty(t, requests, "the init container must not need Grafana")
	assert.Equal(t, 2, strings.Count(out.String(), "Skipping provisioner"))

	stop := start(t, configFile)

	require.Eventually(t, func() bool { return count("/apis/dashboard.grafana.app/v1") > 0 }, 10*time.Second, 10*time.Millisecond,
		"the normal container does what the init container skipped")
	assert.Zero(t, count(reload), "nothing has changed")

	c.set("files", "2")
	require.Eventually(t, func() bool { return count(reload) == 1 }, 10*time.Second, 10*time.Millisecond)
	assertFile(t, "2", folder, "x.json")

	require.NoError(t, stop())

	// What changes in between is reloaded.
	c.set("files", "3")

	stop = start(t, configFile)

	require.Eventually(t, func() bool { return count(reload) == 2 }, 10*time.Second, 10*time.Millisecond)
	require.NoError(t, stop())
}

func TestEvents(t *testing.T) {
	c, _, configFile := setup(t, "http://localhost:1")
	c.set("api", "{")

	events := func() []string {
		c.mu.Lock()
		defer c.mu.Unlock()

		return slices.Clone(c.events)
	}

	require.NoError(t, start(t, configFile)())
	assert.Empty(t, events(), "they are off by default")

	raw, err := os.ReadFile(configFile)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(configFile, append(raw, "kubernetes: {events: true}\n"...), 0o600))

	stop := start(t, configFile)

	require.Eventually(t, func() bool { return slices.Equal(events(), []string{"api"}) }, 10*time.Second, 10*time.Millisecond)
	require.NoError(t, stop())
}

func TestAddressInUse(t *testing.T) {
	_, _, configFile := setup(t, "http://localhost:3000")

	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)

	defer func() { _ = listener.Close() }()

	require.ErrorContains(t, run(t.Context(),
		[]string{"--config.file=" + configFile, "--web.listen-address=" + listener.Addr().String()}, io.Discard),
		"start health endpoint")
}

// start runs the sidecar until it is ready. The returned function stops it.
// Only one can run at a time, because client-go has a global logger.
func start(t *testing.T, configFile string) (stop func() error) {
	t.Helper()

	_, stop = startAt(t, configFile)

	return stop
}

// startAt is start with more flags. It also returns the address of the endpoints.
func startAt(t *testing.T, configFile string, args ...string) (address string, stop func() error) {
	t.Helper()

	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)

	address = listener.Addr().String()
	require.NoError(t, listener.Close())

	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)

	done := make(chan error, 1)

	go func() {
		done <- run(ctx, append(args, "--config.file="+configFile, "--web.listen-address="+address), io.Discard)
	}()

	require.Eventually(t, func() bool {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+address+"/readyz", http.NoBody)
		if err != nil {
			return false
		}

		res, err := http.DefaultClient.Do(req)
		if err != nil {
			return false
		}

		_ = res.Body.Close()

		return res.StatusCode == http.StatusOK
	}, 10*time.Second, 10*time.Millisecond, "not ready")

	return address, func() error {
		cancel()

		return <-done
	}
}
