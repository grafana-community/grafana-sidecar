// Package download fetches the content of "*.url" keys.
package download

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/grafana-community/grafana-sidecar/internal/config"
	"github.com/grafana-community/grafana-sidecar/internal/secretfile"
)

const (
	parallel = 8
	// budget bounds how long unreachable servers can delay everything else.
	budget  = 30 * time.Second
	maxSize = 32 << 20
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
		http:  &http.Client{Timeout: cfg.Timeout.Duration, Transport: transport},
		cache: map[string]entry{},
	}
}

// FetchAll returns the content of all URLs and forgets those not asked for.
func (c *Client) FetchAll(ctx context.Context, urls map[string]bool) map[string]Result {
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()

	var (
		mu    sync.Mutex
		wg    sync.WaitGroup
		slots = make(chan struct{}, parallel)
	)

	results := make(map[string]Result, len(urls))
	cache := make(map[string]entry, len(urls))

	// The random order of the map lets every URL have a turn, even if some
	// always use up the budget.
	for u := range urls {
		cached, ok := c.cache[u]
		if ok {
			cache[u] = cached
		}

		refresh := c.cfg.RefreshInterval.Duration
		if ok && (refresh == 0 || time.Since(cached.fetched) < refresh) {
			mu.Lock()
			results[u] = Result{Data: cached.data}
			mu.Unlock()

			continue
		}

		wg.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()

			data, err := c.fetch(ctx, u)

			mu.Lock()
			defer mu.Unlock()

			if err != nil {
				results[u] = Result{Data: cached.data, Err: err}
				return
			}

			results[u] = Result{Data: data}
			cache[u] = entry{data: data, fetched: time.Now()}
		})
	}

	wg.Wait()

	c.cache = cache

	return results
}

// fetch never includes the URL in an error, because it can contain credentials.
func (c *Client) fetch(ctx context.Context, rawURL string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSpace(rawURL), http.NoBody)
	if err != nil || (req.URL.Scheme != "http" && req.URL.Scheme != "https") {
		return nil, errors.New("not a valid http or https URL")
	}

	if req.URL.User == nil {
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

	return data, nil
}
