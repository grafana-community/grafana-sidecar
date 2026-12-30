package sidecar

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/grafana-community/grafana-sidecar/internal/files"
	"github.com/grafana-community/grafana-sidecar/internal/grafana"
	"github.com/grafana-community/grafana-sidecar/internal/kube"
	"github.com/grafana-community/grafana-sidecar/internal/provision"
)

type fakeProvisioner struct {
	name       string
	fixture    *fixture
	stageErr   error
	publishErr error
	resync     time.Duration
}

func (f *fakeProvisioner) Stage(context.Context, []kube.Object) error {
	return f.fixture.record("stage "+f.name, &f.stageErr)
}

func (f *fakeProvisioner) Publish(context.Context) (bool, error) {
	return true, f.fixture.record("publish "+f.name, &f.publishErr)
}

func (f *fakeProvisioner) Resync() time.Duration { return f.resync }

type fakeSources struct {
	synced   atomic.Bool
	onChange func()
}

func (f *fakeSources) Run(ctx context.Context) { <-ctx.Done() }
func (f *fakeSources) HasSynced() bool         { return f.synced.Load() }
func (f *fakeSources) Objects() []kube.Object  { return nil }

type fixture struct {
	engine *Engine

	// mu also protects the errors of the provisioners.
	mu    sync.Mutex
	calls []string
}

func (f *fixture) record(call string, err *error) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.calls = append(f.calls, call)

	return *err
}

func (f *fixture) set(err error, targets ...*error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	for _, target := range targets {
		*target = err
	}
}

func newFixture() *fixture {
	return &fixture{
		engine: NewEngine(time.Second, 10*time.Second, prometheus.NewRegistry(), slog.New(slog.DiscardHandler)),
	}
}

func (f *fixture) add(t *testing.T, name string) (*fakeProvisioner, *fakeSources) {
	t.Helper()

	p, s := &fakeProvisioner{name: name, fixture: f}, &fakeSources{}
	s.synced.Store(true)

	require.NoError(t, f.engine.Add(name, p, slog.New(slog.DiscardHandler), func(onChange, _ func()) (Sources, error) {
		s.onChange = onChange
		return s, nil
	}))

	return p, s
}

// run starts the engine and returns a function that waits and returns the
// calls that were made in the meantime.
func (f *fixture) run(t *testing.T) func(time.Duration) []string {
	t.Helper()

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})

	go func() {
		defer close(done)

		f.engine.Run(ctx)
	}()

	t.Cleanup(func() {
		cancel()
		<-done
	})

	return func(d time.Duration) []string {
		time.Sleep(d)
		synctest.Wait()

		f.mu.Lock()
		defer f.mu.Unlock()

		calls := f.calls
		f.calls = nil

		return calls
	}
}

func TestBurstIsPublishedOnce(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		f := newFixture()
		_, a := f.add(t, "a")
		_, b := f.add(t, "b")
		wait := f.run(t)

		both := []string{"stage a", "stage b", "publish a", "publish b"}
		assert.Equal(t, both, wait(100*time.Millisecond), "everything is staged before Grafana is touched")

		for range 100 {
			b.onChange()
			a.onChange()
			time.Sleep(20 * time.Millisecond)
		}

		assert.Equal(t, both, wait(time.Hour))
	})
}

func TestChangesAreHandledInOrder(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		f := newFixture()
		_, folders := f.add(t, "folders")
		dashboards, d := f.add(t, "dashboards")
		wait := f.run(t)
		wait(time.Second)

		both := []string{"stage folders", "stage dashboards", "publish folders", "publish dashboards"}

		d.onChange()
		time.Sleep(500 * time.Millisecond)
		folders.onChange()
		assert.Equal(t, both, wait(time.Minute), "the later change is the one the other depends on")

		f.set(errors.New("rejected"), &dashboards.publishErr)
		d.onChange()
		assert.Equal(t, []string{"stage dashboards", "publish dashboards"}, wait(1500*time.Millisecond))
		folders.onChange()
		assert.Equal(t, []string{"stage folders", "publish folders", "publish dashboards"}, wait(1200*time.Millisecond),
			"a retry doesn't overtake a change")
	})
}

func TestOutageKeepsTheOrder(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		f := newFixture()
		f.add(t, "folders")
		dashboards, d := f.add(t, "dashboards")
		wait := f.run(t)
		wait(time.Second)

		f.set(grafana.ErrUnavailable, &dashboards.publishErr)
		d.onChange()
		assert.Equal(t, []string{"stage dashboards", "publish dashboards"}, wait(1500*time.Millisecond))

		f.set(nil, &dashboards.publishErr)
		assert.Equal(t, []string{"publish folders", "publish dashboards"}, wait(time.Hour),
			"Grafana can have lost the folders")
	})
}

func TestConstantChangesAreNotStarved(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		f := newFixture()
		_, a := f.add(t, "a")
		wait := f.run(t)
		wait(time.Second)

		for range 250 {
			a.onChange()
			time.Sleep(100 * time.Millisecond)
		}

		assert.Len(t, wait(0), 2*2, "once every 10s")
	})
}

func TestNothingHappensBeforeSourcesAreComplete(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		f := newFixture()
		f.add(t, "a")
		_, b := f.add(t, "b")
		b.synced.Store(false)

		wait := f.run(t)

		assert.Empty(t, wait(9*time.Second))
		assert.Equal(t, []string{"stage a", "publish a"}, wait(2*time.Second), "a does not wait forever")
		b.onChange()
		assert.Empty(t, wait(time.Hour))
		assert.False(t, f.engine.Ready())

		b.synced.Store(true)
		assert.Equal(t, []string{"stage b", "publish b"}, wait(time.Second))
		assert.True(t, f.engine.Ready())
	})
}

func TestPublishIsRetriedWithoutStage(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		f := newFixture()
		a, _ := f.add(t, "a")
		a.publishErr = errors.New("invalid file")
		wait := f.run(t)

		assert.Equal(t, []string{"stage a", "publish a", "publish a", "publish a"}, wait(3500*time.Millisecond))
		assert.True(t, f.engine.Ready(), "readiness must not depend on Grafana")

		f.set(nil, &a.publishErr)

		assert.Equal(t, []string{"publish a"}, wait(time.Hour))
	})
}

func TestUnavailableGrafanaIsAskedOnce(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		f := newFixture()
		a, _ := f.add(t, "a")
		b, _ := f.add(t, "b")
		a.publishErr, b.publishErr = grafana.ErrUnavailable, grafana.ErrUnavailable
		wait := f.run(t)

		assert.Equal(t, []string{"stage a", "stage b", "publish a"}, wait(500*time.Millisecond))
		// After 1, 3, 7, 15, 25, 35, 45 and 55 seconds.
		assert.Len(t, wait(time.Minute), 8)

		f.set(nil, &a.publishErr, &b.publishErr)

		assert.Equal(t, []string{"publish a", "publish b"}, wait(10*time.Second))
	})
}

func TestRejectedCredentialsDoNotLockTheUser(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		f := newFixture()
		a, s := f.add(t, "a")
		b, _ := f.add(t, "b")
		a.publishErr, b.publishErr = grafana.ErrUnauthorized, grafana.ErrUnauthorized
		wait := f.run(t)

		assert.Equal(t, []string{"stage a", "stage b", "publish a"}, wait(time.Minute))
		s.onChange()
		assert.Equal(t, []string{"stage a"}, wait(time.Minute), "changes are still written")
		assert.Equal(t, []string{"publish a"}, wait(4*time.Minute))
	})
}

func TestStageIsRetriedWhileCredentialsAreRejected(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		f := newFixture()
		a, _ := f.add(t, "a")
		a.stageErr, a.publishErr = errors.New("503"), grafana.ErrUnauthorized
		wait := f.run(t)

		assert.Equal(t, []string{"stage a", "publish a", "stage a"}, wait(1500*time.Millisecond))

		f.set(nil, &a.stageErr)

		assert.Equal(t, []string{"stage a"}, wait(2*time.Second))
		assert.True(t, f.engine.Ready())
		assert.Empty(t, wait(4*time.Minute))
		assert.Equal(t, []string{"publish a"}, wait(time.Minute))
	})
}

func TestRejectedTokenIsRetriedSoon(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		f := newFixture()
		a, _ := f.add(t, "a")
		a.publishErr = grafana.ErrTokenRejected
		wait := f.run(t)

		// After 0, 1, 3, 7, 15, 31, 63 and then every 60 seconds.
		assert.Len(t, wait(130*time.Second), 1+8)

		f.set(nil, &a.publishErr)

		assert.Equal(t, []string{"publish a"}, wait(time.Hour))
	})
}

func TestStageErrors(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		f := newFixture()
		a, _ := f.add(t, "a")
		a.stageErr = errors.New("disk full")
		wait := f.run(t)

		assert.Equal(t, []string{"stage a", "publish a", "stage a", "publish a"}, wait(1500*time.Millisecond))
		assert.False(t, f.engine.Ready())

		f.set(&provision.PartialError{Err: errors.New("download failed")}, &a.stageErr)

		wait(2 * time.Second)
		assert.True(t, f.engine.Ready())
	})
}

func TestResync(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		f := newFixture()
		a, _ := f.add(t, "a")
		a.resync = time.Minute
		wait := f.run(t)
		wait(time.Second)

		assert.Equal(t, []string{"stage a", "publish a", "stage a", "publish a"}, wait(2*time.Minute))
	})
}

func TestResyncIsNotPostponedByErrors(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		f := newFixture()
		a, _ := f.add(t, "a")
		a.resync = 5 * time.Minute
		a.publishErr = errors.New("a dashboard is rejected")

		stages := 0

		for _, call := range f.run(t)(time.Hour + time.Minute) {
			if call == "stage a" {
				stages++
			}
		}

		assert.Equal(t, 1+12, stages, "downloads are still refreshed")
	})
}

func TestRunOnceErrors(t *testing.T) {
	t.Parallel()

	for name, tt := range map[string]struct {
		err  error
		want string
	}{
		"write": {
			&provision.PartialError{Err: errors.Join(errors.New("x"), &files.PathError{Errs: []error{errors.New("read-only")}})},
			"read-only",
		},
		"download": {&provision.PartialError{Err: errors.New("download failed")}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				f := newFixture()
				a, _ := f.add(t, "a")
				a.stageErr = tt.err

				err := f.engine.RunOnce(t.Context())
				if tt.want == "" {
					require.NoError(t, err)
					return
				}

				require.ErrorContains(t, err, tt.want)
			})
		})
	}
}

func TestRunOnceWithoutPermission(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		f := newFixture()
		_, slow := f.add(t, "slow")
		slow.synced.Store(false)

		_, ok := f.add(t, "ok")
		ok.synced.Store(true)

		start := time.Now()

		time.AfterFunc(90*time.Second, func() { f.engine.units[0].readFailed.Store(true) })

		require.ErrorContains(t, f.engine.RunOnce(t.Context()), "provisioner slow can't read from Kubernetes")
		assert.Equal(t, 2*time.Minute, time.Since(start), "a slow answer is no error")
		assert.Empty(t, f.calls)
	})
}

func TestRunOnce(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		f := newFixture()
		f.add(t, "a")
		require.NoError(t, f.engine.RunOnce(t.Context()))
		assert.Equal(t, []string{"stage a", "publish a"}, f.calls)

		f = newFixture()
		a, _ := f.add(t, "a")
		a.stageErr = errors.New("disk full")
		require.Error(t, f.engine.RunOnce(t.Context()))
	})
}

func TestServer(t *testing.T) {
	t.Parallel()

	ready := false
	server := NewServer("", func() bool { return ready }, prometheus.NewRegistry())

	status := func(path string) int {
		rec := httptest.NewRecorder()
		server.Handler.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, http.NoBody))

		return rec.Code
	}

	assert.Equal(t, http.StatusServiceUnavailable, status("/healthz"))
	assert.Equal(t, http.StatusServiceUnavailable, status("/readyz"))
	assert.Equal(t, http.StatusOK, status("/livez"))
	assert.Equal(t, http.StatusOK, status("/metrics"))

	ready = true

	assert.Equal(t, http.StatusOK, status("/healthz"))
}

func TestEngineSyncsAfterOutage(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		f := newFixture()
		f.add(t, "a")

		var down atomic.Bool

		f.engine.CheckGrafana(func(context.Context) error {
			if down.Load() {
				return errors.New("down")
			}

			return nil
		})

		after := f.run(t)
		assert.Equal(t, []string{"stage a", "publish a"}, after(time.Minute))
		down.Store(true)
		assert.Empty(t, after(time.Minute))
		down.Store(false)
		assert.Equal(t, []string{"stage a", "publish a"}, after(time.Minute))
	})
}

func TestAddFails(t *testing.T) {
	t.Parallel()

	f := newFixture()
	broken := errors.New("invalid name")

	err := f.engine.Add("a", &fakeProvisioner{}, slog.New(slog.DiscardHandler), func(_, _ func()) (Sources, error) {
		return nil, broken
	})
	require.ErrorIs(t, err, broken)
}

func TestKubernetesErrorsAreCounted(t *testing.T) {
	t.Parallel()

	registry := prometheus.NewRegistry()
	engine := NewEngine(time.Second, time.Second, registry, slog.New(slog.DiscardHandler))

	require.NoError(t, engine.Add("a", &fakeProvisioner{}, slog.New(slog.DiscardHandler),
		func(_, onError func()) (Sources, error) {
			onError()
			return &fakeSources{}, nil
		}))

	rec := httptest.NewRecorder()
	NewServer("", engine.Ready, registry).Handler.ServeHTTP(rec,
		httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/metrics", http.NoBody))
	assert.Regexp(t, `grafana_sidecar_kubernetes\w*errors_total\{provisioner="a"\} 1`, rec.Body.String())
}

func TestStopWhileWaitingForKubernetes(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		for _, run := range []func(*Engine, context.Context) error{
			(*Engine).RunOnce,
			func(e *Engine, ctx context.Context) error {
				e.Run(ctx)
				return ctx.Err()
			},
		} {
			f := newFixture()
			_, s := f.add(t, "a")
			s.synced.Store(false)

			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			err := run(f.engine, ctx)

			cancel()
			require.ErrorIs(t, err, context.DeadlineExceeded)
			assert.Empty(t, f.calls, "an incomplete list would delete things")
		}
	})
}
