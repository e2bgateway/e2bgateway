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
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/e2bgateway/e2bgateway/internal/config"
	"github.com/e2bgateway/e2bgateway/internal/server"
	publicaudit "github.com/e2bgateway/e2bgateway/pkg/audit"
)

type auditCollector struct {
	mu     sync.Mutex
	events []publicaudit.Event
}

func (c *auditCollector) Write(_ context.Context, events []publicaudit.Event) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.events = append(c.events, events...)
	return nil
}
func (c *auditCollector) Close(context.Context) error { return nil }

func TestAuditLifecycleAndRejectedRequest(t *testing.T) {
	collector := &auditCollector{}
	registry := publicaudit.NewRegistry()
	require.NoError(t, registry.Register("test", func(context.Context, map[string]any) (publicaudit.Sink, error) { return collector, nil }))
	cfg := newTestConfig(true)
	cfg.Audit = config.AuditConfig{Enabled: true, SampleRate: 1, QueueSize: 32, BatchSize: 10, FlushInterval: time.Millisecond, WriteTimeout: time.Second, ShutdownTimeout: time.Second, Sinks: map[string]config.AuditSinkConfig{"test": {Enabled: true}}}
	cfg.Auth.Providers = []config.AuthProviderConfig{{Type: "apikey", Keys: []string{"secret-key"}}}
	srv, err := server.New(cfg, server.WithAuditRegistry(registry))
	require.NoError(t, err)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	request := func(method, path, body, key string) *http.Response {
		r, err := http.NewRequest(method, ts.URL+path, strings.NewReader(body))
		require.NoError(t, err)
		r.Header.Set("X-API-Key", key)
		r.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(r)
		require.NoError(t, err)
		return resp
	}
	resp := request("POST", "/sandboxes", `{"templateID":"base","envVars":{"SECRET":"sensitive-env-value"}}`, "secret-key")
	require.Equal(t, 201, resp.StatusCode)
	var created struct {
		SandboxID string `json:"sandboxID"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&created))
	resp.Body.Close()
	resp = request("DELETE", "/sandboxes/"+created.SandboxID, "", "secret-key")
	require.Equal(t, 204, resp.StatusCode)
	resp.Body.Close()
	resp = request("POST", "/sandboxes?token=secret-query", `{"code":"secret-code"}`, "wrong-key")
	require.Equal(t, 401, resp.StatusCode)
	resp.Body.Close()
	require.NoError(t, srv.Stop(context.Background()))
	collector.mu.Lock()
	events := append([]publicaudit.Event(nil), collector.events...)
	collector.mu.Unlock()
	require.Len(t, events, 3)
	require.Equal(t, "create", events[0].Action)
	require.Equal(t, created.SandboxID, events[0].ResourceID)
	require.Equal(t, "mock", events[0].Backend)
	require.Equal(t, "kill", events[1].Action)
	require.Equal(t, created.SandboxID, events[1].ResourceID)
	require.Equal(t, 401, events[2].Status)
	for _, e := range events {
		require.NotEmpty(t, e.RequestID)
		require.NotEmpty(t, e.EventID)
	}
	data, err := json.Marshal(events)
	require.NoError(t, err)
	for _, secret := range []string{"secret-key", "wrong-key", "sensitive-env-value", "secret-code", "secret-query"} {
		require.NotContains(t, string(data), secret)
	}
}
