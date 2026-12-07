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
