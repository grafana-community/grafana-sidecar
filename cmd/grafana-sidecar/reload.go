package main

import (
	"context"
	"fmt"
	"log/slog"
	"path/filepath"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"

	"github.com/grafana-community/grafana-sidecar/internal/config"
	"github.com/grafana-community/grafana-sidecar/internal/files"
	"github.com/grafana-community/grafana-sidecar/internal/sidecar"
)

// supervisor runs an engine and replaces it when the configuration changes. That
// is the same as a restart of the sidecar, except that it stays ready.
type supervisor struct {
	load func() (*config.Config, error)
	// interval is how often to look for a change, or 0 for never.
	interval time.Duration
	logger   *slog.Logger

	// registry has the metrics that don't belong to an engine.
	registry   *prometheus.Registry
	successful prometheus.Gauge
	reloadedAt prometheus.Gauge

	cfg *config.Config
	// removed has the provisioners of earlier configurations whose files may
	// still have to be deleted.
	removed []config.Provisioner

	current atomic.Pointer[instance]
	ready   atomic.Bool
}

// instance has its own registry, so that the metrics of removed provisioners
// disappear.
type instance struct {
	engine   *sidecar.Engine
	registry *prometheus.Registry
}

func newSupervisor(
	cfg *config.Config, load func() (*config.Config, error), interval time.Duration, registry *prometheus.Registry,
	logger *slog.Logger,
) *supervisor {
	s := &supervisor{
		load: load, interval: interval, logger: logger, registry: registry, cfg: cfg,
		successful: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "grafana_sidecar_config_last_reload_successful",
			Help: "Whether the configuration file could be used when it was last read.",
		}),
		reloadedAt: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "grafana_sidecar_config_last_reload_success_timestamp_seconds",
			Help: "When the configuration that is in use was loaded.",
		}),
	}

	registry.MustRegister(s.successful, s.reloadedAt)

	return s
}

// start creates the engine for the current configuration.
func (s *supervisor) start(ctx context.Context, reloaded bool) error {
	registry := prometheus.NewRegistry()

	engine, err := newEngine(ctx, s.cfg, engineOptions{reloaded: reloaded, removed: s.removed}, registry, s.logger)
	if err != nil {
		return err
	}

	s.current.Store(&instance{engine: engine, registry: registry})
	s.successful.Set(1)
	s.reloadedAt.SetToCurrentTime()

	return nil
}

// Run syncs until ctx is done. start has to be called before.
func (s *supervisor) Run(ctx context.Context) error {
	for {
		var wg sync.WaitGroup

		engineCtx, stop := context.WithCancel(ctx)
		engine := s.current.Load().engine

		wg.Go(func() { engine.Run(engineCtx) })

		next := s.waitForChange(ctx)

		// The next engine reads the state files, so this one must have ended.
		stop()
		wg.Wait()

		if next == nil {
			return nil
		}

		if err := s.replace(ctx, next); err != nil {
			return fmt.Errorf("reload configuration: %w", err)
		}
	}
}

// Ready stays true while a new configuration is synced for the first time.
// Otherwise, Grafana would get no traffic in the meantime.
func (s *supervisor) Ready() bool {
	if !s.ready.Load() && s.current.Load().engine.Ready() {
		s.ready.Store(true)
	}

	return s.ready.Load()
}

// Gather returns the metrics of the process and the current engine.
func (s *supervisor) Gather() ([]*dto.MetricFamily, error) {
	return prometheus.Gatherers{s.registry, s.current.Load().registry}.Gather()
}

// waitForChange returns the next configuration that can be used, or nil if ctx
// is done. It compares the content instead of watching the file, because
// Kubernetes replaces a symlink next to it.
func (s *supervisor) waitForChange(ctx context.Context) *config.Config {
	if s.interval <= 0 {
		<-ctx.Done()
		return nil
	}

	ticker := time.NewTicker(s.interval)
	defer ticker.Stop()

	lastErr := ""

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}

		// Remembered here, because Ready is only called by probes.
		s.Ready()

		next, err := s.load()
		if err == nil && reflect.DeepEqual(next, s.cfg) {
			s.successful.Set(1)

			lastErr = ""

			continue
		}

		if err == nil {
			err = s.check(ctx, next)
		}

		if err == nil {
			return next
		}

		s.successful.Set(0)

		// It is tried again, because the reason can be another file.
		if err.Error() != lastErr {
			s.logger.Error("Keeping the last configuration, because the new one can't be used", "error", err)

			lastErr = err.Error()
		}
	}
}

// check finds out whether an engine can be created, while the last one still runs.
func (s *supervisor) check(ctx context.Context, cfg *config.Config) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	_, err := newEngine(ctx, cfg, engineOptions{reloaded: true}, prometheus.NewRegistry(), slog.New(slog.DiscardHandler))

	return err
}

func (s *supervisor) replace(ctx context.Context, next *config.Config) error {
	removed, err := removedFiles(slices.Concat(s.removed, s.cfg.Provisioners), next.Provisioners)
	if err != nil {
		return err
	}

	s.cfg, s.removed = next, removed

	if err := s.start(ctx, true); err != nil {
		return err
	}

	s.logger.Info("Configuration reloaded", "provisioners", len(next.Provisioners))

	return nil
}

// removedFiles returns the old provisioners whose files nobody handles anymore.
// If only the name has changed, the new provisioner takes over the files.
func removedFiles(old, current []config.Provisioner) ([]config.Provisioner, error) {
	var removed []config.Provisioner

	for i := range old {
		p := &old[i]
		if !p.WritesFiles() || !files.HasState(p.Folder, p.Name) {
			continue
		}

		successor := slices.IndexFunc(current, func(c config.Provisioner) bool {
			return c.WritesFiles() && filepath.Clean(c.Folder) == filepath.Clean(p.Folder)
		})

		if successor < 0 {
			removed = append(removed, *p)
			continue
		}

		if name := current[successor].Name; name != p.Name {
			if err := files.RenameState(p.Folder, p.Name, name); err != nil {
				return nil, err
			}
		}
	}

	return removed, nil
}
