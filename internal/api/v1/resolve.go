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

package v1

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/e2bgateway/e2bgateway/internal/adapter"
	"github.com/e2bgateway/e2bgateway/internal/audit"
	"github.com/e2bgateway/e2bgateway/internal/metrics"
	publicaudit "github.com/e2bgateway/e2bgateway/pkg/audit"
)

// resolveAdapterForSandbox finds the adapter that owns a specific sandbox.
// It first tries the sandbox→backend mapping for efficient lookup,
// then falls back to iterating all adapters if the mapping misses.
func resolveAdapterForSandbox(ctx context.Context, registry *adapter.Registry, sandboxID string) (adapter.SandboxAdapter, error) {
	var lookupErr error
	// First try: lookup from sandbox→backend mapping. A store error falls
	// through to the (slower) iterate-all-adapters fallback below.
	if registry.SandboxBackend() != nil {
		if backendName, ok, err := registry.SandboxBackend().Get(ctx, sandboxID); err != nil {
			lookupErr = fmt.Errorf("reading sandbox routing: %w", err)
		} else if ok {
			if a, ok := registry.Get(backendName); ok {
				audit.Annotate(ctx, func(e *publicaudit.Event) { e.Backend = a.Name() })
				metrics.SetBackend(ctx, a.Name())
				return a, nil
			}
		}
	}

	// Fallback: iterate all adapters (backward compatibility)
	for _, a := range registry.List() {
		_, err := a.GetSandbox(ctx, sandboxID)
		if err == nil {
			audit.Annotate(ctx, func(e *publicaudit.Event) { e.Backend = a.Name() })
			metrics.SetBackend(ctx, a.Name())
			return a, nil
		}
		if !isSandboxNotFound(err) {
			lookupErr = errors.Join(lookupErr, fmt.Errorf("probing backend %q: %w", a.Name(), err))
		}
	}

	if lookupErr != nil {
		return nil, lookupErr
	}
	return nil, sandboxNotFoundError{sandboxID: sandboxID}
}

type sandboxNotFoundError struct {
	sandboxID string
}

// runSandboxOperation preserves operation-based discovery when metadata is
// unavailable. A resolved owner is authoritative: its errors never fall through.
// During discovery only an explicit sandbox miss permits another attempt. Other
// errors may arrive after a side effect and must never trigger cross-backend retry.
func runSandboxOperation(ctx context.Context, registry *adapter.Registry, id string, operation func(adapter.SandboxAdapter) error) error {
	return runSandboxOperationWithMiss(ctx, registry, id, operation, isSandboxNotFound)
}

func runSandboxOperationWithMiss(ctx context.Context, registry *adapter.Registry, id string, operation func(adapter.SandboxAdapter) error, isMiss func(error) bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	a, err := resolveAdapterForSandbox(ctx, registry, id)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	if err == nil {
		return operation(a)
	}
	for _, candidate := range registry.List() {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := operation(candidate)
		if err == nil || !isMiss(err) {
			audit.Annotate(ctx, func(e *publicaudit.Event) { e.Backend = candidate.Name() })
			metrics.SetBackend(ctx, candidate.Name())
			return err
		}
	}
	return sandboxNotFoundError{sandboxID: id}
}

func isProcessOperationSandboxMiss(err error) bool {
	return errors.Is(err, adapter.ErrSandboxNotFound)
}

// listSandboxProcesses tries remaining candidates when ownership is unknown.
// Listing is read-only, so a candidate error does not prevent another lookup.
func listSandboxProcesses(ctx context.Context, registry *adapter.Registry, id string) ([]*adapter.ProcessInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	owner, err := resolveAdapterForSandbox(ctx, registry, id)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, ctxErr
	}
	if err == nil {
		return owner.ListProcesses(ctx, id)
	}

	var firstErr error
	var failedBackend string
	for _, candidate := range registry.List() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		procs, err := candidate.ListProcesses(ctx, id)
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		if err == nil {
			audit.Annotate(ctx, func(e *publicaudit.Event) { e.Backend = candidate.Name() })
			metrics.SetBackend(ctx, candidate.Name())
			return procs, nil
		}
		if firstErr == nil && !isProcessOperationSandboxMiss(err) {
			firstErr, failedBackend = err, candidate.Name()
		}
	}
	if firstErr != nil {
		audit.Annotate(ctx, func(e *publicaudit.Event) { e.Backend = failedBackend })
		metrics.SetBackend(ctx, failedBackend)
		return nil, firstErr
	}
	return nil, sandboxNotFoundError{sandboxID: id}
}

const (
	auditCreate  = "create"
	auditFailure = "failure"
)

func auditBackend(r *http.Request, name string) {
	audit.Annotate(r.Context(), func(e *publicaudit.Event) { e.Backend = name })
}

func (e sandboxNotFoundError) Error() string {
	return fmt.Sprintf("sandbox %q not found", e.sandboxID)
}

func (sandboxNotFoundError) HTTPStatusCode() int { return http.StatusNotFound }

func isSandboxNotFound(err error) bool {
	if _, ok := status.FromError(err); ok {
		return status.Code(err) == codes.NotFound
	}
	var statusErr httpStatusError
	if errors.As(err, &statusErr) {
		return statusErr.HTTPStatusCode() == http.StatusNotFound
	}
	// Older adapters report missing sandboxes as plain text errors.
	message := strings.ToLower(err.Error())
	return isNotFoundStatus(err) || (strings.HasPrefix(message, "sandbox ") && strings.HasSuffix(message, "not found"))
}
