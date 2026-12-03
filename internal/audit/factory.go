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
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"slices"
	"time"

	"github.com/e2bgateway/e2bgateway/internal/config"
	publicaudit "github.com/e2bgateway/e2bgateway/pkg/audit"
)

// NewFromConfig constructs registered sinks, cleaning up partial initialization.
func NewFromConfig(cfg config.AuditConfig, stdout io.Writer, registries ...*publicaudit.Registry) (*Manager, error) {
	if !cfg.Enabled {
		return New(Config{}, nil)
	}
	if stdout == nil {
		stdout = os.Stdout
	}
	registry := publicaudit.NewRegistry()
	_ = registry.Register("stdout", func(context.Context, map[string]any) (publicaudit.Sink, error) { return NewStdoutSink(stdout), nil })
	_ = registry.Register("file", func(_ context.Context, opts map[string]any) (publicaudit.Sink, error) {
		c := cfg.Sinks["file"]
		return NewFileSink(c.Path, c.MaxSizeMB*1024*1024, c.MaxBackups)
	})
	_ = registry.Register("webhook", func(_ context.Context, opts map[string]any) (publicaudit.Sink, error) {
		c := cfg.Sinks["webhook"]
		s, err := NewWebhookSink(c.URL, c.Timeout)
		if err == nil {
			s.maxRetries = c.MaxRetries
		}
		return s, err
	})
	sinks := make(map[string]publicaudit.Sink)
	cleanup := func() {
		for _, sink := range sinks {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			_ = sink.Close(ctx)
			cancel()
		}
	}
	names := make([]string, 0, len(cfg.Sinks))
	for name := range cfg.Sinks {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		c := cfg.Sinks[name]
		if !c.Enabled {
			continue
		}
		r := registry
		if len(registries) > 0 && registries[0] != nil && registries[0].Has(name) {
			r = registries[0]
		}
		ctx, cancel := context.WithTimeout(context.Background(), cfg.WriteTimeout)
		sink, err := r.Create(ctx, name, c.Options)
		cancel()
		if err != nil {
			cleanup()
			return nil, fmt.Errorf("initializing audit sink %s: %w", name, err)
		}
		sinks[name] = sink
	}
	if len(sinks) == 0 {
		slog.Warn("audit enabled with no enabled sinks")
	}
	m, err := New(Config{Enabled: true, QueueSize: cfg.QueueSize, BatchSize: cfg.BatchSize, FlushInterval: cfg.FlushInterval, WriteTimeout: cfg.WriteTimeout, ShutdownTimeout: cfg.ShutdownTimeout, SampleRate: cfg.SampleRate}, sinks)
	if err != nil {
		cleanup()
	}
	return m, err
}
