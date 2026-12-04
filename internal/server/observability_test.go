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

package server_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/e2bgateway/e2bgateway/internal/config"
	"github.com/e2bgateway/e2bgateway/internal/metrics"
	"github.com/e2bgateway/e2bgateway/internal/server"
)

func TestObservabilitySandboxCreate(t *testing.T) {
	t.Cleanup(metrics.Reset)
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	old := otel.GetTracerProvider()
	otel.SetTracerProvider(provider)
	t.Cleanup(func() {
		otel.SetTracerProvider(old)
		require.NoError(t, provider.Shutdown(context.Background()))
	})

	cfg := newTestConfig(true)
	cfg.Observability.OTel.Enabled = true
	srv, err := server.New(cfg)
	require.NoError(t, err)

	req := httptest.NewRequest(http.MethodPost, "/sandboxes", strings.NewReader(`{"templateID":"base"}`))
	req.Header.Set("traceparent", "00-00000000000000000000000000000001-0000000000000002-01")
	res := httptest.NewRecorder()
	srv.Handler().ServeHTTP(res, req)
	require.Equal(t, http.StatusCreated, res.Code)

	scrape := httptest.NewRecorder()
	srv.Handler().ServeHTTP(scrape, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	require.Contains(t, scrape.Body.String(), `e2bgw_http_requests_total{backend="mock",method="POST",route="/sandboxes",status="201"} 1`)
	require.Contains(t, scrape.Body.String(), `e2bgw_http_request_duration_seconds_count{backend="mock",method="POST",route="/sandboxes"} 1`)

	spans := recorder.Ended()
	require.Len(t, spans, 2)
	child, root := spans[0], spans[1]
	require.Equal(t, "POST /sandboxes", root.Name())
	require.Equal(t, "0000000000000002", root.Parent().SpanID().String())
	require.Equal(t, "00000000000000000000000000000001", root.SpanContext().TraceID().String())
	require.Equal(t, "sandbox.create", child.Name())
	require.Equal(t, root.SpanContext().SpanID(), child.Parent().SpanID())

	// A sandbox created via the control plane is also attributed on its read route.
	var body struct {
		SandboxID string `json:"sandboxID"`
	}
	require.NoError(t, json.Unmarshal(res.Body.Bytes(), &body))
	require.NotEmpty(t, body.SandboxID)
	srv.Handler().ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/sandboxes/"+body.SandboxID, nil))
	scrape = httptest.NewRecorder()
	srv.Handler().ServeHTTP(scrape, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	require.Contains(t, scrape.Body.String(), `e2bgw_http_requests_total{backend="mock",method="GET",route="/sandboxes/{sandboxID}",status="200"} 1`)
}

func TestObservabilityRedisSessionStore(t *testing.T) {
	t.Cleanup(metrics.Reset)
	redis := miniredis.RunT(t)
	cfg := newTestConfig(true)
	cfg.SessionStore = config.SessionStoreConfig{Type: "redis", Addr: redis.Addr()}
	srv, err := server.New(cfg)
	require.NoError(t, err)
	check := func(want string) {
		t.Helper()
		res := httptest.NewRecorder()
		srv.Handler().ServeHTTP(res, httptest.NewRequest(http.MethodGet, "/metrics", nil))
		require.Equal(t, http.StatusOK, res.Code)
		require.Contains(t, res.Body.String(), "e2bgw_session_store_redis_up "+want+"\n")
	}
	check("1")
	redis.Close()
	check("0")
	require.NoError(t, redis.Restart())
	check("1")
}

func TestObservabilityWebSocketConnections(t *testing.T) {
	t.Cleanup(metrics.Reset)
	srv, err := server.New(newTestConfig(true))
	require.NoError(t, err)
	res := httptest.NewRecorder()
	srv.Handler().ServeHTTP(res, httptest.NewRequest(http.MethodPost, "/sandboxes", strings.NewReader(`{"templateID":"base"}`)))
	require.Equal(t, http.StatusCreated, res.Code)
	var sb struct {
		SandboxID string `json:"sandboxID"`
	}
	require.NoError(t, json.Unmarshal(res.Body.Bytes(), &sb))
	require.NotEmpty(t, sb.SandboxID)

	httpSrv := httptest.NewServer(srv.Handler())
	t.Cleanup(httpSrv.Close)
	path := "/sandboxes/" + sb.SandboxID + "/ws"
	scrape := func() string {
		res := httptest.NewRecorder()
		srv.Handler().ServeHTTP(res, httptest.NewRequest(http.MethodGet, "/metrics", nil))
		return res.Body.String()
	}
	failed := httptest.NewRecorder()
	srv.Handler().ServeHTTP(failed, httptest.NewRequest(http.MethodGet, path, nil))
	require.Equal(t, http.StatusBadRequest, failed.Code)
	const series = `e2bgw_websocket_active_connections{backend="mock"} `
	require.Contains(t, scrape(), series+"0\n")

	conn, resp, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(httpSrv.URL, "http")+path, nil)
	require.NoError(t, err)
	_ = resp.Body.Close()
	t.Cleanup(func() { _ = conn.Close() })
	require.Eventually(t, func() bool { return strings.Contains(scrape(), series+"1\n") }, time.Second, 5*time.Millisecond)
	require.NoError(t, conn.Close())
	require.Eventually(t, func() bool { return strings.Contains(scrape(), series+"0\n") }, time.Second, 5*time.Millisecond)
}
