package secretfile

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLookup(t *testing.T) {
	t.Setenv("SECRETFILE_TEST", "from env")

	path := filepath.Join(t.TempDir(), "secret")
	require.NoError(t, os.WriteFile(path, []byte("from file\n"), 0o600))

	got, err := Lookup(path, "SECRETFILE_TEST")
	require.NoError(t, err)
	assert.Equal(t, "from file", got)

	got, err = Lookup("", "SECRETFILE_TEST")
	require.NoError(t, err)
	assert.Equal(t, "from env", got)

	// A missing file must not silently turn into other credentials.
	got, err = Lookup(path+"x", "SECRETFILE_TEST")
	require.ErrorIs(t, err, os.ErrNotExist)
	assert.Empty(t, got)
}

func TestExpand(t *testing.T) {
	path := filepath.Join(t.TempDir(), "secret")
	require.NoError(t, os.WriteFile(path, []byte("s3cret\n"), 0o600))

	t.Setenv("SECRETFILE_TEST", "$__env{HOME}")
	t.Setenv("SECRETFILE_REFERENCE", "$__file{"+path+"}")
	t.Setenv("SECRETFILE_EMPTY", "")
	t.Setenv("HOSTNAME", "")

	hostname, err := os.Hostname()
	require.NoError(t, err)

	// The results are those of Grafana.
	for in, want := range map[string]string{
		"a $__file{" + path + "} b":    "a s3cret b",
		"$__env{SECRETFILE_TEST}":      "$__env{HOME}",
		"a${SECRETFILE_REFERENCE}b":    "as3cretb",
		"a${SECRETFILE_EMPTY}b":        "ab",
		"${HOSTNAME}":                  hostname,
		"$__other{x} $HOME ${} {HOME}": "$__other{x} $HOME ${} {HOME}",
	} {
		got, err := Expand(in)
		require.NoError(t, err)
		assert.Equal(t, want, got)
	}

	_, err = Expand("${SECRETFILE_MISSING} $__file{} $__file{/does/not/exist}")
	require.ErrorContains(t, err, "SECRETFILE_MISSING is not set")
	require.ErrorContains(t, err, "needs a path")
	require.ErrorIs(t, err, os.ErrNotExist)
}
