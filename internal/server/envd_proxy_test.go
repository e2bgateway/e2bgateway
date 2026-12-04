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

package server

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/e2bgateway/e2bgateway/internal/adapter"
	"github.com/e2bgateway/e2bgateway/internal/config"
	"github.com/e2bgateway/e2bgateway/internal/metrics"
	"github.com/e2bgateway/e2bgateway/internal/sessionstore"
)

func TestExtractSandboxIDFromHost(t *testing.T) {
	tests := []struct {
		name   string
		host   string
		domain string
		want   string
	}{
		{
			name:   "port-sandboxID pattern",
			host:   "8080-abc123.example.com",
			domain: "example.com",
			want:   "abc123",
		},
		{
			name:   "sandboxID only pattern",
			host:   "abc123.example.com",
			domain: "example.com",
			want:   "abc123",
		},
		{
			name:   "sandbox prefix returns empty",
			host:   "sandbox.example.com",
			domain: "example.com",
			want:   "",
		},
		{
			name: "bare domain returns domain as prefix",
			// When host equals domain, TrimSuffix(".domain") doesn't match
			// so the full host is returned as the prefix (no dash → returned as-is).
			host:   "example.com",
			domain: "example.com",
			want:   "example.com",
		},
		{
			name:   "different domain returns empty",
			host:   "abc123.other.com",
			domain: "example.com",
			want:   "",
		},
		{
			name:   "host with port stripped",
			host:   "8080-abc123.example.com:443",
			domain: "example.com",
			want:   "abc123",
		},
		{
			name:   "empty domain returns empty",
			host:   "8080-abc123.example.com",
			domain: "",
			want:   "",
		},
		{
			name:   "multiple dashes in ID",
			host:   "8080-abc-123-def.example.com",
			domain: "example.com",
			want:   "abc-123-def",
		},
		{
			name: "nested subdomain extracts after first dash",
			// prefix = "foo.bar-abc123", first dash at index 7 → returns "abc123"
			host:   "foo.bar-abc123.example.com",
			domain: "example.com",
			want:   "abc123",
		},
		{
			name:   "empty host returns empty",
			host:   "",
			domain: "example.com",
			want:   "",
		},
		{
			name:   "port only sandboxID",
			host:   "49983-xyz789.example.com",
			domain: "example.com",
			want:   "xyz789",
		},
		{
			name:   "sandbox with port returns empty",
			host:   "sandbox.example.com:443",
			domain: "example.com",
			want:   "",
		},
		{
			name:   "no dash means entire prefix is sandbox ID",
			host:   "mySandbox123.example.com",
			domain: "example.com",
			want:   "mySandbox123",
		},
		{
			name:   "host not matching domain at all",
			host:   "completely-different.org",
			domain: "example.com",
			want:   "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := extractSandboxIDFromHost(tt.host, tt.domain)
			if got != tt.want {
				t.Errorf("extractSandboxIDFromHost(%q, %q) = %q, want %q", tt.host, tt.domain, got, tt.want)
			}
		})
	}
}

func TestSingleJoiningSlash(t *testing.T) {
	tests := []struct {
		name string
		a    string
		b    string
		want string
	}{
		{
			name: "both have slash",
			a:    "a/",
			b:    "/b",
			want: "a/b",
		},
		{
			name: "neither has slash",
			a:    "a",
			b:    "b",
			want: "a/b",
		},
		{
			name: "first has trailing slash only",
			a:    "a/",
			b:    "b",
			want: "a/b",
		},
		{
			name: "second has leading slash only",
			a:    "a",
			b:    "/b",
			want: "a/b",
		},
		{
			name: "empty first",
			a:    "",
			b:    "/b",
			want: "/b",
		},
		{
			name: "empty second",
			a:    "a",
			b:    "",
			want: "a/",
		},
		{
			name: "both slashes",
			a:    "/",
			b:    "/",
			want: "/",
		},
		{
			name: "both empty",
			a:    "",
			b:    "",
			want: "/",
		},
		{
			name: "real paths",
			a:    "/api/v1/proxy/49983",
			b:    "/process.Process/Start",
			want: "/api/v1/proxy/49983/process.Process/Start",
		},
		{
			name: "real paths with trailing slash on base",
			a:    "/api/v1/proxy/49983/",
			b:    "/process.Process/Start",
			want: "/api/v1/proxy/49983/process.Process/Start",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := singleJoiningSlash(tt.a, tt.b)
			if got != tt.want {
				t.Errorf("singleJoiningSlash(%q, %q) = %q, want %q", tt.a, tt.b, got, tt.want)
			}
		})
	}
}

// TestNewEnvdReverseProxy_RewriteOnly guards the Go requirement that a
// ReverseProxy has exactly one of Director or Rewrite set. The previous
// NewSingleHostReverseProxy + Rewrite combination set BOTH, and every
// proxied data-plane request failed with 502 "ReverseProxy must have
// exactly one of Director or Rewrite set" (caught by the multi-replica E2E,
// the first test to reach proxy.ServeHTTP with a valid token).
func TestNewEnvdReverseProxy_RewriteOnly(t *testing.T) {
	target, err := url.Parse("http://envd.internal:49983/base")
	if err != nil {
		t.Fatal(err)
	}
	proxy := newEnvdReverseProxy(target, "tok-123", "proxy-test")
	if proxy.Director != nil {
		t.Error("Director must be nil when Rewrite is used")
	}
	if proxy.Rewrite == nil {
		t.Error("Rewrite must be set")
	}
}

func TestNewEnvdReverseProxy_ForwardsRequest(t *testing.T) {
	var gotAuth, gotPath, gotHost, gotCT string
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotPath = r.URL.Path
		gotHost = r.Host
		gotCT = r.Header.Get("Content-Type")
		w.WriteHeader(http.StatusOK)
	}))
	defer backend.Close()

	target, err := url.Parse(backend.URL)
	if err != nil {
		t.Fatal(err)
	}
	proxy := newEnvdReverseProxy(target, "tok-abc", "proxy-test")

	req := httptest.NewRequest(http.MethodPost, "/process.Process/Start", strings.NewReader("{}"))
	req.Header.Set("Content-Type", "application/connect+proto")
	rr := httptest.NewRecorder()
	proxy.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("proxy returned %d: %s", rr.Code, rr.Body.String())
	}
	if gotAuth != "Bearer tok-abc" {
		t.Errorf("Authorization header: got %q, want %q", gotAuth, "Bearer tok-abc")
	}
	if gotPath != "/process.Process/Start" {
		t.Errorf("backend path: got %q", gotPath)
	}
	if gotHost != target.Host {
		t.Errorf("backend Host: got %q, want %q", gotHost, target.Host)
	}
	if gotCT != "application/connect+proto" {
		t.Errorf("Content-Type: got %q", gotCT)
	}
}

func TestEnvdReverseProxyPropagatesClientSpan(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	old := otel.GetTracerProvider()
	otel.SetTracerProvider(provider)
	t.Cleanup(func() {
		otel.SetTracerProvider(old)
		require.NoError(t, provider.Shutdown(context.Background()))
	})
	ctx, parent := provider.Tracer("test").Start(t.Context(), "gateway request")
	defer parent.End()

	headers := make(chan http.Header, 1)
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		headers <- r.Header.Clone()
		w.WriteHeader(http.StatusOK)
	}))
	defer backend.Close()
	target, err := url.Parse(backend.URL)
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "/process.Process/Start", nil).WithContext(ctx)
	req.Header.Set("baggage", "sensitive=test")
	rr := httptest.NewRecorder()
	newEnvdReverseProxy(target, "valid-token", "proxy-test").ServeHTTP(rr, req)
	require.Equal(t, http.StatusOK, rr.Code)
	forwarded := <-headers
	upstream := trace.SpanContextFromContext(propagation.TraceContext{}.Extract(t.Context(), propagation.HeaderCarrier(forwarded)))
	spans := recorder.Ended()
	require.Len(t, spans, 1)
	require.Equal(t, "envd.proxy", spans[0].Name())
	require.Equal(t, parent.SpanContext().SpanID(), spans[0].Parent().SpanID())
	require.Equal(t, parent.SpanContext().TraceID(), upstream.TraceID())
	require.Equal(t, spans[0].SpanContext().SpanID(), upstream.SpanID())
	require.Empty(t, forwarded.Get("baggage"))
}

type proxyMetricsAdapter struct {
	adapter.SandboxAdapter
	endpoint    string
	endpointErr error
	tokenErr    error
}

func (*proxyMetricsAdapter) Name() string { return "proxy-test" }

func (a *proxyMetricsAdapter) GetEnvdEndpoint(context.Context, string) (string, string, error) {
	return a.endpoint, "", a.endpointErr
}

func (a *proxyMetricsAdapter) ValidateAccessToken(context.Context, string, string) (bool, error) {
	return a.tokenErr == nil, a.tokenErr
}

func TestEnvdProxyCountsGatewayFailures(t *testing.T) {
	// Keep a listener bound and close each accepted connection before it
	// sends any headers so the reverse proxy encounters a transport error.
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		conn, _, err := http.NewResponseController(w).Hijack()
		if err == nil {
			_ = conn.Close()
		}
	}))
	t.Cleanup(upstream.Close)
	provider503 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(provider503.Close)
	internalError := errors.New("private-upstream-detail")
	for _, tc := range []struct {
		name, endpoint, reason string
		endpointErr, tokenErr  error
		status                 int
	}{
		{name: "token store", tokenErr: internalError, status: http.StatusBadGateway, reason: "token_validation"},
		{name: "lookup", endpointErr: internalError, status: http.StatusBadGateway, reason: "endpoint_lookup"},
		{name: "parse", endpoint: "%broken", status: http.StatusInternalServerError, reason: "invalid_endpoint"},
		{name: "transport", endpoint: upstream.URL, status: http.StatusBadGateway, reason: "upstream_proxy"},
		{name: "upstream status", endpoint: provider503.URL, status: http.StatusServiceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			metrics.Init(config.MetricsConfig{Enabled: true}, metrics.Sources{})
			t.Cleanup(metrics.Reset)
			reg := adapter.NewRegistry(sessionstore.NewMemory(), time.Hour)
			require.NoError(t, reg.Register(&proxyMetricsAdapter{endpoint: tc.endpoint, endpointErr: tc.endpointErr, tokenErr: tc.tokenErr}))
			srv := &Server{cfg: &config.Config{}, registry: reg}
			req := httptest.NewRequest(http.MethodGet, "/process", nil)
			req.Header.Set("E2b-Sandbox-Id", "sandbox-private-id")
			req.Header.Set("X-Access-Token", "private-token")
			res := httptest.NewRecorder()
			srv.envdProxyHandler().ServeHTTP(res, req)
			require.Equal(t, tc.status, res.Code)
			scrape := httptest.NewRecorder()
			metrics.Handler().ServeHTTP(scrape, httptest.NewRequest(http.MethodGet, "/metrics", nil))
			body := scrape.Body.String()
			if tc.reason != "" {
				require.Contains(t, body, `e2bgw_envd_proxy_failures_total{backend="proxy-test",reason="`+tc.reason+`"} 1`)
			} else {
				require.NotContains(t, body, "e2bgw_envd_proxy_failures_total")
				require.Contains(t, body, `e2bgw_envd_proxy_requests_total{backend="proxy-test",status_class="5xx"} 1`)
			}
			require.NotContains(t, body, "private-")
		})
	}
}
