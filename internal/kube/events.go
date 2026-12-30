package kube

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes/scheme"
	typedcorev1 "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/tools/record"

	"github.com/grafana-community/grafana-sidecar/internal/config"
)

// Reason says in an Event why something in a resource is not in Grafana.
type Reason string

const (
	ReasonInvalid        Reason = "Invalid"
	ReasonDuplicate      Reason = "Duplicate"
	ReasonDownloadFailed Reason = "DownloadFailed"
	ReasonWriteFailed    Reason = "WriteFailed"
	ReasonApplyFailed    Reason = "ApplyFailed"
)

// withoutDetails describes a Reason for Secrets.
var withoutDetails = map[Reason]string{
	ReasonInvalid:        "the content or its target is invalid",
	ReasonDuplicate:      "another resource provides the same",
	ReasonDownloadFailed: "the download failed",
	ReasonWriteFailed:    "the file could not be written",
	ReasonApplyFailed:    "it could not be applied to Grafana",
}

// maxMessage is the limit of the Kubernetes API.
const maxMessage = 1024

// Events reports failures as Events of the affected ConfigMap or Secret. A nil
// Events does nothing.
type Events struct {
	Recorder record.EventRecorder
}

// NewEvents creates an Events that sends in the background until ctx is done.
// The recorder of client-go counts repeated events and limits how many it sends
// for the same object.
func NewEvents(ctx context.Context, client *Client) *Events {
	broadcaster := record.NewBroadcaster(record.WithContext(ctx))
	// An empty namespace stands for that of the event.
	broadcaster.StartRecordingToSink(&typedcorev1.EventSinkImpl{Interface: client.Content.CoreV1().Events("")})

	return &Events{Recorder: broadcaster.NewRecorder(scheme.Scheme, corev1.EventSource{Component: userAgent})}
}

// Failed reports that a key of an object can't be used. obj is nil for
// everything that comes from the configuration.
func (e *Events) Failed(obj *Object, key string, reason Reason, err error) {
	// Nobody can look at the events of a deleted object.
	if e == nil || obj == nil || errors.Is(err, ErrGone) {
		return
	}

	ref := &corev1.ObjectReference{
		APIVersion: "v1", Kind: "ConfigMap",
		Namespace: obj.Namespace, Name: obj.Name, UID: obj.UID, ResourceVersion: obj.ResourceVersion,
	}
	details := err.Error()

	if obj.Kind == config.ResourceSecret {
		ref.Kind = "Secret"
		// More people can read events than Secrets, and errors can quote the content.
		details = cmp.Or(withoutDetails[reason], string(reason)) + ", see the log of grafana-sidecar for details"
	}

	message := fmt.Sprintf("Key %s: %s", key, details)
	if len(message) > maxMessage {
		message = strings.ToValidUTF8(message[:maxMessage-3], "") + "..."
	}

	e.Recorder.Event(ref, corev1.EventTypeWarning, string(reason), message)
}
