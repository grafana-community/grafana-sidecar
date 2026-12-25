// Package provision turns ConfigMaps and Secrets into Grafana configuration.
package provision

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"os/exec"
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
	urlSuffix     = ".url"
	scriptTimeout = 5 * time.Minute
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
	logger    *slog.Logger

	dashboards    map[string]download.Request
	refresh       bool
	scriptPending bool
	skipReload    bool
}

// NewFiles creates a Files provisioner. Without a Reloader, Grafana is assumed
// to start later and is never reloaded.
func NewFiles(
	cfg *config.Provisioner, downloads config.Downloads, grafana Reloader, logger *slog.Logger,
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
		logger:    logger,

		dashboards: dashboards,
		// If there is a state already, Grafana may have started with it, so
		// changes since then need a reload even if this is the first sync.
		skipReload: grafana == nil || !*cfg.Reload.Enabled || (!*cfg.Reload.Initial && target.Fresh()),
	}, nil
}

type file struct {
	path string
	data []byte
	// download is the key of the download that provides the data, if any.
	download string
	request  download.Request
	// origin describes for logs and errors where the file comes from.
	origin string
}

// Stage writes all files. It is idempotent.
func (f *Files) Stage(ctx context.Context, objects []kube.Object) error {
	wanted := f.collect(objects)

	requests := map[string]download.Request{}
	f.refresh = false

	for _, w := range wanted {
		if w.download != "" {
			requests[w.download] = w.request
			f.refresh = f.refresh || !w.request.Immutable
		}
	}

	downloaded := f.client.FetchAll(ctx, requests)

	desired, keep := make(map[string][]byte, len(wanted)), map[string]bool{}

	var errs []error

	for path, w := range wanted {
		if w.download == "" {
			desired[path] = w.data
			continue
		}

		result := downloaded[w.download]
		if result.Err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", w.origin, result.Err))
		}

		if result.Data == nil {
			// Keep what an earlier run of the sidecar downloaded.
			keep[path] = true
		} else {
			desired[path] = result.Data
		}
	}

	err := f.target.Apply(desired, keep)

	if f.target.ReloadPending() && f.cfg.Script != "" {
		f.scriptPending = true
	}

	var pathErr *files.PathError
	if err != nil && !errors.As(err, &pathErr) {
		return err
	}

	if err != nil {
		errs = append(errs, err)
	}

	if len(errs) > 0 {
		return &PartialError{Err: errors.Join(errs...)}
	}

	return nil
}

// collect maps every path to what provides it: a dashboard of the configuration
// or else the oldest object.
func (f *Files) collect(objects []kube.Object) map[string]file {
	wanted := map[string]file{}

	for path, req := range f.dashboards {
		wanted[path] = file{path: path, download: "dashboard " + path, request: req, origin: "dashboard " + path}
	}

	add := func(obj *kube.Object, key string, data []byte) {
		w := file{data: data, origin: fmt.Sprintf("key %s of %s", key, obj)}
		filename := key

		if name, ok := strings.CutSuffix(key, urlSuffix); ok && *f.downloads.Enabled {
			w.request.URL, w.data, filename = string(data), nil, name
			w.download = "url " + w.request.URL

			if strings.TrimSpace(w.request.URL) == "" {
				f.logger.Error("Skipping key without a URL", "resource", obj.String(), "key", key)
				return
			}
		}

		if f.cfg.UniqueFilenames {
			filename = fmt.Sprintf("namespace_%s.%s_%s.%s", obj.Namespace, obj.Kind, obj.Name, filename)
		}

		var err error
		if w.path, err = f.target.Resolve(f.folder(obj), filename); err != nil {
			f.logger.Error("Skipping key", "resource", obj.String(), "key", key, "error", err)
			return
		}

		if other, ok := wanted[w.path]; ok {
			f.logger.Warn("The same file is provided more than once",
				"path", w.path, "used", other.origin, "ignored", w.origin)

			return
		}

		wanted[w.path] = w
	}

	for i := range objects {
		obj := &objects[i]
		if len(obj.Text)+len(obj.Binary) == 0 {
			f.logger.Warn("Resource has no data", "resource", obj.String())
		}

		for _, key := range slices.Sorted(maps.Keys(obj.Text)) {
			add(obj, key, []byte(obj.Text[key]))
		}

		for _, key := range slices.Sorted(maps.Keys(obj.Binary)) {
			add(obj, key, obj.Binary[key])
		}
	}

	return wanted
}

func (f *Files) folder(obj *kube.Object) string {
	folder := obj.Annotations[f.cfg.FolderAnnotation]
	if f.cfg.FolderPerNamespace && !filepath.IsAbs(folder) {
		folder = filepath.Join(obj.Namespace, folder)
	}

	return folder
}

// Publish runs the script and reloads Grafana if files changed. It returns
// whether Grafana was reloaded.
func (f *Files) Publish(ctx context.Context) (bool, error) {
	if !f.target.ReloadPending() {
		return false, nil
	}

	if f.scriptPending {
		f.scriptPending = false

		if err := f.runScript(ctx); err != nil {
			// Grafana should still get the files.
			f.logger.Error("Script failed", "script", f.cfg.Script, "error", err)
		}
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

func (f *Files) runScript(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, scriptTimeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, f.cfg.Script) //nolint:gosec // The script is given by the operator.
	if info, err := os.Stat(f.cfg.Script); err == nil && info.Mode()&0o111 == 0 {
		cmd = exec.CommandContext(ctx, "sh", f.cfg.Script) //nolint:gosec // See above.
	}

	// Don't wait for background processes of the script.
	cmd.WaitDelay = time.Second

	out, err := cmd.CombinedOutput()
	f.logger.Info("Ran script", "script", f.cfg.Script, "output", strings.TrimSpace(string(out)))

	return err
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
