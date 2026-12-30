package provision

import (
	"log/slog"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic/fake"
	clienttesting "k8s.io/client-go/testing"

	"github.com/grafana-community/grafana-sidecar/internal/config"
)

var (
	receivers  = schema.GroupVersionResource{Group: config.AlertingNotificationsGroup, Version: "v0alpha1", Resource: "receivers"}
	alertRules = schema.GroupVersionResource{Group: config.AlertingRulesGroup, Version: "v0alpha1", Resource: "alertrules"}
)

func alertingObject(gvr schema.GroupVersionResource, kind, name string, annotations map[string]string) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{Object: map[string]any{}}
	obj.SetGroupVersionKind(gvr.GroupVersion().WithKind(kind))
	obj.SetNamespace("org-2")
	obj.SetName(name)
	obj.SetAnnotations(annotations)

	return obj
}

func newAlerting(t *testing.T, client *fake.FakeDynamicClient) *Manifests {
	t.Helper()

	cfg, err := config.Parse([]byte(`provisioners: [{type: alerting, target: api, organization: {id: 2}, resources: [`+
		`{group: notifications.alerting.grafana.app, kind: Receiver},`+
		`{group: rules.alerting.grafana.app, kind: AlertRule}]}]`), "default")
	require.NoError(t, err)

	return NewManifests(&cfg.Provisioners[0], &fakeAPI{client: client}, &Registry{}, nil, slog.New(slog.DiscardHandler))
}

// newAlertingClient behaves like Grafana, which drops our labels and
// annotations, and changes the resource version and the UIDs of integrations with
// every update.
func newAlertingClient(t *testing.T, existing ...runtime.Object) *fake.FakeDynamicClient {
	t.Helper()

	client := fake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{receivers: "ReceiverList", alertRules: "AlertRuleList"}, existing...)
	version := 0

	client.PrependReactor("*", "*", func(action clienttesting.Action) (bool, runtime.Object, error) {
		// Updates are create actions, too.
		if write, ok := action.(clienttesting.CreateAction); ok {
			if obj, ok := write.GetObject().(*unstructured.Unstructured); ok {
				version++

				annotations := obj.GetAnnotations()
				delete(annotations, specChecksum)
				delete(annotations, secureVersion)
				obj.SetAnnotations(annotations)
				obj.SetLabels(nil)
				obj.SetResourceVersion(strconv.Itoa(version))

				if obj.GetKind() == "Receiver" {
					integration := map[string]any{"type": "webhook", "uid": "random-" + strconv.Itoa(version)}
					require.NoError(t, unstructured.SetNestedSlice(obj.Object, []any{integration}, "spec", "integrations"))
				}
			}
		}

		return false, nil, nil
	})

	return client
}

const alerting = `apiVersion: notifications.alerting.grafana.app/v0alpha1
kind: Receiver
metadata: {name: alerting-hook}
spec: {title: hook}
---
apiVersion: notifications.alerting.grafana.app/v0alpha1
kind: Receiver
metadata: {name: other-name}
spec: {title: other}
---
apiVersion: rules.alerting.grafana.app/v0alpha1
kind: AlertRule
metadata: {name: rule}
spec: {title: rule}
`

func TestAlertingObjects(t *testing.T) {
	t.Parallel()

	client := newAlertingClient(t,
		alertingObject(receivers, "Receiver", "alerting-ui", nil),
		alertingObject(receivers, "Receiver", "terraform", map[string]string{provenanceAnnotation: provenanceAPI}),
		alertingObject(alertRules, "AlertRule", "foreign", map[string]string{
			managerKindAnnotation: managerKind, managerIDAnnotation: "grafana-sidecar/other",
		}),
	)
	m := newAlerting(t, client)

	_, err := syncManifests(t, m, alerting)
	require.NoError(t, err)
	assert.Equal(t, []string{"create receivers", "create receivers", "create alertrules"}, changes(client))

	changed, err := syncManifests(t, m, alerting)
	require.NoError(t, err)
	assert.False(t, changed)
	assert.Empty(t, changes(client), "no update without a change")

	// Somebody else changes the rule.
	rules := client.Resource(alertRules).Namespace("org-2")
	rule, err := rules.Get(t.Context(), "rule", metav1.GetOptions{})
	require.NoError(t, err)
	require.NoError(t, unstructured.SetNestedField(rule.Object, "changed", "spec", "title"))
	_, err = rules.Update(t.Context(), rule, metav1.UpdateOptions{})
	require.NoError(t, err)
	changes(client)

	_, err = syncManifests(t, m, alerting)
	require.NoError(t, err)
	assert.Equal(t, []string{"update alertrules"}, changes(client))

	// A second replica updates everything once, and then both are content.
	replica := newAlerting(t, client)

	_, err = syncManifests(t, replica, alerting)
	require.NoError(t, err)
	assert.Len(t, changes(client), 3)

	for _, r := range []*Manifests{m, replica} {
		_, err = syncManifests(t, r, alerting)
		require.NoError(t, err)
		assert.Empty(t, changes(client))
	}

	// Deleting also works after a restart, but only for what is known to be ours.
	m = newAlerting(t, client)

	_, err = syncManifests(t, m)
	require.NoError(t, err)
	assert.Equal(t, []string{"delete alertrules", "delete receivers"}, changes(client))

	for _, name := range []string{"alerting-ui", "terraform", "other-name"} {
		_, err := client.Resource(receivers).Namespace("org-2").Get(t.Context(), name, metav1.GetOptions{})
		require.NoError(t, err, name)
	}

	_, err = rules.Get(t.Context(), "foreign", metav1.GetOptions{})
	require.NoError(t, err)
}
