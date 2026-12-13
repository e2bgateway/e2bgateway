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

package metrics

import (
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/e2bgateway/e2bgateway/internal/config"
)

func TestAuditMetrics(t *testing.T) {
	Init(config.MetricsConfig{Enabled: true, Prefix: "audit_test"}, Sources{})
	t.Cleanup(Reset)
	RecordAuditDrop("webhook", "queue_full", 2)
	ObserveAuditWrite("webhook", 3, true, time.Second)
	SetAuditDepth("webhook", 4)
	w := httptest.NewRecorder()
	Handler().ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
	require.Contains(t, w.Body.String(), `audit_test_audit_dropped_total{reason="queue_full",sink="webhook"} 2`)
	require.Contains(t, w.Body.String(), `audit_test_audit_queue_depth{sink="webhook"} 4`)
	Reset()
	RecordAuditDrop("webhook", "queue_full", 1)
	SetAuditDepth("webhook", 0)
}
