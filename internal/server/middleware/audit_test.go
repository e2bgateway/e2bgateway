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
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	chimiddleware "github.com/go-chi/chi/v5/middleware"
	"github.com/stretchr/testify/require"

	"github.com/e2bgateway/e2bgateway/internal/audit"
	publicaudit "github.com/e2bgateway/e2bgateway/pkg/audit"
)

type eventSink struct {
	mu     sync.Mutex
	events []publicaudit.Event
}

func (s *eventSink) Write(_ context.Context, e []publicaudit.Event) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, e...)
	return nil
}
func (*eventSink) Close(context.Context) error { return nil }

func TestAuditEvents_ReadRejectionsAndResourceNames(t *testing.T) {
	for _, tt := range []struct {
		method, path, action string
		status               int
	}{
		{"GET", "/sandboxes", "auth_failure", 401},
		{"POST", "/filesystem.Filesystem/Read", "auth_failure", 401},
		{"GET", "/sandboxes", "auth_failure", 403},
		{"GET", "/sandboxes", "", 200},
		{"POST", "/sandboxes/id/files/list", "", 200},
		{"POST", "/templates/base/builds/id/status", "", 200},
		{"DELETE", "/templates/base/tags/status", "delete", 401},
		{"DELETE", "/templates/list", "delete", 401},
		{"DELETE", "/templates/code", "delete", 401},
		{"DELETE", "/templates/files", "delete", 401},
		{"DELETE", "/templates/pause", "delete", 204},
		{"DELETE", "/sandboxes/files", "kill", 204},
		{"POST", "/api/v1/sandboxes/code/commands", "exec", 200},
		{"POST", "/v2/sandboxes/status/filesystem/mkdir", "write", 204},
	} {
		t.Run(tt.method+tt.path+http.StatusText(tt.status), func(t *testing.T) {
			sink := &eventSink{}
			m, err := audit.New(audit.Config{Enabled: true, SampleRate: 1}, map[string]publicaudit.Sink{"test": sink})
			require.NoError(t, err)
			r := chi.NewRouter()
			r.Use(AuditEvents(m, "/metrics"))
			r.HandleFunc("/*", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(tt.status) })
			r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(tt.method, tt.path, nil))
			require.NoError(t, m.Close(context.Background()))
			if tt.action == "" {
				require.Empty(t, sink.events)
				return
			}
			require.Len(t, sink.events, 1)
			require.Equal(t, tt.action, sink.events[0].Action)
		})
	}
}

func TestAuditEvents_ForwardedHeadersCannotOverridePeer(t *testing.T) {
	for _, header := range []string{"X-Forwarded-For", "X-Real-Ip"} {
		t.Run(header, func(t *testing.T) {
			sink := &eventSink{}
			m, err := audit.New(audit.Config{Enabled: true, SampleRate: 1}, map[string]publicaudit.Sink{"test": sink})
			require.NoError(t, err)
			r := chi.NewRouter()
			r.Use(RealIP, AuditEvents(m, "/metrics"))
			r.Post("/sandboxes", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(201) })
			req := httptest.NewRequest("POST", "/sandboxes", nil)
			req.RemoteAddr = "[2001:db8::2]:1234"
			req.Header.Set(header, "2001:db8::1")
			r.ServeHTTP(httptest.NewRecorder(), req)
			require.NoError(t, m.Close(context.Background()))
			require.Len(t, sink.events, 1)
			require.Equal(t, "2001:db8::2", sink.events[0].SourceIP)
		})
	}
}

func TestAuditEvents_InvalidForwardedSourceIP(t *testing.T) {
	for _, value := range []string{"not-an-ip", "1.2.3.4:5678", "[::1]", strings.Repeat("x", 1<<20)} {
		sink := &eventSink{}
		m, err := audit.New(audit.Config{Enabled: true, SampleRate: 1}, map[string]publicaudit.Sink{"test": sink})
		require.NoError(t, err)
		r := chi.NewRouter()
		r.Use(RealIP, AuditEvents(m, "/metrics"))
		r.Get("/sandboxes", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(401) })
		req := httptest.NewRequest("GET", "/sandboxes", nil)
		req.RemoteAddr = "192.0.2.2:1234"
		req.Header.Set("X-Forwarded-For", value)
		r.ServeHTTP(httptest.NewRecorder(), req)
		require.NoError(t, m.Close(context.Background()))
		require.Len(t, sink.events, 1)
		require.Equal(t, "192.0.2.2", sink.events[0].SourceIP)
	}
}

func TestAuditEvents_PeerAcrossMiddlewareOrdering(t *testing.T) {
	for _, order := range []string{"audit-first", "realip-first", "repeated-realip", "no-realip"} {
		t.Run(order, func(t *testing.T) {
			sink := &eventSink{}
			m, err := audit.New(audit.Config{Enabled: true, SampleRate: 1}, map[string]publicaudit.Sink{"test": sink})
			require.NoError(t, err)
			r := chi.NewRouter()
			switch order {
			case "audit-first":
				r.Use(AuditEvents(m, "/metrics"), RealIP)
			case "realip-first":
				r.Use(RealIP, AuditEvents(m, "/metrics"))
			case "repeated-realip":
				r.Use(RealIP, RealIP, AuditEvents(m, "/metrics"))
			default:
				r.Use(AuditEvents(m, "/metrics"))
			}
			r.Post("/sandboxes", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(201) })
			req := httptest.NewRequest("POST", "/sandboxes", nil)
			req.RemoteAddr = "192.0.2.2:1234"
			req.Header.Set("X-Forwarded-For", "198.51.100.1, 198.51.100.2")
			req.Header.Set("X-Real-Ip", "203.0.113.1")
			r.ServeHTTP(httptest.NewRecorder(), req)
			require.NoError(t, m.Close(context.Background()))
			require.Len(t, sink.events, 1)
			require.Equal(t, "192.0.2.2", sink.events[0].SourceIP)
		})
	}
}

func TestAuditSourceIP(t *testing.T) {
	for _, tc := range []struct{ remote, want string }{
		{"192.0.2.1:1234", "192.0.2.1"},
		{"[2001:0db8:0:0::1]:1234", "2001:db8::1"},
		{"[fe80::1%eth0]:1234", "fe80::1"},
		{"", ""},
		{"192.0.2.1", ""},
		{"invalid:1234", ""},
	} {
		t.Run(tc.remote, func(t *testing.T) {
			require.Equal(t, tc.want, auditSourceIP(tc.remote))
		})
	}
}

func TestAuditEvents_RecoveryAndRPCClassification(t *testing.T) {
	sink := &eventSink{}
	m, err := audit.New(audit.Config{Enabled: true, SampleRate: 1, QueueSize: 10, BatchSize: 1, ShutdownTimeout: time.Second}, map[string]publicaudit.Sink{"test": sink})
	require.NoError(t, err)
	r := chi.NewRouter()
	r.Use(chimiddleware.RequestID)
	r.Use(AuditEvents(m, "/custom-metrics"))
	r.Use(Recovery)
	r.Post("/sandboxes", func(http.ResponseWriter, *http.Request) { panic("sensitive-message") })
	r.Post("/filesystem.Filesystem/Read", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(200) })
	r.Post("/filesystem.Filesystem/Write", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(200) })
	r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("POST", "/sandboxes", nil))
	r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("POST", "/filesystem.Filesystem/Read", nil))
	r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("POST", "/filesystem.Filesystem/Write?path=secret", nil))
	require.NoError(t, m.Close(context.Background()))
	sink.mu.Lock()
	defer sink.mu.Unlock()
	require.Len(t, sink.events, 2)
	require.Equal(t, 500, sink.events[0].Status)
	require.Equal(t, "failure", sink.events[0].Outcome)
	require.Equal(t, "write", sink.events[1].Action)
	require.NotContains(t, sink.events[1].Path, "secret")
}
