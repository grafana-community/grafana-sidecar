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
    target: files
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
	assert.Equal(t, 5*time.Minute, cfg.Downloads.RefreshInterval.Duration)
}

func TestParseErrors(t *testing.T) {
	t.Parallel()

	for name, tt := range map[string]struct{ yaml, want string }{
		"empty":              {``, "provisioners must not be empty"},
		"unknown field":      {`{provisioners: [{type: dashboards, lable: x}]}`, `unknown field`},
		"unknown type":       {`{provisioners: [{type: dashboard}]}`, `unknown type "dashboard"`},
		"duplicate name":     {`{provisioners: [{type: dashboards}, {type: dashboards, folder: /x}]}`, "used twice"},
		"duplicate folder":   {`{provisioners: [{type: dashboards, target: files}, {type: dashboards, target: files, name: b}]}`, "already used by"},
		"relative folder":    {`{provisioners: [{type: dashboards, target: files, folder: x}]}`, "absolute path"},
		"root folder":        {`{provisioners: [{type: dashboards, target: files, additionalFolders: [/]}]}`, "absolute path"},
		"bad selector":       {`{provisioners: [{type: dashboards, labelSelector: "a in"}]}`, "invalid labelSelector"},
		"bad mode":           {`{provisioners: [{type: dashboards, target: files, fileMode: "999"}]}`, "octal"},
		"bad method":         {`{provisioners: [{type: dashboards, method: WATCH}]}`, "unknown method"},
		"bad resource":       {`{provisioners: [{type: dashboards, resource: pods}]}`, "unknown resource"},
		"ALL and others":     {`{provisioners: [{type: dashboards, namespaces: [ALL, a]}]}`, "must not combine"},
		"empty namespace":    {`{provisioners: [{type: dashboards, namespaces: [""]}]}`, "empty name"},
		"bad resource name":  {`{provisioners: [{type: dashboards, names: [pod/a]}]}`, "invalid resource name"},
		"name of other kind": {`{provisioners: [{type: repositories, names: [configmap/a]}]}`, "excluded by resource secret"},
		"name elsewhere":     {`{provisioners: [{type: dashboards, names: [b/secret/a]}]}`, "not in one of the namespaces [default]"},
		"notification names": {
			`{provisioners: [{type: alerting, name: a-b, target: api}, {type: alerting, name: a, target: api}]}`,
			`name "a-b" must not start with "a-"`,
		},
		"manifest folder":    {`{provisioners: [{type: repositories, folder: /x}]}`, "folder settings are not supported"},
		"files with prune":   {`{provisioners: [{type: dashboards, target: files, prune: true}]}`, "not supported for type dashboards"},
		"manifest resources": {`{provisioners: [{type: manifests}]}`, "resources must list"},
		"unknown target":     {`{provisioners: [{type: dashboards, target: x}]}`, `target "x" is not supported`},
		"other target":       {`{provisioners: [{type: datasources, target: api}]}`, "not supported for type datasources"},
		"mode for the API":   {`{provisioners: [{type: dashboards, fileMode: "0644"}]}`, "file settings"},
		"files in an org":    {`{provisioners: [{type: alerting, organization: {id: 2}}]}`, "use the orgId in the files"},
		"bad org":            {`{provisioners: [{type: dashboards, organization: {id: -1}}]}`, "must be positive"},
		"nothing to do":      {`{provisioners: [{type: dashboards, resource: none}]}`, "needs a list of dashboards"},
		"other dashboards":   {`{provisioners: [{type: alerting, dashboards: [{}]}]}`, "not supported for type alerting"},
		"no notifiers":       {`{provisioners: [{type: notifiers}]}`, `unknown type "notifiers"`},
		"relative base":      {`{provisioners: [{type: dashboards, folderBase: x}]}`, "folderBase \"x\" must be an absolute path"},
		"base for files":     {`{provisioners: [{type: dashboards, target: files, folderBase: /x}]}`, "only supported for dashboards with target: api"},
		"base for manifests": {`{provisioners: [{type: repositories, folderBase: /x}]}`, "folder settings are not supported"},
		"bad name":           {`{provisioners: [{type: dashboards, name: A_b}]}`, "invalid name"},
		"negative duration":  {`{sync: {debounce: -1s}, provisioners: [{type: dashboards}]}`, "sync.debounce must not be negative"},
		"negative resync":    {`{provisioners: [{type: dashboards, resyncInterval: -1s}]}`, "resyncInterval must not be negative"},
		"fast polling":       {`{provisioners: [{type: dashboards, method: poll, pollInterval: 1ms}]}`, "at least 1s"},
		"reload path":        {`{provisioners: [{type: datasources, reload: {path: "http://x"}}]}`, "must start with /"},
		"half a resource":    {`{provisioners: [{type: manifests, resources: [{kind: Folder}]}]}`, "need a group and a kind"},
		"other resources":    {`{provisioners: [{type: dashboards, resources: [{group: a, kind: b}]}]}`, "resources are not supported"},
		"admin settings":     {`{provisioners: [{type: admin-password, names: [grafana]}]}`, "no settings except name"},
		"url":                {`{grafana: {url: "localhost:3000"}, provisioners: [{type: dashboards}]}`, "grafana.url"},
		"url credentials":    {`{grafana: {url: "http://a:b@c"}, provisioners: [{type: dashboards}]}`, "credentials"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			_, err := Parse([]byte(tt.yaml), "default")
			require.ErrorContains(t, err, tt.want)
		})
	}

	for name, tt := range map[string]struct{ yaml, want string }{
		"no source":     {`{path: a.json}`, "exactly one of"},
		"two sources":   {`{path: a.json, url: "http://a", grafanaCom: {id: 1, revision: 1}}`, "exactly one of"},
		"no revision":   {`{path: a.json, grafanaCom: {id: 1}}`, "an id and a revision"},
		"other headers": {`{path: a.json, grafanaCom: {id: 1, revision: 1}, headers: [{name: a}]}`, "together with url"},
		"extension":     {`{path: a, url: "http://a"}`, "must end in .json"},
		"header":        {`{path: a.json, url: "http://a", headers: [{name: "A: b"}]}`, "invalid header name"},
		"same path":     {`{path: a.json, url: "http://a"}, {path: ./a.json, url: "http://a"}`, "used twice"},
		"unknown field": {`{path: a.json, gnetId: 1}`, "unknown field"},
	} {
		t.Run("dashboard/"+name, func(t *testing.T) {
			t.Parallel()

			_, err := Parse([]byte(`{provisioners: [{type: dashboards, dashboards: [`+tt.yaml+`]}]}`), "default")
			require.ErrorContains(t, err, tt.want)
		})
	}

	_, err := Parse([]byte(`{provisioners: [{type: dashboards, resource: none, dashboards: [`+
		`{path: a.json, grafanaCom: {id: 1, revision: 2}}]}]}`), "")
	require.NoError(t, err)

	for _, valid := range []string{
		`{type: dashboards, namespaces: [ALL], names: [b/secret/a, a]}`,
		`{type: dashboards, namespaces: [a, b], names: [b/configmap/a]}`,
		// These don't share notification objects.
		`{type: alerting, target: api}, {type: alerting, name: alerting-b, target: api, organization: {id: 2}}`,
		`{type: alerting, target: api}, {type: alerting, name: alerting-b}, {type: dashboards, name: alerting-c}`,
		`{type: alerting, name: a, target: api}, {type: alerting, name: ab, target: api}`,
	} {
		_, err := Parse([]byte(`{provisioners: [`+valid+`]}`), "default")
		require.NoError(t, err, valid)
	}

	cfg, err := Parse([]byte(`{provisioners: [{type: dashboards}, {type: manifests, resources: [{group: a, kind: b}]}]}`), "default")
	require.NoError(t, err)
	assert.Equal(t, TypeManifests, cfg.Provisioners[0].Type, "they can contain the folders")

	cfg, err = Parse([]byte(`{provisioners: [{type: dashboards}]}`), "default")
	require.NoError(t, err)
	assert.Equal(t, TargetAPI, cfg.Provisioners[0].Target)
	assert.False(t, cfg.Provisioners[0].WritesFiles())
	assert.Equal(t, "grafana_dashboard", cfg.Provisioners[0].LabelSelector)
	assert.Empty(t, cfg.Provisioners[0].Folder)

	cfg, err = Parse([]byte(`{provisioners: [{type: alerting}, {type: alerting, name: api, target: api}]}`), "default")
	require.NoError(t, err)
	assert.True(t, cfg.Provisioners[0].WritesFiles())
	assert.False(t, cfg.Provisioners[1].WritesFiles())
	assert.Equal(t, "default", cfg.Provisioners[1].Organization.Namespace())
	assert.Equal(t, alertingResources, cfg.Provisioners[1].Resources)

	cfg, err = Parse([]byte(`{provisioners: [{type: datasources}, {type: admin-password}]}`), "default")
	require.NoError(t, err)
	assert.Equal(t, TypeAdminPassword, cfg.Provisioners[0].Type)
	assert.Equal(t, ResourceNone, cfg.Provisioners[0].Resource)
	assert.False(t, cfg.Provisioners[0].WritesFiles())

	_, err = Parse([]byte(`{provisioners: [{type: dashboards}]}`), "")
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
	assert.Empty(t, ResourceNone.Kinds())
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
