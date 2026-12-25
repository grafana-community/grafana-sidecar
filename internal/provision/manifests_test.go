package provision

import (
	"context"
	"log/slog"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/metadata"
	clienttesting "k8s.io/client-go/testing"

	"github.com/grafana-community/grafana-sidecar/internal/config"
	"github.com/grafana-community/grafana-sidecar/internal/kube"
)

var (
	repositories = schema.GroupVersionResource{
		Group: "provisioning.grafana.app", Version: "v0alpha1", Resource: "repositories",
	}
	connections = schema.GroupVersionResource{
		Group: "provisioning.grafana.app", Version: "v0alpha1", Resource: "connections",
	}
)

type fakeAPI struct{ client *fake.FakeDynamicClient }

func (f *fakeAPI) PreferredVersion(context.Context, string) (string, error) { return "v0alpha1", nil }
func (f *fakeAPI) Dynamic() dynamic.Interface                               { return f.client }
func (f *fakeAPI) Metadata() metadata.Interface                             { return &fakeMetadata{client: f.client} }

// fakeMetadata lists the metadata of the objects of a dynamic client.
type fakeMetadata struct {
	metadata.Interface
	metadata.Getter

	client    dynamic.Interface
	resource  schema.GroupVersionResource
	namespace string
}

func (f *fakeMetadata) Resource(resource schema.GroupVersionResource) metadata.Getter {
	return &fakeMetadata{client: f.client, resource: resource}
}

func (f *fakeMetadata) Namespace(namespace string) metadata.ResourceInterface {
	return &fakeMetadata{client: f.client, resource: f.resource, namespace: namespace}
}

func (f *fakeMetadata) List(ctx context.Context, opts metav1.ListOptions) (*metav1.PartialObjectMetadataList, error) {
	list, err := f.client.Resource(f.resource).Namespace(f.namespace).List(ctx, opts)
	if err != nil {
		return nil, err
	}

	result := &metav1.PartialObjectMetadataList{}

	for i := range list.Items {
		item := &list.Items[i]
		result.Items = append(result.Items, metav1.PartialObjectMetadata{
			Name: item.GetName(), Namespace: item.GetNamespace(), UID: item.GetUID(), ResourceVersion: item.GetResourceVersion(),
			Labels: item.GetLabels(), Annotations: item.GetAnnotations(), DeletionTimestamp: item.GetDeletionTimestamp(),
		})
	}

	return result, nil
}

func (f *fakeAPI) ResourceName(_ context.Context, _, _, kind string) (string, error) {
	return map[string]string{
		"Repository": "repositories", "Connection": "connections", "Dashboard": "dashboards", "Folder": "folders",
		"Receiver": "receivers", "AlertRule": "alertrules",
	}[kind], nil
}

func newManifests(t *testing.T, existing ...runtime.Object) (*Manifests, *fake.FakeDynamicClient) {
	t.Helper()

	cfg, err := config.Parse([]byte("provisioners: [{type: repositories, organization: {id: 2}}]"), "default")
	require.NoError(t, err)

	client := fake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{
			repositories: "RepositoryList", connections: "ConnectionList",
		}, existing...)

	return NewManifests(&cfg.Provisioners[0], &fakeAPI{client}, slog.New(slog.DiscardHandler)), client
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

const connection = `apiVersion: provisioning.grafana.app/v0alpha1
kind: Connection
metadata: {name: app}
spec: {type: github}
secure: {privateKey: {create: x}}
`

func repositoryWithConnection(name string) string {
	return `apiVersion: provisioning.grafana.app/v0alpha1
kind: Repository
metadata: {name: ` + name + `}
spec: {title: x, connection: {name: app}}
`
}

// changes returns the writes in the order they were made.
func changes(client *fake.FakeDynamicClient) []string {
	var result []string

	for _, action := range client.Actions() {
		if verb := action.GetVerb(); verb != "get" && verb != "list" {
			result = append(result, verb+" "+action.GetResource().Resource)
		}
	}

	client.ClearActions()

	return result
}

func TestConnectionsAreAppliedFirstAndDeletedLast(t *testing.T) {
	t.Parallel()

	m, client := newManifests(t)

	// The repository comes first in the manifests.
	_, err := syncManifests(t, m, repositoryWithConnection("a"), connection)
	require.NoError(t, err)
	assert.Equal(t, []string{"create connections", "create repositories"}, changes(client))

	_, err = syncManifests(t, m)
	require.NoError(t, err)
	assert.Equal(t, []string{"delete repositories", "delete connections"}, changes(client))
}

func TestConnectionInUseIsKept(t *testing.T) {
	t.Parallel()

	foreign := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "provisioning.grafana.app/v0alpha1", "kind": "Repository",
		"metadata": map[string]any{"name": "ui", "namespace": "org-2"},
		"spec":     map[string]any{"connection": map[string]any{"name": "app"}},
	}}
	m, client := newManifests(t, foreign)

	_, err := syncManifests(t, m, connection)
	require.NoError(t, err)
	changes(client)

	_, err = syncManifests(t, m)
	require.NoError(t, err)
	assert.Empty(t, changes(client))

	// Grafana still needs the connection while it deletes the repository.
	terminating := foreign.DeepCopy()
	terminating.SetDeletionTimestamp(&metav1.Time{Time: time.Unix(1e9, 0)})

	_, err = client.Resource(repositories).Namespace("org-2").Update(t.Context(), terminating, metav1.UpdateOptions{})
	require.NoError(t, err)
	changes(client)

	_, err = syncManifests(t, m)
	require.ErrorContains(t, err, "waiting for the deletion of repository ui")
	assert.Empty(t, changes(client))

	require.NoError(t, client.Resource(repositories).Namespace("org-2").Delete(t.Context(), "ui", metav1.DeleteOptions{}))
	changes(client)

	_, err = syncManifests(t, m)
	require.NoError(t, err)
	assert.Equal(t, []string{"delete connections"}, changes(client))
}

func TestFailedConnection(t *testing.T) {
	t.Parallel()

	m, client := newManifests(t)

	_, err := syncManifests(t, m, repository("old", "x", "x"))
	require.NoError(t, err)
	changes(client)

	client.PrependReactor("create", "connections", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewBadRequest("invalid key")
	})

	_, err = syncManifests(t, m, connection, repositoryWithConnection("a"), repository("b", "x", "x"))
	require.ErrorContains(t, err, "invalid key")
	assert.Equal(t, []string{"create connections", "create repositories"}, changes(client),
		"only the independent repository is created and nothing is deleted")
	get(t, client, "b")
	get(t, client, "old")
}

func TestForbiddenConnections(t *testing.T) {
	t.Parallel()

	m, client := newManifests(t)
	client.PrependReactor("list", "connections", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(connections.GroupResource(), "", nil)
	})

	_, err := syncManifests(t, m, repository("a", "x", "x"))
	require.NoError(t, err, "not needed without connections")

	_, err = syncManifests(t, m, connection)
	require.ErrorContains(t, err, "forbidden")
}
