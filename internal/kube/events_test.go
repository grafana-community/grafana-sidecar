package kube

import (
	"errors"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/grafana-community/grafana-sidecar/internal/config"
)

func TestEvents(t *testing.T) {
	t.Parallel()

	client := fake.NewClientset()
	events := NewEvents(t.Context(), &Client{Content: client})

	list := func() []corev1.Event {
		result, err := client.CoreV1().Events("team").List(t.Context(), metav1.ListOptions{})
		require.NoError(t, err)

		return result.Items
	}

	configMap := &Object{Kind: config.ResourceConfigMap, Namespace: "team", Name: "a", UID: "1", ResourceVersion: "2"}
	failure := errors.New("bad value hunter2")

	events.Failed(configMap, "a.json", ReasonInvalid, failure)
	eventually(t, func() bool { return len(list()) == 1 })

	event := list()[0]
	assert.Equal(t, corev1.ObjectReference{
		APIVersion: "v1", Kind: "ConfigMap", Namespace: "team", Name: "a", UID: "1", ResourceVersion: "2",
	}, event.InvolvedObject)
	assert.Equal(t, corev1.EventTypeWarning, event.Type)
	assert.Equal(t, "Invalid", event.Reason)
	assert.Equal(t, "Key a.json: bad value hunter2", event.Message)
	assert.Equal(t, "grafana-sidecar", event.Source.Component)

	// A repetition is only counted.
	events.Failed(configMap, "a.json", ReasonInvalid, failure)
	eventually(t, func() bool { return list()[0].Count == 2 })
	assert.Len(t, list(), 1)

	// None of these can be reported.
	events.Failed(nil, "a.json", ReasonInvalid, failure)
	events.Failed(configMap, "b.json", ReasonInvalid, ErrGone)
	(*Events)(nil).Failed(configMap, "b.json", ReasonInvalid, failure)

	// Errors can quote the content of a Secret.
	secret := &Object{Kind: config.ResourceSecret, Namespace: "team", Name: "s"}
	for reason := range withoutDetails {
		events.Failed(secret, "a.yaml", reason, failure)
	}

	eventually(t, func() bool { return len(list()) == 1+len(withoutDetails) })

	for _, event := range list() {
		if event.InvolvedObject.Kind == "Secret" {
			assert.NotContains(t, event.Message, "hunter2")
			assert.Contains(t, event.Message, "Key a.yaml: "+withoutDetails[Reason(event.Reason)]+", see the log")
		} else {
			assert.Equal(t, event.InvolvedObject.Name, configMap.Name)
		}
	}
}

func TestEventsShortenMessages(t *testing.T) {
	t.Parallel()

	client := fake.NewClientset()
	events := NewEvents(t.Context(), &Client{Content: client})

	events.Failed(&Object{Kind: config.ResourceConfigMap, Namespace: "team", Name: "a"},
		"a", ReasonInvalid, errors.New(strings.Repeat("ü", maxMessage)))

	eventually(t, func() bool {
		list, err := client.CoreV1().Events("team").List(t.Context(), metav1.ListOptions{})
		require.NoError(t, err)

		if len(list.Items) == 0 {
			return false
		}

		message := list.Items[0].Message
		assert.LessOrEqual(t, len(message), maxMessage)
		assert.True(t, utf8.ValidString(message))
		assert.True(t, strings.HasSuffix(message, "ü..."))

		return true
	})
}
