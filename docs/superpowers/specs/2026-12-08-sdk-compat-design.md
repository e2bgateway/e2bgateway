# E2B SDK Compatibility CI

**Issue**: #117
**Date**: 2026-12-08
**Priority**: P1
**Approach**: Use official SDKs against the gateway with a mock adapter and a test-only envd fixture.

## Problem and goals

The static compatibility table has no connection to executable checks. Resolve two stable SDK versions per package, run both language tracks against the same gateway revision, and publish a matrix of observed results. Treat test failures and missing results as release blockers.

Scope excludes template builds and real runtime execution. Kind continues to test actual backend execution. The test exposes two compatibility fixes for the existing create handler: the `/v2/sandboxes` route and the `domain` response field.

## Architecture and API surface

A Go integration test starts the normal HTTP router on loopback. The mock adapter owns lifecycle and template state. A test-only envd endpoint serves fixed ConnectRPC and notebook responses and keeps fixture files in the mock adapter's memory. Official SDK calls exercise both the control plane and the authenticated data-plane proxy. Gateway-specific warm pools and code-stream WebSocket frames have direct protocol assertions. Capabilities with a confirmed gap are listed explicitly in the report.

## Configuration and security

The job resolves exact versions from PyPI and npm before installation. Versions and result identifiers are validated before use. The fixture uses a disposable API key, ephemeral ports, and a synthetic domain. Fixture code and commands are checked against fixed strings. No shell runs inside the fixture. Structured wire diagnostics include status and response field names. Captured Go test output can include mock response or frame content when an assertion fails. Pull requests and tag builds use read-only compatibility jobs.

## Observability and rollout

Each matrix job uploads case results, captured Go test output, and the resolved version audit. The report workflow writes a Markdown table to the run summary and uploads it as an artifact. Scheduled runs on the canonical repository publish the table and its version snapshot under `docs/` on a dedicated report branch. After the first publication establishes the baseline, the job emits Actions notices for version changes relative to the previous published snapshot. The release job waits for the same compatibility workflow used on pull requests.

## Testing strategy

Exercise real SDK construction, teardown, template deletion, host generation, command and file I/O, and notebook execution. Check gateway HTTP and WebSocket contracts with mock state. Rename `sandboxID` in an isolated test response and verify the SDK test fails, then verify the normal suite passes.

## Open questions

| Decision | Owner | Deadline |
|---|---|---|
| Add agent-sandbox and OpenSandbox to the version matrix after measuring Kind runtime | Maintainers | Before extending the matrix beyond mock |
