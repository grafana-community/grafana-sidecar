// Command grafana-sidecar provisions Grafana from ConfigMaps and Secrets.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"runtime/debug"
	"slices"
	"syscall"
	"time"

	"github.com/KimMachineGun/automemlimit/memlimit"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"k8s.io/klog/v2"

	"github.com/grafana-community/grafana-sidecar/internal/config"
	"github.com/grafana-community/grafana-sidecar/internal/grafana"
	"github.com/grafana-community/grafana-sidecar/internal/kube"
	"github.com/grafana-community/grafana-sidecar/internal/provision"
	"github.com/grafana-community/grafana-sidecar/internal/sidecar"
)

// version is set by the linker.
var version = "dev"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx, os.Args[1:], os.Stdout)

	stop()

	if err != nil && !errors.Is(err, flag.ErrHelp) {
		fmt.Fprintln(os.Stderr, "grafana-sidecar:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, out io.Writer) error {
	flags := flag.NewFlagSet("grafana-sidecar", flag.ContinueOnError)
	configFile := flags.String("config.file", "/etc/grafana-sidecar/config.yaml", "Path to the configuration file.")
	checkConfig := flags.Bool("config.check", false, "Validate the configuration file and exit.")
	reloadInterval := flags.Duration("config.reload-interval", 10*time.Second,
		"How often to look for changes of the configuration file. 0 disables it.")
	once := flags.Bool("once", false, "Write all files once and exit, without contacting Grafana. For init containers.")
	listen := flags.String("web.listen-address", ":8080", "Address of the health and metrics endpoints.")
	logLevel := flags.String("log.level", "info", "Log level: debug, info, warn or error.")
	logFormat := flags.String("log.format", "json", "Log format: json or logfmt.")
	showVersion := flags.Bool("version", false, "Print the version and exit.")

	if err := flags.Parse(args); err != nil {
		return err
	}

	if flags.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q", flags.Arg(0))
	}

	if *showVersion {
		_, err := fmt.Fprintln(out, versionString())
		return err
	}

	logger, err := newLogger(out, *logLevel, *logFormat)
	if err != nil {
		return err
	}

	klog.SetSlogLogger(logger.With("component", "client-go"))

	load := func() (*config.Config, error) { return config.Load(*configFile, kube.PodNamespace()) }

	cfg, err := load()
	if err != nil {
		return err
	}

	if *checkConfig {
		logger.Info("Configuration is valid")
		return nil
	}

	// Checked again regularly, because Kubernetes can resize a running container.
	// An error is logged and not fatal.
	_, _ = memlimit.Set( //nolint:errcheck // See above.
		memlimit.WithLogger(logger), memlimit.WithRefreshInterval(ctx, time.Minute))

	logger.Info("Starting", "version", versionString(), "provisioners", len(cfg.Provisioners))

	registry := prometheus.NewRegistry()
	registry.MustRegister(
		collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))

	if *once {
		engine, err := newEngine(ctx, cfg, engineOptions{once: true}, registry, logger)
		if err != nil {
			return err
		}

		return engine.RunOnce(ctx)
	}

	s := newSupervisor(cfg, load, *reloadInterval, registry, logger)
	if err := s.start(ctx, false); err != nil {
		return err
	}

	return serve(ctx, s, *listen, logger)
}

type engineOptions struct {
	// once is set for init containers.
	once bool
	// reloaded is set if the engine replaces another one.
	reloaded bool
	// removed has provisioners whose files are deleted.
	removed []config.Provisioner
}

func newEngine(
	ctx context.Context, cfg *config.Config, opts engineOptions, registry prometheus.Registerer, logger *slog.Logger,
) (*sidecar.Engine, error) {
	var (
		kubeClient *kube.Client
		events     *kube.Events
		err        error
	)

	if slices.ContainsFunc(cfg.Provisioners, func(p config.Provisioner) bool { return p.Resource != config.ResourceNone }) {
		if kubeClient, err = kube.NewClient(cfg.Kubernetes.InsecureSkipVerify); err != nil {
			return nil, err
		}

		// An init container ends before the events are sent. The normal one finds
		// the same failures.
		if cfg.Kubernetes.Events && !opts.once {
			events = kube.NewEvents(ctx, kubeClient)
		}
	}

	grafanaClient, err := grafana.NewClient(&cfg.Grafana)
	if err != nil {
		return nil, err
	}

	claims := &provision.Registry{}
	engine := sidecar.NewEngine(cfg.Sync.Debounce.Duration, cfg.Sync.MaxDelay.Duration, registry, logger)

	// They come first, because another provisioner may write the same files.
	for i := range opts.removed {
		if err := addRemoved(engine, &opts.removed[i], cfg.Downloads, grafanaClient, logger); err != nil {
			return nil, err
		}
	}

	for i := range cfg.Provisioners {
		p := new(cfg.Provisioners[i])
		if opts.reloaded {
			// Grafana may be running already and not know a new folder.
			p.Reload.Initial = new(true)
		}

		log := logger.With("provisioner", p.Name)

		var provisioner sidecar.Provisioner

		switch {
		case !p.WritesFiles() && opts.once:
			log.Info("Skipping provisioner, because it needs a running Grafana")
			continue
		case p.Type == config.TypeAdminPassword:
			provisioner = provision.NewAdminPassword(grafanaClient, log)
		case p.Type == config.TypeDashboards && !p.WritesFiles():
			provisioner = provision.NewDashboards(p, cfg.Downloads, grafanaClient, claims, events, log)
		case !p.WritesFiles():
			provisioner = provision.NewManifests(p, grafanaClient, claims, events, log)
		default:
			var reloader provision.Reloader
			if !opts.once {
				reloader = grafanaClient
			}

			if provisioner, err = provision.NewFiles(p, cfg.Downloads, reloader, events, log); err != nil {
				return nil, fmt.Errorf("provisioner %s: %w", p.Name, err)
			}
		}

		err := engine.Add(p.Name, provisioner, log, func(onChange, onError func()) (sidecar.Sources, error) {
			if p.Type == config.TypeAdminPassword {
				return provision.NewAdminCredentials(onChange), nil
			}

			return kube.NewSources(kubeClient, p, log, onChange, onError)
		})
		if err != nil {
			return nil, fmt.Errorf("provisioner %s: %w", p.Name, err)
		}
	}

	// Grafana reads files itself when it starts.
	if slices.ContainsFunc(cfg.Provisioners, func(p config.Provisioner) bool { return !p.WritesFiles() }) {
		engine.CheckGrafana(grafanaClient.Health)
	}

	return engine, nil
}

func addRemoved(
	engine *sidecar.Engine, p *config.Provisioner, downloads config.Downloads, client *grafana.Client, logger *slog.Logger,
) error {
	// The name can be in use again, with another folder.
	name := p.Name + " (removed)"
	log := logger.With("provisioner", name)

	provisioner, err := provision.NewRemovedFiles(p, downloads, client, log)
	if err != nil {
		return fmt.Errorf("provisioner %s: %w", name, err)
	}

	return engine.Add(name, provisioner, log, func(func(), func()) (sidecar.Sources, error) {
		return provision.NoSources{}, nil
	})
}

func serve(
	ctx context.Context, s *supervisor, listen string, logger *slog.Logger,
) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", listen)
	if err != nil {
		return fmt.Errorf("start health endpoint: %w", err)
	}

	server := sidecar.NewServer(listen, s.Ready, s)

	go func() {
		if err := server.Serve(listener); !errors.Is(err, http.ErrServerClosed) {
			cancel(fmt.Errorf("health endpoint: %w", err))
		}
	}()

	runErr := s.Run(ctx)

	logger.Info("Stopping")

	shutdownCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer stop()

	_ = server.Shutdown(shutdownCtx) //nolint:errcheck // The process ends anyway.

	if runErr != nil {
		return runErr
	}

	if err := context.Cause(ctx); !errors.Is(err, context.Canceled) {
		return err
	}

	return nil
}

func newLogger(out io.Writer, level, format string) (*slog.Logger, error) {
	var l slog.Level
	if err := l.UnmarshalText([]byte(level)); err != nil {
		return nil, fmt.Errorf("unknown log level %q", level)
	}

	opts := &slog.HandlerOptions{Level: l}

	switch format {
	case "json":
		return slog.New(slog.NewJSONHandler(out, opts)), nil
	case "logfmt":
		return slog.New(slog.NewTextHandler(out, opts)), nil
	default:
		return nil, fmt.Errorf("unknown log format %q, expected json or logfmt", format)
	}
}

func versionString() string {
	if info, ok := debug.ReadBuildInfo(); ok && version == "dev" {
		for _, s := range info.Settings {
			if s.Key == "vcs.revision" {
				return version + "-" + s.Value
			}
		}
	}

	return version
}
