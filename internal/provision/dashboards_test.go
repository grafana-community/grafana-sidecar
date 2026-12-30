package provision

import (
	"bytes"
	"compress/gzip"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic/fake"
	clienttesting "k8s.io/client-go/testing"

	"github.com/grafana-community/grafana-sidecar/internal/config"
	"github.com/grafana-community/grafana-sidecar/internal/grafana"
	"github.com/grafana-community/grafana-sidecar/internal/kube"
)

var (
	dashboards = schema.GroupVersionResource{Group: "dashboard.grafana.app", Version: "v1", Resource: "dashboards"}
	folders    = schema.GroupVersionResource{Group: "folder.grafana.app", Version: "v1", Resource: "folders"}
)

func newDashboardClient(existing ...runtime.Object) *fake.FakeDynamicClient {
	return fake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{dashboards: "DashboardList", folders: "FolderList"}, existing...)
}

func newDashboards(t *testing.T, client *fake.FakeDynamicClient, change func(*config.Provisioner)) *Dashboards {
	t.Helper()

	cfg, err := config.Parse([]byte("provisioners: [{type: dashboards}]"), "default")
	require.NoError(t, err)

	p := &cfg.Provisioners[0]
	if change != nil {
		change(p)
	}

	return NewDashboards(p, cfg.Downloads, &fakeAPI{client: client}, &Registry{}, nil, slog.New(slog.DiscardHandler))
}

func syncDashboards(t *testing.T, d *Dashboards, objects ...kube.Object) bool {
	t.Helper()
	require.NoError(t, d.Stage(t.Context(), objects))

	return publishDashboards(t, d)
}

func publishDashboards(t *testing.T, d *Dashboards) bool {
	t.Helper()

	changed, err := d.Publish(t.Context())
	require.NoError(t, err)

	return changed
}

func listNames(t *testing.T, client *fake.FakeDynamicClient, gvr schema.GroupVersionResource) map[string]*unstructured.Unstructured {
	t.Helper()

	list, err := client.Resource(gvr).Namespace("default").List(t.Context(), metav1.ListOptions{})
	require.NoError(t, err)

	result := map[string]*unstructured.Unstructured{}
	for i := range list.Items {
		result[list.Items[i].GetName()] = &list.Items[i]
	}

	return result
}

func inFolder(name, folder string, data map[string]string) kube.Object {
	obj := object(name, data)
	obj.Annotations = map[string]string{config.DefaultFolderAnnotation: folder}

	return obj
}

func TestDashboardsLifecycle(t *testing.T) {
	t.Parallel()

	client := newDashboardClient()
	d := newDashboards(t, client, nil)
	data := map[string]string{
		"a.json":    `{"uid":"a","id":7,"version":3,"title":"A","schemaVersion":41}`,
		"notes.txt": "ignored",
	}
	a := object("a", data)
	b := object("b", map[string]string{"b.json": `{"title":"B"}`})

	assert.True(t, syncDashboards(t, d, a, b))

	got := listNames(t, client, dashboards)
	require.Len(t, got, 2)
	assert.Equal(t, map[string]any{"title": "A", "schemaVersion": int64(41)}, got["a"].Object["spec"])
	assert.Equal(t, "kubectl", got["a"].GetAnnotations()["grafana.app/managedBy"])
	assert.Empty(t, got["a"].GetAnnotations()["grafana.app/folder"])

	for _, action := range client.Actions() {
		if create, ok := action.(clienttesting.CreateActionImpl); ok {
			assert.Equal(t, metav1.FieldValidationIgnore, create.CreateOptions.FieldValidation)
		}
	}

	// Nothing to do, and no request per dashboard.
	client.ClearActions()
	assert.False(t, syncDashboards(t, d, a, b))
	assert.Len(t, client.Actions(), 1)

	data["a.json"] = `{"uid":"a","title":"A2"}`

	assert.True(t, syncDashboards(t, d, a))

	got = listNames(t, client, dashboards)
	require.Len(t, got, 1)
	assert.Equal(t, map[string]any{"title": "A2"}, got["a"].Object["spec"])
}

func TestDashboardsKeepsWhatIsBroken(t *testing.T) {
	t.Parallel()

	client := newDashboardClient()
	d := newDashboards(t, client, nil)
	data := map[string]string{"a.json": `{"uid":"a","title":"A"}`}
	a, b := object("a", data), object("b", map[string]string{"b.json": `{"uid":"b","title":"B"}`})
	require.True(t, syncDashboards(t, d, a, b))

	// A broken dashboard is kept, but doesn't keep others from being deleted.
	for _, broken := range []string{"{", `{"uid":"a"}`} {
		data["a.json"] = broken
		syncDashboards(t, d, a)
		assert.Len(t, listNames(t, client, dashboards), 1)
		assert.Contains(t, listNames(t, client, dashboards), "a")
	}
}

func TestDashboardsConflict(t *testing.T) {
	t.Parallel()

	foreign := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{"title": "Foreign"}}}
	foreign.SetGroupVersionKind(dashboardKind)
	foreign.SetNamespace("default")
	foreign.SetName("foreign")

	client := newDashboardClient(foreign)
	d := newDashboards(t, client, nil)
	older, newer := object("z", map[string]string{"a.json": `{"uid":"a","title":"older"}`}), object("a", map[string]string{"a.json": `{"uid":"a","title":"newer"}`})
	title := func() any { return listNames(t, client, dashboards)["a"].Object["spec"].(map[string]any)["title"] } //nolint:forcetypeassert // Always a map.

	require.True(t, syncDashboards(t, d, older, newer))
	assert.Equal(t, "older", title())
	require.True(t, syncDashboards(t, d, newer))
	assert.Equal(t, "newer", title())
	require.True(t, syncDashboards(t, d))
	assert.Len(t, listNames(t, client, dashboards), 1, "others are not deleted")
}

func TestDashboardsFolders(t *testing.T) {
	t.Parallel()

	folder := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{"title": "Team"}}}
	folder.SetGroupVersionKind(folderKind)
	folder.SetNamespace("default")
	folder.SetName("team-uid")

	client := newDashboardClient(folder)
	d := newDashboards(t, client, nil)

	a := inFolder("a", "Team/Sub", map[string]string{"a.json": `{"uid":"a","title":"A"}`})
	b := inFolder("b", "/Team", map[string]string{"b.json": `{"uid":"b","title":"B"}`})
	require.True(t, syncDashboards(t, d, a, b))

	all := listNames(t, client, folders)
	require.Len(t, all, 2)

	sub := listNames(t, client, dashboards)["a"].GetAnnotations()["grafana.app/folder"]
	require.Contains(t, all, sub)
	assert.Equal(t, "team-uid", all[sub].GetAnnotations()["grafana.app/folder"])
	assert.Equal(t, "team-uid", listNames(t, client, dashboards)["b"].GetAnnotations()["grafana.app/folder"])

	// It moves to the top level.
	a.Annotations = nil

	require.True(t, syncDashboards(t, d, a, b))
	assert.Empty(t, listNames(t, client, dashboards)["a"].GetAnnotations()["grafana.app/folder"])
}

func TestDashboardsStayInTheOldestFolder(t *testing.T) {
	t.Parallel()

	folder := func(name string, created time.Time) *unstructured.Unstructured {
		f := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{"title": "Team"}}}
		f.SetGroupVersionKind(folderKind)
		f.SetNamespace("default")
		f.SetName(name)
		f.SetCreationTimestamp(metav1.NewTime(created))

		return f
	}

	client := newDashboardClient(folder("b", time.Unix(1, 0)), folder("a", time.Unix(2, 0)), folder("c", time.Unix(1, 0)))
	syncDashboards(t, newDashboards(t, client, nil), inFolder("x", "Team", map[string]string{"x.json": `{"uid":"x","title":"X"}`}))
	assert.Equal(t, "b", listNames(t, client, dashboards)["x"].GetAnnotations()[folderAnnotation])
}

func TestDashboardsGeneralFolder(t *testing.T) {
	t.Parallel()

	client := newDashboardClient()
	syncDashboards(t, newDashboards(t, client, nil),
		inFolder("a", "General", map[string]string{"a.json": `{"uid":"a","title":"A"}`}),
		inFolder("b", "general/Team", map[string]string{"b.json": `{"uid":"b","title":"B"}`}))

	got := listNames(t, client, dashboards)
	assert.Empty(t, got["a"].GetAnnotations()[folderAnnotation])

	folder := listNames(t, client, folders)
	require.Len(t, folder, 1)
	assert.Empty(t, folder[got["b"].GetAnnotations()[folderAnnotation]].GetAnnotations()[folderAnnotation])
}

func TestDashboardsFolderSettings(t *testing.T) {
	t.Parallel()

	d := newDashboards(t, newDashboardClient(), func(p *config.Provisioner) {
		p.Folder, p.FolderPerNamespace = "Base", true
	})

	for annotation, want := range map[string]string{
		"": "Base/ns", "x/y": "Base/ns/x/y", "/top": "top", "../../..": "",
		// Paths for k8s-sidecar.
		"/tmp/dashboards/x/y": "Base/x/y", "/tmp/dashboards": "Base", "/tmp/dashboards/": "Base", "/tmp/dashboardsx": "tmp/dashboardsx",
	} {
		obj := inFolder("a", annotation, nil)
		sources := d.read(&obj, kube.Content{Text: map[string]string{"a.json": "{}"}})
		require.Len(t, sources, 1)
		assert.Equal(t, want, sources[0].folder)
	}
}

func TestDashboardsObject(t *testing.T) {
	t.Parallel()

	client := newDashboardClient()
	d := newDashboards(t, client, nil)
	syncDashboards(t, d, object("a", map[string]string{"a.json": `{
		"apiVersion": "dashboard.grafana.app/v1", "kind": "Dashboard",
		"metadata": {"name": "obj", "namespace": "other", "resourceVersion": "5", "labels": {"team": "a"},
			"annotations": {"grafana.app/createdBy": "x", "keep": "y"}},
		"spec": {"title": "Object"}, "status": {}}`}))

	got := listNames(t, client, dashboards)["obj"]
	require.NotNil(t, got)
	assert.Equal(t, "a", got.GetLabels()["team"])
	assert.Equal(t, "y", got.GetAnnotations()["keep"])
	assert.NotContains(t, got.GetAnnotations(), "grafana.app/createdBy")
	assert.NotContains(t, got.Object, "status")

	raw, err := convertDashboard(&config.Dashboard{Title: "New"},
		[]byte(`{"apiVersion":"dashboard.grafana.app/v2","kind":"Dashboard","spec":{"title":"Old"}}`))
	require.NoError(t, err)
	assert.JSONEq(t, `{"apiVersion":"dashboard.grafana.app/v2","kind":"Dashboard","spec":{"title":"New"}}`, string(raw))
}

func TestDashboardVersions(t *testing.T) {
	t.Parallel()

	for content, want := range map[string]string{
		`{"title":"x","panels":[]}`:                                                              "dashboard.grafana.app/v1",
		`{"title":"x","elements":{},"layout":{"kind":"GridLayout"}}`:                             "dashboard.grafana.app/v2",
		`{"apiVersion":"dashboard.grafana.app/v2beta1","kind":"Dashboard","spec":{"title":"x"}}`: "dashboard.grafana.app/v2beta1",
	} {
		got, err := parseDashboard("test", []byte(content))
		require.NoError(t, err)
		assert.Equal(t, want, got.GetAPIVersion())
	}
}

func TestDashboardsDownload(t *testing.T) {
	t.Parallel()

	var fail atomic.Bool

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if fail.Load() {
			w.WriteHeader(http.StatusBadGateway)
			return
		}

		_, _ = w.Write([]byte(`{"title":"Downloaded"}`))
	}))
	t.Cleanup(server.Close)

	client := newDashboardClient()
	change := func(p *config.Provisioner) {
		p.Dashboards = []config.Dashboard{{Path: "Team/a.json", URL: server.URL, Title: "Renamed"}}
	}
	d := newDashboards(t, client, change)
	fromURL := object("a", map[string]string{"b.json.url": server.URL})

	require.True(t, syncDashboards(t, d, fromURL))
	require.Len(t, listNames(t, client, dashboards), 2)
	assert.Less(t, d.Resync(), d.cfg.ResyncInterval.Duration)

	// After a restart there is no cache, but nothing gets lost.
	fail.Store(true)

	d = newDashboards(t, client, change)

	var partial *PartialError

	require.ErrorAs(t, d.Stage(t.Context(), []kube.Object{fromURL}), &partial)
	assert.False(t, publishDashboards(t, d))
	assert.Len(t, listNames(t, client, dashboards), 2)
}

func gzipped(t *testing.T, content string) []byte {
	t.Helper()

	var out bytes.Buffer

	writer := gzip.NewWriter(&out)
	_, err := writer.Write([]byte(content))
	require.NoError(t, err)
	require.NoError(t, writer.Close())

	return out.Bytes()
}

func TestDashboardsGzip(t *testing.T) {
	t.Parallel()

	compressed := gzipped(t, `{"title":"Compressed"}`)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(compressed) }))
	t.Cleanup(server.Close)

	client := newDashboardClient()
	d := newDashboards(t, client, func(p *config.Provisioner) {
		p.Dashboards = []config.Dashboard{{Path: "a.json", URL: server.URL}}
	})
	obj := withContent(object("a", nil), kube.Content{
		Text: map[string]string{"b.json.gz.url": server.URL},
		Binary: map[string][]byte{
			"c.json.gz": compressed, "bomb.json.gz": gzipped(t, strings.Repeat(" ", maxDecompressed+1)), "broken.json.gz": compressed[:20],
		},
	})

	require.True(t, syncDashboards(t, d, obj))
	assert.Len(t, listNames(t, client, dashboards), 3)
	assert.Len(t, d.failed, 2)
}

func TestDashboardsTwoReplicas(t *testing.T) {
	t.Parallel()

	client := newDashboardClient()
	d := newDashboards(t, client, nil)

	// The other replica creates the same dashboard first.
	client.PrependReactor("create", "dashboards", func(action clienttesting.Action) (bool, runtime.Object, error) {
		create, ok := action.(clienttesting.CreateAction)
		require.True(t, ok)
		require.NoError(t, client.Tracker().Create(dashboards, create.GetObject(), "default"))

		return true, nil, apierrors.NewAlreadyExists(dashboards.GroupResource(), "a")
	})

	assert.False(t, syncDashboards(t, d, object("a", map[string]string{"a.json": `{"uid":"a","title":"A"}`})))
	assert.Len(t, listNames(t, client, dashboards), 1)
}

func TestJoinErrors(t *testing.T) {
	t.Parallel()

	require.NoError(t, joinErrors([]error{nil}))

	err := joinErrors(append([]error{nil}, slices.Repeat([]error{errNotJSON}, 7)...))
	require.ErrorIs(t, err, errNotJSON)
	require.ErrorContains(t, err, "and 2 more errors")
}

func TestDashboardsErrors(t *testing.T) {
	t.Parallel()

	client := newDashboardClient()
	client.PrependReactor("create", "dashboards", func(action clienttesting.Action) (bool, runtime.Object, error) {
		create, ok := action.(clienttesting.CreateAction)
		require.True(t, ok)

		obj, ok := create.GetObject().(*unstructured.Unstructured)
		require.True(t, ok)

		if obj.GetName() == "a" {
			return true, nil, apierrors.NewBadRequest("no")
		}

		return false, nil, nil
	})

	d := newDashboards(t, client, nil)
	require.NoError(t, d.Stage(t.Context(), []kube.Object{
		object("a", map[string]string{"a.json": `{"uid":"a","title":"A"}`, "b.json": `{"uid":"b","title":"B"}`}),
	}))

	changed, err := d.Publish(t.Context())
	require.ErrorContains(t, err, "dashboard a: no")
	assert.True(t, changed)
	assert.Contains(t, listNames(t, client, dashboards), "b")
}

func TestDashboardsGrafanaErrors(t *testing.T) {
	t.Parallel()

	refused := apierrors.NewInternalError(errors.New("refused"))

	for name, tt := range map[string]struct{ verb, resource, want string }{
		"list":          {"list", "dashboards", "list dashboards"},
		"get":           {"get", "dashboards", "dashboard a: "},
		"delete":        {"delete", "dashboards", "delete dashboard gone"},
		"list folders":  {"list", "folders", "list folders"},
		"create folder": {"create", "folders", `dashboard a: create folder "New"`},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			client := newDashboardClient()
			d := newDashboards(t, client, nil)
			a := map[string]string{"a.json": `{"uid":"a","title":"A"}`}
			b := object("b", map[string]string{"b.json": `{"uid":"b","title":"B"}`})

			syncDashboards(t, d, object("a", a), b, object("gone", map[string]string{"gone.json": `{"uid":"gone","title":"x"}`}))
			failOn(client, tt.verb, tt.resource, refused)
			require.NoError(t, d.Stage(t.Context(), []kube.Object{inFolder("a", "New", a), b}))

			_, err := d.Publish(t.Context())
			require.ErrorContains(t, err, tt.want)
			require.ErrorContains(t, err, "refused")

			// It works as soon as Grafana does.
			client.ReactionChain = client.ReactionChain[1:]

			publishDashboards(t, d)

			got := listNames(t, client, dashboards)
			require.Len(t, got, 2)
			assert.NotEmpty(t, got["a"].GetAnnotations()["grafana.app/folder"])
		})
	}
}

func TestDashboardsStopWhenGrafanaIsDown(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct{ verb, resource string }{{"get", "dashboards"}, {"create", "folders"}} {
		client := newDashboardClient()
		d := newDashboards(t, client, nil)
		syncDashboards(t, d, object("old", map[string]string{"old.json": `{"uid":"old","title":"x"}`}))
		failOn(client, tt.verb, tt.resource, grafana.ErrUnavailable)
		require.NoError(t, d.Stage(t.Context(), []kube.Object{
			inFolder("a", "New", map[string]string{"a.json": `{"title":"A"}`, "b.json": `{"title":"B"}`}),
		}))
		client.ClearActions()

		_, err := d.Publish(t.Context())
		require.ErrorIs(t, err, grafana.ErrUnavailable)

		failed := 0

		for _, action := range client.Actions() {
			assert.NotEqual(t, "delete", action.GetVerb())

			if action.Matches(tt.verb, tt.resource) {
				failed++
			}
		}

		assert.Equal(t, 1, failed, "the second request would fail as well")
	}
}

func TestDashboardsNotServed(t *testing.T) {
	t.Parallel()

	client := newDashboardClient()
	api := &fakeAPI{client: client, missing: "Folder"}
	d := newDashboards(t, client, nil)
	d.manifests.grafana = api
	require.NoError(t, d.Stage(t.Context(), []kube.Object{inFolder("a", "x", map[string]string{"a.json": `{"title":"A"}`})}))

	for _, kind := range []string{"Folder", "Dashboard"} {
		api.missing = kind

		_, err := d.Publish(t.Context())
		require.ErrorContains(t, err, "use Grafana 13.4 or later or target: files", kind)
	}

	api.err = errors.New("discovery failed")

	_, err := d.Publish(t.Context())
	require.ErrorIs(t, err, api.err)
}

// TestDashboardsPages checks that a dashboard on a later page is found.
func TestDashboardsPages(t *testing.T) {
	t.Parallel()

	client := newDashboardClient()
	d := newDashboards(t, client, nil)
	syncDashboards(t, d, object("a", map[string]string{"old.json": `{"uid":"old","title":"x"}`}))

	page := 0

	client.PrependReactor("list", "dashboards", func(clienttesting.Action) (bool, runtime.Object, error) {
		if page++; page > 1 {
			return false, nil, nil
		}

		list := &unstructured.UnstructuredList{Object: map[string]any{"kind": "DashboardList", "apiVersion": dashboardGroup + "/v1"}}
		list.SetContinue("next")

		return true, list, nil
	})

	assert.True(t, syncDashboards(t, d))
	assert.Equal(t, 2, page)
	assert.Empty(t, listNames(t, client, dashboards))
}

func TestDashboardsWithoutPrune(t *testing.T) {
	t.Parallel()

	client := newDashboardClient()
	d := newDashboards(t, client, func(p *config.Provisioner) { p.Prune = new(false) })
	syncDashboards(t, d, object("a", map[string]string{"a.json": `{"uid":"a","title":"x"}`}))
	assert.False(t, syncDashboards(t, d))
	assert.Len(t, listNames(t, client, dashboards), 1)
}

func TestDashboardsInvalidDownload(t *testing.T) {
	t.Parallel()

	var broken atomic.Bool

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if broken.Load() {
			_, _ = w.Write([]byte("<html>Please log in</html>"))
			return
		}

		_, _ = w.Write([]byte(`{"title":"Downloaded"}`))
	}))
	t.Cleanup(server.Close)

	client := newDashboardClient()
	source := object("a", map[string]string{"a.json.url": server.URL})
	require.True(t, syncDashboards(t, newDashboards(t, client, nil), source))

	// After a restart, a login page must not replace or delete the dashboard.
	broken.Store(true)

	assert.False(t, syncDashboards(t, newDashboards(t, client, nil), source))
	assert.Len(t, listNames(t, client, dashboards), 1)
}

func TestDashboardsFolderBase(t *testing.T) {
	t.Parallel()

	for base, want := range map[string]string{"/var/lib": "grafana/x", "/": "var/lib/grafana/x"} {
		d := newDashboards(t, newDashboardClient(), func(p *config.Provisioner) { p.FolderBase = base })
		assert.Equal(t, want, d.folder("/var/lib/grafana/x"))
	}
}

func TestDashboardsRefreshInterval(t *testing.T) {
	t.Parallel()

	client := newDashboardClient()
	d := newDashboards(t, client, nil)

	reject := func(action clienttesting.Action) (bool, runtime.Object, error) {
		create, ok := action.(clienttesting.CreateAction)
		require.True(t, ok)

		obj, ok := create.GetObject().(*unstructured.Unstructured)
		require.True(t, ok)

		classic, _, _ := unstructured.NestedString(obj.Object, "spec", "refresh")
		v2, _, _ := unstructured.NestedString(obj.Object, "spec", "timeSettings", "autoRefresh")

		if classic == "2s" || v2 == "2s" {
			return true, nil, apierrors.NewBadRequest("Dashboard refresh interval is too low")
		}

		return false, nil, nil
	}
	client.PrependReactor("create", "dashboards", reject)
	client.PrependReactor("update", "dashboards", reject)

	data := map[string]string{
		"a.json": `{"uid":"a","title":"A","refresh":"2s"}`,
		"b.json": `{"uid":"b","title":"B","refresh":"1m"}`,
		"c.json": `{"apiVersion":"dashboard.grafana.app/v1","kind":"Dashboard","metadata":{"name":"c"},` +
			`"spec":{"title":"C","timeSettings":{"autoRefresh":"2s"}}}`,
	}
	require.True(t, syncDashboards(t, d, object("a", data)))

	got := listNames(t, client, dashboards)
	assert.Equal(t, map[string]any{"title": "A", "refresh": "5s"}, got["a"].Object["spec"])
	assert.Equal(t, map[string]any{"title": "B", "refresh": "1m"}, got["b"].Object["spec"])
	assert.Equal(t, map[string]any{"title": "C", "timeSettings": map[string]any{"autoRefresh": "5s"}}, got["c"].Object["spec"])

	assert.False(t, syncDashboards(t, d, object("a", data)), "it is not sent again")

	data["a.json"] = `{"uid":"a","title":"A2","refresh":"2s"}`

	require.True(t, syncDashboards(t, d, object("a", data)))
	assert.Equal(t, map[string]any{"title": "A2", "refresh": "5s"}, listNames(t, client, dashboards)["a"].Object["spec"])
}

func TestDashboardsRefreshIntervalIsUnknown(t *testing.T) {
	t.Parallel()

	client := newDashboardClient()
	d := newDashboards(t, client, nil)
	failOn(client, "create", "dashboards", apierrors.NewBadRequest("Dashboard refresh interval is too low"))

	// Nothing to change.
	require.NoError(t, d.Stage(t.Context(), []kube.Object{object("a", map[string]string{"a.json": `{"title":"A"}`})}))

	_, err := d.Publish(t.Context())
	require.ErrorContains(t, err, "too low")
}

func TestDashboardsTrailingText(t *testing.T) {
	t.Parallel()

	client := newDashboardClient()
	syncDashboards(t, newDashboards(t, client, nil), object("a", map[string]string{
		"a.json": `{"uid":"a","title":"A"}` + "\n}\n",
	}))
	assert.Equal(t, map[string]any{"title": "A"}, listNames(t, client, dashboards)["a"].Object["spec"])
}

func TestDashboardsKeepsTheOldUIDUntilTheNewOneWorks(t *testing.T) {
	t.Parallel()

	for name, tt := range map[string]struct {
		verb, resource, folder string
		err                    error
	}{
		"dashboard is rejected":   {"create", "dashboards", "", errors.New("uid too long")},
		"folder is rejected":      {"create", "folders", "Team", errors.New("no")},
		"folders can't be listed": {"list", "folders", "Team", errors.New("no")},
	} {
		client := newDashboardClient()
		d := newDashboards(t, client, nil)
		data := map[string]string{"a.json": `{"uid":"old","title":"A"}`}
		a, b := object("a", data), object("b", map[string]string{"b.json": `{"uid":"b","title":"B"}`})
		require.True(t, syncDashboards(t, d, a, b))

		var fail atomic.Bool

		fail.Store(true)
		client.PrependReactor(tt.verb, tt.resource, func(clienttesting.Action) (bool, runtime.Object, error) {
			return fail.Load(), nil, tt.err
		})

		data["a.json"] = `{"uid":"new","title":"A"}`
		a.Annotations = map[string]string{config.DefaultFolderAnnotation: tt.folder}

		require.NoError(t, d.Stage(t.Context(), []kube.Object{a}))

		for range 2 {
			_, err := d.Publish(t.Context())
			require.Error(t, err, name)

			got := listNames(t, client, dashboards)
			assert.Contains(t, got, "old", name)
			assert.NotContains(t, got, "b", "%s: other dashboards are still deleted", name)
		}

		fail.Store(false)
		assert.True(t, publishDashboards(t, d), name)

		got := listNames(t, client, dashboards)
		assert.Contains(t, got, "new", name)
		assert.NotContains(t, got, "old", name)
	}
}

func TestDashboardsRevertsChangesByOthers(t *testing.T) {
	t.Parallel()

	client := newDashboardClient()
	a := object("a", map[string]string{"a.json": `{"uid":"a","title":"A"}`})
	first, second := newDashboards(t, client, nil), newDashboards(t, client, nil)
	generation := int64(0)

	// Like Grafana, which does this even if the content stays the same.
	client.PrependReactor("*", "dashboards", func(action clienttesting.Action) (bool, runtime.Object, error) {
		if write, ok := action.(clienttesting.CreateAction); ok {
			if obj, ok := write.GetObject().(*unstructured.Unstructured); ok {
				generation++
				obj.SetGeneration(generation)
			}
		}

		return false, nil, nil
	})

	require.True(t, syncDashboards(t, first, a))
	require.False(t, syncDashboards(t, second, a))

	edit := func(title string) {
		obj := listNames(t, client, dashboards)["a"]
		require.NoError(t, unstructured.SetNestedField(obj.Object, title, "spec", "title"))

		_, err := client.Resource(dashboards).Namespace("default").Update(t.Context(), obj, metav1.UpdateOptions{})
		require.NoError(t, err)
	}
	title := func() any {
		got, _, err := unstructured.NestedString(listNames(t, client, dashboards)["a"].Object, "spec", "title")
		require.NoError(t, err)

		return got
	}

	edit("Edited")
	assert.True(t, syncDashboards(t, first, a))
	assert.Equal(t, "A", title())
	assert.False(t, syncDashboards(t, first, a))

	// The other replica does the same, but this has to come to an end.
	assert.True(t, syncDashboards(t, second, a))

	for range 2 {
		assert.False(t, syncDashboards(t, first, a))
		assert.False(t, syncDashboards(t, second, a))
	}

	edit("Edited")
	assert.True(t, syncDashboards(t, first, a))
	assert.Equal(t, "A", title())

	// Somebody moves it.
	obj := listNames(t, client, dashboards)["a"]
	annotations := obj.GetAnnotations()
	annotations[folderAnnotation] = "elsewhere"
	obj.SetAnnotations(annotations)

	_, err := client.Resource(dashboards).Namespace("default").Update(t.Context(), obj, metav1.UpdateOptions{})
	require.NoError(t, err)
	assert.True(t, syncDashboards(t, first, a))
	assert.Empty(t, listNames(t, client, dashboards)["a"].GetAnnotations()[folderAnnotation])

	// The other replica accepts a new version of the resource.
	a = object("a", map[string]string{"a.json": `{"uid":"a","title":"A2"}`})
	require.True(t, syncDashboards(t, first, a))
	assert.False(t, syncDashboards(t, second, a))
	assert.Equal(t, "A2", title())
}
