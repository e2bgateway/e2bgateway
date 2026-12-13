# Audit events

## Local testing

### Existing local OpenSandbox gateway

For an OpenSandbox server listening on `0.0.0.0:8080`, use the client endpoint
`http://127.0.0.1:8080`. With the gateway at `http://127.0.0.1:18080`, first add
this section to its local config and restart it using the current code:

```yaml
audit:
  enabled: true
  sampleRate: 1.0
  sinks:
    stdout:
      enabled: true
    file:
      enabled: true
      path: ./tmp/audit-local.jsonl
      maxSizeMB: 10
      maxBackups: 3
```

Run from the repository root (relative output paths resolve from the gateway's
working directory):

```powershell
go run ./cmd/e2bgateway serve --config ./configs/e2bgateway-opensandbox.yaml
```

In another terminal, run the existing-gateway test. If gateway authentication
is enabled, set `E2B_API_KEY` to its configured gateway key first; this is
separate from the OpenSandbox server key in the backend configuration.

```powershell
python -u hack/audit-smoke.py --gateway-url http://127.0.0.1:18080 --template base --audit-file ./tmp/audit-local.jsonl
```

If the runtime returns a sandbox before execd is ready, diagnose the startup
window with `--startup-delay 15 --sandbox-timeout 300 --keep-on-failure`.
The delay is a diagnostic aid, not a readiness guarantee. Failed sandboxes are
retained only when requested, until their configured lifetime expires; the
script prints the sandbox ID for inspection and manual deletion. Successful
runs always remove the test sandbox. Commands must return exit code zero and
the expected output before the script reports success.

This mode creates one real sandbox, runs a command, writes a file, then deletes
only its test sandbox (including cleanup on failure). It checks the new file
events for create/exec/write/kill, sandbox ID, backend metadata and redaction.
It does not restart the existing gateway or inject webhook faults into it.
The `base` template must map to a working sandbox image in the local config.
Request and audit wait timeouts default to 120 seconds (`--timeout` overrides).

Omit `--audit-file` to run only business requests; the script explicitly reports
that audit delivery was not verified. To test all three sinks and queue failures
in an isolated environment, use the mock mode below.

### Isolated three-sink smoke test

Prerequisites: Go 1.26+ and Python 3.10+. Run from the repository root. The
smoke test uses the mock backend, loopback ports, and Python's standard library;
Kubernetes, Redis, and a real sandbox runtime are not required.

```powershell
python -u hack/audit-smoke.py
```

The script builds the gateway once, starts a webhook receiver and isolated
gateway processes, and prints PASS for each check:

1. Create sandbox, execute code, write a file, delete sandbox, and reject an
   invalid API key. Assert all three sinks receive matching event IDs and the
   lifecycle actions reference the created sandbox.
2. Assert credentials, environment values, code/file content and query secrets
   are absent from audit events.
3. Make the webhook return 503 and send 40 mutations. Assert requests complete,
   stdout/file continue receiving events, and webhook queue overflow is exposed
   in metrics.
4. Restart with audit disabled, then with sampleRate zero. Assert no sink
   receives events in either case.

The script prints an artifact directory and preserves it, including generated
configs, the binary, stdout/stderr logs, JSONL events, received webhook events,
and a Prometheus metrics snapshot. It automatically stops its processes and
receiver. Each run uses a fresh directory and temporary ports. Windows cleanup
terminates the child process; graceful draining is verified by the Go tests.
The loopback gateway port is selected dynamically, so a rare port-allocation
race can be resolved by rerunning the script.

To choose where new artifact directories are created or reuse a built binary:

```powershell
python -u hack/audit-smoke.py --output-dir .\tmp\audit-tests
python -u hack/audit-smoke.py --binary C:\path\to\e2bgateway.exe
```

Use the printed path to inspect artifacts:

```powershell
$auditRun = 'C:\path\printed\by\script'
Get-Content "$auditRun\all-sinks-audit.jsonl" | ForEach-Object { $_ | ConvertFrom-Json } | Format-Table action, resource_id, status, backend
Get-Content "$auditRun\metrics-outage.prom" | Select-String 'audit_'
```

For batch timing, rotation, retry classification, recovery and shutdown tests:

```powershell
go test ./pkg/audit/... ./internal/audit/... ./internal/config/... ./internal/metrics/... ./internal/server/... ./test/e2e/... -run 'Audit|Manager|Sink|Webhook|Registry|Factory' -count=1 -v
```

File rotation is exercised by `TestFileSink_Rotation`; deterministic drop-oldest
and concurrent shutdown checks live in the manager tests. The smoke script
does not test a real envd daemon. Real backend/SDK coverage requires the Kind
E2E setup documented in the developer guide.

On a machine with a CGO-capable C compiler (for example Linux with GCC), run
the same Go test command with `-race`. The Windows default environment may
report `-race requires cgo`; regular tests and the smoke script still run.

The gateway can emit versioned JSON audit events to stdout, a rotating JSONL
file, and an HTTP webhook. Each sink has an independent enabled switch and
queue. Enable several sinks to broadcast the same events to multiple outputs.

```yaml
audit:
  enabled: true
  sampleRate: 1.0
  queueSize: 4096
  batchSize: 100
  flushInterval: 1s
  writeTimeout: 5s
  shutdownTimeout: 5s
  sinks:
    stdout:
      enabled: true
    file:
      enabled: false
      path: /var/log/e2bgateway/audit.jsonl
      maxSizeMB: 100
      maxBackups: 5
    webhook:
      enabled: false
      url: https://audit.example.com/events
      timeout: 5s
      maxRetries: 3
```

Audit is disabled by default. When enabled, stdout is enabled by default.
Explicitly disable stdout to use another output alone. Disabling all sinks
produces a startup warning. Configuration changes require a restart.
When the new audit configuration is absent, the legacy
`observability.logging.auditLog` switch enables audit with stdout.
The output changes from the legacy zap log format to versioned `pkg/audit.Event`
JSON. An explicit new audit configuration takes precedence; startup warns if it
disables audit while the legacy flag is true.
Environment overrides include `E2BGW_AUDIT_ENABLED`,
`E2BGW_AUDIT_SAMPLERATE`, and `E2BGW_AUDIT_SINKS_WEBHOOK_URL`.

Events describe gateway requests, including rejected mutations, control-plane
lifecycle operations, exec and filesystem mutations passing through the envd
proxy. Successful read-only requests are excluded. HTTP 401/403 reads produce
an `auth_failure` event. A WebSocket execution connection
produces one summary when the connection ends. HTTP success describes the
gateway result, not completion of a backend asynchronous task. Operations
performed directly on a backend and backend-initiated expiration are outside
this capture boundary.

Each event contains `schema_version`, `event_id`, UTC `timestamp`, `request_id`,
`tenant`, a hashed `api_key_id`, `method`, `path` (a route pattern),
`resource_type`, `resource_id`, `action`, `backend`, `status`, `latency_ms`,
`source_ip`, `user_agent`, and `outcome`. `source_ip` is the normalized socket
peer IP, not a value from `X-Forwarded-For` or `X-Real-IP`. Behind a reverse
proxy it identifies that proxy; trusted-proxy attribution is not configured.
Fields unavailable at the time of
failure may be absent. Request bodies, env values, code, file contents,
credentials, response bodies and URL query strings are not captured. User
controlled metadata is length-limited; JSON encoding escapes line breaks.

## Delivery and retention

Each enabled sink owns a bounded queue. Queue overflow discards the oldest
pending event, retaining the newest event. Sink writes occur on background
workers; slow or unavailable remote receivers do not block request processing
or other sinks. `sampleRate` applies once before broadcasting; zero suppresses
all events and one keeps all eligible events.

Normal shutdown drains pending events within `shutdownTimeout`. Crashes,
queue overflow, write failures and shutdown deadline expiration may lose
events. Delivery is best effort, without a durable queue or global ordering.
Retries may duplicate events: receivers should deduplicate by `event_id`.

The file sink rotates by size. `maxBackups: 0` means unlimited backup retention
(the rotation library's convention). Files are private to the service account;
use separate paths for replicas and mount persistent storage if files must
survive Pod recreation. Querying, immutable retention and tamper protection
are responsibilities of the external logging system.

## Webhook protocol

The sink sends `POST` with `Content-Type: application/json`:

```json
{"schema_version":"1","events":[{"schema_version":"1","event_id":"...","method":"POST","path":"/sandboxes","status":201,"outcome":"success"}]}
```

Any 2xx response acknowledges the batch. Network errors, 429 and 5xx responses
retry with exponential backoff, bounded by `maxRetries` and the batch
`writeTimeout`. Other responses fail without retry. Redirects are not followed.
The per-request `timeout` is subordinate to the overall batch deadline. Use
HTTPS for remote deployments; certificate verification uses system trust.
URLs with embedded credentials are rejected. Endpoints are administrator
configuration, not tenant-provided destinations. Built-in webhook auth headers
and Retry-After scheduling are not currently implemented.

## Metrics

Metrics use the configured Prometheus prefix (default `e2bgw`):

- `audit_events_total{sink,result}` counts delivery successes and failures.
- `audit_sampled_out_total` counts intentional sampling skips once per event,
  before sink fanout; sampling does not count as a delivery drop.
- `audit_dropped_total{sink,reason}` counts queue overflow, failed batches and
  pending events abandoned at shutdown timeout.
- `audit_queue_depth{sink}` reports pending queue size.
- `audit_write_duration_seconds{sink}` measures batch write duration.

Sink names are administrator-controlled labels. Request or resource identifiers
are never metric labels. Diagnostic sink failures are logged at most once a
minute per worker and do not recursively create audit events.

## Compiled-in extensions

Implement `pkg/audit.Sink`, register a factory in `audit.NewRegistry()`, and pass
the registry with `server.WithAuditRegistry(registry)`. Factories receive the
sink's `options` map, whose keys Viper lowercases. Configure the registered name:

```yaml
audit:
  enabled: true
  sinks:
    custom:
      enabled: true
      options:
        destination: example
```

Factories must validate their options. Sink methods must respect context
cancellation and must not modify input batches or retain slices after Write
returns. Sink initialization failure aborts startup and closes previously
initialized sinks. Extensions are compiled into the gateway; dynamic shared
library loading is not used. OTLP Logs can be added through this contract;
the built-in observability trace/metric exporters do not export audit events.
