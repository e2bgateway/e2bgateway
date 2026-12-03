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

package config

import (
	"bytes"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAuditValidation(t *testing.T) {
	for _, tt := range []struct {
		name   string
		change func(*AuditConfig)
	}{
		{"nan", func(c *AuditConfig) { c.SampleRate = math.NaN() }},
		{"negative sampling", func(c *AuditConfig) { c.SampleRate = -1 }},
		{"sampling above one", func(c *AuditConfig) { c.SampleRate = 2 }},
		{"large batch", func(c *AuditConfig) { c.BatchSize = 100 }},
		{"invalid file", func(c *AuditConfig) { c.Sinks = map[string]AuditSinkConfig{"file": {Enabled: true}} }},
		{"empty webhook", func(c *AuditConfig) { c.Sinks = map[string]AuditSinkConfig{"webhook": {Enabled: true}} }},
		{"webhook scheme", func(c *AuditConfig) {
			c.Sinks = map[string]AuditSinkConfig{"webhook": {Enabled: true, URL: "ftp://example.com"}}
		}},
		{"webhook host", func(c *AuditConfig) {
			c.Sinks = map[string]AuditSinkConfig{"webhook": {Enabled: true, URL: "https:///events"}}
		}},
		{"webhook timeout", func(c *AuditConfig) {
			c.Sinks = map[string]AuditSinkConfig{"webhook": {Enabled: true, URL: "https://example.com", Timeout: -1}}
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := AuditConfig{Enabled: true, SampleRate: 1, QueueSize: 10, BatchSize: 1, FlushInterval: 1, WriteTimeout: 1, ShutdownTimeout: 1}
			tt.change(&c)
			require.Error(t, c.validate())
		})
	}
}

func TestAuditLoadExplicitZeroAndLegacy(t *testing.T) {
	base := "server:\n  http:\n    address: '127.0.0.1:0'\nbackends:\n  - name: mock\n    type: mock\n    enabled: true\n"
	for _, tt := range []struct {
		name, extra string
		enabled     bool
		rate        float64
	}{
		{"legacy", "observability:\n  logging:\n    auditLog: true\n", true, 1},
		{"disabled", "observability:\n  logging:\n    auditLog: true\naudit:\n  enabled: false\n", false, 1},
		{"zero", "audit:\n  enabled: true\n  sampleRate: 0\n  sinks:\n    stdout:\n      enabled: false\n", true, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			require.NoError(t, os.WriteFile(path, []byte(base+tt.extra), 0o600))
			cfg, err := Load(path)
			require.NoError(t, err)
			require.Equal(t, tt.enabled, cfg.Audit.Enabled)
			require.Equal(t, tt.rate, cfg.Audit.SampleRate)
			if tt.name == "zero" {
				require.False(t, cfg.Audit.Sinks["stdout"].Enabled)
			}
		})
	}
}

func TestAuditEnvironment(t *testing.T) {
	t.Setenv("E2BGW_AUDIT_ENABLED", "true")
	t.Setenv("E2BGW_AUDIT_SAMPLERATE", "0")
	path := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte("backends:\n  - name: mock\n    type: mock\n    enabled: true\n"), 0o600))
	cfg, err := Load(path)
	require.NoError(t, err)
	require.True(t, cfg.Audit.Enabled)
	require.Zero(t, cfg.Audit.SampleRate)
}

func TestAuditLegacyOverrideWarning(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	path := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte("backends:\n  - name: mock\n    type: mock\n    enabled: true\nobservability:\n  logging:\n    auditLog: true\naudit:\n  enabled: false\n"), 0o600))
	_, err := Load(path)
	require.NoError(t, err)
	require.Contains(t, logs.String(), "legacy observability.logging.auditLog is overridden")
}
