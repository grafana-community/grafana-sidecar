package provision

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
)

const (
	managerKindAnnotation = grafanaPrefix + "managedBy"
	managerIDAnnotation   = grafanaPrefix + "managerId"
	// managerKind is the closest of the fixed set of managers that Grafana
	// knows. It rejects changes in the UI if an object has a manager.
	managerKind = "kubectl"
)

// selector returns the labels of the objects that belong to the provisioner.
func (m *Manifests) selector() labels.Selector {
	return labels.SelectorFromSet(labels.Set{managedByLabel: managedByValue, provisionerLabel: m.cfg.Name})
}

// owns decides whether an object may be deleted.
func (m *Manifests) owns(obj metav1.Object) bool {
	return m.selector().Matches(labels.Set(obj.GetLabels()))
}
