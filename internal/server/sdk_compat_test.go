//go:build sdkcompat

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
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/e2bgateway/e2bgateway/internal/adapter"
	"github.com/e2bgateway/e2bgateway/internal/adapter/mock"
	"github.com/e2bgateway/e2bgateway/internal/config"
	"github.com/e2bgateway/e2bgateway/internal/routing"
)

const compatKey = "sdk-compat-fixture-key"

type compatStatus struct {
	http.ResponseWriter
	status int
}

func (w *compatStatus) WriteHeader(status int) {
	w.status = status
	w.ResponseWriter.WriteHeader(status)
}

func (w *compatStatus) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func compatGateway(t *testing.T, mutate bool, connectStatus *atomic.Int32) *httptest.Server {
	t.Helper()
	cfg := &config.Config{
		Server: config.ServerConfig{
			HTTP: config.HTTPConfig{Address: "127.0.0.1:0"}, EnvdDomain: "compat.invalid",
		},
		Backends: []config.BackendConfig{{Name: "mock", Type: "mock", Enabled: true}},
		Auth:     config.AuthConfig{Providers: []config.AuthProviderConfig{{Type: "apikey", Keys: []string{compatKey}}}},
	}
	s, err := New(cfg)
	require.NoError(t, err)
	s.registry = adapter.NewRegistry(s.sessionStore, time.Hour)
	base := mock.New(s.registry)
	upstream := httptest.NewServer(compatEnvd(base))
	t.Cleanup(upstream.Close)
	require.NoError(t, s.registry.Register(&compatAdapter{SandboxAdapter: base, endpoint: upstream.URL}))
	s.routeMgr = routing.NewRouter(cfg.Routing, s.registry)
	router := s.buildRouter()
	var handlers sync.WaitGroup
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handlers.Add(1)
		defer handlers.Done()
		if r.Method == http.MethodPost && (r.URL.Path == "/sandboxes" || r.URL.Path == "/v2/sandboxes") {
			compatCreateResponse(t, router, w, r, mutate)
			return
		}
		status := &compatStatus{ResponseWriter: w, status: http.StatusOK}
		router.ServeHTTP(status, r)
		if connectStatus != nil && r.Method == http.MethodPost && r.URL.Path == "/v2/sandboxes/mock-1/connect" {
			connectStatus.Store(int32(status.status))
		}
		if strings.EqualFold(r.Header.Get("Upgrade"), "websocket") && status.status == http.StatusOK {
			status.status = http.StatusSwitchingProtocols
		}
		t.Logf("wire %s %s -> %d", r.Method, r.URL.Path, status.status)
	}))
	t.Cleanup(func() {
		gateway.Close()
		// Close drains normal HTTP requests, not hijacked WebSockets. The
		// client closes those sockets; wait for their final wire logs before
		// testing.T is torn down. All handlers have entered before Close returns.
		handlers.Wait()
	})
	return gateway
}

func compatCreateResponse(t *testing.T, router http.Handler, w http.ResponseWriter, r *http.Request, mutate bool) {
	t.Helper()
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, r)
	body := recorder.Body.Bytes()
	var fields map[string]json.RawMessage
	if json.Unmarshal(body, &fields) == nil {
		if mutate {
			value := fields["sandboxID"]
			if recorder.Code != http.StatusCreated || len(value) == 0 {
				t.Error("mutation test did not receive a successful create response with sandboxID")
			}

			delete(fields, "sandboxID")
			fields["renamedSandboxID"] = value
			body, _ = json.Marshal(fields)
		}
		expected := []string{"domain", "envdAccessToken", "envdVersion", "sandboxID", "templateID"}
		var missing []string
		for _, key := range expected {
			if _, ok := fields[key]; !ok {
				missing = append(missing, key)
			}
		}
		t.Logf("wire %s %s -> %d response fields=%v missing=%v", r.Method, r.URL.Path, recorder.Code,
			slices.Sorted(maps.Keys(fields)), missing)
	} else {
		t.Logf("wire %s %s -> %d response is not a JSON object", r.Method, r.URL.Path, recorder.Code)
		if mutate {
			t.Error("mutation test requires a JSON create response")
		}
	}
	maps.Copy(w.Header(), recorder.Header())
	w.WriteHeader(recorder.Code)
	_, _ = w.Write(body)
}

func TestSDKCompatibility(t *testing.T) {
	client := os.Getenv("SDK_COMPAT_CLIENT")
	if client == "" {
		t.Fatal("set SDK_COMPAT_CLIENT using hack/sdk-compat.py run")
	}
	versions := strings.Fields(os.Getenv("SDK_COMPAT_VERSIONS"))
	require.Len(t, versions, 2)
	for _, mutate := range []bool{false, true} {
		name := "contract"
		if mutate {
			name = "renamed_sandbox_id"
		}
		t.Run(name, func(t *testing.T) {
			var connectStatus atomic.Int32
			gateway := compatGateway(t, mutate, &connectStatus)
			command := os.Getenv("SDK_COMPAT_EXECUTABLE")
			// Reserve time to drain output and report a stalled child before the test timeout.
			deadline, ok := t.Deadline()
			if !ok {
				deadline = time.Now().Add(90 * time.Second)
			}
			deadline = deadline.Add(-2 * time.Second)
			ctx, cancel := context.WithDeadline(t.Context(), deadline)
			defer cancel()
			cmd := exec.CommandContext(ctx, command, append([]string{client}, versions...)...)
			cmd.WaitDelay = time.Second
			cmd.Env = slices.DeleteFunc(os.Environ(), func(entry string) bool {
				return strings.HasPrefix(strings.ToUpper(entry), "E2B_")
			})
			cmd.Env = append(cmd.Env, "E2B_API_KEY="+compatKey, "E2B_API_URL="+gateway.URL,
				"E2B_SANDBOX_URL="+gateway.URL, "E2B_DOMAIN=unused.invalid", "E2B_DEBUG=false",
				"NO_PROXY=127.0.0.1")
			output, err := cmd.CombinedOutput()
			t.Logf("SDK results:\n%s", output)
			require.NoError(t, ctx.Err(), "SDK client did not finish before its deadline")
			if mutate {
				var exit *exec.ExitError
				require.ErrorAs(t, err, &exit)
				require.Contains(t, strings.ReplaceAll(string(output), " ", ""), `"case":"create","status":"fail"`)
				return
			}
			require.NoError(t, err)
			if strings.Contains(strings.ReplaceAll(string(output), " ", ""), `"case":"connect","status":"unsupported"`) {
				require.EqualValues(t, http.StatusNotFound, connectStatus.Load(), "only the missing connect route is a known gap")
			} else {
				require.Contains(t, []int32{http.StatusOK, http.StatusCreated}, connectStatus.Load())
			}
		})
	}
}

// These are gateway-specific protocol operations with no official SDK method.
func TestSDKCompatibilityGatewayProtocols(t *testing.T) {
	gateway := compatGateway(t, false, nil)
	t.Run("warm_pools", func(t *testing.T) {
		res := compatRequest(t, gateway, http.MethodPost, "/warm-pools", `{"templateID":"base","targetSize":2}`)
		require.Equal(t, http.StatusCreated, res.StatusCode)
		var pool struct {
			ID string `json:"warmPoolID"`
		}
		require.NoError(t, json.NewDecoder(res.Body).Decode(&pool))
		require.NotEmpty(t, pool.ID)
		listed := compatRequest(t, gateway, http.MethodGet, "/warm-pools", "")
		require.Equal(t, http.StatusOK, listed.StatusCode)
		body, err := io.ReadAll(listed.Body)
		require.NoError(t, err)
		require.Contains(t, string(body), pool.ID)
	})
	t.Run("websocket", func(t *testing.T) {
		res := compatRequest(t, gateway, http.MethodPost, "/sandboxes", `{"templateID":"base"}`)
		require.Equal(t, http.StatusCreated, res.StatusCode)
		var sandbox struct {
			ID    string `json:"sandboxID"`
			Token string `json:"envdAccessToken"`
		}
		require.NoError(t, json.NewDecoder(res.Body).Decode(&sandbox))
		require.NotEmpty(t, sandbox.ID)
		require.NotEmpty(t, sandbox.Token)
		header := http.Header{"X-Api-Key": {compatKey}, "X-Access-Token": {sandbox.Token}}
		conn, resp, err := websocket.DefaultDialer.DialContext(t.Context(), "ws"+strings.TrimPrefix(gateway.URL, "http")+"/sandboxes/"+sandbox.ID+"/ws", header)
		if resp != nil {
			defer resp.Body.Close()
		}
		require.NoError(t, err)
		defer conn.Close()
		require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
		require.NoError(t, conn.WriteJSON(map[string]any{"type": "code/exec", "data": map[string]string{"code": "print('compat')", "language": "python"}}))
		for _, kind := range []string{"stdout", "result"} {
			var frame struct {
				Type string `json:"type"`
				Data struct {
					Content string `json:"content"`
					Exit    *int   `json:"exitCode"`
				} `json:"data"`
			}
			require.NoError(t, conn.ReadJSON(&frame))
			require.Equal(t, kind, frame.Type)
			if kind == "stdout" {
				require.Equal(t, "[mock] executed: print('compat')\n", frame.Data.Content)
			} else {
				require.NotNil(t, frame.Data.Exit)
				require.Zero(t, *frame.Data.Exit)
			}
		}
	})
}

func compatRequest(t *testing.T, gateway *httptest.Server, method, path, body string) *http.Response {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, gateway.URL+path, strings.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("X-API-Key", compatKey)
	req.Header.Set("Content-Type", "application/json")
	res, err := gateway.Client().Do(req)
	require.NoError(t, err)
	t.Cleanup(func() { _ = res.Body.Close() })
	return res
}
