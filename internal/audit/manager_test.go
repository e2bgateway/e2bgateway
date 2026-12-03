// Copyright The E2BGateway Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package audit

import (
	"context"
	"errors"
	"fmt"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/e2bgateway/e2bgateway/internal/config"
	"github.com/e2bgateway/e2bgateway/internal/metrics"
	publicaudit "github.com/e2bgateway/e2bgateway/pkg/audit"
)

type recordingSink struct {
	mu      sync.Mutex
	events  []publicaudit.Event
	gate    <-chan struct{}
	entered chan struct{}
	once    sync.Once
}

func (s *recordingSink) Write(ctx context.Context, events []publicaudit.Event) error {
	if s.entered != nil {
		s.once.Do(func() { close(s.entered) })
	}
	if s.gate != nil {
		select {
		case <-s.gate:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, events...)
	return nil
}
func (s *recordingSink) Close(context.Context) error { return nil }
func (s *recordingSink) snapshot() []publicaudit.Event {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]publicaudit.Event(nil), s.events...)
}

func testConfig() Config {
	return Config{Enabled: true, QueueSize: 2, BatchSize: 1, SampleRate: 1, FlushInterval: time.Millisecond * 10, WriteTimeout: time.Second, ShutdownTimeout: time.Second}
}

type panicOnceSink struct {
	recordingSink
	panicked bool
}

func (s *panicOnceSink) Write(ctx context.Context, events []publicaudit.Event) error {
	if !s.panicked {
		s.panicked = true
		panic("secret plugin panic")
	}
	return s.recordingSink.Write(ctx, events)
}

func TestManager_ContinuesAfterSinkPanic(t *testing.T) {
	s := &panicOnceSink{}
	m, err := New(testConfig(), map[string]publicaudit.Sink{"panic": s})
	require.NoError(t, err)
	m.Publish(publicaudit.Event{EventID: "bad"})
	m.Publish(publicaudit.Event{EventID: "good"})
	require.NoError(t, m.Close(context.Background()))
	got := s.snapshot()
	require.Len(t, got, 1)
	require.Equal(t, "good", got[0].EventID)
}

func TestSinkErrorSummary_RedactsPlugins(t *testing.T) {
	require.NotContains(t, sinkErrorSummary(&recordingSink{}, errors.New("secret")), "secret")
	require.Equal(t, "context deadline exceeded", sinkErrorSummary(&recordingSink{}, fmt.Errorf("secret: %w", context.DeadlineExceeded)))
	require.Equal(t, "audit webhook returned status 401", sinkErrorSummary(&WebhookSink{}, errors.New("audit webhook returned status 401")))
}

func TestManager_SlowSinkDropOldestAndFanout(t *testing.T) {
	gate := make(chan struct{})
	slow := &recordingSink{gate: gate, entered: make(chan struct{})}
	fast := &recordingSink{}
	m, err := New(testConfig(), map[string]publicaudit.Sink{"slow": slow, "fast": fast})
	require.NoError(t, err)
	m.Publish(publicaudit.Event{EventID: "first"})
	select {
	case <-slow.entered:
	case <-time.After(time.Second):
		t.Fatal("worker did not start")
	}
	m.Publish(publicaudit.Event{EventID: "old"})
	m.Publish(publicaudit.Event{EventID: "new"})
	m.Publish(publicaudit.Event{EventID: "latest"})
	require.Eventually(t, func() bool { return len(fast.snapshot()) > 0 }, time.Second, time.Millisecond)
	close(gate)
	require.NoError(t, m.Close(context.Background()))
	got := slow.snapshot()
	require.Len(t, got, 3)
	require.Equal(t, "first", got[0].EventID)
	require.Equal(t, "new", got[1].EventID)
	require.Equal(t, "latest", got[2].EventID)
	// Idempotent shutdown and late publication must be safe.
	require.NoError(t, m.Close(context.Background()))
	m.Publish(publicaudit.Event{})
}

func TestManager_TimerAndSampling(t *testing.T) {
	for _, rate := range []float64{0, 1} {
		t.Run(map[float64]string{0: "disabled", 1: "all"}[rate], func(t *testing.T) {
			s := &recordingSink{}
			cfg := testConfig()
			cfg.SampleRate = rate
			cfg.BatchSize = 2
			m, err := New(cfg, map[string]publicaudit.Sink{"test": s})
			require.NoError(t, err)
			m.Publish(publicaudit.Event{EventID: "one"})
			if rate == 1 {
				require.Eventually(t, func() bool { return len(s.snapshot()) == 1 }, time.Second, time.Millisecond)
			}
			require.NoError(t, m.Close(context.Background()))
			require.Len(t, s.snapshot(), int(rate))
		})
	}
}

func TestManager_ConcurrentClose(t *testing.T) {
	s := &recordingSink{}
	m, err := New(testConfig(), map[string]publicaudit.Sink{"test": s})
	require.NoError(t, err)
	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() {
			for range 100 {
				m.Publish(publicaudit.Event{EventID: "concurrent"})
			}
		})
	}
	wg.Go(func() { _ = m.Close(context.Background()) })
	wg.Wait()
}

func TestManager_ShutdownCancelsBlockedSink(t *testing.T) {
	s := &recordingSink{gate: make(chan struct{}), entered: make(chan struct{})}
	cfg := testConfig()
	cfg.ShutdownTimeout = 20 * time.Millisecond
	m, err := New(cfg, map[string]publicaudit.Sink{"blocked": s})
	require.NoError(t, err)
	m.Publish(publicaudit.Event{EventID: "blocked"})
	<-s.entered
	require.ErrorIs(t, m.Close(context.Background()), context.DeadlineExceeded)
	select {
	case <-m.workers[0].done:
	case <-time.After(time.Second):
		t.Fatal("worker failed to stop after cancellation")
	}
}

func auditMetricsText() string {
	w := httptest.NewRecorder()
	metrics.Handler().ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
	return w.Body.String()
}

func TestManager_SamplingIsNotDeliveryLoss(t *testing.T) {
	metrics.Init(config.MetricsConfig{Enabled: true, Prefix: "sampling"}, metrics.Sources{})
	t.Cleanup(metrics.Reset)
	cfg := testConfig()
	cfg.SampleRate = 0
	m, err := New(cfg, map[string]publicaudit.Sink{"test": &recordingSink{}, "other": &recordingSink{}})
	require.NoError(t, err)
	m.Publish(publicaudit.Event{})
	require.NoError(t, m.Close(context.Background()))
	text := auditMetricsText()
	require.Contains(t, text, `sampling_audit_sampled_out_total 1`)
	require.NotContains(t, text, "sampling_audit_dropped_total{")
}

func TestWorker_CancellationCountsPartialBatch(t *testing.T) {
	metrics.Init(config.MetricsConfig{Enabled: true, Prefix: "cancel"}, metrics.Sources{})
	t.Cleanup(metrics.Reset)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cfg := testConfig()
	cfg.BatchSize = 10
	cfg.FlushInterval = time.Hour
	w := &worker{name: "test", sink: &recordingSink{}, queue: make(chan publicaudit.Event, 2), cfg: cfg, done: make(chan struct{}), stopCh: make(chan struct{}), wake: make(chan struct{}, 1), ctx: ctx, cancel: cancel}
	w.enqueue(publicaudit.Event{EventID: "one"})
	w.enqueue(publicaudit.Event{EventID: "two"})
	go w.run()
	require.Eventually(t, func() bool { return len(w.queue) == 0 }, time.Second, time.Millisecond)
	cancel()
	select {
	case <-w.done:
	case <-time.After(time.Second):
		t.Fatal("worker did not stop")
	}
	require.Contains(t, auditMetricsText(), `cancel_audit_dropped_total{reason="shutdown_timeout",sink="test"} 2`)
}

func TestManager_ShutdownAccountsEachEventOnce(t *testing.T) {
	for _, canceled := range []bool{false, true} {
		t.Run(fmt.Sprintf("canceled=%t", canceled), func(t *testing.T) {
			metrics.Init(config.MetricsConfig{Enabled: true, Prefix: "shutdown"}, metrics.Sources{})
			t.Cleanup(metrics.Reset)
			gate := make(chan struct{})
			s := &recordingSink{gate: gate, entered: make(chan struct{})}
			cfg := testConfig()
			cfg.BatchSize = 2
			cfg.FlushInterval = time.Hour
			m, err := New(cfg, map[string]publicaudit.Sink{"test": s})
			require.NoError(t, err)
			m.Publish(publicaudit.Event{EventID: "one"})
			m.Publish(publicaudit.Event{EventID: "two"})
			select {
			case <-s.entered:
			case <-time.After(time.Second):
				t.Fatal("sink did not start")
			}
			m.Publish(publicaudit.Event{EventID: "three"})
			m.Publish(publicaudit.Event{EventID: "four"})
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if canceled {
				cancel()
				require.ErrorIs(t, m.Close(ctx), context.Canceled)
			} else {
				close(gate)
				require.NoError(t, m.Close(ctx))
			}
			select {
			case <-m.workers[0].done:
			case <-time.After(time.Second):
				t.Fatal("worker did not stop")
			}
			text := auditMetricsText()
			if canceled {
				require.Empty(t, s.snapshot())
				require.Contains(t, text, `shutdown_audit_dropped_total{reason="write_failed",sink="test"} 2`)
				require.Contains(t, text, `shutdown_audit_dropped_total{reason="shutdown_timeout",sink="test"} 2`)
			} else {
				require.Len(t, s.snapshot(), 4)
				require.NotContains(t, text, "shutdown_audit_dropped_total{")
			}
		})
	}
}
