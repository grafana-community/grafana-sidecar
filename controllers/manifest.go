package controllers

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/grafana/grafana-operator/v5/api/v1beta1"
	grafanaclient "github.com/grafana/grafana-operator/v5/controllers/client"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/yaml"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
)

type GrafanaManifestReconciler struct {
	client.Client
	Grafana *v1beta1.Grafana
}

const (
	LogErrGettingCM     = "Failed to get ConfigMap from API Server"
	LogErrGettingSCT    = "Failed to get Secret from API Server"
	LogErrFinalizingCM  = "Failed to finalize ConfigMap"
	LogErrSyncCM        = "Failed to sync ConfigMap to Grafana"
	LogErrGrafanaClient = "Building Grafana API client"
)

func (r *GrafanaManifestReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx).WithName("ManifestsReconciler").WithName("ConfigMap")
	ctx = logf.IntoContext(ctx, log)
	log.Info("Starting reconciliation")

	cr := &corev1.ConfigMap{}

	err := r.Get(ctx, req.NamespacedName, cr)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}

		log.Error(err, LogErrGettingCM)
		return ctrl.Result{}, fmt.Errorf("%s: %w", LogErrGettingCM, err)
	}

	if cr.GetDeletionTimestamp() != nil {
		if err := r.finalize(ctx, cr); err != nil {
			return ctrl.Result{}, fmt.Errorf("%s: %w", LogErrFinalizingCM, err)
		}

		return ctrl.Result{}, nil
	}

	cl, err := grafanaclient.NewDynamicClient(ctx, r.Client, r.Grafana)
	if err != nil {
		log.Error(err, LogErrGrafanaClient)
		return ctrl.Result{}, fmt.Errorf("%s: %w", LogErrGrafanaClient, err)
	}

	resources := make([]*unstructured.Unstructured, 0, len(cr.Data))
	syncErrors := make(map[string]string)
	for k, v := range cr.Data {
		log.V(1).Info("Syncing manifest", "key", k)

		var manifest v1beta1.GrafanaManifestTemplate
		err := yaml.Unmarshal([]byte(v), &manifest)
		if err != nil {
			syncErrors[syncKey(cr, k)] = err.Error()
			break
		}

		log.V(1).Info("Deserialized manifest", "key", k, "value", manifest)

		resource := manifest.ToUnstructured()
		if resource.GetName() == "" {
			syncErrors[syncKey(cr, k)] = fmt.Sprintf("Required field %s is empty", ".metadata.name")
			break
		}
		if resource.GetAPIVersion() == "" {
			syncErrors[syncKey(cr, k)] = fmt.Sprintf("Required field %s is empty", ".apiVersion")
			break
		}
		if resource.GetKind() == "" {
			syncErrors[syncKey(cr, k)] = fmt.Sprintf("Required field %s is empty", ".kind")
			break
		}
		if resource.GetNamespace() == "" {
			resource.SetNamespace("default")
		}

		err = cl.Apply(ctx, resource)
		if err != nil {
			syncErrors[syncKey(cr, k)] = err.Error()
		}

		resources = append(resources, resource)
	}

	if len(syncErrors) > 0 {
		err = fmt.Errorf("%v", syncErrors)
		log.Error(err, LogErrSyncCM)

		return ctrl.Result{}, fmt.Errorf("%s: %w", LogErrSyncCM, err)
	}

	if cr.Annotations == nil {
		cr.Annotations = make(map[string]string)
	}

	var previous_resources []string
	if cr.Annotations["sidecar.grafana.com"] != "" {
		previous_resources := strings.Split(cr.Annotations["sidecar.grafana.com"], ",")
	}

	for r := range resources {
		fmt.Sprintf("%s/%s", resource.GetNamespace(), resource.GetName())
	}

	strings.Join(resources, ",")

	return ctrl.Result{RequeueAfter: 1 * time.Minute}, nil
}

func syncKey(cr client.Object, key string) string {
	return fmt.Sprintf("%s/%s/%s", cr.GetNamespace(), cr.GetName(), key)
}

// TODO Fix finalize so it actually triggers
// Either track resources separately from the source or add a finalizer
func (r *GrafanaManifestReconciler) finalize(ctx context.Context, cr *corev1.ConfigMap) error {
	log := logf.FromContext(ctx)
	log.Info("Finalizing Manifest")

	cl, err := grafanaclient.NewDynamicClient(ctx, r.Client, r.Grafana)
	if err != nil {
		return fmt.Errorf("%s: %w", LogErrGrafanaClient, err)
	}

	deleteErrors := make(map[string]error)
	for k, v := range cr.Data {
		var manifest *v1beta1.GrafanaManifestTemplate
		err := yaml.Unmarshal([]byte(v), manifest)
		if err != nil {
			deleteErrors[syncKey(cr, k)] = err
			break
		}

		err = cl.DeleteObj(ctx, manifest.ToUnstructured())
		if err != nil {
			deleteErrors[syncKey(cr, k)] = err
		}
	}

	if len(deleteErrors) > 0 {
		return fmt.Errorf("%s: %v", LogErrFinalizingCM, deleteErrors)
	}

	return nil
}

// SetupWithManager registers the controller with the Manager.
func (r *GrafanaManifestReconciler) SetupWithManager(mgr ctrl.Manager) error {
	p, err := predicate.LabelSelectorPredicate(metav1.LabelSelector{
		MatchLabels: map[string]string{"grafana_manifest": "1"},
	})
	if err != nil {
		return err
	}

	return ctrl.NewControllerManagedBy(mgr).
		For(&corev1.ConfigMap{}).
		WithEventFilter(p).
		Complete(r)
}
