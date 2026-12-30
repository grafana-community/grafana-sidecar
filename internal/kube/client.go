// Package kube reads ConfigMaps and Secrets from the Kubernetes API.
package kube

import (
	"fmt"
	"os"
	"strings"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/metadata"
	"k8s.io/client-go/tools/clientcmd"
)

const (
	namespaceFile = "/var/run/secrets/kubernetes.io/serviceaccount/namespace"
	userAgent     = "grafana-sidecar"
)

// Client reads metadata and content separately, because the content of all
// objects together can be large.
type Client struct {
	Content  kubernetes.Interface
	Metadata metadata.Interface
}

// NewClient uses KUBECONFIG or ~/.kube/config if present and the service
// account of the pod otherwise.
func NewClient(insecureSkipVerify bool) (*Client, error) {
	cfg, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
		clientcmd.NewDefaultClientConfigLoadingRules(), nil).ClientConfig()
	if err != nil {
		return nil, fmt.Errorf("load Kubernetes client configuration: %w", err)
	}

	cfg.UserAgent = userAgent

	if insecureSkipVerify {
		cfg.Insecure = true
		// client-go rejects a CA together with Insecure.
		cfg.CAData = nil
		cfg.CAFile = ""
	}

	// Every object needs a request at startup. The API server has its own limits.
	cfg.QPS = -1

	content, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("create Kubernetes client: %w", err)
	}

	meta, err := metadata.NewForConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("create Kubernetes metadata client: %w", err)
	}

	return &Client{Content: content, Metadata: meta}, nil
}

// PodNamespace returns the namespace the sidecar runs in, or "" if unknown.
func PodNamespace() string {
	if ns := os.Getenv("POD_NAMESPACE"); ns != "" {
		return ns
	}

	raw, err := os.ReadFile(namespaceFile)
	if err != nil {
		return ""
	}

	return strings.TrimSpace(string(raw))
}
