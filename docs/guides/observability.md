# Gateway observability

E2BGateway serves Prometheus metrics on its main HTTP listener at `/metrics` and exports OpenTelemetry traces over OTLP/gRPC when enabled.

## Install the monitoring resources

Install Prometheus Operator and Grafana with its dashboard sidecar in your cluster. Configure their selectors to discover resources in the gateway namespace. For example, if the Prometheus installation selects resources labeled `release: monitoring`, use the following Helm values.

```yaml
monitoring:
  serviceMonitor:
    enabled: true
    interval: 30s
    labels:
      release: monitoring
  prometheusRule:
    enabled: true
    labels:
      release: monitoring
  dashboard:
    enabled: true
    labels:
      grafana_dashboard: "1"
```

```bash
helm upgrade --install e2bgateway ./deploy/helm/e2bgateway \
  --namespace e2bgateway --create-namespace -f monitoring-values.yaml
```

The ServiceMonitor selects the release's Service and scrapes its `http` port. Keep `config.observability.metrics.path` at `/metrics` for the built-in authentication and rate-limit exemptions. Restrict access to the metrics endpoint at the network or ingress layer.

Verify the gateway target is **UP** in Prometheus. Open the **E2BGateway (namespace/release)** dashboard in Grafana, choose the Prometheus data source, and select the gateway scrape job. Send sandbox requests and wait for two or more scrapes so rate and latency panels have enough samples. envd and Warm Pool panels populate when their respective paths get traffic. The Warm Pool routing hit ratio excludes requests that intentionally bypass the pool. Agent Sandbox counts a hit when the template matches an explicit warm pool route, before sandbox creation. OpenSandbox counts a hit when the pool returns a sandbox ID.

![E2BGateway Grafana dashboard with traffic from the mock backend](images/e2bgateway-grafana.png)

For a non-Helm deployment, import [the dashboard JSON](../../deploy/grafana/e2bgateway.json) into Grafana and configure a Prometheus target on the gateway's HTTP port. The standalone dashboard uses the `e2bgw` prefix. The Helm chart adjusts the dashboard and alert queries to match `config.observability.metrics.prefix`.

## Exported Prometheus metrics

The metric names in this table omit the `e2bgw_` prefix. Histograms also expose `_bucket`, `_count`, and `_sum` series. HTTP routes use route templates. Sandbox creation, sandbox requests that resolve their owner, and envd proxy requests record the selected backend. Requests without an attributed backend have an empty `backend` label.

| Metric | Type | Labels | Meaning |
|---|---|---|---|
| `http_requests_total` | Counter | `backend`, `route`, `method`, `status` | Completed gateway HTTP requests. |
| `http_request_duration_seconds` | Histogram | `backend`, `route`, `method` | Gateway HTTP request duration. |
| `http_body_bytes_total` | Counter | `backend`, `route`, `direction` | HTTP body bytes read by the handler (`request`) or accepted by the response writer (`response`), recorded at handler completion. |
| `websocket_active_connections` | Gauge | `backend` | Active gateway code execution WebSocket connections after a successful upgrade. |
| `sandbox_lifecycle_total` | Counter | `backend`, `operation`, `result` | Sandbox create, delete, pause and resume outcomes. |
| `sandbox_active` | Gauge | `backend` | Active sandboxes tracked by the gateway. |
| `backend_health` | Gauge | `backend` | Routing health checker result (1 healthy, 0 unhealthy). |
| `backend_health_transitions_total` | Counter | `backend`, `to` | Routing health state changes after the configured thresholds are met (`healthy`, `unhealthy`). |
| `envd_proxy_requests_total` | Counter | `backend`, `status_class` | Proxied envd responses by HTTP status class. |
| `envd_proxy_duration_seconds` | Histogram | `backend` | Time spent serving envd proxy responses. |
| `envd_proxy_failures_total` | Counter | `backend`, `reason` | Failures raised by the gateway while routing or reverse-proxying envd requests. |
| `access_token_validation_failures_total` | Counter | `backend`, `reason` | envd token rejections for missing or invalid credentials. |
| `rate_limit_rejections_total` | Counter | — | Requests denied by the gateway rate limiter. |
| `warm_pool_acquire_total` | Counter | `backend`, `result` | Warm pool routing or acquisition outcome (`hit`, `miss`, `fallback`, `bypass`). The meaning of `hit` depends on the backend. |
| `tls_certificate_reloads_total` | Counter | `result` | Hot reload attempts (`success`, `failure`). |
| `tls_certificate_expiry_timestamp_seconds` | Gauge | — | Served HTTPS certificate expiry as a Unix timestamp. Appears after a certificate is loaded. |
| `session_store_redis_up` | Gauge | — | Redis session-store connectivity observed on each scrape (1 reachable, 0 unreachable). Exported for the Redis session store. |
| `cache_l1_hits_total` | Counter | `cache` | Hits in the in-memory tier. |
| `cache_l2_hits_total` | Counter | `cache` | Hits in the Redis tier. |
| `cache_misses_total` | Counter | `cache` | Misses that triggered a backend load. |
| `cache_invalidations_total` | Counter | `cache` | Remote invalidation messages applied to the in-memory tier. |
| `cache_l2_errors_total` | Counter | `cache` | Redis cache operation failures that led to degraded operation. |

Most labeled counters and histograms appear after the gateway observes the corresponding operation. Known backends start with zero health transitions and active WebSocket connections. Aggregate across `backend` with `sum` when you need a gateway-wide rate. Per-tenant usage panels depend on the usage metering work in #115.

HTTP body byte counts cover payload handled by the gateway. They exclude headers, HTTP framing, WebSocket frames, unread request data, and the response body suppressed for `HEAD`. Use `rate()` to graph bytes per second. The WebSocket gauge tracks the gateway code execution endpoint and can be summed across replicas. Health transitions are local observations, so multiple replicas can report the same backend state change.

The envd proxy failure reasons are `routing_lookup` (session store error during backend lookup), `token_validation` (adapter or session store error during validation), `endpoint_lookup` (adapter failed to resolve the endpoint), `invalid_endpoint` (endpoint URL parse error), and `upstream_proxy` (reverse proxy error handler invoked). Use `access_token_validation_failures_total` for missing or invalid credentials and `envd_proxy_requests_total` for status classes of responses handled by the reverse proxy.

## Alerts

The chart selects the gateway's metrics using the `namespace` and `service` labels assigned by its ServiceMonitor.

| Alert | Fires when | First check |
|---|---|---|
| `E2BGatewayHigh5xxRatio` | The 5-minute HTTP error ratio exceeds 5% for 5 minutes. | Check the error rate by backend and status, then inspect recent gateway logs. |
| `E2BGatewayBackendUnhealthy` | A gateway replica reports a backend unhealthy for 5 minutes. | Inspect `/readyz`, then verify network connectivity and backend health. |
| `E2BGatewayCertificateExpiringSoon` | The served certificate has less than 7 days left for at least 1 hour. | Check the renewal mechanism and verify the gateway loaded the replacement. |
| `E2BGatewayRedisSessionStoreUnavailable` | A gateway replica cannot reach Redis on consecutive scrapes for 2 minutes. | Check Redis reachability and credentials from the affected pod. |

Check Prometheus target health separately to detect missing scrapes. When TLS is terminated outside the gateway, monitor certificate expiry at the TLS termination point.

## Trace a sandbox request

Set `config.observability.otel` in Helm values (`observability.otel` in a gateway config file). Use the OTLP/gRPC listener of your collector with a `host:port` endpoint. The collector can forward traces to Jaeger or Tempo.

```yaml
config:
  observability:
    otel:
      enabled: true
      endpoint: otel-collector.monitoring.svc.cluster.local:4317
      samplingRatio: 1.0
```

Create a sandbox using a template available on your backend. With API key authentication enabled, pass the key in `X-API-Key`.

```bash
curl -fsS -X POST "$GATEWAY_URL/sandboxes" \
  -H "X-API-Key: $E2B_API_KEY" -H 'Content-Type: application/json' \
  -d '{"templateID":"base"}'
```

Search for service `e2bgateway` and operation `POST /sandboxes` in Jaeger or Tempo. The server span contains a `sandbox.create` child for the adapter call. For an envd request routed through the gateway, look for an `envd.proxy` child. The proxy injects the child span's W3C `traceparent`. A downstream envd server that records and exports traces can join that trace. SDK calls made later are separate HTTP requests and share the trace only when the client propagates the same context.

If traces do not appear, verify the gateway can reach the OTLP/gRPC receiver on port `4317`, check the collector exporter, and confirm sampling allows the test request. Set a lower sampling ratio in production based on trace volume.

## Validate the monitoring resources locally

Run `python hack/check-observability.py` from the repository root with Helm, `promtool`, and PyYAML available. The check renders the chart with monitoring enabled and disabled, verifies the dashboard uses the configured metrics prefix, and tests the alert rules with synthetic time series.
