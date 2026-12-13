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

// Package audit contains the public contract for audit event extensions.
package audit

import "context"

// Event is the versioned, redacted audit record emitted by the gateway.
type Event struct {
	SchemaVersion string `json:"schema_version"`
	EventID       string `json:"event_id"`
	Timestamp     string `json:"timestamp"`
	RequestID     string `json:"request_id,omitempty"`
	Tenant        string `json:"tenant,omitempty"`
	APIKeyID      string `json:"api_key_id,omitempty"`
	Method        string `json:"method"`
	Path          string `json:"path"`
	ResourceType  string `json:"resource_type,omitempty"`
	ResourceID    string `json:"resource_id,omitempty"`
	Action        string `json:"action,omitempty"`
	Backend       string `json:"backend,omitempty"`
	Status        int    `json:"status"`
	LatencyMS     int64  `json:"latency_ms"`
	SourceIP      string `json:"source_ip,omitempty"`
	UserAgent     string `json:"user_agent,omitempty"`
	Outcome       string `json:"outcome"`
}

// Sink receives batches of audit events. Implementations must not mutate events.
type Sink interface {
	Write(context.Context, []Event) error
	Close(context.Context) error
}
