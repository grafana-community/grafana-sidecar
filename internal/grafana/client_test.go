package grafana

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/grafana-community/grafana-sidecar/internal/config"
)

func newClient(t *testing.T, url string, change func(*config.Grafana)) *Client {
	t.Helper()

	cfg := &config.Grafana{URL: url, TokenHeader: "Authorization", Timeout: metav1.Duration{Duration: 5 * time.Second}}
	if change != nil {
		change(cfg)
	}

	client, err := NewClient(cfg)
	require.NoError(t, err)

	return client
}

func serve(t *testing.T, handler http.HandlerFunc) string {
	t.Helper()

	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)

	return server.URL
}

func secret(t *testing.T, content string) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "secret")
	require.NoError(t, os.WriteFile(path, []byte(content+"\n"), 0o600))

	return path
}

func TestReload(t *testing.T) {
	t.Parallel()

	var got *http.Request

	url := serve(t, func(_ http.ResponseWriter, r *http.Request) { got = r })

	client := newClient(t, url+"/grafana/", func(c *config.Grafana) {
		c.UsernameFile, c.PasswordFile = secret(t, "admin"), secret(t, "pass")
	})
	require.NoError(t, client.Reload(t.Context(), "/reload"))

	user, password, _ := got.BasicAuth()
	assert.Equal(t, "POST /grafana/reload admin pass", got.Method+" "+got.URL.Path+" "+user+" "+password)

	client = newClient(t, url, func(c *config.Grafana) { c.TokenFile = secret(t, "jwt") })
	require.NoError(t, client.Reload(t.Context(), "/reload"))
	assert.Equal(t, "Bearer jwt", got.Header.Get("Authorization"))

	tokenFile := secret(t, "jwt")
	client = newClient(t, url, func(c *config.Grafana) {
		c.TokenFile, c.TokenHeader = tokenFile, "X-JWT-Assertion"
	})
	require.NoError(t, client.Reload(t.Context(), "/reload"))
	assert.Equal(t, "jwt", got.Header.Get("X-JWT-Assertion"))
	require.NoError(t, os.WriteFile(tokenFile, []byte("rotated"), 0o600))
	require.NoError(t, client.Reload(t.Context(), "/reload"))
	assert.Equal(t, "rotated", got.Header.Get("X-JWT-Assertion"))
	assert.Empty(t, got.Header.Get("Authorization"))
}

func TestReloadErrors(t *testing.T) {
	t.Parallel()

	status := http.StatusInternalServerError
	url := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", "http://example.invalid")
		w.WriteHeader(status)
		_, _ = w.Write([]byte("bad\n config"))
	})
	client := newClient(t, url, nil)

	err := client.Reload(t.Context(), "/")
	require.ErrorContains(t, err, "bad config")
	require.NotErrorIs(t, err, ErrUnavailable)

	status = http.StatusFound
	require.ErrorContains(t, client.Reload(t.Context(), "/"), "302", "redirects are not followed")

	status = http.StatusUnauthorized
	require.ErrorIs(t, client.Reload(t.Context(), "/"), ErrUnauthorized)

	_, err = client.Dynamic().Resource(schema.GroupVersionResource{Group: "g", Version: "v", Resource: "r"}).
		Namespace("default").Get(t.Context(), "x", metav1.GetOptions{})
	require.ErrorIs(t, err, ErrUnauthorized)

	withToken := newClient(t, url, func(c *config.Grafana) { c.TokenFile = secret(t, "jwt") })
	err = withToken.Reload(t.Context(), "/")
	require.ErrorIs(t, err, ErrTokenRejected)
	require.NotErrorIs(t, err, ErrUnauthorized)

	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	require.ErrorIs(t, newClient(t, closed.URL, nil).Reload(t.Context(), "/"), ErrUnavailable)
}

func TestReloadTimeoutIsNotUnavailable(t *testing.T) {
	t.Parallel()

	done := make(chan struct{})
	url := serve(t, func(http.ResponseWriter, *http.Request) { <-done })

	t.Cleanup(func() { close(done) })

	client := newClient(t, url, func(c *config.Grafana) { c.Timeout.Duration = 50 * time.Millisecond })

	err := client.Reload(t.Context(), "/")
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrUnavailable)
}

func TestDiscovery(t *testing.T) {
	t.Parallel()

	client := newClient(t, serve(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/apis/folder.grafana.app":
			_, _ = w.Write([]byte(`{"preferredVersion":{"version":"v1"}}`))
		case "/apis/folder.grafana.app/v1":
			_, _ = w.Write([]byte(`{"resources":[{"name":"folders/status","kind":"Folder"},{"name":"folders","kind":"Folder"}]}`))
		default:
			http.NotFound(w, r)
		}
	}), nil)

	version, err := client.PreferredVersion(t.Context(), "folder.grafana.app")
	require.NoError(t, err)
	assert.Equal(t, "v1", version)

	name, err := client.ResourceName(t.Context(), "folder.grafana.app", "v1", "Folder")
	require.NoError(t, err)
	assert.Equal(t, "folders", name)

	version, err = client.PreferredVersion(t.Context(), "other")
	require.NoError(t, err)
	assert.Empty(t, version)

	name, err = client.ResourceName(t.Context(), "folder.grafana.app", "v2", "Folder")
	require.NoError(t, err)
	assert.Empty(t, name)
}
