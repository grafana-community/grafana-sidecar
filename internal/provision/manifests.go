package provision

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/dynamic"
	"sigs.k8s.io/yaml"

	"github.com/grafana-community/grafana-sidecar/internal/config"
	"github.com/grafana-community/grafana-sidecar/internal/grafana"
	"github.com/grafana-community/grafana-sidecar/internal/kube"
)

const (
	managedByLabel   = "app.kubernetes.io/managed-by"
	managedByValue   = "grafana-sidecar"
	provisionerLabel = "grafana-sidecar/provisioner"

	specChecksum   = "grafana-sidecar/spec-checksum"
	secureChecksum = "grafana-sidecar/secure-checksum"

	// grafanaPrefix marks labels and annotations that Grafana sets itself.
	grafanaPrefix = "grafana.app/"

	pruneListLimit = 500
)

// API is what Manifests needs from Grafana.
type API interface {
	PreferredVersion(ctx context.Context, group string) (string, error)
	ResourceName(ctx context.Context, group, version, kind string) (string, error)
	Dynamic() dynamic.Interface
}

// Manifests applies Grafana API objects found in resources. Objects it created
// are deleted again when their manifest disappears; others are left alone.
type Manifests struct {
	cfg       *config.Provisioner
	namespace string
	grafana   API
	logger    *slog.Logger

	manifests map[schema.GroupKind]map[string]*unstructured.Unstructured
	// complete is false if a manifest is invalid. It might belong to an existing
	// object then, so nothing is deleted.
	complete bool
}

// NewManifests creates a Manifests provisioner.
func NewManifests(cfg *config.Provisioner, namespace string, api API, logger *slog.Logger) *Manifests {
	return &Manifests{cfg: cfg, namespace: namespace, grafana: api, logger: logger}
}

// Stage parses all manifests. Invalid ones are logged and skipped.
func (m *Manifests) Stage(_ context.Context, objects []kube.Object) error { //nolint:unparam // Implements an interface.
	m.complete = true
	m.manifests = make(map[schema.GroupKind]map[string]*unstructured.Unstructured, len(m.cfg.Resources))

	for _, r := range m.cfg.Resources {
		m.manifests[schema.GroupKind{Group: r.Group, Kind: r.Kind}] = map[string]*unstructured.Unstructured{}
	}

	for i := range objects {
		obj := &objects[i]

		for _, key := range slices.Sorted(maps.Keys(obj.Text)) {
			m.add(obj, key, []byte(obj.Text[key]))
		}

		for _, key := range slices.Sorted(maps.Keys(obj.Binary)) {
			m.add(obj, key, obj.Binary[key])
		}
	}

	return nil
}

func (m *Manifests) add(obj *kube.Object, key string, data []byte) {
	logger := m.logger.With("resource", obj.String(), "key", key)
	reader := utilyaml.NewYAMLReader(bufio.NewReader(bytes.NewReader(data)))

	for {
		doc, err := reader.Read()
		if errors.Is(err, io.EOF) {
			return
		}

		manifest := &unstructured.Unstructured{}
		if err == nil {
			err = yaml.Unmarshal(doc, &manifest.Object)
		}

		if err != nil {
			m.complete = false

			logger.Error("Skipping invalid YAML", "error", err)

			return
		}

		if len(manifest.Object) == 0 {
			continue
		}

		if err := m.addManifest(manifest); err != nil {
			m.complete = false

			logger.Error("Skipping manifest", "error", err)
		}
	}
}

func (m *Manifests) addManifest(manifest *unstructured.Unstructured) error {
	gvk := manifest.GroupVersionKind()

	byName, ok := m.manifests[gvk.GroupKind()]
	if !ok || gvk.Version == "" {
		return fmt.Errorf("apiVersion %q with kind %q is not in the configured resources",
			manifest.GetAPIVersion(), manifest.GetKind())
	}

	name := manifest.GetName()
	if name == "" {
		return errors.New("metadata.name is missing")
	}

	if _, ok := byName[name]; ok {
		return fmt.Errorf("%s %q is defined more than once, using the oldest one", gvk.Kind, name)
	}

	byName[name] = manifest

	return nil
}

// Publish applies all manifests in the configured order and then deletes
// objects without a manifest in the reverse order. It returns whether anything changed.
func (m *Manifests) Publish(ctx context.Context) (bool, error) {
	var (
		errs    []error
		changed bool
	)

	plurals := map[schema.GroupVersionKind]string{}

	for _, r := range m.cfg.Resources {
		byName := m.manifests[schema.GroupKind{Group: r.Group, Kind: r.Kind}]

		for _, name := range slices.Sorted(maps.Keys(byName)) {
			applied, err := m.apply(ctx, byName[name], plurals)
			changed = changed || applied

			if isFatal(err) {
				return changed, err
			}

			if err != nil {
				errs = append(errs, fmt.Errorf("apply %s %q: %w", r.Kind, name, err))
			}
		}
	}

	if !*m.cfg.Prune {
		return changed, errors.Join(errs...)
	}

	if !m.complete {
		m.logger.Warn("Not deleting any objects, because some manifests are invalid")
		return changed, errors.Join(errs...)
	}

	for _, r := range slices.Backward(m.cfg.Resources) {
		pruned, err := m.prune(ctx, r)
		changed = changed || pruned

		if err != nil {
			if isFatal(err) {
				return changed, err
			}

			errs = append(errs, fmt.Errorf("delete old %s objects: %w", r.Kind, err))
		}
	}

	return changed, errors.Join(errs...)
}

// isFatal reports whether other requests are going to fail as well.
func isFatal(err error) bool {
	return errors.Is(err, grafana.ErrUnauthorized) || errors.Is(err, grafana.ErrUnavailable)
}

func (m *Manifests) apply(
	ctx context.Context, manifest *unstructured.Unstructured, plurals map[schema.GroupVersionKind]string,
) (bool, error) {
	gvk := manifest.GroupVersionKind()

	plural, ok := plurals[gvk]
	if !ok {
		var err error
		if plural, err = m.grafana.ResourceName(ctx, gvk.Group, gvk.Version, gvk.Kind); err != nil {
			return false, err
		}

		if plural == "" {
			return false, fmt.Errorf("this Grafana does not serve %s", gvk)
		}

		plurals[gvk] = plural
	}

	client := m.grafana.Dynamic().Resource(gvk.GroupVersion().WithResource(plural)).Namespace(m.namespace)
	logger := m.logger.With("kind", gvk.Kind, "name", manifest.GetName())

	existing, err := client.Get(ctx, manifest.GetName(), metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		desired, err := m.desired(manifest, nil)
		if err != nil {
			return false, err
		}

		if _, err := client.Create(ctx, desired, metav1.CreateOptions{}); err != nil {
			return false, err
		}

		logger.Info("Created object")

		return true, nil
	}

	if err != nil {
		return false, err
	}

	desired, err := m.desired(manifest, existing)
	if err != nil {
		return false, err
	}

	owned := existing.GetLabels()[provisionerLabel] == m.cfg.Name
	have, want := existing.GetAnnotations(), desired.GetAnnotations()

	if owned && have[specChecksum] == want[specChecksum] && have[secureChecksum] == want[secureChecksum] {
		return false, nil
	}

	if !owned {
		logger.Warn("Taking over an object that was not created by this provisioner")
	}

	if _, err := client.Update(ctx, desired, metav1.UpdateOptions{}); err != nil {
		return false, err
	}

	logger.Info("Updated object")

	return true, nil
}

// desired returns the object to send. existing is nil if it has to be created.
func (m *Manifests) desired(manifest, existing *unstructured.Unstructured) (*unstructured.Unstructured, error) {
	desired := manifest.DeepCopy()
	delete(desired.Object, "status")
	desired.SetNamespace(m.namespace)

	secure := manifest.Object["secure"]

	secureSum, err := checksum(secure)
	if err != nil {
		return nil, err
	}

	rest := manifest.DeepCopy()
	delete(rest.Object, "secure")
	delete(rest.Object, "status")

	specSum, err := checksum(rest.Object)
	if err != nil {
		return nil, err
	}

	lbls, annotations := map[string]string{}, map[string]string{}

	if existing != nil {
		copyGrafanaKeys(lbls, existing.GetLabels())
		copyGrafanaKeys(annotations, existing.GetAnnotations())
		desired.SetResourceVersion(existing.GetResourceVersion())
		desired.SetFinalizers(existing.GetFinalizers())

		// Grafana stores new secrets whenever it receives them and keeps the
		// old ones if there are none, so they are only sent after a change.
		if existing.GetAnnotations()[secureChecksum] == secureSum {
			delete(desired.Object, "secure")
		}
	}

	maps.Copy(lbls, manifest.GetLabels())
	maps.Copy(annotations, manifest.GetAnnotations())

	lbls[managedByLabel] = managedByValue
	lbls[provisionerLabel] = m.cfg.Name
	annotations[specChecksum] = specSum
	annotations[secureChecksum] = secureSum

	desired.SetLabels(lbls)
	desired.SetAnnotations(annotations)

	return desired, nil
}

func copyGrafanaKeys(dst, src map[string]string) {
	for k, v := range src {
		if strings.HasPrefix(k, grafanaPrefix) {
			dst[k] = v
		}
	}
}

func checksum(v any) (string, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return "", fmt.Errorf("encode manifest: %w", err)
	}

	sum := sha256.Sum256(raw)

	return hex.EncodeToString(sum[:]), nil
}

func (m *Manifests) prune(ctx context.Context, r config.GroupKind) (bool, error) {
	version, err := m.grafana.PreferredVersion(ctx, r.Group)
	if err != nil || version == "" {
		return false, err
	}

	plural, err := m.grafana.ResourceName(ctx, r.Group, version, r.Kind)
	if err != nil || plural == "" {
		return false, err
	}

	client := m.grafana.Dynamic().
		Resource(schema.GroupVersionResource{Group: r.Group, Version: version, Resource: plural}).
		Namespace(m.namespace)
	owned := labels.SelectorFromSet(labels.Set{managedByLabel: managedByValue, provisionerLabel: m.cfg.Name})
	opts := metav1.ListOptions{LabelSelector: owned.String(), Limit: pruneListLimit}
	manifests := m.manifests[schema.GroupKind{Group: r.Group, Kind: r.Kind}]

	var stale []unstructured.Unstructured

	for {
		list, err := client.List(ctx, opts)
		if err != nil {
			return false, err
		}

		for i := range list.Items {
			item := &list.Items[i]
			// Don't rely on the server for the decision to delete something.
			if owned.Matches(labels.Set(item.GetLabels())) && manifests[item.GetName()] == nil &&
				item.GetDeletionTimestamp() == nil {
				stale = append(stale, *item)
			}
		}

		opts.Continue = list.GetContinue()
		if opts.Continue == "" {
			break
		}
	}

	var (
		errs    []error
		changed bool
	)

	for i := range stale {
		name := stale[i].GetName()
		if err := client.Delete(ctx, name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
			errs = append(errs, fmt.Errorf("%s: %w", name, err))
			continue
		}

		changed = true

		m.logger.Info("Deleted object without manifest", "kind", r.Kind, "name", name)
	}

	return changed, errors.Join(errs...)
}

// Resync returns how often Stage and Publish should run without a change.
func (m *Manifests) Resync() time.Duration { return m.cfg.ResyncInterval.Duration }
