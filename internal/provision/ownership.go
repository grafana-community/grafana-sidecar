package provision

import (
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"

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

func (m *Manifests) namePrefix() string { return m.cfg.Name + "-" }

// selector returns the labels of the objects that belong to the provisioner.
func (m *Manifests) selector() labels.Selector {
	return labels.SelectorFromSet(labels.Set{managedByLabel: managedByValue, provisionerLabel: m.cfg.Name})
}

// owns decides whether an object may be deleted.
func (m *Manifests) owns(kind schema.GroupKind, obj *unstructured.Unstructured) bool {
	annotations := obj.GetAnnotations()

	switch ownershipOf(kind) {
	case ownedByManager:
		return annotations[managerKindAnnotation] == managerKind && annotations[managerIDAnnotation] == m.managerID()
	case ownedByName:
		return annotations[provenanceAnnotation] == provenanceAPI && strings.HasPrefix(obj.GetName(), m.namePrefix())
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
	checksums       [2]string
	resourceVersion string
}

func objectKey(obj *unstructured.Unstructured) string {
	return obj.GroupVersionKind().GroupKind().String() + "/" + obj.GetName()
}

func checksums(desired *unstructured.Unstructured) [2]string {
	annotations := desired.GetAnnotations()
	return [2]string{annotations[specChecksum], annotations[secureChecksum]}
}

// remember records the result of a create or update request.
func (m *Manifests) remember(desired, result *unstructured.Unstructured) {
	if ownershipOf(desired.GroupVersionKind().GroupKind()) != ownedByLabel {
		m.applied[objectKey(desired)] = applied{checksums(desired), result.GetResourceVersion()}
	}
}

// unchanged reports whether existing needs no update. For kinds without
// checksums, this also notices changes by others.
func (m *Manifests) unchanged(existing, desired *unstructured.Unstructured) bool {
	if ownershipOf(desired.GroupVersionKind().GroupKind()) == ownedByLabel {
		return upToDate(existing, desired)
	}

	return m.applied[objectKey(desired)] == applied{checksums(desired), existing.GetResourceVersion()}
}
