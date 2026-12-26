package kube

import (
	"encoding/pem"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
)

func writeKubeconfig(t *testing.T, server, extra string) {
	t.Helper()

	path := filepath.Join(t.TempDir(), "kubeconfig")
	content := fmt.Sprintf(`{apiVersion: v1, kind: Config, current-context: x,
		contexts: [{name: x, context: {cluster: x}}], clusters: [{name: x, cluster: {server: %q%s}}]}`, server, extra)
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	t.Setenv("KUBECONFIG", path)
}

// TestClient uses the real client, because the fake ones have neither pages nor
// permissions for a single verb.
func TestClient(t *testing.T) {
	var status atomic.Int32

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		isList := strings.HasSuffix(r.URL.Path, "/configmaps")
		if isList != strings.Contains(r.Header.Get("Accept"), "PartialObjectMetadataList") {
			t.Errorf("unexpected Accept header %q for %s", r.Header.Get("Accept"), r.URL)
		}

		if code := int(status.Load()); code != 0 && !isList {
			w.WriteHeader(code)
			_, _ = fmt.Fprintf(w, `{"kind": "Status", "apiVersion": "v1", "status": "Failure", "code": %d}`, code)

			return
		}

		switch {
		case !isList:
			_, _ = w.Write([]byte(`{"kind": "ConfigMap", "apiVersion": "v1", "data": {"k": "v"}}`))
		case r.URL.Query().Get("continue") == "":
			_, _ = w.Write([]byte(`{"kind": "PartialObjectMetadataList", "apiVersion": "meta.k8s.io/v1",
				"metadata": {"continue": "next"}, "items": [{"metadata": {"name": "a", "namespace": "a"}}]}`))
		default:
			_, _ = w.Write([]byte(`{"kind": "PartialObjectMetadataList", "apiVersion": "meta.k8s.io/v1",
				"items": [{"metadata": {"name": "b", "namespace": "a"}}]}`))
		}
	}))
	t.Cleanup(server.Close)

	ca := filepath.Join(t.TempDir(), "ca.crt")
	require.NoError(t, os.WriteFile(ca,
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0o600))
	writeKubeconfig(t, server.URL, fmt.Sprintf(", certificate-authority: %q", ca))

	// client-go refuses a CA together with insecureSkipVerify.
	for _, insecure := range []bool{false, true} {
		status.Store(0)

		client, err := NewClient(insecure)
		require.NoError(t, err)

		sources, err := NewSources(client, provisioner(t, ", method: poll, resource: configmap"),
			slog.New(slog.DiscardHandler), func() {}, func() {})
		require.NoError(t, err)

		go sources.Run(t.Context())

		eventually(t, sources.HasSynced)

		objects := sources.Objects()
		require.Equal(t, []string{"a/configmap/a", "a/configmap/b"}, names(objects), "all pages are read")

		content, err := objects[1].Load(t.Context())
		require.NoError(t, err)
		assert.Equal(t, map[string]string{"k": "v"}, content.Text)

		// Being denied is not the same as being gone.
		status.Store(http.StatusForbidden)

		_, err = objects[1].Load(t.Context())
		require.NotErrorIs(t, err, ErrGone)
		require.True(t, apierrors.IsForbidden(err))
		require.ErrorContains(t, err, "a/configmap/b")

		status.Store(http.StatusNotFound)

		_, err = objects[1].Load(t.Context())
		require.ErrorIs(t, err, ErrGone)
	}
}

func TestClientWithoutConfiguration(t *testing.T) {
	t.Setenv("KUBECONFIG", filepath.Join(t.TempDir(), "missing"))
	t.Setenv("KUBERNETES_SERVICE_HOST", "")

	_, err := NewClient(false)
	require.ErrorContains(t, err, "load Kubernetes client configuration")

	writeKubeconfig(t, "https://localhost", ", certificate-authority: /does/not/exist")

	_, err = NewClient(false)
	require.Error(t, err)
}

func TestPollByNameWithoutPermission(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"kind": "Status", "apiVersion": "v1", "status": "Failure", "code": 403}`))
	}))
	t.Cleanup(server.Close)
	writeKubeconfig(t, server.URL, "")

	client, err := NewClient(false)
	require.NoError(t, err)

	var failures atomic.Int32

	sources, err := NewSources(client, provisioner(t, ", method: poll, resource: configmap, names: [x]"),
		slog.New(slog.DiscardHandler), func() {}, func() { failures.Add(1) })
	require.NoError(t, err)

	go sources.Run(t.Context())

	require.Eventually(t, func() bool { return failures.Load() > 1 }, 5*time.Second, 10*time.Millisecond, "it is tried again")
	assert.False(t, sources.HasSynced(), "the object may exist")
}

func TestPodNamespace(t *testing.T) {
	t.Setenv("POD_NAMESPACE", "monitoring")
	assert.Equal(t, "monitoring", PodNamespace())

	t.Setenv("POD_NAMESPACE", "")
	assert.Empty(t, PodNamespace(), "this is not a pod")
}
