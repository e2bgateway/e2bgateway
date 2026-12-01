# Gateway observability deployment

**Issue** #107
**Date** 2026-12-01
**Priority** P2

## Problem and goals

The gateway exposes Prometheus metrics and configures an OTLP exporter. Operators need a dashboard, alerts, and setup instructions. Requests also need spans that connect the HTTP listener to the sandbox adapter and envd proxy.

## Metrics and tracing

HTTP request counts and duration histograms carry a `backend` label populated when the handler selects a registered backend. Keep the existing route templates and use an empty label for requests without an attributed backend. Count local rate-limit rejections independently of upstream responses. For a Redis session store, a bounded PING on scrape reports reachability even during idle periods.

With OTel enabled, extract the incoming W3C trace context and record an HTTP server span. Trace the sandbox creation adapter call and the envd proxy transport as child operations. The transport forwards W3C trace context from the client span. The server span covers the full streamed response, while the client span ends at response headers.

The instrumentation uses configured backend names and route templates. Span attributes exclude tokens, bodies, and raw URLs. The traced proxy excludes baggage. The HTTP API and adapter interfaces require no changes.

## Deployment and rollout

The Helm chart installs the ServiceMonitor, PrometheusRule, and dashboard ConfigMap through three opt-in switches, with configurable discovery labels. The chart scopes alerts to the release's Service and uses the gateway's configured metrics prefix. Operators provide Prometheus Operator, a Grafana dashboard sidecar, and an OTLP receiver. See the [observability guide](../../guides/observability.md) for settings and alert thresholds.

Existing PromQL still resolves the HTTP metrics by name. Consumers that expect one series across all backends should aggregate the additional label. Per-tenant usage depends on #115.

## Verification

Use server-level tests for backend labels and span parenting, a loopback envd upstream to check propagation, and miniredis for the online, offline, and recovery sequence. Validate the rendered chart and the firing and healthy states of the alert rules with Helm and promtool. Confirm that Grafana loads the dashboard with live mock-gateway metrics and Jaeger receives both spans for sandbox creation. Verify Operator and sidecar selectors in the target cluster.
