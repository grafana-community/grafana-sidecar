package e2e

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

const (
	timeout = time.Minute
	tick    = 250 * time.Millisecond
)

func configMap(name, label, key, content string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		Name: name, Labels: map[string]string{label: "1"},
		Data: map[string]string{key: content},
	}
}

func secret(name, label, key, content string) *corev1.Secret {
	return &corev1.Secret{
		Name: name, Labels: map[string]string{label: "1"},
		StringData: map[string]string{key: content},
	}
}

func dashboard(uid string) string {
	return fmt.Sprintf(`{"uid": %q, "title": %q, "schemaVersion": 41}`, uid, "Title of "+uid)
}

func createConfigMap(t *testing.T, client kubernetes.Interface, cm *corev1.ConfigMap) {
	t.Helper()

	_, err := client.CoreV1().ConfigMaps(namespace).Create(t.Context(), cm, metav1.CreateOptions{})
	require.NoError(t, err)
}

// createObjects creates everything that exists before the sidecar starts.
func createObjects(t *testing.T, client kubernetes.Interface) {
	t.Helper()

	for _, cm := range []*corev1.ConfigMap{
		configMap("file", "grafana_dashboard_file", "file.json", dashboard("file")),
		configMap("contact-point", "grafana_alert", "contact-point.yaml", readFile(t, "contact-point.yaml")),
	} {
		createConfigMap(t, client, cm)
	}

	for _, s := range []*corev1.Secret{
		secret("datasource", "grafana_datasource", "datasource.yaml", readFile(t, "datasource.yaml")),
	} {
		_, err := client.CoreV1().Secrets(namespace).Create(t.Context(), s, metav1.CreateOptions{})
		require.NoError(t, err)
	}
}

// eventually waits until Grafana answers with all of the strings.
func (p *pod) eventually(t *testing.T, path string, want ...string) {
	t.Helper()
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		status, body := p.grafana(t, path)
		if assert.Equal(c, http.StatusOK, status, body) {
			for _, s := range want {
				assert.Contains(c, body, s)
			}
		}
	}, timeout, tick, path)
}

func (p *pod) eventuallyReloads(t *testing.T, provisioner string, count int) {
	t.Helper()

	want := fmt.Sprintf(`publishes_total{provisioner=%q,result="success"} %d`+"\n", provisioner, count)

	require.EventuallyWithT(t, func(c *assert.CollectT) {
		_, body := request(t, http.MethodGet, p.sidecarURL+"/metrics", "")
		assert.Contains(c, body, want)
	}, timeout, tick)
}

// TestSidecar has one environment for all cases, because starting it takes the
// most time. The cases use different objects.
func TestSidecar(t *testing.T) {
	p := startPod(t)

	t.Run("files", func(t *testing.T) {
		p.eventually(t, "/api/datasources/uid/e2e")
		p.eventually(t, "/api/v1/provisioning/contact-points", `"name":"e2e"`)
		p.eventually(t, "/api/dashboards/uid/file")
		p.eventually(t, "/api/dashboards/uid/between")
		p.eventuallyReloads(t, "dashboard-files", 1)

		// Nothing changed since the init container wrote these.
		p.eventuallyReloads(t, "datasources", 0)
		p.eventuallyReloads(t, "alerting", 0)
	})

	t.Run("burst of files needs one reload", func(t *testing.T) {
		for i := range 30 {
			name := fmt.Sprintf("burst-%d", i)
			createConfigMap(t, p.client, configMap(name, "grafana_dashboard_file", name+".json", dashboard(name)))
		}

		p.eventually(t, "/api/dashboards/uid/burst-29")
		time.Sleep(2 * time.Second)
		p.eventuallyReloads(t, "dashboard-files", 2)
	})
}
