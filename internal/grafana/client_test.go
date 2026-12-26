package grafana

import (
	"crypto/x509"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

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

	require.ErrorAs(t, newClient(t, server.URL, nil).Reload(t.Context(), "/"), &unknown)
	require.NoError(t, newClient(t, server.URL, func(c *config.Grafana) { c.CAFile = secret(t, ca) }).Reload(t.Context(), "/"))
	require.NoError(t, newClient(t, server.URL, func(c *config.Grafana) { c.InsecureSkipVerify = true }).Reload(t.Context(), "/"))

	_, err := NewClient(&config.Grafana{URL: server.URL, CAFile: "/does/not/exist"})
	require.ErrorIs(t, err, os.ErrNotExist)

	_, err = NewClient(&config.Grafana{URL: server.URL, CAFile: secret(t, "x")})
	require.ErrorContains(t, err, "no certificate found")
}
