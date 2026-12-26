package kube

import (
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	metadatafake "k8s.io/client-go/metadata/fake"
	clienttesting "k8s.io/client-go/testing"

	"github.com/grafana-community/grafana-sidecar/internal/config"
)

func objectMeta(ns, name string, age time.Duration) metav1.ObjectMeta {
	return metav1.ObjectMeta{
		Namespace: ns, Name: name, Labels: map[string]string{"grafana_dashboard": "1"}, ResourceVersion: "1",
		CreationTimestamp: metav1.NewTime(time.Unix(1e9, 0).Add(-age)),
	}
}

func provisioner(t *testing.T, extra string) *config.Provisioner {
	t.Helper()

	cfg, err := config.Parse([]byte("provisioners: [{type: dashboards"+extra+"}]"), "a")
	require.NoError(t, err)

	return &cfg.Provisioners[0]
}

func names(objects []Object) []string {
	result := make([]string, 0, len(objects))
	for i := range objects {
		result = append(result, objects[i].String())
	}

	return result
}

// newClient returns a client for objects, of which the metadata API has no
// content.
func newClient(t *testing.T, objects ...runtime.Object) (*Client, *metadatafake.FakeMetadataClient) {
	t.Helper()

	scheme := metadatafake.NewTestScheme()
	require.NoError(t, metav1.AddMetaToScheme(scheme))

	partial := make([]runtime.Object, 0, len(objects))

	for _, object := range objects {
		switch o := object.(type) {
		case *corev1.ConfigMap:
			partial = append(partial, &metav1.PartialObjectMetadata{
				APIVersion: "v1", Kind: "ConfigMap", ObjectMeta: o.ObjectMeta,
			})
		case *corev1.Secret:
			partial = append(partial, &metav1.PartialObjectMetadata{
				APIVersion: "v1", Kind: "Secret", ObjectMeta: o.ObjectMeta,
			})
		}
	}

	meta := metadatafake.NewSimpleMetadataClient(scheme, partial...)

	return &Client{Content: fake.NewClientset(objects...), Metadata: meta}, meta
}

func eventually(t *testing.T, check func() bool) {
	t.Helper()
	require.Eventually(t, check, 5*time.Second, 5*time.Millisecond)
}

func TestSources(t *testing.T) {
	t.Parallel()

	for _, method := range []string{"watch", "poll"} {
		t.Run(method, func(t *testing.T) {
			t.Parallel()

			other := objectMeta("a", "unlabelled", 0)
			other.Labels = nil

			client, meta := newClient(t,
				&corev1.ConfigMap{ObjectMeta: objectMeta("a", "new", time.Hour), Data: map[string]string{"k": "v"}},
				&corev1.Secret{ObjectMeta: objectMeta("a", "old", 2*time.Hour), Data: map[string][]byte{"k": []byte("v")}},
				&corev1.ConfigMap{ObjectMeta: objectMeta("b", "elsewhere", 0)},
				&corev1.ConfigMap{ObjectMeta: other},
			)

			var changes atomic.Int32

			p := provisioner(t, ", method: "+method)
			p.PollInterval.Duration = 10 * time.Millisecond

			sources, err := NewSources(client, p, slog.New(slog.DiscardHandler), func() { changes.Add(1) }, func() {})
			require.NoError(t, err)
			assert.False(t, sources.HasSynced())

			go sources.Run(t.Context())

			eventually(t, sources.HasSynced)
			assert.Equal(t, []string{"a/secret/old", "a/configmap/new"}, names(sources.Objects()))

			old := sources.Objects()[0]

			for _, object := range sources.Objects() {
				content, err := object.Load(t.Context())
				require.NoError(t, err)

				data, err := content.Bytes("k")
				require.NoError(t, err)
				assert.Equal(t, "v", string(data))
			}

			before := changes.Load()

			require.NoError(t, client.Content.CoreV1().Secrets("a").Delete(t.Context(), "old", metav1.DeleteOptions{}))

			_, err = old.Load(t.Context())
			require.ErrorIs(t, err, ErrGone)

			require.NoError(t, meta.Resource(corev1.SchemeGroupVersion.WithResource("secrets")).Namespace("a").
				Delete(t.Context(), "old", metav1.DeleteOptions{}))
			eventually(t, func() bool { return changes.Load() > before && len(sources.Objects()) == 1 })
		})
	}
}

func TestSourcesByName(t *testing.T) {
	t.Parallel()

	client, meta := newClient(t,
		&corev1.ConfigMap{ObjectMeta: objectMeta("a", "x", 0)},
		&corev1.Secret{ObjectMeta: objectMeta("a", "x", 0)},
		&corev1.ConfigMap{ObjectMeta: objectMeta("a", "y", 0)},
	)

	p := provisioner(t, ", namespaces: [a, b], method: poll, names: [configmap/x, b/secret/x, missing]")

	sources, err := NewSources(client, p, slog.New(slog.DiscardHandler), func() {}, func() {})
	require.NoError(t, err)

	go sources.Run(t.Context())

	eventually(t, sources.HasSynced)
	assert.Equal(t, []string{"a/configmap/x"}, names(sources.Objects()))

	for _, action := range meta.Actions() {
		assert.Equal(t, "get", action.GetVerb(), "no permission to list is needed")
	}
}

func TestTargetsByNameUseFieldSelector(t *testing.T) {
	t.Parallel()

	name, err := config.ParseName("x")
	require.NoError(t, err)

	found := targets("", config.ResourceConfigMap, "label", []config.Name{name})
	require.Len(t, found, 1)

	opts := metav1.ListOptions{}
	found[0].apply(&opts)
	assert.Equal(t, metav1.ListOptions{FieldSelector: "metadata.name=x"}, opts)
}

func TestSourcesStayUnsyncedWithoutPermission(t *testing.T) {
	t.Parallel()

	for _, method := range []string{"watch", "poll"} {
		client, meta := newClient(t)
		forbidden := func(clienttesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "secrets"}, "", nil)
		}

		meta.PrependReactor("list", "secrets", forbidden)

		var failures atomic.Int32

		sources, err := NewSources(client, provisioner(t, ", method: "+method), slog.New(slog.DiscardHandler),
			func() {}, func() { failures.Add(1) })
		require.NoError(t, err)

		go sources.Run(t.Context())

		eventually(t, func() bool { return failures.Load() > 0 })
		assert.False(t, sources.HasSynced())
	}
}

func TestOverlappingNames(t *testing.T) {
	t.Parallel()

	client, _ := newClient(t, &corev1.ConfigMap{ObjectMeta: objectMeta("a", "x", 0)})

	sources, err := NewSources(client, provisioner(t, ", namespaces: [ALL], resource: configmap, names: [x, a/configmap/x]"),
		slog.New(slog.DiscardHandler), func() {}, func() {})
	require.NoError(t, err)
	require.Len(t, sources.sources, 2)

	go sources.Run(t.Context())

	eventually(t, sources.HasSynced)
	assert.Equal(t, []string{"a/configmap/x"}, names(sources.Objects()))
}

func TestInvalidName(t *testing.T) {
	t.Parallel()

	p := provisioner(t, "")
	p.Names = []string{"pod/x"}

	client, _ := newClient(t)

	_, err := NewSources(client, p, slog.New(slog.DiscardHandler), func() {}, func() {})
	require.Error(t, err)
}

func TestChangesAreNoticed(t *testing.T) {
	t.Parallel()

	resource := corev1.SchemeGroupVersion.WithResource("configmaps")

	for _, method := range []string{"watch", "poll"} {
		client, metadata := newClient(t, &corev1.ConfigMap{ObjectMeta: objectMeta("a", "x", 0)})

		var changes atomic.Int32

		p := provisioner(t, ", resource: configmap, method: "+method)
		p.PollInterval.Duration = 10 * time.Millisecond

		sources, err := NewSources(client, p, slog.New(slog.DiscardHandler), func() { changes.Add(1) }, func() {})
		require.NoError(t, err)

		go sources.Run(t.Context())

		eventually(t, sources.HasSynced)
		time.Sleep(50 * time.Millisecond)
		assert.EqualValues(t, 1, changes.Load(), method)

		update := func(version string) {
			changed := objectMeta("a", "x", 0)
			changed.ResourceVersion = version
			changed.Annotations = map[string]string{corev1.LastAppliedConfigAnnotation: "large", "a": "b"}
			partial := &metav1.PartialObjectMetadata{
				APIVersion: "v1", Kind: "ConfigMap",
				ObjectMeta: changed,
			}
			require.NoError(t, metadata.Tracker().Update(resource, partial, "a"))
		}

		update("2")
		eventually(t, func() bool { return changes.Load() == 2 && sources.Objects()[0].ResourceVersion == "2" })
		assert.Equal(t, "b", sources.Objects()[0].Annotations["a"])

		// The same version again, like after a new list.
		update("2")
		time.Sleep(50 * time.Millisecond)
		assert.EqualValues(t, 2, changes.Load(), method)
	}
}

func TestContent(t *testing.T) {
	t.Parallel()

	content := Content{Text: map[string]string{"b": "1", "d": "2"}, Binary: map[string][]byte{"a": {3}, "c": {4}}}
	assert.Equal(t, []string{"a", "b", "c", "d"}, content.Keys())

	data, err := content.Bytes("c")
	require.NoError(t, err)
	assert.Equal(t, []byte{4}, data)

	_, err = content.Bytes("e")
	require.ErrorIs(t, err, ErrGone)
}
