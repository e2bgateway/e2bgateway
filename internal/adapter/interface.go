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

package adapter

import (
	"context"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/e2bgateway/e2bgateway/internal/sessionstore"
)

// SandboxAdapter defines the contract for all sandbox backend implementations.
type SandboxAdapter interface {
	// Name returns the unique identifier for this adapter.
	Name() string

	// HealthCheck verifies connectivity and readiness of the backend.
	HealthCheck(ctx context.Context) error

	// --- Sandbox Lifecycle ---

	CreateSandbox(ctx context.Context, req *CreateSandboxRequest) (*Sandbox, error)
	ListSandboxes(ctx context.Context, opts ListOptions) ([]*Sandbox, error)
	GetSandbox(ctx context.Context, sandboxID string) (*Sandbox, error)
	KillSandbox(ctx context.Context, sandboxID string) error
	PauseSandbox(ctx context.Context, sandboxID string) error
	ResumeSandbox(ctx context.Context, sandboxID string) (*Sandbox, error)
	SetTimeout(ctx context.Context, sandboxID string, timeout time.Duration) error

	// --- Code Execution ---

	ExecuteCode(ctx context.Context, sandboxID string, req *CodeExecutionRequest) (*CodeExecutionResult, error)
	ExecuteCodeStream(ctx context.Context, sandboxID string, req *CodeExecutionRequest, stream CodeStream) error
	RunCommand(ctx context.Context, sandboxID string, req *CommandRequest) (*CommandResult, error)

	// --- Filesystem ---

	WriteFile(ctx context.Context, sandboxID string, req *FileWriteRequest) error
	ReadFile(ctx context.Context, sandboxID string, path string) (*FileContent, error)
	UploadFile(ctx context.Context, sandboxID string, req *FileUploadRequest) error
	DownloadFile(ctx context.Context, sandboxID string, path string) (io.ReadCloser, error)
	ListFiles(ctx context.Context, sandboxID string, path string) ([]FileInfo, error)
	MakeDir(ctx context.Context, sandboxID string, path string) error
	RemoveFile(ctx context.Context, sandboxID string, path string) error

	// --- Templates ---

	ListTemplates(ctx context.Context, opts ListOptions) ([]*Template, error)
	GetTemplate(ctx context.Context, templateID string) (*Template, error)
	CreateTemplate(ctx context.Context, req *CreateTemplateRequest) (*TemplateBuild, error)
	UpdateTemplate(ctx context.Context, templateID string, req *UpdateTemplateRequest) (*Template, error)
	DeleteTemplate(ctx context.Context, templateID string) error

	// --- Template Builds ---

	TriggerBuild(ctx context.Context, templateID string, req *BuildRequest) (*TemplateBuild, error)
	GetBuildStatus(ctx context.Context, templateID, buildID string) (*BuildStatus, error)

	// --- Template Aliases ---

	CreateAlias(ctx context.Context, templateID string, alias string) error
	DeleteAlias(ctx context.Context, templateID, alias string) error

	// --- Warm Pools ---

	ListWarmPools(ctx context.Context) ([]*WarmPool, error)
	CreateWarmPool(ctx context.Context, req *WarmPoolCreateRequest) (*WarmPool, error)
	GetWarmPool(ctx context.Context, warmPoolID string) (*WarmPool, error)
	DeleteWarmPool(ctx context.Context, warmPoolID string, opts *WarmPoolDeleteOptions) error
	UpdateWarmPoolSize(ctx context.Context, warmPoolID string, targetSize int) error

	// --- Processes ---

	ListProcesses(ctx context.Context, sandboxID string) ([]*ProcessInfo, error)
	KillProcess(ctx context.Context, sandboxID, processID string) error
	SendStdin(ctx context.Context, sandboxID, processID string, data string) error

	// --- Snapshots ---

	CreateSnapshot(ctx context.Context, sandboxID string, req *SnapshotRequest) (*Snapshot, error)
	ListSnapshots(ctx context.Context, sandboxID string) ([]*Snapshot, error)

	// --- Ports ---

	ListPorts(ctx context.Context, sandboxID string) ([]*PortInfo, error)
	GetPortURL(ctx context.Context, sandboxID string, port int) (string, error)

	// --- Access Token ---

	GetAccessToken(ctx context.Context, sandboxID string) (*AccessToken, error)

	// ValidateAccessToken verifies a previously issued access token.
	// Returns true if the token is valid and not expired for the given sandbox.
	ValidateAccessToken(ctx context.Context, sandboxID, token string) (bool, error)

	// --- Environment Variables ---

	SetEnvs(ctx context.Context, sandboxID string, envs map[string]string) error

	// --- Logs ---

	GetLogs(ctx context.Context, sandboxID string) ([]*LogEntry, error)

	// --- File Move ---

	MoveFile(ctx context.Context, sandboxID string, src, dst string) error

	// --- Template Tags ---

	CreateTag(ctx context.Context, templateID string, req *TagRequest) (*Tag, error)
	ListTags(ctx context.Context, templateID string) ([]*Tag, error)
	DeleteTag(ctx context.Context, templateID, tagName string) error

	// --- envd Data Plane ---

	// GetEnvdEndpoint returns the HTTP endpoint for the sandbox's envd daemon
	// and the access token the SDK must present.
	//
	// baseURL is the full URL envd is reachable at, e.g.
	// "http://10.244.0.7:49983" or "http://opensandbox:8090/sandboxes/{id}/proxy/49983".
	// The gateway's reverse proxy will forward SDK ConnectRPC requests here.
	GetEnvdEndpoint(ctx context.Context, sandboxID string) (baseURL string, accessToken string, err error)
}

// --- Domain Types ---

// Sandbox represents a running sandbox instance.
type Sandbox struct {
	SandboxID  string            `json:"sandboxID"`
	TemplateID string            `json:"templateID"`
	Alias      string            `json:"alias,omitempty"`
	StartedAt  time.Time         `json:"startedAt"`
	EndAt      time.Time         `json:"endAt"`
	Status     SandboxStatus     `json:"status"`
	Metadata   map[string]string `json:"metadata,omitempty"`
	ClientID   string            `json:"clientID,omitempty"`
	Backend    string            `json:"backend"`
}

// SandboxStatus represents the lifecycle state of a sandbox.
type SandboxStatus string

const (
	SandboxStatusRunning  SandboxStatus = "running"
	SandboxStatusPaused   SandboxStatus = "paused"
	SandboxStatusStopped  SandboxStatus = "stopped"
	SandboxStatusError    SandboxStatus = "error"
	SandboxStatusStarting SandboxStatus = "starting"
)

// Template represents a sandbox template/blueprint.
type Template struct {
	TemplateID  string            `json:"templateID"`
	Name        string            `json:"name"`
	Description string            `json:"description,omitempty"`
	CPUCount    int               `json:"cpuCount,omitempty"`
	MemoryMB    int               `json:"memoryMB,omitempty"`
	Public      bool              `json:"public,omitempty"`
	BuildID     string            `json:"buildID,omitempty"`
	Metadata    map[string]string `json:"metadata,omitempty"`
	CreatedAt   time.Time         `json:"createdAt"`

	// Synthetic marks a compatibility fallback for an ID the backend does not manage.
	Synthetic bool `json:"-"`
}

// --- Request/Response Types ---

// ErrSandboxNotFound marks a confirmed sandbox miss before an operation starts.
// Generic endpoint or process 404s do not satisfy this contract.
var ErrSandboxNotFound = sandboxNotFoundError{}

type sandboxNotFoundError struct{}

func (sandboxNotFoundError) Error() string       { return "sandbox not found" }
func (sandboxNotFoundError) HTTPStatusCode() int { return 404 }

// ErrProcessNotFound indicates that the sandbox exists but the process does not.
var ErrProcessNotFound = processNotFoundError{}

type processNotFoundError struct{}

func (processNotFoundError) Error() string       { return "process not found" }
func (processNotFoundError) HTTPStatusCode() int { return 404 }

// ErrUnsupported is returned by adapters for operations their backend cannot
// perform. It carries HTTP 501 so handlers mapping errors via the
// HTTPStatusCode contract respond with Not Implemented. Wrap it with %w and a
// backend-specific message so errors.Is keeps working.
var ErrUnsupported = unsupportedError{}

// unsupportedError preserves errors.Is identity and exposes the adapter HTTP
// status contract (501 Not Implemented).
type unsupportedError struct{}

func (unsupportedError) Error() string       { return "operation not supported by backend" }
func (unsupportedError) HTTPStatusCode() int { return 501 }

// ErrTemplateNotFound is returned by adapters when a template does not exist.
// It carries HTTP 404 so handlers can distinguish "no such template" from a
// real backend failure via the HTTPStatusCode contract (errors.As). Wrap it
// with %w and the template ID so errors.Is keeps working.
var ErrTemplateNotFound = templateNotFoundError{}

// templateNotFoundError preserves errors.Is identity and exposes the adapter
// HTTP status contract (404 Not Found).
type templateNotFoundError struct{}

func (templateNotFoundError) Error() string       { return "template not found" }
func (templateNotFoundError) HTTPStatusCode() int { return 404 }

// CreateSandboxRequest is the input for creating a new sandbox.
type CreateSandboxRequest struct {
	TemplateID string            `json:"templateID"`
	Timeout    int               `json:"timeout,omitempty"` // seconds
	Alias      string            `json:"alias,omitempty"`
	Envs       map[string]string `json:"envs,omitempty"`
	Metadata   map[string]string `json:"metadata,omitempty"`
}

// ListOptions provides filtering/pagination for list operations.
type ListOptions struct {
	Limit  int               `json:"limit,omitempty"`
	Offset int               `json:"offset,omitempty"`
	Labels map[string]string `json:"labels,omitempty"`
}

// CodeExecutionRequest is the input for code execution.
type CodeExecutionRequest struct {
	Code     string            `json:"code"`
	Language string            `json:"language,omitempty"` // python, javascript
	EnvVars  map[string]string `json:"envVars,omitempty"`
	Cwd      string            `json:"cwd,omitempty"`
}

// CodeExecutionResult is the output of code execution.
type CodeExecutionResult struct {
	Stdout   string        `json:"stdout"`
	Stderr   string        `json:"stderr"`
	ExitCode int           `json:"exitCode"`
	Duration time.Duration `json:"duration"`
	Error    string        `json:"error,omitempty"`
}

// CodeStream is the interface for streaming code execution output.
type CodeStream interface {
	Send(msg *StreamMessage) error
	Close() error
}

// StreamMessage represents a streaming output message.
type StreamMessage struct {
	Type string `json:"type"` // stdout, stderr, result, error
	Data any    `json:"data"`
}

// CommandRequest is the input for running a shell command.
type CommandRequest struct {
	Command string            `json:"command"`
	Args    []string          `json:"args,omitempty"`
	Cwd     string            `json:"cwd,omitempty"`
	EnvVars map[string]string `json:"envVars,omitempty"`
}

// CommandResult is the output of a command execution.
type CommandResult struct {
	Stdout   string `json:"stdout"`
	Stderr   string `json:"stderr"`
	ExitCode int    `json:"exitCode"`
	Error    string `json:"error,omitempty"`
}

// FileWriteRequest is the input for writing a file.
type FileWriteRequest struct {
	Path    string `json:"path"`
	Content []byte `json:"content"`
	Owner   string `json:"owner,omitempty"`
}

// FileContent represents file content read from a sandbox.
type FileContent struct {
	Path    string `json:"path"`
	Content []byte `json:"content"`
	Size    int64  `json:"size"`
}

// FileUploadRequest is the input for uploading a file.
type FileUploadRequest struct {
	Path   string        `json:"path"`
	Reader io.ReadCloser `json:"-"`
}

// FileInfo represents metadata about a file in a sandbox.
type FileInfo struct {
	Name    string    `json:"name"`
	Path    string    `json:"path"`
	Size    int64     `json:"size"`
	IsDir   bool      `json:"isDir"`
	ModTime time.Time `json:"modTime"`
}

// --- Template Build Types ---

// CreateTemplateRequest is the input for creating a new template.
type CreateTemplateRequest struct {
	Name       string `json:"name"`
	Dockerfile string `json:"dockerfile,omitempty"`
	StartCmd   string `json:"startCmd,omitempty"`
	CPUCount   int    `json:"cpuCount,omitempty"`
	MemoryMB   int    `json:"memoryMB,omitempty"`
}

// UpdateTemplateRequest is the input for updating an existing template.
// Only non-nil fields are applied (PATCH semantics).
type UpdateTemplateRequest struct {
	Name     *string `json:"name,omitempty"`
	Public   *bool   `json:"public,omitempty"`
	CPUCount *int    `json:"cpuCount,omitempty"`
	MemoryMB *int    `json:"memoryMB,omitempty"`
}

// Build status constants for TemplateBuild.Status.
const (
	BuildStatusBuilding = "building"
	BuildStatusReady    = "ready"
	BuildStatusError    = "error"
)

// TemplateBuild represents a template build in progress.
type TemplateBuild struct {
	TemplateID string `json:"templateID"`
	BuildID    string `json:"buildID"`
	Status     string `json:"status"` // BuildStatusBuilding, BuildStatusReady, or BuildStatusError
}

// BuildRequest is the input for triggering a template build.
type BuildRequest struct {
	Dockerfile string `json:"dockerfile,omitempty"`
	StartCmd   string `json:"startCmd,omitempty"`
}

// BuildStatus represents the status of a template build.
type BuildStatus struct {
	BuildID string `json:"buildID"`
	Status  string `json:"status"` // "building", "ready", "error"
	Logs    string `json:"logs,omitempty"`
	Error   string `json:"error,omitempty"`
}

// --- Warm Pool Types ---

// WarmPool represents a warm pool of pre-warmed sandbox instances.
type WarmPool struct {
	WarmPoolID  string    `json:"warmPoolID"`
	TemplateID  string    `json:"templateID"`
	TargetSize  int       `json:"targetSize"`
	CurrentSize int       `json:"currentSize"`
	Status      string    `json:"status"`
	CreatedAt   time.Time `json:"createdAt"`
}

// WarmPoolCreateRequest is the input for creating a warm pool.
type WarmPoolCreateRequest struct {
	TemplateID string `json:"templateID"`
	TargetSize int    `json:"targetSize"`
	WarmPoolID string `json:"warmPoolID,omitempty"`
}

// WarmPoolDeleteOptions controls DeleteWarmPool teardown semantics. A nil
// *WarmPoolDeleteOptions is equivalent to &WarmPoolDeleteOptions{} (graceful).
type WarmPoolDeleteOptions struct {
	// Force requests immediate teardown instead of graceful:
	//   - opensandbox: Shutdown(graceful=false) — does not wait for in-flight
	//     work — followed by the same idle-queue drain.
	//   - agentsandbox: cascade-delete the CRD (Background propagation) and
	//     directly delete the pool's unclaimed sandboxes instead of waiting
	//     for controller reclaim. Claimed sandboxes are never touched.
	//   - e2bcloud / mock: currently no behavioral difference.
	Force bool
}

// --- Process Types ---

// ProcessInfo represents a running process in a sandbox.
type ProcessInfo struct {
	ProcessID string    `json:"processID"`
	Command   string    `json:"command"`
	PID       int       `json:"pid"`
	Status    string    `json:"status"`
	StartedAt time.Time `json:"startedAt"`
}

// --- Snapshot Types ---

// SnapshotRequest is the input for creating a snapshot.
type SnapshotRequest struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

// Snapshot represents a sandbox snapshot.
type Snapshot struct {
	SnapshotID  string    `json:"snapshotID"`
	SandboxID   string    `json:"sandboxID"`
	Name        string    `json:"name"`
	Description string    `json:"description,omitempty"`
	CreatedAt   time.Time `json:"createdAt"`
	SizeMB      int       `json:"sizeMB,omitempty"`
}

// --- Port Types ---

// PortInfo represents an open port in a sandbox.
type PortInfo struct {
	Port  int  `json:"port"`
	Ready bool `json:"ready"`
}

// --- Access Token Types ---

// AccessToken represents a scoped access token for direct sandbox connections.
type AccessToken struct {
	Token     string    `json:"token"`
	ExpiresAt time.Time `json:"expiresAt"`
}

// --- Log Types ---

// LogEntry represents a single log entry from a sandbox.
type LogEntry struct {
	Timestamp time.Time `json:"timestamp"`
	Message   string    `json:"message"`
	Level     string    `json:"level,omitempty"`
	Source    string    `json:"source,omitempty"`
}

// --- Tag Types ---

// TagRequest is the input for creating a template tag.
type TagRequest struct {
	Name    string `json:"name"`
	BuildID string `json:"buildID,omitempty"`
}

// Tag represents a template tag.
type Tag struct {
	Name       string    `json:"name"`
	TemplateID string    `json:"templateID"`
	BuildID    string    `json:"buildID"`
	CreatedAt  time.Time `json:"createdAt"`
}

// --- Registry ---

// Registry manages the lifecycle and selection of backend adapters.
type Registry struct {
	adapters       map[string]SandboxAdapter
	mu             sync.RWMutex
	sandboxBackend *SandboxBackendMap // Maps sandbox IDs to their owning backend adapter names
}

// SandboxBackendMap maps sandbox IDs to their owning backend adapter names.
// It is populated by adapters when they create/get sandboxes and is used for
// routing in handlers and the envd proxy. Entries live in the shared session
// store so every replica (and every restart, with redis) sees the same map.
type SandboxBackendMap struct {
	store      sessionstore.Store
	routingTTL time.Duration
}

// routingKey is the logical session-store key for a sandbox's backend name.
func routingKey(sandboxID string) string { return "routing:" + sandboxID }

// NewSandboxBackendMap creates a store-backed sandbox-to-backend mapping.
func NewSandboxBackendMap(store sessionstore.Store, routingTTL time.Duration) *SandboxBackendMap {
	return &SandboxBackendMap{store: store, routingTTL: routingTTL}
}

// Set registers a sandbox ID with its owning backend adapter name.
// Fail-closed: callers on create paths must propagate the error — a sandbox
// whose routing entry cannot be recorded would be unreachable on other
// replicas.
func (m *SandboxBackendMap) Set(ctx context.Context, sandboxID, backendName string) error {
	return m.store.Set(ctx, routingKey(sandboxID), backendName, m.routingTTL)
}

// Get retrieves the backend adapter name for a sandbox ID, refreshing the
// entry's TTL so actively-used sandboxes never expire from the map.
func (m *SandboxBackendMap) Get(ctx context.Context, sandboxID string) (string, bool, error) {
	name, ok, err := m.store.Get(ctx, routingKey(sandboxID))
	if err != nil || !ok {
		return "", false, err
	}
	// Refresh the expiry WITHOUT rewriting the value: a read path must not
	// clobber a concurrent Set (re-register) or resurrect a concurrent
	// Delete (kill). A failed refresh is not fatal — the entry is still
	// valid; the refresh also must not fail with the caller's request, so a
	// canceled ctx degrades to a skipped refresh rather than an error.
	_ = m.store.Touch(context.WithoutCancel(ctx), routingKey(sandboxID), m.routingTTL)
	return name, true, nil
}

// Delete removes a sandbox ID from the mapping (kill paths). Errors are
// returned for logging; the entry expires via TTL regardless.
func (m *SandboxBackendMap) Delete(ctx context.Context, sandboxID string) error {
	return m.store.Delete(ctx, routingKey(sandboxID))
}

// Size returns the number of tracked sandboxes (best effort on store errors).
func (m *SandboxBackendMap) Size() int {
	n := 0
	_ = m.store.Scan(context.Background(), "routing:", func(_, _ string) { n++ })
	return n
}

// CountByBackend returns the number of tracked sandboxes per backend name
// (best effort; consumed by metrics at scrape frequency).
func (m *SandboxBackendMap) CountByBackend() map[string]int {
	counts := make(map[string]int)
	_ = m.store.Scan(context.Background(), "routing:", func(_, backend string) { counts[backend]++ })
	return counts
}

// NewRegistry creates a new adapter registry whose sandbox→backend map is
// backed by the shared session store.
func NewRegistry(store sessionstore.Store, routingTTL time.Duration) *Registry {
	return &Registry{
		adapters:       make(map[string]SandboxAdapter),
		sandboxBackend: NewSandboxBackendMap(store, routingTTL),
	}
}

// SandboxBackend returns the sandbox-to-backend mapping.
func (r *Registry) SandboxBackend() *SandboxBackendMap {
	return r.sandboxBackend
}

// Register adds an adapter to the registry.
func (r *Registry) Register(a SandboxAdapter) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	name := a.Name()
	if _, exists := r.adapters[name]; exists {
		return fmt.Errorf("adapter %q already registered", name)
	}
	r.adapters[name] = a
	return nil
}

// Get retrieves an adapter by name.
func (r *Registry) Get(name string) (SandboxAdapter, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	a, ok := r.adapters[name]
	return a, ok
}

// List returns all registered adapters.
func (r *Registry) List() []SandboxAdapter {
	r.mu.RLock()
	defer r.mu.RUnlock()
	result := make([]SandboxAdapter, 0, len(r.adapters))
	for _, a := range r.adapters {
		result = append(result, a)
	}
	return result
}

// HealthCheckAll checks health of all registered adapters.
func (r *Registry) HealthCheckAll(ctx context.Context) map[string]error {
	r.mu.RLock()
	defer r.mu.RUnlock()
	results := make(map[string]error, len(r.adapters))
	for name, a := range r.adapters {
		results[name] = a.HealthCheck(ctx)
	}
	return results
}
