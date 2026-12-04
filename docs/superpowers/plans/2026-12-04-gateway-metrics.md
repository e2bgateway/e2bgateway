# Gateway metrics — Implementation Plan

**Spec**: [Gateway metrics design](../specs/2026-12-04-gateway-metrics-design.md)
**Issue**: #145

## Overview

Extend the existing Prometheus registry and Grafana dashboard with the first set of error, connection, traffic, and change metrics.

## Phase 1 — Regression coverage

Exercise actual body reads, streamed and interrupted responses, WebSocket lifecycle, envd failure paths, and health thresholds. Check results through the Prometheus scrape handler.

## Phase 2 — Instrumentation

Register four metric families. Connect their recorders to the HTTP middleware, code execution WebSocket handler, envd reverse proxy, and router health checker. Use the existing metric prefix and backend labels.

## Phase 3 — Dashboard and validation

Add the four panels to both dashboard copies. Validate Helm output and PromQL, then deploy a gateway using a real OpenSandbox backend. Confirm a successful WebSocket upgrade and disconnect, induce and clear a test-scoped upstream fault, and verify that envd calls succeed after recovery.

## Phase 4 — Documentation

Update the observability guide and `AGENTS.md` with metric definitions, scope, and aggregation behavior.

## Checklist

- [x] Regression tests and race detection
- [x] Helm and PromQL validation
- [x] Kubernetes smoke test with OpenSandbox and Prometheus
- [x] Observability guide and developer documentation
