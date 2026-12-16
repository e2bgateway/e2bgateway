//go:build sdkcompat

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

package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"

	"github.com/e2bgateway/e2bgateway/internal/adapter"
	"github.com/e2bgateway/e2bgateway/internal/envd"
)

const compatFile = "/tmp/compat file.txt"

type compatAdapter struct {
	adapter.SandboxAdapter
	endpoint string
}

func (a *compatAdapter) GetEnvdEndpoint(ctx context.Context, sandboxID string) (string, string, error) {
	if _, err := a.GetSandbox(ctx, sandboxID); err != nil {
		return "", "", err
	}
	return a.endpoint, "", nil
}

// compatEnvd handles only the fixed inputs of the SDK tests. All state and
// access tokens belong to the mock adapter. Caller input never reaches a shell
// or the host filesystem.
func compatEnvd(a adapter.SandboxAdapter) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.Header.Get("E2b-Sandbox-Id")
		token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if ok, err := a.ValidateAccessToken(r.Context(), id, token); err != nil || !ok {
			http.Error(w, "missing fixture authorization", http.StatusUnauthorized)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
		switch r.Method + " " + r.URL.Path {
		case "POST /process.Process/Start":
			compatProcess(w, r)
		case "POST /execute":
			compatExecute(w, r)
		case "POST /files", "GET /files":
			compatFiles(w, r, a, id)
		default:
			http.NotFound(w, r)
		}
	}
}

func compatProcess(w http.ResponseWriter, r *http.Request) {
	var start struct {
		PTY *struct {
			Size struct {
				Rows int `json:"rows"`
				Cols int `json:"cols"`
			} `json:"size"`
		} `json:"pty"`
		Process struct {
			Args []string `json:"args"`
		} `json:"process"`
	}
	payload, err := io.ReadAll(r.Body)
	frame, frameErr := envd.DecodeEnvelope(bytes.NewReader(payload))
	if err != nil || frameErr != nil || frame.Flags != envd.EnvelopeFlagNone || json.Unmarshal(frame.Payload, &start) != nil {
		http.Error(w, "expected a JSON ConnectRPC request", http.StatusBadRequest)
		return
	}
	output := `{"event":{"data":{"stdout":"Y29tcGF0"}}}`
	if start.PTY != nil && start.PTY.Size.Rows == 24 && start.PTY.Size.Cols == 80 {
		output = `{"event":{"data":{"pty":"Y29tcGF0"}}}`
	} else if start.PTY != nil || !strings.Contains(strings.Join(start.Process.Args, " "), "printf compat") {
		http.Error(w, "unexpected fixture command", http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/connect+json")
	for _, event := range []string{
		`{"event":{"start":{"pid":1}}}`,
		output,
		`{"event":{"end":{"exitCode":0,"exited":true}}}`,
	} {
		frame, _ := envd.EncodeEnvelope(envd.EnvelopeFlagNone, json.RawMessage(event))
		_, _ = w.Write(frame)
	}
	trailer, _ := envd.EncodeEnvelope(envd.EnvelopeFlagEndStream, struct{}{})
	_, _ = w.Write(trailer)
}

func compatExecute(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Code string `json:"code"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Code != "print('compat')" {
		http.Error(w, "unexpected fixture code", http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/x-ndjson")
	_, _ = io.WriteString(w, "{\"type\":\"stdout\",\"text\":\"compat\\n\"}\n")
}

func compatFiles(w http.ResponseWriter, r *http.Request, a adapter.SandboxAdapter, id string) {
	if r.URL.Query().Get("path") != compatFile {
		http.Error(w, "unexpected fixture file", http.StatusBadRequest)
		return
	}
	if r.Method == http.MethodGet {
		content, err := a.ReadFile(r.Context(), id, compatFile)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(content.Content)
		return
	}
	multipart, err := r.MultipartReader()
	if err != nil {
		http.Error(w, "expected a multipart upload", http.StatusBadRequest)
		return
	}
	part, err := multipart.NextPart()
	if err != nil || part.FormName() != "file" {
		http.Error(w, "expected a file part", http.StatusBadRequest)
		return
	}
	content, err := io.ReadAll(part)
	if err != nil || a.WriteFile(r.Context(), id, &adapter.FileWriteRequest{Path: compatFile, Content: content}) != nil {
		http.Error(w, "fixture write failed", http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode([]map[string]string{{"path": compatFile, "type": "file", "name": "compat file.txt"}})
}
