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
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/e2bgateway/e2bgateway/internal/adapter"
	mockadapter "github.com/e2bgateway/e2bgateway/internal/adapter/mock"
	v1 "github.com/e2bgateway/e2bgateway/internal/api/v1"
	"github.com/e2bgateway/e2bgateway/internal/audit"
	"github.com/e2bgateway/e2bgateway/internal/sessionstore"
)

type operationOnlyAdapter struct {
	adapter.SandboxAdapter
	name         string
	operationErr error
	calls        int
	result       adapter.CodeExecutionResult
}

func (a *operationOnlyAdapter) Name() string { return a.name }
func (*operationOnlyAdapter) GetSandbox(context.Context, string) (*adapter.Sandbox, error) {
	return nil, errors.New("metadata unavailable")
}
func (a *operationOnlyAdapter) ExecuteCode(context.Context, string, *adapter.CodeExecutionRequest) (*adapter.CodeExecutionResult, error) {
	a.calls++
	return &a.result, a.operationErr
}
func (a *operationOnlyAdapter) RunCommand(context.Context, string, *adapter.CommandRequest) (*adapter.CommandResult, error) {
	a.calls++
	return &adapter.CommandResult{}, a.operationErr
}
func (a *operationOnlyAdapter) WriteFile(context.Context, string, *adapter.FileWriteRequest) error {
	a.calls++
	return a.operationErr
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
