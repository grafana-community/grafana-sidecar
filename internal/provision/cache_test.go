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
	restarted := NewManifests(m.cfg, &fakeAPI{client: client}, m.logger)

	for _, m := range []*Manifests{m, restarted} {
		require.ErrorIs(t, m.Stage(t.Context(), []kube.Object{s.object("a", "2")}), errUnavailable)

		_, err = m.Publish(t.Context())
		require.NoError(t, err)

		list, err := client.Resource(repositories).Namespace(m.namespace).List(t.Context(), metav1.ListOptions{})
		require.NoError(t, err)
		assert.Len(t, list.Items, 1)
	}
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
