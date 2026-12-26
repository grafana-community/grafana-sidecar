package download

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/grafana-community/grafana-sidecar/internal/config"
)

func newClient(refresh time.Duration) *Client {
	return New(config.Downloads{
		Timeout: metav1.Duration{Duration: 5 * time.Second}, RefreshInterval: &metav1.Duration{Duration: refresh},
	})
}

func serve(t *testing.T, handler http.HandlerFunc) string {
	t.Helper()

	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)

	return server.URL
}

func fetch(t *testing.T, c *Client, r Request) Result {
	t.Helper()
	return c.FetchAll(t.Context(), map[string]Request{"a": r})["a"]
}

func TestCache(t *testing.T) {
	t.Parallel()

	var (
		requests atomic.Int32
		fail     atomic.Bool
	)

	url := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)

		if fail.Load() {
			w.WriteHeader(http.StatusBadGateway)
			return
		}

		_, _ = w.Write([]byte("x"))
	})

	for name, tt := range map[string]struct {
		refresh   time.Duration
		immutable bool
		want      int32
	}{
		"fresh":     {time.Hour, false, 1},
		"expired":   {time.Nanosecond, false, 2},
		"immutable": {time.Nanosecond, true, 1},
		"disabled":  {0, false, 1},
	} {
		requests.Store(0)

		c := newClient(tt.refresh)
		for range 2 {
			assert.Equal(t, Result{Data: []byte("x")}, fetch(t, c, Request{URL: url, Immutable: tt.immutable}), name)
		}

		assert.Equal(t, tt.want, requests.Load(), name)
	}

	// The last version is still returned after a failure, until nobody wants it.
	c := newClient(time.Nanosecond)
	fetch(t, c, Request{URL: url})
	fail.Store(true)

	for range 2 {
		result := fetch(t, c, Request{URL: url})
		require.ErrorContains(t, result.Err, "502")
		assert.Equal(t, "x", string(result.Data))
	}

	c.FetchAll(t.Context(), nil)
	assert.Nil(t, fetch(t, c, Request{URL: url}).Data)
}

func TestErrors(t *testing.T) {
	t.Parallel()

	url := serve(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/loop":
			http.Redirect(w, r, "/loop", http.StatusFound)
		case "/large":
			chunk := make([]byte, 1<<20)
			for range maxSize>>20 + 1 {
				_, _ = w.Write(chunk)
			}
		case "/short":
			w.Header().Set("Content-Length", "10")
			_, _ = w.Write([]byte("x"))
		}
	})

	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()

	expand := map[string]string{}

	for name, tt := range map[string]struct {
		request Request
		want    string
	}{
		"no URL":           {Request{URL: "secret"}, "not a valid http or https URL"},
		"scheme":           {Request{URL: "file:///etc/passwd"}, "not a valid http or https URL"},
		"redirects":        {Request{URL: url + "/loop?secret"}, "too many redirects"},
		"large":            {Request{URL: url + "/large"}, "larger than"},
		"cut off":          {Request{URL: url + "/short"}, "unexpected EOF"},
		"unavailable":      {Request{URL: closed.URL + "/secret"}, "download: "},
		"URL reference":    {Request{URL: "$__env{DOWNLOAD_MISSING}", Headers: expand}, "DOWNLOAD_MISSING is not set"},
		"header reference": {Request{URL: url, Headers: map[string]string{"a": "$__file{}"}}, "needs a path"},
		"convert": {Request{URL: url, Convert: func([]byte) ([]byte, error) {
			return nil, errors.New("not JSON")
		}}, "not JSON"},
	} {
		result := fetch(t, newClient(0), tt.request)
		require.ErrorContains(t, result.Err, tt.want, name)
		assert.NotContains(t, result.Err.Error(), "secret", "a URL can contain credentials")
		assert.Nil(t, result.Data, name)
	}
}

func TestCredentials(t *testing.T) {
	t.Parallel()

	var got http.Header

	url := serve(t, func(_ http.ResponseWriter, r *http.Request) { got = r.Header })

	dir := t.TempDir()
	c := newClient(0)
	c.cfg.UsernameFile, c.cfg.PasswordFile = filepath.Join(dir, "user"), filepath.Join(dir, "password")

	require.ErrorIs(t, fetch(t, c, Request{URL: url}).Err, os.ErrNotExist)
	require.NoError(t, os.WriteFile(c.cfg.UsernameFile, []byte("me"), 0o600))
	require.ErrorIs(t, fetch(t, c, Request{URL: url}).Err, os.ErrNotExist)
	assert.Nil(t, got, "nothing is requested without the configured credentials")
	require.NoError(t, os.WriteFile(c.cfg.PasswordFile, []byte("pw"), 0o600))

	require.NoError(t, fetch(t, c, Request{URL: url}).Err)
	assert.Equal(t, "Basic bWU6cHc=", got.Get("Authorization"))

	// A download with its own headers doesn't get the shared credentials.
	c.FetchAll(t.Context(), nil)
	require.NoError(t, fetch(t, c, Request{URL: url, Headers: map[string]string{"X-Token": "t"}}).Err)
	assert.Empty(t, got.Get("Authorization"))
	assert.Equal(t, "t", got.Get("X-Token"))
}
