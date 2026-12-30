package provision

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/grafana-community/grafana-sidecar/internal/kube"
)

var errUnavailable = errors.New("the API server is unavailable")

// server counts requests for the content of its objects.
type server struct {
	content map[string]kube.Content
	err     error
	loads   int
}

func (s *server) object(name, version string) kube.Object {
	obj := object(name, nil)
	obj.ResourceVersion = version
	obj.Load = func(context.Context) (kube.Content, error) {
		s.loads++

		content, ok := s.content[name]

		switch {
		case s.err != nil:
			return kube.Content{}, s.err
		case !ok:
			return kube.Content{}, kube.ErrGone
		default:
			return content, nil
		}
	}

	return obj
}

func dashboard(uid, title string) kube.Content {
	return kube.Content{Text: map[string]string{"a.json": `{"uid":"` + uid + `","title":"` + title + `"}`}}
}

func TestDashboardsLoadsOnlyChanges(t *testing.T) {
	t.Parallel()

	client := newDashboardClient()
	d := newDashboards(t, client, nil)
	s := &server{content: map[string]kube.Content{"a": dashboard("a", "A"), "b": dashboard("b", "B")}}
	a, b := s.object("a", "1"), s.object("b", "1")

	require.True(t, syncDashboards(t, d, a, b))
	assert.Equal(t, 4, s.loads, "once to compare and once to send")

	s.loads = 0

	require.False(t, syncDashboards(t, d, a, b))
	assert.Zero(t, s.loads)

	// A dashboard that somebody deleted is restored without an event.
	require.NoError(t, client.Resource(dashboards).Namespace("default").Delete(t.Context(), "b", metav1.DeleteOptions{}))
	require.True(t, publishDashboards(t, d))
	assert.Equal(t, 1, s.loads)
	assert.Len(t, listNames(t, client, dashboards), 2)

	// After a restart, everything is compared, but nothing is sent.
	s.loads = 0
	d = newDashboards(t, client, nil)

	require.False(t, syncDashboards(t, d, a, b))
	assert.Equal(t, 2, s.loads)
}

func TestFailedLoadDeletesNothing(t *testing.T) {
	t.Parallel()

	client := newDashboardClient()
	s := &server{content: map[string]kube.Content{"a": dashboard("a", "A"), "b": dashboard("b", "B")}}
	d := newDashboards(t, client, nil)
	require.True(t, syncDashboards(t, d, s.object("a", "1"), s.object("b", "1")))

	s.err = errUnavailable

	for name, d := range map[string]*Dashboards{"running": d, "restarted": newDashboards(t, client, nil)} {
		err := d.Stage(t.Context(), []kube.Object{s.object("a", "2"), s.object("b", "1")})
		require.ErrorIs(t, err, errUnavailable, name)

		var partial *PartialError

		assert.NotErrorAs(t, err, &partial, name)
		assert.False(t, publishDashboards(t, d), name)
		assert.Len(t, listNames(t, client, dashboards), 2, name)
	}

	// It is really gone.
	s.err = nil
	delete(s.content, "a")

	require.True(t, syncDashboards(t, d, s.object("a", "3"), s.object("b", "1")))
	assert.NotContains(t, listNames(t, client, dashboards), "a")
}

func TestDashboardsChangeBetweenStageAndPublish(t *testing.T) {
	t.Parallel()

	client := newDashboardClient()
	d := newDashboards(t, client, nil)
	s := &server{content: map[string]kube.Content{"a": dashboard("a", "A")}}

	require.True(t, syncDashboards(t, d, s.object("a", "1")))
	require.NoError(t, d.Stage(t.Context(), []kube.Object{s.object("a", "2")}))
	require.NoError(t, client.Resource(dashboards).Namespace("default").Delete(t.Context(), "a", metav1.DeleteOptions{}))

	// Waiting for the event is enough.
	s.content["a"] = dashboard("a", "A2")

	assert.False(t, publishDashboards(t, d))

	delete(s.content, "a")
	assert.False(t, publishDashboards(t, d))

	s.content["a"] = dashboard("a", "A3")

	require.True(t, syncDashboards(t, d, s.object("a", "3")))
	assert.Equal(t, map[string]any{"title": "A3"}, listNames(t, client, dashboards)["a"].Object["spec"])
}

func TestDashboardsDuplicate(t *testing.T) {
	t.Parallel()

	client := newDashboardClient()
	d := newDashboards(t, client, nil)
	s := &server{content: map[string]kube.Content{"old": dashboard("x", "Old"), "new": dashboard("x", "New")}}
	older, newer := s.object("old", "1"), s.object("new", "1")

	require.True(t, syncDashboards(t, d, older, newer))
	assert.Equal(t, map[string]any{"title": "Old"}, listNames(t, client, dashboards)["x"].Object["spec"])

	require.True(t, syncDashboards(t, d, newer))
	assert.Equal(t, map[string]any{"title": "New"}, listNames(t, client, dashboards)["x"].Object["spec"])
}

func TestFilesLoadsOnlyChanges(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	f := newFiles(t, dir, &fakeReloader{}, nil)
	s := &server{content: map[string]kube.Content{"a": {Text: map[string]string{"a.json": "1", "b.json": "2"}}}}
	objects := []kube.Object{s.object("a", "1")}

	require.NoError(t, f.Stage(t.Context(), objects))
	assert.Equal(t, 2, s.loads, "once to compare and once to write")
	require.NoError(t, f.Stage(t.Context(), objects))
	assert.Equal(t, 2, s.loads)

	// A file that was changed on disk is repaired.
	require.NoError(t, os.WriteFile(filepath.Join(dir, "a.json"), nil, 0o600))
	require.NoError(t, f.Stage(t.Context(), objects))
	assertFile(t, "1", dir, "a.json")

	s.err = errUnavailable

	require.ErrorIs(t, f.Stage(t.Context(), []kube.Object{s.object("a", "2")}), errUnavailable)
	assertFile(t, "1", dir, "a.json")
	assertFile(t, "2", dir, "b.json")
}

func TestManifestsFailedLoadDeletesNothing(t *testing.T) {
	t.Parallel()

	m, client := newManifests(t)
	s := &server{content: map[string]kube.Content{"a": {Text: map[string]string{"a": repository("a", "A", "t")}}}}

	require.NoError(t, m.Stage(t.Context(), []kube.Object{s.object("a", "1")}))

	changed, err := m.Publish(t.Context())
	require.NoError(t, err)
	require.True(t, changed)

	s.err = errUnavailable
	restarted := NewManifests(m.cfg, &fakeAPI{client: client}, &Registry{}, nil, m.logger)

	for _, m := range []*Manifests{m, restarted} {
		require.ErrorIs(t, m.Stage(t.Context(), []kube.Object{s.object("a", "2")}), errUnavailable)

		_, err = m.Publish(t.Context())
		require.NoError(t, err)

		list, err := client.Resource(repositories).Namespace(m.namespace).List(t.Context(), metav1.ListOptions{})
		require.NoError(t, err)
		assert.Len(t, list.Items, 1)
	}
}

func TestFailedLoadWhilePublishing(t *testing.T) {
	t.Parallel()

	client := newDashboardClient()
	d := newDashboards(t, client, nil)
	broken := &server{content: map[string]kube.Content{"a": dashboard("a", "A")}}
	working := &server{content: map[string]kube.Content{"b": dashboard("b", "B")}}
	objects := []kube.Object{broken.object("a", "1"), working.object("b", "1")}

	require.NoError(t, d.Stage(t.Context(), objects))

	broken.err = errUnavailable

	changed, err := d.Publish(t.Context())
	require.ErrorIs(t, err, errUnavailable)
	require.ErrorContains(t, err, "dashboard a: ")
	assert.True(t, changed)
	assert.Contains(t, listNames(t, client, dashboards), "b", "others don't have to wait")

	broken.err = nil

	require.True(t, publishDashboards(t, d))
	assert.Len(t, listNames(t, client, dashboards), 2)

	// It is broken by now, but the event is still on its way.
	require.NoError(t, client.Resource(dashboards).Namespace("default").Delete(t.Context(), "a", metav1.DeleteOptions{}))

	broken.content["a"] = kube.Content{Text: map[string]string{"a.json": "{"}}

	assert.False(t, publishDashboards(t, d))
}

func TestFilesFailedLoadWhileWriting(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	f := newFiles(t, dir, &fakeReloader{}, nil)
	s := &server{content: map[string]kube.Content{"a": {Text: map[string]string{"a.json": "1"}}}}
	other := object("b", map[string]string{"b.json": "2"})

	require.NoError(t, f.Stage(t.Context(), []kube.Object{s.object("a", "1"), other}))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "a.json"), []byte("edited"), 0o600))
	require.NoError(t, os.Remove(filepath.Join(dir, "b.json")))

	s.err = errUnavailable

	// The content is cached, but the file has to be written again.
	err := f.Stage(t.Context(), []kube.Object{s.object("a", "1"), other})
	require.ErrorIs(t, err, errUnavailable)

	var partial *PartialError

	require.ErrorAs(t, err, &partial)
	assertFile(t, "2", dir, "b.json")
}
