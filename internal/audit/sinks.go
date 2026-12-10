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
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"time"

	"gopkg.in/natefinch/lumberjack.v2"

	publicaudit "github.com/e2bgateway/e2bgateway/pkg/audit"
)

// StdoutSink writes JSONL to an injected writer.
type StdoutSink struct {
	w  io.Writer
	mu sync.Mutex
}

func NewStdoutSink(w io.Writer) *StdoutSink { return &StdoutSink{w: w} }
func (s *StdoutSink) Write(ctx context.Context, events []publicaudit.Event) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	enc := json.NewEncoder(s.w)
	for _, event := range events {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := enc.Encode(event); err != nil {
			return err
		}
	}
	return nil
}
func (s *StdoutSink) Close(context.Context) error { return nil }

// FileSink writes size-rotated JSONL files using a single-process writer.
type FileSink struct{ writer *lumberjack.Logger }

func NewFileSink(path string, maxBytes int64, backups int) (*FileSink, error) {
	if path == "" || maxBytes < 1024*1024 || backups < 0 {
		return nil, fmt.Errorf("invalid audit file settings")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return nil, err
	}
	if err := f.Close(); err != nil {
		return nil, err
	}
	w := &lumberjack.Logger{Filename: path, MaxSize: int(maxBytes / (1024 * 1024)), MaxBackups: backups}
	// Probe local access during startup, without adding a synthetic event.
	if _, err := w.Write(nil); err != nil {
		_ = w.Close()
		return nil, err
	}
	return &FileSink{writer: w}, nil
}

func (s *FileSink) Write(ctx context.Context, events []publicaudit.Event) error {
	for _, event := range events {
		if err := ctx.Err(); err != nil {
			return err
		}
		data, err := json.Marshal(event)
		if err != nil {
			return err
		}
		if _, err := s.writer.Write(append(data, '\n')); err != nil {
			return err
		}
	}
	return nil
}
func (s *FileSink) Close(context.Context) error { return s.writer.Close() }

// WebhookSink posts batches, retrying only transient failures within ctx.
type WebhookSink struct {
	client     *http.Client
	url        string
	maxRetries int
}

func NewWebhookSink(endpoint string, timeout time.Duration) (*WebhookSink, error) {
	u, err := url.Parse(endpoint)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.Fragment != "" {
		return nil, fmt.Errorf("audit webhook requires an http(s) URL without credentials or fragment")
	}
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	return &WebhookSink{client: &http.Client{Timeout: timeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, url: endpoint, maxRetries: 3}, nil
}

func (s *WebhookSink) Write(ctx context.Context, events []publicaudit.Event) error {
	body := struct {
		SchemaVersion string              `json:"schema_version"`
		Events        []publicaudit.Event `json:"events"`
	}{"1", events}
	data, err := json.Marshal(body)
	if err != nil {
		return err
	}
	for attempt := 0; ; attempt++ {
		retry, err := s.send(ctx, data)
		if err == nil || !retry || attempt >= s.maxRetries {
			return err
		}
		timer := time.NewTimer(time.Duration(1<<attempt) * 100 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

func (s *WebhookSink) send(ctx context.Context, data []byte) (bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.url, bytes.NewReader(data))
	if err != nil {
		return false, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.client.Do(req)
	if err != nil {
		return true, fmt.Errorf("audit webhook transport failed")
	}
	defer resp.Body.Close()
	_, _ = io.CopyN(io.Discard, resp.Body, 4096)
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return false, nil
	}
	return resp.StatusCode == 429 || resp.StatusCode >= 500, fmt.Errorf("audit webhook returned status %d", resp.StatusCode)
}
func (s *WebhookSink) Close(context.Context) error { s.client.CloseIdleConnections(); return nil }
