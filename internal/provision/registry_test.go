package provision

import (
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic/fake"

	"github.com/grafana-community/grafana-sidecar/internal/config"
	"github.com/grafana-community/grafana-sidecar/internal/grafana"
	"github.com/grafana-community/grafana-sidecar/internal/kube"
)

func provisioners(t *testing.T, yaml string) *config.Config {
	t.Helper()

	cfg, err := config.Parse([]byte(yaml), "ns")
	require.NoError(t, err)

	return cfg
}

func twoDashboards(t *testing.T, client *fake.FakeDynamicClient) (first, second *Dashboards) {
	t.Helper()

	cfg := provisioners(t, "provisioners: [{type: dashboards, name: a}, {type: dashboards, name: b}]")
	registry, api, logger := &Registry{}, &fakeAPI{client: client}, slog.New(slog.DiscardHandler)

	return NewDashboards(&cfg.Provisioners[0], cfg.Downloads, api, registry, nil, logger),
		NewDashboards(&cfg.Provisioners[1], cfg.Downloads, api, registry, nil, logger)
}

func TestSameDashboardOfTwoProvisioners(t *testing.T) {
	t.Parallel()

	client := newDashboardClient()
	a, b := twoDashboards(t, client)
	fromA, fromB := object("a", map[string]string{"x.json": `{"uid":"x","title":"A"}`}), object("b", map[string]string{"x.json": `{"uid":"x","title":"B"}`})
	title := func() string {
		got := listNames(t, client, dashboards)
		require.Contains(t, got, "x")

		title, _, err := unstructured.NestedString(got["x"].Object, "spec", "title")
		require.NoError(t, err)

		return title
	}
	stage := func(d *Dashboards, objects ...kube.Object) { require.NoError(t, d.Stage(t.Context(), objects)) }

	stage(a, fromA)
	stage(b, fromB)
	assert.True(t, publishDashboards(t, a))

	for range 2 {
		assert.False(t, publishDashboards(t, b))
		assert.False(t, publishDashboards(t, a))
		assert.Equal(t, "A", title())
	}

	// It is handed over without a gap, and back again.
	stage(a)
	assert.False(t, publishDashboards(t, a))
	assert.Equal(t, "A", title())
	assert.True(t, publishDashboards(t, b))
	assert.Equal(t, "B", title())

	stage(a, fromA)
	assert.True(t, publishDashboards(t, a))
	assert.False(t, publishDashboards(t, b))

	stage(b)
	assert.False(t, publishDashboards(t, b))
	assert.Equal(t, "A", title())

	stage(a)
	assert.True(t, publishDashboards(t, a))
	assert.Empty(t, listNames(t, client, dashboards))
}

func TestDashboardsWaitForTheManifestOfTheirFolder(t *testing.T) {
	t.Parallel()

	client := newDashboardClient()
	cfg := provisioners(t, "provisioners: [{type: dashboards}, {type: manifests, resources: [{group: folder.grafana.app, kind: Folder}], prune: false}]")
	registry, api, logger := &Registry{}, &fakeAPI{client: client}, slog.New(slog.DiscardHandler)
	m := NewManifests(&cfg.Provisioners[0], api, registry, nil, logger)
	d := NewDashboards(&cfg.Provisioners[1], cfg.Downloads, api, registry, nil, logger)

	require.NoError(t, m.Stage(t.Context(), []kube.Object{object("f", map[string]string{
		"f.yaml": "{apiVersion: folder.grafana.app/v1, kind: Folder, metadata: {name: mine}, spec: {title: Team}}",
	})}))
	require.NoError(t, d.Stage(t.Context(), []kube.Object{
		inFolder("a", "Team", map[string]string{"a.json": `{"uid":"a","title":"A"}`}),
		inFolder("b", "Other", map[string]string{"b.json": `{"uid":"b","title":"B"}`}),
	}))

	// The manifest has not been applied.
	_, err := d.Publish(t.Context())
	require.ErrorContains(t, err, `waiting for folder "Team"`)
	assert.Len(t, listNames(t, client, folders), 1, "only the other one")
	assert.Contains(t, listNames(t, client, dashboards), "b")

	_, err = m.Publish(t.Context())
	require.NoError(t, err)
	assert.True(t, publishDashboards(t, d))
	assert.Len(t, listNames(t, client, folders), 2)
	assert.Equal(t, "mine", listNames(t, client, dashboards)["a"].GetAnnotations()[folderAnnotation])
}

func TestTimeouts(t *testing.T) {
	t.Parallel()

	for name, tt := range map[string]struct {
		healthy bool
		want    error
		// requests is how many changes are tried.
		requests int32
	}{
		"Grafana hangs": {false, grafana.ErrUnavailable, 1},
		"objects hang":  {true, errTooSlow, maxTimeouts},
	} {
		var requests atomic.Int32

		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")

			switch {
			case strings.HasSuffix(r.URL.Path, "/v0alpha1"):
				_, _ = w.Write([]byte(`{"resources":[{"name":"repositories","kind":"Repository"}]}`))
			case r.URL.Path == "/api/health" && tt.healthy:
			default:
				if r.URL.Path != "/api/health" {
					requests.Add(1)
				}

				select {
				case <-r.Context().Done():
				case <-time.After(10 * time.Second):
				}
			}
		}))
		t.Cleanup(server.Close)

		client, err := grafana.NewClient(&config.Grafana{URL: server.URL, Timeout: metav1.Duration{Duration: 500 * time.Millisecond}})
		require.NoError(t, err)

		cfg := provisioners(t, "provisioners: [{type: repositories}]")
		m := NewManifests(&cfg.Provisioners[0], client, &Registry{}, nil, slog.New(slog.DiscardHandler))

		content := ""
		for _, name := range []string{"a", "b", "c", "d", "e"} {
			content += repository(name, "x", "x")
		}

		_, err = syncManifests(t, m, content)
		require.ErrorIs(t, err, tt.want, name)
		assert.Equal(t, !tt.healthy, errors.Is(err, grafana.ErrUnavailable), name)
		assert.Equal(t, tt.requests, requests.Load(), name)
	}
}
