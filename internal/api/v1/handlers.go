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

package v1

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"go.opentelemetry.io/otel/attribute"
	otelcodes "go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	apierrors "k8s.io/apimachinery/pkg/api/errors"

	"github.com/e2bgateway/e2bgateway/internal/adapter"
	"github.com/e2bgateway/e2bgateway/internal/api/dto"
	"github.com/e2bgateway/e2bgateway/internal/cache"
	"github.com/e2bgateway/e2bgateway/internal/httpresponse"
	"github.com/e2bgateway/e2bgateway/internal/metrics"
	"github.com/e2bgateway/e2bgateway/internal/routing"
)

// --- Sandbox Handlers ---

// CreateSandboxHandler handles POST /sandboxes (uncached).
func CreateSandboxHandler(registry *adapter.Registry, router *routing.Router, envdDomain string) http.HandlerFunc {
	return CreateSandboxHandlerWithCache(registry, router, envdDomain, nil)
}

// CreateSandboxHandlerWithCache is CreateSandboxHandler with an optional tiered
// cache (nil = pass-through). Cached values carry no access tokens.
func CreateSandboxHandlerWithCache(registry *adapter.Registry, router *routing.Router, envdDomain string, sbxCache *cache.TieredCache[dto.SandboxInfo]) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var dtoReq dto.SandboxCreateRequest
		if err := json.NewDecoder(r.Body).Decode(&dtoReq); err != nil {
			writeError(w, http.StatusBadRequest, "Invalid request body: "+err.Error())
			return
		}

		if err := validateEnvKeys(dtoReq.EnvVars); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}

		// Select backend
		backendName, err := router.SelectBackend(r.Context(), &routing.RoutingRequest{
			TemplateID: dtoReq.TemplateID,
		})
		if err != nil {
			writeError(w, http.StatusServiceUnavailable, err.Error())
			return
		}

		a, ok := registry.Get(backendName)
		if !ok {
			writeError(w, http.StatusServiceUnavailable, "Backend "+backendName+" not found")
			return
		}

		metrics.SetBackend(r.Context(), backendName)

		// Convert DTO to adapter request
		req := &adapter.CreateSandboxRequest{
			TemplateID: dtoReq.TemplateID,
			Alias:      dtoReq.Alias,
			Timeout:    dtoReq.Timeout,
			Envs:       dtoReq.EnvVars,
			Metadata:   dtoReq.Metadata,
		}

		sandbox, err := createSandbox(r.Context(), a, req)
		if err != nil {
			metrics.RecordLifecycle(backendName, "create", "error")
			writeAdapterError(w, err, http.StatusInternalServerError)
			return
		}
		metrics.RecordLifecycle(backendName, "create", "success")

		if sbxCache != nil {
			sbxCache.Set(r.Context(), sandboxCacheKey(backendName, sandbox.SandboxID), *sandboxToDTO(sandbox), cache.SandboxMetadataTTL)
		}

		// Get envd access token from the adapter so the same token is stored in
		// the adapter's cache (used by ValidateAccessToken in the envd proxy).
		// If the adapter doesn't support access tokens, fall back to generating
		// a local token.
		var envdAccessToken string
		if tok, tokErr := a.GetAccessToken(r.Context(), sandbox.SandboxID); tokErr == nil && tok != nil {
			envdAccessToken = tok.Token
		} else {
			envdAccessToken = generateEnvdToken(sandbox.SandboxID)
		}

		resp := dto.SandboxCreateResponse{
			SandboxID:       sandbox.SandboxID,
			TemplateID:      sandbox.TemplateID,
			Alias:           sandbox.Alias,
			ClientID:        sandbox.ClientID,
			EnvdVersion:     "0.1.0",
			EnvdAccessToken: envdAccessToken,
			Domain:          envdDomain,
			SandboxDomain:   envdDomain,
		}

		writeJSON(w, http.StatusCreated, resp)
	}
}

// createSandbox traces the adapter operation underneath the HTTP request span.
func createSandbox(ctx context.Context, a adapter.SandboxAdapter, req *adapter.CreateSandboxRequest) (*adapter.Sandbox, error) {
	parent := trace.SpanFromContext(ctx)
	if !parent.SpanContext().IsValid() {
		return a.CreateSandbox(ctx, req)
	}
	ctx, span := parent.TracerProvider().Tracer("e2bgateway/adapter").Start(ctx, "sandbox.create",
		trace.WithAttributes(attribute.String("e2bgateway.backend", a.Name())))
	defer span.End()
	sandbox, err := a.CreateSandbox(ctx, req)
	if err != nil {
		span.SetStatus(otelcodes.Error, "sandbox creation failed")
	}
	return sandbox, err
}

// ListSandboxesHandler handles GET /sandboxes.
func ListSandboxesHandler(registry *adapter.Registry, router *routing.Router) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		opts := adapter.ListOptions{}
		if limitStr := r.URL.Query().Get("limit"); limitStr != "" {
			if limit, err := strconv.Atoi(limitStr); err == nil {
				opts.Limit = limit
			}
		}

		var allSandboxes []*dto.SandboxInfo
		for _, a := range registry.List() {
			sandboxes, err := a.ListSandboxes(r.Context(), opts)
			if err != nil {
				continue
			}
			for _, sb := range sandboxes {
				allSandboxes = append(allSandboxes, sandboxToDTO(sb))
			}
		}

		if allSandboxes == nil {
			allSandboxes = []*dto.SandboxInfo{}
		}
		writeJSON(w, http.StatusOK, allSandboxes)
	}
}

// ListSandboxesHandlerV2 handles GET /v2/sandboxes.
func ListSandboxesHandlerV2(registry *adapter.Registry, router *routing.Router) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		opts := adapter.ListOptions{}
		if limitStr := r.URL.Query().Get("limit"); limitStr != "" {
			if limit, err := strconv.Atoi(limitStr); err == nil {
				opts.Limit = limit
			}
		}

		var allSandboxes []dto.SandboxInfo
		for _, a := range registry.List() {
			sandboxes, err := a.ListSandboxes(r.Context(), opts)
			if err != nil {
				continue
			}
			for _, sb := range sandboxes {
				allSandboxes = append(allSandboxes, *sandboxToDTO(sb))
			}
		}

		if allSandboxes == nil {
			allSandboxes = []dto.SandboxInfo{}
		}
		writeJSON(w, http.StatusOK, dto.V2SandboxListResponse{Sandboxes: allSandboxes})
	}
}

// GetSandboxHandler handles GET /sandboxes/{sandboxID} (uncached).
func GetSandboxHandler(registry *adapter.Registry, router *routing.Router) http.HandlerFunc {
	return GetSandboxHandlerWithCache(registry, router, nil)
}

// GetSandboxHandlerWithCache is GetSandboxHandler with an optional tiered
// cache (nil = pass-through). Cached values carry no access tokens.
func GetSandboxHandlerWithCache(registry *adapter.Registry, router *routing.Router, sbxCache *cache.TieredCache[dto.SandboxInfo]) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sandboxID := chi.URLParam(r, "sandboxID")

		a, err := resolveAdapterForSandbox(r.Context(), registry, sandboxID)
		if err != nil {
			writeAdapterError(w, err, http.StatusInternalServerError)
			return
		}

		load := func(ctx context.Context) (dto.SandboxInfo, error) {
			sb, err := a.GetSandbox(ctx, sandboxID)
			if err != nil {
				return dto.SandboxInfo{}, err
			}
			return *sandboxToDTO(sb), nil
		}
		var info dto.SandboxInfo
		if sbxCache != nil {
			info, err = sbxCache.GetOrLoad(r.Context(), sandboxCacheKey(a.Name(), sandboxID), cache.SandboxMetadataTTL, load)
		} else {
			info, err = load(r.Context())
		}
		if err != nil {
			writeError(w, http.StatusNotFound, "Sandbox '"+sandboxID+"' not found")
			return
		}
		writeJSON(w, http.StatusOK, &info)
	}
}

// KillSandboxHandler handles DELETE /api/v1/sandboxes/{sandboxID} (uncached).
func KillSandboxHandler(registry *adapter.Registry, router *routing.Router) http.HandlerFunc {
	return KillSandboxHandlerWithCache(registry, router, nil)
}

// KillSandboxHandlerWithCache is KillSandboxHandler with an optional tiered
// cache (nil = pass-through). A successful kill invalidates the cached metadata.
func KillSandboxHandlerWithCache(registry *adapter.Registry, router *routing.Router, sbxCache *cache.TieredCache[dto.SandboxInfo]) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sandboxID := chi.URLParam(r, "sandboxID")

		a, err := resolveAdapterForSandbox(r.Context(), registry, sandboxID)
		if err != nil {
			writeAdapterError(w, err, http.StatusInternalServerError)
			return
		}

		// Resolve failures are not counted: the backend is unknown there.
		if err := a.KillSandbox(r.Context(), sandboxID); err != nil {
			metrics.RecordLifecycle(a.Name(), "delete", "error")
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		metrics.RecordLifecycle(a.Name(), "delete", "success")

		if sbxCache != nil {
			sbxCache.Invalidate(r.Context(), sandboxCacheKey(a.Name(), sandboxID))
		}

		w.WriteHeader(http.StatusNoContent)
	}
}

// PauseSandboxHandler handles POST /api/v1/sandboxes/{sandboxID}/pause (uncached).
func PauseSandboxHandler(registry *adapter.Registry, router *routing.Router) http.HandlerFunc {
	return PauseSandboxHandlerWithCache(registry, router, nil)
}

// PauseSandboxHandlerWithCache is PauseSandboxHandler with an optional tiered
// cache (nil = pass-through). A successful pause invalidates the cached metadata.
func PauseSandboxHandlerWithCache(registry *adapter.Registry, router *routing.Router, sbxCache *cache.TieredCache[dto.SandboxInfo]) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sandboxID := chi.URLParam(r, "sandboxID")

		var lastBackend string
		for _, a := range registry.List() {
			lastBackend = a.Name()
			if err := a.PauseSandbox(r.Context(), sandboxID); err == nil {
				metrics.RecordLifecycle(a.Name(), "pause", "success")
				if sbxCache != nil {
					sbxCache.Invalidate(r.Context(), sandboxCacheKey(a.Name(), sandboxID))
				}
				w.WriteHeader(http.StatusNoContent)
				return
			}
		}
		metrics.RecordLifecycle(lastBackend, "pause", "error")

		writeError(w, http.StatusNotFound, "Sandbox '"+sandboxID+"' not found")
	}
}

// ResumeSandboxHandler handles POST /sandboxes/{sandboxID}/resume (uncached).
func ResumeSandboxHandler(registry *adapter.Registry, router *routing.Router) http.HandlerFunc {
	return ResumeSandboxHandlerWithCache(registry, router, nil)
}

// ResumeSandboxHandlerWithCache is ResumeSandboxHandler with an optional tiered
// cache (nil = pass-through). A successful resume writes the fresh metadata
// through to the cache. Cached values carry no access tokens.
func ResumeSandboxHandlerWithCache(registry *adapter.Registry, router *routing.Router, sbxCache *cache.TieredCache[dto.SandboxInfo]) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sandboxID := chi.URLParam(r, "sandboxID")

		var lastBackend string
		for _, a := range registry.List() {
			lastBackend = a.Name()
			sandbox, err := a.ResumeSandbox(r.Context(), sandboxID)
			if err == nil {
				metrics.RecordLifecycle(a.Name(), "resume", "success")
				if sbxCache != nil {
					sbxCache.Set(r.Context(), sandboxCacheKey(a.Name(), sandboxID), *sandboxToDTO(sandbox), cache.SandboxMetadataTTL)
				}
				writeJSON(w, http.StatusOK, sandboxToDTO(sandbox))
				return
			}
		}
		metrics.RecordLifecycle(lastBackend, "resume", "error")

		writeError(w, http.StatusNotFound, "Sandbox '"+sandboxID+"' not found")
	}
}

// SetTimeoutHandler handles PATCH /api/v1/sandboxes/{sandboxID}/timeout (uncached).
func SetTimeoutHandler(registry *adapter.Registry, router *routing.Router) http.HandlerFunc {
	return SetTimeoutHandlerWithCache(registry, router, nil)
}

// SetTimeoutHandlerWithCache is SetTimeoutHandler with an optional tiered cache
// (nil = pass-through). EndAt is part of the cached metadata, so a successful
// timeout change invalidates it.
func SetTimeoutHandlerWithCache(registry *adapter.Registry, router *routing.Router, sbxCache *cache.TieredCache[dto.SandboxInfo]) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sandboxID := chi.URLParam(r, "sandboxID")

		var req dto.SandboxTimeoutRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, "Invalid request body")
			return
		}

		timeout := time.Duration(req.Timeout) * time.Second

		for _, a := range registry.List() {
			if err := a.SetTimeout(r.Context(), sandboxID, timeout); err == nil {
				if sbxCache != nil {
					sbxCache.Invalidate(r.Context(), sandboxCacheKey(a.Name(), sandboxID))
				}
				w.WriteHeader(http.StatusNoContent)
				return
			}
		}

		writeError(w, http.StatusNotFound, "Sandbox '"+sandboxID+"' not found")
	}
}

// --- Code Execution Handlers ---

// ExecuteCodeHandler handles POST /sandboxes/{sandboxID}/code.
func ExecuteCodeHandler(registry *adapter.Registry, router *routing.Router) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sandboxID := chi.URLParam(r, "sandboxID")

		var dtoReq dto.CodeExecRequest
		if err := json.NewDecoder(r.Body).Decode(&dtoReq); err != nil {
			writeError(w, http.StatusBadRequest, "Invalid request body")
			return
		}

		req := &adapter.CodeExecutionRequest{
			Code:     dtoReq.Code,
			Language: dtoReq.Language,
			EnvVars:  dtoReq.EnvVars,
		}

		a, err := resolveAdapterForSandbox(r.Context(), registry, sandboxID)
		if err != nil {
			writeAdapterError(w, err, http.StatusInternalServerError)
			return
		}

		result, err := a.ExecuteCode(r.Context(), sandboxID, req)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}

		writeJSON(w, http.StatusOK, &dto.CodeExecResult{
			Stdout:   result.Stdout,
			Stderr:   result.Stderr,
			ExitCode: result.ExitCode,
			Error:    result.Error,
		})
	}
}

// StartExecutionHandler handles POST /sandboxes/{sandboxID}/code/executions.
func StartExecutionHandler(registry *adapter.Registry, router *routing.Router) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sandboxID := chi.URLParam(r, "sandboxID")

		var dtoReq dto.CodeExecRequest
		if err := json.NewDecoder(r.Body).Decode(&dtoReq); err != nil {
			writeError(w, http.StatusBadRequest, "Invalid request body")
			return
		}

		req := &adapter.CodeExecutionRequest{
			Code:     dtoReq.Code,
			Language: dtoReq.Language,
			EnvVars:  dtoReq.EnvVars,
		}

		for _, a := range registry.List() {
			result, err := a.ExecuteCode(r.Context(), sandboxID, req)
			if err == nil {
				executionID := "exec-" + sandboxID + "-" + strconv.FormatInt(time.Now().UnixNano(), 36)
				writeJSON(w, http.StatusAccepted, map[string]any{
					"executionID": executionID,
					"result": &dto.CodeExecResult{
						Stdout:   result.Stdout,
						Stderr:   result.Stderr,
						ExitCode: result.ExitCode,
						Error:    result.Error,
					},
				})
				return
			}
		}

		writeError(w, http.StatusNotFound, "Sandbox '"+sandboxID+"' not found")
	}
}

// GetExecutionHandler handles GET /api/v1/sandboxes/{sandboxID}/code/executions/{executionID}.
func GetExecutionHandler(registry *adapter.Registry, router *routing.Router) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_ = chi.URLParam(r, "sandboxID")
		_ = chi.URLParam(r, "executionID")
		// In a full implementation, this would retrieve async execution results
		// For now, return not implemented as executions are synchronous
		writeError(w, http.StatusNotImplemented, "Async executions not yet implemented")
	}
}

// --- Command Handler ---

// RunCommandHandler handles POST /sandboxes/{sandboxID}/commands.
func RunCommandHandler(registry *adapter.Registry, router *routing.Router) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sandboxID := chi.URLParam(r, "sandboxID")

		var dtoReq dto.CommandRequest
		if err := json.NewDecoder(r.Body).Decode(&dtoReq); err != nil {
			writeError(w, http.StatusBadRequest, "Invalid request body")
			return
		}

		req := &adapter.CommandRequest{
			Command: dtoReq.Command,
			Cwd:     dtoReq.Cwd,
			EnvVars: dtoReq.EnvVars,
		}

		a, err := resolveAdapterForSandbox(r.Context(), registry, sandboxID)
		if err != nil {
			writeAdapterError(w, err, http.StatusInternalServerError)
			return
		}

		result, err := a.RunCommand(r.Context(), sandboxID, req)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}

		writeJSON(w, http.StatusOK, &dto.CommandResult{
			Stdout:   result.Stdout,
			Stderr:   result.Stderr,
			ExitCode: result.ExitCode,
		})
	}
}

// --- File Handlers ---

// WriteFileHandler handles POST /sandboxes/{sandboxID}/files.
func WriteFileHandler(registry *adapter.Registry, router *routing.Router) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sandboxID := chi.URLParam(r, "sandboxID")

		var dtoReq dto.FileWriteRequest
		if err := json.NewDecoder(r.Body).Decode(&dtoReq); err != nil {
			writeError(w, http.StatusBadRequest, "Invalid request body")
			return
		}

		req := &adapter.FileWriteRequest{
			Path:    dtoReq.Path,
			Content: []byte(dtoReq.Content),
		}

		for _, a := range registry.List() {
			if err := a.WriteFile(r.Context(), sandboxID, req); err == nil {
				w.WriteHeader(http.StatusNoContent)
				return
			}
		}

		writeError(w, http.StatusNotFound, "Sandbox '"+sandboxID+"' not found")
	}
}

// ReadFileHandler handles GET /sandboxes/{sandboxID}/files.
func ReadFileHandler(registry *adapter.Registry, router *routing.Router) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sandboxID := chi.URLParam(r, "sandboxID")
		path := r.URL.Query().Get("path")
		if path == "" {
			writeError(w, http.StatusBadRequest, "path query parameter is required")
			return
		}

		for _, a := range registry.List() {
			content, err := a.ReadFile(r.Context(), sandboxID, path)
			if err == nil {
				writeJSON(w, http.StatusOK, string(content.Content))
				return
			}
		}

		writeError(w, http.StatusNotFound, "Sandbox '"+sandboxID+"' or file not found")
	}
}

// UploadFileHandler handles POST /api/v1/sandboxes/{sandboxID}/files/upload
// Supports both multipart/form-data and application/json.
func UploadFileHandler(registry *adapter.Registry, router *routing.Router) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sandboxID := chi.URLParam(r, "sandboxID")

		contentType := r.Header.Get("Content-Type")

		// JSON body: {"path": "...", "content": "..."}
		if strings.Contains(contentType, "application/json") {
			var body struct {
				Path    string `json:"path"`
				Content string `json:"content"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				writeError(w, http.StatusBadRequest, "invalid JSON body")
				return
			}
			req := &adapter.FileWriteRequest{
				Path:    body.Path,
				Content: []byte(body.Content),
			}
			for _, a := range registry.List() {
				if err := a.WriteFile(r.Context(), sandboxID, req); err == nil {
					w.WriteHeader(http.StatusNoContent)
					return
				}
			}
			writeError(w, http.StatusNotFound, "Sandbox '"+sandboxID+"' not found")
			return
		}

		// Multipart form upload
		if err := r.ParseMultipartForm(32 << 20); err != nil { // 32MB max
			writeError(w, http.StatusBadRequest, "Failed to parse multipart form")
			return
		}

		file, header, err := r.FormFile("file")
		if err != nil {
			writeError(w, http.StatusBadRequest, "file field is required")
			return
		}
		defer func() { _ = file.Close() }()

		path := r.FormValue("path")
		if path == "" {
			path = header.Filename
		}

		req := &adapter.FileUploadRequest{
			Path:   path,
			Reader: file,
		}

		for _, a := range registry.List() {
			if err := a.UploadFile(r.Context(), sandboxID, req); err == nil {
				w.WriteHeader(http.StatusNoContent)
				return
			}
		}

		writeError(w, http.StatusNotFound, "Sandbox '"+sandboxID+"' not found")
	}
}

// DownloadFileHandler handles GET /api/v1/sandboxes/{sandboxID}/files/download.
func DownloadFileHandler(registry *adapter.Registry, router *routing.Router) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sandboxID := chi.URLParam(r, "sandboxID")
		path := r.URL.Query().Get("path")
		if path == "" {
			writeError(w, http.StatusBadRequest, "path query parameter is required")
			return
		}

		for _, a := range registry.List() {
			reader, err := a.DownloadFile(r.Context(), sandboxID, path)
			if err == nil {
				defer func() { _ = reader.Close() }()
				w.Header().Set("Content-Type", "application/octet-stream")
				w.Header().Set("Content-Disposition", "attachment; filename="+path)
				if written, err := io.Copy(w, reader); err != nil {
					if written > 0 {
						// A partial file must be reported as an interrupted transfer.
						httpresponse.Abort(w)
						return
					}
					w.Header().Del("Content-Disposition")
					writeAdapterError(w, err, http.StatusInternalServerError)
				}
				return
			}
		}

		writeError(w, http.StatusNotFound, "Sandbox '"+sandboxID+"' or file not found")
	}
}

// ListFilesHandler handles POST /sandboxes/{sandboxID}/files/list.
func ListFilesHandler(registry *adapter.Registry, router *routing.Router) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sandboxID := chi.URLParam(r, "sandboxID")
		path := "/"

		// Try to read path from body (E2B format) or query param
		if r.Body != nil && r.ContentLength > 0 {
			var bodyReq dto.FileListRequest
			if err := json.NewDecoder(r.Body).Decode(&bodyReq); err == nil && bodyReq.Path != "" {
				path = bodyReq.Path
			}
		}
		if qPath := r.URL.Query().Get("path"); qPath != "" {
			path = qPath
		}

		for _, a := range registry.List() {
			files, err := a.ListFiles(r.Context(), sandboxID, path)
			if err == nil {
				writeJSON(w, http.StatusOK, dto.FileListResponse{
					Entries: adapterFileInfosToDTO(files),
				})
				return
			}
		}

		writeError(w, http.StatusNotFound, "Sandbox '"+sandboxID+"' not found")
	}
}

// MakeDirHandler handles POST /sandboxes/{sandboxID}/files/make-dir.
func MakeDirHandler(registry *adapter.Registry, router *routing.Router) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sandboxID := chi.URLParam(r, "sandboxID")

		var req dto.MakeDirRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, "Invalid request body")
			return
		}

		for _, a := range registry.List() {
			if err := a.MakeDir(r.Context(), sandboxID, req.Path); err == nil {
				w.WriteHeader(http.StatusNoContent)
				return
			}
		}

		writeError(w, http.StatusNotFound, "Sandbox '"+sandboxID+"' not found")
	}
}

// RemoveFileHandler handles POST /sandboxes/{sandboxID}/files/remove.
func RemoveFileHandler(registry *adapter.Registry, router *routing.Router) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sandboxID := chi.URLParam(r, "sandboxID")

		var req dto.FileRemoveRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, "Invalid request body")
			return
		}

		for _, a := range registry.List() {
			if err := a.RemoveFile(r.Context(), sandboxID, req.Path); err == nil {
				w.WriteHeader(http.StatusNoContent)
				return
			}
		}

		writeError(w, http.StatusNotFound, "Sandbox '"+sandboxID+"' not found")
	}
}

// --- Template Handlers ---

// ListTemplatesHandler handles GET /templates (uncached).
func ListTemplatesHandler(registry *adapter.Registry, router *routing.Router) http.HandlerFunc {
	return ListTemplatesHandlerWithCache(registry, router, nil)
}

// ListTemplatesHandlerWithCache caches each backend's raw template list
// (60s TTL); merging and DTO conversion stay per-request (cheap).
func ListTemplatesHandlerWithCache(registry *adapter.Registry, router *routing.Router, tmplCache *cache.TieredCache[[]*adapter.Template]) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var allTemplates []*dto.TemplateInfo
		for _, a := range registry.List() {
			load := func(ctx context.Context) ([]*adapter.Template, error) {
				return a.ListTemplates(ctx, adapter.ListOptions{})
			}
			var templates []*adapter.Template
			var err error
			if tmplCache != nil {
				templates, err = tmplCache.GetOrLoad(r.Context(), templateCacheKey(a.Name()), cache.TemplateListTTL, load)
			} else {
				templates, err = load(r.Context())
			}
			if err != nil {
				continue
			}
			for _, t := range templates {
				allTemplates = append(allTemplates, templateToDTO(t))
			}
		}
		if allTemplates == nil {
			allTemplates = []*dto.TemplateInfo{}
		}
		writeJSON(w, http.StatusOK, allTemplates)
	}
}

// ListTemplatesHandlerV2 handles GET /v2/templates (uncached).
func ListTemplatesHandlerV2(registry *adapter.Registry, router *routing.Router) http.HandlerFunc {
	return ListTemplatesHandlerV2WithCache(registry, router, nil)
}

// ListTemplatesHandlerV2WithCache caches each backend's raw template list
// (60s TTL); merging and DTO conversion stay per-request (cheap).
func ListTemplatesHandlerV2WithCache(registry *adapter.Registry, router *routing.Router, tmplCache *cache.TieredCache[[]*adapter.Template]) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var allTemplates []dto.V2TemplateInfo
		for _, a := range registry.List() {
			load := func(ctx context.Context) ([]*adapter.Template, error) {
				return a.ListTemplates(ctx, adapter.ListOptions{})
			}
			var templates []*adapter.Template
			var err error
			if tmplCache != nil {
				templates, err = tmplCache.GetOrLoad(r.Context(), templateCacheKey(a.Name()), cache.TemplateListTTL, load)
			} else {
				templates, err = load(r.Context())
			}
			if err != nil {
				continue
			}
			for _, t := range templates {
				allTemplates = append(allTemplates, dto.V2TemplateInfo{
					TemplateID: t.TemplateID,
					BuildID:    t.BuildID,
					CPUCount:   t.CPUCount,
					MemoryMB:   t.MemoryMB,
					Public:     t.Public,
					Ready:      true,
					CreatedAt:  t.CreatedAt,
				})
			}
		}
		if allTemplates == nil {
			allTemplates = []dto.V2TemplateInfo{}
		}
		writeJSON(w, http.StatusOK, allTemplates)
	}
}

// GetTemplateHandler handles GET /templates/{templateID}.
func GetTemplateHandler(registry *adapter.Registry, router *routing.Router) http.HandlerFunc {
	return getTemplateHandler(registry.List)
}

func getTemplateHandler(listAdapters func() []adapter.SandboxAdapter) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		templateID := chi.URLParam(r, "templateID")
		var fallback *adapter.Template

		for _, a := range listAdapters() {
			tmpl, err := a.GetTemplate(r.Context(), templateID)
			if err != nil || tmpl == nil {
				continue
			}
			if !tmpl.Synthetic {
				writeJSON(w, http.StatusOK, templateToDTO(tmpl))
				return
			}
			// Keep the compatibility result while we look for a managed match.
			if fallback == nil {
				fallback = tmpl
			}
		}

		if fallback != nil {
			writeJSON(w, http.StatusOK, templateToDTO(fallback))
			return
		}
		writeError(w, http.StatusNotFound, "Template '"+templateID+"' not found")
	}
}

// CreateTemplateHandler handles POST /templates (uncached).
func CreateTemplateHandler(registry *adapter.Registry, router *routing.Router) http.HandlerFunc {
	return CreateTemplateHandlerWithCache(registry, router, nil)
}

// CreateTemplateHandlerWithCache is CreateTemplateHandler with an optional
// tiered cache (nil = pass-through). A successful create invalidates the
// backend's cached template list.
func CreateTemplateHandlerWithCache(registry *adapter.Registry, router *routing.Router, tmplCache *cache.TieredCache[[]*adapter.Template]) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var dtoReq dto.TemplateBuildRequest
		if err := json.NewDecoder(r.Body).Decode(&dtoReq); err != nil {
			writeError(w, http.StatusBadRequest, "Invalid request body: "+err.Error())
			return
		}

		req := &adapter.CreateTemplateRequest{
			Name:       dtoReq.Name,
			Dockerfile: dtoReq.Dockerfile,
			StartCmd:   dtoReq.StartCmd,
			CPUCount:   dtoReq.CPUCount,
			MemoryMB:   dtoReq.MemoryMB,
		}

		for _, a := range registry.List() {
			build, err := a.CreateTemplate(r.Context(), req)
			if err == nil {
				if tmplCache != nil {
					tmplCache.Invalidate(r.Context(), templateCacheKey(a.Name()))
				}
				writeJSON(w, http.StatusAccepted, &dto.TemplateBuildResponse{
					TemplateID: build.TemplateID,
					BuildID:    build.BuildID,
					Status:     build.Status,
				})
				return
			}
		}

		writeError(w, http.StatusServiceUnavailable, "No backend supports template creation")
	}
}

// CreateTemplateHandlerV2 handles POST /v2/templates (uncached).
func CreateTemplateHandlerV2(registry *adapter.Registry, router *routing.Router) http.HandlerFunc {
	return CreateTemplateHandlerV2WithCache(registry, router, nil)
}

// CreateTemplateHandlerV2WithCache is CreateTemplateHandlerV2 with an optional
// tiered cache (nil = pass-through). A successful create invalidates the
// backend's cached template list.
func CreateTemplateHandlerV2WithCache(registry *adapter.Registry, router *routing.Router, tmplCache *cache.TieredCache[[]*adapter.Template]) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var dtoReq dto.V2TemplateCreateRequest
		if err := json.NewDecoder(r.Body).Decode(&dtoReq); err != nil {
			writeError(w, http.StatusBadRequest, "Invalid request body: "+err.Error())
			return
		}

		req := &adapter.CreateTemplateRequest{
			Name:       dtoReq.Name,
			Dockerfile: dtoReq.Dockerfile,
			StartCmd:   dtoReq.StartCmd,
			CPUCount:   dtoReq.CPUCount,
			MemoryMB:   dtoReq.MemoryMB,
		}

		for _, a := range registry.List() {
			build, err := a.CreateTemplate(r.Context(), req)
			if err == nil {
				if tmplCache != nil {
					tmplCache.Invalidate(r.Context(), templateCacheKey(a.Name()))
				}
				writeJSON(w, http.StatusAccepted, &dto.V2TemplateInfo{
					TemplateID: build.TemplateID,
					BuildID:    build.BuildID,
					CPUCount:   dtoReq.CPUCount,
					MemoryMB:   dtoReq.MemoryMB,
					Ready:      false,
				})
				return
			}
		}

		writeError(w, http.StatusServiceUnavailable, "No backend supports template creation")
	}
}

// DeleteTemplateHandler handles DELETE /api/v1/templates/{templateID} (uncached).
func DeleteTemplateHandler(registry *adapter.Registry, router *routing.Router) http.HandlerFunc {
	return DeleteTemplateHandlerWithCache(registry, router, nil)
}

// DeleteTemplateHandlerWithCache is DeleteTemplateHandler with an optional
// tiered cache (nil = pass-through). A successful delete invalidates the
// backend's cached template list.
func DeleteTemplateHandlerWithCache(registry *adapter.Registry, router *routing.Router, tmplCache *cache.TieredCache[[]*adapter.Template]) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		templateID := chi.URLParam(r, "templateID")

		for _, a := range registry.List() {
			if err := a.DeleteTemplate(r.Context(), templateID); err == nil {
				if tmplCache != nil {
					tmplCache.Invalidate(r.Context(), templateCacheKey(a.Name()))
				}
				w.WriteHeader(http.StatusNoContent)
				return
			}
		}

		writeError(w, http.StatusNotFound, "Template '"+templateID+"' not found")
	}
}

// --- Warm Pool Handlers ---

// ListWarmPoolsHandler handles GET /api/v1/warm-pools.
func ListWarmPoolsHandler(registry *adapter.Registry, router *routing.Router) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var allPools []*adapter.WarmPool
		for _, a := range registry.List() {
			pools, err := a.ListWarmPools(r.Context())
			if err != nil {
				continue
			}
			allPools = append(allPools, pools...)
		}
		if allPools == nil {
			allPools = []*adapter.WarmPool{}
		}
		writeJSON(w, http.StatusOK, allPools)
	}
}

// CreateWarmPoolHandler handles POST /api/v1/warm-pools.
func CreateWarmPoolHandler(registry *adapter.Registry, router *routing.Router) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req adapter.WarmPoolCreateRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, "Invalid request body: "+err.Error())
			return
		}

		for _, a := range registry.List() {
			pool, err := a.CreateWarmPool(r.Context(), &req)
			if err == nil {
				writeJSON(w, http.StatusCreated, pool)
				return
			}
		}

		writeError(w, http.StatusServiceUnavailable, "No backend supports warm pools")
	}
}

// GetWarmPoolHandler handles GET /api/v1/warm-pools/{warmPoolID}.
func GetWarmPoolHandler(registry *adapter.Registry, router *routing.Router) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		warmPoolID := chi.URLParam(r, "warmPoolID")

		for _, a := range registry.List() {
			pool, err := a.GetWarmPool(r.Context(), warmPoolID)
			if err == nil {
				writeJSON(w, http.StatusOK, pool)
				return
			}
		}

		writeError(w, http.StatusNotFound, "Warm pool '"+warmPoolID+"' not found")
	}
}

// DeleteWarmPoolHandler handles DELETE /api/v1/warm-pools/{warmPoolID}.
// An optional ?force=true requests immediate teardown semantics (see
// adapter.WarmPoolDeleteOptions); an unparsable value is a 400.
func DeleteWarmPoolHandler(registry *adapter.Registry, router *routing.Router) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		warmPoolID := chi.URLParam(r, "warmPoolID")

		var opts *adapter.WarmPoolDeleteOptions
		if raw := r.URL.Query().Get("force"); raw != "" {
			force, err := strconv.ParseBool(raw)
			if err != nil {
				writeError(w, http.StatusBadRequest, "Invalid force parameter: "+raw)
				return
			}
			opts = &adapter.WarmPoolDeleteOptions{Force: force}
		}

		// 404 only when every backend reports not-found. Any other failure
		// (e.g. an incomplete force teardown that stays retryable via a
		// repeated DELETE) must surface as a server error — reporting 404
		// there would tell clients the pool is gone while its ID is still
		// pending destruction.
		var lastErr error
		for _, a := range registry.List() {
			err := a.DeleteWarmPool(r.Context(), warmPoolID, opts)
			if err == nil {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			if !isWarmPoolNotFound(err) {
				lastErr = err
			}
		}
		if lastErr != nil {
			writeError(w, http.StatusInternalServerError,
				"Failed to delete warm pool '"+warmPoolID+"': "+lastErr.Error())
			return
		}

		writeError(w, http.StatusNotFound, "Warm pool '"+warmPoolID+"' not found")
	}
}

// UpdateWarmPoolSizeHandler handles POST /api/v1/warm-pools/{warmPoolID}/size.
func UpdateWarmPoolSizeHandler(registry *adapter.Registry, router *routing.Router) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		warmPoolID := chi.URLParam(r, "warmPoolID")

		var req struct {
			TargetSize int `json:"targetSize"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, "Invalid request body")
			return
		}

		for _, a := range registry.List() {
			if err := a.UpdateWarmPoolSize(r.Context(), warmPoolID, req.TargetSize); err == nil {
				w.WriteHeader(http.StatusNoContent)
				return
			}
		}

		writeError(w, http.StatusNotFound, "Warm pool '"+warmPoolID+"' not found")
	}
}

// --- Process Handlers ---

// ListProcessesHandler handles GET /api/v1/sandboxes/{sandboxID}/processes.
func ListProcessesHandler(registry *adapter.Registry, router *routing.Router) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sandboxID := chi.URLParam(r, "sandboxID")

		for _, a := range registry.List() {
			procs, err := a.ListProcesses(r.Context(), sandboxID)
			if err == nil {
				if procs == nil {
					procs = []*adapter.ProcessInfo{}
				}
				writeJSON(w, http.StatusOK, procs)
				return
			}
		}

		writeError(w, http.StatusNotFound, "Sandbox '"+sandboxID+"' not found")
	}
}

// KillProcessHandler handles POST /api/v1/sandboxes/{sandboxID}/processes/{processID}/kill.
func KillProcessHandler(registry *adapter.Registry, router *routing.Router) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sandboxID := chi.URLParam(r, "sandboxID")
		processID := chi.URLParam(r, "processID")

		for _, a := range registry.List() {
			if err := a.KillProcess(r.Context(), sandboxID, processID); err == nil {
				w.WriteHeader(http.StatusNoContent)
				return
			}
		}

		writeError(w, http.StatusNotFound, "Sandbox '"+sandboxID+"' or process '"+processID+"' not found")
	}
}

// SendStdinHandler handles POST /api/v1/sandboxes/{sandboxID}/processes/{processID}/stdin.
func SendStdinHandler(registry *adapter.Registry, router *routing.Router) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sandboxID := chi.URLParam(r, "sandboxID")
		processID := chi.URLParam(r, "processID")

		var req struct {
			Data string `json:"data"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, "Invalid request body")
			return
		}

		for _, a := range registry.List() {
			if err := a.SendStdin(r.Context(), sandboxID, processID, req.Data); err == nil {
				w.WriteHeader(http.StatusNoContent)
				return
			}
		}

		writeError(w, http.StatusNotFound, "Sandbox '"+sandboxID+"' or process '"+processID+"' not found")
	}
}

// --- Snapshot Handlers ---

// CreateSnapshotHandler handles POST /api/v1/sandboxes/{sandboxID}/snapshots.
func CreateSnapshotHandler(registry *adapter.Registry, router *routing.Router) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sandboxID := chi.URLParam(r, "sandboxID")

		var req adapter.SnapshotRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, "Invalid request body: "+err.Error())
			return
		}

		for _, a := range registry.List() {
			snap, err := a.CreateSnapshot(r.Context(), sandboxID, &req)
			if err == nil {
				writeJSON(w, http.StatusCreated, snap)
				return
			}
		}

		writeError(w, http.StatusServiceUnavailable, "No backend supports snapshots")
	}
}

// ListSnapshotsHandler handles GET /api/v1/sandboxes/{sandboxID}/snapshots.
func ListSnapshotsHandler(registry *adapter.Registry, router *routing.Router) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sandboxID := chi.URLParam(r, "sandboxID")

		for _, a := range registry.List() {
			snaps, err := a.ListSnapshots(r.Context(), sandboxID)
			if err == nil {
				if snaps == nil {
					snaps = []*adapter.Snapshot{}
				}
				writeJSON(w, http.StatusOK, snaps)
				return
			}
		}

		writeError(w, http.StatusNotFound, "Sandbox '"+sandboxID+"' not found")
	}
}

// --- Port Handlers ---

// ListPortsHandler handles GET /api/v1/sandboxes/{sandboxID}/ports.
func ListPortsHandler(registry *adapter.Registry, router *routing.Router) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sandboxID := chi.URLParam(r, "sandboxID")

		for _, a := range registry.List() {
			ports, err := a.ListPorts(r.Context(), sandboxID)
			if err == nil {
				if ports == nil {
					ports = []*adapter.PortInfo{}
				}
				writeJSON(w, http.StatusOK, map[string]any{"ports": ports})
				return
			}
		}

		writeError(w, http.StatusNotFound, "Sandbox '"+sandboxID+"' not found")
	}
}

// GetPortURLHandler handles GET /api/v1/sandboxes/{sandboxID}/ports/{port}.
func GetPortURLHandler(registry *adapter.Registry, router *routing.Router) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sandboxID := chi.URLParam(r, "sandboxID")
		portStr := chi.URLParam(r, "port")
		port, err := strconv.Atoi(portStr)
		if err != nil {
			writeError(w, http.StatusBadRequest, "Invalid port number")
			return
		}

		for _, a := range registry.List() {
			url, err := a.GetPortURL(r.Context(), sandboxID, port)
			if err == nil {
				writeJSON(w, http.StatusOK, map[string]string{"url": url})
				return
			}
		}

		writeError(w, http.StatusNotFound, "Sandbox '"+sandboxID+"' or port not found")
	}
}

// --- Access Token Handler ---

// GetAccessTokenHandler handles POST /api/v1/sandboxes/{sandboxID}/access-token.
func GetAccessTokenHandler(registry *adapter.Registry, router *routing.Router) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sandboxID := chi.URLParam(r, "sandboxID")

		for _, a := range registry.List() {
			token, err := a.GetAccessToken(r.Context(), sandboxID)
			if err == nil {
				writeJSON(w, http.StatusOK, map[string]any{
					"accessToken": token.Token,
					"expiresAt":   token.ExpiresAt,
				})
				return
			}
		}

		writeError(w, http.StatusServiceUnavailable, "No backend supports access tokens")
	}
}

// --- Template Build & Alias Handlers ---

// TriggerBuildHandler handles POST /api/v1/templates/{templateID}/builds.
func TriggerBuildHandler(registry *adapter.Registry, router *routing.Router) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		templateID := chi.URLParam(r, "templateID")

		var req adapter.BuildRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, "Invalid request body: "+err.Error())
			return
		}

		// 404 only when every backend that tried reports not-found; any other
		// failure leaves the result uncertain and stays a 503. Client errors
		// from a backend (e.g. a Dockerfile it cannot build) are surfaced with
		// their own 4xx status via writeAdapterError.
		var lastErr error
		allNotFound := true
		for _, a := range registry.List() {
			build, err := a.TriggerBuild(r.Context(), templateID, &req)
			if err == nil {
				writeJSON(w, http.StatusAccepted, build)
				return
			}
			lastErr = err
			if !isNotFoundStatus(err) {
				allNotFound = false
			}
		}

		if lastErr == nil {
			writeError(w, http.StatusServiceUnavailable, "No backend supports template builds")
			return
		}
		if allNotFound {
			writeError(w, http.StatusNotFound, "Template '"+templateID+"' not found")
			return
		}
		writeAdapterError(w, lastErr, http.StatusServiceUnavailable)
	}
}

// GetBuildStatusHandler handles POST /api/v1/templates/{templateID}/builds/{buildID}/status.
func GetBuildStatusHandler(registry *adapter.Registry, router *routing.Router) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		templateID := chi.URLParam(r, "templateID")
		buildID := chi.URLParam(r, "buildID")

		for _, a := range registry.List() {
			status, err := a.GetBuildStatus(r.Context(), templateID, buildID)
			if err == nil {
				writeJSON(w, http.StatusOK, status)
				return
			}
		}

		writeError(w, http.StatusNotFound, "Build '"+buildID+"' not found")
	}
}

// CreateAliasHandler handles POST /api/v1/templates/{templateID}/aliases.
func CreateAliasHandler(registry *adapter.Registry, router *routing.Router) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		templateID := chi.URLParam(r, "templateID")

		var req struct {
			Alias string `json:"alias"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, "Invalid request body")
			return
		}

		for _, a := range registry.List() {
			if err := a.CreateAlias(r.Context(), templateID, req.Alias); err == nil {
				w.WriteHeader(http.StatusCreated)
				return
			}
		}

		writeError(w, http.StatusServiceUnavailable, "No backend supports aliases")
	}
}

// DeleteAliasHandler handles DELETE /api/v1/templates/{templateID}/aliases/{alias}.
func DeleteAliasHandler(registry *adapter.Registry, router *routing.Router) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		templateID := chi.URLParam(r, "templateID")
		alias := chi.URLParam(r, "alias")

		for _, a := range registry.List() {
			if err := a.DeleteAlias(r.Context(), templateID, alias); err == nil {
				w.WriteHeader(http.StatusNoContent)
				return
			}
		}

		writeError(w, http.StatusNotFound, "Alias '"+alias+"' not found for template '"+templateID+"'")
	}
}

// --- Health Handlers ---

// HealthHandler handles GET /healthz.
func HealthHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`{"status":"ok"}`))
}

// ReadyHandler handles GET /readyz (uncached).
func ReadyHandler(registry *adapter.Registry) http.HandlerFunc {
	return ReadyHandlerWithCache(registry, nil)
}

// ReadyHandlerWithCache caches the aggregated backend health fan-out for
// BackendHealthTTL (10s, L1 only — health is per-pod observed state).
func ReadyHandlerWithCache(registry *adapter.Registry, healthCache *cache.Cache) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var results map[string]error
		if healthCache != nil {
			if v, ok := healthCache.Get("readyz"); ok {
				results = v.(map[string]error) //nolint:errcheck // we control what is stored
			}
		}
		if results == nil {
			results = registry.HealthCheckAll(r.Context())
			if healthCache != nil {
				healthCache.SetWithTTL("readyz", results, cache.BackendHealthTTL)
			}
		}

		// Response rendering below is identical to the original ReadyHandler.
		allHealthy := true
		backendStatus := make(map[string]string)
		for name, err := range results {
			if err != nil {
				allHealthy = false
				backendStatus[name] = "unhealthy: " + err.Error()
			} else {
				backendStatus[name] = "healthy"
			}
		}
		resp := map[string]any{"status": "ok", "backends": backendStatus}
		status := http.StatusOK
		if !allHealthy {
			resp["status"] = "degraded"
			status = http.StatusServiceUnavailable
		}
		writeJSON(w, status, resp)
	}
}

// --- Environment Variables Handler ---

// SetEnvsHandler handles POST /sandboxes/{sandboxID}/envs.
func SetEnvsHandler(registry *adapter.Registry, router *routing.Router) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sandboxID := chi.URLParam(r, "sandboxID")

		var req dto.SetEnvsRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, "Invalid request body")
			return
		}

		if err := validateEnvKeys(req.Envs); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}

		a, err := resolveAdapterForSandbox(r.Context(), registry, sandboxID)
		if err != nil {
			writeAdapterError(w, err, http.StatusInternalServerError)
			return
		}
		if err := a.SetEnvs(r.Context(), sandboxID, req.Envs); err != nil {
			if isSandboxNotFound(err) {
				writeError(w, http.StatusNotFound, "Sandbox '"+sandboxID+"' not found")
				return
			}
			writeAdapterError(w, err, http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// --- Logs Handler ---

// GetLogsHandler handles GET /sandboxes/{sandboxID}/logs and GET /v2/sandboxes/{sandboxID}/logs.
func GetLogsHandler(registry *adapter.Registry) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		opts, explicit, err := parseLogOptions(r.URL.RawQuery)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		sandboxID := chi.URLParam(r, "sandboxID")
		ctx := r.Context()
		backend, status, message := resolveLogsBackend(ctx, registry, sandboxID)
		if status != http.StatusOK {
			writeError(w, status, message)
			return
		}

		var logs []*adapter.LogEntry
		if reader, ok := backend.(adapter.LogOptionsReader); ok {
			logs, err = reader.GetLogsWithOptions(ctx, sandboxID, opts)
		} else if explicit {
			writeError(w, http.StatusBadRequest, "Sandbox backend does not support log filters")
			return
		} else {
			logs, err = backend.GetLogs(ctx, sandboxID)
		}
		switch {
		case errors.Is(err, adapter.ErrSandboxNotFound):
			writeError(w, http.StatusNotFound, "Sandbox not found")
		case errors.Is(err, adapter.ErrLogsUnsupported), errors.Is(err, adapter.ErrUnsupported):
			writeError(w, http.StatusNotImplemented, "Sandbox logs are not supported by this backend")
		case err != nil:
			writeError(w, http.StatusBadGateway, "Sandbox log retrieval failed")
		default:
			dtoLogs := make([]dto.LogEntry, len(logs))
			for i, l := range logs {
				dtoLogs[i] = dto.LogEntry{
					Timestamp: l.Timestamp,
					Message:   l.Message,
					Level:     l.Level,
					Source:    l.Source,
				}
			}
			writeJSON(w, http.StatusOK, dto.SandboxLogsResponse{Logs: dtoLogs})
		}
	}
}

func resolveLogsBackend(ctx context.Context, registry *adapter.Registry, sandboxID string) (adapter.SandboxAdapter, int, string) {
	const notFound = "Sandbox not found"
	// Some legacy clients interpolate the ID into an upstream URL path.
	if sandboxID == "" || sandboxID == "." || sandboxID == ".." || strings.ContainsAny(sandboxID, `/\%?#`) {
		return nil, http.StatusNotFound, notFound
	}
	if mapping := registry.SandboxBackend(); mapping != nil {
		name, found, err := mapping.Get(ctx, sandboxID)
		if err != nil {
			return nil, http.StatusBadGateway, "Sandbox routing lookup failed"
		}
		if found {
			backend, registered := registry.Get(name)
			if !registered {
				return nil, http.StatusNotFound, notFound
			}
			return backend, http.StatusOK, ""
		}
	}
	adapters := registry.List()
	if len(adapters) != 1 {
		return nil, http.StatusNotFound, notFound
	}
	return adapters[0], http.StatusOK, ""
}

func parseLogOptions(rawQuery string) (adapter.LogOptions, bool, error) {
	opts := adapter.LogOptions{TailLines: adapter.DefaultLogTailLines}
	query, err := url.ParseQuery(rawQuery)
	if err != nil {
		return opts, false, errors.New("invalid log query")
	}
	tail, hasTail := query["tailLines"]
	if hasTail {
		if len(tail) != 1 {
			return opts, false, errors.New("tailLines must be specified once")
		}
		n, err := strconv.ParseInt(tail[0], 10, 64)
		if err != nil || n < 1 || n > adapter.MaxLogTailLines {
			return opts, false, fmt.Errorf("tailLines must be an integer from 1 to %d", adapter.MaxLogTailLines)
		}
		opts.TailLines = n
	}
	since, hasSince := query["sinceTime"]
	if hasSince {
		if len(since) != 1 {
			return opts, false, errors.New("sinceTime must be specified once")
		}
		t, err := time.Parse(time.RFC3339, since[0])
		// Reject offsets accepted by Parse but not representable in JSON.
		if err == nil {
			_, err = t.MarshalJSON()
		}
		if err != nil {
			return opts, false, errors.New("sinceTime must be an RFC3339 timestamp")
		}
		opts.SinceTime = &t
	}
	return opts, hasTail || hasSince, nil
}

// --- Metrics Handler ---

// GetMetricsHandler handles GET /v2/sandboxes/{sandboxID}/metrics.
func GetMetricsHandler(registry *adapter.Registry, router *routing.Router) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sandboxID := chi.URLParam(r, "sandboxID")

		// Metrics are not yet implemented at adapter level; return empty metrics
		// This endpoint exists for E2B API compatibility
		_ = sandboxID
		writeJSON(w, http.StatusOK, dto.SandboxMetrics{
			Timestamp: time.Now(),
		})
	}
}

// --- File Move Handler ---

// MoveFileHandler handles POST /sandboxes/{sandboxID}/filesystem/move.
func MoveFileHandler(registry *adapter.Registry, router *routing.Router) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sandboxID := chi.URLParam(r, "sandboxID")

		var req dto.MoveFileRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, "Invalid request body")
			return
		}

		for _, a := range registry.List() {
			if err := a.MoveFile(r.Context(), sandboxID, req.Source, req.Destination); err == nil {
				w.WriteHeader(http.StatusNoContent)
				return
			}
		}

		writeError(w, http.StatusNotFound, "Sandbox '"+sandboxID+"' not found")
	}
}

// --- Update Template Handler ---

// UpdateTemplateHandler handles PATCH /v2/templates/{templateID} (uncached).
func UpdateTemplateHandler(registry *adapter.Registry, router *routing.Router) http.HandlerFunc {
	return UpdateTemplateHandlerWithCache(registry, router, nil)
}

// UpdateTemplateHandlerWithCache is UpdateTemplateHandler with an optional
// tiered cache (nil = pass-through). A successful update invalidates the
// backend's cached template list.
func UpdateTemplateHandlerWithCache(registry *adapter.Registry, router *routing.Router, tmplCache *cache.TieredCache[[]*adapter.Template]) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		templateID := chi.URLParam(r, "templateID")

		var req dto.UpdateTemplateRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, "Invalid request body")
			return
		}

		// An explicit empty name is rejected rather than silently applied: Name
		// is a pointer so we can tell {"name":""} from an omitted name, and an
		// empty display name is invalid (CreateTemplate requires a non-empty
		// name). Omit the field to leave the name unchanged.
		if req.Name != nil && *req.Name == "" {
			writeError(w, http.StatusBadRequest, "Template name cannot be empty")
			return
		}

		updateReq := &adapter.UpdateTemplateRequest{
			Name:     req.Name,
			Public:   req.Public,
			CPUCount: req.CPUCount,
			MemoryMB: req.MemoryMB,
		}

		// Persist the update through the owning adapter, scanning every backend:
		//   - success → 200 with the persisted template (returned immediately)
		//   - ErrUnsupported → the backend recognizes templates but cannot update
		//     them; remember it and keep scanning
		//   - a not-found from GetTemplate or UpdateTemplate → this backend does
		//     not own the template (or its probe is broader than its store, e.g.
		//     opensandbox synthesizes templates for any image URI); keep scanning
		//   - any other GetTemplate error → a real failure that left ownership
		//     unknown; remember it and keep scanning
		//   - any other UpdateTemplate error → the confirmed owner failed; surface
		//     it immediately
		// Precedence when no backend performed the update: a real lookup failure
		// (5xx, retryable) outranks ErrUnsupported (501, permanent), which outranks
		// the all-not-found 404 — so a transient backend failure is never masked as
		// "template not found" or "unsupported".
		var unsupportedErr, lookupErr error
		for _, a := range registry.List() {
			if _, err := a.GetTemplate(r.Context(), templateID); err != nil {
				if !isNotFoundStatus(err) && lookupErr == nil {
					lookupErr = err
				}
				continue
			}
			updated, err := a.UpdateTemplate(r.Context(), templateID, updateReq)
			if err == nil {
				if tmplCache != nil {
					tmplCache.Invalidate(r.Context(), templateCacheKey(a.Name()))
				}
				writeJSON(w, http.StatusOK, templateToDTO(updated))
				return
			}
			if errors.Is(err, adapter.ErrUnsupported) {
				if unsupportedErr == nil {
					unsupportedErr = err
				}
				continue
			}
			if isNotFoundStatus(err) {
				continue
			}
			writeAdapterError(w, err, http.StatusInternalServerError)
			return
		}

		if lookupErr != nil {
			writeAdapterError(w, lookupErr, http.StatusInternalServerError)
			return
		}
		if unsupportedErr != nil {
			writeAdapterError(w, unsupportedErr, http.StatusNotImplemented)
			return
		}
		writeError(w, http.StatusNotFound, "Template '"+templateID+"' not found")
	}
}

// --- Template Tags Handlers ---

// CreateTagHandler handles POST /templates/{templateID}/tags.
func CreateTagHandler(registry *adapter.Registry, router *routing.Router) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		templateID := chi.URLParam(r, "templateID")

		var req dto.CreateTagRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, "Invalid request body")
			return
		}

		for _, a := range registry.List() {
			tag, err := a.CreateTag(r.Context(), templateID, &adapter.TagRequest{
				Name:    req.Name,
				BuildID: req.BuildID,
			})
			if err == nil {
				writeJSON(w, http.StatusCreated, dto.TagInfo{
					Name:       tag.Name,
					TemplateID: templateID,
					BuildID:    tag.BuildID,
					CreatedAt:  tag.CreatedAt,
				})
				return
			}
		}

		writeError(w, http.StatusServiceUnavailable, "No backend supports template tags")
	}
}

// ListTagsHandler handles GET /templates/{templateID}/tags.
func ListTagsHandler(registry *adapter.Registry, router *routing.Router) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		templateID := chi.URLParam(r, "templateID")

		for _, a := range registry.List() {
			tags, err := a.ListTags(r.Context(), templateID)
			if err == nil {
				dtoTags := make([]dto.TagInfo, len(tags))
				for i, t := range tags {
					dtoTags[i] = dto.TagInfo{
						Name:       t.Name,
						TemplateID: templateID,
						BuildID:    t.BuildID,
						CreatedAt:  t.CreatedAt,
					}
				}
				writeJSON(w, http.StatusOK, dtoTags)
				return
			}
		}

		writeError(w, http.StatusNotFound, "Template '"+templateID+"' not found")
	}
}

// DeleteTagHandler handles DELETE /templates/{templateID}/tags/{tagName}.
func DeleteTagHandler(registry *adapter.Registry, router *routing.Router) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		templateID := chi.URLParam(r, "templateID")
		tagName := chi.URLParam(r, "tagName")

		for _, a := range registry.List() {
			if err := a.DeleteTag(r.Context(), templateID, tagName); err == nil {
				w.WriteHeader(http.StatusNoContent)
				return
			}
		}

		writeError(w, http.StatusNotFound, "Tag '"+tagName+"' not found for template '"+templateID+"'")
	}
}

// --- Helpers ---

func writeJSON(w http.ResponseWriter, status int, data any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(data) //nolint:errchkjson // writing to http.ResponseWriter; error is not actionable
}

// writeError writes an E2B-compatible error response: {"code": int, "message": string}.
func writeError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(dto.ErrorResponse{ //nolint:errchkjson // writing to http.ResponseWriter; error is not actionable
		Code:    status,
		Message: message,
	})
}

// httpStatusError is implemented by adapter errors that carry an HTTP status.
// Keeping this as a structural interface avoids coupling handlers to a specific
// backend implementation.
type httpStatusError interface {
	HTTPStatusCode() int
}

// isWarmPoolNotFound reports whether a DeleteWarmPool error means "no such
// pool": the shared sentinel, or a backend-specific error carrying a 404
// (e2b-cloud's APIError). Anything else is a real failure that must not be
// folded into the handler's 404 response.
func isWarmPoolNotFound(err error) bool {
	return errors.Is(err, adapter.ErrWarmPoolNotFound) || isNotFoundStatus(err)
}

// isNotFoundStatus recognizes wrapped Kubernetes and adapter HTTP 404 errors.
func isNotFoundStatus(err error) bool {
	var statusErr httpStatusError
	return apierrors.IsNotFound(err) || (errors.As(err, &statusErr) && statusErr.HTTPStatusCode() == http.StatusNotFound)
}

// writeAdapterError preserves a valid status supplied by an adapter. Server-side
// errors use a generic message so backend details and credentials are not leaked.
func writeAdapterError(w http.ResponseWriter, err error, fallbackStatus int) {
	status := fallbackStatus
	var statusErr httpStatusError
	if errors.As(err, &statusErr) {
		candidate := statusErr.HTTPStatusCode()
		if candidate >= http.StatusBadRequest && candidate <= 599 {
			status = candidate
		}
	}

	message := err.Error()
	if status >= http.StatusInternalServerError {
		message = http.StatusText(status)
		if message == "" {
			message = "Internal Server Error"
		}
	}
	writeError(w, status, message)
}

// validateEnvKeys checks env keys at the HTTP boundary before they reach a backend.
// Empty keys create K8s objects whose pods never schedule (client hangs until ready-timeout),
// '=' corrupts KEY=value persistence formats, and control characters are unsafe.
// Digit-leading and dash/dot keys are valid and must not be rejected.
func validateEnvKeys(envs map[string]string) error {
	for k := range envs {
		if k == "" {
			return fmt.Errorf("invalid environment variable name: %q", k)
		}
		for i := 0; i < len(k); i++ {
			c := k[i]
			if c == '=' || c < 0x20 || c == 0x7F {
				return fmt.Errorf("invalid environment variable name: %q", k)
			}
		}
	}
	return nil
}

// sandboxToDTO converts an adapter.Sandbox to a dto.SandboxInfo (E2B wire format).
func sandboxToDTO(sb *adapter.Sandbox) *dto.SandboxInfo {
	state := "running"
	switch sb.Status {
	case adapter.SandboxStatusRunning:
		state = "running"
	case adapter.SandboxStatusPaused:
		state = "paused"
	case adapter.SandboxStatusStopped:
		state = "stopped"
	case adapter.SandboxStatusError:
		state = "error"
	case adapter.SandboxStatusStarting:
		state = "starting"
	}
	return &dto.SandboxInfo{
		SandboxID:  sb.SandboxID,
		TemplateID: sb.TemplateID,
		Alias:      sb.Alias,
		ClientID:   sb.ClientID,
		StartedAt:  sb.StartedAt,
		EndAt:      sb.EndAt,
		State:      state,
		Metadata:   sb.Metadata,
	}
}

// templateToDTO converts an adapter.Template to a dto.TemplateInfo (E2B wire format).
func templateToDTO(tmpl *adapter.Template) *dto.TemplateInfo {
	return &dto.TemplateInfo{
		TemplateID: tmpl.TemplateID,
		BuildID:    tmpl.BuildID,
		CPUCount:   tmpl.CPUCount,
		MemoryMB:   tmpl.MemoryMB,
		Public:     tmpl.Public,
		CreatedAt:  tmpl.CreatedAt,
	}
}

// generateEnvdToken generates a mock envd access token for sandbox connections.
func generateEnvdToken(sandboxID string) string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return fmt.Sprintf("envd_%s_%s", sandboxID, hex.EncodeToString(b))
}

// adapterFileInfosToDTO converts adapter.FileInfo slice to DTO FileEntry slice.
func adapterFileInfosToDTO(infos []adapter.FileInfo) []dto.FileEntry {
	entries := make([]dto.FileEntry, len(infos))
	for i, f := range infos {
		fileType := "file"
		if f.IsDir {
			fileType = "dir"
		}
		entries[i] = dto.FileEntry{
			Name:         f.Name,
			Type:         fileType,
			Size:         f.Size,
			LastModified: f.ModTime,
		}
	}
	return entries
}
