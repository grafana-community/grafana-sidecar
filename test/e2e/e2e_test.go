package e2e

import (
	"bytes"
	"compress/gzip"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"net/http"
	"strings"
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

	folders       = "/apis/folder.grafana.app/v1/namespaces/default/folders/"
	gitSync       = "/apis/provisioning.grafana.app/v0alpha1/namespaces/default/"
	notifications = "/apis/notifications.alerting.grafana.app/v1beta1/namespaces/default/"
	alertRule     = "/apis/rules.alerting.grafana.app/v1beta1/namespaces/default/alertrules/e2e-rule"
)

func configMap(name, label, key, content string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		Name: name, Labels: map[string]string{label: "1"},
		Data: map[string]string{key: content},
	}
}

// compressed gzips the content of a ConfigMap.
func compressed(t *testing.T, cm *corev1.ConfigMap) *corev1.ConfigMap {
	t.Helper()

	cm.BinaryData = map[string][]byte{}

	for key, content := range cm.Data {
		var out bytes.Buffer

		writer := gzip.NewWriter(&out)
		_, err := writer.Write([]byte(content))
		require.NoError(t, err)
		require.NoError(t, writer.Close())

		cm.BinaryData[key+".gz"] = out.Bytes()
	}

	cm.Data = nil

	return cm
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

func (p *pod) deleteConfigMap(t *testing.T, name string) {
	t.Helper()
	require.NoError(t, p.client.CoreV1().ConfigMaps(namespace).Delete(t.Context(), name, metav1.DeleteOptions{}))
}

// createObjects creates everything that exists before the sidecar starts.
func createObjects(t *testing.T, client kubernetes.Interface) {
	t.Helper()

	inFolder := configMap("api", "grafana_dashboard", "api.json", dashboard("api"))
	inFolder.Annotations = map[string]string{"k8s-sidecar-target-directory": "Team/Sub"}

	// Made for k8s-sidecar, with things that only file provisioning accepts.
	compat := configMap("compat", "grafana_dashboard", "compat.json",
		`{"uid": "compat", "title": "Compat", "schemaVersion": 41, "refresh": "2s"}`+"\n}\n")
	compat.Annotations = map[string]string{"k8s-sidecar-target-directory": "/tmp/dashboards/Security"}

	for _, cm := range []*corev1.ConfigMap{
		inFolder,
		compat,
		configMap("v2", "grafana_dashboard", "v2.json", readFile(t, "dashboard-v2.json")),
		// Old dashboards don't match the schema of the API.
		configMap("old", "grafana_dashboard", "old.json", `{"uid": "old", "title": "Old", "schemaVersion": 16,
			"panels": [{"id": 1, "type": "graph", "title": "Panel", "datasource": null}]}`),
		configMap("name", "grafana_dashboard", "name.json", `{"uid": "name", "title": "Name", "schemaVersion": 41,
			"panels": [{"id": 1, "type": "timeseries", "title": "Panel", "datasource": "E2E"}]}`),
		compressed(t, configMap("gz", "grafana_dashboard", "gz.json", dashboard("gz"))),
		configMap("file", "grafana_dashboard_file", "file.json", dashboard("file")),
		configMap("org", "grafana_dashboard_org", "org.json", dashboard("org")),
		configMap("contact-point", "grafana_alert", "contact-point.yaml", readFile(t, "contact-point.yaml")),
		configMap("folder", "grafana_manifest", "folder.yaml",
			"{apiVersion: folder.grafana.app/v1, kind: Folder, metadata: {name: e2e}, spec: {title: E2E}}"),
	} {
		createConfigMap(t, client, cm)
	}

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)

	privateKey := base64.StdEncoding.EncodeToString(pem.EncodeToMemory(
		&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))

	for _, s := range []*corev1.Secret{
		secret("datasource", "grafana_datasource", "datasource.yaml", readFile(t, "datasource.yaml")),
		secret("alerting", "grafana_alert_api", "alerting.yaml", readFile(t, "alerting.yaml")),
		secret("git-sync", "grafana_repository", "git-sync.yaml",
			strings.ReplaceAll(readFile(t, "git-sync.yaml"), "PRIVATE_KEY", privateKey)),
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

func (p *pod) eventuallyGone(t *testing.T, path string) {
	t.Helper()
	require.Eventually(t, func() bool {
		status, _ := p.grafana(t, path)
		return status == http.StatusNotFound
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
// most time. The cases use different objects, but the last one restarts the
// sidecar.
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

	t.Run("dashboards", func(t *testing.T) {
		p.eventually(t, "/api/dashboards/uid/api", `"folderTitle":"Sub"`)
		p.eventually(t, "/api/dashboards/uid/old")
		p.eventually(t, "/api/dashboards/uid/compat", `"folderTitle":"Security"`, `"refresh":"5s"`)
		p.eventually(t, "/api/dashboards/uid/gz")
		p.eventually(t, "/api/dashboards/uid/name", `"datasource":"E2E"`)
		p.eventually(t, "/apis/dashboard.grafana.app/v2/namespaces/default/dashboards/v2", `"title":"V2"`)
		p.eventually(t, "/api/dashboards/uid/download", `"title":"Downloaded"`, `"uid":"e2e"`)

		_, body := request(t, http.MethodPost, p.grafanaURL+"/api/dashboards/db",
			`{"overwrite": true, "dashboard": {"uid": "api", "title": "x"}}`)
		assert.Contains(t, body, "Cannot save provisioned dashboard")

		p.deleteConfigMap(t, "api")
		p.eventuallyGone(t, "/api/dashboards/uid/api")
	})

	t.Run("events", func(t *testing.T) {
		createConfigMap(t, p.client, configMap("broken", "grafana_dashboard", "broken.json", "{"))
		// The sidecar accepts it, but Grafana doesn't.
		createConfigMap(t, p.client, configMap("rejected", "grafana_dashboard", "rejected.json", dashboard("not/valid")))

		for name, reason := range map[string]string{"broken": "Invalid", "rejected": "ApplyFailed"} {
			require.EventuallyWithT(t, func(c *assert.CollectT) {
				cm, err := p.client.CoreV1().ConfigMaps(namespace).Get(t.Context(), name, metav1.GetOptions{})
				require.NoError(c, err)

				// This is how kubectl describe finds them.
				events, err := p.client.CoreV1().Events(namespace).List(t.Context(),
					metav1.ListOptions{FieldSelector: "involvedObject.uid=" + string(cm.UID)})
				require.NoError(c, err)
				require.NotEmpty(c, events.Items)
				assert.Equal(c, reason, events.Items[0].Reason)
				assert.Contains(c, events.Items[0].Message, "Key "+name+".json: ")
			}, timeout, tick, name)

			p.deleteConfigMap(t, name)
		}
	})

	t.Run("organization", func(t *testing.T) {
		// Until now, Grafana refused the dashboards for it.
		status, body := request(t, http.MethodPost, p.grafanaURL+"/api/orgs", `{"name": "Second"}`)
		require.Equal(t, http.StatusOK, status, body)
		require.Contains(t, body, `"orgId":2`)

		p.eventually(t, "/apis/dashboard.grafana.app/v1/namespaces/org-2/dashboards/org", `"title":"Title of org"`)
		p.eventuallyGone(t, "/api/dashboards/uid/org")
	})

	t.Run("manifests", func(t *testing.T) {
		p.eventually(t, folders+"e2e")
		p.deleteConfigMap(t, "folder")
		p.eventuallyGone(t, folders+"e2e")
	})

	t.Run("admin password", func(t *testing.T) {
		// The password was right so far. Only the metrics are polled, because
		// Grafana locks the user after a few wrong passwords.
		p.eventuallyReloads(t, "admin-password", 0)

		login := func(password string) int {
			status, _ := request(t, http.MethodPost, p.grafanaURL+"/login", fmt.Sprintf(`{"user": "admin", "password": %q}`, password))
			return status
		}

		for i, password := range []string{"changed", "secret"} {
			require.NoError(t, p.sidecar.CopyToContainer(t.Context(), []byte(password+"\n"), adminPasswordPath, 0o644))
			p.eventuallyReloads(t, "admin-password", i+1)
			require.Equal(t, http.StatusOK, login(password))
		}

		require.Equal(t, http.StatusUnauthorized, login("changed"))
	})

	t.Run("Git Sync", func(t *testing.T) {
		p.eventually(t, gitSync+"connections/e2e")
		p.eventually(t, gitSync+"repositories/e2e")

		// Somebody creates another repository with the same connection.
		status, body := request(t, http.MethodPost, p.grafanaURL+gitSync+"repositories", readFile(t, "repository.json"))
		require.Equal(t, http.StatusCreated, status, body)

		require.NoError(t, p.client.CoreV1().Secrets(namespace).Delete(t.Context(), "git-sync", metav1.DeleteOptions{}))
		p.eventuallyGone(t, gitSync+"repositories/e2e")
		time.Sleep(3 * time.Second)
		p.eventually(t, gitSync+"connections/e2e")

		status, body = request(t, http.MethodDelete, p.grafanaURL+gitSync+"repositories/other", "")
		require.Equal(t, http.StatusOK, status, body)
		p.eventuallyGone(t, gitSync+"connections/e2e")
	})

	t.Run("alerting objects", func(t *testing.T) {
		objects := []string{
			alertRule,
			notifications + "routingtrees/alerting-api-tree",
			notifications + "receivers/alerting-api-receiver",
			notifications + "timeintervals/alerting-api-weekend",
			notifications + "templategroups/alerting-api-template",
			notifications + "inhibitionrules/alerting-api-inhibition",
		}
		for _, path := range objects {
			p.eventually(t, path)
		}

		// Several syncs later, it is still the first version.
		time.Sleep(4 * time.Second)
		p.eventually(t, alertRule, `"resourceVersion":"1"`)

		// What is deleted while the sidecar is down has to go as well.
		stop := 10 * time.Second
		require.NoError(t, p.sidecar.Stop(t.Context(), &stop))
		require.NoError(t, p.client.CoreV1().Secrets(namespace).Delete(t.Context(), "alerting", metav1.DeleteOptions{}))
		require.NoError(t, p.sidecar.Start(t.Context()))

		for _, path := range objects {
			p.eventuallyGone(t, path)
		}

		p.eventually(t, "/api/v1/provisioning/contact-points", `"name":"e2e"`)
	})
}
