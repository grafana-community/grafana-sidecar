package provision

import (
	"context"
	"log/slog"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/dynamic/fake"
	clienttesting "k8s.io/client-go/testing"

	"github.com/grafana-community/grafana-sidecar/internal/config"
	"github.com/grafana-community/grafana-sidecar/internal/kube"
)

var repositories = schema.GroupVersionResource{
	Group: "provisioning.grafana.app", Version: "v0alpha1", Resource: "repositories",
}

type fakeAPI struct{ client *fake.FakeDynamicClient }

func (f *fakeAPI) PreferredVersion(context.Context, string) (string, error) { return "v0alpha1", nil }
func (f *fakeAPI) Dynamic() dynamic.Interface                               { return f.client }

func (f *fakeAPI) ResourceName(_ context.Context, _, _, kind string) (string, error) {
	if kind == "Repository" {
		return "repositories", nil
	}

	return "", nil
}

func newManifests(t *testing.T, existing ...runtime.Object) (*Manifests, *fake.FakeDynamicClient) {
	t.Helper()

	cfg, err := config.Parse([]byte("provisioners: [{type: repositories}]"), "default")
	require.NoError(t, err)

	client := fake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{repositories: "RepositoryList"}, existing...)

	return NewManifests(&cfg.Provisioners[0], "org-2", &fakeAPI{client}, slog.New(slog.DiscardHandler)), client
}

func repository(name, title, token string) string {
	return `apiVersion: provisioning.grafana.app/v0alpha1
kind: Repository
metadata: {name: ` + name + `, namespace: ignored, labels: {team: a}}
spec: {title: ` + title + `}
secure: {token: {create: ` + token + `}}
---
# only a comment
---
`
}

func syncManifests(t *testing.T, m *Manifests, content ...string) (bool, error) {
	t.Helper()

	data := map[string]string{}
	for i, c := range content {
		data[string(rune('a'+i))] = c
	}

	require.NoError(t, m.Stage(t.Context(), []kube.Object{object("cm", data)}))

	return m.Publish(t.Context())
}

func get(t *testing.T, client dynamic.Interface, name string) *unstructured.Unstructured {
	t.Helper()

	obj, err := client.Resource(repositories).Namespace("org-2").Get(t.Context(), name, metav1.GetOptions{})
	require.NoError(t, err)

	return obj
}

func lastUpdate(t *testing.T, client *fake.FakeDynamicClient) *unstructured.Unstructured {
	t.Helper()

	for _, action := range slices.Backward(client.Actions()) {
		if update, ok := action.(clienttesting.UpdateAction); ok && action.GetVerb() == "update" {
			obj, ok := update.GetObject().(*unstructured.Unstructured)
			require.True(t, ok)

			return obj
		}
	}

	t.Fatal("no update")

	return nil
}

func TestManifestsLifecycle(t *testing.T) {
	t.Parallel()

	m, client := newManifests(t)

	changed, err := syncManifests(t, m, repository("a", "one", "x")+repository("b", "one", "x"))
	require.NoError(t, err)
	assert.True(t, changed)

	created := get(t, client, "a")
	assert.Equal(t, "a", created.GetLabels()["team"])
	assert.Equal(t, "repositories", created.GetLabels()[provisionerLabel])
	assert.Contains(t, created.Object, "secure")

	// What Grafana adds has to survive an update.
	created.SetFinalizers([]string{"cleanup"})
	created.SetAnnotations(map[string]string{
		"grafana.app/createdBy": "me", secureChecksum: created.GetAnnotations()[secureChecksum],
		specChecksum: created.GetAnnotations()[specChecksum], "old": "x",
	})

	_, err = client.Resource(repositories).Namespace("org-2").Update(t.Context(), created, metav1.UpdateOptions{})
	require.NoError(t, err)

	changed, err = syncManifests(t, m, repository("a", "one", "x"), repository("b", "one", "x"))
	require.NoError(t, err)
	assert.False(t, changed)

	changed, err = syncManifests(t, m, repository("a", "two", "x"))
	require.NoError(t, err)
	assert.True(t, changed)

	update := lastUpdate(t, client)
	assert.NotContains(t, update.Object, "secure", "unchanged secrets are not sent again")
	assert.Equal(t, []string{"cleanup"}, update.GetFinalizers())
	assert.Equal(t, "me", update.GetAnnotations()["grafana.app/createdBy"])
	assert.NotContains(t, update.GetAnnotations(), "old")

	_, err = client.Resource(repositories).Namespace("org-2").Get(t.Context(), "b", metav1.GetOptions{})
	assert.True(t, apierrors.IsNotFound(err), "b has no manifest any more")

	_, err = syncManifests(t, m, repository("a", "two", "y"))
	require.NoError(t, err)
	assert.Contains(t, lastUpdate(t, client).Object, "secure")
}

func TestManifestsDoNotDeleteWhatTheyDoNotOwn(t *testing.T) {
	t.Parallel()

	foreign := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "provisioning.grafana.app/v0alpha1", "kind": "Repository",
		"metadata": map[string]any{
			"name": "ui", "namespace": "org-2",
			"labels": map[string]any{managedByLabel: managedByValue, provisionerLabel: "other"},
		},
	}}

	m, client := newManifests(t, foreign)

	_, err := syncManifests(t, m)
	require.NoError(t, err)
	get(t, client, "ui")
}

func TestManifestsInvalidManifestPreventsDeletion(t *testing.T) {
	t.Parallel()

	for name, invalid := range map[string]string{
		"syntax":     "a: [",
		"other kind": "{apiVersion: folder.grafana.app/v1, kind: Folder, metadata: {name: a}}",
		"no name":    "{apiVersion: provisioning.grafana.app/v0alpha1, kind: Repository}",
		"duplicate":  repository("b", "x", "x"),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			m, client := newManifests(t)

			_, err := syncManifests(t, m, repository("a", "one", "x"), repository("b", "one", "x"))
			require.NoError(t, err)

			_, err = syncManifests(t, m, repository("b", "one", "x"), invalid)
			require.NoError(t, err)
			get(t, client, "a")
		})
	}
}
