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
