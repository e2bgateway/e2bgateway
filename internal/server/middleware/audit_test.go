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
