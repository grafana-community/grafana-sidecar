package main

import (
	"flag"
	"os"

	// Import all Kubernetes client auth plugins (e.g. Azure, GCP, OIDC, etc.)
	// to ensure that exec-entrypoint and run can make use of them.
	"github.com/grafana-community/grafana-sidecar/controllers"
	"github.com/grafana/grafana-operator/v5/api/v1beta1"
	grafanaclient "github.com/grafana/grafana-operator/v5/controllers/client"

	// "go.uber.org/zap/zapcore"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	_ "k8s.io/client-go/plugin/pkg/client/auth"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
}

func main() {
	var metricsAddr string
	var probeAddr string
	var pprofAddr string
	flag.StringVar(&metricsAddr, "metrics-bind-address", ":8080", "The metrics [address]:port")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "The health probe [address]:port")
	flag.StringVar(&pprofAddr, "pprof-bind-address", "", "The pprof [address]:port")
	opts := zap.Options{}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))

	mgrOptions := ctrl.Options{
		Scheme:                 scheme,
		LeaderElection:         false,
		PprofBindAddress:       pprofAddr,
		HealthProbeBindAddress: probeAddr,
		Metrics: metricsserver.Options{
			BindAddress: metricsAddr,
		},
		Controller: config.Controller{
			MaxConcurrentReconciles: 1,
		},
	}

	restConfig := ctrl.GetConfigOrDie()
	mgr, err := ctrl.NewManager(restConfig, mgrOptions)
	if err != nil {
		setupLog.Error(err, "Creating manager")
		os.Exit(1)
	}

	// TODO Read from disk or ConfigMap instead of hardcoding it
	grafana := v1beta1.Grafana{
		Spec: v1beta1.GrafanaSpec{
			Client: &v1beta1.GrafanaClient{
				// UseKubeAuth: true,
				TLS: &v1beta1.TLSConfig{
					InsecureSkipVerify: true,
				},
			},
			Config: map[string]map[string]string{
				"security": { //#nosec G101
					"admin_user":     "admin",
					"admin_password": "RuGdItplSUaVCehFkGYmQ1UKbQWzmXkaesgHfDtw",
				},
			},
			External: &v1beta1.External{
				URL:             "http://127.0.0.1:3000",
				TenantNamespace: "default",
			},
		},
	}
	// NOTE All Grafana-Operator clients rely on .status.adminUrl
	grafana.Status.AdminURL = grafana.Spec.External.URL

	ctx := ctrl.SetupSignalHandler()

	manifestReconciler := &controllers.GrafanaManifestReconciler{
		Client:  mgr.GetClient(),
		Grafana: &grafana,
	}
	if err := manifestReconciler.SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "Creating controller", "controller", "Grafana")
		os.Exit(1)
	}

	// NOTE There might be value in waiting for Grafana to be ready, but the
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		setupLog.Error(err, "Setting up ready check")
		os.Exit(1)
	}
	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "Setting up health check")
		os.Exit(1)
	}

	setupLog.Info("Starting Grafana sidecar")

	if err := mgr.Start(ctx); err != nil {
		setupLog.Error(err, "Sidecar failed")
		os.Exit(1)
	}

	setupLog.Info("Shutting down")
}
