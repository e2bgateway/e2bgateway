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
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/e2bgateway/e2bgateway/internal/adapter"
	mockadapter "github.com/e2bgateway/e2bgateway/internal/adapter/mock"
	"github.com/e2bgateway/e2bgateway/internal/api/dto"
	"github.com/e2bgateway/e2bgateway/internal/auth"
	"github.com/e2bgateway/e2bgateway/internal/config"
	"github.com/e2bgateway/e2bgateway/internal/routing"
	"github.com/e2bgateway/e2bgateway/internal/sessionstore"
)

type delayedMock struct {
	adapter.SandboxAdapter
	name  string
	delay time.Duration
}

func (m delayedMock) Name() string { return m.name }

func (m delayedMock) CreateSandbox(ctx context.Context, req *adapter.CreateSandboxRequest) (*adapter.Sandbox, error) {
	timer := time.NewTimer(m.delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-timer.C:
	}
	sbx, err := m.SandboxAdapter.CreateSandbox(ctx, req)
	if err != nil {
		return nil, err
	}
	result := *sbx
	result.ClientID = m.name // Expose the choice through the existing response field in the test only.
	return &result, nil
}

func TestLatencyRoutingHTTP(t *testing.T) {
	tests := []struct {
		strategy string
		wantFast int
	}{
		{strategy: "weighted", wantFast: 6},
		{strategy: "latency-based", wantFast: 11},
	}
	for _, tt := range tests {
		t.Run(tt.strategy, func(t *testing.T) {
			counts := runLatencyRoutingWorkload(t, tt.strategy)
			require.Equal(t, tt.wantFast, counts["fast"])
			require.Equal(t, 12-tt.wantFast, counts["slow"])
		})
	}
}

func runLatencyRoutingWorkload(t *testing.T, strategy string) map[string]int {
	t.Helper()
	reg := adapter.NewRegistry(sessionstore.NewMemory(), time.Hour)
	require.NoError(t, reg.Register(delayedMock{SandboxAdapter: mockadapter.New(nil), name: "fast", delay: time.Millisecond}))
	require.NoError(t, reg.Register(delayedMock{SandboxAdapter: mockadapter.New(nil), name: "slow", delay: 100 * time.Millisecond}))
	cfg := &config.Config{Routing: config.RoutingConfig{
		Strategy:       strategy,
		DefaultBackend: "slow",
		Strategies:     []config.RoutingStrategy{{Name: "weighted", Rules: []config.RoutingRule{{Backend: "fast"}, {Backend: "slow"}}}},
	}}
	mgr, err := auth.NewManager(cfg.Auth)
	require.NoError(t, err)
	s := &Server{cfg: cfg, registry: reg, routeMgr: routing.NewRouter(cfg.Routing, reg), authMgr: mgr}
	t.Cleanup(s.routeMgr.Stop)
	httpServer := httptest.NewServer(s.buildRouter())
	t.Cleanup(httpServer.Close)
	client := httpServer.Client()
	client.Timeout = 5 * time.Second

	counts := make(map[string]int)
	for i := range 12 {
		counts[postLatencyRoutingSandbox(t, client, httpServer.URL)]++
		if i == 1 {
			require.Equal(t, map[string]int{"fast": 1, "slow": 1}, counts, "cold start must sample both backends")
		}
	}
	t.Logf("%s: %v", strategy, counts)
	return counts
}

func postLatencyRoutingSandbox(t *testing.T, client *http.Client, baseURL string) string {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, baseURL+"/sandboxes", strings.NewReader(`{"templateID":"base"}`))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	res, err := client.Do(req)
	require.NoError(t, err)
	defer res.Body.Close()
	require.Equal(t, http.StatusCreated, res.StatusCode)
	var parsed dto.SandboxCreateResponse
	require.NoError(t, json.NewDecoder(res.Body).Decode(&parsed))
	require.NotEmpty(t, parsed.SandboxID)
	return parsed.ClientID
}
