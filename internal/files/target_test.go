package files

import (
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newTarget(t *testing.T, folders ...string) *Target {
	t.Helper()

	target, err := NewTarget("test", folders, 0o640, slog.New(slog.DiscardHandler))
	require.NoError(t, err)

	return target
}

func apply(t *testing.T, target *Target, content map[string]string) {
	t.Helper()

	desired := map[string]File{}
	for path, data := range content {
		desired[path] = Data([]byte(data))
	}

	require.NoError(t, target.Apply(desired, nil))
}

func TestApply(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	target := newTarget(t, dir)
	a, b := filepath.Join(dir, "a.json"), filepath.Join(dir, "x", "y", "b.json")
	foreign := filepath.Join(dir, "foreign.json")

	require.NoError(t, os.WriteFile(foreign, nil, 0o600))
	assert.True(t, target.Fresh())

	apply(t, target, map[string]string{a: "1", b: "2"})
	assert.True(t, target.ReloadPending())

	raw, err := os.ReadFile(b)
	require.NoError(t, err)
	assert.Equal(t, "2", string(raw))

	info, err := os.Stat(b)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o640), info.Mode())

	require.NoError(t, target.SetReloaded())
	apply(t, target, map[string]string{a: "1", b: "2"})
	assert.False(t, target.ReloadPending(), "unchanged files must not cause a reload")

	require.NoError(t, os.WriteFile(a, []byte("edited"), 0o600))
	apply(t, target, map[string]string{a: "1", b: "2"})
	assert.True(t, target.ReloadPending(), "files changed by others are repaired")

	apply(t, target, map[string]string{a: "1"})
	assert.NoDirExists(t, filepath.Join(dir, "x"), "empty folders are removed")
	assert.FileExists(t, foreign, "files of others are left alone")

	temporary, err := filepath.Glob(filepath.Join(dir, "*.tmp"))
	require.NoError(t, err)
	assert.Empty(t, temporary)
}

func TestApplyAfterRestart(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	a, b := filepath.Join(dir, "a"), filepath.Join(dir, "b")

	apply(t, newTarget(t, dir), map[string]string{a: "1", b: "2"})

	target := newTarget(t, dir)
	assert.False(t, target.Fresh())
	assert.True(t, target.ReloadPending(), "a reload that didn't happen is remembered")
	require.NoError(t, target.SetReloaded())

	target = newTarget(t, dir)
	apply(t, target, map[string]string{a: "1"})
	assert.NoFileExists(t, b, "a resource was deleted while the sidecar was not running")
	assert.True(t, target.ReloadPending())
}

func TestApplyKeep(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	target := newTarget(t, dir)
	a := filepath.Join(dir, "a")

	apply(t, target, map[string]string{a: "1"})
	require.NoError(t, target.Apply(nil, map[string]bool{a: true, filepath.Join(dir, "never"): true}))
	assert.FileExists(t, a)

	apply(t, target, nil)
	assert.NoFileExists(t, a, "a kept file is still owned")
}

func TestApplyPartialFailure(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	target := newTarget(t, dir)
	a := filepath.Join(dir, "a")

	err := target.Apply(map[string]File{a: Data([]byte("1")), filepath.Join(a, "b"): Data([]byte("2"))}, nil)

	var pathErr *PathError

	require.ErrorAs(t, err, &pathErr)
	assert.Len(t, pathErr.Errs, 1)
	assert.FileExists(t, a)
}

func TestSymlinkCanNotEscape(t *testing.T) {
	t.Parallel()

	dir, outside := t.TempDir(), t.TempDir()
	target := newTarget(t, dir)

	require.NoError(t, os.Symlink(outside, filepath.Join(dir, "link")))
	require.Error(t, target.Apply(map[string]File{filepath.Join(dir, "link", "a"): Data(nil)}, nil))
	assert.NoFileExists(t, filepath.Join(outside, "a"))
}

func TestResolve(t *testing.T) {
	t.Parallel()

	dir, extra := t.TempDir(), t.TempDir()
	target := newTarget(t, dir, extra)

	for name, tt := range map[string]struct{ dir, file, want string }{
		"default":           {"", "a.json", filepath.Join(dir, "a.json")},
		"relative":          {"Team A/x", "a.json", filepath.Join(dir, "Team A/x/a.json")},
		"absolute":          {dir + "/x/", "a.json", filepath.Join(dir, "x/a.json")},
		"additional folder": {extra, "a.json", filepath.Join(extra, "a.json")},
		"parent":            {"..", "a.json", ""},
		"hidden parent":     {"x/../../y", "a.json", ""},
		"other folder":      {"/etc", "a.json", ""},
		"similar prefix":    {dir + "x", "a.json", ""},
		"file is path":      {"", "x/a.json", ""},
		"file is parent":    {"", "..", ""},
		"no file":           {"", "", ""},
		"own state":         {"", ".grafana-sidecar-test", ""},
	} {
		got, err := target.Resolve(tt.dir, tt.file)
		if tt.want == "" {
			require.Error(t, err, name)
			continue
		}

		require.NoError(t, err, name)
		assert.Equal(t, tt.want, got, name)
	}
}

func TestNewTargetErrors(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	file := filepath.Join(dir, "file")
	require.NoError(t, os.WriteFile(file, nil, 0o600))

	_, err := NewTarget("test", []string{file}, 0o640, slog.New(slog.DiscardHandler))
	require.ErrorContains(t, err, "create folder")

	require.NoError(t, os.Mkdir(filepath.Join(dir, reservedPrefix+"-test"), 0o700))

	_, err = NewTarget("test", []string{dir}, 0o640, slog.New(slog.DiscardHandler))
	require.ErrorContains(t, err, "read state")
}

func TestBrokenState(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	a, b := filepath.Join(dir, "a"), filepath.Join(dir, "b")

	apply(t, newTarget(t, dir), map[string]string{a: "1", b: "2"})
	require.NoError(t, os.WriteFile(filepath.Join(dir, reservedPrefix+"-test"), []byte("{"), 0o600))

	target := newTarget(t, dir)
	assert.False(t, target.Fresh())
	apply(t, target, map[string]string{a: "1"})
	assert.FileExists(t, b, "it could belong to somebody else")

	// From now on, everything is known again.
	apply(t, newTarget(t, dir), nil)
	assert.NoFileExists(t, a)
}

func TestStateCanNotBeWritten(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	target := newTarget(t, dir)
	a := filepath.Join(dir, "a")
	tmp := filepath.Join(dir, reservedPrefix+"-test.tmp")

	// Something is in the way.
	require.NoError(t, os.Mkdir(tmp, 0o700))

	err := target.Apply(map[string]File{a: Data([]byte("1"))}, nil)
	require.ErrorContains(t, err, "write state")

	var pathErr *PathError

	require.NotErrorAs(t, err, &pathErr)
	assert.NoFileExists(t, a, "a file that nobody would remember")

	require.NoError(t, os.Remove(tmp))
	apply(t, target, map[string]string{a: "1"})
	assert.FileExists(t, a)
}

func TestApplyReadFailure(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	target := newTarget(t, dir)
	a, b := filepath.Join(dir, "a"), filepath.Join(dir, "b")

	apply(t, target, map[string]string{a: "1"})

	unreadable := errors.New("the API server is down")
	changed := Data([]byte("2"))
	changed.Read = func() ([]byte, error) { return nil, unreadable }

	err := target.Apply(map[string]File{a: changed, b: Data([]byte("b"))}, nil)
	require.ErrorIs(t, err, unreadable)
	require.ErrorContains(t, err, "write "+a)
	assert.FileExists(t, b, "other files are written")

	raw, err := os.ReadFile(a)
	require.NoError(t, err)
	assert.Equal(t, "1", string(raw))

	apply(t, target, nil)
	assert.NoFileExists(t, a, "it is still known")
}

func TestApplyRemoveFailure(t *testing.T) {
	t.Parallel()

	dir, extra := t.TempDir(), t.TempDir()
	target := newTarget(t, dir, extra)
	a, c := filepath.Join(dir, "a"), filepath.Join(extra, "c")

	apply(t, target, map[string]string{a: "1", c: "1"})

	// Somebody replaced the file by a folder with content.
	require.NoError(t, os.Remove(a))
	require.NoError(t, os.MkdirAll(filepath.Join(a, "x"), 0o700))

	target = newTarget(t, dir)

	var pathErr *PathError

	require.ErrorAs(t, target.Apply(nil, nil), &pathErr)
	assert.Contains(t, pathErr.Error(), "remove "+a)
	assert.FileExists(t, c, "the folder is not configured any more")

	// It is tried again.
	require.NoError(t, os.Remove(filepath.Join(a, "x")))
	apply(t, target, nil)
	assert.NoDirExists(t, a)
}

func TestApplyKeepsUsedFolders(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	target := newTarget(t, dir)
	mine, other := filepath.Join(dir, "x", "y", "a"), filepath.Join(dir, "x", "foreign")

	apply(t, target, map[string]string{mine: "1"})
	require.NoError(t, os.WriteFile(other, nil, 0o600))
	apply(t, target, nil)
	assert.NoDirExists(t, filepath.Join(dir, "x", "y"))
	assert.FileExists(t, other)
}

func TestApplyCreatesAdditionalFolders(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "other", "folder", "a.json")
	target := newTarget(t, filepath.Join(dir, "first"), filepath.Join(dir, "other", "folder"))

	assert.NoDirExists(t, filepath.Join(dir, "other"), "only if it is needed")
	apply(t, target, map[string]string{path: "1"})
	assert.FileExists(t, path)
}

func TestApplyOutside(t *testing.T) {
	t.Parallel()

	outside := filepath.Join(t.TempDir(), "a")

	require.ErrorIs(t, newTarget(t, t.TempDir()).Apply(map[string]File{outside: Data(nil)}, nil), ErrOutside)
	assert.NoFileExists(t, outside)
}
