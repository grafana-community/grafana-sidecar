package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseDefaults(t *testing.T) {
	t.Parallel()

	cfg, err := Parse([]byte(`
provisioners:
  - type: repositories
  - type: dashboards
    fileMode: "0440"
  - type: datasources
`), "monitoring")
	require.NoError(t, err)

	require.Len(t, cfg.Provisioners, 3)

	// Grafana's own order, not the order in the file.
	ds, dash, repo := cfg.Provisioners[0], cfg.Provisioners[1], cfg.Provisioners[2]

	assert.Equal(t, "datasources", ds.Name)
	assert.Equal(t, "grafana_datasource", ds.LabelSelector)
	assert.Equal(t, []string{"monitoring"}, ds.Namespaces)
	assert.Equal(t, ResourceBoth, ds.Resource)
	assert.True(t, *ds.Reload.Enabled)
	assert.Equal(t, "/api/admin/provisioning/datasources/reload", ds.Reload.Path)

	mode, err := dash.Mode()
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o440), mode)

	assert.Equal(t, ResourceSecret, repo.Resource)
	assert.Equal(t, []GroupKind{
		{Group: "provisioning.grafana.app", Kind: "Connection"},
		{Group: "provisioning.grafana.app", Kind: "Repository"},
	}, repo.Resources)
	assert.False(t, repo.WritesFiles())

	assert.Equal(t, "http://localhost:3000", cfg.Grafana.URL)
	assert.Equal(t, time.Second, cfg.Sync.Debounce.Duration)
}

func TestParseErrors(t *testing.T) {
	t.Parallel()

	for name, tt := range map[string]struct{ yaml, want string }{
		"empty":              {``, "provisioners must not be empty"},
		"unknown field":      {`{provisioners: [{type: dashboards, lable: x}]}`, `unknown field`},
		"unknown type":       {`{provisioners: [{type: dashboard}]}`, `unknown type "dashboard"`},
		"duplicate name":     {`{provisioners: [{type: dashboards}, {type: dashboards, folder: /x}]}`, "used twice"},
		"duplicate folder":   {`{provisioners: [{type: dashboards}, {type: dashboards, name: b}]}`, "already used by"},
		"relative folder":    {`{provisioners: [{type: dashboards, folder: x}]}`, "absolute path"},
		"root folder":        {`{provisioners: [{type: dashboards, additionalFolders: [/]}]}`, "absolute path"},
		"bad selector":       {`{provisioners: [{type: dashboards, labelSelector: "a in"}]}`, "invalid labelSelector"},
		"bad mode":           {`{provisioners: [{type: dashboards, fileMode: "999"}]}`, "octal"},
		"bad method":         {`{provisioners: [{type: dashboards, method: WATCH}]}`, "unknown method"},
		"bad resource":       {`{provisioners: [{type: dashboards, resource: pods}]}`, "unknown resource"},
		"ALL and others":     {`{provisioners: [{type: dashboards, namespaces: [ALL, a]}]}`, "must not combine"},
		"empty namespace":    {`{provisioners: [{type: dashboards, namespaces: [""]}]}`, "empty name"},
		"bad resource name":  {`{provisioners: [{type: dashboards, names: [pod/a]}]}`, "invalid resource name"},
		"manifest folder":    {`{provisioners: [{type: repositories, folder: /x}]}`, "folder settings are not supported"},
		"files with prune":   {`{provisioners: [{type: dashboards, prune: true}]}`, "not supported for type dashboards"},
		"manifest resources": {`{provisioners: [{type: manifests}]}`, "resources must list"},
		"mode for the API":   {`{provisioners: [{type: repositories, fileMode: "0644"}]}`, "file settings"},
		"no notifiers":       {`{provisioners: [{type: notifiers}]}`, `unknown type "notifiers"`},
		"bad name":           {`{provisioners: [{type: dashboards, name: A_b}]}`, "invalid name"},
		"negative duration":  {`{sync: {debounce: -1s}, provisioners: [{type: dashboards}]}`, "sync.debounce must not be negative"},
		"negative resync":    {`{provisioners: [{type: repositories, resyncInterval: -1s}]}`, "resyncInterval must not be negative"},
		"fast polling":       {`{provisioners: [{type: dashboards, method: poll, pollInterval: 1ms}]}`, "at least 1s"},
		"reload path":        {`{provisioners: [{type: datasources, reload: {path: "http://x"}}]}`, "must start with /"},
		"half a resource":    {`{provisioners: [{type: manifests, resources: [{kind: Folder}]}]}`, "need a group and a kind"},
		"url":                {`{grafana: {url: "localhost:3000"}, provisioners: [{type: dashboards}]}`, "grafana.url"},
		"url credentials":    {`{grafana: {url: "http://a:b@c"}, provisioners: [{type: dashboards}]}`, "credentials"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			_, err := Parse([]byte(tt.yaml), "default")
			require.ErrorContains(t, err, tt.want)
		})
	}

	_, err := Parse([]byte(`{provisioners: [{type: dashboards}]}`), "")
	require.ErrorContains(t, err, "namespace of the pod is unknown")
}

func TestLoad(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "config.yaml")

	_, err := Load(path, "default")
	require.ErrorIs(t, err, os.ErrNotExist)

	require.NoError(t, os.WriteFile(path, []byte(`{provisioners: [{type: dashboards, resource: configmap}]}`), 0o600))

	cfg, err := Load(path, "default")
	require.NoError(t, err)
	assert.Equal(t, []Resource{ResourceConfigMap}, cfg.Provisioners[0].Resource.Kinds())
}

func TestParseName(t *testing.T) {
	t.Parallel()

	for in, want := range map[string]Name{
		"a":           {Name: "a"},
		"secret/a":    {Kind: ResourceSecret, Name: "a"},
		"n/secret/a":  {Namespace: "n", Kind: ResourceSecret, Name: "a"},
		"configmap/a": {Kind: ResourceConfigMap, Name: "a"},
	} {
		got, err := ParseName(in)
		require.NoError(t, err)
		assert.Equal(t, want, got)
	}

	for _, in := range []string{"", "secret/", "/secret/a", "a/b/c/d", "n/a"} {
		_, err := ParseName(in)
		require.Error(t, err, in)
	}
}
