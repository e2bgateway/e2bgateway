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

package audit

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	publicaudit "github.com/e2bgateway/e2bgateway/pkg/audit"
)

func TestStdoutSink_JSONEscaping(t *testing.T) {
	var b bytes.Buffer
	s := NewStdoutSink(&b)
	require.NoError(t, s.Write(context.Background(), []publicaudit.Event{{UserAgent: "line\n\"injection"}}))
	require.Equal(t, 1, strings.Count(b.String(), "\n"))
	var e publicaudit.Event
	require.NoError(t, json.Unmarshal(b.Bytes(), &e))
	require.Equal(t, "line\n\"injection", e.UserAgent)
}

func TestFileSink_Rotation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "目录 with spaces", "audit.jsonl")
	s, err := NewFileSink(path, 1024*1024, 2)
	require.NoError(t, err)
	events := []publicaudit.Event{{UserAgent: strings.Repeat("x", 600*1024)}}
	require.NoError(t, s.Write(context.Background(), events))
	require.NoError(t, s.Write(context.Background(), events))
	require.NoError(t, s.Close(context.Background()))
	files, err := filepath.Glob(filepath.Join(filepath.Dir(path), "*.jsonl"))
	require.NoError(t, err)
	require.Len(t, files, 2)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	var e publicaudit.Event
	require.NoError(t, json.Unmarshal(data, &e))
}

func TestWebhook_RetryAndPermanentFailure(t *testing.T) {
	for _, status := range []int{400, 503} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var calls atomic.Int32
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var batch struct {
					Events []publicaudit.Event `json:"events"`
				}
				require.NoError(t, json.NewDecoder(r.Body).Decode(&batch))
				require.Equal(t, "stable", batch.Events[0].EventID)
				n := calls.Add(1)
				if n == 1 {
					w.WriteHeader(status)
				} else {
					w.WriteHeader(204)
				}
			}))
			defer ts.Close()
			s, err := NewWebhookSink(ts.URL, time.Second)
			require.NoError(t, err)
			err = s.Write(context.Background(), []publicaudit.Event{{EventID: "stable"}})
			if status == 400 {
				require.Error(t, err)
				require.EqualValues(t, 1, calls.Load())
			} else {
				require.NoError(t, err)
				require.EqualValues(t, 2, calls.Load())
			}
		})
	}
}

func TestWebhook_RejectsInvalidURL(t *testing.T) {
	for _, endpoint := range []string{"file:///etc/passwd", "https://user:secret@example.com/events", ":invalid", "https://example.com/#fragment"} {
		_, err := NewWebhookSink(endpoint, time.Second)
		require.Error(t, err)
	}
}
