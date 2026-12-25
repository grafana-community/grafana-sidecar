package provision

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/grafana-community/grafana-sidecar/internal/config"
	"github.com/grafana-community/grafana-sidecar/internal/kube"
)

type fakeReloader struct {
	paths []string
	err   error
}

func (f *fakeReloader) Reload(_ context.Context, path string) error {
	f.paths = append(f.paths, path)
	return f.err
}

func newFiles(t *testing.T, dir string, reloader Reloader, change func(*config.Provisioner)) *Files {
	t.Helper()

	cfg, err := config.Parse([]byte("provisioners: [{type: dashboards, target: files, folder: "+dir+"}]"), "default")
	require.NoError(t, err)

	p := &cfg.Provisioners[0]
	if change != nil {
		change(p)
	}

	files, err := NewFiles(p, cfg.Downloads, reloader, slog.New(slog.DiscardHandler))
	require.NoError(t, err)

	return files
}

func object(name string, data map[string]string) kube.Object {
	return kube.Object{Kind: config.ResourceConfigMap, Namespace: "ns", Name: name, Text: data}
}

func assertFile(t *testing.T, want string, path ...string) {
	t.Helper()

	raw, err := os.ReadFile(filepath.Join(path...))
	require.NoError(t, err)
	assert.Equal(t, want, string(raw))
}

func publish(t *testing.T, f *Files) bool {
	t.Helper()

	changed, err := f.Publish(t.Context())
	require.NoError(t, err)

	return changed
}

func TestFilesReloadOnce(t *testing.T) {
	t.Parallel()

	dir, grafana := t.TempDir(), &fakeReloader{}
	files := newFiles(t, dir, grafana, nil)

	secret := kube.Object{
		Kind: config.ResourceSecret, Namespace: "ns", Name: "s", Binary: map[string][]byte{"s.json": {0, 1}},
		Annotations: map[string]string{config.DefaultFolderAnnotation: "Team"},
	}
	objects := []kube.Object{object("a", map[string]string{"a.json": "a", "b.json": "b"}), secret}

	require.NoError(t, files.Stage(t.Context(), objects))
	assertFile(t, "a", dir, "a.json")
	assertFile(t, "\x00\x01", dir, "Team", "s.json")
	assert.Empty(t, grafana.paths)

	assert.True(t, publish(t, files))
	assert.Equal(t, []string{"/api/admin/provisioning/dashboards/reload"}, grafana.paths)

	require.NoError(t, files.Stage(t.Context(), objects))
	assert.False(t, publish(t, files))
	assert.Len(t, grafana.paths, 1)
}

func TestFilesReloadIsRepeatedAfterFailure(t *testing.T) {
	t.Parallel()

	grafana := &fakeReloader{err: errors.New("down")}
	files := newFiles(t, t.TempDir(), grafana, nil)

	require.NoError(t, files.Stage(t.Context(), []kube.Object{object("a", map[string]string{"a": "a"})}))

	_, err := files.Publish(t.Context())
	require.Error(t, err)

	grafana.err = nil

	assert.True(t, publish(t, files))
	assert.False(t, publish(t, files))
}

func TestFilesInitialReload(t *testing.T) {
	t.Parallel()

	dir, grafana := t.TempDir(), &fakeReloader{}
	noInitial := func(p *config.Provisioner) { p.Reload.Initial = new(false) }

	files := newFiles(t, dir, grafana, noInitial)
	require.NoError(t, files.Stage(t.Context(), []kube.Object{object("a", map[string]string{"a": "1"})}))
	assert.False(t, publish(t, files))

	require.NoError(t, files.Stage(t.Context(), []kube.Object{object("a", map[string]string{"a": "2"})}))
	assert.True(t, publish(t, files))

	// The sidecar restarts, but Grafana doesn't.
	files = newFiles(t, dir, grafana, noInitial)
	require.NoError(t, files.Stage(t.Context(), []kube.Object{object("a", map[string]string{"a": "3"})}))
	assert.True(t, publish(t, files))
}

func TestFilesOnce(t *testing.T) {
	t.Parallel()

	dir, objects := t.TempDir(), []kube.Object{object("a", map[string]string{"a": "1"})}

	files := newFiles(t, dir, nil, nil)
	require.NoError(t, files.Stage(t.Context(), objects))
	assert.False(t, publish(t, files))

	// The regular container finds nothing to do.
	grafana := &fakeReloader{}
	files = newFiles(t, dir, grafana, nil)
	require.NoError(t, files.Stage(t.Context(), objects))
	assert.False(t, publish(t, files))
	assert.Empty(t, grafana.paths)
}

func TestFilesConflict(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	files := newFiles(t, dir, &fakeReloader{}, nil)
	older, newer := object("z", map[string]string{"a": "older"}), object("a", map[string]string{"a": "newer"})

	require.NoError(t, files.Stage(t.Context(), []kube.Object{older, newer}))
	assertFile(t, "older", dir, "a")

	require.NoError(t, files.Stage(t.Context(), []kube.Object{newer}))
	assertFile(t, "newer", dir, "a")
}

func TestFilesNames(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	files := newFiles(t, dir, &fakeReloader{}, func(p *config.Provisioner) {
		p.UniqueFilenames, p.FolderPerNamespace = true, true
	})

	obj := object("cm", map[string]string{"a.json": "1"})
	obj.Annotations = map[string]string{config.DefaultFolderAnnotation: "Team"}

	require.NoError(t, files.Stage(t.Context(), []kube.Object{obj}))
	assertFile(t, "1", dir, "ns", "Team", "namespace_ns.configmap_cm.a.json")
}

func TestFilesScript(t *testing.T) {
	t.Parallel()

	dir, out := t.TempDir(), filepath.Join(t.TempDir(), "out")
	script := filepath.Join(t.TempDir(), "script")
	require.NoError(t, os.WriteFile(script, []byte("echo x >> "+out+"; exit 1"), 0o600))

	grafana := &fakeReloader{err: errors.New("down")}
	files := newFiles(t, dir, grafana, func(p *config.Provisioner) { p.Script = script })

	require.NoError(t, files.Stage(t.Context(), []kube.Object{object("a", map[string]string{"a": "1"})}))

	_, err := files.Publish(t.Context())
	require.ErrorContains(t, err, "down")

	grafana.err = nil

	assert.True(t, publish(t, files))
	assertFile(t, "x\n", out)
}

func TestFilesDownload(t *testing.T) {
	t.Parallel()

	status := http.StatusOK
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, password, _ := r.BasicAuth()

		w.WriteHeader(status)
		_, _ = w.Write([]byte(user + password))
	}))
	t.Cleanup(server.Close)

	dir := t.TempDir()
	url := "http://user:secret@" + server.Listener.Addr().String() + "\n"
	objects := []kube.Object{
		object("a", map[string]string{"a.json.url": url, "b.json": "b"}),
		object("b", map[string]string{"empty.url": " "}),
	}

	files := newFiles(t, dir, &fakeReloader{}, nil)
	require.NoError(t, files.Stage(t.Context(), objects))
	assertFile(t, "usersecret", dir, "a.json")
	assert.Positive(t, files.Resync())
	assert.True(t, publish(t, files))

	// A restart loses the cache, but a failed download must not lose the file.
	status = http.StatusInternalServerError
	files = newFiles(t, dir, &fakeReloader{}, nil)

	err := files.Stage(t.Context(), objects)

	var partial *PartialError

	require.ErrorAs(t, err, &partial)
	require.ErrorContains(t, err, "500")
	assert.NotContains(t, err.Error(), "secret")
	assertFile(t, "usersecret", dir, "a.json")
	assert.False(t, publish(t, files))
}
