package grafana

import (
	"crypto/x509"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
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

func TestReloadTimeout(t *testing.T) {
	t.Parallel()

	for _, healthy := range []bool{true, false} {
		server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			if healthy && r.URL.Path == "/api/health" {
				return
			}

			select {
			case <-r.Context().Done():
			case <-time.After(10 * time.Second):
			}
		}))
		t.Cleanup(server.Close)

		client := newClient(t, server.URL, func(c *config.Grafana) { c.Timeout.Duration = 100 * time.Millisecond })
		err := client.Reload(t.Context(), "/")
		require.Error(t, err)
		assert.True(t, IsTimeout(err))
		assert.Equal(t, !healthy, errors.Is(err, ErrUnavailable), "a slow reload must not stop everything else")
	}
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

func TestHealthNeedsNoCredentials(t *testing.T) {
	t.Parallel()

	var got *http.Request

	status := http.StatusOK
	client := newClient(t, serve(t, func(w http.ResponseWriter, r *http.Request) {
		got = r

		w.WriteHeader(status)
	}), func(c *config.Grafana) { c.TokenFile = "/does/not/exist" })

	require.NoError(t, client.Health(t.Context()))
	assert.Equal(t, "/api/health", got.URL.Path)
	assert.Empty(t, got.Header.Get("Authorization"))

	// The database is down.
	status = http.StatusServiceUnavailable
	require.Error(t, client.Health(t.Context()))
}

func TestMissingCredentials(t *testing.T) {
	t.Parallel()

	requests := 0
	url := serve(t, func(http.ResponseWriter, *http.Request) { requests++ })

	for name, change := range map[string]func(*config.Grafana){
		"token":    func(c *config.Grafana) { c.TokenFile = "/does/not/exist" },
		"username": func(c *config.Grafana) { c.UsernameFile = "/does/not/exist" },
		"password": func(c *config.Grafana) { c.PasswordFile = "/does/not/exist" },
	} {
		require.ErrorIs(t, newClient(t, url, change).Reload(t.Context(), "/"), os.ErrNotExist, name)
	}

	assert.Zero(t, requests)
}

func TestCertificates(t *testing.T) {
	t.Parallel()

	server := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(server.Close)

	ca := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}))

	var unknown x509.UnknownAuthorityError

	require.ErrorAs(t, newClient(t, server.URL, nil).Health(t.Context()), &unknown)
	require.NoError(t, newClient(t, server.URL, func(c *config.Grafana) { c.CAFile = secret(t, ca) }).Health(t.Context()))
	require.NoError(t, newClient(t, server.URL, func(c *config.Grafana) { c.InsecureSkipVerify = true }).Health(t.Context()))

	_, err := NewClient(&config.Grafana{URL: server.URL, CAFile: "/does/not/exist"})
	require.ErrorIs(t, err, os.ErrNotExist)

	_, err = NewClient(&config.Grafana{URL: server.URL, CAFile: secret(t, "x")})
	require.ErrorContains(t, err, "no certificate found")

	_, err = NewClient(&config.Grafana{URL: "http://a b"})
	require.Error(t, err)
}

func TestMetadata(t *testing.T) {
	t.Parallel()

	client := newClient(t, serve(t, func(w http.ResponseWriter, r *http.Request) {
		// Grafana leaves out the content only if it is asked to.
		if !strings.Contains(r.Header.Get("Accept"), "as=PartialObjectMetadataList") {
			w.WriteHeader(http.StatusNotAcceptable)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"kind": "PartialObjectMetadataList", "apiVersion": "meta.k8s.io/v1",
			"items": [{"metadata": {"name": "a"}}]}`))
	}), nil)

	list, err := client.Metadata().Resource(schema.GroupVersionResource{Group: "g", Version: "v", Resource: "r"}).
		Namespace("default").List(t.Context(), metav1.ListOptions{})
	require.NoError(t, err)
	require.Len(t, list.Items, 1)
	assert.Equal(t, "a", list.Items[0].Name)
}

func TestDiscoveryErrors(t *testing.T) {
	t.Parallel()

	status, body := http.StatusOK, "<html>"
	client := newClient(t, serve(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}), nil)

	_, err := client.PreferredVersion(t.Context(), "g")
	require.ErrorContains(t, err, "decode response")

	_, err = client.ResourceName(t.Context(), "g", "v1", "Folder")
	require.ErrorContains(t, err, "decode response")

	// Only 404 means that Grafana doesn't have it.
	status = http.StatusInternalServerError
	_, err = client.ResourceName(t.Context(), "g", "v1", "Folder")
	require.ErrorContains(t, err, "500")

	status, body = http.StatusOK, `{"resources":[{"name":"dashboards","kind":"Dashboard"}]}`
	name, err := client.ResourceName(t.Context(), "g", "v1", "Folder")
	require.NoError(t, err)
	assert.Empty(t, name)
}

func TestMinRefreshInterval(t *testing.T) {
	t.Parallel()

	client := newClient(t, serve(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/frontend/settings", r.URL.Path)

		_, _ = w.Write([]byte(`{"minRefreshInterval": "10s", "other": 1}`))
	}), nil)

	interval, err := client.MinRefreshInterval(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "10s", interval)
}
