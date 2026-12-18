# Latency-based routing — Implementation Plan

**Spec**: [Latency-based routing](../specs/2026-12-18-latency-routing-design.md)
**Issue**: #112 (Latency-based strategy only)

## Phase 1: Foundation

- Reproduce the missing routing behavior with a two-backend HTTP test and compare against weighted routing.
- Exercise cold start, expiry, health, failover, and existing explicit routes in router tests.

## Phase 2: Implementation

- Reuse weighted candidates and rotation for cold start; rank candidates by a bounded, per-router EWMA after warmup.
- Measure successful adapter creation latency in the sandbox create handler. Wire no external dependencies or new adapter methods.

## Phase 3: Integration

- Run the HTTP comparison and unit suite with race detection.
- Run formatting, lint, vet, OpenAPI route validation, and the Linux build. OpenAPI needs no edit because the wire contract is unchanged.

## Phase 4: Documentation

- Document the opt-in strategy and its tradeoffs in the example config, backend setup guide, Helm values, and AGENTS.md.
- Reference #112 without closing it; least-connections is a separate PR.
