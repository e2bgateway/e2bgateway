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

package middleware

import (
	"crypto/sha256"
	"encoding/hex"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	chimiddleware "github.com/go-chi/chi/v5/middleware"

	"github.com/e2bgateway/e2bgateway/internal/audit"
	publicaudit "github.com/e2bgateway/e2bgateway/pkg/audit"
)

// AuditEvents wraps Recovery and authentication so rejected and aborted writes
// are included. Metadata is shared explicitly rather than mutating requests.
func AuditEvents(manager *audit.Manager, metricsPath string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		if manager == nil {
			return next
		}
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == healthzPath || r.URL.Path == readyzPath || r.URL.Path == versionzPath || r.URL.Path == metricsPath {
				next.ServeHTTP(w, r)
				return
			}
			start := time.Now()
			peer, ok := r.Context().Value(socketPeerKey{}).(string)
			if !ok {
				peer = r.RemoteAddr
			}
			ctx, record := audit.WithRecord(r.Context())
			r = r.WithContext(ctx)
			ww := &statusWriter{ResponseWriter: w, status: http.StatusOK}
			next.ServeHTTP(ww, r)
			e := record.Snapshot()
			classifyAudit(r, &e)
			classifyAuthFailure(&e, ww.status)
			if e.Action == "" {
				return
			}
			e.SchemaVersion, e.EventID, e.Timestamp = "1", audit.NewEventID(), start.UTC().Format(time.RFC3339Nano)
			e.RequestID, e.Method = bounded(chimiddleware.GetReqID(r.Context()), 256), bounded(r.Method, 32)
			// Route patterns exclude user-controlled file names and query strings.
			e.Path = bounded(chi.RouteContext(r.Context()).RoutePattern(), 1024)
			if strings.HasPrefix(r.URL.Path, "/filesystem.Filesystem/") || strings.HasPrefix(r.URL.Path, "/process.Process/") {
				e.Path = bounded(r.URL.Path, 128)
			}
			if e.Path == "" {
				e.Path = "unmatched"
			}
			e.Status, e.LatencyMS = ww.status, time.Since(start).Milliseconds()
			e.SourceIP = auditSourceIP(peer)
			e.UserAgent = bounded(r.UserAgent(), 512)
			e.ResourceID, e.Tenant, e.Backend = bounded(e.ResourceID, 256), bounded(e.Tenant, 256), bounded(e.Backend, 128)
			if e.APIKeyID != "" {
				sum := sha256.Sum256([]byte(e.APIKeyID))
				e.APIKeyID = hex.EncodeToString(sum[:8])
			}
			if e.Outcome == "" {
				e.Outcome = "success"
			}
			if ww.status >= 400 {
				e.Outcome = "failure"
			}
			if ww.aborted {
				e.Outcome = "aborted"
			}
			manager.Publish(e)
		})
	}
}

func bounded(s string, n int) string {
	if len(s) > n {
		return strings.ToValidUTF8(s[:n], "")
	}
	return strings.ToValidUTF8(s, "")
}

// Only retain normalized IP addresses, never arbitrary forwarded header text.
func auditSourceIP(remote string) string {
	if len(remote) > 128 {
		return ""
	}
	host, _, err := net.SplitHostPort(remote)
	if err != nil {
		return ""
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return ""
	}
	return addr.WithZone("").String()
}

const (
	auditSandboxes = "sandboxes"
	auditSandbox   = "sandbox"
	auditExec      = "exec"
	auditWrite     = "write"
)

func classifyAudit(r *http.Request, e *publicaudit.Event) {
	if e.ResourceID == "" {
		for _, name := range []string{"sandboxID", "templateID", "warmPoolID"} {
			if id := chi.URLParam(r, name); id != "" {
				e.ResourceID = id
				break
			}
		}
	}
	if classifyDataPlane(r, e) {
		return
	}
	classifyControlPlane(r, e)
}

func classifyDataPlane(r *http.Request, e *publicaudit.Event) bool {
	path := r.URL.Path
	if r.Header.Get("E2b-Sandbox-Id") != "" && (path == "/files" || path == "/execute") && r.Method == http.MethodPost {
		e.ResourceType = auditSandbox
		e.Action = auditWrite
		if path == "/execute" {
			e.Action = auditExec
		}
		return true
	}
	parts := auditPathParts(path)
	if len(parts) == 3 && parts[0] == auditSandboxes && parts[2] == "ws" {
		e.Action = auditExec
		e.ResourceType = auditSandbox
		return true
	}
	if strings.HasPrefix(path, "/filesystem.Filesystem/") || strings.HasPrefix(path, "/process.Process/") {
		method := path[strings.LastIndex(path, "/")+1:]
		switch method {
		case "Start", "SendInput", "SendSignal", "Update":
			e.Action = auditExec
		case "MakeDir", "Move", "Remove", "Write":
			e.Action = auditWrite
		default:
			return true
		}
		e.ResourceType = auditSandbox
		return true
	}
	return false
}

func classifyControlPlane(r *http.Request, e *publicaudit.Event) {
	parts := auditPathParts(r.URL.Path)
	if r.Method != http.MethodPost && r.Method != http.MethodPut && r.Method != http.MethodPatch && r.Method != http.MethodDelete {
		return
	}
	if r.Method == http.MethodPost && auditReadRoute(parts) {
		return
	}
	if e.ResourceType == "" {
		switch {
		case len(parts) > 0 && parts[0] == auditSandboxes:
			e.ResourceType = auditSandbox
		case len(parts) > 0 && parts[0] == "templates":
			e.ResourceType = "template"
		case len(parts) > 0 && parts[0] == "warm-pools":
			e.ResourceType = "warm_pool"
		default:
			e.ResourceType = "request"
		}
	}
	if e.Action != "" {
		return
	}
	e.Action = controlAction(r, e)
}

func controlAction(r *http.Request, e *publicaudit.Event) string {
	parts := auditPathParts(r.URL.Path)
	if len(parts) >= 3 && parts[0] == auditSandboxes {
		switch parts[2] {
		case "commands", "processes", "code", "execute":
			return auditExec
		case "files", "filesystem":
			return auditWrite
		case "envs":
			return "set_envs"
		case "snapshots":
			return "snapshot"
		case "pause", "resume":
			return parts[2]
		case "timeout":
			return "set_timeout"
		case "access-token":
			return "access_token"
		}
	}
	switch {
	case r.Method == http.MethodDelete:
		if e.ResourceType == auditSandbox {
			return "kill"
		}
		return "delete"
	case r.Method == http.MethodPost && len(parts) == 1:
		return "create"
	default:
		return "update"
	}
}

// Normalize only registered API prefixes; resource IDs remain opaque segments.
func auditPathParts(path string) []string {
	path = strings.TrimPrefix(path, "/api/v1/")
	path = strings.TrimPrefix(path, "/v2/")
	return strings.Split(strings.Trim(path, "/"), "/")
}

func auditReadRoute(parts []string) bool {
	return (len(parts) == 4 && parts[0] == auditSandboxes && (parts[2] == "files" || parts[2] == "filesystem") && parts[3] == "list") ||
		(len(parts) == 5 && parts[0] == "templates" && parts[2] == "builds" && parts[4] == "status")
}

func classifyAuthFailure(e *publicaudit.Event, status int) {
	if e.Action == "" && (status == http.StatusUnauthorized || status == http.StatusForbidden) {
		e.Action, e.ResourceType = "auth_failure", "request"
	}
}
