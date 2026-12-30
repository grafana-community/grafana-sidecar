// Package grafana talks to the HTTP API of Grafana.
package grafana

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/metadata"
	"k8s.io/client-go/rest"

	"github.com/grafana-community/grafana-sidecar/internal/config"
	"github.com/grafana-community/grafana-sidecar/internal/secretfile"
)

const (
	maxErrorBody  = 1024
	healthTimeout = 5 * time.Second
)

// ErrUnauthorized means that Grafana rejected the credentials. Retrying soon is
// harmful, because Grafana locks the user after a few failed logins.
var ErrUnauthorized = errors.New("grafana rejected the username or password")

// ErrTokenRejected means that Grafana rejected a token. This can't lock a user,
// and a token file is replaced before the token expires.
var ErrTokenRejected = errors.New("grafana rejected the token")

// ErrUnavailable means that Grafana could not be reached at all, for example
// because it is still starting.
var ErrUnavailable = errors.New("grafana is not reachable")

// StatusError is an unexpected response.
type StatusError struct {
	Code   int
	Status string
	Body   string
}

func (e *StatusError) Error() string {
	return strings.TrimSpace(fmt.Sprintf("unexpected status %s: %s", e.Status, e.Body))
}

func oneLine(body []byte) string { return strings.Join(strings.Fields(string(body)), " ") }

// Client is a client for one Grafana instance.
type Client struct {
	baseURL string
	http    *http.Client
	// anonymous sends no credentials.
	anonymous *http.Client
	dynamic   dynamic.Interface
	metadata  metadata.Interface
}

// NewClient creates a Client.
func NewClient(cfg *config.Grafana) (*Client, error) {
	tlsConfig := &tls.Config{InsecureSkipVerify: cfg.InsecureSkipVerify} //nolint:gosec // Explicitly configured.

	if cfg.CAFile != "" {
		pem, err := os.ReadFile(cfg.CAFile)
		if err != nil {
			return nil, fmt.Errorf("read Grafana CA: %w", err)
		}

		tlsConfig.RootCAs = x509.NewCertPool()
		if !tlsConfig.RootCAs.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("no certificate found in %s", cfg.CAFile)
		}
	}

	transport := http.DefaultTransport.(*http.Transport).Clone() //nolint:errcheck,forcetypeassert // Always true.
	transport.TLSClientConfig = tlsConfig

	// A redirect could send the credentials somewhere else.
	noRedirect := func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	httpClient := &http.Client{
		Timeout: cfg.Timeout.Duration, Transport: &authTransport{cfg: cfg, next: transport}, CheckRedirect: noRedirect,
	}
	anonymous := &http.Client{Timeout: cfg.Timeout.Duration, Transport: transport, CheckRedirect: noRedirect}

	baseURL := strings.TrimRight(cfg.URL, "/")

	// The default rate limit is meant for the Kubernetes API and would make
	// hundreds of dashboards take minutes.
	restConfig := &rest.Config{Host: baseURL, QPS: -1}

	dyn, err := dynamic.NewForConfigAndClient(restConfig, httpClient)
	if err != nil {
		return nil, fmt.Errorf("create Grafana client: %w", err)
	}

	meta, err := metadata.NewForConfigAndClient(restConfig, httpClient)
	if err != nil {
		return nil, fmt.Errorf("create Grafana metadata client: %w", err)
	}

	return &Client{baseURL: baseURL, http: httpClient, anonymous: anonymous, dynamic: dyn, metadata: meta}, nil
}

type authTransport struct {
	cfg  *config.Grafana
	next http.RoundTripper
}

func (t *authTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.Header.Set("User-Agent", "grafana-sidecar")

	token, err := secretfile.Lookup(t.cfg.TokenFile, "GRAFANA_API_TOKEN")
	if err != nil {
		return nil, err
	}

	if token != "" {
		if strings.EqualFold(t.cfg.TokenHeader, "Authorization") {
			token = "Bearer " + token
		}

		req.Header.Set(t.cfg.TokenHeader, token)

		return t.send(req, ErrTokenRejected)
	}

	username, err := secretfile.Lookup(t.cfg.UsernameFile, "GRAFANA_API_USERNAME")
	if err != nil {
		return nil, err
	}

	password, err := secretfile.Lookup(t.cfg.PasswordFile, "GRAFANA_API_PASSWORD")
	if err != nil {
		return nil, err
	}

	if username != "" && password != "" {
		req.SetBasicAuth(username, password)
	}

	return t.send(req, ErrUnauthorized)
}

// send marks connection errors, but not timeouts of requests that take long.
func (t *authTransport) send(req *http.Request, unauthorized error) (*http.Response, error) {
	res, err := t.next.RoundTrip(req)
	if err == nil && res.StatusCode == http.StatusUnauthorized {
		// An error, so that it looks the same to all users of the client.
		defer func() { _ = res.Body.Close() }()

		body, _ := io.ReadAll(io.LimitReader(res.Body, maxErrorBody)) //nolint:errcheck // Only for the message.

		return nil, fmt.Errorf("%w: %s", unauthorized, oneLine(body))
	}

	if err == nil || req.Context().Err() != nil {
		return res, err
	}

	return res, fmt.Errorf("%w: %w", ErrUnavailable, err)
}

// Reload makes Grafana read provisioning files again. Grafana answers after it
// has applied them.
func (c *Client) Reload(ctx context.Context, path string) error {
	return c.do(ctx, http.MethodPost, path, nil, nil)
}

// Health returns an error if Grafana or its database is down.
func (c *Client) Health(ctx context.Context) error {
	return do(ctx, c.anonymous, http.MethodGet, c.baseURL, "/api/health", nil, nil)
}

// newRequest creates a request that sends body as JSON unless it is nil.
func newRequest(ctx context.Context, method, address string, body any) (*http.Request, error) {
	var content []byte

	if body != nil {
		var err error
		if content, err = json.Marshal(body); err != nil {
			return nil, fmt.Errorf("encode request: %w", err)
		}
	}

	req, err := http.NewRequestWithContext(ctx, method, address, bytes.NewReader(content))
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}

	req.Header.Set("Accept", "application/json")

	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	return req, nil
}

// do sends a request with credentials.
func (c *Client) do(ctx context.Context, method, path string, body, into any) error {
	return c.CheckTimeout(ctx, do(ctx, c.http, method, c.baseURL, path, body, into))
}

// IsTimeout reports whether Grafana did not answer in time.
func IsTimeout(err error) bool {
	netErr, ok := errors.AsType[net.Error](err)
	return ok && netErr.Timeout()
}

// CheckTimeout returns ErrUnavailable if err is a timeout and Grafana doesn't
// respond at all. Otherwise, only that one request took too long.
func (c *Client) CheckTimeout(ctx context.Context, err error) error {
	if ctx.Err() != nil || errors.Is(err, ErrUnavailable) || !IsTimeout(err) {
		return err
	}

	ctx, cancel := context.WithTimeout(ctx, healthTimeout)
	defer cancel()

	if c.Health(ctx) != nil {
		return fmt.Errorf("%w: %w", ErrUnavailable, err)
	}

	return err
}

func do(ctx context.Context, client *http.Client, method, baseURL, path string, body, into any) error {
	req, err := newRequest(ctx, method, baseURL+path, body)
	if err != nil {
		return err
	}

	res, err := client.Do(req)
	if err != nil {
		return err
	}

	defer func() { _ = res.Body.Close() }()

	if res.StatusCode < 200 || res.StatusCode > 299 {
		return statusError(method, path, res)
	}

	if into == nil {
		_, _ = io.Copy(io.Discard, res.Body) //nolint:errcheck // Lets the connection be reused.
		return nil
	}

	if err := json.NewDecoder(res.Body).Decode(into); err != nil {
		return fmt.Errorf("%s %s: decode response: %w", method, path, err)
	}

	return nil
}

func statusError(method, path string, res *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(res.Body, maxErrorBody)) //nolint:errcheck // Only for the message.

	return fmt.Errorf("%s %s: %w", method, path, &StatusError{
		Code: res.StatusCode, Status: res.Status, Body: oneLine(body),
	})
}

// MinRefreshInterval returns the setting min_refresh_interval, such as "5s".
func (c *Client) MinRefreshInterval(ctx context.Context) (string, error) {
	var settings struct {
		MinRefreshInterval string `json:"minRefreshInterval"`
	}

	err := c.do(ctx, http.MethodGet, "/api/frontend/settings", nil, &settings)

	return settings.MinRefreshInterval, err
}

// PreferredVersion returns the version Grafana prefers for an API group, or ""
// if it doesn't serve the group.
func (c *Client) PreferredVersion(ctx context.Context, group string) (string, error) {
	var g metav1.APIGroup

	err := c.do(ctx, http.MethodGet, "/apis/"+group, nil, &g)
	if isNotFound(err) {
		return "", nil
	}

	return g.PreferredVersion.Version, err
}

// ResourceName returns the plural name of a kind, or "" if Grafana doesn't serve it.
func (c *Client) ResourceName(ctx context.Context, group, version, kind string) (string, error) {
	var list metav1.APIResourceList

	err := c.do(ctx, http.MethodGet, "/apis/"+group+"/"+version, nil, &list)
	if isNotFound(err) {
		return "", nil
	}

	if err != nil {
		return "", err
	}

	for i := range list.APIResources {
		if r := &list.APIResources[i]; r.Kind == kind && !strings.Contains(r.Name, "/") {
			return r.Name, nil
		}
	}

	return "", nil
}

func isNotFound(err error) bool {
	var statusErr *StatusError
	return errors.As(err, &statusErr) && statusErr.Code == http.StatusNotFound
}

// Metadata returns a client that leaves out the content of objects.
func (c *Client) Metadata() metadata.Interface { return c.metadata }

// Dynamic returns a client for the objects of the Grafana API.
func (c *Client) Dynamic() dynamic.Interface { return c.dynamic }
