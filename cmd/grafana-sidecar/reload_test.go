package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// configMount is a folder that is updated like a mounted ConfigMap.
type configMount struct {
	dir     string
	version string
}

func newConfigMount(t *testing.T, content string) *configMount {
	t.Helper()

	m := &configMount{dir: t.TempDir()}
	m.update(t, content)
	require.NoError(t, os.Symlink(filepath.Join("..data", "config.yaml"), m.file()))

	return m
}

func (m *configMount) file() string { return filepath.Join(m.dir, "config.yaml") }

func (m *configMount) update(t *testing.T, content string) {
	t.Helper()

	next, err := os.MkdirTemp(m.dir, "..version")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(next, "config.yaml"), []byte(content), 0o600))

	tmp := filepath.Join(m.dir, "..data_tmp")
	require.NoError(t, os.Symlink(filepath.Base(next), tmp))
	require.NoError(t, os.Rename(tmp, filepath.Join(m.dir, "..data")))

	if m.version != "" {
		require.NoError(t, os.RemoveAll(m.version))
	}

	m.version = next
}

func TestReloadConfiguration(t *testing.T) {
	var (
		mu      sync.Mutex
		reloads int
	)

	grafana := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()

		if strings.HasSuffix(r.URL.Path, "/reload") {
			reloads++
		}
	}))
	t.Cleanup(grafana.Close)

	reloaded := func() int {
		mu.Lock()
		defer mu.Unlock()

		return reloads
	}

	c, _, _ := setup(t, grafana.URL)
	c.set("one", "1")
	c.set("two", "2")

	root := t.TempDir()
	content := func(name, folder, label string) string {
		return `{grafana: {url: "` + grafana.URL + `"}, sync: {debounce: 10ms}, provisioners: [{type: dashboards, target: files,
			resource: configmap, reload: {initial: false}, name: ` + name + `, folder: ` + filepath.Join(root, folder) +
			`, labelSelector: ` + label + `}]}`
	}

	mount := newConfigMount(t, content("a", "a", "one"))
	address, stop := startAt(t, mount.file(), "--config.reload-interval=20ms")

	get := func(path string) (int, string) {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+address+path, http.NoBody)
		require.NoError(t, err)

		res, err := http.DefaultClient.Do(req)
		require.NoError(t, err)

		defer func() { _ = res.Body.Close() }()

		body, err := io.ReadAll(res.Body)
		require.NoError(t, err)

		return res.StatusCode, string(body)
	}
	metric := func(line string) func() bool {
		return func() bool {
			_, body := get("/metrics")

			return strings.Contains(body, "\n"+line+"\n")
		}
	}
	hasFile := func(want string, path ...string) func() bool {
		return func() bool {
			raw, err := os.ReadFile(filepath.Join(append([]string{root}, path...)...))

			return err == nil && string(raw) == want
		}
	}
	eventually := func(condition func() bool, msg string) {
		t.Helper()
		require.Eventually(t, condition, 10*time.Second, 10*time.Millisecond, msg)
	}

	const successful = "grafana_sidecar_config_last_reload_successful "

	assertFile(t, "1", root, "a", "x.json")
	assert.Zero(t, reloaded(), "reload.initial is false")
	assert.True(t, metric(successful+"1")())

	// Neither a syntax error nor a value that is only checked later stops the sidecar.
	for _, broken := range []string{
		"provisioners: [", strings.Replace(content("a", "a", "two"), "{url:", "{caFile: /does/not/exist, url:", 1),
	} {
		mount.update(t, broken)
		eventually(metric(successful+"0"), "the failure is visible")
		assertFile(t, "1", root, "a", "x.json")
		mount.update(t, content("a", "a", "one"))
		eventually(metric(successful+"1"), "the last configuration is valid again")
	}

	assert.Zero(t, reloaded(), "the configuration has not changed")

	mount.update(t, content("a", "a", "two"))
	eventually(hasFile("2", "a", "x.json"), "the new label selector is used")
	eventually(func() bool { return reloaded() == 1 }, "Grafana reads the new file")

	// The new provisioner takes over the files, which are the same.
	mount.update(t, content("b", "a", "two"))
	eventually(metric(`grafana_sidecar_resources{provisioner="b"} 1`), "the new name is used")
	assert.False(t, metric(`grafana_sidecar_resources{provisioner="a"} 1`)())
	assert.NoFileExists(t, filepath.Join(root, "a", ".grafana-sidecar-a"))
	assertFile(t, "2", root, "a", "x.json")
	assert.Equal(t, 1, reloaded())

	// Grafana has to forget the old folder and to read the new one.
	mount.update(t, content("b", "b", "two"))
	eventually(hasFile("2", "b", "x.json"), "the new folder is used")
	eventually(func() bool { return reloaded() == 3 }, "both folders are reloaded")
	assert.NoFileExists(t, filepath.Join(root, "a", "x.json"))
	eventually(func() bool {
		_, err := os.Stat(filepath.Join(root, "a", ".grafana-sidecar-b"))
		return os.IsNotExist(err)
	}, "the old folder is forgotten")

	// The sidecar stays ready, even if the first sync can't end.
	mount.update(t, strings.Replace(content("c", "c", "one"), "name:", "namespaces: [forbidden], name:", 1))
	eventually(metric(`grafana_sidecar_syncs_total{provisioner="c",result="success"} 0`), "the new configuration is used")

	status, _ := get("/readyz")
	assert.Equal(t, http.StatusOK, status)

	require.NoError(t, stop())
}

func TestReloadCanBeDisabled(t *testing.T) {
	c, folder, configFile := setup(t, "http://localhost:1")
	c.set("files", "1")

	_, stop := startAt(t, configFile, "--config.reload-interval=0")

	require.NoError(t, os.WriteFile(configFile, nil, 0o600))
	c.set("files", "2")
	require.Eventually(t, func() bool {
		raw, err := os.ReadFile(filepath.Join(folder, "x.json"))
		return err == nil && string(raw) == "2"
	}, 10*time.Second, 10*time.Millisecond, "the sidecar still works")
	require.NoError(t, stop())
}
