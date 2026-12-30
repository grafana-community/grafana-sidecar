// Package sidecar decides when resources are synced to Grafana.
package sidecar

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/grafana-community/grafana-sidecar/internal/files"
	"github.com/grafana-community/grafana-sidecar/internal/grafana"
	"github.com/grafana-community/grafana-sidecar/internal/kube"
	"github.com/grafana-community/grafana-sidecar/internal/provision"
)

const (
	minBackoff = time.Second
	maxBackoff = time.Minute
	// authBackoff applies to the whole Grafana instance. Grafana locks a user
	// for five minutes after five failed logins within that time.
	authBackoff = 5 * time.Minute
	// unavailableBackoff is short, because Grafana usually is just starting.
	unavailableBackoff = 10 * time.Second
	// initialWait is how long the first sync waits for all provisioners, so
	// that they are handled in order.
	initialWait  = 10 * time.Second
	syncedPeriod = 50 * time.Millisecond
	// onceWait is how long RunOnce lets requests to Kubernetes fail.
	onceWait = time.Minute

	checkInterval = 3 * time.Second
	checkTimeout  = 5 * time.Second
)

// Provisioner brings a complete set of resources to Grafana.
type Provisioner interface {
	// Stage does everything that does not need Grafana.
	Stage(ctx context.Context, objects []kube.Object) error
	// Publish makes Grafana use what was staged. It does nothing if Grafana is
	// up to date and returns whether it changed something.
	Publish(ctx context.Context) (bool, error)
	// Resync returns how often to run without a change, or 0 for never.
	Resync() time.Duration
}

// Sources provides the resources of a provisioner.
type Sources interface {
	Run(ctx context.Context)
	HasSynced() bool
	Objects() []kube.Object
}

// Engine runs all provisioners in a single loop. Changes only mark a
// provisioner as dirty. Once they calm down, the loop stages the complete
// current state of all dirty provisioners and then publishes it in order. A
// burst of changes therefore leads to one reload, and a change that is missed
// or fails is made up for by the next sync.
type Engine struct {
	debounce time.Duration
	maxDelay time.Duration
	logger   *slog.Logger
	metrics  *metrics

	units []*unit
	wake  chan struct{}
	check func(ctx context.Context) error

	// blockedUntil is set if no request to Grafana can succeed, no matter for
	// which provisioner.
	blockedUntil time.Time
	blockBackoff time.Duration
}

type unit struct {
	name        string
	provisioner Provisioner
	sources     Sources
	logger      *slog.Logger

	// Only used by the loop.
	retryAt  time.Time
	backoff  time.Duration
	resyncAt time.Time
	// stageErr is the result of the last Stage, which is repeated after an error.
	stageErr error

	// readFailed is set if a request to Kubernetes has failed.
	readFailed atomic.Bool

	mu         sync.Mutex
	synced     bool
	staged     bool
	firstDirty time.Time
	lastDirty  time.Time
}

// NewEngine creates an Engine without provisioners.
func NewEngine(debounce, maxDelay time.Duration, reg prometheus.Registerer, logger *slog.Logger) *Engine {
	return &Engine{
		debounce: debounce,
		maxDelay: max(debounce, maxDelay),
		logger:   logger,
		metrics:  newMetrics(reg),
		wake:     make(chan struct{}, 1),
	}
}

// Add registers a provisioner. newSources receives the callbacks for changes
// and errors. Provisioners are handled in the order they were added.
func (e *Engine) Add(
	name string, p Provisioner, logger *slog.Logger, newSources func(onChange, onError func()) (Sources, error),
) error {
	u := &unit{name: name, provisioner: p, logger: logger}

	sources, err := newSources(
		func() {
			u.markDirty(time.Now())
			e.notify()
		},
		func() {
			u.readFailed.Store(true)
			e.metrics.kubeErrors.WithLabelValues(name).Inc()
		},
	)
	if err != nil {
		return err
	}

	u.sources = sources
	e.units = append(e.units, u)
	e.metrics.init(name)

	return nil
}

// CheckGrafana makes Run call check regularly and sync everything again after an
// outage, because Grafana can lose its database when it restarts.
func (e *Engine) CheckGrafana(check func(ctx context.Context) error) { e.check = check }

func (e *Engine) runChecks(ctx context.Context) {
	ticker := time.NewTicker(checkInterval)
	defer ticker.Stop()

	down := false

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}

		checkCtx, cancel := context.WithTimeout(ctx, checkTimeout)
		err := e.check(checkCtx)

		cancel()

		if err == nil && down {
			e.logger.Info("Grafana is back, syncing everything again")

			for _, u := range e.units {
				u.markDirty(time.Now())
			}

			e.notify()
		}

		down = err != nil
	}
}

func (e *Engine) notify() {
	select {
	case e.wake <- struct{}{}:
	default:
	}
}

// Ready reports whether all provisioners have staged their resources once.
// It doesn't wait for Grafana, which may in turn wait for the sidecar.
func (e *Engine) Ready() bool {
	for _, u := range e.units {
		if !u.isStaged() {
			return false
		}
	}

	return true
}

// Run syncs until ctx is done.
func (e *Engine) Run(ctx context.Context) {
	stop := e.start(ctx)
	defer stop()

	if e.check != nil {
		var wg sync.WaitGroup
		defer wg.Wait()

		wg.Go(func() { e.runChecks(ctx) })
	}

	e.waitForSync(ctx, initialWait)

	for ctx.Err() == nil {
		next := e.round(ctx, time.Now())

		var timer <-chan time.Time
		if !next.IsZero() {
			timer = time.After(time.Until(next))
		}

		select {
		case <-ctx.Done():
		case <-e.wake:
		case <-timer:
		}
	}
}

// RunOnce syncs all provisioners once. It is meant for init containers, so it
// fails if something can't be read or written. A failed download is no error.
func (e *Engine) RunOnce(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)

	stop := e.start(ctx)
	defer func() {
		cancel()
		stop()
	}()

	for !e.allSynced() {
		e.waitForSync(ctx, onceWait)

		if err := ctx.Err(); err != nil {
			return err
		}

		for _, u := range e.units {
			if !u.isSynced() && u.readFailed.Load() {
				return fmt.Errorf("provisioner %s can't read from Kubernetes, see the log for details", u.name)
			}
		}
	}

	e.round(ctx, time.Now())

	if err := ctx.Err(); err != nil {
		return err
	}

	for _, u := range e.units {
		var pathErr *files.PathError
		if errors.As(u.stageErr, &pathErr) || !u.isStaged() {
			return fmt.Errorf("provisioner %s could not be synced: %w", u.name, u.stageErr)
		}
	}

	return nil
}

// start reads from Kubernetes in the background. The returned function waits
// until that has ended, which requires that ctx is done.
func (e *Engine) start(ctx context.Context) func() {
	var wg sync.WaitGroup

	for _, u := range e.units {
		wg.Go(func() { u.sources.Run(ctx) })
		wg.Go(func() {
			ticker := time.NewTicker(syncedPeriod)
			defer ticker.Stop()

			for !u.sources.HasSynced() {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
				}
			}

			u.mu.Lock()
			u.synced = true
			u.mu.Unlock()
			e.notify()
		})
	}

	return wg.Wait
}

// waitForSync waits until everything was read from Kubernetes once, at most
// for the given time.
func (e *Engine) waitForSync(ctx context.Context, timeout time.Duration) {
	timer := time.After(timeout)

	for !e.allSynced() {
		select {
		case <-ctx.Done():
			return
		case <-timer:
			return
		case <-e.wake:
		}
	}
}

func (e *Engine) allSynced() bool {
	for _, u := range e.units {
		if !u.isSynced() {
			return false
		}
	}

	return true
}

// round handles all provisioners that are due and returns when to run again.
func (e *Engine) round(ctx context.Context, now time.Time) time.Time {
	var due []*unit

	calm := e.calmAt()

	for _, u := range e.units {
		if at, ok := u.dueAt(calm); ok && !at.After(now) {
			due = append(due, u)
		}
	}

	for _, u := range due {
		// If only Grafana failed, the last stage is still good.
		if u.needsStage(now) {
			u.stageErr = e.stage(ctx, u)
			// Not postponed by failures of Grafana, because Stage also refreshes
			// downloads.
			u.resyncAt = time.Time{}

			if resync := u.provisioner.Resync(); resync > 0 {
				u.resyncAt = time.Now().Add(resync)
			}
		}
	}

	unavailable := false

	for _, u := range due {
		if ctx.Err() != nil {
			return time.Time{}
		}

		err := e.publish(ctx, u)
		e.finish(u, err)

		if errors.Is(err, errUnavailable) {
			unavailable = true
		}
	}

	if unavailable {
		// Grafana can come back with an empty database. Then a provisioner must
		// not run before those it depends on.
		for _, u := range e.units {
			if u.isStaged() {
				u.retryAt = e.blockedUntil
			}
		}
	}

	if !time.Now().Before(e.blockedUntil) {
		e.blockBackoff = 0
	}

	return e.next()
}

func (e *Engine) stage(ctx context.Context, u *unit) error {
	// Changes from here on are not necessarily part of the objects.
	u.clearDirty()

	objects := u.sources.Objects()
	e.metrics.resources.WithLabelValues(u.name).Set(float64(len(objects)))

	err := u.provisioner.Stage(ctx, objects)
	count(e.metrics.stages, u.name, err)

	if err != nil && ctx.Err() == nil {
		u.logger.Error("Sync failed", "error", err)
	}

	var partial *provision.PartialError
	if err == nil || errors.As(err, &partial) {
		u.mu.Lock()
		first := !u.staged
		u.staged = true
		u.mu.Unlock()

		if first {
			u.logger.Info("Initial sync done", "resources", len(objects))
		}
	}

	return err
}

func (e *Engine) publish(ctx context.Context, u *unit) error {
	if time.Now().Before(e.blockedUntil) {
		return errBlocked
	}

	changed, err := u.provisioner.Publish(ctx)
	if changed || err != nil {
		count(e.metrics.publishes, u.name, err)
	}

	switch {
	case errors.Is(err, grafana.ErrUnauthorized):
		e.blockedUntil = time.Now().Add(authBackoff)

		u.logger.Error("Grafana rejected the credentials, not trying again for a while to avoid a lockout",
			"error", err, "retryIn", authBackoff.String())

		return errBlocked
	case errors.Is(err, grafana.ErrTokenRejected):
		e.block(maxBackoff)
		u.logger.Error("Grafana rejected the token, trying again", "error", err, "retryIn", e.blockBackoff.String())

		return errBlocked
	case errors.Is(err, grafana.ErrUnavailable) && ctx.Err() == nil:
		e.block(unavailableBackoff)
		u.logger.Warn("Grafana is not reachable, waiting for it", "error", err, "retryIn", e.blockBackoff.String())

		return errUnavailable
	default:
		return err
	}
}

// block stops all requests to Grafana for a time that doubles up to limit.
func (e *Engine) block(limit time.Duration) {
	e.blockBackoff = min(max(e.blockBackoff*2, minBackoff), limit)
	e.blockedUntil = time.Now().Add(e.blockBackoff)
}

// errBlocked means that Grafana can't be used at the moment. The reason has
// been logged.
var errBlocked = errors.New("grafana can't be used")

// errUnavailable is the errBlocked of a Grafana that is not reachable.
var errUnavailable = fmt.Errorf("%w: not reachable", errBlocked)

func (e *Engine) finish(u *unit, publishErr error) {
	now := time.Now()

	if u.stageErr == nil && publishErr == nil {
		u.retryAt, u.backoff = time.Time{}, 0

		e.metrics.lastSuccess.WithLabelValues(u.name).Set(float64(now.Unix()))

		return
	}

	blocked := errors.Is(publishErr, errBlocked)
	if blocked && u.stageErr == nil {
		u.retryAt = e.blockedUntil
		return
	}

	u.backoff = min(max(u.backoff*2, minBackoff), maxBackoff)
	u.retryAt = now.Add(u.backoff)

	if blocked {
		// Stage doesn't need Grafana, so it doesn't wait for it.
		if e.blockedUntil.Before(u.retryAt) {
			u.retryAt = e.blockedUntil
		}

		return
	}

	if publishErr != nil {
		u.logger.Warn("Updating Grafana failed, trying again", "error", publishErr, "retryIn", u.backoff.String())
	}
}

// next returns when the next provisioner is due, or zero if none is.
func (e *Engine) next() time.Time {
	var next time.Time

	calm := e.calmAt()

	for _, u := range e.units {
		if at, ok := u.dueAt(calm); ok && (next.IsZero() || at.Before(next)) {
			next = at
		}
	}

	return next
}

// calmAt returns when the changes of all provisioners have calmed down, or zero
// if there are none. It is the same time for all of them, because resources that
// depend on each other often change together.
func (e *Engine) calmAt() time.Time {
	var first, last time.Time

	for _, u := range e.units {
		u.mu.Lock()

		// The first sync doesn't wait for changes.
		isFirst := !u.staged && u.retryAt.IsZero()
		if u.synced && !isFirst && !u.firstDirty.IsZero() {
			if first.IsZero() || u.firstDirty.Before(first) {
				first = u.firstDirty
			}

			if u.lastDirty.After(last) {
				last = u.lastDirty
			}
		}

		u.mu.Unlock()
	}

	if first.IsZero() {
		return time.Time{}
	}

	calm := last.Add(e.debounce)
	if limit := first.Add(e.maxDelay); limit.Before(calm) {
		return limit
	}

	return calm
}

func (u *unit) isSynced() bool {
	u.mu.Lock()
	defer u.mu.Unlock()

	return u.synced
}

func (u *unit) isStaged() bool {
	u.mu.Lock()
	defer u.mu.Unlock()

	return u.staged
}

func (u *unit) markDirty(now time.Time) {
	u.mu.Lock()
	defer u.mu.Unlock()

	u.lastDirty = now
	if u.firstDirty.IsZero() {
		u.firstDirty = now
	}
}

func (u *unit) clearDirty() {
	u.mu.Lock()
	defer u.mu.Unlock()

	u.firstDirty, u.lastDirty = time.Time{}, time.Time{}
}

func (u *unit) needsStage(now time.Time) bool {
	u.mu.Lock()
	defer u.mu.Unlock()

	return !u.staged || u.stageErr != nil || !u.firstDirty.IsZero() || (!u.resyncAt.IsZero() && !u.resyncAt.After(now))
}

// dueAt returns when to run. While changes arrive, retries and resyncs also wait
// until calm, so that they don't overtake a change they depend on.
func (u *unit) dueAt(calm time.Time) (time.Time, bool) {
	u.mu.Lock()
	defer u.mu.Unlock()

	if !u.synced {
		return time.Time{}, false
	}

	// The first sync is always due: nothing else is known to arrive.
	if !u.staged && u.retryAt.IsZero() {
		return time.Unix(0, 0), true
	}

	due := u.retryAt
	if due.IsZero() || (!u.resyncAt.IsZero() && u.resyncAt.Before(due)) {
		due = u.resyncAt
	}

	// Without calm, the change has just arrived and has woken up the loop.
	if !u.firstDirty.IsZero() && !calm.IsZero() && (due.IsZero() || calm.Before(due)) {
		due = calm
	}

	if due.IsZero() {
		return time.Time{}, false
	}

	if due.Before(calm) {
		due = calm
	}

	return due, true
}
