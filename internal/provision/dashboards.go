package provision

import (
	"bytes"
	"cmp"
	"context"
	stdjson "encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"path"
	"slices"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/json"
	"k8s.io/client-go/dynamic"

	"github.com/grafana-community/grafana-sidecar/internal/config"
	"github.com/grafana-community/grafana-sidecar/internal/download"
	"github.com/grafana-community/grafana-sidecar/internal/kube"
)

const (
	dashboardGroup = "dashboard.grafana.app"
	dashboardExt   = ".json"

	// folderAnnotation is the UID of the folder an object is in. It is empty for
	// objects at the top level.
	folderAnnotation = grafanaPrefix + "folder"

	// generalFolder is the title that Grafana gives the top level.
	generalFolder = "General"

	// sourceAnnotation is where the dashboard comes from. A dashboard is kept
	// while its source can't be read.
	sourceAnnotation = "grafana-sidecar/source"
)

var (
	// The first versions with a stable API. Classic dashboards are the spec of v1.
	dashboardKind = schema.GroupVersionKind{Group: dashboardGroup, Version: "v1", Kind: "Dashboard"}
	folderKind    = schema.GroupVersionKind{Group: "folder.grafana.app", Version: "v1", Kind: "Folder"}
)

// Dashboards sends dashboards to the API of Grafana. In contrast to files,
// this needs no shared volume, no dashboard provider and no reload.
type Dashboards struct {
	cfg       *config.Provisioner
	downloads config.Downloads
	client    *download.Client
	manifests *Manifests
	events    *kube.Events
	logger    *slog.Logger

	configured []dashboardSource
	objects    objectCache[[]dashboardSource]
	// wanted has the sources by the UID of the dashboard. It is nil until all
	// resources have been read once.
	wanted map[string]*dashboardSource
	// failed has the sources that don't provide a valid dashboard.
	failed  map[string]bool
	refresh bool
	// pending has the sources whose dashboard is not in Grafana, because the last
	// Publish could not apply it.
	pending map[string]bool
}

// dashboardSource is a file with a dashboard, or a download of one. It doesn't
// contain the dashboard, because all of them together can be large.
type dashboardSource struct {
	origin string
	// folder is a path of titles.
	folder string
	// Either object and key provide the content, or a download.
	object   *kube.Object
	key      string
	download string
	request  download.Request
	// data is what was downloaded.
	data []byte

	// uid is empty if the content is not a valid dashboard.
	uid string
	// sum is a checksum of the parsed dashboard without its folder.
	sum string
}

// inspect sets the UID and the checksum.
func (s *dashboardSource) inspect(raw []byte) error {
	manifest, err := parseDashboard(s.origin, raw)
	if err != nil {
		return err
	}

	if s.sum, err = checksum(manifest.Object); err != nil {
		return err
	}

	s.uid = manifest.GetName()

	return nil
}

// NewDashboards creates a Dashboards provisioner.
func NewDashboards(
	cfg *config.Provisioner, downloads config.Downloads, api API, registry *Registry, events *kube.Events,
	logger *slog.Logger,
) *Dashboards {
	d := &Dashboards{
		cfg:       cfg,
		downloads: downloads,
		client:    download.New(downloads),
		manifests: NewManifests(cfg, api, registry, events, logger),
		events:    events,
		logger:    logger,
	}

	// Grafana migrates old dashboards, but its validation expects the result of
	// that. It rejects panels with a data source given by name, for example.
	d.manifests.fieldValidation = metav1.FieldValidationIgnore
	d.manifests.versions = map[string]version{}

	for i := range cfg.Dashboards {
		c := &cfg.Dashboards[i]
		origin := "dashboard " + c.Path
		d.configured = append(d.configured, dashboardSource{
			origin: origin, folder: d.folder(path.Dir(c.Path)), download: origin, request: dashboardRequest(c),
		})
	}

	return d
}

// folder returns the path of a folder, which is relative to the configured one
// unless it starts with a slash. An absolute path below FolderBase is where
// k8s-sidecar would have written the file, so it is relative as well.
func (d *Dashboards) folder(dir string) string {
	if path.IsAbs(dir) {
		base := strings.TrimSuffix(path.Clean(d.cfg.FolderBase), "/")
		if rest, ok := strings.CutPrefix(path.Clean(dir)+"/", base+"/"); ok {
			dir = rest
		}
	}

	if !path.IsAbs(dir) {
		dir = path.Join("/", d.cfg.Folder, dir)
	}

	return strings.Trim(path.Clean(dir), "/")
}

// Stage finds out which dashboards there are. If a resource can't be read, it
// changes nothing.
func (d *Dashboards) Stage(ctx context.Context, objects []kube.Object) error {
	provided, err := d.objects.update(ctx, objects, d.read)
	if err != nil {
		return err
	}

	sources := slices.Concat(d.configured, slices.Concat(provided...))
	requests := map[string]download.Request{}
	d.refresh = false

	for i := range sources {
		if s := &sources[i]; s.download != "" {
			requests[s.download] = s.request
			d.refresh = d.refresh || !s.request.Immutable
		}
	}

	downloaded := d.client.FetchAll(ctx, requests)

	d.wanted, d.failed = make(map[string]*dashboardSource, len(sources)), map[string]bool{}

	var errs []error

	for i := range sources {
		s := &sources[i]

		if s.download != "" {
			result := downloaded[s.download]
			s.data = result.Data

			if result.Err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", s.origin, result.Err))
				d.events.Failed(s.object, s.key, kube.ReasonDownloadFailed, result.Err)
			}

			if result.Data != nil {
				if err := s.inspect(result.Data); err != nil {
					d.logger.Error("Skipping invalid dashboard", "source", s.origin, "error", err)
					d.events.Failed(s.object, s.key, kube.ReasonInvalid, err)
				}
			}
		}

		if s.uid == "" {
			d.failed[s.origin] = true
			continue
		}

		if other := d.wanted[s.uid]; other != nil {
			d.logger.Warn("The same dashboard is provided more than once",
				"uid", s.uid, "used", other.origin, "ignored", s.origin)
			d.events.Failed(s.object, s.key, kube.ReasonDuplicate,
				fmt.Errorf("ignored, because %s provides a dashboard with the same UID %q", other.origin, s.uid))

			continue
		}

		d.wanted[s.uid] = s
	}

	wanted := make(map[claim]bool, len(d.wanted))
	for uid := range d.wanted {
		wanted[claim{dashboardKind.GroupKind(), uid}] = true
	}

	d.manifests.claims.set(wanted, nil)

	if len(errs) > 0 {
		return &PartialError{Err: errors.Join(errs...)}
	}

	return nil
}

// read returns the dashboards that an object provides, but not their content.
func (d *Dashboards) read(obj *kube.Object, content kube.Content) []dashboardSource {
	folder := obj.Annotations[d.cfg.FolderAnnotation]
	if d.cfg.FolderPerNamespace && !path.IsAbs(folder) {
		folder = path.Join(obj.Namespace, folder)
	}

	owner := *obj

	var sources []dashboardSource

	for _, key := range content.Keys() {
		s := dashboardSource{
			origin: fmt.Sprintf("key %s of %s", key, obj), folder: d.folder(folder), object: &owner, key: key,
		}
		data, _ := content.Bytes(key) //nolint:errcheck // The key exists.
		filename := key

		if name, ok := strings.CutSuffix(key, urlSuffix); ok && *d.downloads.Enabled {
			filename = name
			s.request.URL = string(data)
			s.download = "url " + s.request.URL
		}

		if path.Ext(strings.TrimSuffix(filename, gzipSuffix)) != dashboardExt {
			d.logger.Warn("Skipping key, because its name doesn't end in .json or .json.gz",
				"resource", obj.String(), "key", key)
			d.events.Failed(obj, key, kube.ReasonInvalid, errors.New("the name doesn't end in .json or .json.gz"))

			continue
		}

		if s.download == "" {
			if err := s.inspect(data); err != nil {
				d.logger.Error("Skipping invalid dashboard", "source", s.origin, "error", err)
				d.events.Failed(obj, key, kube.ReasonInvalid, err)
			}
		}

		sources = append(sources, s)
	}

	return sources
}

// parseDashboard turns the JSON of a dashboard into an API object. It accepts
// classic dashboards and objects of the dashboard API.
func parseDashboard(origin string, raw []byte) (*unstructured.Unstructured, error) {
	raw, err := decompress(raw)
	if err != nil {
		return nil, err
	}

	content, err := decodeDashboard(raw)
	if err != nil {
		return nil, err
	}

	manifest := &unstructured.Unstructured{}

	if isDashboardObject(content) {
		source := unstructured.Unstructured{Object: content}
		manifest.SetAPIVersion(source.GetAPIVersion())
		manifest.SetName(source.GetName())
		manifest.SetLabels(withoutGrafanaKeys(source.GetLabels()))
		manifest.SetAnnotations(withoutGrafanaKeys(source.GetAnnotations()))
		manifest.Object["spec"] = content["spec"]
	} else {
		manifest.SetAPIVersion(dashboardKind.GroupVersion().String())

		if isV2Spec(content) {
			manifest.SetAPIVersion(dashboardGroup + "/v2")
		}

		if uid, ok := content["uid"].(string); ok {
			manifest.SetName(uid)
		}

		// Grafana manages these itself. An ID could belong to another dashboard.
		delete(content, "uid")
		delete(content, "id")
		delete(content, "version")

		manifest.Object["spec"] = content
	}

	if title, _, _ := unstructured.NestedString(manifest.Object, "spec", "title"); title == "" { //nolint:errcheck // Same as a missing title.
		return nil, errors.New("the title is missing")
	}

	if manifest.GetName() == "" {
		manifest.SetName(stableUID(origin))
	}

	manifest.SetKind(dashboardKind.Kind)

	annotations := manifest.GetAnnotations()
	if annotations == nil {
		annotations = map[string]string{}
	}

	annotations[sourceAnnotation] = origin
	annotations[managerKindAnnotation] = managerKind
	annotations[managerIDAnnotation] = managedByValue
	manifest.SetAnnotations(annotations)

	return manifest, nil
}

func withoutGrafanaKeys(m map[string]string) map[string]string {
	result := maps.Clone(m)
	maps.DeleteFunc(result, func(key, _ string) bool { return strings.HasPrefix(key, grafanaPrefix) })

	return result
}

// stableUID derives a UID for something that has none.
func stableUID(s string) string {
	sum, _ := checksum(s) //nolint:errcheck // Strings can always be encoded.
	return "sidecar-" + sum[:24]
}

// Publish creates and updates dashboards and their folders, and deletes the
// dashboards whose source is gone. It returns whether anything changed.
func (d *Dashboards) Publish(ctx context.Context) (bool, error) {
	if d.wanted == nil {
		return false, nil
	}

	d.manifests.timeouts = 0

	gvr, err := d.resource(ctx, dashboardKind)
	if err != nil {
		return false, err
	}

	items, err := d.manifests.listMetadata(ctx, gvr, d.manifests.selector().String())
	if err = d.manifests.check(ctx, err); err != nil {
		return false, fmt.Errorf("list dashboards: %w", err)
	}

	client := d.manifests.objects(gvr)
	existing := make(map[string]*metav1.PartialObjectMetadata, len(items))
	for i := range items {
		// Don't rely on the server for the decision to delete something.
		if d.manifests.owns(dashboardKind.GroupKind(), &items[i]) {
			existing[items[i].GetName()] = &items[i]
		}
	}

	changed, err := d.applyAll(ctx, existing)
	if isFatal(err) {
		return changed, err
	}

	errs := []error{err}

	if *d.cfg.Prune {
		for _, name := range slices.Sorted(maps.Keys(existing)) {
			source := existing[name].GetAnnotations()[sourceAnnotation]
			if d.wanted[name] != nil || d.failed[source] || existing[name].GetDeletionTimestamp() != nil {
				continue
			}

			if d.manifests.claims.wantedByOthers(dashboardKind.GroupKind(), name) {
				continue
			}

			// The source has another UID now. Grafana keeps this dashboard until it
			// has accepted the new one.
			if d.pending[source] {
				d.logger.Warn("Keeping dashboard, because its replacement could not be applied", "uid", name, "source", source)
				continue
			}

			err := d.manifests.check(ctx, client.Delete(ctx, name, metav1.DeleteOptions{}))
			if isFatal(err) {
				return changed, err
			}

			if err != nil && !apierrors.IsNotFound(err) {
				errs = append(errs, fmt.Errorf("delete dashboard %s: %w", name, err))
				continue
			}

			changed = true

			d.logger.Info("Deleted dashboard", "uid", name, "source", source)
		}
	}

	return changed, joinErrors(errs)
}

func (d *Dashboards) applyAll(ctx context.Context, existing map[string]*metav1.PartialObjectMetadata) (bool, error) {
	var (
		errs    []error
		changed bool
		folders *folderTree
		reader  objectReader
		refresh string
	)

	plurals := map[schema.GroupVersionKind]string{}

	d.pending = make(map[string]bool, len(d.wanted))
	for _, w := range d.wanted {
		d.pending[w.origin] = true
	}

	for _, name := range d.names() {
		w := d.wanted[name]
		uid := ""

		if winner := d.manifests.claims.winner(dashboardKind.GroupKind(), name); winner != "" {
			d.logger.Warn("Ignoring dashboard, because another provisioner provides the same UID",
				"uid", name, "used", winner, "ignored", w.origin)
			d.events.Failed(w.object, w.key, kube.ReasonDuplicate, errProvided(winner, dashboardKind.Kind, name))
			delete(d.pending, w.origin)

			continue
		}

		if w.folder != "" {
			var err error

			if folders == nil {
				if folders, err = d.loadFolders(ctx); err != nil {
					return changed, err
				}
			}

			if uid, err = folders.ensure(ctx, w.folder); err != nil {
				if err = d.manifests.check(ctx, err); isFatal(err) {
					return changed, err
				}

				errs = append(errs, fmt.Errorf("dashboard %s: %w", name, err))
				d.events.Failed(w.object, w.key, kube.ReasonApplyFailed, err)

				continue
			}
		}

		sum, err := checksum([]string{w.sum, uid})
		if err != nil {
			return changed, err
		}

		if e := existing[name]; e != nil && e.GetDeletionTimestamp() == nil && upToDate(e, d.manifests.marks(sum, "")) && !d.manifests.edited(e, uid) {
			delete(d.pending, w.origin)
			continue
		}

		manifest, err := w.load(ctx, &reader)
		if errors.Is(err, errChanged) {
			d.logger.Debug("Waiting for the change of a dashboard", "uid", name, "source", w.origin)
			continue
		}

		if err != nil {
			errs = append(errs, fmt.Errorf("dashboard %s: %w", name, err))
			continue
		}

		annotations := manifest.GetAnnotations()
		annotations[folderAnnotation] = uid
		manifest.SetAnnotations(annotations)

		applied, err := d.manifests.apply(ctx, manifest, sum, plurals)
		if isRefreshTooLow(err) {
			if refresh == "" {
				var refreshErr error
				if refresh, refreshErr = d.manifests.grafana.MinRefreshInterval(ctx); refreshErr != nil {
					err = errors.Join(err, refreshErr)
				}
			}

			if refresh != "" && setRefresh(manifest, refresh) {
				d.logger.Warn("Raising the refresh interval to the minimum of Grafana", "uid", name, "interval", refresh)

				applied, err = d.manifests.apply(ctx, manifest, sum, plurals)
			}
		}

		changed = changed || applied
		err = d.manifests.check(ctx, err)

		if isFatal(err) {
			return changed, err
		}

		if err != nil {
			errs = append(errs, fmt.Errorf("dashboard %s: %w", name, err))
			d.events.Failed(w.object, w.key, kube.ReasonApplyFailed, err)

			continue
		}

		delete(d.pending, w.origin)
	}

	return changed, joinErrors(errs)
}

// isRefreshTooLow reports whether Grafana rejected a dashboard because of
// min_refresh_interval. It has no error code of its own.
func isRefreshTooLow(err error) bool {
	return apierrors.IsBadRequest(err) && strings.Contains(err.Error(), "refresh interval is too low")
}

// setRefresh changes the refresh interval, which Grafana does on its own for
// dashboards from files. It returns false if there is none.
func setRefresh(manifest *unstructured.Unstructured, interval string) bool {
	spec, _, _ := unstructured.NestedFieldNoCopy(manifest.Object, "spec") //nolint:errcheck // Checked below.

	content, ok := spec.(map[string]any)
	if !ok {
		return false
	}

	for _, field := range [][]string{{"refresh"}, {"timeSettings", "autoRefresh"}} {
		if old, _, _ := unstructured.NestedString(content, field...); old != "" { //nolint:errcheck // Same as a missing one.
			return unstructured.SetNestedField(content, interval, field...) == nil
		}
	}

	return false
}

// names returns the UIDs of all dashboards. Those of the same object follow each
// other, so that it is only read once.
func (d *Dashboards) names() []string {
	order := func(uid string) string {
		if object := d.wanted[uid].object; object != nil {
			return object.String()
		}

		return ""
	}

	return slices.SortedFunc(maps.Keys(d.wanted), func(a, b string) int {
		return cmp.Or(strings.Compare(order(a), order(b)), strings.Compare(a, b))
	})
}

// errChanged means that there is a newer version than the one that was staged.
var errChanged = errors.New("the dashboard has changed")

// load returns the dashboard that was staged.
func (s *dashboardSource) load(ctx context.Context, reader *objectReader) (*unstructured.Unstructured, error) {
	raw := s.data

	if s.download == "" {
		var err error

		raw, err = reader.read(ctx, s.object, s.key)
		if errors.Is(err, kube.ErrGone) {
			return nil, errChanged
		}

		if err != nil {
			return nil, err
		}
	}

	manifest, err := parseDashboard(s.origin, raw)
	if err != nil {
		return nil, errChanged
	}

	if sum, err := checksum(manifest.Object); err != nil || sum != s.sum {
		return nil, errChanged
	}

	return manifest, nil
}

func (d *Dashboards) resource(ctx context.Context, kind schema.GroupVersionKind) (schema.GroupVersionResource, error) {
	plural, err := d.manifests.grafana.ResourceName(ctx, kind.Group, kind.Version, kind.Kind)
	if err != nil {
		return schema.GroupVersionResource{}, err
	}

	if plural == "" {
		return schema.GroupVersionResource{},
			fmt.Errorf("this Grafana does not serve %s, use Grafana 13.4 or later or target: files", kind)
	}

	return kind.GroupVersion().WithResource(plural), nil
}

// folderTree finds folders by the titles on the path to them.
type folderTree struct {
	client dynamic.ResourceInterface
	owner  *Dashboards
	uids   map[folderKey]string
}

type folderKey struct{ parent, title string }

func keyOf(folder *unstructured.Unstructured) folderKey {
	title, _, _ := unstructured.NestedString(folder.Object, "spec", "title") //nolint:errcheck // Same as a missing title.
	return folderKey{parent: folder.GetAnnotations()[folderAnnotation], title: title}
}

func (d *Dashboards) loadFolders(ctx context.Context) (*folderTree, error) {
	gvr, err := d.resource(ctx, folderKind)
	if err != nil {
		return nil, err
	}

	client := d.manifests.objects(gvr)

	items, err := listAll(ctx, client, "")
	if err = d.manifests.check(ctx, err); err != nil {
		return nil, fmt.Errorf("list folders: %w", err)
	}

	tree := &folderTree{client: client, owner: d, uids: make(map[folderKey]string, len(items))}

	// Titles are not unique. The oldest folder wins, so that the dashboards don't
	// move if somebody creates another one.
	slices.SortFunc(items, func(a, b unstructured.Unstructured) int {
		return cmp.Or(a.GetCreationTimestamp().Compare(b.GetCreationTimestamp().Time), strings.Compare(a.GetName(), b.GetName()))
	})

	for i := range items {
		key := keyOf(&items[i])

		if _, ok := tree.uids[key]; !ok {
			tree.uids[key] = items[i].GetName()
		}
	}

	return tree, nil
}

// ensure returns the UID of the folder and creates it if needed. Folders are
// never deleted, because they can contain other things.
func (t *folderTree) ensure(ctx context.Context, folder string) (string, error) {
	parent := ""

	for title := range strings.SplitSeq(folder, "/") {
		// Grafana reserves this title for the top level.
		if parent == "" && strings.EqualFold(title, generalFolder) {
			continue
		}

		key := folderKey{parent: parent, title: title}

		uid, ok := t.uids[key]
		if !ok {
			// A second folder with the title would remain after the manifest was applied.
			if t.owner.manifests.claims.definesFolder(key) {
				return "", fmt.Errorf("waiting for folder %q, because its manifest is not applied yet", title)
			}

			uid = stableUID("folder " + parent + "/" + title)

			manifest := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{"title": title}}}
			manifest.SetGroupVersionKind(folderKind)
			manifest.SetName(uid)
			manifest.SetNamespace(t.owner.manifests.namespace)
			manifest.SetLabels(map[string]string{managedByLabel: managedByValue})
			manifest.SetAnnotations(map[string]string{folderAnnotation: parent})

			// It exists if somebody renamed or moved it.
			_, err := t.client.Create(ctx, manifest, metav1.CreateOptions{})
			if err != nil && !apierrors.IsAlreadyExists(err) {
				return "", fmt.Errorf("create folder %q: %w", title, err)
			}

			if err == nil {
				t.owner.logger.Info("Created folder", "title", title, "uid", uid)
			}

			t.uids[key] = uid
		}

		parent = uid
	}

	return parent, nil
}

// Resync returns how often Stage and Publish should run without a change.
func (d *Dashboards) Resync() time.Duration {
	resync, refresh := d.cfg.ResyncInterval.Duration, d.downloads.RefreshInterval.Duration
	if d.refresh && refresh > 0 && (resync == 0 || refresh < resync) {
		return refresh
	}

	return resync
}

// isV2Spec reports whether content is the spec of a dashboard with the V2
// schema. Classic dashboards have panels or rows instead.
func isV2Spec(content map[string]any) bool {
	_, hasElements := content["elements"].(map[string]any)
	_, hasLayout := content["layout"].(map[string]any)

	return hasElements && hasLayout
}

func isDashboardObject(content map[string]any) bool {
	version, _ := content["apiVersion"].(string) //nolint:errcheck // Not an object then.
	_, hasSpec := content["spec"].(map[string]any)

	return strings.HasPrefix(version, dashboardGroup+"/") && content["kind"] == dashboardKind.Kind && hasSpec
}

// decodeDashboard returns numbers in the types that unstructured objects need.
func decodeDashboard(raw []byte) (map[string]any, error) {
	// Like Grafana, ignore what follows the first object.
	var object stdjson.RawMessage
	if err := stdjson.NewDecoder(bytes.NewReader(raw)).Decode(&object); err != nil {
		return nil, errNotJSON
	}

	content := &unstructured.Unstructured{}
	if err := json.Unmarshal(object, &content.Object); err != nil || content.Object == nil {
		return nil, errNotJSON
	}

	return content.Object, nil
}
