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
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/e2bgateway/e2bgateway/internal/config"
	publicaudit "github.com/e2bgateway/e2bgateway/pkg/audit"
)

type closeSink struct {
	recordingSink
	closed bool
}

func (s *closeSink) Close(context.Context) error { s.closed = true; return nil }

func TestFactory_CleansUpOnInitializationFailure(t *testing.T) {
	s := &closeSink{}
	r := publicaudit.NewRegistry()
	require.NoError(t, r.Register("a", func(context.Context, map[string]any) (publicaudit.Sink, error) { return s, nil }))
	require.NoError(t, r.Register("b", func(context.Context, map[string]any) (publicaudit.Sink, error) { return nil, errors.New("failed") }))
	_, err := NewFromConfig(config.AuditConfig{Enabled: true, WriteTimeout: time.Second, Sinks: map[string]config.AuditSinkConfig{"a": {Enabled: true}, "b": {Enabled: true}}}, nil, r)
	require.Error(t, err)
	require.True(t, s.closed)
}
