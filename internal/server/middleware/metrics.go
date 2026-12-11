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

package middleware

import (
	"io"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/e2bgateway/e2bgateway/internal/metrics"
)

// Metrics records request counts, latency and body bytes into the gateway's Prometheus
// registry. It is a no-op when metrics are disabled. The configured scrape
// path (observability.metrics.path; defaults to "/metrics" when empty) is
// not recorded to avoid self-noise.
//
// Register Metrics OUTSIDE (before) Recovery so that recovered panics are
// observed: Recovery converts the panic into a 500 response below Metrics,
// which then records it.
func Metrics(scrapePath string) func(http.Handler) http.Handler {
	if scrapePath == "" {
		scrapePath = metricsPath
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == scrapePath || metrics.Current() == nil {
				next.ServeHTTP(w, r)
				return
			}
			r, backend := metrics.TrackBackend(r)
			var body bodyCounter
			if r.Body != nil && r.Body != http.NoBody {
				body.ReadCloser = r.Body
				r.Body = &body
			}
			start := time.Now()
			ww := &statusWriter{ResponseWriter: w, status: http.StatusOK}
			defer func() {
				name, route := backend(), requestRoute(r)
				metrics.ObserveHTTP(name, route, r.Method, ww.status, time.Since(start))
				written := ww.bytesWritten
				if r.Method == http.MethodHead {
					written = 0 // net/http can accept Write calls while suppressing the body.
				}
				metrics.RecordHTTPBodyBytes(name, route, body.bytesRead.Load(), written)
			}()
			next.ServeHTTP(ww, r)
		})
	}
}

// bodyCounter observes the streaming body without reading ahead. The proxy's
// transport may read it from another goroutine.
type bodyCounter struct {
	io.ReadCloser
	bytesRead atomic.Int64
}

func (b *bodyCounter) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.bytesRead.Add(int64(n))
	return n, err
}

// requestRoute uses the router's bounded template instead of the raw URL.
func requestRoute(r *http.Request) string {
	if rc := chi.RouteContext(r.Context()); rc != nil {
		if pattern := rc.RoutePattern(); pattern != "" {
			return pattern
		}
	}
	return "unmatched"
}
