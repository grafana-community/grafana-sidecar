package provision

import (
	"context"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"

	"github.com/grafana-community/grafana-sidecar/internal/config"
)

const (
	managerKindAnnotation = grafanaPrefix + "managedBy"
	managerIDAnnotation   = grafanaPrefix + "managerId"
	// managerKind is the closest of the fixed set of managers that Grafana
	// knows. It rejects changes in the UI if an object has a manager.
	managerKind = "kubectl"

	// provenanceAnnotation is what alerting used before managers.
	provenanceAnnotation = "grafana.com/provenance"
	provenanceAPI        = "api"
)

// ownership is how a provisioner recognizes the objects it created. Alerting
// stores most kinds in its own database, which has no place for our labels.
type ownership int

const (
	// ownedByLabel works for all kinds that keep labels and annotations.
	ownedByLabel ownership = iota
	// ownedByManager is for alert rules, which only keep the manager.
	ownedByManager
	// ownedByName is for the notification kinds. They only keep the provenance,
	// which is the same for all tools, so the name has to start with the name of
	// the provisioner.
	ownedByName
)

func ownershipOf(kind schema.GroupKind) ownership {
	switch {
	case kind.Group == config.AlertingNotificationsGroup:
		return ownedByName
	case kind.Group == config.AlertingRulesGroup && kind.Kind != config.KindRuleSequence:
		return ownedByManager
	default:
		return ownedByLabel
	}
}

func (m *Manifests) managerID() string { return managedByValue + "/" + m.cfg.Name }

// selector returns the labels of the objects that belong to the provisioner.
func (m *Manifests) selector() labels.Selector {
	return labels.SelectorFromSet(labels.Set{managedByLabel: managedByValue, provisionerLabel: m.cfg.Name})
}

// owns decides whether an object may be deleted.
func (m *Manifests) owns(kind schema.GroupKind, obj metav1.Object) bool {
	annotations := obj.GetAnnotations()

	switch ownershipOf(kind) {
	case ownedByManager:
		return annotations[managerKindAnnotation] == managerKind && annotations[managerIDAnnotation] == m.managerID()
	case ownedByName:
		return annotations[provenanceAnnotation] == provenanceAPI && strings.HasPrefix(obj.GetName(), m.cfg.NamePrefix())
	case ownedByLabel:
	}

	return m.selector().Matches(labels.Set(obj.GetLabels()))
}

// mark adds the annotations that owns looks for.
func (m *Manifests) mark(kind schema.GroupKind, annotations map[string]string) {
	switch ownershipOf(kind) {
	case ownedByManager:
		annotations[managerKindAnnotation] = managerKind
		annotations[managerIDAnnotation] = m.managerID()
	case ownedByName:
		annotations[provenanceAnnotation] = provenanceAPI
	case ownedByLabel:
	}
}

// applied is what is known about an object whose kind doesn't keep checksums.
// It is lost in a restart, so the first sync updates these objects once.
type applied struct {
	checksums [2]string
	// content is what Grafana made of the object. The resource version is of no
	// use, because the sidecar of another replica also updates the object once.
	content string
}

// contentOf returns a checksum of what others could change.
func contentOf(obj *unstructured.Unstructured) string {
	annotations := obj.GetAnnotations()

	// Grafana gives the integrations of a receiver new UIDs with every update,
	// unless the manifest has them.
	obj = obj.DeepCopy()
	integrations, _, _ := unstructured.NestedFieldNoCopy(obj.Object, "spec", "integrations") //nolint:errcheck // Other kinds have none.

	if list, ok := integrations.([]any); ok {
		for _, integration := range list {
			if i, ok := integration.(map[string]any); ok {
				delete(i, "uid")
			}
		}
	}

	// Everything in a manifest can be encoded, and so can what Grafana sent.
	sum, _ := checksum([]any{ //nolint:errcheck // See above.
		obj.Object["spec"], annotations[folderAnnotation], annotations[provenanceAnnotation],
		annotations[managerKindAnnotation], annotations[managerIDAnnotation],
	})

	return sum
}

func objectKey(obj *unstructured.Unstructured) string {
	return obj.GroupVersionKind().GroupKind().String() + "/" + obj.GetName()
}

func checksums(desired *unstructured.Unstructured) [2]string {
	annotations := desired.GetAnnotations()
	return [2]string{annotations[specChecksum], annotations[secureVersion]}
}

// remember records the result of a create or update request. It reads the object
// again, because the response can differ from what Grafana returns later.
func (m *Manifests) remember(
	ctx context.Context, client dynamic.ResourceInterface, desired, updated *unstructured.Unstructured,
) {
	if ownershipOf(desired.GroupVersionKind().GroupKind()) == ownedByLabel {
		if m.versions != nil {
			m.versions[desired.GetName()] = versionOf(updated)
		}

		return
	}

	delete(m.applied, objectKey(desired))

	result, err := client.Get(ctx, desired.GetName(), metav1.GetOptions{})
	if err != nil {
		m.logger.Debug("Object will be updated again, because it could not be read", "name", desired.GetName(), "error", err)
		return
	}

	m.applied[objectKey(desired)] = applied{checksums(desired), contentOf(result)}
}

// unchanged reports whether existing needs no update. For kinds without
// checksums, this also notices changes by others.
func (m *Manifests) unchanged(existing, desired *unstructured.Unstructured) bool {
	if ownershipOf(desired.GroupVersionKind().GroupKind()) == ownedByLabel {
		return upToDate(existing, desired) &&
			(!m.edited(existing, desired.GetAnnotations()[folderAnnotation]) || m.reverted(existing))
	}

	return m.applied[objectKey(desired)] == applied{checksums(desired), contentOf(existing)}
}

// version identifies the content of an object that keeps checksums. Others can
// change the content without the checksum, but not without the generation.
type version struct {
	checksum   string
	generation int64
	// content is a checksum of what Grafana returned. It is only known after a
	// change by others was reverted.
	content string
}

func versionOf(obj metav1.Object) version {
	return version{checksum: obj.GetAnnotations()[specChecksum], generation: obj.GetGeneration()}
}

// edited reports whether somebody else may have changed an object that has the
// right checksum. folder is where it belongs.
func (m *Manifests) edited(obj metav1.Object, folder string) bool {
	if m.versions == nil {
		return false
	}

	current := versionOf(obj)

	last, ok := m.versions[obj.GetName()]
	if !ok || last.checksum != current.checksum {
		// It is from before a restart, or the sidecar of another replica was faster.
		m.versions[obj.GetName()] = current
		last = current
	}

	return last.generation != current.generation || obj.GetAnnotations()[folderAnnotation] != folder
}

// reverted reports whether the content of an edited object is right again. The
// sidecars of several replicas would otherwise react to each other forever,
// because every update increases the generation.
func (m *Manifests) reverted(obj *unstructured.Unstructured) bool {
	last := m.versions[obj.GetName()]
	if last.content == "" || last.content != contentOf(obj) {
		return false
	}

	last.generation = obj.GetGeneration()
	m.versions[obj.GetName()] = last

	return true
}

// rememberContent lets reverted recognize the content of an object that was just
// updated.
func (m *Manifests) rememberContent(ctx context.Context, client dynamic.ResourceInterface, name string) {
	last := m.versions[name]

	// Not from the response to the update, which can differ from this.
	obj, err := client.Get(ctx, name, metav1.GetOptions{})
	if err != nil || obj.GetGeneration() != last.generation {
		m.logger.Debug("The content of an object is not known", "name", name, "error", err)
		return
	}

	last.content = contentOf(obj)
	m.versions[name] = last
}
