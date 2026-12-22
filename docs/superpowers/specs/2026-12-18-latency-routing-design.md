# Latency-based routing

**Issue**: #112 — Latency-based strategy only
**Date**: 2026-12-18
**Priority**: P2
**Approach**: Per-replica EWMA of sandbox creation latency

## 1. Problem Statement

Weighted round-robin apportions work without knowing which backend provisions sandboxes faster.

## 2. Design Goals

- Prefer the lowest smoothed creation latency among healthy, eligible backends.
- Discover latency at cold start and resample backends whose observations become stale.
- Preserve explicit routes, failover, and sandbox affinity. Non-goals: least-connections, cross-replica EWMA, request retries, and moving existing sandboxes.

## 3. Architecture

The create handler measures the successful `CreateSandbox` adapter call at the existing backend lifecycle telemetry site. This avoids mixing envd streaming latency or gateway overhead into the provisioning signal and does not depend on Prometheus scraping. Each router owns a lock-protected EWMA per backend with alpha 0.2. A sample expires after one minute. A create error classified as HTTP 5xx with an active request context invalidates the score immediately, because a backend can pass a health probe without being able to create a sandbox. HTTP 4xx and canceled or expired request contexts do not invalidate scores. The first observation after expiry or invalidation starts a fresh average. Until every eligible healthy backend has a fresh sample, use weighted round-robin over those candidates. Once warmed, choose the lowest EWMA and use round-robin to break exact ties. No adapter interface changes.

## 4. API Surface

No new routes or response fields. Existing sandbox requests use the stored sandbox-to-backend mapping.

## 5. Configuration

Opt in using `routing.strategy: latency-based`. Configured `weighted` rules provide the candidate pool; without those rules, consider all registered backends in name order. See the [routing guide](../../guides/backend-setup.md#latency-based).

## 6. Security Considerations

Samples use registered backend names and gateway-measured timings, not caller-provided timings or labels. Only the creation entry point can apply latency scores. WebSocket adapter selection and token validation keep their existing behavior, including when the sandbox-to-backend mapping is missing. The policy does not bypass explicit routes or alter authentication, session scoping, or affinity.

## 7. Observability

Use the existing per-backend HTTP request count and duration for `POST /sandboxes` to compare traffic and latency before and after enabling this strategy. Those metrics include HTTP overhead; the routing score uses adapter time only. No new metric labels.

## 8. Testing Strategy

Cover cold start, EWMA behavior, expiry, health, failover, explicit routes, non-create selection, and concurrent reads/writes. Verify that backend creation failures re-enable weighted rotation without retrying the failed request. Compare `weighted` and `latency-based` over HTTP with two delayed mock adapters.

## 9. Migration / Rollout

Defaults are unchanged. Enable on interchangeable backends, observe traffic for several sampling windows, and restore the prior strategy if the concentration of traffic is undesirable. Each replica learns separately after restart.

## 10. Open Questions

None required for this PR. Least-connections remains part of #112 and is out of scope for this change.
