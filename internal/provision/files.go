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
	"github.com/grafana-community/grafana-sidecar/internal/files"
	"github.com/grafana-community/grafana-sidecar/internal/kube"
)

const (
	dashboardExt = ".json"
	gzipSuffix   = ".gz"
)

// Reloader makes Grafana read provisioning files again.
type Reloader interface {
	Reload(ctx context.Context, path string) error
}

// Files writes the content of resources to a folder and reloads Grafana.
type Files struct {
	cfg     *config.Provisioner
	target  *files.Target
	grafana Reloader
	logger  *slog.Logger

	objects    objectCache[[]file]
	skipReload bool
}

// NewFiles creates a Files provisioner. Without a Reloader, Grafana is assumed
// to start later and is never reloaded.
func NewFiles(cfg *config.Provisioner, grafana Reloader, logger *slog.Logger) (*Files, error) {
	mode, err := cfg.Mode()
	if err != nil {
		return nil, err
	}

	target, err := files.NewTarget(cfg.Name, append([]string{cfg.Folder}, cfg.AdditionalFolders...), mode, logger)
	if err != nil {
		return nil, err
	}

	return &Files{
		cfg:     cfg,
		target:  target,
		grafana: grafana,
		logger:  logger,

		// If there is a state already, Grafana may have started with it, so
		// changes since then need a reload even if this is the first sync.
		skipReload: grafana == nil || !*cfg.Reload.Enabled || (!*cfg.Reload.Initial && target.Fresh()),
	}, nil
}

type file struct {
	path string
	sum  [sha256.Size]byte
	// object and key provide the content.
	object *kube.Object
	key    string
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

	desired, keep := make(map[string]files.File, len(wanted)), map[string]bool{}

	var reader objectReader

	for path, w := range wanted {
		if w.broken {
			keep[path] = true
			continue
		}

		desired[path] = files.File{Sum: w.sum, Read: func() ([]byte, error) {
			data, err := reader.read(ctx, w.object, w.key)
			if err != nil {
				return nil, err
			}

			return w.convert(data)
		}}
	}

	err = f.target.Apply(desired, keep)

	var pathErr *files.PathError
	if err != nil && !errors.As(err, &pathErr) {
		return err
	}

	if err != nil {
		return &PartialError{Err: err}
	}

	return nil
}

// merge decides which file is used for every path: that of the oldest object.
func (f *Files) merge(provided []file) map[string]file {
	wanted := make(map[string]file, len(provided))

	for _, w := range provided {
		if other, ok := wanted[w.path]; ok {
			f.logger.Warn("The same file is provided more than once",
				"path", w.path, "used", other.origin, "ignored", w.origin)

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
			continue
		}

		if data, err = w.convert(data); err != nil {
			f.logger.Error("Keeping the last version of a broken file", "source", w.origin, "error", err)

			w.broken = true
		}

		w.sum = sha256.Sum256(data)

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

	reload := !f.skipReload
	if reload {
		if err := f.grafana.Reload(ctx, f.cfg.Reload.Path); err != nil {
			return false, fmt.Errorf("reload Grafana: %w", err)
		}

		f.logger.Info("Reloaded Grafana")
	}

	if err := f.target.SetReloaded(); err != nil {
		return reload, err
	}

	f.skipReload = f.grafana == nil || !*f.cfg.Reload.Enabled

	return reload, nil
}

// Resync returns 0, because files only change together with a resource.
func (f *Files) Resync() time.Duration { return 0 }

// PartialError means that some resources could not be used, but the others were.
type PartialError struct{ Err error }

func (e *PartialError) Error() string { return e.Err.Error() }
func (e *PartialError) Unwrap() error { return e.Err }
