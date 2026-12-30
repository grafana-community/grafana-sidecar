package sidecar

import (
	"net/http"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// NewServer creates the server for probes and metrics.
//
//   - /livez succeeds as long as the process runs.
//   - /readyz succeeds after the initial sync.
//   - /healthz is the same as /readyz, as in k8s-sidecar.
func NewServer(addr string, ready func() bool, gatherer prometheus.Gatherer) *http.Server {
	readyz := func(w http.ResponseWriter, _ *http.Request) {
		if !ready() {
			http.Error(w, "NOT READY", http.StatusServiceUnavailable)
			return
		}

		_, _ = w.Write([]byte("OK\n")) //nolint:errcheck // Nobody to tell.
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", readyz)
	mux.HandleFunc("GET /readyz", readyz)
	mux.HandleFunc("GET /livez", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("OK\n")) //nolint:errcheck // Nobody to tell.
	})
	mux.Handle("GET /metrics", promhttp.HandlerFor(gatherer, promhttp.HandlerOpts{}))

	return &http.Server{Addr: addr, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
}
