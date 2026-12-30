// Package download fetches files over HTTP.
package download

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/grafana-community/grafana-sidecar/internal/config"
	"github.com/grafana-community/grafana-sidecar/internal/secretfile"
)

const (
	parallel = 8
	// budget bounds how long unreachable servers can delay everything else. It
	// is longer if a single download may take longer.
	budget  = 30 * time.Second
	maxSize = 32 << 20

	maxRedirects = 10
)

// Client downloads files and caches them for the refresh interval.
type Client struct {
	cfg   config.Downloads
	http  *http.Client
	cache map[string]entry
}

type entry struct {
	data    []byte
	fetched time.Time
}

// Request describes a download.
type Request struct {
	// URL and the values of Headers may contain references for secretfile.Expand.
	// Without Headers, the URL is used as it is, together with the configured
	// credentials.
	URL     string
	Headers map[string]string
	// Convert checks and changes the content. If it fails, the download failed.
	Convert func([]byte) ([]byte, error)
	// Immutable content is downloaded only once.
	Immutable bool
}

// Result of a single download. Data can be set together with Err, if an
// earlier download succeeded.
type Result struct {
	Data []byte
	Err  error
}

// New creates a Client.
func New(cfg config.Downloads) *Client {
	transport := http.DefaultTransport.(*http.Transport).Clone() //nolint:errcheck,forcetypeassert // Always true.
	transport.TLSClientConfig = &tls.Config{
		InsecureSkipVerify: cfg.InsecureSkipVerify, //nolint:gosec // Explicitly configured.
	}

	return &Client{
		cfg:   cfg,
		http:  &http.Client{Timeout: cfg.Timeout.Duration, Transport: transport, CheckRedirect: checkRedirect},
		cache: map[string]entry{},
	}
}

// checkRedirect removes the headers of a Request as soon as a redirect led to
// another host or to clear text. The standard library only does that for
// well-known headers, and it considers subdomains to be the same host.
func checkRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= maxRedirects {
		return errors.New("too many redirects")
	}

	first := via[0]

	// The standard library puts the previous URL there, which can contain a token.
	if first.Header.Get("Referer") == "" {
		req.Header.Del("Referer")
	}

	leaves := func(r *http.Request) bool {
		return r.URL.Host != first.URL.Host || (first.URL.Scheme != r.URL.Scheme && r.URL.Scheme != "https")
	}

	if leaves(req) || slices.ContainsFunc(via, leaves) {
		for name := range first.Header {
			if name != "Accept" {
				req.Header.Del(name)
			}
		}
	}

	return nil
}

// FetchAll returns the results of all requests under the same keys and forgets
// earlier downloads whose key is missing.
func (c *Client) FetchAll(ctx context.Context, requests map[string]Request) map[string]Result {
	ctx, cancel := context.WithTimeout(ctx, max(budget, c.cfg.Timeout.Duration))
	defer cancel()

	var (
		mu    sync.Mutex
		wg    sync.WaitGroup
		slots = make(chan struct{}, parallel)
	)

	results := make(map[string]Result, len(requests))
	cache := make(map[string]entry, len(requests))

	// The random order of the map lets every request have a turn, even if some
	// always use up the budget.
	for key, req := range requests {
		cached, ok := c.cache[key]
		if ok {
			mu.Lock()
			cache[key] = cached
			mu.Unlock()
		}

		refresh := c.cfg.RefreshInterval.Duration
		if ok && (req.Immutable || refresh == 0 || time.Since(cached.fetched) < refresh) {
			mu.Lock()
			results[key] = Result{Data: cached.data}
			mu.Unlock()

			continue
		}

		wg.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()

			data, err := c.fetch(ctx, req)

			mu.Lock()
			defer mu.Unlock()

			if err != nil {
				results[key] = Result{Data: cached.data, Err: err}
				return
			}

			results[key] = Result{Data: data}
			cache[key] = entry{data: data, fetched: time.Now()}
		})
	}

	wg.Wait()

	c.cache = cache

	return results
}

// fetch never includes the URL in an error, because it can contain credentials.
func (c *Client) fetch(ctx context.Context, r Request) ([]byte, error) {
	rawURL := r.URL

	if r.Headers != nil {
		var err error
		if rawURL, err = secretfile.Expand(rawURL); err != nil {
			return nil, err
		}
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSpace(rawURL), http.NoBody)
	if err != nil || (req.URL.Scheme != "http" && req.URL.Scheme != "https") {
		return nil, errors.New("not a valid http or https URL")
	}

	for name, value := range r.Headers {
		if value, err = secretfile.Expand(value); err != nil {
			return nil, err
		}

		req.Header.Set(name, value)
	}

	if r.Headers == nil && req.URL.User == nil {
		username, err := secretfile.Lookup(c.cfg.UsernameFile, "URL_USERNAME")
		if err != nil {
			return nil, err
		}

		password, err := secretfile.Lookup(c.cfg.PasswordFile, "URL_PASSWORD")
		if err != nil {
			return nil, err
		}

		if username != "" && password != "" {
			req.SetBasicAuth(username, password)
		}
	}

	res, err := c.http.Do(req)
	if err != nil {
		if urlErr, ok := errors.AsType[*url.Error](err); ok {
			err = urlErr.Err
		}

		return nil, fmt.Errorf("download: %w", err)
	}

	defer func() { _ = res.Body.Close() }()

	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("download: unexpected status %s", res.Status)
	}

	data, err := io.ReadAll(io.LimitReader(res.Body, maxSize+1))
	if err != nil {
		return nil, fmt.Errorf("download: %w", err)
	}

	if len(data) > maxSize {
		return nil, fmt.Errorf("download: larger than %d bytes", maxSize)
	}

	if r.Convert != nil {
		return r.Convert(data)
	}

	return data, nil
}
