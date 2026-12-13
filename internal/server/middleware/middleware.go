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
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/e2bgateway/e2bgateway/internal/api/dto"
	internalAudit "github.com/e2bgateway/e2bgateway/internal/audit"
	"github.com/e2bgateway/e2bgateway/internal/auth"
	"github.com/e2bgateway/e2bgateway/internal/config"
	"github.com/e2bgateway/e2bgateway/internal/httpresponse"
	"github.com/e2bgateway/e2bgateway/internal/metrics"
	publicaudit "github.com/e2bgateway/e2bgateway/pkg/audit"
)

// Health check endpoint paths.
const (
	healthzPath  = "/healthz"
	readyzPath   = "/readyz"
	versionzPath = "/versionz"
	metricsPath  = "/metrics"
)

// Logger is the package-level logger.
var logger *zap.Logger

func init() {
	logger, _ = zap.NewProduction()
}

type socketPeerKey struct{}

// RealIP extracts the real client IP from proxy headers, preserving the socket
// peer separately for audit attribution. Forwarded headers are not trusted there.
func RealIP(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, ok := r.Context().Value(socketPeerKey{}).(string); !ok {
			r = r.WithContext(context.WithValue(r.Context(), socketPeerKey{}, r.RemoteAddr))
		}
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			parts := strings.SplitN(xff, ",", 2)
			if ip := strings.TrimSpace(parts[0]); ip != "" {
				r.RemoteAddr = net.JoinHostPort(ip, "0")
			}
		} else if xri := r.Header.Get("X-Real-Ip"); xri != "" {
			r.RemoteAddr = net.JoinHostPort(xri, "0")
		}
		next.ServeHTTP(w, r)
	})
}

// RequestLogger logs each HTTP request with timing information.
func RequestLogger(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		ww := &statusWriter{ResponseWriter: w, status: http.StatusOK}

		defer func() {
			ip, _, _ := net.SplitHostPort(r.RemoteAddr)
			logger.Info("http request",
				zap.String("method", r.Method),
				zap.String("path", r.URL.Path),
				zap.Int("status", ww.status),
				zap.Bool("aborted", ww.aborted),
				zap.Duration("duration", time.Since(start)),
				zap.String("ip", ip),
				zap.String("request_id", r.Header.Get("X-Request-Id")),
				zap.String("user_agent", r.UserAgent()),
			)
		}()
		next.ServeHTTP(ww, r)
	})
}

// Recovery recovers from panics and returns 500 before a response is committed.
// An interrupted response is terminated without re-panicking or appending JSON.
func Recovery(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ww := &statusWriter{ResponseWriter: w, status: http.StatusOK}
		defer func() {
			if err := recover(); err != nil {
				if panicErr, ok := err.(error); ok && errors.Is(panicErr, http.ErrAbortHandler) {
					httpresponse.Abort(ww)
					return
				}
				logger.Error("panic recovered",
					zap.Any("error", err),
					zap.String("path", r.URL.Path),
				)
				if ww.wroteHeader {
					httpresponse.Abort(ww)
					return
				}
				WriteError(ww, http.StatusInternalServerError, "Internal Server Error")
			}
		}()
		next.ServeHTTP(ww, r)
	})
}

// CORS sets CORS headers.
func CORS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Accept, Content-Type, Authorization, X-API-Key")
		w.Header().Set("Access-Control-Max-Age", "86400")

		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// Auth creates an authentication middleware.
func Auth(mgr *auth.Manager) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Skip auth for health endpoints
			switch r.URL.Path {
			case healthzPath, readyzPath, versionzPath, metricsPath:
				next.ServeHTTP(w, r)
				return
			}

			if mgr == nil {
				next.ServeHTTP(w, r)
				return
			}

			// Envoy proxy requests (ConnectRPC from E2B SDKs) authenticate via
			// X-Access-Token header validated by the envd proxy handler itself.
			// The SDK sends E2b-Sandbox-Id on these requests but not X-API-Key.
			// Skip global auth for such requests — the envd proxy will reject
			// them with 401 if the access token is missing or invalid.
			if r.Header.Get("E2b-Sandbox-Id") != "" {
				next.ServeHTTP(w, r)
				return
			}

			tc, err := mgr.Authenticate(r)
			if err != nil {
				WriteError(w, http.StatusUnauthorized, err.Error())
				return
			}

			// Add tenant context to request
			if tc != nil {
				internalAudit.Annotate(r.Context(), func(e *publicaudit.Event) { e.Tenant = tc.TenantID; e.APIKeyID = tc.APIKeyID })
			}
			r = auth.ContextWithTenant(r, tc)
			next.ServeHTTP(w, r)
		})
	}
}

// RateLimit creates a rate limiting middleware.
func RateLimit(cfg config.RateLimitConfig) func(http.Handler) http.Handler {
	limiter := auth.NewRateLimiter(cfg)

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Skip rate limiting for health endpoints
			if r.URL.Path == healthzPath || r.URL.Path == readyzPath || r.URL.Path == versionzPath || r.URL.Path == metricsPath {
				next.ServeHTTP(w, r)
				return
			}

			// Use tenant ID as rate limit key if available, otherwise use IP
			key := ""
			if tc, ok := auth.TenantFromContext(r.Context()); ok {
				key = tc.TenantID
			} else {
				ip, _, _ := net.SplitHostPort(r.RemoteAddr)
				key = ip
			}

			if !limiter.Allow(key) {
				metrics.RecordRateLimitRejection()
				w.Header().Set("Retry-After", "60")
				WriteError(w, http.StatusTooManyRequests, "Rate limit exceeded. Please retry after some time.")
				return
			}

			next.ServeHTTP(w, r)
		})
	}
}

// AuditLog logs audit events for API operations.
func AuditLog(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()

		// Skip audit logging for health endpoints
		if r.URL.Path == healthzPath || r.URL.Path == readyzPath || r.URL.Path == versionzPath || r.URL.Path == metricsPath {
			next.ServeHTTP(w, r)
			return
		}

		ww := &statusWriter{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(ww, r)

		// Extract tenant info
		tenantID := "anonymous"
		if tc, ok := auth.TenantFromContext(r.Context()); ok {
			tenantID = tc.TenantID
		}

		duration := time.Since(start)
		ip, _, _ := net.SplitHostPort(r.RemoteAddr)

		// Only log mutating operations
		if r.Method == http.MethodPost || r.Method == http.MethodPut ||
			r.Method == http.MethodPatch || r.Method == http.MethodDelete {
			logger.Info("audit",
				zap.String("tenant", tenantID),
				zap.String("method", r.Method),
				zap.String("path", r.URL.Path),
				zap.Int("status", ww.status),
				zap.Duration("duration", duration),
				zap.String("ip", ip),
				zap.String("request_id", r.Header.Get("X-Request-Id")),
			)
		}
	})
}

// statusWriter wraps ResponseWriter to capture the status code.
type statusWriter struct {
	http.ResponseWriter
	status       int
	bytesWritten int64
	wroteHeader  bool
	aborted      bool
}

func (w *statusWriter) WriteHeader(code int) {
	if !w.wroteHeader && (code == http.StatusSwitchingProtocols || code >= http.StatusOK) {
		w.status = code
		w.wroteHeader = true
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(p []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	n, err := w.ResponseWriter.Write(p)
	w.bytesWritten += int64(n)
	return n, err
}

func (w *statusWriter) MarkAborted() {
	w.aborted = true
	w.status = http.StatusInternalServerError
}

func (w *statusWriter) FlushError() error {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	return http.NewResponseController(w.ResponseWriter).Flush()
}

func (w *statusWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

// WriteJSON writes a JSON response with the given status code.
func WriteJSON(w http.ResponseWriter, status int, data any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(data) //nolint:errchkjson // writing to http.ResponseWriter
}

// WriteError writes an E2B-compatible JSON error response.
func WriteError(w http.ResponseWriter, status int, message string) {
	WriteJSON(w, status, dto.ErrorResponse{
		Code:    status,
		Message: message,
	})
}
