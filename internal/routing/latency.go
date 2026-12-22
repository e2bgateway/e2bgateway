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

package routing

import (
	"sync"
	"time"
)

const (
	latencyBasedStrategy = "latency-based"
	latencySampleTTL     = time.Minute
)

type latencySample struct {
	ewma       time.Duration
	observedAt time.Time
}

func (s latencySample) fresh(now time.Time) bool {
	return !s.observedAt.IsZero() && now.Sub(s.observedAt) < latencySampleTTL
}

// backendLatencies is local to one gateway replica. A stale score is reset on
// the next observation so a long-idle backend can compete at its current speed.
type backendLatencies struct {
	mu      sync.RWMutex
	samples map[string]latencySample
}

func (l *backendLatencies) observe(backend string, elapsed time.Duration, now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.samples == nil {
		l.samples = make(map[string]latencySample)
	}
	score := l.samples[backend]
	if score.fresh(now) {
		// EWMA with alpha = 1/5; this form avoids multiplying durations.
		elapsed = score.ewma + (elapsed-score.ewma)/5
	}
	l.samples[backend] = latencySample{ewma: elapsed, observedAt: now}
}

// fastest returns the lowest-scoring entries (including repeated slots for
// ties). If any candidate needs sampling, the caller rotates over all of them.
func (l *backendLatencies) fastest(candidates []string, now time.Time) []string {
	l.mu.RLock()
	defer l.mu.RUnlock()
	var best []string
	var lowest time.Duration
	for _, name := range candidates {
		sample := l.samples[name]
		if !sample.fresh(now) {
			return nil
		}
		if len(best) == 0 || sample.ewma < lowest {
			best = append(best[:0], name)
			lowest = sample.ewma
		} else if sample.ewma == lowest {
			best = append(best, name)
		}
	}
	return best
}

// ObserveCreateLatency records latency for a successful adapter creation call.
// It is independent of whether Prometheus metrics are enabled.
func (r *Router) ObserveCreateLatency(backend string, elapsed time.Duration) {
	if r.cfg.Strategy != latencyBasedStrategy || elapsed < 0 {
		return
	}
	if _, ok := r.registry.Get(backend); ok {
		r.latencies.observe(backend, elapsed, time.Now())
	}
}

// InvalidateCreateLatency discards a score after a backend creation failure.
// The next unmatched create uses weighted rotation until fresh samples exist.
func (r *Router) InvalidateCreateLatency(backend string) {
	if r.cfg.Strategy != latencyBasedStrategy {
		return
	}
	r.latencies.mu.Lock()
	defer r.latencies.mu.Unlock()
	delete(r.latencies.samples, backend)
}

func (r *Router) tryLatencyBased() (string, bool) {
	candidates := r.healthyWeightedCandidates(true)
	if best := r.latencies.fastest(candidates, time.Now()); len(best) > 0 {
		return r.rotate(best)
	}
	return r.rotate(candidates)
}
