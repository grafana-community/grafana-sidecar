package provision

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	clienttesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/record"

	"github.com/grafana-community/grafana-sidecar/internal/config"
	"github.com/grafana-community/grafana-sidecar/internal/grafana"
	"github.com/grafana-community/grafana-sidecar/internal/kube"
)

func newEvents() (*kube.Events, *record.FakeRecorder) {
	recorder := record.NewFakeRecorder(100)
	return &kube.Events{Recorder: recorder}, recorder
}

func recorded(recorder *record.FakeRecorder) []string {
	result := []string{}

	for {
		select {
		case event := <-recorder.Events:
			result = append(result, event)
		default:
			return result
		}
	}
}

func notFound(t *testing.T) string {
	t.Helper()

	server := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(server.Close)

	return server.URL
}

func TestFilesEvents(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	files := newFiles(t, dir, nil, nil)

	var recorder *record.FakeRecorder

	files.events, recorder = newEvents()

	// A folder is in the way of a file.
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "folder.json", "x"), 0o755))

	outside := object("outside", map[string]string{"a.json": "1"})
	outside.Annotations = map[string]string{config.DefaultFolderAnnotation: "/etc"}

	objects := []kube.Object{
		object("good", map[string]string{"good.json": "1"}),
		object("same", map[string]string{"good.json": "2"}),
		object("folder", map[string]string{"folder.json": "1"}),
		object("gzip", map[string]string{"broken.json.gz": "\x1f\x8b"}),
		object("url", map[string]string{"empty.json.url": " ", "missing.json.url": notFound(t)}),
		outside,
	}

	var partial *PartialError

	require.ErrorAs(t, files.Stage(t.Context(), objects), &partial)

	events := recorded(recorder)
	require.Len(t, events, 6)

	for i, want := range []string{
		"Warning Invalid Key broken.json.gz: decompress: ",
		"Warning Invalid Key empty.json.url: the URL is missing",
		"Warning Invalid Key a.json: path is outside of the allowed folders",
		"Warning Duplicate Key good.json: ignored, because key good.json of ns/configmap/good provides the same file " + dir + "/good.json",
		"Warning DownloadFailed Key missing.json.url: ",
		"Warning WriteFailed Key folder.json: write " + dir + "/folder.json: ",
	} {
		assert.Contains(t, events[i], want)
	}
}

func TestDashboardsEvents(t *testing.T) {
	t.Parallel()

	client := newDashboardClient()
	d := newDashboards(t, client, nil)

	var (
		recorder *record.FakeRecorder
		failure  error
	)

	d.events, recorder = newEvents()

	client.PrependReactor("create", "dashboards", func(clienttesting.Action) (bool, runtime.Object, error) {
		return failure != nil, nil, failure
	})

	require.ErrorContains(t, d.Stage(t.Context(), []kube.Object{
		object("good", map[string]string{"a.json": `{"uid": "a", "title": "A"}`}),
		object("same", map[string]string{"b.json": `{"uid": "a", "title": "B"}`}),
		object("bad", map[string]string{"c.json": "{", "d.json": "{}", "e": "{}"}),
		object("url", map[string]string{"f.json.url": notFound(t)}),
	}), "404")

	events := recorded(recorder)
	require.Len(t, events, 5)

	for i, want := range []string{
		"Warning Invalid Key c.json: " + errNotJSON.Error(),
		"Warning Invalid Key d.json: the title is missing",
		"Warning Invalid Key e: the name doesn't end in .json",
		`Warning Duplicate Key b.json: ignored, because key a.json of ns/configmap/good provides a dashboard with the same UID "a"`,
		"Warning DownloadFailed Key f.json.url: ",
	} {
		assert.Contains(t, events[i], want)
	}

	// It is not the fault of a dashboard if Grafana is down.
	failure = grafana.ErrUnavailable
	_, err := d.Publish(t.Context())
	require.ErrorIs(t, err, grafana.ErrUnavailable)
	assert.Empty(t, recorded(recorder))

	failure = apierrors.NewBadRequest("no panels")
	_, err = d.Publish(t.Context())
	require.ErrorContains(t, err, "no panels")
	assert.Equal(t, []string{"Warning ApplyFailed Key a.json: no panels"}, recorded(recorder))

	failure = nil

	require.True(t, publishDashboards(t, d))
	assert.Empty(t, recorded(recorder))
}

func TestManifestsEvents(t *testing.T) {
	t.Parallel()

	m, client := newManifests(t)

	var recorder *record.FakeRecorder

	m.events, recorder = newEvents()

	client.PrependReactor("create", "connections", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewBadRequest("no app")
	})

	const git = "apiVersion: provisioning.grafana.app/v0alpha1\n"

	require.NoError(t, m.Stage(t.Context(), []kube.Object{
		object("app", map[string]string{
			"connection": git + "kind: Connection\nmetadata: {name: app}\nspec: {}\n",
			"repository": git + "kind: Repository\nmetadata: {name: repo}\nspec: {connection: {name: app}}\n",
		}),
		object("bad", map[string]string{
			"gzip": "\x1f\x8b", "kind": "{apiVersion: v1, kind: Pod}", "yaml": "a: b: c",
			"same": git + "kind: Repository\nmetadata: {name: repo}\n",
		}),
	}))

	events := recorded(recorder)
	require.Len(t, events, 4)

	for i, want := range []string{
		"Warning Invalid Key gzip: decompress: ",
		`Warning Invalid Key kind: apiVersion "v1" with kind "Pod" is not in the configured resources`,
		`Warning Duplicate Key same: Repository "repo" is defined more than once, using the oldest one`,
		"Warning Invalid Key yaml: invalid YAML: ",
	} {
		assert.Contains(t, events[i], want)
	}

	_, err := m.Publish(t.Context())
	require.ErrorContains(t, err, "no app")
	assert.Equal(t, []string{
		`Warning ApplyFailed Key connection: apply Connection "app": no app`,
		`Warning ApplyFailed Key repository: skipped Repository "repo", because its connection "app" could not be applied`,
	}, recorded(recorder))
}
