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
	"sync"

	publicaudit "github.com/e2bgateway/e2bgateway/pkg/audit"
)

type contextKey struct{}

// Record shares audit metadata between outer middleware and routed handlers.
type Record struct {
	mu    sync.Mutex
	event publicaudit.Event
}

func WithRecord(ctx context.Context) (context.Context, *Record) {
	r := &Record{}
	return context.WithValue(ctx, contextKey{}, r), r
}

func Annotate(ctx context.Context, update func(*publicaudit.Event)) {
	if r, ok := ctx.Value(contextKey{}).(*Record); ok {
		r.mu.Lock()
		defer r.mu.Unlock()
		update(&r.event)
	}
}
func (r *Record) Snapshot() publicaudit.Event { r.mu.Lock(); defer r.mu.Unlock(); return r.event }
