package provision

import (
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/grafana-community/grafana-sidecar/internal/config"
	"github.com/grafana-community/grafana-sidecar/internal/kube"
)

func TestConvertDashboard(t *testing.T) {
	t.Parallel()

	const raw = `{"title":"Old","id":12345678901234567890,"panels":[
		{"title":"Old","datasource":"Prom"},
		{"datasource":null,"expr":"a<b $ns $nsx ${ns} ${ns:raw}"},
		{"datasource":"-- Mixed --"},
		{"datasource":{"type":"prometheus","uid":"${DS_PROMETHEUS}"}}]}`

	for name, tt := range map[string]struct {
		dashboard config.Dashboard
		in, want  string
	}{
		"unchanged": {in: raw, want: raw},
		"trailing text": {
			config.Dashboard{Title: "New"}, `{"title":"Old"}` + "\n}\n", `{"title":"New"}`,
		},
		"base64": {config.Dashboard{Base64: true}, base64.StdEncoding.EncodeToString([]byte(raw)) + "\n", raw},
		"title": {
			config.Dashboard{Title: `A "new" & <title>`},
			`{"title":"Old","panels":[{"title":"Old"}]}`,
			`{"title":"A \"new\" & <title>","panels":[{"title":"Old"}]}`,
		},
		"data source and inputs": {
			config.Dashboard{Datasource: "Mimir", Inputs: map[string]string{"DS_PROMETHEUS": "mimir-uid", "ns": "x"}},
			raw,
			`{"title":"Old","id":12345678901234567890,"panels":[
				{"title":"Old","datasource":"Mimir"},
				{"datasource":"Mimir","expr":"a<b x $nsx x ${ns:raw}"},
				{"datasource":"-- Mixed --"},
				{"datasource":{"type":"prometheus","uid":"mimir-uid"}}]}`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			got, err := convertDashboard(&tt.dashboard, []byte(tt.in))
			require.NoError(t, err)
			assert.JSONEq(t, tt.want, string(got))

			if name == "data source and inputs" {
				assert.Contains(t, string(got), "12345678901234567890")
				assert.Contains(t, string(got), "a<b")
			}
		})
	}

	for _, in := range []string{"", "null", "[]", "<html>", "{"} {
		_, err := convertDashboard(&config.Dashboard{}, []byte(in))
		require.Error(t, err, in)
	}
}

func TestDashboardRequestGrafanaCom(t *testing.T) {
	t.Parallel()

	req := dashboardRequest(&config.Dashboard{GrafanaCom: &config.GrafanaCom{ID: 1860, Revision: 37}})
	assert.Equal(t, "https://grafana.com/api/dashboards/1860/revisions/37/download", req.URL)
	assert.True(t, req.Immutable)
}

func TestFilesDashboards(t *testing.T) {
	t.Parallel()

	var (
		body  atomic.Value
		token = filepath.Join(t.TempDir(), "token")
		other = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Empty(t, r.Header.Get("Private-Token"))
			assert.Equal(t, "application/json", r.Header.Get("Accept"))
			_, _ = w.Write([]byte(`{"title":"redirected"}`))
		}))
		server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Private-Token") != "secret" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}

			if r.URL.Path == "/redirect" {
				http.Redirect(w, r, other.URL, http.StatusFound)
				return
			}

			_, _ = w.Write([]byte(body.Load().(string))) //nolint:forcetypeassert // Always a string.
		}))
	)

	t.Cleanup(server.Close)
	t.Cleanup(other.Close)
	require.NoError(t, os.WriteFile(token, []byte("secret\n"), 0o600))
	body.Store(`{"title":"a"}`)

	dir := t.TempDir()
	headers := []config.Header{{Name: "PRIVATE-TOKEN", Value: "$__file{" + token + "}"}}
	change := func(p *config.Provisioner) {
		p.Dashboards = []config.Dashboard{
			{Path: "default/a.json", URL: server.URL, Headers: headers},
			{Path: "b.json", URL: server.URL + "/redirect", Headers: headers},
		}
	}

	files := newFiles(t, dir, &fakeReloader{}, change)
	// The dashboards of the configuration win.
	objects := []kube.Object{object("a", map[string]string{"b.json": "ignored", "c.json": "c"})}
	require.NoError(t, files.Stage(t.Context(), objects))
	assertFile(t, `{"title":"a"}`, dir, "default", "a.json")
	assertFile(t, `{"title":"redirected"}`, dir, "b.json")
	assertFile(t, "c", dir, "c.json")
	assert.Positive(t, files.Resync())
	assert.True(t, publish(t, files))

	// A login page or an error must not replace a dashboard, not even after a restart.
	body.Store("<html>")

	files = newFiles(t, dir, &fakeReloader{}, change)
	require.ErrorContains(t, files.Stage(t.Context(), objects), "not a JSON object")
	assertFile(t, `{"title":"a"}`, dir, "default", "a.json")

	// Dashboards that are no longer configured are removed.
	files = newFiles(t, dir, &fakeReloader{}, nil)
	require.NoError(t, files.Stage(t.Context(), nil))
	assert.NoFileExists(t, filepath.Join(dir, "default", "a.json"))
}

func TestFilesURLKeysAreNotExpanded(t *testing.T) {
	t.Parallel()

	var query atomic.Value

	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		query.Store(r.URL.RawQuery)
	}))
	t.Cleanup(server.Close)

	// Whoever may create a ConfigMap must not be able to read files of the sidecar.
	files := newFiles(t, t.TempDir(), &fakeReloader{}, nil)
	url := server.URL + "/?$__file{/etc/passwd}$__env{PATH}"
	require.NoError(t, files.Stage(t.Context(), []kube.Object{object("a", map[string]string{"a.url": url})}))
	assert.Equal(t, "$__file{/etc/passwd}$__env{PATH}", query.Load())
}

func TestFilesDashboardOutsideOfFolders(t *testing.T) {
	t.Parallel()

	p := config.Provisioner{
		Name: "dashboards", Folder: t.TempDir(), FileMode: "0644",
		Dashboards: []config.Dashboard{{Path: "../a.json", URL: "http://x"}},
	}

	_, err := NewFiles(&p, config.Downloads{}, nil, nil, nil)
	require.ErrorContains(t, err, "outside")
}

func TestDashboardRequestHeaders(t *testing.T) {
	t.Parallel()

	req := dashboardRequest(&config.Dashboard{URL: "http://x", Headers: []config.Header{{Name: "accept", Value: "text/plain"}}})
	assert.Equal(t, map[string]string{"Accept": "text/plain"}, req.Headers)
}
