package provision

import (
	"context"
	"log/slog"

	"github.com/grafana-community/grafana-sidecar/internal/config"
	"github.com/grafana-community/grafana-sidecar/internal/kube"
)

// RemovedFiles deletes the files of a provisioner that is not in the
// configuration anymore.
type RemovedFiles struct{ *Files }

// NewRemovedFiles creates a RemovedFiles. cfg is the last configuration of the
// provisioner.
func NewRemovedFiles(
	cfg *config.Provisioner, downloads config.Downloads, grafana Reloader, logger *slog.Logger,
) (*RemovedFiles, error) {
	empty := *cfg
	empty.Dashboards = nil

	f, err := NewFiles(&empty, downloads, grafana, nil, logger)
	if err != nil {
		return nil, err
	}

	return &RemovedFiles{Files: f}, nil
}

// Publish reloads Grafana if files were deleted, and then forgets the provisioner.
func (r *RemovedFiles) Publish(ctx context.Context) (bool, error) {
	changed, err := r.Files.Publish(ctx)
	if err != nil {
		return changed, err
	}

	return changed, r.target.Forget()
}

// NoSources are the sources of RemovedFiles.
type NoSources struct{}

// Run does nothing.
func (NoSources) Run(context.Context) {}

// HasSynced is always true.
func (NoSources) HasSynced() bool { return true }

// Objects returns nothing.
func (NoSources) Objects() []kube.Object { return nil }
