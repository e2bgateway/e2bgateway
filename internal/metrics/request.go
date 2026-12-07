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
	"context"
	"net/http"
	"sync/atomic"
)

type backendContextKey struct{}

// TrackBackend gives the request middleware a slot for the backend selected by
// its handler. Requests with no single backend keep an empty backend label.
func TrackBackend(r *http.Request) (*http.Request, func() string) {
	var backend atomic.Pointer[string]
	return r.WithContext(context.WithValue(r.Context(), backendContextKey{}, &backend)), func() string {
		if name := backend.Load(); name != nil {
			return *name
		}
		return ""
	}
}

// SetBackend records an adapter name obtained from the registry. Callers must
// not use request parameters as metric label values.
func SetBackend(ctx context.Context, name string) {
	if backend, ok := ctx.Value(backendContextKey{}).(*atomic.Pointer[string]); ok {
		backend.Store(&name)
	}
}
