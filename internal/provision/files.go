// Package provision turns ConfigMaps and Secrets into Grafana configuration.
package provision

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/grafana-community/grafana-sidecar/internal/config"
	"github.com/grafana-community/grafana-sidecar/internal/download"
	"github.com/grafana-community/grafana-sidecar/internal/files"
	"github.com/grafana-community/grafana-sidecar/internal/kube"
)

const (
	urlSuffix  = ".url"
	gzipSuffix = ".gz"
)

// Reloader makes Grafana read provisioning files again.
type Reloader interface {
	Reload(ctx context.Context, path string) error
}

// Files writes the content of resources to a folder and reloads Grafana.
type Files struct {
	cfg       *config.Provisioner
	downloads config.Downloads
	target    *files.Target
	client    *download.Client
	grafana   Reloader
	events    *kube.Events
	logger    *slog.Logger

	dashboards map[string]download.Request
	objects    objectCache[[]file]
	refresh    bool
	// skipInitial is set until the first successful Stage, if Grafana only starts
	// after it and reads the files anyway.
	skipInitial bool
}

// NewFiles creates a Files provisioner. Without a Reloader, Grafana is assumed
// to start later and is never reloaded.
func NewFiles(
	cfg *config.Provisioner, downloads config.Downloads, grafana Reloader, events *kube.Events, logger *slog.Logger,
) (*Files, error) {
	mode, err := cfg.Mode()
	if err != nil {
		return nil, err
	}

	target, err := files.NewTarget(cfg.Name, append([]string{cfg.Folder}, cfg.AdditionalFolders...), mode, logger)
	if err != nil {
		return nil, err
	}

	dashboards := make(map[string]download.Request, len(cfg.Dashboards))

	for i := range cfg.Dashboards {
		d := &cfg.Dashboards[i]

		path, err := target.Resolve(filepath.Dir(d.Path), filepath.Base(d.Path))
		if err != nil {
			return nil, fmt.Errorf("dashboard %s: %w", d.Path, err)
		}

		dashboards[path] = dashboardRequest(d)
	}

	return &Files{
		cfg:       cfg,
		downloads: downloads,
		target:    target,
		client:    download.New(downloads),
		grafana:   grafana,
		events:    events,
		logger:    logger,

		dashboards: dashboards,
		// If there is a state already, Grafana may have started with it, so
		// changes since then need a reload even if this is the first sync.
		skipInitial: !*cfg.Reload.Initial && target.Fresh(),
	}, nil
}

type file struct {
	path string
	sum  [sha256.Size]byte
	// Either object and key provide the content, or a download.
	object   *kube.Object
	key      string
	download string
	request  download.Request
	// compressed is set if the content is gzipped, but the file isn't.
	compressed bool
	// broken is set if the content can't be decompressed.
	broken bool
	// origin describes for logs and errors where the file comes from.
	origin string
}

func (f *file) convert(data []byte) ([]byte, error) {
	if f.compressed {
		return decompress(data)
	}

	return data, nil
}

// Stage writes all files. It is idempotent. If a resource can't be read, it
// changes nothing.
func (f *Files) Stage(ctx context.Context, objects []kube.Object) error {
	provided, err := f.objects.update(ctx, objects, f.read)
	if err != nil {
		return err
	}

	wanted := f.merge(slices.Concat(provided...))

	requests := map[string]download.Request{}
	f.refresh = false

	for _, w := range wanted {
		if w.download != "" {
			requests[w.download] = w.request
			f.refresh = f.refresh || !w.request.Immutable
		}
	}

	downloaded := f.client.FetchAll(ctx, requests)

	desired, keep := make(map[string]files.File, len(wanted)), map[string]bool{}

	var (
		errs   []error
		reader objectReader
	)

	for path, w := range wanted {
		switch {
		case w.broken:
			keep[path] = true
		case w.download == "":
			desired[path] = files.File{Sum: w.sum, Read: func() ([]byte, error) {
				data, err := reader.read(ctx, w.object, w.key)
				if err != nil {
					return nil, err
				}

				return w.convert(data)
			}}
		default:
			data, err := f.downloaded(&w, downloaded[w.download])
			if err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", w.origin, err))
				f.events.Failed(w.object, w.key, kube.ReasonDownloadFailed, err)
			}

			if data == nil {
				// Keep what an earlier run of the sidecar downloaded.
				keep[path] = true
			} else {
				desired[path] = files.Data(data)
			}
		}
	}

	err = f.target.Apply(desired, keep)

	var pathErr *files.PathError
	if err != nil && !errors.As(err, &pathErr) {
		return err
	}

	if err != nil {
		errs = append(errs, err)

		f.reportFiles(pathErr, wanted)
	}

	// Not left to Publish, which may only run after Grafana has started. Changes
	// from then on need a reload.
	if f.skipInitial {
		if err := f.target.SetReloaded(); err != nil {
			return err
		}

		f.skipInitial = false
	}

	if len(errs) > 0 {
		return &PartialError{Err: errors.Join(errs...)}
	}

	return nil
}

func (f *Files) reportFiles(pathErr *files.PathError, wanted map[string]file) {
	for _, err := range pathErr.Errs {
		if fileErr, ok := errors.AsType[*files.FileError](err); ok {
			// There is no object if a file could not be removed.
			w := wanted[fileErr.Path]
			f.events.Failed(w.object, w.key, kube.ReasonWriteFailed, err)
		}
	}
}

// downloaded returns the content of a file. There can be an error in addition,
// if an earlier download succeeded.
func (f *Files) downloaded(w *file, result download.Result) ([]byte, error) {
	if result.Data == nil {
		return nil, result.Err
	}

	data, err := w.convert(result.Data)

	return data, errors.Join(result.Err, err)
}

// merge decides which file is used for every path: a dashboard of the
// configuration or else that of the oldest object.
func (f *Files) merge(provided []file) map[string]file {
	wanted := make(map[string]file, len(f.dashboards)+len(provided))

	for path, req := range f.dashboards {
		wanted[path] = file{path: path, download: "dashboard " + path, request: req, origin: "dashboard " + path}
	}

	for _, w := range provided {
		if other, ok := wanted[w.path]; ok {
			f.logger.Warn("The same file is provided more than once",
				"path", w.path, "used", other.origin, "ignored", w.origin)
			f.events.Failed(w.object, w.key, kube.ReasonDuplicate,
				fmt.Errorf("ignored, because %s provides the same file %s", other.origin, w.path))

			continue
		}

		wanted[w.path] = w
	}

	return wanted
}

// read returns the files that an object provides, but not their content.
func (f *Files) read(obj *kube.Object, content kube.Content) []file {
	owner, keys := *obj, content.Keys()
	if len(keys) == 0 {
		f.logger.Warn("Resource has no data", "resource", obj.String())
	}

	result := make([]file, 0, len(keys))

	for _, key := range keys {
		w := file{object: &owner, key: key, origin: fmt.Sprintf("key %s of %s", key, obj)}
		data, _ := content.Bytes(key) //nolint:errcheck // The key exists.
		filename := key

		if name, ok := strings.CutSuffix(key, urlSuffix); ok && *f.downloads.Enabled {
			w.request.URL, filename = string(data), name
			w.download = "url " + w.request.URL

			if strings.TrimSpace(w.request.URL) == "" {
				f.logger.Error("Skipping key without a URL", "resource", obj.String(), "key", key)
				f.events.Failed(obj, key, kube.ReasonInvalid, errors.New("the URL is missing"))

				continue
			}
		}

		// Grafana only reads plain files.
		if name, ok := strings.CutSuffix(filename, gzipSuffix); ok && filepath.Ext(name) == dashboardExt {
			filename, w.compressed = name, true
		}

		if f.cfg.UniqueFilenames {
			filename = fmt.Sprintf("namespace_%s.%s_%s.%s", obj.Namespace, obj.Kind, obj.Name, filename)
		}

		var err error
		if w.path, err = f.target.Resolve(f.folder(obj), filename); err != nil {
			f.logger.Error("Skipping key", "resource", obj.String(), "key", key, "error", err)
			f.events.Failed(obj, key, kube.ReasonInvalid, err)

			continue
		}

		if w.download == "" {
			if data, err = w.convert(data); err != nil {
				f.logger.Error("Keeping the last version of a broken file", "source", w.origin, "error", err)
				f.events.Failed(obj, key, kube.ReasonInvalid, err)

				w.broken = true
			}

			w.sum = sha256.Sum256(data)
		}

		result = append(result, w)
	}

	return result
}

func (f *Files) folder(obj *kube.Object) string {
	folder := obj.Annotations[f.cfg.FolderAnnotation]
	if f.cfg.FolderPerNamespace && !filepath.IsAbs(folder) {
		folder = filepath.Join(obj.Namespace, folder)
	}

	return folder
}

// Publish reloads Grafana if files changed. It returns whether it did.
func (f *Files) Publish(ctx context.Context) (bool, error) {
	if !f.target.ReloadPending() {
		return false, nil
	}

	reload := f.grafana != nil && *f.cfg.Reload.Enabled
	if reload {
		if err := f.grafana.Reload(ctx, f.cfg.Reload.Path); err != nil {
			return false, fmt.Errorf("reload Grafana: %w", err)
		}

		f.logger.Info("Reloaded Grafana")
	}

	return reload, f.target.SetReloaded()
}

// Resync returns how often Stage and Publish should run without a change.
func (f *Files) Resync() time.Duration {
	if !f.refresh {
		return 0
	}

	return f.downloads.RefreshInterval.Duration
}

// PartialError means that some resources could not be used, but the others were.
type PartialError struct{ Err error }

func (e *PartialError) Error() string { return e.Err.Error() }
func (e *PartialError) Unwrap() error { return e.Err }
