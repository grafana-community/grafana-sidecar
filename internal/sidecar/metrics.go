package sidecar

import (
	"github.com/prometheus/client_golang/prometheus"
)

const (
	resultSuccess = "success"
	resultError   = "error"

	provisionerName = "provisioner"
)

type metrics struct {
	stages      *prometheus.CounterVec
	publishes   *prometheus.CounterVec
	lastSuccess *prometheus.GaugeVec
	resources   *prometheus.GaugeVec
	kubeErrors  *prometheus.CounterVec
}

func newMetrics(reg prometheus.Registerer) *metrics {
	const namespace = "grafana_sidecar"

	m := &metrics{
		stages: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace, Name: "syncs_total",
			Help: "Number of times the resources of a provisioner were collected and written.",
		}, []string{provisionerName, "result"}),
		publishes: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace, Name: "publishes_total",
			Help: "Number of times Grafana was changed, by a reload or by applying manifests.",
		}, []string{provisionerName, "result"}),
		lastSuccess: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Namespace: namespace, Name: "last_success_timestamp_seconds",
			Help: "When a provisioner was last completely in sync.",
		}, []string{provisionerName}),
		resources: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Namespace: namespace, Name: "resources",
			Help: "Number of ConfigMaps and Secrets a provisioner selects.",
		}, []string{provisionerName}),
		kubeErrors: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace, Name: "kubernetes_errors_total",
			Help: "Number of failed list and watch requests to the Kubernetes API.",
		}, []string{provisionerName}),
	}

	reg.MustRegister(m.stages, m.publishes, m.lastSuccess, m.resources, m.kubeErrors)

	return m
}

func (m *metrics) init(provisioner string) {
	for _, result := range []string{resultSuccess, resultError} {
		m.stages.WithLabelValues(provisioner, result)
		m.publishes.WithLabelValues(provisioner, result)
	}

	m.kubeErrors.WithLabelValues(provisioner)
}

func count(counter *prometheus.CounterVec, provisioner string, err error) {
	result := resultSuccess
	if err != nil {
		result = resultError
	}

	counter.WithLabelValues(provisioner, result).Inc()
}
