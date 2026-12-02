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
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRegistryErrors(t *testing.T) {
	r := NewRegistry()
	_, err := r.Create(context.Background(), "unknown", nil)
	require.Error(t, err)
	f := func(context.Context, map[string]any) (Sink, error) { return nil, nil }
	require.NoError(t, r.Register("test", f))
	require.Error(t, r.Register("test", f))
	require.Error(t, r.Register("", f))
	_, err = r.Create(context.Background(), "test", nil)
	require.Error(t, err)
}
