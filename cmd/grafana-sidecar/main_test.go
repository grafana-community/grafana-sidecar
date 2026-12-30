package main

import (
	"bytes"
	"flag"
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFlags(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer

	require.NoError(t, run([]string{"--version"}, &out))
	assert.Contains(t, out.String(), "dev")

	require.ErrorIs(t, run([]string{"-h"}, io.Discard), flag.ErrHelp)

	for want, args := range map[string][]string{
		"flag provided but not defined": {"--unknown"},
		`unexpected argument "once"`:    {"once"},
		"nothing to do yet":             nil,
	} {
		require.ErrorContains(t, run(args, io.Discard), want)
	}
}
