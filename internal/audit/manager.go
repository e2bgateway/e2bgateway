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
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	mathrand "math/rand/v2"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/e2bgateway/e2bgateway/internal/metrics"
	publicaudit "github.com/e2bgateway/e2bgateway/pkg/audit"
)

// Config controls the in-process audit fanout.
type Config struct {
	Enabled         bool
	QueueSize       int
	BatchSize       int
	FlushInterval   time.Duration
	WriteTimeout    time.Duration
	ShutdownTimeout time.Duration
	SampleRate      float64
}

// Manager asynchronously broadcasts events to independent sink workers.
type Manager struct {
	workers []*worker
	closed  atomic.Bool
	cfg     Config
}

type worker struct {
	name     string
	sink     publicaudit.Sink
	queue    chan publicaudit.Event
	cfg      Config
	done     chan struct{}
	stopCh   chan struct{}
	wake     chan struct{}
	mu       sync.Mutex
	stopping bool
	ctx      context.Context
	cancel   context.CancelFunc
}

// New creates workers for the supplied sinks and starts them.
func New(cfg Config, sinks map[string]publicaudit.Sink) (*Manager, error) {
	if !cfg.Enabled || len(sinks) == 0 {
		return &Manager{}, nil
	}
	if cfg.QueueSize <= 0 {
		cfg.QueueSize = 4096
	}
	if cfg.BatchSize <= 0 {
		cfg.BatchSize = 100
	}
	if cfg.FlushInterval <= 0 {
		cfg.FlushInterval = time.Second
	}
	if cfg.WriteTimeout <= 0 {
		cfg.WriteTimeout = 5 * time.Second
	}
	if cfg.ShutdownTimeout <= 0 {
		cfg.ShutdownTimeout = 5 * time.Second
	}
	if cfg.SampleRate != cfg.SampleRate || cfg.SampleRate < 0 || cfg.SampleRate > 1 {
		return nil, fmt.Errorf("audit sample rate must be between 0 and 1")
	}
	m := &Manager{cfg: cfg}
	for name, sink := range sinks {
		ctx, cancel := context.WithCancel(context.Background())
		w := &worker{name: name, sink: sink, queue: make(chan publicaudit.Event, cfg.QueueSize), cfg: cfg, done: make(chan struct{}), stopCh: make(chan struct{}), wake: make(chan struct{}, 1), ctx: ctx, cancel: cancel}
		m.workers = append(m.workers, w)
		go w.run()
	}
	return m, nil
}

// NewEventID returns a random identifier suitable for retry deduplication.
func NewEventID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("event-%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}

// Publish enqueues one event for each enabled sink. It never waits for I/O.
func (m *Manager) Publish(event publicaudit.Event) {
	if m == nil || m.closed.Load() || len(m.workers) == 0 {
		if m != nil && m.closed.Load() {
			for _, w := range m.workers {
				metrics.RecordAuditDrop(w.name, "closed", 1)
			}
		}
		return
	}
	if !Sample(m.cfg.SampleRate) {
		metrics.RecordAuditSampledOut()
		return
	}
	if event.EventID == "" {
		event.EventID = NewEventID()
	}
	for _, w := range m.workers {
		w.enqueue(event)
	}
}

// Sample reports whether an event should be emitted.
func Sample(rate float64) bool {
	if rate >= 1 {
		return true
	}
	if rate <= 0 {
		return false
	}
	return mathrand.Float64() < rate
}

// Close stops intake, drains queues within the configured budget, and closes sinks.
func (m *Manager) Close(ctx context.Context) error {
	if m == nil || !m.closed.CompareAndSwap(false, true) {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, m.cfg.ShutdownTimeout)
	defer cancel()
	var first error
	for _, w := range m.workers {
		w.stop()
	}
	for _, w := range m.workers {
		select {
		case <-w.done:
		case <-ctx.Done():
			w.cancel()
			if first == nil {
				first = ctx.Err()
			}
		}
	}
	return first
}

func (w *worker) enqueue(event publicaudit.Event) {
	w.mu.Lock()
	defer w.mu.Unlock()
	defer func() {
		select {
		case w.wake <- struct{}{}:
		default:
		}
	}()
	if w.stopping {
		metrics.RecordAuditDrop(w.name, "closed", 1)
		return
	}
	select {
	case w.queue <- event:
		metrics.SetAuditDepth(w.name, len(w.queue))
		return
	default:
	}
	// Drop oldest, then make room for the current event. This is deliberately
	// non-blocking so a slow sink cannot add latency to an API request.
	select {
	case <-w.queue:
		metrics.RecordAuditDrop(w.name, "queue_full", 1)
	default:
	}
	select {
	case w.queue <- event:
	default:
	}
	metrics.SetAuditDepth(w.name, len(w.queue))
}

func (w *worker) take() (publicaudit.Event, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	select {
	case event := <-w.queue:
		metrics.SetAuditDepth(w.name, len(w.queue))
		return event, true
	default:
		return publicaudit.Event{}, false
	}
}

func (w *worker) stop() { w.mu.Lock(); w.stopping = true; close(w.stopCh); w.mu.Unlock() }

func (w *worker) run() {
	defer func() {
		if recover() != nil {
			w.mu.Lock()
			w.stopping = true
			w.mu.Unlock()
			slog.Error("audit plugin panicked", "sink", w.name)
		}
	}()
	defer close(w.done)
	defer metrics.SetAuditDepth(w.name, 0)
	defer w.cancel()
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), w.cfg.WriteTimeout)
		defer cancel()
		_ = w.sink.Close(ctx)
	}()
	ticker := time.NewTicker(w.cfg.FlushInterval)
	defer ticker.Stop()
	batch := make([]publicaudit.Event, 0, w.cfg.BatchSize)
	// The worker owns both queue consumption and its local batch. Account for
	// leftovers here, after any in-flight write, rather than racing Close's
	// cancellation with consumption and counting the same event twice.
	defer func() {
		if w.ctx.Err() != nil {
			if n := len(batch) + len(w.queue); n > 0 {
				metrics.RecordAuditDrop(w.name, "shutdown_timeout", n)
			}
		}
	}()
	var lastWarning time.Time
	flush := func() {
		if len(batch) == 0 {
			return
		}
		ctx, cancel := context.WithTimeout(w.ctx, w.cfg.WriteTimeout)
		start := time.Now()
		err := w.safeWrite(ctx, batch)
		metrics.ObserveAuditWrite(w.name, len(batch), err != nil, time.Since(start))
		if err != nil {
			metrics.RecordAuditDrop(w.name, "write_failed", len(batch))
			if time.Since(lastWarning) >= time.Minute {
				slog.Warn("audit sink write failed", "sink", w.name, "error", sinkErrorSummary(w.sink, err))
				lastWarning = time.Now()
			}
		}
		cancel()
		clear(batch)
		batch = batch[:0]
	}
	for {
		select {
		case <-w.ctx.Done():
			return
		case <-w.wake:
			w.consume(&batch, flush)
		case <-ticker.C:
			flush()
		case <-w.stopCh:
			w.consume(&batch, flush)
			flush()
			return
		}
	}
}

func (w *worker) safeWrite(ctx context.Context, batch []publicaudit.Event) (err error) {
	defer func() {
		if recover() != nil {
			err = fmt.Errorf("audit sink panicked")
		}
	}()
	return w.sink.Write(ctx, batch)
}

// Arbitrary plugins can include credentials or event content in their errors.
func sinkErrorSummary(sink publicaudit.Sink, err error) string {
	for _, known := range []error{context.Canceled, context.DeadlineExceeded, syscall.ENOSPC, syscall.EACCES, io.ErrShortWrite} {
		if errors.Is(err, known) {
			return known.Error()
		}
	}
	switch sink.(type) {
	case *WebhookSink:
		return err.Error()
	default:
		return "audit sink write failed (details suppressed)"
	}
}

func (w *worker) consume(batch *[]publicaudit.Event, flush func()) {
	for w.ctx.Err() == nil {
		event, ok := w.take()
		if !ok {
			return
		}
		*batch = append(*batch, event)
		if len(*batch) >= w.cfg.BatchSize {
			flush()
		}
	}
}
