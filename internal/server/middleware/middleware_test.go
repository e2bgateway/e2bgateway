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
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/e2bgateway/e2bgateway/internal/api/dto"
	"github.com/e2bgateway/e2bgateway/internal/auth"
	"github.com/e2bgateway/e2bgateway/internal/config"
	"github.com/e2bgateway/e2bgateway/internal/metrics"
)

func TestRequestLoggerRecordsAbortedTransfers(t *testing.T) {
	core, logs := observer.New(zap.InfoLevel)
	originalLogger := logger
	logger = zap.New(core)
	t.Cleanup(func() { logger = originalLogger })
	handler := RequestLogger(Recovery(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("partial"))
		panic(http.ErrAbortHandler)
	})))
	rec := httptest.NewRecorder()
	require.NotPanics(t, func() {
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/download", nil))
	})
	require.Equal(t, "partial", rec.Body.String())
	entries := logs.FilterMessage("http request").All()
	require.Len(t, entries, 1)
	assert.Equal(t, true, entries[0].ContextMap()["aborted"])
	assert.Equal(t, int64(http.StatusInternalServerError), entries[0].ContextMap()["status"])
}

func TestRecovery_InterruptsTransportWithoutPanic(t *testing.T) {
	for _, http2 := range []bool{false, true} {
		for _, panicValue := range []any{http.ErrAbortHandler, fmt.Errorf("wrapped: %w", http.ErrAbortHandler), "unexpected panic"} {
			t.Run(fmt.Sprintf("http2=%t/panic=%v", http2, panicValue), func(t *testing.T) {
				handler := RequestLogger(Recovery(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					_, _ = w.Write([]byte("partial"))
					assert.NoError(t, http.NewResponseController(w).Flush())
					panic(panicValue)
				})))
				srv := httptest.NewUnstartedServer(handler)
				srv.EnableHTTP2 = http2
				srv.StartTLS()
				defer srv.Close()
				client := srv.Client()
				client.Timeout = 5 * time.Second
				resp, err := client.Get(srv.URL)
				if err == nil {
					var body []byte
					body, err = io.ReadAll(resp.Body)
					_ = resp.Body.Close()
					require.NotContains(t, string(body), "Internal Server Error")
				}
				require.Error(t, err, "a recovered panic must interrupt a committed response")
			})
		}
	}
}

func TestAuthMiddleware_SkipsHealth(t *testing.T) {
	handler := Auth(nil)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	for _, path := range []string{"/healthz", "/readyz", "/metrics"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Errorf("path %s: expected 200, got %d", path, rr.Code)
		}
	}
}

func TestAuthMiddleware_ValidKey(t *testing.T) {
	mgr, err := auth.NewManager(config.AuthConfig{
		Providers: []config.AuthProviderConfig{
			{Type: "apikey", Keys: []string{"mw-key"}, HeaderName: "X-API-Key"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	var capturedTenant string
	handler := Auth(mgr)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if tc, ok := auth.TenantFromContext(r.Context()); ok {
			capturedTenant = tc.TenantID
		}
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest(http.MethodGet, "/api/v1/sandboxes", nil)
	req.Header.Set("X-API-Key", "mw-key")
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Errorf("expected 200, got %d", rr.Code)
	}
	if capturedTenant != "tenant-0" {
		t.Errorf("expected tenant 'tenant-0', got %q", capturedTenant)
	}
}

func TestAuthMiddleware_InvalidKey(t *testing.T) {
	mgr, err := auth.NewManager(config.AuthConfig{
		Providers: []config.AuthProviderConfig{
			{Type: "apikey", Keys: []string{"mw-key"}, HeaderName: "X-API-Key"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	handler := Auth(mgr)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("handler should not be called on auth failure")
	}))

	req := httptest.NewRequest(http.MethodGet, "/api/v1/sandboxes", nil)
	req.Header.Set("X-API-Key", "invalid")
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)

	if rr.Code != http.StatusUnauthorized {
		t.Errorf("expected 401, got %d", rr.Code)
	}
}

func TestRateLimitMiddleware_Allows(t *testing.T) {
	cfg := config.RateLimitConfig{
		Enabled: true,
		DefaultLimit: config.RateLimitDefaultConfig{
			RequestsPerMinute: 600,
			BurstSize:         100,
		},
	}

	handler := RateLimit(cfg)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest(http.MethodGet, "/api/v1/sandboxes", nil)
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Errorf("expected 200, got %d", rr.Code)
	}
}

func TestRateLimitMiddleware_Exceeds(t *testing.T) {
	metrics.Init(config.MetricsConfig{Enabled: true}, metrics.Sources{})
	t.Cleanup(metrics.Reset)
	cfg := config.RateLimitConfig{
		Enabled: true,
		DefaultLimit: config.RateLimitDefaultConfig{
			RequestsPerMinute: 60,
			BurstSize:         2,
		},
	}

	handler := RateLimit(cfg)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	// Exhaust burst
	for i := range 2 {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/sandboxes", nil)
		req.RemoteAddr = "1.2.3.4:1234"
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Errorf("request %d: expected 200, got %d", i, rr.Code)
		}
	}

	// This should be rate limited
	req := httptest.NewRequest(http.MethodGet, "/api/v1/sandboxes", nil)
	req.RemoteAddr = "1.2.3.4:1234"
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)
	if rr.Code != http.StatusTooManyRequests {
		t.Errorf("expected 429, got %d", rr.Code)
	}
	assert.Equal(t, "60", rr.Header().Get("Retry-After"))
	assertE2BErrorResponse(t, rr, http.StatusTooManyRequests, "Rate limit exceeded. Please retry after some time.")
	scrape := httptest.NewRecorder()
	metrics.Handler().ServeHTTP(scrape, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	require.Contains(t, scrape.Body.String(), "e2bgw_rate_limit_rejections_total 1\n")
}

func TestCORS(t *testing.T) {
	handler := CORS(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	// OPTIONS request
	req := httptest.NewRequest(http.MethodOptions, "/api/v1/sandboxes", nil)
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)

	if rr.Code != http.StatusNoContent {
		t.Errorf("expected 204 for OPTIONS, got %d", rr.Code)
	}
	if rr.Header().Get("Access-Control-Allow-Origin") != "*" {
		t.Error("expected CORS origin header")
	}

	// Normal request
	req2 := httptest.NewRequest(http.MethodGet, "/api/v1/sandboxes", nil)
	rr2 := httptest.NewRecorder()
	handler.ServeHTTP(rr2, req2)

	if rr2.Code != http.StatusOK {
		t.Errorf("expected 200, got %d", rr2.Code)
	}
}

func TestRecovery(t *testing.T) {
	handler := Recovery(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		panic("test panic")
	}))

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)

	assertE2BErrorResponse(t, rr, http.StatusInternalServerError, "Internal Server Error")
}

func TestRealIP(t *testing.T) {
	var capturedAddr string
	handler := RealIP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedAddr = r.RemoteAddr
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("X-Forwarded-For", "1.2.3.4, 5.6.7.8")
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)

	if capturedAddr != "1.2.3.4:0" {
		t.Errorf("expected '1.2.3.4:0', got %q", capturedAddr)
	}
}

func TestWriteJSON(t *testing.T) {
	rr := httptest.NewRecorder()
	WriteJSON(rr, http.StatusOK, map[string]string{"hello": "world"})

	if rr.Code != http.StatusOK {
		t.Errorf("expected 200, got %d", rr.Code)
	}
	if rr.Header().Get("Content-Type") != "application/json" {
		t.Error("expected Content-Type application/json")
	}
}

func TestWriteError(t *testing.T) {
	rr := httptest.NewRecorder()
	WriteError(rr, http.StatusNotFound, "resource not found")

	assertE2BErrorResponse(t, rr, http.StatusNotFound, "resource not found")
}

func assertE2BErrorResponse(t *testing.T, rr *httptest.ResponseRecorder, wantStatus int, wantMessage string) {
	t.Helper()

	require.Equal(t, wantStatus, rr.Code)
	assert.Equal(t, "application/json", rr.Header().Get("Content-Type"))

	var got dto.ErrorResponse
	require.NoError(t, json.NewDecoder(rr.Body).Decode(&got))
	assert.Equal(t, dto.ErrorResponse{Code: wantStatus, Message: wantMessage}, got)
}
