package provision

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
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
	"k8s.io/client-go/metadata"
	clienttesting "k8s.io/client-go/testing"

	"github.com/grafana-community/grafana-sidecar/internal/config"
	"github.com/grafana-community/grafana-sidecar/internal/grafana"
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

type fakeAPI struct {
	client *fake.FakeDynamicClient
	// err is returned instead of the version or name of a resource.
	err error
	// missing is a kind that Grafana doesn't serve.
	missing string
}

func (f *fakeAPI) PreferredVersion(context.Context, string) (string, error) { return "v0alpha1", f.err }
func (f *fakeAPI) MinRefreshInterval(context.Context) (string, error)       { return "5s", f.err }
func (f *fakeAPI) CheckTimeout(_ context.Context, err error) error          { return err }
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
	result.Continue = list.GetContinue()

	for i := range list.Items {
		item := &list.Items[i]
		result.Items = append(result.Items, metav1.PartialObjectMetadata{
			Name: item.GetName(), Generation: item.GetGeneration(), Namespace: item.GetNamespace(), UID: item.GetUID(), ResourceVersion: item.GetResourceVersion(),
			Labels: item.GetLabels(), Annotations: item.GetAnnotations(), DeletionTimestamp: item.GetDeletionTimestamp(),
		})
	}

	return result, nil
}

func (f *fakeAPI) ResourceName(_ context.Context, _, _, kind string) (string, error) {
	if f.err != nil || kind == f.missing {
		return "", f.err
	}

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

	return NewManifests(&cfg.Provisioners[0], &fakeAPI{client: client}, &Registry{}, nil, slog.New(slog.DiscardHandler)), client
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

	obj := object("cm", data)
	obj.UID, obj.ResourceVersion = "uid", strings.Join(content, "")

	require.NoError(t, m.Stage(t.Context(), []kube.Object{obj}))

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
		"grafana.app/createdBy": "me", secureVersion: created.GetAnnotations()[secureVersion],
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
	assert.Contains(t, update.Object, "secure", "the resource with the secrets has changed")

	// Somebody removes a mark.
	unmarked := get(t, client, "a")
	annotations := unmarked.GetAnnotations()
	delete(annotations, specChecksum)
	unmarked.SetAnnotations(annotations)

	_, err = client.Resource(repositories).Namespace("org-2").Update(t.Context(), unmarked, metav1.UpdateOptions{})
	require.NoError(t, err)

	changed, err = syncManifests(t, m, repository("a", "two", "x"))
	require.NoError(t, err)
	assert.True(t, changed)

	update = lastUpdate(t, client)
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

	m, client := newManifests(t)

	_, err := syncManifests(t, m, connection)
	require.NoError(t, err)
	changes(client)

	failOn(client, "delete", "connections", apierrors.NewInvalid(connectionKind, "app", nil))

	changed, err := syncManifests(t, m)
	require.NoError(t, err)
	assert.False(t, changed)
	assert.Equal(t, []string{"delete connections"}, changes(client))

	// Nobody uses it any more.
	client.ReactionChain = client.ReactionChain[1:]

	changed, err = m.Publish(t.Context())
	require.NoError(t, err)
	assert.True(t, changed)

	// Every other error is reported.
	_, err = syncManifests(t, m, connection)
	require.NoError(t, err)
	failOn(client, "delete", "connections", apierrors.NewInternalError(errors.New("refused")))

	_, err = syncManifests(t, m)
	require.ErrorContains(t, err, "refused")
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

func failOn(client *fake.FakeDynamicClient, verb, resource string, err error) {
	client.PrependReactor(verb, resource, func(clienttesting.Action) (bool, runtime.Object, error) { return true, nil, err })
}

func TestManifestsGrafanaErrors(t *testing.T) {
	t.Parallel()

	refused := apierrors.NewInternalError(errors.New("refused"))

	for name, tt := range map[string]struct {
		verb, resource string
		want           string
	}{
		"get":    {"get", "repositories", `apply Repository "a"`},
		"update": {"update", "repositories", `apply Repository "a"`},
		"list":   {"list", "repositories", "refused"},
		"delete": {"delete", "repositories", "gone: "},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			m, client := newManifests(t)
			_, err := syncManifests(t, m, repository("a", "one", "x"), repository("gone", "one", "x"), connection)
			require.NoError(t, err)

			failOn(client, tt.verb, tt.resource, refused)

			_, err = syncManifests(t, m, repository("a", "two", "x"))
			require.ErrorContains(t, err, tt.want)
			require.ErrorContains(t, err, "refused")

			// It works as soon as Grafana does.
			client.ReactionChain = client.ReactionChain[1:]

			_, err = m.Publish(t.Context())
			require.NoError(t, err)

			list, err := client.Resource(repositories).Namespace("org-2").List(t.Context(), metav1.ListOptions{})
			require.NoError(t, err)
			require.Len(t, list.Items, 1)
			assert.Equal(t, map[string]any{"title": "two"}, list.Items[0].Object["spec"])
		})
	}
}

func TestManifestsStopWhenGrafanaIsDown(t *testing.T) {
	t.Parallel()

	for _, down := range []error{grafana.ErrUnavailable, grafana.ErrUnauthorized, grafana.ErrTokenRejected} {
		m, client := newManifests(t)
		failOn(client, "get", "repositories", down)

		_, err := syncManifests(t, m, repository("a", "x", "x"), repository("b", "x", "x"))
		require.ErrorIs(t, err, down)
		assert.Len(t, client.Actions(), 1, "the second request would fail as well")
	}
}

func TestManifestsNotServed(t *testing.T) {
	t.Parallel()

	m, client := newManifests(t)
	api := &fakeAPI{client: client, missing: "Repository"}
	m.grafana = api

	_, err := syncManifests(t, m, repository("a", "x", "x"))
	require.ErrorContains(t, err, "this Grafana does not serve provisioning.grafana.app/v0alpha1, Kind=Repository")

	_, err = syncManifests(t, m)
	require.NoError(t, err, "there can't be anything to delete")

	api.err = errors.New("discovery failed")

	_, err = syncManifests(t, m, repository("a", "x", "x"))
	require.ErrorContains(t, err, "discovery failed")

	_, err = syncManifests(t, m)
	require.ErrorContains(t, err, "discovery failed")
}

func TestManifestsGzip(t *testing.T) {
	t.Parallel()

	m, client := newManifests(t)
	stage := func(data []byte) {
		obj := withContent(object("cm", nil), kube.Content{Binary: map[string][]byte{"a.yaml.gz": data}})
		require.NoError(t, m.Stage(t.Context(), []kube.Object{obj}))

		_, err := m.Publish(t.Context())
		require.NoError(t, err)
	}

	compressed := gzipped(t, repository("a", "x", "x"))
	stage(compressed)
	get(t, client, "a")
	stage(compressed[:20])
	get(t, client, "a")
	stage(gzipped(t, "# empty"))

	_, err := client.Resource(repositories).Namespace("org-2").Get(t.Context(), "a", metav1.GetOptions{})
	assert.True(t, apierrors.IsNotFound(err))
}

func TestManifestsTakeOver(t *testing.T) {
	t.Parallel()

	foreign := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "provisioning.grafana.app/v0alpha1", "kind": "Repository",
		"metadata": map[string]any{"name": "a", "namespace": "org-2"},
		"spec":     map[string]any{"title": "by hand"},
	}}
	m, client := newManifests(t, foreign)

	_, err := syncManifests(t, m, repository("a", "x", "x"))
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"title": "x"}, get(t, client, "a").Object["spec"])
	assert.Equal(t, "repositories", get(t, client, "a").GetLabels()[provisionerLabel])
}

func TestManifestsRemovedFields(t *testing.T) {
	t.Parallel()

	const (
		object = "apiVersion: provisioning.grafana.app/v0alpha1\nkind: Repository\n"
		plain  = object + "metadata: {name: a}\n"
	)

	m, client := newManifests(t)

	_, err := syncManifests(t, m, object+"metadata: {name: a, annotations: {grafana.app/folder: x}}\n"+
		"secure: {token: {create: x}, other: {create: x}}")
	require.NoError(t, err)

	// Grafana replaces the values and adds a secret of its own.
	stored := get(t, client, "a")
	stored.Object["secure"] = map[string]any{
		"token": map[string]any{"name": "1"}, "other": map[string]any{"name": "2"}, "webhookSecret": map[string]any{"name": "3"},
	}
	_, err = client.Resource(repositories).Namespace("org-2").Update(t.Context(), stored, metav1.UpdateOptions{})
	require.NoError(t, err)

	_, err = syncManifests(t, m, plain+"secure: {token: {create: x}}")
	require.NoError(t, err)

	update := lastUpdate(t, client)
	assert.Equal(t, map[string]any{
		"token": map[string]any{"create": "x"}, "other": map[string]any{"remove": true},
	}, update.Object["secure"])
	assert.NotContains(t, update.GetAnnotations(), folderAnnotation)

	stored = get(t, client, "a")
	stored.Object["secure"] = map[string]any{"token": map[string]any{"name": "1"}, "webhookSecret": map[string]any{"name": "3"}}
	_, err = client.Resource(repositories).Namespace("org-2").Update(t.Context(), stored, metav1.UpdateOptions{})
	require.NoError(t, err)

	_, err = syncManifests(t, m, plain)
	require.NoError(t, err)

	update = lastUpdate(t, client)
	assert.Equal(t, map[string]any{"token": map[string]any{"remove": true}}, update.Object["secure"])
	assert.NotContains(t, update.GetAnnotations(), secureFields)

	changed, err := syncManifests(t, m, plain)
	require.NoError(t, err)
	assert.False(t, changed)
}

func TestManifestsExportedObject(t *testing.T) {
	t.Parallel()

	m, client := newManifests(t)

	_, err := syncManifests(t, m, `apiVersion: provisioning.grafana.app/v0alpha1
kind: Repository
metadata: {name: a, uid: x, labels: {grafana.app/deprecatedInternalID: "7", team: a}, annotations: {grafana.app/createdBy: me, grafana.app/updatedBy: me, grafana.app/updatedTimestamp: now, grafana.app/folder: f}, resourceVersion: "5", generation: 2, creationTimestamp: "2026-01-01T00:00:00Z", managedFields: [{manager: x}]}
status: {x: y}
`)
	require.NoError(t, err)

	created := get(t, client, "a")
	assert.Empty(t, created.GetUID())
	assert.Empty(t, created.GetManagedFields())
	assert.Zero(t, created.GetGeneration())
	assert.NotContains(t, created.Object, "status")
	assert.NotContains(t, created.GetLabels(), "grafana.app/deprecatedInternalID")
	assert.Equal(t, "a", created.GetLabels()["team"])
	assert.Equal(t, "f", created.GetAnnotations()[folderAnnotation])

	for _, key := range serverAnnotations {
		assert.NotContains(t, created.GetAnnotations(), key)
	}
}

func TestPruneStopsWhenCredentialsAreRejected(t *testing.T) {
	t.Parallel()

	m, client := newManifests(t)
	_, err := syncManifests(t, m, repository("a", "x", "x"), repository("b", "x", "x"))
	require.NoError(t, err)
	changes(client)
	failOn(client, "delete", "repositories", grafana.ErrUnauthorized)

	_, err = syncManifests(t, m)
	require.ErrorIs(t, err, grafana.ErrUnauthorized)
	assert.Equal(t, []string{"delete repositories"}, changes(client), "Grafana would lock the user")

	client = newDashboardClient()
	d := newDashboards(t, client, nil)
	syncDashboards(t, d, object("a", map[string]string{"a.json": `{"title":"A"}`, "b.json": `{"title":"B"}`}))
	changes(client)
	failOn(client, "delete", "dashboards", grafana.ErrUnauthorized)

	require.NoError(t, d.Stage(t.Context(), nil))
	_, err = d.Publish(t.Context())
	require.ErrorIs(t, err, grafana.ErrUnauthorized)
	assert.Equal(t, []string{"delete dashboards"}, changes(client))
}

func TestManifestsDoNotRevealSecrets(t *testing.T) {
	t.Parallel()

	m, client := newManifests(t)
	obj := object("cm", map[string]string{"a": repository("a", "one", "hunter2")})
	obj.UID, obj.ResourceVersion = "uid", "7"

	require.NoError(t, m.Stage(t.Context(), []kube.Object{obj}))
	_, err := m.Publish(t.Context())
	require.NoError(t, err)

	created := get(t, client, "a").GetAnnotations()
	assert.Equal(t, "uid/7", created[secureVersion])

	// Other annotations must not depend on the secret either.
	m, client = newManifests(t)
	obj = object("cm", map[string]string{"a": repository("a", "one", "other")})
	obj.UID, obj.ResourceVersion = "uid", "7"

	require.NoError(t, m.Stage(t.Context(), []kube.Object{obj}))
	_, err = m.Publish(t.Context())
	require.NoError(t, err)
	assert.Equal(t, created, get(t, client, "a").GetAnnotations())
}

func TestObjectThatIsBeingDeleted(t *testing.T) {
	t.Parallel()

	m, client := newManifests(t)
	_, err := syncManifests(t, m, repository("a", "x", "x"))
	require.NoError(t, err)

	obj := get(t, client, "a")
	now := metav1.Now()
	obj.SetDeletionTimestamp(&now)
	_, err = client.Resource(repositories).Namespace("org-2").Update(t.Context(), obj, metav1.UpdateOptions{})
	require.NoError(t, err)

	_, err = syncManifests(t, m, repository("a", "x", "x"))
	require.ErrorIs(t, err, errDeleting, "it has to be tried again")

	require.NoError(t, client.Resource(repositories).Namespace("org-2").Delete(t.Context(), "a", metav1.DeleteOptions{}))

	changed, err := m.Publish(t.Context())
	require.NoError(t, err)
	assert.True(t, changed)
}
