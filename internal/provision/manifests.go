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
	"k8s.io/apimachinery/pkg/runtime/schema"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/metadata"
	"sigs.k8s.io/yaml"

	"github.com/grafana-community/grafana-sidecar/internal/config"
	"github.com/grafana-community/grafana-sidecar/internal/grafana"
	"github.com/grafana-community/grafana-sidecar/internal/kube"
)

const (
	managedByLabel   = "app.kubernetes.io/managed-by"
	managedByValue   = "grafana-sidecar"
	provisionerLabel = "grafana-sidecar/provisioner"

	specChecksum = "grafana-sidecar/spec-checksum"
	// secureVersion is the version of the ConfigMap or Secret that the secure
	// values come from. A checksum would let readers of the object guess them.
	secureVersion = "grafana-sidecar/secure-version"
	// secureFields has the names of the secure values that the manifest sets.
	// Grafana adds some of its own, such as the secret of a webhook.
	secureFields = "grafana-sidecar/secure-fields"

	// grafanaPrefix marks labels and annotations that Grafana sets itself.
	grafanaPrefix = "grafana.app/"

	listLimit = 500

	maxErrors = 5

	// maxTimeouts ends a Publish if Grafana is up, but too slow. It is not 1, so
	// that a single object can't keep the others from being applied.
	maxTimeouts = 3
)

var (
	connectionKind = schema.GroupKind{Group: config.GitSyncGroup, Kind: config.KindConnection}
	repositoryKind = schema.GroupKind{Group: config.GitSyncGroup, Kind: config.KindRepository}
)

// API is what Manifests needs from Grafana.
type API interface {
	PreferredVersion(ctx context.Context, group string) (string, error)
	ResourceName(ctx context.Context, group, version, kind string) (string, error)
	Dynamic() dynamic.Interface
	Metadata() metadata.Interface
	// MinRefreshInterval returns the lowest refresh interval of a dashboard.
	MinRefreshInterval(ctx context.Context) (string, error)
	// CheckTimeout returns grafana.ErrUnavailable for a timeout if Grafana is down.
	CheckTimeout(ctx context.Context, err error) error
}

// Manifests applies Grafana API objects found in resources. Objects it created
// are deleted again when their manifest disappears; others are left alone.
type Manifests struct {
	cfg       *config.Provisioner
	namespace string
	grafana   API
	events    *kube.Events
	logger    *slog.Logger

	contents objectCache[manifestSource]
	// manifests is nil until all resources have been read once.
	manifests map[schema.GroupKind]map[string]*unstructured.Unstructured
	// origins has the place where every manifest was found.
	origins map[*unstructured.Unstructured]origin
	// complete is false if a manifest is invalid. It might belong to an existing
	// object then, so nothing is deleted.
	complete bool

	// claims tells other provisioners what this one wants.
	claims *claims
	// timeouts is how many requests of a Publish took too long.
	timeouts int

	applied map[string]applied
	// versions has the last known versions of objects by name. If it is not nil,
	// changes by others are reverted.
	versions map[string]version

	// fieldValidation is sent with every change.
	fieldValidation string
}

type origin struct {
	object *kube.Object
	key    string
}

// version changes with every change of the object. The content can be newer than
// the version, but then there is another change to come.
func (o origin) version() string { return string(o.object.UID) + "/" + o.object.ResourceVersion }

type manifestSource struct {
	object  kube.Object
	content kube.Content
}

// NewManifests creates a Manifests provisioner.
func NewManifests(
	cfg *config.Provisioner, api API, registry *Registry, events *kube.Events, logger *slog.Logger,
) *Manifests {
	return &Manifests{
		cfg: cfg, namespace: cfg.Organization.Namespace(), grafana: api, events: events, logger: logger,
		claims:  registry.add(cfg.Name, cfg.Organization.Namespace()),
		applied: map[string]applied{},
	}
}

// Stage parses all manifests. Invalid ones are logged and skipped. If a resource
// can't be read, it changes nothing.
func (m *Manifests) Stage(ctx context.Context, objects []kube.Object) error {
	// The content stays in memory, because every sync needs it.
	parts, err := m.contents.update(ctx, objects, func(obj *kube.Object, content kube.Content) manifestSource {
		return manifestSource{object: *obj, content: content}
	})
	if err != nil {
		return err
	}

	m.complete = true
	m.origins = map[*unstructured.Unstructured]origin{}
	m.manifests = make(map[schema.GroupKind]map[string]*unstructured.Unstructured, len(m.cfg.Resources))

	for _, r := range m.cfg.Resources {
		m.manifests[schema.GroupKind{Group: r.Group, Kind: r.Kind}] = map[string]*unstructured.Unstructured{}
	}

	for i := range parts {
		for _, key := range parts[i].content.Keys() {
			data, _ := parts[i].content.Bytes(key) //nolint:errcheck // The key exists.
			m.add(&parts[i].object, key, data)
		}
	}

	m.claim()

	return nil
}

func (m *Manifests) claim() {
	objects, folders := map[claim]bool{}, map[folderKey]bool{}

	for kind, byName := range m.manifests {
		for name, manifest := range byName {
			objects[claim{kind, name}] = true

			if kind == folderKind.GroupKind() {
				folders[keyOf(manifest)] = true
			}
		}
	}

	m.claims.set(objects, folders)
}

func (m *Manifests) add(obj *kube.Object, key string, data []byte) {
	logger := m.logger.With("resource", obj.String(), "key", key)

	data, err := decompress(data)
	if err != nil {
		m.complete = false

		logger.Error("Skipping key", "error", err)
		m.events.Failed(obj, key, kube.ReasonInvalid, err)

		return
	}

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
			m.events.Failed(obj, key, kube.ReasonInvalid, fmt.Errorf("invalid YAML: %w", err))

			return
		}

		if len(manifest.Object) == 0 {
			continue
		}

		if err := m.addManifest(manifest); err != nil {
			m.complete = false

			logger.Error("Skipping manifest", "error", err)
			m.events.Failed(obj, key, reasonOf(err), err)

			continue
		}

		m.origins[manifest] = origin{object: obj, key: key}
	}
}

var errDuplicate = errors.New("defined more than once")

func reasonOf(err error) kube.Reason {
	if errors.Is(err, errDuplicate) {
		return kube.ReasonDuplicate
	}

	return kube.ReasonInvalid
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
		return fmt.Errorf("%s %q is %w, using the oldest one", gvk.Kind, name, errDuplicate)
	}

	removeServerFields(manifest)

	byName[name] = manifest

	return nil
}

// Grafana sets these itself. Others with the same prefix belong into a manifest,
// such as the folder.
var (
	serverLabels      = []string{grafanaPrefix + "deprecatedInternalID", grafanaPrefix + "folder-terminating"}
	serverAnnotations = []string{
		grafanaPrefix + "createdBy", grafanaPrefix + "updatedBy", grafanaPrefix + "updatedTimestamp",
	}
)

// removeServerFields removes what only the server sets, so that an exported
// object can be used as a manifest.
func removeServerFields(manifest *unstructured.Unstructured) {
	for _, field := range []string{
		"uid", "resourceVersion", "generation", "creationTimestamp", "deletionTimestamp", "deletionGracePeriodSeconds",
		"managedFields", "selfLink",
	} {
		unstructured.RemoveNestedField(manifest.Object, "metadata", field)
	}

	for _, key := range serverLabels {
		unstructured.RemoveNestedField(manifest.Object, "metadata", "labels", key)
	}

	for _, key := range serverAnnotations {
		unstructured.RemoveNestedField(manifest.Object, "metadata", "annotations", key)
	}
}

// Publish applies all manifests in the configured order and then deletes
// objects without a manifest in the reverse order. It returns whether anything
// changed.
func (m *Manifests) Publish(ctx context.Context) (bool, error) {
	if m.manifests == nil {
		return false, nil
	}

	m.timeouts = 0

	changed, err := m.applyAll(ctx)
	if err != nil || !*m.cfg.Prune {
		// After an error, an object without manifest might still be needed.
		return changed, err
	}

	if !m.complete {
		m.logger.Warn("Not deleting any objects, because some manifests are invalid")
		return changed, nil
	}

	for _, r := range slices.Backward(m.cfg.Resources) {
		pruned, err := m.prune(ctx, r)
		changed = changed || pruned

		if err != nil {
			// Kinds that come earlier may be in use by the remaining objects.
			return changed, fmt.Errorf("delete old %s objects: %w", r.Kind, err)
		}
	}

	return changed, nil
}

func (m *Manifests) applyAll(ctx context.Context) (bool, error) {
	var (
		errs    []error
		changed bool
	)

	plurals := map[schema.GroupVersionKind]string{}
	failedConnections := map[string]bool{}

	for _, r := range m.cfg.Resources {
		kind := schema.GroupKind{Group: r.Group, Kind: r.Kind}

		for _, name := range slices.Sorted(maps.Keys(m.manifests[kind])) {
			manifest := m.manifests[kind][name]
			source := m.origins[manifest]

			if winner := m.claims.winner(kind, name); winner != "" {
				m.logger.Warn("Ignoring manifest, because another provisioner provides the same object",
					"kind", r.Kind, "name", name, "used", winner)
				m.events.Failed(source.object, source.key, kube.ReasonDuplicate, errProvided(winner, r.Kind, name))

				continue
			}

			if kind == repositoryKind && failedConnections[connectionOf(manifest)] {
				m.logger.Warn("Skipping repository, because its connection could not be applied",
					"name", name, "connection", connectionOf(manifest))
				m.events.Failed(source.object, source.key, kube.ReasonApplyFailed,
					fmt.Errorf("skipped %s %q, because its connection %q could not be applied", r.Kind, name, connectionOf(manifest)))

				continue
			}

			applied, err := m.apply(ctx, manifest, "", plurals)
			err = m.check(ctx, err)
			changed = changed || applied

			if isFatal(err) {
				return changed, err
			}

			if err != nil {
				if kind == connectionKind {
					failedConnections[name] = true
				}

				err = fmt.Errorf("apply %s %q: %w", r.Kind, name, err)
				errs = append(errs, err)
				m.events.Failed(source.object, source.key, kube.ReasonApplyFailed, err)
			}
		}
	}

	return changed, joinErrors(errs)
}

// joinErrors keeps the message readable if everything fails for the same reason.
func joinErrors(errs []error) error {
	errs = slices.DeleteFunc(errs, func(err error) bool { return err == nil })
	if more := len(errs) - maxErrors; more > 0 {
		errs = append(errs[:maxErrors:maxErrors], fmt.Errorf("and %d more errors", more))
	}

	return errors.Join(errs...)
}

func errProvided(provisioner, kind, name string) error {
	return fmt.Errorf("ignored, because provisioner %s provides the same %s %q", provisioner, kind, name)
}

var errTooSlow = errors.New("too many requests took too long")

// check must be called with the error of every request, so that a Grafana that
// doesn't answer can't use up the timeout for each object.
func (m *Manifests) check(ctx context.Context, err error) error {
	err = m.grafana.CheckTimeout(ctx, err)
	if isFatal(err) || !grafana.IsTimeout(err) {
		return err
	}

	if m.timeouts++; m.timeouts >= maxTimeouts {
		return fmt.Errorf("%w: %w", errTooSlow, err)
	}

	return err
}

// isFatal reports whether other requests are going to fail as well.
func isFatal(err error) bool {
	return errors.Is(err, errTooSlow) ||
		errors.Is(err, grafana.ErrUnauthorized) || errors.Is(err, grafana.ErrTokenRejected) ||
		errors.Is(err, grafana.ErrUnavailable)
}

var errDeleting = errors.New("the object is still being deleted, it is created again after that")

// apply creates or updates an object. Without sum, a checksum of the manifest
// is used to detect changes.
func (m *Manifests) apply(
	ctx context.Context, manifest *unstructured.Unstructured, sum string, plurals map[schema.GroupVersionKind]string,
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

	client := m.objects(gvk.GroupVersion().WithResource(plural))
	logger := m.logger.With("kind", gvk.Kind, "name", manifest.GetName())

	existing, err := client.Get(ctx, manifest.GetName(), metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		err = m.create(ctx, client, manifest, sum, logger)
		if !apierrors.IsAlreadyExists(err) {
			return err == nil, err
		}

		// The sidecar of another replica was faster.
		existing, err = client.Get(ctx, manifest.GetName(), metav1.GetOptions{})
	}

	if err != nil {
		return false, err
	}

	if existing.GetDeletionTimestamp() != nil {
		return false, errDeleting
	}

	desired, err := m.desired(manifest, existing, sum)
	if err != nil {
		return false, err
	}

	if m.unchanged(existing, desired) {
		return false, nil
	}

	revert := m.versions != nil && upToDate(existing, desired)
	if revert {
		logger.Warn("Reverting a change that was not made by the sidecar")
	}

	if !m.owns(gvk.GroupKind(), existing) && ownershipOf(gvk.GroupKind()) != ownedByName {
		logger.Warn("Taking over an object that was not created by this provisioner")
	}

	result, err := client.Update(ctx, desired, metav1.UpdateOptions{FieldValidation: m.fieldValidation})
	if err != nil {
		return false, err
	}

	m.remember(ctx, client, desired, result)

	if revert {
		m.rememberContent(ctx, client, desired.GetName())
	}

	logger.Info("Updated object")

	return true, nil
}

func (m *Manifests) create(
	ctx context.Context, client dynamic.ResourceInterface, manifest *unstructured.Unstructured, sum string,
	logger *slog.Logger,
) error {
	desired, err := m.desired(manifest, nil, sum)
	if err != nil {
		return err
	}

	result, err := client.Create(ctx, desired, metav1.CreateOptions{FieldValidation: m.fieldValidation})
	if err != nil {
		return err
	}

	m.remember(ctx, client, desired, result)
	logger.Info("Created object")

	kind := manifest.GroupVersionKind().GroupKind()
	if ownershipOf(kind) == ownedByName && !m.owns(kind, desired) {
		logger.Warn("This object won't be deleted together with its manifest, because its name lacks the prefix",
			"prefix", m.cfg.NamePrefix())
	}

	return nil
}

// upToDate reports whether existing was made from the same manifest as desired
// by the same provisioner.
func upToDate(existing, desired metav1.Object) bool {
	have, want := existing.GetAnnotations(), desired.GetAnnotations()

	return existing.GetLabels()[provisionerLabel] == desired.GetLabels()[provisionerLabel] &&
		have[specChecksum] == want[specChecksum] && have[secureVersion] == want[secureVersion]
}

// desired returns the object to send. existing is nil if it has to be created.
func (m *Manifests) desired(manifest, existing *unstructured.Unstructured, sum string) (*unstructured.Unstructured, error) {
	desired := manifest.DeepCopy()
	delete(desired.Object, "status")
	desired.SetNamespace(m.namespace)

	secure, _ := manifest.Object["secure"].(map[string]any) //nolint:errcheck // None then.
	version := ""

	if len(secure) > 0 {
		version = m.origins[manifest].version()
	}

	if sum == "" {
		rest := maps.Clone(manifest.Object)
		delete(rest, "secure")
		delete(rest, "status")

		var err error
		if sum, err = checksum(rest); err != nil {
			return nil, err
		}
	}

	lbls, annotations := map[string]string{}, map[string]string{}

	if existing != nil {
		copyGrafanaKeys(lbls, existing.GetLabels())
		copyGrafanaKeys(annotations, existing.GetAnnotations())
		// The manifest decides about the folder, also if it has none.
		delete(annotations, folderAnnotation)
		desired.SetResourceVersion(existing.GetResourceVersion())
		desired.SetFinalizers(existing.GetFinalizers())

		// Grafana stores new secrets whenever it receives them and keeps the
		// old ones if there are none, so they are only sent after a change.
		if existing.GetAnnotations()[secureVersion] == version {
			delete(desired.Object, "secure")
		} else {
			removeSecure(desired, existing)
		}
	}

	maps.Copy(lbls, manifest.GetLabels())
	maps.Copy(annotations, manifest.GetAnnotations())

	marks := m.marks(sum, version)
	maps.Copy(lbls, marks.GetLabels())
	maps.Copy(annotations, marks.GetAnnotations())

	if len(secure) > 0 {
		annotations[secureFields] = strings.Join(slices.Sorted(maps.Keys(secure)), ",")
	}

	m.mark(manifest.GroupVersionKind().GroupKind(), annotations)

	desired.SetLabels(lbls)
	desired.SetAnnotations(annotations)

	return desired, nil
}

// removeSecure tells Grafana to delete the secure values that an earlier version
// of the manifest had. It keeps those that are just missing in a request.
func removeSecure(desired, existing *unstructured.Unstructured) {
	stored, _ := existing.Object["secure"].(map[string]any) //nolint:errcheck // None then.
	wanted, _ := desired.Object["secure"].(map[string]any)  //nolint:errcheck // None then.

	for field := range strings.SplitSeq(existing.GetAnnotations()[secureFields], ",") {
		if stored[field] == nil || wanted[field] != nil {
			continue
		}

		if wanted == nil {
			wanted = map[string]any{}
			desired.Object["secure"] = wanted
		}

		wanted[field] = map[string]any{"remove": true}
	}
}

// marks returns the labels and annotations that upToDate compares. version is
// empty for a manifest without secure values.
func (m *Manifests) marks(specSum, version string) *metav1.PartialObjectMetadata {
	marks := &metav1.PartialObjectMetadata{
		Labels:      map[string]string{managedByLabel: managedByValue, provisionerLabel: m.cfg.Name},
		Annotations: map[string]string{specChecksum: specSum},
	}

	if version != "" {
		marks.Annotations[secureVersion] = version
	}

	return marks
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

func (m *Manifests) objects(gvr schema.GroupVersionResource) dynamic.ResourceInterface {
	return m.grafana.Dynamic().Resource(gvr).Namespace(m.namespace)
}

// resource returns the preferred version of a kind, or nil if Grafana doesn't
// serve it.
func (m *Manifests) resource(ctx context.Context, kind schema.GroupKind) (*schema.GroupVersionResource, error) {
	version, err := m.grafana.PreferredVersion(ctx, kind.Group)
	if err != nil || version == "" {
		return nil, err
	}

	plural, err := m.grafana.ResourceName(ctx, kind.Group, version, kind.Kind)
	if err != nil || plural == "" {
		return nil, err
	}

	return new(kind.WithVersion(version).GroupVersion().WithResource(plural)), nil
}

func listAll(ctx context.Context, client dynamic.ResourceInterface, selector string) ([]unstructured.Unstructured, error) {
	var items []unstructured.Unstructured

	opts := metav1.ListOptions{LabelSelector: selector, Limit: listLimit}

	for {
		list, err := client.List(ctx, opts)
		if err != nil {
			return nil, err
		}

		items = append(items, list.Items...)

		opts.Continue = list.GetContinue()
		if opts.Continue == "" {
			return items, nil
		}
	}
}

// listMetadata leaves out the content of objects, which can be large.
func (m *Manifests) listMetadata(
	ctx context.Context, gvr schema.GroupVersionResource, selector string,
) ([]metav1.PartialObjectMetadata, error) {
	var items []metav1.PartialObjectMetadata

	client := m.grafana.Metadata().Resource(gvr).Namespace(m.namespace)
	opts := metav1.ListOptions{LabelSelector: selector, Limit: listLimit}

	for {
		list, err := client.List(ctx, opts)
		if err != nil {
			return nil, err
		}

		items = append(items, list.Items...)

		opts.Continue = list.Continue
		if opts.Continue == "" {
			return items, nil
		}
	}
}

func (m *Manifests) prune(ctx context.Context, r config.GroupKind) (bool, error) {
	kind := schema.GroupKind{Group: r.Group, Kind: r.Kind}

	gvr, err := m.resource(ctx, kind)
	if err != nil || gvr == nil {
		return false, err
	}

	selector := ""
	if ownershipOf(kind) == ownedByLabel {
		selector = m.selector().String()
	}

	items, err := m.listMetadata(ctx, *gvr, selector)
	err = m.check(ctx, err)

	if kind == connectionKind && apierrors.IsForbidden(err) && !m.usesConnections() {
		// Repositories that use an access token work without this permission.
		m.logger.Warn("Not looking for old connections, because Grafana denied listing them", "error", err)
		return false, nil
	}

	if err != nil {
		return false, err
	}

	var stale []string

	for i := range items {
		item := &items[i]
		// Don't rely on the server for the decision to delete something.
		if m.owns(kind, item) && m.manifests[kind][item.GetName()] == nil &&
			item.GetDeletionTimestamp() == nil && !m.claims.wantedByOthers(kind, item.GetName()) {
			stale = append(stale, item.GetName())
		}
	}

	var errs []error

	changed := false

	for _, name := range stale {
		err := m.check(ctx, m.objects(*gvr).Delete(ctx, name, metav1.DeleteOptions{}))

		if kind == connectionKind && apierrors.IsInvalid(err) {
			// Somebody else created a repository that uses it. The next sync tries again.
			m.logger.Warn("Keeping connection without manifest, because Grafana refused to delete it", "name", name, "error", err)
			continue
		}

		if isFatal(err) {
			return changed, err
		}

		if err != nil && !apierrors.IsNotFound(err) {
			errs = append(errs, fmt.Errorf("%s: %w", name, err))
			continue
		}

		changed = true

		m.logger.Info("Deleted object without manifest", "kind", r.Kind, "name", name)
	}

	return changed, errors.Join(errs...)
}

func connectionOf(repository *unstructured.Unstructured) string {
	name, _, _ := unstructured.NestedString(repository.Object, "spec", "connection", "name") //nolint:errcheck // Grafana validates it.
	return name
}

func (m *Manifests) usesConnections() bool {
	if len(m.manifests[connectionKind]) > 0 {
		return true
	}

	for _, repository := range m.manifests[repositoryKind] {
		if connectionOf(repository) != "" {
			return true
		}
	}

	return false
}

// Resync returns how often Stage and Publish should run without a change.
func (m *Manifests) Resync() time.Duration { return m.cfg.ResyncInterval.Duration }
