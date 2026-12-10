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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/e2bgateway/e2bgateway/internal/adapter"
	mockadapter "github.com/e2bgateway/e2bgateway/internal/adapter/mock"
	"github.com/e2bgateway/e2bgateway/internal/adapter/opensandbox"
	"github.com/e2bgateway/e2bgateway/internal/api/dto"
	v1 "github.com/e2bgateway/e2bgateway/internal/api/v1"
	"github.com/e2bgateway/e2bgateway/internal/audit"
	"github.com/e2bgateway/e2bgateway/internal/config"
	"github.com/e2bgateway/e2bgateway/internal/metrics"
	"github.com/e2bgateway/e2bgateway/internal/routing"
	"github.com/e2bgateway/e2bgateway/internal/server/middleware"
	"github.com/e2bgateway/e2bgateway/internal/sessionstore"
	testmock "github.com/e2bgateway/e2bgateway/test/mock"
)

func setupTestRouter() (*adapter.Registry, *routing.Router) {
	reg := adapter.NewRegistry(sessionstore.NewMemory(), time.Hour)
	_ = reg.Register(mockadapter.New(nil))

	r := routing.NewRouter(config.RoutingConfig{
		DefaultBackend: "mock",
		Strategy:       "static",
	}, reg)

	return reg, r
}

type failingExecutionAdapter struct{ adapter.SandboxAdapter }

func (a failingExecutionAdapter) ExecuteCode(context.Context, string, *adapter.CodeExecutionRequest) (*adapter.CodeExecutionResult, error) {
	return nil, errors.New("private upstream failure")
}

func TestStartExecutionHandler_BackendFailure(t *testing.T) {
	a := mockadapter.New(nil)
	sandbox, err := a.CreateSandbox(context.Background(), &adapter.CreateSandboxRequest{TemplateID: "base"})
	require.NoError(t, err)
	reg := adapter.NewRegistry(sessionstore.NewMemory(), time.Hour)
	require.NoError(t, reg.Register(failingExecutionAdapter{a}))
	r := chi.NewRouter()
	r.Post("/sandboxes/{sandboxID}/code/executions", v1.StartExecutionHandler(reg, nil))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest("POST", "/sandboxes/"+sandbox.SandboxID+"/code/executions", strings.NewReader(`{"code":"true"}`)))
	require.Equal(t, 500, w.Code)
	require.NotContains(t, w.Body.String(), "private upstream failure")
}

func TestStartExecutionHandler_SuccessAndMissing(t *testing.T) {
	reg, _ := setupTestRouter()
	a, _ := reg.Get("mock")
	sandbox, err := a.CreateSandbox(context.Background(), &adapter.CreateSandboxRequest{TemplateID: "base"})
	require.NoError(t, err)
	r := chi.NewRouter()
	r.Post("/sandboxes/{sandboxID}/code/executions", v1.StartExecutionHandler(reg, nil))
	for _, tt := range []struct {
		id     string
		status int
	}{{sandbox.SandboxID, 202}, {"missing", 404}} {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest("POST", "/sandboxes/"+tt.id+"/code/executions", strings.NewReader(`{"code":"print(1)"}`)))
		require.Equal(t, tt.status, w.Code)
	}
}

func TestUpdateTemplateHandler_AuditFailureBackend(t *testing.T) {
	for _, tt := range []struct {
		name    string
		err     error
		backend string
	}{
		{"failure", errors.New("private storage failure"), "owner"},
		{"not found", apierrors.NewNotFound(schema.GroupResource{Resource: "templates"}, "base"), ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			reg := adapter.NewRegistry(sessionstore.NewMemory(), time.Hour)
			a := testmock.NewMockBackend()
			a.NameFn = func() string { return "owner" }
			a.GetTemplateFn = func(context.Context, string) (*adapter.Template, error) {
				return &adapter.Template{TemplateID: "base"}, nil
			}
			a.UpdateTemplateFn = func(context.Context, string, *adapter.UpdateTemplateRequest) (*adapter.Template, error) {
				return nil, tt.err
			}
			require.NoError(t, reg.Register(a))
			ctx, record := audit.WithRecord(context.Background())
			r := chi.NewRouter()
			r.Patch("/templates/{templateID}", v1.UpdateTemplateHandlerWithCache(reg, nil, nil))
			req := httptest.NewRequest("PATCH", "/templates/base", strings.NewReader(`{"name":"new"}`)).WithContext(ctx)
			r.ServeHTTP(httptest.NewRecorder(), req)
			require.Equal(t, tt.backend, record.Snapshot().Backend)
		})
	}
}

type failingDownloadAdapter struct {
	adapter.SandboxAdapter
	content string
	closed  *atomic.Bool
}

type trackedDownload struct {
	io.Reader
	closed *atomic.Bool
}

func (r *trackedDownload) Close() error {
	if r.closed != nil {
		r.closed.Store(true)
	}
	return nil
}

func (a failingDownloadAdapter) DownloadFile(context.Context, string, string) (io.ReadCloser, error) {
	content := a.content
	if content == "" {
		content = "partial file"
	}
	return &trackedDownload{Reader: io.MultiReader(strings.NewReader(content), iotest.ErrReader(errors.New("stream failed"))), closed: a.closed}, nil
}

func TestDownloadFileHandler_AbortsPartialResponse(t *testing.T) {
	reg := adapter.NewRegistry(sessionstore.NewMemory(), time.Hour)
	require.NoError(t, reg.Register(failingDownloadAdapter{SandboxAdapter: mockadapter.New(nil)}))
	handler := middleware.Recovery(v1.DownloadFileHandler(reg, nil))
	req := testWithChiParam(http.MethodGet, "/sandboxes/test/files/download?path=file", "", map[string]string{"sandboxID": "test"})
	w := httptest.NewRecorder()

	require.NotPanics(t, func() { handler.ServeHTTP(w, req) })
	require.Equal(t, "partial file", w.Body.String())
}

// A recorder cannot detect a truncated transfer: verify the actual transport,
// including both buffered responses and bodies already flushed to the client.
func TestDownloadFileHandler_InterruptedTransport(t *testing.T) {
	for _, http2 := range []bool{false, true} {
		for _, size := range []int{11, 128 << 10} {
			t.Run(fmt.Sprintf("http2=%t/size=%d", http2, size), func(t *testing.T) {
				var closed atomic.Bool
				reg := adapter.NewRegistry(sessionstore.NewMemory(), time.Hour)
				require.NoError(t, reg.Register(failingDownloadAdapter{
					SandboxAdapter: mockadapter.New(nil), content: strings.Repeat("x", size), closed: &closed,
				}))
				router := chi.NewRouter()
				router.Use(middleware.RequestLogger, middleware.Recovery, middleware.AuditLog)
				router.Get("/sandboxes/{sandboxID}/files/download", v1.DownloadFileHandler(reg, nil))
				router.Get("/healthz", v1.HealthHandler)
				srv := httptest.NewUnstartedServer(router)
				srv.EnableHTTP2 = http2
				srv.StartTLS()
				defer srv.Close()
				client := srv.Client()
				client.Timeout = 5 * time.Second
				resp, err := client.Get(srv.URL + "/sandboxes/test/files/download?path=file")
				if err == nil {
					_, err = io.ReadAll(resp.Body)
					_ = resp.Body.Close()
				}
				require.Error(t, err, "an interrupted download must not look complete")
				require.Eventually(t, closed.Load, time.Second, time.Millisecond)
				// An aborted H2 stream must not take down the connection/server.
				resp, err = client.Get(srv.URL + "/healthz")
				require.NoError(t, err)
				defer resp.Body.Close()
				require.Equal(t, http.StatusOK, resp.StatusCode)
				if http2 {
					require.Equal(t, 2, resp.ProtoMajor)
				} else {
					require.Equal(t, 1, resp.ProtoMajor)
				}
			})
		}
	}
}

func TestDownloadFileHandler_CompleteResponse(t *testing.T) {
	reg, router := setupTestRouter()
	a := reg.List()[0]
	sandbox, err := a.CreateSandbox(context.Background(), &adapter.CreateSandboxRequest{TemplateID: "base"})
	require.NoError(t, err)
	content := []byte{0, 0xff, '\n', 0x80}
	require.NoError(t, a.WriteFile(context.Background(), sandbox.SandboxID, &adapter.FileWriteRequest{Path: "/file", Content: content}))
	req := testWithChiParam(http.MethodGet, "/sandboxes/test/files/download?path=/file", "", map[string]string{"sandboxID": sandbox.SandboxID})
	rec := httptest.NewRecorder()
	middleware.Recovery(v1.DownloadFileHandler(reg, router)).ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, "application/octet-stream", rec.Header().Get("Content-Type"))
	require.Equal(t, content, rec.Body.Bytes())
}

// testWithChiParam creates a request with chi URL params set.
func testWithChiParam(method, path string, body string, params map[string]string) *http.Request {
	var req *http.Request
	if body != "" {
		req = httptest.NewRequest(method, path, strings.NewReader(body))
	} else {
		req = httptest.NewRequest(method, path, nil)
	}
	req.Header.Set("Content-Type", "application/json")

	// Set up chi route context
	rctx := chi.NewRouteContext()
	for k, v := range params {
		rctx.URLParams.Add(k, v)
	}
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))
	return req
}

func TestHealthHandler(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	w := httptest.NewRecorder()

	v1.HealthHandler(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("expected status 200, got %d", w.Code)
	}

	var resp map[string]string
	_ = json.NewDecoder(w.Body).Decode(&resp)
	if resp["status"] != "ok" {
		t.Errorf("expected status 'ok', got %s", resp["status"])
	}
}

func TestReadyHandler(t *testing.T) {
	reg, _ := setupTestRouter()
	handler := v1.ReadyHandler(reg)

	req := httptest.NewRequest(http.MethodGet, "/readyz", nil)
	w := httptest.NewRecorder()
	handler(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("expected status 200, got %d", w.Code)
	}
}

func TestCreateSandboxHandler(t *testing.T) {
	reg, r := setupTestRouter()
	handler := v1.CreateSandboxHandler(reg, r, "")

	body := `{"templateID": "base", "timeout": 300}`
	req := httptest.NewRequest(http.MethodPost, "/sandboxes", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	handler(w, req)

	if w.Code != http.StatusCreated {
		t.Errorf("expected status 201, got %d; body: %s", w.Code, w.Body.String())
	}

	var resp dto.SandboxCreateResponse
	_ = json.NewDecoder(w.Body).Decode(&resp)
	if resp.SandboxID == "" {
		t.Error("expected non-empty sandbox ID")
	}
	if resp.TemplateID != "base" {
		t.Errorf("expected template 'base', got %s", resp.TemplateID)
	}
	if resp.EnvdAccessToken == "" {
		t.Error("expected non-empty envdAccessToken")
	}
	if resp.EnvdVersion == "" {
		t.Error("expected non-empty envdVersion")
	}
}

func TestCreateSandboxHandlerInvalidBody(t *testing.T) {
	reg, r := setupTestRouter()
	handler := v1.CreateSandboxHandler(reg, r, "")

	req := httptest.NewRequest(http.MethodPost, "/api/v1/sandboxes", strings.NewReader("invalid json"))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	handler(w, req)

	if w.Code != http.StatusBadRequest {
		t.Errorf("expected status 400, got %d", w.Code)
	}
}

func TestListSandboxesHandler(t *testing.T) {
	reg, r := setupTestRouter()

	// Create a sandbox first
	createHandler := v1.CreateSandboxHandler(reg, r, "")
	body := `{"templateID": "base"}`
	req := httptest.NewRequest(http.MethodPost, "/sandboxes", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	createHandler(w, req)

	// List sandboxes
	listHandler := v1.ListSandboxesHandler(reg, r)
	req = httptest.NewRequest(http.MethodGet, "/sandboxes", nil)
	w = httptest.NewRecorder()
	listHandler(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("expected status 200, got %d", w.Code)
	}

	var sandboxes []dto.SandboxInfo
	_ = json.NewDecoder(w.Body).Decode(&sandboxes)
	if len(sandboxes) < 1 {
		t.Error("expected at least 1 sandbox")
	}
	// Verify E2B format: state field instead of status
	if sandboxes[0].State == "" {
		t.Error("expected non-empty state field (E2B format)")
	}
}

func TestListTemplatesHandler(t *testing.T) {
	reg, r := setupTestRouter()
	handler := v1.ListTemplatesHandler(reg, r)

	req := httptest.NewRequest(http.MethodGet, "/api/v1/templates", nil)
	w := httptest.NewRecorder()
	handler(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("expected status 200, got %d", w.Code)
	}

	var templates []*dto.TemplateInfo
	_ = json.NewDecoder(w.Body).Decode(&templates)
	if len(templates) < 1 {
		t.Error("expected at least 1 template")
	}
}

func TestUpdateTemplateHandlerPersists(t *testing.T) {
	reg, r := setupTestRouter()
	handler := v1.UpdateTemplateHandler(reg, r)

	body := `{"public": false, "cpuCount": 4, "memoryMB": 2048}`
	req := testWithChiParam(http.MethodPatch, "/api/v1/templates/base", body, map[string]string{
		"templateID": "base",
	})
	w := httptest.NewRecorder()
	handler(w, req)

	require.Equal(t, http.StatusOK, w.Code, "response body: %s", w.Body.String())

	var resp dto.TemplateInfo
	require.NoError(t, json.NewDecoder(w.Body).Decode(&resp))
	assert.False(t, resp.Public, "response Public")
	assert.Equal(t, 4, resp.CPUCount, "response CPUCount")
	assert.Equal(t, 2048, resp.MemoryMB, "response MemoryMB")

	// The update must be persisted in the backend, not only reflected in the
	// response body (issue #123).
	a, ok := reg.Get("mock")
	require.True(t, ok, "mock adapter not registered")
	tmpl, err := a.GetTemplate(context.Background(), "base")
	require.NoError(t, err, "GetTemplate after update")
	assert.False(t, tmpl.Public, "persisted Public")
	assert.Equal(t, 4, tmpl.CPUCount, "persisted CPUCount")
	assert.Equal(t, 2048, tmpl.MemoryMB, "persisted MemoryMB")
}

func TestUpdateTemplateHandlerNotFound(t *testing.T) {
	reg, r := setupTestRouter()
	handler := v1.UpdateTemplateHandler(reg, r)

	req := testWithChiParam(http.MethodPatch, "/api/v1/templates/missing", `{"public": true}`, map[string]string{
		"templateID": "missing",
	})
	w := httptest.NewRecorder()
	handler(w, req)

	if w.Code != http.StatusNotFound {
		t.Errorf("expected status 404, got %d (body: %s)", w.Code, w.Body.String())
	}
}

func TestUpdateTemplateHandlerUnsupported(t *testing.T) {
	reg := adapter.NewRegistry(sessionstore.NewMemory(), time.Hour)
	backend := testmock.NewMockBackend()
	backend.UpdateTemplateFn = func(_ context.Context, id string, _ *adapter.UpdateTemplateRequest) (*adapter.Template, error) {
		return nil, fmt.Errorf("update template not supported by test backend %q: %w", id, adapter.ErrUnsupported)
	}
	if err := reg.Register(backend); err != nil {
		t.Fatalf("registering backend: %v", err)
	}
	r := routing.NewRouter(config.RoutingConfig{DefaultBackend: backend.Name(), Strategy: "static"}, reg)
	handler := v1.UpdateTemplateHandler(reg, r)

	req := testWithChiParam(http.MethodPatch, "/api/v1/templates/base", `{"name": "renamed"}`, map[string]string{
		"templateID": "base",
	})
	w := httptest.NewRecorder()
	handler(w, req)

	if w.Code != http.StatusNotImplemented {
		t.Errorf("expected status 501, got %d (body: %s)", w.Code, w.Body.String())
	}
}

func TestUpdateTemplateHandlerSkipsBackendWithNarrowerStore(t *testing.T) {
	// A backend whose GetTemplate recognizes any ID (like opensandbox's
	// synthetic templates) but whose UpdateTemplate reports not-found must
	// not short-circuit the scan away from the backend that owns the
	// template, regardless of registry iteration order.
	reg := adapter.NewRegistry(sessionstore.NewMemory(), time.Hour)

	synthetic := testmock.NewMockBackend()
	synthetic.NameFn = func() string { return "synthetic" }
	synthetic.GetTemplateFn = func(_ context.Context, id string) (*adapter.Template, error) {
		return &adapter.Template{TemplateID: id, Name: id}, nil
	}
	synthetic.UpdateTemplateFn = func(_ context.Context, id string, _ *adapter.UpdateTemplateRequest) (*adapter.Template, error) {
		return nil, apierrors.NewNotFound(schema.GroupResource{Resource: "templates"}, id)
	}
	owner := testmock.NewMockBackend() // delegates to the seeded mock adapter

	for _, b := range []*testmock.MockBackend{synthetic, owner} {
		if err := reg.Register(b); err != nil {
			t.Fatalf("registering backend: %v", err)
		}
	}

	r := routing.NewRouter(config.RoutingConfig{DefaultBackend: "mock-backend", Strategy: "static"}, reg)
	handler := v1.UpdateTemplateHandler(reg, r)

	req := testWithChiParam(http.MethodPatch, "/api/v1/templates/base", `{"cpuCount": 8}`, map[string]string{
		"templateID": "base",
	})
	w := httptest.NewRecorder()
	handler(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 regardless of backend order, got %d (body: %s)", w.Code, w.Body.String())
	}
}

func TestExecuteCodeHandler(t *testing.T) {
	reg, r := setupTestRouter()

	// Create a sandbox first
	createHandler := v1.CreateSandboxHandler(reg, r, "")
	req := httptest.NewRequest(http.MethodPost, "/api/v1/sandboxes", strings.NewReader(`{"templateID": "base"}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	createHandler(w, req)

	var sbx dto.SandboxCreateResponse
	_ = json.NewDecoder(w.Body).Decode(&sbx)

	// Execute code
	execHandler := v1.ExecuteCodeHandler(reg, r)
	body := `{"code": "print('hello')", "language": "python"}`
	execReq := testWithChiParam(http.MethodPost, "/api/v1/sandboxes/"+sbx.SandboxID+"/code", body, map[string]string{
		"sandboxID": sbx.SandboxID,
	})
	w = httptest.NewRecorder()
	execHandler(w, execReq)

	if w.Code != http.StatusOK {
		t.Errorf("expected status 200, got %d; body: %s", w.Code, w.Body.String())
	}
}

func TestRunCommandHandler(t *testing.T) {
	reg, r := setupTestRouter()

	// Create a sandbox
	createHandler := v1.CreateSandboxHandler(reg, r, "")
	req := httptest.NewRequest(http.MethodPost, "/api/v1/sandboxes", strings.NewReader(`{"templateID": "base"}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	createHandler(w, req)

	var sbx dto.SandboxCreateResponse
	_ = json.NewDecoder(w.Body).Decode(&sbx)

	// Run command
	cmdHandler := v1.RunCommandHandler(reg, r)
	body := `{"command": "echo hello"}`
	cmdReq := testWithChiParam(http.MethodPost, "/api/v1/sandboxes/"+sbx.SandboxID+"/commands", body, map[string]string{
		"sandboxID": sbx.SandboxID,
	})
	w = httptest.NewRecorder()
	cmdHandler(w, cmdReq)

	if w.Code != http.StatusOK {
		t.Errorf("expected status 200, got %d; body: %s", w.Code, w.Body.String())
	}
}

func TestWriteFileHandler(t *testing.T) {
	reg, r := setupTestRouter()

	// Create a sandbox
	createHandler := v1.CreateSandboxHandler(reg, r, "")
	req := httptest.NewRequest(http.MethodPost, "/api/v1/sandboxes", strings.NewReader(`{"templateID": "base"}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	createHandler(w, req)

	var sbx dto.SandboxCreateResponse
	_ = json.NewDecoder(w.Body).Decode(&sbx)

	// Write file
	writeHandler := v1.WriteFileHandler(reg, r)
	body := `{"path": "/test.txt", "content": "aGVsbG8gd29ybGQ="}` // base64 encoded "hello world"
	writeReq := testWithChiParam(http.MethodPost, "/api/v1/sandboxes/"+sbx.SandboxID+"/files/write", body, map[string]string{
		"sandboxID": sbx.SandboxID,
	})
	w = httptest.NewRecorder()
	writeHandler(w, writeReq)

	if w.Code != http.StatusNoContent {
		t.Errorf("expected status 204, got %d; body: %s", w.Code, w.Body.String())
	}
}

func TestReadFileHandler(t *testing.T) {
	reg, r := setupTestRouter()

	// Create a sandbox
	createHandler := v1.CreateSandboxHandler(reg, r, "")
	req := httptest.NewRequest(http.MethodPost, "/api/v1/sandboxes", strings.NewReader(`{"templateID": "base"}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	createHandler(w, req)

	var sbx dto.SandboxCreateResponse
	_ = json.NewDecoder(w.Body).Decode(&sbx)

	// Read file
	readHandler := v1.ReadFileHandler(reg, r)
	readReq := testWithChiParam(http.MethodGet, "/api/v1/sandboxes/"+sbx.SandboxID+"/files/read?path=/test.txt", "", map[string]string{
		"sandboxID": sbx.SandboxID,
	})
	w = httptest.NewRecorder()
	readHandler(w, readReq)

	if w.Code != http.StatusOK {
		t.Errorf("expected status 200, got %d; body: %s", w.Code, w.Body.String())
	}
}

func TestReadFileHandlerMissingPath(t *testing.T) {
	reg, r := setupTestRouter()
	handler := v1.ReadFileHandler(reg, r)

	req := testWithChiParam(http.MethodGet, "/api/v1/sandboxes/test-sbx/files/read", "", map[string]string{
		"sandboxID": "test-sbx",
	})
	w := httptest.NewRecorder()
	handler(w, req)

	if w.Code != http.StatusBadRequest {
		t.Errorf("expected status 400, got %d", w.Code)
	}
}

func TestListFilesHandler(t *testing.T) {
	reg, r := setupTestRouter()

	// Create a sandbox
	createHandler := v1.CreateSandboxHandler(reg, r, "")
	req := httptest.NewRequest(http.MethodPost, "/api/v1/sandboxes", strings.NewReader(`{"templateID": "base"}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	createHandler(w, req)

	var sbx dto.SandboxCreateResponse
	_ = json.NewDecoder(w.Body).Decode(&sbx)

	// List files
	listHandler := v1.ListFilesHandler(reg, r)
	listReq := testWithChiParam(http.MethodGet, "/api/v1/sandboxes/"+sbx.SandboxID+"/files/list?path=/", "", map[string]string{
		"sandboxID": sbx.SandboxID,
	})
	w = httptest.NewRecorder()
	listHandler(w, listReq)

	if w.Code != http.StatusOK {
		t.Errorf("expected status 200, got %d; body: %s", w.Code, w.Body.String())
	}
}

func TestMakeDirHandler(t *testing.T) {
	reg, r := setupTestRouter()

	// Create a sandbox
	createHandler := v1.CreateSandboxHandler(reg, r, "")
	req := httptest.NewRequest(http.MethodPost, "/api/v1/sandboxes", strings.NewReader(`{"templateID": "base"}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	createHandler(w, req)

	var sbx dto.SandboxCreateResponse
	_ = json.NewDecoder(w.Body).Decode(&sbx)

	// Make dir
	mkdirHandler := v1.MakeDirHandler(reg, r)
	body := `{"path": "/test-dir"}`
	mkdirReq := testWithChiParam(http.MethodPost, "/api/v1/sandboxes/"+sbx.SandboxID+"/files/make-dir", body, map[string]string{
		"sandboxID": sbx.SandboxID,
	})
	w = httptest.NewRecorder()
	mkdirHandler(w, mkdirReq)

	if w.Code != http.StatusNoContent {
		t.Errorf("expected status 204, got %d; body: %s", w.Code, w.Body.String())
	}
}

func TestRemoveFileHandler(t *testing.T) {
	reg, r := setupTestRouter()

	// Create a sandbox
	createHandler := v1.CreateSandboxHandler(reg, r, "")
	req := httptest.NewRequest(http.MethodPost, "/api/v1/sandboxes", strings.NewReader(`{"templateID": "base"}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	createHandler(w, req)

	var sbx dto.SandboxCreateResponse
	_ = json.NewDecoder(w.Body).Decode(&sbx)

	// Remove file
	removeHandler := v1.RemoveFileHandler(reg, r)
	body := `{"path": "/test.txt"}`
	removeReq := testWithChiParam(http.MethodPost, "/api/v1/sandboxes/"+sbx.SandboxID+"/files/remove", body, map[string]string{
		"sandboxID": sbx.SandboxID,
	})
	w = httptest.NewRecorder()
	removeHandler(w, removeReq)

	if w.Code != http.StatusNoContent {
		t.Errorf("expected status 204, got %d; body: %s", w.Code, w.Body.String())
	}
}

func TestSetTimeoutHandler(t *testing.T) {
	reg, r := setupTestRouter()

	// Create a sandbox
	createHandler := v1.CreateSandboxHandler(reg, r, "")
	req := httptest.NewRequest(http.MethodPost, "/api/v1/sandboxes", strings.NewReader(`{"templateID": "base"}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	createHandler(w, req)

	var sbx dto.SandboxCreateResponse
	_ = json.NewDecoder(w.Body).Decode(&sbx)

	// Set timeout
	timeoutHandler := v1.SetTimeoutHandler(reg, r)
	body := `{"timeout": 600}`
	timeoutReq := testWithChiParam(http.MethodPatch, "/api/v1/sandboxes/"+sbx.SandboxID+"/timeout", body, map[string]string{
		"sandboxID": sbx.SandboxID,
	})
	w = httptest.NewRecorder()
	timeoutHandler(w, timeoutReq)

	if w.Code != http.StatusNoContent {
		t.Errorf("expected status 204, got %d; body: %s", w.Code, w.Body.String())
	}
}

func TestPauseResumeSandboxHandler(t *testing.T) {
	reg, r := setupTestRouter()

	// Create a sandbox
	createHandler := v1.CreateSandboxHandler(reg, r, "")
	req := httptest.NewRequest(http.MethodPost, "/api/v1/sandboxes", strings.NewReader(`{"templateID": "base"}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	createHandler(w, req)

	var sbx dto.SandboxCreateResponse
	_ = json.NewDecoder(w.Body).Decode(&sbx)

	// Pause sandbox
	pauseHandler := v1.PauseSandboxHandler(reg, r)
	pauseReq := testWithChiParam(http.MethodPost, "/api/v1/sandboxes/"+sbx.SandboxID+"/pause", "", map[string]string{
		"sandboxID": sbx.SandboxID,
	})
	w = httptest.NewRecorder()
	pauseHandler(w, pauseReq)

	if w.Code != http.StatusNoContent {
		t.Errorf("expected status 204, got %d; body: %s", w.Code, w.Body.String())
	}

	// Resume sandbox
	resumeHandler := v1.ResumeSandboxHandler(reg, r)
	resumeReq := testWithChiParam(http.MethodPost, "/api/v1/sandboxes/"+sbx.SandboxID+"/resume", "", map[string]string{
		"sandboxID": sbx.SandboxID,
	})
	w = httptest.NewRecorder()
	resumeHandler(w, resumeReq)

	if w.Code != http.StatusOK {
		t.Errorf("expected status 200, got %d; body: %s", w.Code, w.Body.String())
	}
}

func TestKillSandboxHandler(t *testing.T) {
	reg, r := setupTestRouter()

	// Create a sandbox
	createHandler := v1.CreateSandboxHandler(reg, r, "")
	req := httptest.NewRequest(http.MethodPost, "/api/v1/sandboxes", strings.NewReader(`{"templateID": "base"}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	createHandler(w, req)

	var sbx dto.SandboxCreateResponse
	_ = json.NewDecoder(w.Body).Decode(&sbx)

	// Kill sandbox
	killHandler := v1.KillSandboxHandler(reg, r)
	killReq := testWithChiParam(http.MethodDelete, "/api/v1/sandboxes/"+sbx.SandboxID, "", map[string]string{
		"sandboxID": sbx.SandboxID,
	})
	w = httptest.NewRecorder()
	killHandler(w, killReq)

	if w.Code != http.StatusNoContent {
		t.Errorf("expected status 204, got %d; body: %s", w.Code, w.Body.String())
	}
}

// --- New Handler Tests ---

func TestCreateTemplateHandler(t *testing.T) {
	reg, r := setupTestRouter()
	handler := v1.CreateTemplateHandler(reg, r)

	body := `{"name": "my-template", "cpuCount": 4, "memoryMB": 2048}`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/templates", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	handler(w, req)

	if w.Code != http.StatusAccepted {
		t.Errorf("expected status 202, got %d; body: %s", w.Code, w.Body.String())
	}

	var build dto.TemplateBuildResponse
	_ = json.NewDecoder(w.Body).Decode(&build)
	if build.TemplateID == "" {
		t.Error("expected non-empty template ID")
	}
}

func TestDeleteTemplateHandler(t *testing.T) {
	reg, r := setupTestRouter()

	// Create a template first
	createHandler := v1.CreateTemplateHandler(reg, r)
	body := `{"name": "to-delete"}`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/templates", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	createHandler(w, req)

	var build dto.TemplateBuildResponse
	_ = json.NewDecoder(w.Body).Decode(&build)

	// Delete template
	deleteHandler := v1.DeleteTemplateHandler(reg, r)
	deleteReq := testWithChiParam(http.MethodDelete, "/api/v1/templates/"+build.TemplateID, "", map[string]string{
		"templateID": build.TemplateID,
	})
	w = httptest.NewRecorder()
	deleteHandler(w, deleteReq)

	if w.Code != http.StatusNoContent {
		t.Errorf("expected status 204, got %d; body: %s", w.Code, w.Body.String())
	}
}

func TestListWarmPoolsHandler(t *testing.T) {
	reg, r := setupTestRouter()
	handler := v1.ListWarmPoolsHandler(reg, r)

	req := httptest.NewRequest(http.MethodGet, "/api/v1/warm-pools", nil)
	w := httptest.NewRecorder()
	handler(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("expected status 200, got %d", w.Code)
	}
}

func TestCreateWarmPoolHandler(t *testing.T) {
	reg, r := setupTestRouter()
	handler := v1.CreateWarmPoolHandler(reg, r)

	body := `{"templateID": "base", "targetSize": 3}`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/warm-pools", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	handler(w, req)

	if w.Code != http.StatusCreated {
		t.Errorf("expected status 201, got %d; body: %s", w.Code, w.Body.String())
	}
}

func TestWarmPoolLifecycle(t *testing.T) {
	reg, r := setupTestRouter()

	// Create warm pool
	createHandler := v1.CreateWarmPoolHandler(reg, r)
	body := `{"templateID": "base", "targetSize": 2}`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/warm-pools", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	createHandler(w, req)

	if w.Code != http.StatusCreated {
		t.Fatalf("create: expected 201, got %d", w.Code)
	}

	var pool dto.WarmPoolInfo
	_ = json.NewDecoder(w.Body).Decode(&pool)

	// Get warm pool
	getHandler := v1.GetWarmPoolHandler(reg, r)
	getReq := testWithChiParam(http.MethodGet, "/api/v1/warm-pools/"+pool.WarmPoolID, "", map[string]string{
		"warmPoolID": pool.WarmPoolID,
	})
	w = httptest.NewRecorder()
	getHandler(w, getReq)

	if w.Code != http.StatusOK {
		t.Errorf("get: expected 200, got %d", w.Code)
	}

	// Update size
	updateHandler := v1.UpdateWarmPoolSizeHandler(reg, r)
	updateReq := testWithChiParam(http.MethodPost, "/api/v1/warm-pools/"+pool.WarmPoolID+"/size", `{"targetSize": 5}`, map[string]string{
		"warmPoolID": pool.WarmPoolID,
	})
	w = httptest.NewRecorder()
	updateHandler(w, updateReq)

	if w.Code != http.StatusNoContent {
		t.Errorf("update: expected 204, got %d", w.Code)
	}

	// Delete warm pool
	deleteHandler := v1.DeleteWarmPoolHandler(reg, r)
	deleteReq := testWithChiParam(http.MethodDelete, "/api/v1/warm-pools/"+pool.WarmPoolID, "", map[string]string{
		"warmPoolID": pool.WarmPoolID,
	})
	w = httptest.NewRecorder()
	deleteHandler(w, deleteReq)

	if w.Code != http.StatusNoContent {
		t.Errorf("delete: expected 204, got %d", w.Code)
	}
}

func TestListProcessesHandler(t *testing.T) {
	reg, r := setupTestRouter()

	// Create a sandbox
	createHandler := v1.CreateSandboxHandler(reg, r, "")
	req := httptest.NewRequest(http.MethodPost, "/api/v1/sandboxes", strings.NewReader(`{"templateID": "base"}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	createHandler(w, req)

	var sbx dto.SandboxCreateResponse
	_ = json.NewDecoder(w.Body).Decode(&sbx)

	// List processes
	listHandler := v1.ListProcessesHandler(reg, r)
	listReq := testWithChiParam(http.MethodGet, "/api/v1/sandboxes/"+sbx.SandboxID+"/processes", "", map[string]string{
		"sandboxID": sbx.SandboxID,
	})
	w = httptest.NewRecorder()
	listHandler(w, listReq)

	if w.Code != http.StatusOK {
		t.Errorf("expected status 200, got %d; body: %s", w.Code, w.Body.String())
	}
}

func TestSnapshotLifecycle(t *testing.T) {
	reg, r := setupTestRouter()

	// Create a sandbox
	createHandler := v1.CreateSandboxHandler(reg, r, "")
	req := httptest.NewRequest(http.MethodPost, "/api/v1/sandboxes", strings.NewReader(`{"templateID": "base"}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	createHandler(w, req)

	var sbx dto.SandboxCreateResponse
	_ = json.NewDecoder(w.Body).Decode(&sbx)

	// Create snapshot
	snapHandler := v1.CreateSnapshotHandler(reg, r)
	body := `{"name": "my-snapshot", "description": "test"}`
	snapReq := testWithChiParam(http.MethodPost, "/api/v1/sandboxes/"+sbx.SandboxID+"/snapshots", body, map[string]string{
		"sandboxID": sbx.SandboxID,
	})
	w = httptest.NewRecorder()
	snapHandler(w, snapReq)

	if w.Code != http.StatusCreated {
		t.Errorf("create: expected 201, got %d; body: %s", w.Code, w.Body.String())
	}

	// List snapshots
	listHandler := v1.ListSnapshotsHandler(reg, r)
	listReq := testWithChiParam(http.MethodGet, "/api/v1/sandboxes/"+sbx.SandboxID+"/snapshots", "", map[string]string{
		"sandboxID": sbx.SandboxID,
	})
	w = httptest.NewRecorder()
	listHandler(w, listReq)

	if w.Code != http.StatusOK {
		t.Errorf("list: expected 200, got %d; body: %s", w.Code, w.Body.String())
	}
}

func TestListPortsHandler(t *testing.T) {
	reg, r := setupTestRouter()

	// Create a sandbox
	createHandler := v1.CreateSandboxHandler(reg, r, "")
	req := httptest.NewRequest(http.MethodPost, "/api/v1/sandboxes", strings.NewReader(`{"templateID": "base"}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	createHandler(w, req)

	var sbx dto.SandboxCreateResponse
	_ = json.NewDecoder(w.Body).Decode(&sbx)

	// List ports
	listHandler := v1.ListPortsHandler(reg, r)
	listReq := testWithChiParam(http.MethodGet, "/api/v1/sandboxes/"+sbx.SandboxID+"/ports", "", map[string]string{
		"sandboxID": sbx.SandboxID,
	})
	w = httptest.NewRecorder()
	listHandler(w, listReq)

	if w.Code != http.StatusOK {
		t.Errorf("expected status 200, got %d; body: %s", w.Code, w.Body.String())
	}
}

func TestGetPortURLHandler(t *testing.T) {
	reg, r := setupTestRouter()

	// Create a sandbox
	createHandler := v1.CreateSandboxHandler(reg, r, "")
	req := httptest.NewRequest(http.MethodPost, "/api/v1/sandboxes", strings.NewReader(`{"templateID": "base"}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	createHandler(w, req)

	var sbx dto.SandboxCreateResponse
	_ = json.NewDecoder(w.Body).Decode(&sbx)

	// Get port URL
	portHandler := v1.GetPortURLHandler(reg, r)
	portReq := testWithChiParam(http.MethodGet, "/api/v1/sandboxes/"+sbx.SandboxID+"/ports/3000", "", map[string]string{
		"sandboxID": sbx.SandboxID,
		"port":      "3000",
	})
	w = httptest.NewRecorder()
	portHandler(w, portReq)

	if w.Code != http.StatusOK {
		t.Errorf("expected status 200, got %d; body: %s", w.Code, w.Body.String())
	}
}

func TestGetAccessTokenHandler(t *testing.T) {
	reg, r := setupTestRouter()

	// Create a sandbox
	createHandler := v1.CreateSandboxHandler(reg, r, "")
	req := httptest.NewRequest(http.MethodPost, "/api/v1/sandboxes", strings.NewReader(`{"templateID": "base"}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	createHandler(w, req)

	var sbx dto.SandboxCreateResponse
	_ = json.NewDecoder(w.Body).Decode(&sbx)

	// Get access token
	tokenHandler := v1.GetAccessTokenHandler(reg, r)
	tokenReq := testWithChiParam(http.MethodPost, "/api/v1/sandboxes/"+sbx.SandboxID+"/access-token", "", map[string]string{
		"sandboxID": sbx.SandboxID,
	})
	w = httptest.NewRecorder()
	tokenHandler(w, tokenReq)

	if w.Code != http.StatusOK {
		t.Errorf("expected status 200, got %d; body: %s", w.Code, w.Body.String())
	}

	var resp map[string]any
	_ = json.NewDecoder(w.Body).Decode(&resp)
	if resp["accessToken"] == nil || resp["accessToken"] == "" {
		t.Error("expected non-empty access token")
	}
}

func TestTriggerBuildHandler(t *testing.T) {
	reg, r := setupTestRouter()

	// Trigger build
	buildHandler := v1.TriggerBuildHandler(reg, r)
	body := `{"dockerfile": "FROM python:3.11"}`
	req := testWithChiParam(http.MethodPost, "/api/v1/templates/base/builds", body, map[string]string{
		"templateID": "base",
	})
	w := httptest.NewRecorder()
	buildHandler(w, req)

	if w.Code != http.StatusAccepted {
		t.Errorf("expected status 202, got %d; body: %s", w.Code, w.Body.String())
	}
}

// statusError is a test error carrying an HTTP status, mirroring backend
// errors like e2b-cloud's APIError.
type statusError struct {
	status int
	msg    string
}

func (e *statusError) Error() string       { return e.msg }
func (e *statusError) HTTPStatusCode() int { return e.status }

// singleBackendTriggerBuildRouter builds a registry with one MockBackend whose
// TriggerBuild returns the given error.
func singleBackendTriggerBuildRouter(t *testing.T, err error) *adapter.Registry {
	t.Helper()
	backend := testmock.NewMockBackend()
	backend.TriggerBuildFn = func(context.Context, string, *adapter.BuildRequest) (*adapter.TemplateBuild, error) {
		return nil, err
	}
	reg := adapter.NewRegistry(sessionstore.NewMemory(), time.Hour)
	if regErr := reg.Register(backend); regErr != nil {
		t.Fatalf("registering mock backend: %v", regErr)
	}
	return reg
}

func TestTriggerBuildHandler_TemplateNotFoundReturns404(t *testing.T) {
	reg := singleBackendTriggerBuildRouter(t, &statusError{status: http.StatusNotFound, msg: "template not found"})

	handler := v1.TriggerBuildHandler(reg, nil)
	req := testWithChiParam(http.MethodPost, "/api/v1/templates/nope/builds", `{}`, map[string]string{"templateID": "nope"})
	w := httptest.NewRecorder()
	handler(w, req)

	if w.Code != http.StatusNotFound {
		t.Errorf("expected 404 when the only backend reports not-found, got %d; body: %s", w.Code, w.Body.String())
	}
}

func TestTriggerBuildHandler_UncertainFailureStays503(t *testing.T) {
	reg := singleBackendTriggerBuildRouter(t, errors.New("backend exploded"))

	handler := v1.TriggerBuildHandler(reg, nil)
	req := testWithChiParam(http.MethodPost, "/api/v1/templates/base/builds", `{}`, map[string]string{"templateID": "base"})
	w := httptest.NewRecorder()
	handler(w, req)

	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("expected 503 when the failure is not a not-found, got %d; body: %s", w.Code, w.Body.String())
	}
}

func TestTriggerBuildHandler_ClientErrorPassesThrough(t *testing.T) {
	reg := singleBackendTriggerBuildRouter(t, &statusError{status: http.StatusBadRequest, msg: "unsupported Dockerfile instruction"})

	handler := v1.TriggerBuildHandler(reg, nil)
	req := testWithChiParam(http.MethodPost, "/api/v1/templates/base/builds", `{}`, map[string]string{"templateID": "base"})
	w := httptest.NewRecorder()
	handler(w, req)

	if w.Code != http.StatusBadRequest {
		t.Errorf("expected backend 400 to pass through, got %d; body: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "unsupported Dockerfile instruction") {
		t.Errorf("expected the client-error message in the body, got: %s", w.Body.String())
	}
}

func TestGetBuildStatusHandler(t *testing.T) {
	reg, r := setupTestRouter()

	// Trigger a build first
	buildHandler := v1.TriggerBuildHandler(reg, r)
	body := `{"dockerfile": "FROM python:3.11"}`
	req := testWithChiParam(http.MethodPost, "/api/v1/templates/base/builds", body, map[string]string{
		"templateID": "base",
	})
	w := httptest.NewRecorder()
	buildHandler(w, req)

	var build dto.TemplateBuildResponse
	_ = json.NewDecoder(w.Body).Decode(&build)

	// Get build status
	statusHandler := v1.GetBuildStatusHandler(reg, r)
	statusReq := testWithChiParam(http.MethodPost, "/api/v1/templates/base/builds/"+build.BuildID+"/status", "", map[string]string{
		"templateID": "base",
		"buildID":    build.BuildID,
	})
	w = httptest.NewRecorder()
	statusHandler(w, statusReq)

	if w.Code != http.StatusOK {
		t.Errorf("expected status 200, got %d; body: %s", w.Code, w.Body.String())
	}
}

func TestCreateAliasHandler(t *testing.T) {
	reg, r := setupTestRouter()

	// Create alias
	aliasHandler := v1.CreateAliasHandler(reg, r)
	body := `{"alias": "latest"}`
	req := testWithChiParam(http.MethodPost, "/api/v1/templates/base/aliases", body, map[string]string{
		"templateID": "base",
	})
	w := httptest.NewRecorder()
	aliasHandler(w, req)

	if w.Code != http.StatusCreated {
		t.Errorf("expected status 201, got %d; body: %s", w.Code, w.Body.String())
	}
}

func TestDeleteAliasHandler(t *testing.T) {
	reg, r := setupTestRouter()

	// Create alias first
	createHandler := v1.CreateAliasHandler(reg, r)
	body := `{"alias": "v1"}`
	req := testWithChiParam(http.MethodPost, "/api/v1/templates/base/aliases", body, map[string]string{
		"templateID": "base",
	})
	w := httptest.NewRecorder()
	createHandler(w, req)

	// Delete alias
	deleteHandler := v1.DeleteAliasHandler(reg, r)
	deleteReq := testWithChiParam(http.MethodDelete, "/api/v1/templates/base/aliases/v1", "", map[string]string{
		"templateID": "base",
		"alias":      "v1",
	})
	w = httptest.NewRecorder()
	deleteHandler(w, deleteReq)

	if w.Code != http.StatusNoContent {
		t.Errorf("expected status 204, got %d; body: %s", w.Code, w.Body.String())
	}
}

func TestStartExecutionHandler(t *testing.T) {
	reg, r := setupTestRouter()

	// Create a sandbox
	createHandler := v1.CreateSandboxHandler(reg, r, "")
	req := httptest.NewRequest(http.MethodPost, "/api/v1/sandboxes", strings.NewReader(`{"templateID": "base"}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	createHandler(w, req)

	var sbx dto.SandboxCreateResponse
	_ = json.NewDecoder(w.Body).Decode(&sbx)

	// Start execution
	execHandler := v1.StartExecutionHandler(reg, r)
	body := `{"code": "print('hello')", "language": "python"}`
	execReq := testWithChiParam(http.MethodPost, "/api/v1/sandboxes/"+sbx.SandboxID+"/code/executions", body, map[string]string{
		"sandboxID": sbx.SandboxID,
	})
	w = httptest.NewRecorder()
	execHandler(w, execReq)

	if w.Code != http.StatusAccepted {
		t.Errorf("expected status 202, got %d; body: %s", w.Code, w.Body.String())
	}
}

func TestGetExecutionHandler(t *testing.T) {
	reg, r := setupTestRouter()
	handler := v1.GetExecutionHandler(reg, r)

	req := testWithChiParam(http.MethodGet, "/api/v1/sandboxes/test-sbx/code/executions/exec-123", "", map[string]string{
		"sandboxID":   "test-sbx",
		"executionID": "exec-123",
	})
	w := httptest.NewRecorder()
	handler(w, req)

	if w.Code != http.StatusNotImplemented {
		t.Errorf("expected status 501, got %d", w.Code)
	}
}

func TestUploadFileHandler(t *testing.T) {
	reg, r := setupTestRouter()

	// Create a sandbox
	createHandler := v1.CreateSandboxHandler(reg, r, "")
	req := httptest.NewRequest(http.MethodPost, "/api/v1/sandboxes", strings.NewReader(`{"templateID": "base"}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	createHandler(w, req)

	var sbx dto.SandboxCreateResponse
	_ = json.NewDecoder(w.Body).Decode(&sbx)

	// Upload file via multipart form
	uploadHandler := v1.UploadFileHandler(reg, r)

	// Create multipart body
	var buf bytes.Buffer
	buf.WriteString("--boundary\r\n")
	buf.WriteString("Content-Disposition: form-data; name=\"path\"\r\n\r\n")
	buf.WriteString("/uploaded.txt\r\n")
	buf.WriteString("--boundary\r\n")
	buf.WriteString("Content-Disposition: form-data; name=\"file\"; filename=\"test.txt\"\r\n")
	buf.WriteString("Content-Type: text/plain\r\n\r\n")
	buf.WriteString("file content here\r\n")
	buf.WriteString("--boundary--\r\n")

	uploadReq := httptest.NewRequest(http.MethodPost, "/api/v1/sandboxes/"+sbx.SandboxID+"/files/upload", &buf)
	uploadReq.Header.Set("Content-Type", "multipart/form-data; boundary=boundary")

	// Set chi context
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("sandboxID", sbx.SandboxID)
	uploadReq = uploadReq.WithContext(context.WithValue(uploadReq.Context(), chi.RouteCtxKey, rctx))

	w = httptest.NewRecorder()
	uploadHandler(w, uploadReq)

	if w.Code != http.StatusNoContent {
		t.Errorf("expected status 204, got %d; body: %s", w.Code, w.Body.String())
	}
}

func TestCreateSandboxHandler_EnvVarsPassthrough(t *testing.T) {
	reg, r := setupTestRouter()

	body := `{"templateID":"base","envVars":{"FOO":"bar","BAZ":"qux with space"}}`
	req := httptest.NewRequest(http.MethodPost, "/sandboxes", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	v1.CreateSandboxHandler(reg, r, "e2b.example.com")(w, req)

	if w.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", w.Code, w.Body.String())
	}

	var resp dto.SandboxCreateResponse
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.SandboxID == "" {
		t.Fatal("expected non-empty sandboxID")
	}

	ma, ok := reg.Get("mock")
	if !ok {
		t.Fatal("mock adapter not found in registry")
	}
	m, ok := ma.(*mockadapter.Adapter)
	if !ok {
		t.Fatal("registry backend is not a mock adapter")
	}
	envs, found := m.StoredEnvs(resp.SandboxID)
	if !found {
		t.Fatal("expected envs to be stored in mock adapter")
	}
	if envs["FOO"] != "bar" {
		t.Errorf("FOO = %q, want %q", envs["FOO"], "bar")
	}
	if envs["BAZ"] != "qux with space" {
		t.Errorf("BAZ = %q, want %q", envs["BAZ"], "qux with space")
	}
}

func TestCreateSandboxHandler_InvalidEnvKeys(t *testing.T) {
	reg, r := setupTestRouter()

	tests := []struct {
		name string
		body string
	}{
		{"empty key", `{"templateID":"base","envVars":{"":"x"}}`},
		{"key with equals", `{"templateID":"base","envVars":{"A=B":"x"}}`},
		{"key with control char", `{"templateID":"base","envVars":{"A\tB":"x"}}`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ma, ok := reg.Get("mock")
			if !ok {
				t.Fatal("mock adapter not found in registry")
			}
			m, ok := ma.(*mockadapter.Adapter)
			if !ok {
				t.Fatal("registry backend is not a mock adapter")
			}
			before, err := m.ListSandboxes(context.Background(), adapter.ListOptions{})
			if err != nil {
				t.Fatalf("list sandboxes: %v", err)
			}

			req := httptest.NewRequest(http.MethodPost, "/sandboxes", strings.NewReader(tt.body))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()

			v1.CreateSandboxHandler(reg, r, "e2b.example.com")(w, req)

			if w.Code != http.StatusBadRequest {
				t.Fatalf("expected 400, got %d: %s", w.Code, w.Body.String())
			}
			var resp map[string]any
			if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
				t.Fatalf("decode response: %v", err)
			}
			if code, ok := resp["code"].(float64); !ok || int(code) != http.StatusBadRequest {
				t.Errorf("expected code %d in body, got %v", http.StatusBadRequest, resp["code"])
			}
			msg, _ := resp["message"].(string)
			if !strings.Contains(msg, "invalid environment variable name") {
				t.Errorf("expected message to name the invalid env key, got %q", msg)
			}

			after, err := m.ListSandboxes(context.Background(), adapter.ListOptions{})
			if err != nil {
				t.Fatalf("list sandboxes: %v", err)
			}
			if len(after) != len(before) {
				t.Errorf("expected no sandbox to be created, before=%d after=%d", len(before), len(after))
			}
		})
	}
}

func TestCreateSandboxHandler_ValidEnvKeys(t *testing.T) {
	reg, r := setupTestRouter()

	tests := []struct {
		name      string
		body      string
		wantEnvs  map[string]string
		wantFound bool
	}{
		{"absent envVars", `{"templateID":"base"}`, nil, false},
		{"empty env map", `{"templateID":"base","envVars":{}}`, nil, false},
		{"uppercase key", `{"templateID":"base","envVars":{"FOO":"bar"}}`, map[string]string{"FOO": "bar"}, true},
		{"digit-leading key", `{"templateID":"base","envVars":{"9NUM":"v"}}`, map[string]string{"9NUM": "v"}, true},
		{"dash-dot key", `{"templateID":"base","envVars":{"MY-VAR.1":"v"}}`, map[string]string{"MY-VAR.1": "v"}, true},
		{"unicode value", `{"templateID":"base","envVars":{"GREETING":"héllo wörld"}}`, map[string]string{"GREETING": "héllo wörld"}, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/sandboxes", strings.NewReader(tt.body))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()

			v1.CreateSandboxHandler(reg, r, "e2b.example.com")(w, req)

			if w.Code != http.StatusCreated {
				t.Fatalf("expected 201, got %d: %s", w.Code, w.Body.String())
			}
			var resp dto.SandboxCreateResponse
			if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
				t.Fatalf("decode response: %v", err)
			}
			if resp.SandboxID == "" {
				t.Fatal("expected non-empty sandboxID")
			}

			ma, ok := reg.Get("mock")
			if !ok {
				t.Fatal("mock adapter not found in registry")
			}
			m, ok := ma.(*mockadapter.Adapter)
			if !ok {
				t.Fatal("registry backend is not a mock adapter")
			}
			envs, found := m.StoredEnvs(resp.SandboxID)
			if found != tt.wantFound {
				t.Fatalf("StoredEnvs found = %v, want %v", found, tt.wantFound)
			}
			for k, v := range tt.wantEnvs {
				if envs[k] != v {
					t.Errorf("envs[%q] = %q, want %q", k, envs[k], v)
				}
			}
		})
	}
}

func TestSetEnvsHandler_InvalidEnvKeys(t *testing.T) {
	reg, r := setupTestRouter()

	createReq := httptest.NewRequest(http.MethodPost, "/sandboxes", strings.NewReader(`{"templateID":"base"}`))
	createReq.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	v1.CreateSandboxHandler(reg, r, "e2b.example.com")(w, createReq)
	if w.Code != http.StatusCreated {
		t.Fatalf("setup: expected 201, got %d: %s", w.Code, w.Body.String())
	}
	var sbx dto.SandboxCreateResponse
	if err := json.NewDecoder(w.Body).Decode(&sbx); err != nil {
		t.Fatalf("decode response: %v", err)
	}

	tests := []struct {
		name string
		body string
	}{
		{"empty key", `{"envs":{"":"x"}}`},
		{"key with equals", `{"envs":{"A=B":"x"}}`},
		{"key with control char", `{"envs":{"A\tB":"x"}}`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := testWithChiParam(http.MethodPost, "/sandboxes/"+sbx.SandboxID+"/envs", tt.body, map[string]string{
				"sandboxID": sbx.SandboxID,
			})
			rec := httptest.NewRecorder()

			v1.SetEnvsHandler(reg, r)(rec, req)

			if rec.Code != http.StatusBadRequest {
				t.Fatalf("expected 400, got %d: %s", rec.Code, rec.Body.String())
			}
			var resp map[string]any
			if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
				t.Fatalf("decode response: %v", err)
			}
			if code, ok := resp["code"].(float64); !ok || int(code) != http.StatusBadRequest {
				t.Errorf("expected code %d in body, got %v", http.StatusBadRequest, resp["code"])
			}
			msg, _ := resp["message"].(string)
			if !strings.Contains(msg, "invalid environment variable name") {
				t.Errorf("expected message to name the invalid env key, got %q", msg)
			}
		})
	}
}

type failingSetEnvsAdapter struct {
	adapter.SandboxAdapter
}

type failingWriteFileAdapter struct{ adapter.SandboxAdapter }

func (failingWriteFileAdapter) WriteFile(context.Context, string, *adapter.FileWriteRequest) error {
	return errors.New("execd upload unavailable")
}

func TestWriteFileHandler_BackendFailureIsNotNotFound(t *testing.T) {
	reg := adapter.NewRegistry(sessionstore.NewMemory(), time.Hour)
	require.NoError(t, reg.Register(failingWriteFileAdapter{mockadapter.New(nil)}))
	require.NoError(t, reg.SandboxBackend().Set(t.Context(), "any", "mock"))
	router := routing.NewRouter(config.RoutingConfig{DefaultBackend: "mock", Strategy: "static"}, reg)
	req := testWithChiParam(http.MethodPost, "/sandboxes/any/files", `{"path":"/tmp/test","content":"hello"}`, map[string]string{"sandboxID": "any"})
	rec := httptest.NewRecorder()
	v1.WriteFileHandler(reg, router)(rec, req)
	require.Equal(t, http.StatusInternalServerError, rec.Code)
	require.NotContains(t, rec.Body.String(), "not found")
}

func (failingSetEnvsAdapter) SetEnvs(context.Context, string, map[string]string) error {
	return errors.New("session store unavailable")
}

func TestSetEnvsHandler_StoreFailureIsNotNotFound(t *testing.T) {
	reg := adapter.NewRegistry(sessionstore.NewMemory(), time.Hour)
	require.NoError(t, reg.Register(failingSetEnvsAdapter{mockadapter.New(nil)}))
	require.NoError(t, reg.SandboxBackend().Set(t.Context(), "any", "mock"))
	r := routing.NewRouter(config.RoutingConfig{DefaultBackend: "mock", Strategy: "static"}, reg)

	req := testWithChiParam(http.MethodPost, "/sandboxes/any/envs", `{"envs":{"FOO":"bar"}}`, map[string]string{"sandboxID": "any"})
	rec := httptest.NewRecorder()
	v1.SetEnvsHandler(reg, r)(rec, req)

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500, got %d: %s", rec.Code, rec.Body.String())
	}
}

type unavailableEnvsAdapter struct {
	adapter.SandboxAdapter
	calls int
}

func (*unavailableEnvsAdapter) Name() string { return "unavailable" }

func (a *unavailableEnvsAdapter) GetSandbox(context.Context, string) (*adapter.Sandbox, error) {
	a.calls++
	return nil, errors.New("backend unavailable")
}

func (a *unavailableEnvsAdapter) SetEnvs(context.Context, string, map[string]string) error {
	a.calls++
	return errors.New("backend unavailable")
}

func TestSetEnvsHandler_UnrelatedBackendFailure(t *testing.T) {
	for _, mapped := range []bool{true, false} {
		t.Run(fmt.Sprintf("mapped=%t", mapped), func(t *testing.T) {
			reg := adapter.NewRegistry(sessionstore.NewMemory(), time.Hour)
			owner := mockadapter.New(nil)
			unavailable := &unavailableEnvsAdapter{SandboxAdapter: mockadapter.New(nil)}
			require.NoError(t, reg.Register(unavailable))
			require.NoError(t, reg.Register(owner))
			sbx, err := owner.CreateSandbox(t.Context(), &adapter.CreateSandboxRequest{})
			require.NoError(t, err)
			if mapped {
				require.NoError(t, reg.SandboxBackend().Set(t.Context(), sbx.SandboxID, owner.Name()))
			}
			req := testWithChiParam(http.MethodPost, "/envs", `{"envs":{"FOO":"bar"}}`, map[string]string{"sandboxID": sbx.SandboxID})
			rec := httptest.NewRecorder()
			v1.SetEnvsHandler(reg, nil)(rec, req)
			require.Equal(t, http.StatusNoContent, rec.Code)
			if mapped {
				require.Zero(t, unavailable.calls)
			}
		})
	}
}

type sandboxProbeAdapter struct {
	adapter.SandboxAdapter
	err error
}

func (sandboxProbeAdapter) Name() string { return "probe" }

func (a sandboxProbeAdapter) GetSandbox(context.Context, string) (*adapter.Sandbox, error) {
	return nil, a.err
}

type unavailableRoutingStore struct {
	sessionstore.Store
}

func (unavailableRoutingStore) Get(context.Context, string) (string, bool, error) {
	return "", false, errors.New("routing store unavailable")
}

func TestSetEnvsHandler_ResolutionFailures(t *testing.T) {
	for _, tc := range []struct {
		name   string
		err    error
		status int
	}{
		{"operational failure", errors.New("session store unavailable"), http.StatusInternalServerError},
		{"grpc outage", status.Error(codes.Unavailable, "backend unavailable"), http.StatusInternalServerError},
		{"grpc operational message", status.Error(codes.Internal, "dependency not found"), http.StatusInternalServerError},
		{"grpc missing", status.Error(codes.NotFound, "missing"), http.StatusNotFound},
		{"http missing", &statusError{status: http.StatusNotFound, msg: "missing"}, http.StatusNotFound},
		{"legacy missing", errors.New("sandbox missing not found"), http.StatusNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reg := adapter.NewRegistry(sessionstore.NewMemory(), time.Hour)
			require.NoError(t, reg.Register(mockadapter.New(nil)))
			require.NoError(t, reg.Register(sandboxProbeAdapter{SandboxAdapter: mockadapter.New(nil), err: tc.err}))
			req := testWithChiParam(http.MethodPost, "/envs", `{"envs":{"FOO":"bar"}}`, map[string]string{"sandboxID": "missing"})
			rec := httptest.NewRecorder()
			v1.SetEnvsHandler(reg, nil)(rec, req)
			require.Equal(t, tc.status, rec.Code)
			var response dto.ErrorResponse
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &response))
			require.Equal(t, tc.status, response.Code)
			if tc.status >= 500 {
				require.Equal(t, http.StatusText(tc.status), response.Message)
			}
		})
	}
}

func TestSetEnvsHandler_RoutingStoreOutage(t *testing.T) {
	for _, exists := range []bool{true, false} {
		t.Run(fmt.Sprintf("exists=%t", exists), func(t *testing.T) {
			store := unavailableRoutingStore{Store: sessionstore.NewMemory()}
			reg := adapter.NewRegistry(store, time.Hour)
			owner := mockadapter.New(nil)
			require.NoError(t, reg.Register(owner))
			id := "missing"
			wantStatus := http.StatusInternalServerError
			if exists {
				sbx, err := owner.CreateSandbox(t.Context(), &adapter.CreateSandboxRequest{})
				require.NoError(t, err)
				id = sbx.SandboxID
				wantStatus = http.StatusNoContent
			}
			req := testWithChiParam(http.MethodPost, "/envs", `{"envs":{"FOO":"bar"}}`, map[string]string{"sandboxID": id})
			rec := httptest.NewRecorder()
			v1.SetEnvsHandler(reg, nil)(rec, req)
			require.Equal(t, wantStatus, rec.Code)
		})
	}
}

func TestSetEnvsHandler_ValidEnvKeys(t *testing.T) {
	reg, r := setupTestRouter()

	createReq := httptest.NewRequest(http.MethodPost, "/sandboxes", strings.NewReader(`{"templateID":"base"}`))
	createReq.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	v1.CreateSandboxHandler(reg, r, "e2b.example.com")(w, createReq)
	if w.Code != http.StatusCreated {
		t.Fatalf("setup: expected 201, got %d: %s", w.Code, w.Body.String())
	}
	var sbx dto.SandboxCreateResponse
	if err := json.NewDecoder(w.Body).Decode(&sbx); err != nil {
		t.Fatalf("decode response: %v", err)
	}

	tests := []struct {
		name     string
		body     string
		wantEnvs map[string]string
	}{
		{"simple key", `{"envs":{"FOO":"bar"}}`, map[string]string{"FOO": "bar"}},
		{"digit-leading key", `{"envs":{"9NUM":"v"}}`, map[string]string{"9NUM": "v"}},
		{"dash-dot key", `{"envs":{"MY-VAR.1":"v"}}`, map[string]string{"MY-VAR.1": "v"}},
		{"unicode value", `{"envs":{"GREETING":"héllo wörld"}}`, map[string]string{"GREETING": "héllo wörld"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := testWithChiParam(http.MethodPost, "/sandboxes/"+sbx.SandboxID+"/envs", tt.body, map[string]string{
				"sandboxID": sbx.SandboxID,
			})
			rec := httptest.NewRecorder()

			v1.SetEnvsHandler(reg, r)(rec, req)

			if rec.Code != http.StatusNoContent {
				t.Fatalf("expected 204, got %d: %s", rec.Code, rec.Body.String())
			}

			ma, ok := reg.Get("mock")
			if !ok {
				t.Fatal("mock adapter not found in registry")
			}
			m, ok := ma.(*mockadapter.Adapter)
			if !ok {
				t.Fatal("registry backend is not a mock adapter")
			}
			envs, found := m.StoredEnvs(sbx.SandboxID)
			if !found {
				t.Fatal("expected envs to be stored in mock adapter")
			}
			for k, v := range tt.wantEnvs {
				if envs[k] != v {
					t.Errorf("envs[%q] = %q, want %q", k, envs[k], v)
				}
			}
		})
	}
}

func TestDeleteWarmPoolHandler_ForceParam(t *testing.T) {
	newRegWithMock := func() (*adapter.Registry, *routing.Router, *testmock.MockBackend) {
		reg := adapter.NewRegistry(sessionstore.NewMemory(), time.Hour)
		mb := testmock.NewMockBackend()
		// Accept any pool ID so the test observes the opts the handler
		// passes through, not the mock registry contents.
		mb.DeleteWarmPoolFn = func(_ context.Context, _ string, _ *adapter.WarmPoolDeleteOptions) error {
			return nil
		}
		_ = reg.Register(mb)
		r := routing.NewRouter(config.RoutingConfig{DefaultBackend: "mock", Strategy: "static"}, reg)
		return reg, r, mb
	}

	t.Run("force=true reaches the adapter", func(t *testing.T) {
		reg, r, mb := newRegWithMock()
		handler := v1.DeleteWarmPoolHandler(reg, r)
		req := testWithChiParam(http.MethodDelete, "/api/v1/warm-pools/wp-1?force=true", "",
			map[string]string{"warmPoolID": "wp-1"})
		w := httptest.NewRecorder()
		handler(w, req)

		if w.Code != http.StatusNoContent {
			t.Fatalf("expected 204, got %d; body: %s", w.Code, w.Body.String())
		}
		var got *adapter.WarmPoolDeleteOptions
		for _, c := range mb.CallsSnapshot() {
			if c.Method == "DeleteWarmPool" && len(c.Args) == 3 {
				got, _ = c.Args[2].(*adapter.WarmPoolDeleteOptions)
			}
		}
		if got == nil {
			t.Fatal("opts must be passed through to the adapter")
		}
		if !got.Force {
			t.Error("expected Force=true")
		}
	})

	t.Run("no param means nil opts (graceful)", func(t *testing.T) {
		reg, r, mb := newRegWithMock()
		handler := v1.DeleteWarmPoolHandler(reg, r)
		req := testWithChiParam(http.MethodDelete, "/api/v1/warm-pools/wp-1", "",
			map[string]string{"warmPoolID": "wp-1"})
		w := httptest.NewRecorder()
		handler(w, req)

		if w.Code != http.StatusNoContent {
			t.Fatalf("expected 204, got %d; body: %s", w.Code, w.Body.String())
		}
		found := false
		for _, c := range mb.CallsSnapshot() {
			if c.Method == "DeleteWarmPool" {
				found = true
				// Args[2] is an interface holding a typed pointer; a nil
				// *WarmPoolDeleteOptions inside a non-nil interface must be
				// asserted through the concrete type.
				if o, ok := c.Args[2].(*adapter.WarmPoolDeleteOptions); !ok || o != nil {
					t.Errorf("expected nil opts without force param, got %#v", c.Args[2])
				}
			}
		}
		if !found {
			t.Error("DeleteWarmPool was not called")
		}
	})

	t.Run("invalid force value is 400", func(t *testing.T) {
		reg, r, _ := newRegWithMock()
		handler := v1.DeleteWarmPoolHandler(reg, r)
		req := testWithChiParam(http.MethodDelete, "/api/v1/warm-pools/wp-1?force=garbage", "",
			map[string]string{"warmPoolID": "wp-1"})
		w := httptest.NewRecorder()
		handler(w, req)

		if w.Code != http.StatusBadRequest {
			t.Errorf("expected 400, got %d", w.Code)
		}
	})
}

func TestDeleteWarmPoolHandler_ErrorMapping(t *testing.T) {
	newRegWithFn := func(fn func(context.Context, string, *adapter.WarmPoolDeleteOptions) error) (*adapter.Registry, *routing.Router) {
		reg := adapter.NewRegistry(sessionstore.NewMemory(), time.Hour)
		mb := testmock.NewMockBackend()
		mb.DeleteWarmPoolFn = fn
		_ = reg.Register(mb)
		r := routing.NewRouter(config.RoutingConfig{DefaultBackend: "mock", Strategy: "static"}, reg)
		return reg, r
	}

	t.Run("not-found stays 404", func(t *testing.T) {
		reg, r := newRegWithFn(func(_ context.Context, _ string, _ *adapter.WarmPoolDeleteOptions) error {
			return adapter.ErrWarmPoolNotFound
		})
		handler := v1.DeleteWarmPoolHandler(reg, r)
		req := testWithChiParam(http.MethodDelete, "/api/v1/warm-pools/wp-x", "",
			map[string]string{"warmPoolID": "wp-x"})
		w := httptest.NewRecorder()
		handler(w, req)
		if w.Code != http.StatusNotFound {
			t.Errorf("expected 404, got %d", w.Code)
		}
	})

	t.Run("teardown failure is 500 with the adapter message", func(t *testing.T) {
		reg, r := newRegWithFn(func(_ context.Context, _ string, _ *adapter.WarmPoolDeleteOptions) error {
			return fmt.Errorf("destroying warm pool %q: %w", "wp-x", errors.New("store down"))
		})
		handler := v1.DeleteWarmPoolHandler(reg, r)
		req := testWithChiParam(http.MethodDelete, "/api/v1/warm-pools/wp-x", "",
			map[string]string{"warmPoolID": "wp-x"})
		w := httptest.NewRecorder()
		handler(w, req)
		if w.Code != http.StatusInternalServerError {
			t.Fatalf("expected 500, got %d; body: %s", w.Code, w.Body.String())
		}
		if !strings.Contains(w.Body.String(), "store down") {
			t.Errorf("body should carry the adapter error: %s", w.Body.String())
		}
	})
}

// initLifecycleMetrics installs an enabled metrics recorder for the duration
// of a test and returns a scrape helper for the global registry.
func initLifecycleMetrics(t *testing.T) func(want string) string {
	t.Helper()
	metrics.Reset()
	t.Cleanup(metrics.Reset)
	metrics.Init(config.MetricsConfig{Enabled: true, Path: "/metrics", Prefix: "e2bgw"}, metrics.Sources{})

	return func(want string) string {
		t.Helper()
		rec := httptest.NewRecorder()
		metrics.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
		if !strings.Contains(rec.Body.String(), want) {
			t.Errorf("missing metric %q in scrape:\n%s", want, rec.Body.String())
		}
		return rec.Body.String()
	}
}

func TestCreateSandboxRecordsLifecycleMetric(t *testing.T) {
	scrape := initLifecycleMetrics(t)

	reg, r := setupTestRouter()
	handler := v1.CreateSandboxHandler(reg, r, "")

	req := httptest.NewRequest(http.MethodPost, "/sandboxes", strings.NewReader(`{"templateID": "base"}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	handler(w, req)

	if w.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d; body: %s", w.Code, w.Body.String())
	}

	scrape(`e2bgw_sandbox_lifecycle_total{backend="mock",operation="create",result="success"} 1`)
}

func TestCreateSandboxRecordsLifecycleMetricError(t *testing.T) {
	scrape := initLifecycleMetrics(t)

	reg := adapter.NewRegistry(sessionstore.NewMemory(), time.Hour)
	mb := testmock.NewMockBackend()
	mb.CreateSandboxFn = func(_ context.Context, _ *adapter.CreateSandboxRequest) (*adapter.Sandbox, error) {
		return nil, errors.New("create failed")
	}
	_ = reg.Register(mb)
	r := routing.NewRouter(config.RoutingConfig{DefaultBackend: mb.Name(), Strategy: "static"}, reg)

	handler := v1.CreateSandboxHandler(reg, r, "")
	req := httptest.NewRequest(http.MethodPost, "/sandboxes", strings.NewReader(`{"templateID": "base"}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	handler(w, req)

	if w.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500, got %d; body: %s", w.Code, w.Body.String())
	}

	scrape(`e2bgw_sandbox_lifecycle_total{backend="mock-backend",operation="create",result="error"} 1`)
}

func TestDeleteWarmPoolHandler_NotFoundIs404_E2BCompatible(t *testing.T) {
	// E2B clients expect DELETE of a missing resource to answer 404 (not 500)
	// on every backend, including the mock adapter.
	reg, r := setupTestRouter()
	handler := v1.DeleteWarmPoolHandler(reg, r)
	req := testWithChiParam(http.MethodDelete, "/api/v1/warm-pools/wp-missing", "",
		map[string]string{"warmPoolID": "wp-missing"})
	w := httptest.NewRecorder()
	handler(w, req)
	if w.Code != http.StatusNotFound {
		t.Errorf("expected 404 for missing pool, got %d; body: %s", w.Code, w.Body.String())
	}
}

func TestTriggerBuildHandler_RealBackendErrors(t *testing.T) {
	cases := []struct {
		name   string
		err    error
		status int
	}{
		{"kubernetes missing", fmt.Errorf("lookup: %w", apierrors.NewNotFound(schema.GroupResource{Resource: "sandboxtemplates"}, "missing")), 404},
		{"opensandbox missing", fmt.Errorf("lookup: %w", opensandbox.ErrTemplateNotFound), 404},
		{"kubernetes failure", fmt.Errorf("lookup: %w", apierrors.NewInternalError(errors.New("storage failed"))), 503},
		{"storage failure", fmt.Errorf("lookup: %w", errors.New("storage unavailable")), 503},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reg := singleBackendTriggerBuildRouter(t, tc.err)
			w := httptest.NewRecorder()
			v1.TriggerBuildHandler(reg, nil)(w, testWithChiParam(http.MethodPost, "/templates/missing/builds", "{}", map[string]string{"templateID": "missing"}))
			if w.Code != tc.status {
				t.Fatalf("got %d, want %d: %s", w.Code, tc.status, w.Body.String())
			}
		})
	}
}

func TestUpdateTemplateHandlerNamePresence(t *testing.T) {
	reg, router := setupTestRouter()
	handler := v1.UpdateTemplateHandler(reg, router)

	// An explicit non-empty name is applied; an omitted name leaves it unchanged.
	for _, tc := range []struct{ body, want string }{
		{`{"name": "renamed"}`, "renamed"},
		{`{"public": true}`, "renamed"}, // name omitted → unchanged
	} {
		w := httptest.NewRecorder()
		handler(w, testWithChiParam(http.MethodPatch, "/v2/templates/base", tc.body, map[string]string{"templateID": "base"}))
		require.Equal(t, http.StatusOK, w.Code)
		backend, ok := reg.Get("mock")
		require.True(t, ok)
		stored, err := backend.GetTemplate(context.Background(), "base")
		require.NoError(t, err)
		assert.Equal(t, tc.want, stored.Name)
	}

	// An explicit empty name is rejected with 400 and must not mutate the store.
	w := httptest.NewRecorder()
	handler(w, testWithChiParam(http.MethodPatch, "/v2/templates/base", `{"name": ""}`, map[string]string{"templateID": "base"}))
	assert.Equal(t, http.StatusBadRequest, w.Code, "empty name should be rejected")
	backend, ok := reg.Get("mock")
	require.True(t, ok)
	stored, err := backend.GetTemplate(context.Background(), "base")
	require.NoError(t, err)
	assert.Equal(t, "renamed", stored.Name, "rejected empty name must not change the stored name")
}

func TestUpdateTemplateHandlerLookupErrorNotMaskedAs404(t *testing.T) {
	// A backend whose GetTemplate fails with a real (non-404) error must not be
	// silently skipped: when no backend performs the update, that failure is
	// surfaced instead of a misleading 404 "template not found".
	reg := adapter.NewRegistry(sessionstore.NewMemory(), time.Hour)
	backend := testmock.NewMockBackend()
	backend.GetTemplateFn = func(_ context.Context, id string) (*adapter.Template, error) {
		return nil, fmt.Errorf("backend storage unavailable for %q", id)
	}
	require.NoError(t, reg.Register(backend))
	r := routing.NewRouter(config.RoutingConfig{DefaultBackend: backend.Name(), Strategy: "static"}, reg)
	handler := v1.UpdateTemplateHandler(reg, r)

	w := httptest.NewRecorder()
	handler(w, testWithChiParam(http.MethodPatch, "/api/v1/templates/base", `{"public": true}`,
		map[string]string{"templateID": "base"}))

	assert.NotEqual(t, http.StatusNotFound, w.Code, "a real lookup failure must not be masked as 404")
	assert.Equal(t, http.StatusInternalServerError, w.Code, "response body: %s", w.Body.String())
}

func TestUpdateTemplateHandlerLookupErrorOutranksUnsupported(t *testing.T) {
	// Precedence: a real lookup failure (retryable 5xx) outranks a definitive
	// ErrUnsupported (501), so a transient outage is never reported as
	// "unsupported". Order-independent across registry iteration.
	reg := adapter.NewRegistry(sessionstore.NewMemory(), time.Hour)

	failing := testmock.NewMockBackend()
	failing.NameFn = func() string { return "failing" }
	failing.GetTemplateFn = func(_ context.Context, id string) (*adapter.Template, error) {
		return nil, fmt.Errorf("storage down for %q", id)
	}

	unsupported := testmock.NewMockBackend()
	unsupported.NameFn = func() string { return "unsupported" }
	unsupported.GetTemplateFn = func(_ context.Context, id string) (*adapter.Template, error) {
		return &adapter.Template{TemplateID: id, Name: id}, nil
	}
	unsupported.UpdateTemplateFn = func(_ context.Context, id string, _ *adapter.UpdateTemplateRequest) (*adapter.Template, error) {
		return nil, fmt.Errorf("update not supported for %q: %w", id, adapter.ErrUnsupported)
	}

	for _, b := range []*testmock.MockBackend{failing, unsupported} {
		require.NoError(t, reg.Register(b))
	}
	r := routing.NewRouter(config.RoutingConfig{DefaultBackend: "failing", Strategy: "static"}, reg)
	handler := v1.UpdateTemplateHandler(reg, r)

	w := httptest.NewRecorder()
	handler(w, testWithChiParam(http.MethodPatch, "/api/v1/templates/base", `{"public": true}`,
		map[string]string{"templateID": "base"}))

	assert.Equal(t, http.StatusInternalServerError, w.Code,
		"lookup error (500) must outrank unsupported (501); body: %s", w.Body.String())
}
