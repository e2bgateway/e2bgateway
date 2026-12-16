# E2B SDK Compatibility CI Implementation Plan

**Spec**: [SDK compatibility CI](../specs/2026-12-08-sdk-compat-design.md)
**Issue**: #117

## Overview

Run pinned official SDK clients against the gateway HTTP router with repeatable mock responses. Produce the same report on PR, scheduled, manual, and release runs.

## Foundation

- Add separate Python and JavaScript client cases and a Go fixture behind the `sdkcompat` build tag.
- Exercise a renamed response field as a negative test before validating the ordinary path.

## Implementation

- Resolve two stable versions per registry package and validate exact installation per matrix slot.
- Export case results and expected versus actual response field names, then aggregate complete and incomplete runs.

## Integration

- Run the reusable workflow on PRs, weekly and on demand. Gate publishing from `release.yml` on it.
- Upload per-job diagnostics and publish the scheduled Markdown report and version snapshot to the report branch. Emit Actions notices for changes since the previous publication.

## Documentation

- Link the generated report from design Appendix A and document local reproduction and known gaps in `AGENTS.md` and the SDK compatibility guide.
- Run the four SDK slots, mutation check, workflow validation, and Go tests with the race detector.
