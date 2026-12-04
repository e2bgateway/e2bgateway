# Gateway error, connection, traffic, and health metrics

**Issue**: #145 — Add e2bgateway more metrics
**Date**: 2026-12-04
**Approach**: Instrument existing gateway request, WebSocket, and health-check paths.

## 1. Problem Statement

The dashboard reports request rates, latencies, and status codes. Operators also need to identify where an envd proxy request failed, see how many code execution WebSockets are open, measure HTTP payload volume, and see when a backend changes health state between scrapes.

## 2. Design Goals

- Distinguish gateway-side envd proxy failures by stage.
- Track concurrent gateway code execution WebSockets by backend.
- Measure HTTP body traffic by backend, route, and direction while preserving streaming behavior.
- Count routing health transitions after the configured thresholds are met.

### Non-goals

- Transport-layer byte accounting and WebSocket frame sizes.
- Per-tenant usage metering and configuration change auditing.

## 3. Architecture

The HTTP metrics middleware counts reads from the request body and bytes accepted by the response writer. It publishes those counts at handler completion using the backend and route already collected for HTTP metrics. The wrappers preserve body closing, response flushing, and connection upgrades.

The code execution handler starts tracking each WebSocket after a successful upgrade and decrements the gauge when the connection closes. The envd proxy increments a counter at gateway failure sites. The router records health transitions alongside the existing transition logs.

## 4. API Surface

The additions are exposed through the existing Prometheus scrape endpoint. See the [metric definitions](../../guides/observability.md#exported-prometheus-metrics).

## 5. Configuration

Use the existing `observability.metrics` settings and the [Helm monitoring options](../../guides/observability.md#install-the-monitoring-resources).

## 6. Security Considerations

Labels use configured backend names, route templates, and fixed direction, failure reason, or health state values. The recorders collect counts and byte lengths only. Limit scrape access with cluster network policy where appropriate.

## 7. Observability

Grafana shows envd failure rates, current WebSocket connections, HTTP bytes per second, and counts of backend transitions over the query window. The health counters and connection gauge start at zero for configured backends. Each replica reports its own health observations.

## 8. Testing Strategy

Cover partial request reads, flushed and interrupted responses, failed WebSocket upgrades and connection closure, envd proxy failure attribution, and health thresholds. Render Helm monitoring resources and check their queries. In Kubernetes, run a real OpenSandbox sandbox and inject a transient backend error through a test-only proxy to verify the four panels against scraped data.

## 9. Migration / Rollout

Deploy the gateway and dashboard together. Enable the ServiceMonitor and Grafana dashboard for the test release, select its scrape job, and check each panel during the smoke test.

## 10. Open Questions

The first iteration uses backend health transitions for change metrics. The issue maintainer can confirm the scope during PR review.
