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

package v1_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/e2bgateway/e2bgateway/internal/adapter"
	mockadapter "github.com/e2bgateway/e2bgateway/internal/adapter/mock"
	opensandboxadapter "github.com/e2bgateway/e2bgateway/internal/adapter/opensandbox"
	v1 "github.com/e2bgateway/e2bgateway/internal/api/v1"
	"github.com/e2bgateway/e2bgateway/internal/audit"
	"github.com/e2bgateway/e2bgateway/internal/metrics"
	"github.com/e2bgateway/e2bgateway/internal/sessionstore"
)

type operationOnlyAdapter struct {
	adapter.SandboxAdapter
	name         string
	operationErr error
	calls        int
	result       adapter.CodeExecutionResult
	operation    func() error
	sandboxIDs   []string
}

func (a *operationOnlyAdapter) perform() error {
	a.calls++
	if a.operation != nil {
		return a.operation()
	}
	return a.operationErr
}

func TestOperations_StopAfterUncertainFailure(t *testing.T) {
	for _, route := range []string{"code", "code/executions", "commands", "files", "processes", "processes/123/kill"} {
		for _, opErr := range []error{context.DeadlineExceeded, errors.New("response lost after operation"), errors.New("dependency not found")} {
			t.Run(route+"/"+opErr.Error(), func(t *testing.T) {
				reg := adapter.NewRegistry(sessionstore.NewMemory(), time.Hour)
				first := &operationOnlyAdapter{SandboxAdapter: mockadapter.New(nil), name: "first", operationErr: opErr}
				second := &operationOnlyAdapter{SandboxAdapter: mockadapter.New(nil), name: "second", operationErr: opErr}
				require.NoError(t, reg.Register(first))
				require.NoError(t, reg.Register(second))
				req := testWithChiParam("POST", "/sandboxes/id/"+route, `{"code":"pass","command":"true","path":"/tmp/test","content":"ok"}`, map[string]string{"sandboxID": "id", "processID": "123"})
				ctx, record := audit.WithRecord(req.Context())
				req = req.WithContext(ctx)
				req, attribution := metrics.TrackBackend(req)
				w := httptest.NewRecorder()
				operationHandler(route, reg)(w, req)
				require.Equal(t, http.StatusInternalServerError, w.Code)
				if route == "processes" {
					require.Equal(t, 2, first.calls+second.calls)
					backend := record.Snapshot().Backend
					require.Contains(t, []string{first.Name(), second.Name()}, backend)
					require.Equal(t, backend, attribution())
					return
				}
				require.Equal(t, 1, first.calls+second.calls, "an uncertain operation must never be retried on another backend")
				want := "first"
				if second.calls == 1 {
					want = "second"
				}
				require.Equal(t, want, record.Snapshot().Backend)
				require.Equal(t, want, attribution())
			})
		}
	}
}

func TestOperations_OpenSandboxEndpointErrors(t *testing.T) {
	for _, signed := range []bool{false, true} {
		for _, route := range []string{"code", "code/executions", "commands", "files", "processes", "processes/123/kill"} {
			for _, tc := range []struct {
				code   string
				status int
			}{
				{"DOCKER::SANDBOX_NOT_FOUND", http.StatusNotFound},
				{"KUBERNETES::SANDBOX_NOT_FOUND", http.StatusNotFound},
				{"KUBERNETES::POD_IP_NOT_AVAILABLE", http.StatusInternalServerError},
				{"UNKNOWN::SANDBOX_NOT_FOUND", http.StatusInternalServerError},
				{"", http.StatusInternalServerError},
			} {
				t.Run(fmt.Sprintf("signed=%v/%s/%s", signed, route, tc.code), func(t *testing.T) {
					var endpointCalls atomic.Int32
					server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						if strings.Contains(r.URL.Path, "endpoints") {
							endpointCalls.Add(1)
						}
						w.Header().Set("Content-Type", "application/json")
						w.WriteHeader(http.StatusNotFound)
						_, _ = fmt.Fprintf(w, `{"code":%q,"message":"endpoint unavailable"}`, tc.code)
					}))
					defer server.Close()
					reg := adapter.NewRegistry(sessionstore.NewMemory(), time.Hour)
					a, err := opensandboxadapter.New(opensandboxadapter.AdapterConfig{Name: "opensandbox", BaseURL: server.URL, UseSignedEndpoint: signed})
					require.NoError(t, err)
					require.NoError(t, reg.Register(a))
					req := testWithChiParam("POST", "/sandboxes/id/"+route, `{"code":"pass","command":"true","path":"/tmp/test","content":"ok"}`, map[string]string{"sandboxID": "id", "processID": "123"})
					ctx, record := audit.WithRecord(req.Context())
					req = req.WithContext(ctx)
					req, backend := metrics.TrackBackend(req)
					w := httptest.NewRecorder()
					operationHandler(route, reg)(w, req)
					require.Equal(t, tc.status, w.Code, w.Body.String())
					require.EqualValues(t, 1, endpointCalls.Load())
					wantBackend := ""
					if tc.status != http.StatusNotFound {
						wantBackend = a.Name()
					}
					require.Equal(t, wantBackend, record.Snapshot().Backend)
					require.Equal(t, wantBackend, backend())
				})
			}
		}
	}
}

func operationHandler(route string, reg *adapter.Registry) http.HandlerFunc {
	switch route {
	case "code":
		return v1.ExecuteCodeHandler(reg, nil)
	case "code/executions":
		return v1.StartExecutionHandler(reg, nil)
	case "commands":
		return v1.RunCommandHandler(reg, nil)
	case "processes":
		return v1.ListProcessesHandler(reg, nil)
	case "processes/123/kill":
		return v1.KillProcessHandler(reg, nil)
	default:
		return v1.WriteFileHandler(reg, nil)
	}
}

func (a *operationOnlyAdapter) Name() string { return a.name }
func (*operationOnlyAdapter) GetSandbox(context.Context, string) (*adapter.Sandbox, error) {
	return nil, errors.New("metadata unavailable")
}
func (a *operationOnlyAdapter) ExecuteCode(_ context.Context, id string, _ *adapter.CodeExecutionRequest) (*adapter.CodeExecutionResult, error) {
	a.sandboxIDs = append(a.sandboxIDs, id)
	return &a.result, a.perform()
}
func (a *operationOnlyAdapter) RunCommand(_ context.Context, id string, _ *adapter.CommandRequest) (*adapter.CommandResult, error) {
	a.sandboxIDs = append(a.sandboxIDs, id)
	return &adapter.CommandResult{}, a.perform()
}
func (a *operationOnlyAdapter) WriteFile(_ context.Context, id string, _ *adapter.FileWriteRequest) error {
	a.sandboxIDs = append(a.sandboxIDs, id)
	return a.perform()
}

func (a *operationOnlyAdapter) ListProcesses(_ context.Context, id string) ([]*adapter.ProcessInfo, error) {
	a.sandboxIDs = append(a.sandboxIDs, id)
	return nil, a.perform()
}

func (a *operationOnlyAdapter) KillProcess(_ context.Context, id, processID string) error {
	a.sandboxIDs = append(a.sandboxIDs, id)
	if processID != "123" {
		return fmt.Errorf("unexpected process ID %q", processID)
	}
	return a.perform()
}

func TestProcessOperations_PreserveAdapterStatus(t *testing.T) {
	for _, route := range []string{"processes", "processes/123/kill"} {
		for _, code := range []int{http.StatusNotFound, http.StatusBadGateway, http.StatusNotImplemented} {
			t.Run(fmt.Sprintf("%s/%d", route, code), func(t *testing.T) {
				reg := adapter.NewRegistry(sessionstore.NewMemory(), time.Hour)
				a := &operationOnlyAdapter{name: "first", operationErr: &statusError{status: code, msg: "process API error"}}
				b := &operationOnlyAdapter{name: "second", operationErr: a.operationErr}
				require.NoError(t, reg.Register(a))
				require.NoError(t, reg.Register(b))
				req := testWithChiParam("POST", "/sandboxes/id/"+route, "", map[string]string{"sandboxID": "id", "processID": "123"})
				w := httptest.NewRecorder()
				operationHandler(route, reg)(w, req)
				require.Equal(t, code, w.Code, w.Body.String())
				wantCalls := 1
				if route == "processes" {
					wantCalls = 2
				}
				require.Equal(t, wantCalls, a.calls+b.calls)
			})
		}
	}
}

func TestListProcesses_FallbackAfterBackendError(t *testing.T) {
	for _, code := range []int{http.StatusNotFound, http.StatusBadGateway} {
		for _, cancelRequest := range []bool{false, true} {
			t.Run(fmt.Sprintf("status=%d/cancel=%t", code, cancelRequest), func(t *testing.T) {
				reg := adapter.NewRegistry(unavailableRoutingStore{Store: sessionstore.NewMemory()}, time.Hour)
				req := testWithChiParam(http.MethodGet, "/sandboxes/id/processes", "", map[string]string{"sandboxID": "id"})
				ctx, cancel := context.WithCancel(req.Context())
				defer cancel()
				ctx, record := audit.WithRecord(ctx)
				req, backend := metrics.TrackBackend(req.WithContext(ctx))
				attempted := make([]string, 0, 2)
				for _, name := range []string{"first", "second"} {
					a := &operationOnlyAdapter{name: name}
					a.operation = func() error {
						attempted = append(attempted, name)
						if len(attempted) == 1 {
							if cancelRequest {
								cancel()
							}
							return &statusError{status: code, msg: "backend unavailable"}
						}
						return nil
					}
					require.NoError(t, reg.Register(a))
				}
				w := httptest.NewRecorder()
				v1.ListProcessesHandler(reg, nil)(w, req)
				if cancelRequest {
					require.Equal(t, http.StatusInternalServerError, w.Code)
					require.Len(t, attempted, 1)
					require.Empty(t, backend())
					require.Empty(t, record.Snapshot().Backend)
					return
				}
				require.Equal(t, http.StatusOK, w.Code, w.Body.String())
				require.JSONEq(t, `[]`, w.Body.String())
				require.Len(t, attempted, 2)
				require.NotEqual(t, attempted[0], attempted[1])
				require.Equal(t, attempted[1], backend())
				require.Equal(t, attempted[1], record.Snapshot().Backend)
			})
		}
	}
}

func TestProcessOperations_MappedOwner(t *testing.T) {
	for _, route := range []string{"processes", "processes/123/kill"} {
		t.Run(route, func(t *testing.T) {
			reg := adapter.NewRegistry(sessionstore.NewMemory(), time.Hour)
			owner := &operationOnlyAdapter{name: "owner", operationErr: adapter.ErrSandboxNotFound}
			other := &operationOnlyAdapter{name: "other"}
			require.NoError(t, reg.Register(owner))
			require.NoError(t, reg.Register(other))
			require.NoError(t, reg.SandboxBackend().Set(t.Context(), "id", owner.Name()))
			req := testWithChiParam(http.MethodPost, "/sandboxes/id/"+route, "", map[string]string{"sandboxID": "id", "processID": "123"})
			w := httptest.NewRecorder()
			operationHandler(route, reg)(w, req)
			require.Equal(t, http.StatusNotFound, w.Code)
			require.Equal(t, []string{"id"}, owner.sandboxIDs)
			require.Zero(t, other.calls)
		})
	}
}

func TestProcessOperations_OpenSandboxCommandFailure(t *testing.T) {
	for _, route := range []string{"processes", "processes/123/kill"} {
		t.Run(route, func(t *testing.T) {
			var commands atomic.Int32
			execd := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost && r.URL.Path == "/command" {
					commands.Add(1)
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadGateway)
				_, _ = w.Write([]byte(`{"code":"BACKEND_RESPONSE_FAILED","message":"private backend detail"}`))
			}))
			defer execd.Close()
			lifecycle := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprintf(w, `{"endpoint":%q}`, execd.URL)
			}))
			defer lifecycle.Close()
			reg := adapter.NewRegistry(sessionstore.NewMemory(), time.Hour)
			a, err := opensandboxadapter.New(opensandboxadapter.AdapterConfig{Name: "opensandbox", BaseURL: lifecycle.URL})
			require.NoError(t, err)
			require.NoError(t, reg.Register(a))
			require.NoError(t, reg.SandboxBackend().Set(t.Context(), "id", a.Name()))
			req := testWithChiParam(http.MethodPost, "/sandboxes/id/"+route, "", map[string]string{"sandboxID": "id", "processID": "123"})
			w := httptest.NewRecorder()
			operationHandler(route, reg)(w, req)
			require.Equal(t, http.StatusInternalServerError, w.Code, w.Body.String())
			require.NotContains(t, w.Body.String(), "private backend detail")
			require.EqualValues(t, 1, commands.Load())
		})
	}
}

func TestOperations_ExplicitMissAndCancellation(t *testing.T) {
	for _, route := range []string{"code", "code/executions", "commands", "files", "processes", "processes/123/kill"} {
		for _, mode := range []string{"miss-then-success", "all-missing", "cancel-before-operation", "cancel-after-miss"} {
			t.Run(route+"/"+mode, func(t *testing.T) {
				reg := adapter.NewRegistry(sessionstore.NewMemory(), time.Hour)
				req := testWithChiParam("POST", "/sandboxes/id/"+route, `{"code":"pass","command":"true","path":"/tmp/test","content":"ok"}`, map[string]string{"sandboxID": "id", "processID": "123"})
				ctx, cancel := context.WithCancel(req.Context())
				defer cancel()
				calls := 0
				var successful string
				candidates := make([]*operationOnlyAdapter, 0, 2)
				for _, name := range []string{"first", "second"} {
					a := &operationOnlyAdapter{SandboxAdapter: mockadapter.New(nil), name: name}
					a.operation = func() error {
						calls++
						if mode == "cancel-after-miss" {
							cancel()
						}
						if mode == "miss-then-success" && calls == 2 {
							successful = name
							return nil
						}
						return adapter.ErrSandboxNotFound
					}
					require.NoError(t, reg.Register(a))
					candidates = append(candidates, a)
				}
				if mode == "cancel-before-operation" {
					cancel()
				}
				ctx, record := audit.WithRecord(ctx)
				req = req.WithContext(ctx)
				req, backend := metrics.TrackBackend(req)
				w := httptest.NewRecorder()
				operationHandler(route, reg)(w, req)
				for _, a := range candidates {
					for _, id := range a.sandboxIDs {
						require.Equal(t, "id", id)
					}
				}
				switch mode {
				case "miss-then-success":
					require.Less(t, w.Code, 300)
					if route == "processes" {
						require.Equal(t, http.StatusOK, w.Code)
						require.JSONEq(t, `[]`, w.Body.String())
					}
					if route == "processes/123/kill" {
						require.Equal(t, http.StatusNoContent, w.Code)
						require.Empty(t, w.Body.String())
					}
					require.Equal(t, 2, calls)
				case "all-missing":
					require.Equal(t, http.StatusNotFound, w.Code)
					require.Equal(t, 2, calls)
				case "cancel-before-operation":
					require.Equal(t, http.StatusInternalServerError, w.Code)
					require.Zero(t, calls)
				case "cancel-after-miss":
					require.Equal(t, http.StatusInternalServerError, w.Code)
					require.Equal(t, 1, calls)
				}
				require.Equal(t, successful, record.Snapshot().Backend)
				require.Equal(t, successful, backend())
			})
		}
	}
}

func TestOperations_DoNotDependOnMetadata(t *testing.T) {
	for _, route := range []string{"code", "code/executions", "commands", "files"} {
		for _, mode := range []string{"unmapped", "store-outage", "mapped-error", "missing", "operation-error", "multi-fallback"} {
			t.Run(route+"/"+mode, func(t *testing.T) {
				var store sessionstore.Store = sessionstore.NewMemory()
				if mode == "store-outage" {
					store = unavailableRoutingStore{Store: store}
				}
				reg := adapter.NewRegistry(store, time.Hour)
				a := &operationOnlyAdapter{SandboxAdapter: mockadapter.New(nil), name: "owner"}
				want := http.StatusOK
				if route == "files" {
					want = http.StatusNoContent
				}
				if route == "code/executions" {
					want = http.StatusAccepted
				}
				if mode == "missing" {
					a.operationErr = errors.New("sandbox not found")
					want = http.StatusNotFound
				}
				if mode == "mapped-error" || mode == "operation-error" {
					a.operationErr = errors.New("operation unavailable")
					want = http.StatusInternalServerError
				}
				require.NoError(t, reg.Register(a))
				other := &operationOnlyAdapter{SandboxAdapter: mockadapter.New(nil), name: "other", operationErr: errors.New("sandbox not found")}
				if mode == "mapped-error" {
					require.NoError(t, reg.Register(other))
					require.NoError(t, reg.SandboxBackend().Set(t.Context(), "id", a.Name()))
				}
				if mode == "multi-fallback" {
					require.NoError(t, reg.Register(other))
				}
				var handler http.HandlerFunc
				switch route {
				case "code":
					handler = v1.ExecuteCodeHandler(reg, nil)
				case "code/executions":
					handler = v1.StartExecutionHandler(reg, nil)
				case "commands":
					handler = v1.RunCommandHandler(reg, nil)
				case "files":
					handler = v1.WriteFileHandler(reg, nil)
				}
				req := testWithChiParam("POST", "/sandboxes/id/"+route, `{"code":"pass","command":"true","path":"/tmp/test","content":"ok"}`, map[string]string{"sandboxID": "id"})
				ctx, record := audit.WithRecord(req.Context())
				req = req.WithContext(ctx)
				w := httptest.NewRecorder()
				handler(w, req)
				require.Equal(t, want, w.Code, w.Body.String())
				require.Equal(t, 1, a.calls)
				if mode != "multi-fallback" {
					require.Zero(t, other.calls)
				}
				if want < 300 {
					require.Equal(t, "owner", record.Snapshot().Backend)
				}
				if mode == "operation-error" {
					require.Equal(t, "owner", record.Snapshot().Backend)
				}
				if mode == "missing" {
					require.Empty(t, record.Snapshot().Backend)
				}
			})
		}
	}
}

func TestExecuteCodeHandler_AuditOutcome(t *testing.T) {
	for _, result := range []adapter.CodeExecutionResult{{}, {ExitCode: 2}, {Error: "execution failed"}} {
		reg := adapter.NewRegistry(sessionstore.NewMemory(), time.Hour)
		a := &operationOnlyAdapter{SandboxAdapter: mockadapter.New(nil), name: "owner", result: result}
		require.NoError(t, reg.Register(a))
		require.NoError(t, reg.SandboxBackend().Set(t.Context(), "id", a.Name()))
		req := testWithChiParam("POST", "/sandboxes/id/code", `{"code":"pass"}`, map[string]string{"sandboxID": "id"})
		ctx, record := audit.WithRecord(req.Context())
		req = req.WithContext(ctx)
		w := httptest.NewRecorder()
		v1.ExecuteCodeHandler(reg, nil)(w, req)
		require.Equal(t, http.StatusOK, w.Code)
		if result.ExitCode != 0 || result.Error != "" {
			require.Equal(t, "failure", record.Snapshot().Outcome)
		} else {
			require.Empty(t, record.Snapshot().Outcome)
		}
	}
}
