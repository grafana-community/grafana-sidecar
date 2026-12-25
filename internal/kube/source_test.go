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
	clienttesting "k8s.io/client-go/testing"

	"github.com/grafana-community/grafana-sidecar/internal/config"
)

func meta(ns, name string, age time.Duration) metav1.ObjectMeta {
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

func eventually(t *testing.T, check func() bool) {
	t.Helper()
	require.Eventually(t, check, 5*time.Second, 5*time.Millisecond)
}

func TestSources(t *testing.T) {
	t.Parallel()

	for _, method := range []string{"watch", "poll"} {
		t.Run(method, func(t *testing.T) {
			t.Parallel()

			other := meta("a", "unlabelled", 0)
			other.Labels = nil

			client := fake.NewClientset(
				&corev1.ConfigMap{ObjectMeta: meta("a", "new", time.Hour), Data: map[string]string{"k": "v"}},
				&corev1.Secret{ObjectMeta: meta("a", "old", 2*time.Hour), Data: map[string][]byte{"k": []byte("v")}},
				&corev1.ConfigMap{ObjectMeta: meta("b", "elsewhere", 0)},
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
			assert.Equal(t, "v", string(sources.Objects()[0].Binary["k"]))
			assert.Equal(t, "v", sources.Objects()[1].Text["k"])

			before := changes.Load()

			require.NoError(t, client.CoreV1().Secrets("a").Delete(t.Context(), "old", metav1.DeleteOptions{}))
			eventually(t, func() bool { return changes.Load() > before && len(sources.Objects()) == 1 })
		})
	}
}

func TestSourcesByName(t *testing.T) {
	t.Parallel()

	client := fake.NewClientset(
		&corev1.ConfigMap{ObjectMeta: meta("a", "x", 0)},
		&corev1.Secret{ObjectMeta: meta("a", "x", 0)},
		&corev1.ConfigMap{ObjectMeta: meta("a", "y", 0)},
	)

	p := provisioner(t, ", method: poll, names: [configmap/x, b/secret/x, missing]")

	sources, err := NewSources(client, p, slog.New(slog.DiscardHandler), func() {}, func() {})
	require.NoError(t, err)

	go sources.Run(t.Context())

	eventually(t, sources.HasSynced)
	assert.Equal(t, []string{"a/configmap/x"}, names(sources.Objects()))

	for _, action := range client.Actions() {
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
		client := fake.NewClientset()
		forbidden := func(clienttesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "secrets"}, "", nil)
		}

		client.PrependReactor("list", "secrets", forbidden)

		var failures atomic.Int32

		sources, err := NewSources(client, provisioner(t, ", method: "+method), slog.New(slog.DiscardHandler),
			func() {}, func() { failures.Add(1) })
		require.NoError(t, err)

		go sources.Run(t.Context())

		eventually(t, func() bool { return failures.Load() > 0 })
		assert.False(t, sources.HasSynced())
	}
}
