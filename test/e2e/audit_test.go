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

package e2e

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/e2bgateway/e2bgateway/internal/config"
	"github.com/e2bgateway/e2bgateway/internal/server"
	publicaudit "github.com/e2bgateway/e2bgateway/pkg/audit"
)

func TestE2E_AuditWebhookLifecycleAndFailure(t *testing.T) {
	var mu sync.Mutex
	var events []publicaudit.Event
	var fail atomic.Bool
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fail.Load() {
			w.WriteHeader(503)
			return
		}
		var batch struct {
			Events []publicaudit.Event `json:"events"`
		}
		if json.NewDecoder(r.Body).Decode(&batch) != nil {
			w.WriteHeader(400)
			return
		}
		mu.Lock()
		events = append(events, batch.Events...)
		mu.Unlock()
		w.WriteHeader(204)
	}))
	defer receiver.Close()
	cfg := mockServerConfig()
	cfg.Audit = config.AuditConfig{Enabled: true, SampleRate: 1, QueueSize: 32, BatchSize: 1, FlushInterval: time.Millisecond, WriteTimeout: time.Second, ShutdownTimeout: time.Second, Sinks: map[string]config.AuditSinkConfig{"webhook": {Enabled: true, URL: receiver.URL, MaxRetries: 1}}}
	srv, err := server.New(cfg)
	require.NoError(t, err)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	defer func() { _ = srv.Stop(context.Background()) }()
	resp, err := http.Post(ts.URL+"/sandboxes", "application/json", strings.NewReader(`{"templateID":"base"}`))
	require.NoError(t, err)
	require.Equal(t, 201, resp.StatusCode)
	var created struct {
		SandboxID string `json:"sandboxID"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&created))
	resp.Body.Close()
	require.Eventually(t, func() bool { mu.Lock(); defer mu.Unlock(); return len(events) == 1 }, time.Second, time.Millisecond*10)
	fail.Store(true)
	client := &http.Client{Timeout: time.Second}
	req, err := http.NewRequest("DELETE", ts.URL+"/sandboxes/"+created.SandboxID, nil)
	require.NoError(t, err)
	resp, err = client.Do(req)
	require.NoError(t, err)
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	require.Equal(t, 204, resp.StatusCode)
	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, created.SandboxID, events[0].ResourceID)
	require.Equal(t, "create", events[0].Action)
}
