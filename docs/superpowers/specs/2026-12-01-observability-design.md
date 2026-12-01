# Gateway observability deployment

**Issue**: #107
**Date**: 2026-12-01
**Priority**: P2
**Approach**: Opt-in Helm monitoring resources and gateway-level OpenTelemetry instrumentation

## 1. Problem Statement

The gateway exposes Prometheus metrics and configures an OTLP exporter. Operators need a dashboard, alerts, and setup instructions. Requests also need spans that connect the HTTP listener to the sandbox adapter and envd proxy.

## 2. Design Goals

- Let operators enable a Grafana dashboard, a ServiceMonitor, and a PrometheusRule for their gateway release.
- Attribute HTTP metrics to the selected backend and show sandbox creation and envd proxy calls as child spans of the gateway request.
- Document every exported gateway metric and the response to each bundled alert.

### Non-goals

- Per-tenant usage panels are deferred until the metering data in #115 is available.
- Prometheus Operator, Grafana, and the OTLP receiver remain operator-managed dependencies.
- Tracing inside sandbox runtimes is outside this change. The gateway records its own operations and propagates trace context to envd.

## 3. Architecture

The gateway exports Prometheus metrics for scraping by the release's ServiceMonitor. Grafana discovers the dashboard ConfigMap through its sidecar, and Prometheus evaluates alerts scoped to the release's Service. The chart renders dashboard and alert queries with the configured metric prefix.

When OTel is enabled, the gateway starts an HTTP server span and records sandbox creation and the envd proxy transport as child operations. The transport propagates W3C trace context to envd. The server span covers the full streamed response, while the client span ends at response headers. Existing adapter interfaces serve these operations.

## 4. API Surface

The HTTP API retains its existing routes, statuses, and schemas. Prometheus continues to scrape the existing `/metrics` endpoint on the main HTTP listener.

## 5. Configuration

The `monitoring.serviceMonitor.enabled`, `monitoring.prometheusRule.enabled`, and `monitoring.dashboard.enabled` flags default to `false`. Operators configure discovery labels to match their monitoring stack. The chart uses `config.observability.metrics` to configure scrape and query settings, and traces use the existing `observability.otel` gateway configuration. See the [Helm setup](../../guides/observability.md#install-the-monitoring-resources) and [trace setup](../../guides/observability.md#trace-a-sandbox-request).

## 6. Security Considerations

Use network or ingress controls to restrict access to `/metrics`, which is exempt from gateway authentication and rate limiting. Telemetry uses configured backend names and route templates. Span attributes exclude tokens, bodies, and raw URLs. The traced envd transport propagates trace context without baggage.

## 7. Observability

HTTP request counts and duration histograms carry a `backend` label. Requests without an attributed backend use an empty label. A dedicated counter tracks rate-limit rejections issued by the gateway. For Redis session stores, a bounded `PING` on scrape reports reachability during idle periods. The [metric table](../../guides/observability.md#exported-prometheus-metrics) defines the exported series, and the [alert guide](../../guides/observability.md#alerts) documents thresholds and troubleshooting.

## 8. Testing Strategy

Use server-level tests for backend labels and span parenting, a loopback envd upstream to check propagation, and miniredis for the online, offline, and recovery sequence. Run the [Helm and promtool checks](../../guides/observability.md#validate-the-monitoring-resources-locally) for rendered resources and alert evaluation. Confirm Grafana loads live mock-gateway metrics and Jaeger receives both spans for sandbox creation.

## 9. Migration / Rollout

Enable the monitoring resources in a test release and verify discovery before rolling them out. Existing HTTP metric names are preserved. Queries that expect a single series across backends should aggregate over the new `backend` label.

## 10. Open Questions

| Question | Owner | Deadline |
| --- | --- | --- |
| Do the documented discovery settings let Prometheus Operator select the ServiceMonitor and PrometheusRule and Grafana load the dashboard in the target cluster? | PR author and test cluster operator | Before marking #107's Helm integration acceptance complete |
| Which usage series and label set should the per-tenant dashboard use once metering is available? | Usage metering contributors (#115) | Before adding per-tenant panels |
