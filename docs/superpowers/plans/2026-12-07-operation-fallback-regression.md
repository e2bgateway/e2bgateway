# Operation fallback regression and prevention

## Root cause

Commit `18507d2` restored execution when routing or sandbox metadata was
unavailable, but reused read-only discovery behavior for commands, code, and file
writes. It accumulated operation errors and tried another backend. A timeout or
lost response does not prove that an operation had no effect. Cross-backend retry
could therefore execute a request more than once. Attribution was also written
only on success, leaving failed fallback attempts without a backend.

The tests checked HTTP errors and successful attribution, but did not assert the
number of side-effecting attempts across multiple backends after an uncertain
failure. Single-backend failure tests could not expose cross-backend retries.
The review focused on restoring availability rather than on the changed retry
contract. Race detection, lint, and smoke tests cannot establish that contract.

## Required behavior

- A resolved owner remains authoritative, including when its operation fails.
- During operation-based discovery, continue only after an explicit sandbox
  miss. Stop immediately on success or another error, preserving that error and
  attributing the attempt to its backend in audit and request metrics.
- A dependency/file error containing `not found` is not a sandbox miss. Legacy
  text matching requires a message beginning with `sandbox ` and ending with
  `not found`; existing structured status handling remains supported.
- If every candidate reports a sandbox miss, return 404 without attribution.
- Cancellation before the next attempt prevents that attempt.

## Regression evidence

Before changing production code, the new tests failed because uncertain failures
called two adapters, dependency errors became 404, and single-backend operation
failures lost attribution. After the fix, all four HTTP entry points cover:

- Deadline exceeded and response lost after an operation: one attempt total.
- A dependency-not-found error: no discovery retry or synthetic sandbox 404.
- Failure attribution in audit and metrics, regardless of registry iteration order.
- Explicit miss followed by success; all candidates missing.
- Cancellation before an operation and after a miss.

Existing tests retain routing-store outage, unavailable metadata, mapped-owner
errors, and execution-result failure outcomes. Full repository race tests, vet,
lint (zero issues), Linux amd64 build, and the local audit smoke suite passed.
The server test suite includes the OpenAPI drift and contract checks. A live
multi-backend infrastructure outage was not exercised in this local validation.

## Review rule for future changes

Before changing fallback or retry behavior, identify whether each call is a
read-only probe or can cause a side effect. Define what an error proves about
completion. For uncertain completion, do not retry without an explicit
idempotency guarantee. Tests must assert attempted backends and side-effect
counts, not just HTTP status, and verify attribution for both success and failure.
Review the shared error classifier and every caller when changing error semantics.
Complete local verification and inspect the final diff before pushing a batch of
fixes for external review; external review is supplementary verification.

## Follow-up: SDK error compatibility and test context

Review of `6c5557e` exposed two additional gaps. Tightening text classification
without tracing the real OpenSandbox SDK error chain caused endpoint-discovery
404s to become 500s. The SDK APIError exposes StatusCode but does not implement
the gateway HTTPStatusCode interface. Separately, the cancellation fixture derived
its context from the test instead of the request, losing chi route parameters;
adapters ignored the sandbox ID, so those tests passed with an empty ID.

The adapter now normalizes only SDK 404s from pre-operation endpoint discovery
into a wrapped sandbox-miss error with HTTPStatusCode, preserving the original
error chain. SDK 403/502 failures are unchanged; execution errors are not globally
reclassified. Tests cover signed/unsigned endpoint errors and verify an empty
client cache. HTTP-handler tests use the real SDK against a local HTTP server,
covering all four entry points and both endpoint modes, and verify 404 with no
backend attribution. Cancellation contexts now derive from the routed request;
the fake records IDs and asserts that each attempted operation receives `id`.

Both defects were reproduced with failing tests before the fixes. Full repository
race tests (one package at a time after a parallel run was interrupted), vet,
lint, Linux build, and audit smoke passed. Future classifier changes must include
real SDK error values or the SDK HTTP path, not only hand-written plain errors.
Request fixtures must verify forwarded identifiers as well as response status.
