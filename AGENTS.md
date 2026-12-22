# AGENTS.md — E2BGateway Developer Guide

## Overview

E2BGateway is a **stateless, horizontally-scalable API gateway** that provides full compatibility with the E2B Client SDK protocol (HTTP + WebSocket + ConnectRPC). It routes requests to diverse sandbox runtimes — allowing organizations to use standard E2B Python/JS SDKs while running sandboxes on their own infrastructure.

- **Language**: Go 1.26+
- **Module**: `github.com/e2bgateway/e2bgateway`
- **Entry point**: `cmd/e2bgateway/main.go` → `internal/cmd/root.go`
- **Requires**: At least one sandbox backend (agent-sandbox, opensandbox, e2b-cloud, or mock)

---

## Build & Development Commands

### Core

```bash
make build              # Cross-compile for linux/amd64
make build-local        # Build for current platform
make run                # Build + run locally
make test               # Unit tests with -race
make test-short         # Short-mode tests (skip slow)
make test-e2e           # E2E tests (requires -tags=e2e)
make lint               # golangci-lint
make fmt                # gofumpt formatting
make vet                # go vet
make pre-commit         # fmt + vet + lint + test
```

### Docker

```bash
make docker-build       # Build gateway container image
make docker-push        # Push to registry
docker build -t sandbox-with-envd:local images/sandbox/   # Build envd-embedded sandbox image
```

### Local Kind E2E

```bash
make kind-e2e-setup     # Create kind cluster
make kind-e2e-test      # Run full E2E in kind
make kind-e2e-cleanup   # Tear down kind cluster
```

### Helm

```bash
make helm-lint          # Validate Helm chart
make helm-template      # Render Helm templates
```

---

## Architecture

### Request Flow

```
E2B SDK (Python/JS/Go/cURL)
       │
       ▼
┌──────────────────────────────────────────────┐
│  E2BGateway (chi router)                     │
│                                              │
│  Middleware chain:                           │
│    RequestID → RealIP → Logger → Recovery   │
│    → CORS → Auth → RateLimit → AuditLog     │
│                                              │
│  Routes:                                     │
│    /sandboxes/*          (root)              │
│    /v2/sandboxes/*       (v2 prefix)         │
│    /api/v1/sandboxes/*   (legacy prefix)     │
│    /templates/*                              │
│    /healthz, /readyz, /versionz, /metrics    │
│    /sandboxes/{id}/ws    (WebSocket stream)  │
│    /* (catch-all → envd proxy)              │
└───────────┬──────────────────────────────────┘
            │
    ┌───────┴───────┐
    ▼               ▼
 Control        Data Plane
 Plane          (envd reverse proxy)
 (REST API)          │
    │               ▼
    ▼          httputil.ReverseProxy
 SandboxAdapter      │
    │                ▼
    ▼           ┌─────────────┐
 Backend        │  Sandbox     │
 Runtime        │  Container   │
                │  (envd:49983)│
                └─────────────┘
```

**Control plane** (REST API): Sandbox CRUD, templates, warm pools — handled by `SandboxAdapter` implementations.

**Data plane** (ConnectRPC): Commands, filesystem, code execution — reverse-proxied to `envd` daemon running inside each sandbox container on port 49983. The envd ConnectRPC client package (`internal/envd/`) handles direct communication with envd daemons in sandbox pods. Both the agent-sandbox and opensandbox adapters use this client for data plane operations (RunCommand, ExecuteCode, file read/write/upload/download).

### SandboxAdapter Interface

Defined in `internal/adapter/interface.go`. The core abstraction — all sandbox runtimes implement this:

| Domain | Methods |
|---|---|
| **Lifecycle** | `Create`, `List`, `Get`, `Kill`, `Pause`, `Resume`, `SetTimeout` |
| **Code Execution** | `ExecuteCode`, `ExecuteCodeStream`, `RunCommand` |
| **Filesystem** | `WriteFile`, `ReadFile`, `UploadFile`, `DownloadFile`, `ListFiles`, `MakeDir`, `RemoveFiles`, `MoveFiles` |
| **Templates** | `CreateTemplate`, `ListTemplates`, `GetTemplate`, `UpdateTemplate`, `DeleteTemplate`, aliases, tags, builds |
| **Warm Pools** | `ListWarmPools`, `CreateWarmPool`, `GetWarmPool`, `UpdateWarmPool`, `DeleteWarmPool` |
| **Ports** | `ListPorts` — lists open ports in sandbox; `GetPortURL` — returns accessible URL for a specific port. Port tracking mechanism monitors accessed ports per sandbox. |
| **Access Token** | `GetAccessToken` — generates scoped token for sandbox; `ValidateAccessToken` — server-side token verification (envd proxy calls this) |
| **Data Plane** | `GetEnvdEndpoint` — returns HTTP URL for the sandbox's envd daemon + access token the SDK must present |

For template detail lookups, the gateway prefers managed templates across backends. A backend's synthetic compatibility result is returned only when no managed template matches.

### Adapter Implementations

| Adapter | Package | Description |
|---|---|---|
| **agent-sandbox** | `internal/adapter/agentsandbox/` | K8s CRD via `sigs.k8s.io/agent-sandbox` (SandboxClaim). Data plane: envd ConnectRPC for all content operations (exec/code/files/envs) — the former dual `useEnvdDataPlane` SDK-handle fallback was removed in the v1.0.11 alignment (#86), so sandbox images must embed envd (`images/sandbox/`); `ListProcesses`/`KillProcess` remain on the SDK runtime handle (no envd counterpart). Resolves envd endpoint via Pod IP. Port forwarding: constructs URLs using Pod IP (`http://{pod-ip}:{port}`). Token cache (LRU, 10k entries, 1h TTL) for `GetAccessToken`/`ValidateAccessToken`. SandboxTemplate pods require `securityContext.privileged: true` because envd's process wrapper writes to /proc/[pid]/oom_score_adj which needs CAP_SYS_RESOURCE. |
| **opensandbox** | `internal/adapter/opensandbox/` | Alibaba OpenSandbox SDK. Template→image mapping with pluggable `TemplateStore` (in-memory default, Redis for persistence, etcd-ready interface). Full template CRUD, builds, aliases, and tags — OpenSandbox has no native template concept, so the gateway provides the abstraction layer. Per-sandbox ExecdClient cache. Port forwarding: uses `GetEndpoint` API for port URLs. Hybrid access token: dual-mode via `useSignedEndpoint` config — generates gateway tokens (`envd_{id}_{random}`) or calls OSEP-0011 `GetSignedEndpoint` for server-signed tokens. Server-returned `Endpoint.Headers` (auth cookies, routing hints) travel with each `GetEndpoint`/`GetSignedEndpoint` response and are passed to the **ExecdClient** directly (the envd reverse proxy does NOT merge them — it forwards the validated token as `Authorization: Bearer`); the SDK LifecycleClient's built-in `EndpointCache` (600s TTL) reuses unsigned `GetEndpoint` results — no gateway-side header cache exists. |
| **e2b-cloud** | `internal/adapter/e2bcloud/` | Passthrough proxy to real E2B Cloud API. SDK connects to envd directly via `sandboxDomain`. Port forwarding: transparent proxy to E2B API. `ValidateAccessToken` returns true (upstream validates). `ExecuteCodeStream` uses WebSocket-based `CodeStreamer` to connect to envd WS for true streaming, with synchronous `ExecuteCode` fallback when WS unavailable. `WSProxy` supports gateway-level WS proxying. |
| **agent-substrate** | `internal/adapter/agentsubstrate/` | Uses ate-env-api gRPC for lifecycle and guest commands/files. Offers REST data-plane operations, with streaming file downloads and bounded buffered reads and command output. Sandbox listings are replica-local. Uses the shared session store for sandbox routing, access tokens, environment variables, and original sandbox identity. Sandbox lifetime management is external. See the [backend setup guide](docs/guides/backend-setup.md#agent-substrate-adapter). |
| **mock** | `internal/adapter/mock/` | In-memory implementation for testing. Pre-populated with "base" and "code-interpreter" templates. Port forwarding: returns mock URLs. Uses token cache; implements `ValidateAccessToken`. The Kind E2E for the opensandbox backend deploys the **real OpenSandbox server** (release-1.2.1) in-cluster via the upstream Helm umbrella chart (overrides in `test/kind-e2e/manifests/opensandbox/values-e2e.yaml`); sandboxes run as real Pods with execd injected by the chart, serving the Lifecycle API, ConnectRPC (filesystem + process services), and Jupyter `/execute` endpoint for SDK data plane testing. |

Each adapter has a `factory.go` with `NewAdapterFromConfig(bcfg config.BackendConfig)` that parses the backend-specific config map.

### Warm Pool Semantics per Backend

| | agent-sandbox | opensandbox | e2b-cloud |
|---|---|---|---|
| Model | Server-side `SandboxWarmPool` CRD (controller-reconciled) | In-process SDK pool registry (`DefaultSandboxPool`) | E2B cloud API |
| Survives gateway restart | Yes (declarative); template→pool routing is rebuilt from the `e2b.e2bgateway.io/template-id` + `created-at` annotations at startup and on a 30s TTL inside `resolveWarmPool`, so CRUD done through other replicas converges without restarts. Config `templateToWarmPool` entries are operator overrides and always win | No — pool definitions are in-process; a Redis `stateStore` only preserves idle sandbox records. Orphaned sandboxes expire via `warmPool.idleTimeout` (SDK default 24h) | Yes |
| CreateSandbox integration | Claim references `WarmPoolRef` (config `warmPoolName` / `templateToWarmPool`, or pools created via CRUD which auto-register into `warmPoolMap`) | `pool.AcquireID` when a pool serves the template; falls back to direct create on miss/error. Requests carrying `Envs`/`Metadata` always bypass the pool (pre-warmed sandboxes cannot carry per-request fields) | Cloud-managed |
| TargetSize cap | `maxWarmPoolSize` (default 256) | `warmPool.maxWarmPoolSize` (default 256) | — |
| Template resolution | `templateToSandboxTemplate` (default: templateID = SandboxTemplate name; validated to exist on create; lowercased-key fallback because Viper lowercases map keys) | Strict for pools (`resolvePoolImageURI`): `templateToImage` (incl. lowercased-key fallback) → template store → alias; the raw-templateID-as-image fallback of `CreateSandbox` is **rejected** for pool creation | E2B templates |
| Delete semantics | Deletes the CRD, then drops cached routes to it and rebuilds routing from the remaining pools (a survivor for the same template takes over); the controller reclaims unclaimed sandboxes. `?force=true`: Background-propagation CRD delete **plus** direct deletion of the pool's unclaimed sandboxes (`agents.x-k8s.io/warm-pool-sandbox` label; claimed sandboxes are re-parented to their SandboxClaim and never touched) | `Shutdown` **then** `ReleaseAllIdleParallel` (blocks until every drained sandbox got a best-effort kill; survivors expire at `idleTimeout`). The pool ID stays reserved until teardown finishes; graceful shutdown alone never touches the idle queue. `?force=true`: `Shutdown(graceful=false)` (no in-flight drain) + the same idle-queue drain | Cloud-managed (force ignored) |
| Multiple pools per template | Last created wins (`warmPoolMap` overwrite; restore picks newest) | `CreateSandbox` deterministically routes to the **oldest** matching pool | Cloud-managed |

Shared rules in `internal/adapter/warmpool.go`: warm pool IDs are K8s-name compatible (`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`, ≤63 chars, generated as `wp-{slug}-{hash8}`); TargetSize is clamped to `DefaultMaxWarmPoolSize` (256); unified status vocabulary `pending`/`scaling`/`ready`/`degraded`/`destroyed` (`WarmPoolStatus*` constants). `DeleteWarmPool(ctx, id, *WarmPoolDeleteOptions)` — nil opts = graceful; `Force: true` per-backend semantics above. HTTP endpoints: `GET/POST /api/v1/warm-pools`, `GET/DELETE /api/v1/warm-pools/{id}` (DELETE accepts `?force=true`), `POST /api/v1/warm-pools/{id}/size`. opensandbox Redis stores (templateStore + pool `stateStore`) require TLS (`tls: true` or `rediss://` addr) when a password is set and the addr is not loopback; persisted pool idle state is namespaced by an image fingerprint (`<keyPrefix>:img-<sha256[:8] hex>`) so a recreated pool ID cannot acquire sandboxes built from a stale image. Design docs: `docs/superpowers/specs/2026-11-12-warm-pool-crud-design.md`, `docs/superpowers/specs/2026-11-13-warmpool-fixes-design.md`.

### Adding a New Backend

1. Create `internal/adapter/<name>/` with `adapter.go` + `factory.go`
2. Implement the full `SandboxAdapter` interface
3. Register in `internal/server/http.go` → `initAdapters()`
4. Add config schema in `configs/e2bgateway-example.yaml`

### envd Data Plane Proxy

`internal/server/envd_proxy.go` — catch-all reverse proxy for ConnectRPC:

1. Extracts sandbox ID from `E2b-Sandbox-Id` header or Host header (`{port}-{sandboxID}.{domain}`)
2. Routes to correct adapter via `routing.Router`
3. Reads `X-Access-Token` header from the request
4. **Token validation**: calls `adapter.ValidateAccessToken(ctx, sandboxID, token)` — returns `401 Unauthorized` if the header is missing or the token is invalid; rejects requests before forwarding
5. Calls `adapter.GetEnvdEndpoint()` to get envd URL
6. Forwards request via `httputil.ReverseProxy` (supports HTTP streaming for server-stream RPCs)
7. Sets `Authorization: Bearer <token>` from the validated `X-Access-Token` header
8. **OpenSandbox dual-mode**: when `useSignedEndpoint=true`, the envd URL and token come from OSEP-0011 `GetSignedEndpoint` (the proxy forwards the token as `Authorization: Bearer`; endpoint response headers are not merged into proxied requests — they are used on the ExecdClient path only)

### Routing

`internal/routing/router.go` — backend selection with health checking:

**Strategy order**: explicit template/tenant rules → configured weighted or latency-based strategy → priority/failover chain → default → first healthy → any

For new sandbox creation only, `routing.strategy: latency-based` prefers the healthy candidate with the lowest per-replica EWMA of successful sandbox creation times. It falls back to weighted rotation when any candidate has no fresh sample. See the [routing guide](docs/guides/backend-setup.md#latency-based).

Background goroutine pings backends; unhealthy backends are skipped after threshold consecutive failures.

### Access Token Architecture

Scoped access tokens provide an additional layer of security for direct SDK-to-envd connections. Tokens are generated server-side by the gateway and validated before the envd proxy forwards requests.

**Flow**:
1. SDK calls `POST /sandboxes/{id}/access-token` (or receives token in `CreateSandbox` response as `envdAccessToken`)
2. Gateway calls `adapter.GetAccessToken(ctx, sandboxID)` — adapter checks the shared session store (`internal/sessionstore`, key `{keyPrefix}token:{sandboxID}`, 1h TTL) and reuses an existing token if present, otherwise generates a new `envd_{sandboxID}_{32-hex}` token and stores it with SetNX arbitration (concurrent minting across replicas converges on one token; the stored `expiresAt` is returned as-is, never re-stamped)
3. SDK uses the token in `X-Access-Token` header when calling envd endpoints via the catch-all proxy
4. envd proxy resolves the owning backend from the store-backed sandbox→backend map (key `{keyPrefix}routing:{sandboxID}`, TTL `routingTTL` default 24h refreshed on read) — a miss with multiple registered adapters returns `404 sandbox_not_found` (a sole adapter is still tried); then calls `adapter.ValidateAccessToken(ctx, sandboxID, token)` — `401` on missing/invalid tokens, `502` on session-store errors (outage ≠ auth failure)
5. Validated token is passed to envd as `Authorization: Bearer <token>`

**Session store** (`sessionStore` config): `type: memory` (default) keeps per-process state — single replica only. `type: redis` shares envd tokens and sandbox routing across replicas and survives gateway restarts; **required for `replicas > 1` / HPA**. Built once in `server.New`, injected into the registry and into adapters implementing `sessionstore.Aware` (agentsandbox, opensandbox); e2bcloud validates upstream and mock keeps its in-process cache. Redis config mirrors the warm-pool `stateStore` pattern but with a stricter TLS rule (CWE-319): because the store carries envd bearer tokens, ANY non-loopback addr requires TLS (`tls: true` or `rediss://`) regardless of password; `allowPlaintext: true` is an explicit, warn-logged opt-out for trusted networks (e.g. in-cluster redis behind NetworkPolicy) and does not waive the password-requires-TLS rule.

**OpenSandbox dual-mode** (`useSignedEndpoint` config):
- `false` (default): gateway generates `envd_{id}_{random}` tokens, validated server-side via the session store
- `true`: calls OpenSandbox server's OSEP-0011 `GetSignedEndpoint(sandboxID, port=49983, expires)` to obtain a server-signed token + endpoint URL. Server-returned `Endpoint.Headers` (auth cookies, trace IDs) travel with the `GetSignedEndpoint` response and are passed to the ExecdClient directly (the envd proxy forwards only the bearer token, not these headers) — no gateway-side header cache exists (the SDK LifecycleClient's built-in `EndpointCache`, 600s TTL, only reuses unsigned `GetEndpoint` results)

### Authentication

`internal/auth/auth.go` — `Manager` orchestrates multiple `Provider` instances:

- **APIKeyProvider**: Static keys from config, configurable header name
- **JWTProvider**: Verifies RS256/ES256 JWT signatures using public JWKS JSON configured locally; checks issuer, audience, expiry and subject. The space-separated `scope` claim provides route permissions. Dynamic JWKS fetching is deferred to the follow-up PR.
- **Authorization**: Registered control-plane routes require `sandbox:read/write`, `template:read/write`, or `warm-pool:read/write`; `*` grants all permissions. Missing/invalid credentials return 401, authenticated requests lacking scope return 403. With no providers configured, the existing anonymous development mode remains available.
- **RateLimiter**: Token-bucket per key (tenant or IP), configurable RPM

---

## Key Packages

| Package | Responsibility |
|---|---|
| `cmd/e2bgateway/` | Thin entry point |
| `internal/cmd/` | Cobra CLI: `root.go` (flags), `serve.go` (startup), `version.go` |
| `internal/config/` | Viper-based config loading with `E2BGW_` env prefix, validation |
| `internal/server/` | chi router, route registration, middleware chain, envd proxy |
| `internal/server/middleware/` | RealIP, RequestLogger, Recovery, CORS, Auth, RateLimit, AuditLog |
| `internal/envd/` | ConnectRPC client for envd data plane (process execution, filesystem, file transfer) |
| `internal/api/v1/` | ~40 HTTP handlers for all E2B API endpoints |
| `internal/api/dto/` | E2B wire-format DTOs (JSON request/response types) |
| `internal/adapter/` | SandboxAdapter interface + all backend implementations |
| `internal/auth/` | Auth manager, providers, rate limiter, tenant context |
| `internal/routing/` | Backend selection, health checking, failover |
| `internal/streaming/` | WebSocket handler, frame relay, normalizer, backpressure buffer |
| `internal/cache/` | Thread-safe LRU cache with TTL; TieredCache[T] (L1 memory + L2 Redis) with Pub/Sub cross-replica invalidation and L2 degradation |
| `internal/observability/` | OpenTelemetry init (traces + metrics via OTLP gRPC) |
| `pkg/api/` | Public API types and constants for external consumers |
| `pkg/client/` | Go client for sandbox, template, and gateway administration APIs |
| `configs/` | Default and example YAML configurations |
| `deploy/` | Dockerfile, Helm chart, Kustomize overlays (dev/staging/prod) |
| `images/sandbox/` | Dockerfile + entrypoint for envd-embedded sandbox base image |
| `examples/` | Go, Python, JavaScript, TypeScript, and cURL examples demonstrating gateway usage |
| `test/e2e/` | ~30 E2E tests for E2B format compliance |
| `hack/kind-e2e/` | Scripts for local Kind cluster E2E validation |

---

## Configuration

YAML config loaded by Viper with `E2BGW_` environment variable prefix. See `configs/e2bgateway-example.yaml` for full reference.

**Top-level structure**:

```yaml
server:
  http:
    address: "0.0.0.0:8080"
  https:                          # Optional HTTPS listener
    address: "0.0.0.0:8443"
    certFile: "/etc/e2bgateway-tls/tls.crt"
    keyFile: "/etc/e2bgateway-tls/tls.key"
  envdDomain: "e2b.example.com"     # Domain for SDK envd URL construction

backends:
  - name: my-sandbox
    type: agent-sandbox               # agent-sandbox | opensandbox | e2b-cloud | mock
    enabled: true
    config: { ... }                   # Adapter-specific settings
  - name: opensandbox
    type: opensandbox
    config:
      endpoint: "http://opensandbox-runtime:8080"
      # Access token mode (hybrid approach):
      # false (default): gateway generates envd_{id}_{random} tokens, validated server-side
      # true: use OpenSandbox server's OSEP-0011 signed endpoints (GetSignedEndpoint)
      useSignedEndpoint: false
      # Template store (pluggable persistence for template/build/alias/tag metadata):
      # - "memory" (default): in-process, zero-dep, data lost on restart
      # - "redis": persistent, shared across gateway instances
      # Interface-based: etcd or other KV stores can be added by implementing TemplateStore
      templateStore:
        type: memory                          # memory | redis
        # Redis config (only when type: redis):
        # addr: "redis:6379"
        # password: ""
        # db: 0
        # keyPrefix: "e2bgateway:opensandbox:"

sessionStore:
  type: memory                        # memory | redis — redis REQUIRED for replicas > 1
  # addr: "redis:6379"                # required when type: redis
  # password: ""
  # tls: false                        # REQUIRED true (or rediss://) for ANY non-loopback addr (store carries bearer tokens)
  # db: 0
  # keyPrefix: "e2bgw:session:"
  # routingTTL: 24h                   # sandbox→backend entry TTL, refreshed on read
  # allowPlaintext: false             # explicit TLS opt-out for trusted networks (warns at startup)

auth:
  providers:
    # apikey: inline `keys` (dev) OR `secretRef` — a path to a JSON file
    # mapping API key -> {"tenantID", "apiKeyID", "scopes", "metadata"}.
    # Setting both is a config error; an unresolvable secretRef fails startup.
    # On Kubernetes, mount a Secret as a volume (helm: `existingSecret`).
    - type: apikey
      keys: ["test-key"]

rateLimit:
  enabled: true
  defaultRPM: 60

routing:
  strategy: static                    # static | template-based | weighted | priority | latency-based
  defaultBackend: my-sandbox

observability:
  enabled: true
  otlp:
    endpoint: "otel-collector:4317"
```

Gateway self-metrics are exposed by `internal/metrics` on the main HTTP port. `observability.metrics.path` and `observability.metrics.prefix` default to `/metrics` and `e2bgw`. HTTP metrics record the selected backend and route pattern. Gateway metrics also cover HTTP body bytes, active code execution WebSockets, envd proxy failure reasons, and backend health transitions. The Redis session store is probed on each scrape. Enable OpenTelemetry for HTTP server spans, sandbox creation adapter spans, and envd proxy client spans. The Helm chart offers opt-in dashboard, ServiceMonitor, and PrometheusRule resources. See the [observability guide](docs/guides/observability.md) for the full metric list and setup.

**Important**: Viper lowercases all map keys, so adapter factories check both camelCase and lowercase variants when parsing `config` maps.

---

## Testing

E2BGateway uses a comprehensive multi-layer testing strategy:

### Test Layers

1. **Unit Tests** (`*_test.go` in each package)
   - Test individual functions and methods
   - Use mocks for external dependencies
   - Fast execution, high coverage
   - New test files: `internal/adapter/util/helpers_test.go` (39 tests for helper utilities), `internal/server/envd_proxy_test.go` (envd proxy tests), `internal/envd/client_concurrent_test.go` (concurrent envd client tests)
   ```bash
   make test              # All unit tests with race detection (runs all test files including new ones)
   make test-short        # Skip slow tests
   ```

2. **Integration Tests** (`internal/adapter/*/integration_test.go`)
   - Test adapter implementations end-to-end
   - Verify security fixes (shell injection, PID validation, etc.)
   - Test concurrent access and race conditions
   - Validate error handling and edge cases
   ```bash
   go test ./internal/adapter/agentsandbox/ -v
   go test ./internal/adapter/opensandbox/ -v
   ```

3. **E2E Tests** (`test/e2e/`)
   - Test full HTTP API compliance with E2B protocol
   - Require running gateway + backend
   ```bash
   make test-e2e          # Requires -tags=e2e
   ```

4. **Kind E2E Tests** (`hack/kind-e2e/`)
   - Full integration in Kubernetes environment
   - Tests all backends (agent-sandbox, opensandbox)
   - Validates Helm deployment
   - **SDK Data Plane Tests**: Runs Python/JS/Go/cURL examples against live gateway in Kind
     - Python SDK: `hello_world`, `sandbox_lifecycle`, `commands`, `code_execution`, `filesystem` (via `e2b` + `e2b-code-interpreter` packages)
     - JavaScript SDK: same set via `@e2b/code-interpreter`
     - ConnectRPC protocol: JSON codec (`application/json` for unary, `application/connect+json` for streaming)
     - Jupyter endpoint: real OpenSandbox sandbox Pods (release-1.2.1, deployed via the upstream Helm umbrella chart) serve `POST /proxy/{port}/execute` with NDJSON output
   ```bash
   make kind-e2e-setup && make kind-e2e-test
   ```

### Integration Test Coverage

**Agent-Sandbox** (`internal/adapter/agentsandbox/`):
- `integration_test.go`: Shell quote escaping (12 edge cases), process listing and PID parsing, PID validation (prevents shell injection), environment variable persistence, command construction (MakeDir, RemoveFile, RunCommand), binary data handling, concurrent access patterns, context cancellation
- `adapter_test.go`: `GetAccessToken` generates and caches tokens, `ValidateAccessToken` verifies against cache

**OpenSandbox** (`internal/adapter/opensandbox/`):
- `integration_test.go`: Process management with real PID parsing, PID validation and injection prevention, WriteFile security (no heredoc), ExecdClient cache concurrent access, binary data preservation, timeout and context handling, `TestAccessToken_GetEnvdEndpoint_Integration` (token reuse across calls), `TestAccessToken_DifferentSandboxes` (per-sandbox token isolation)
- `adapter_test.go`: `TestGetAccessToken_SignedMode` (OSEP-0011 flow), `TestGetAccessToken_RandomMode` (gateway-generated tokens), `TestGetAccessToken_GeneratesAndCaches`, `TestValidateAccessToken`. Template management: `TestTemplateCRUD`, `TestTriggerBuild`, `TestAliases`, `TestTags`, `TestDeleteTemplate_CleansUpAliasesAndTags`, `TestGenerateTemplateID` (DNS-safe name sanitization), `TestParseFromImage` (multi-stage Dockerfile support — returns LAST FROM as runtime image)
- `templatestore_test.go`: Interface contract test suite (`templateStoreContract`) covering templates, builds, aliases, and tags CRUD. Runs against both `MemoryTemplateStore` and `RedisTemplateStore` to verify behavioral parity
- `redis_store_test.go`: Redis-backed store tests using `miniredis` (in-process fake) for contract validation, plus negative tests for unreachable server and empty addr

### Test Best Practices

1. **Table-driven tests** for multiple scenarios
2. **Use `testify`** for assertions (`assert`, `require`, `mock`)
3. **Race detection**: Always run with `-race` flag
4. **Coverage target**: 80%+ for critical paths
5. **Security tests**: Validate all user input sanitization

```go
// Example: Security test for PID validation
func TestKillProcess_Validation(t *testing.T) {
    tests := []struct {
        name      string
        processID string
        wantErr   bool
    }{
        {"valid PID", "1234", false},
        {"shell injection", "123; rm -rf /", true},
        {"empty", "", true},
    }
    for _, tt := range tests {
        t.Run(tt.name, func(t *testing.T) {
            var pid int
            var extra string
            n, err := fmt.Sscanf(tt.processID, "%d%s", &pid, &extra)
            shouldFail := n != 1 || (err != nil && err != io.EOF)
            assert.Equal(t, tt.wantErr, shouldFail)
        })
    }
}
```

### Coverage Reports

```bash
make coverage          # Generate HTML coverage report
# Opens coverage.html in browser
```

**E2E test coverage** (`test/e2e/e2b_api_test.go`):
- Sandbox CRUD, response format validation
- Error format (`{"code": int, "message": string}`)
- Code execution, commands, filesystem operations
- Templates (CRUD, tags, aliases, builds)
- V2 + legacy `/api/v1` routes
- Warm pools, snapshots, ports, processes
- envd-compatible paths
- Access tokens: format validation, reuse across calls, invalid sandbox rejection, `envdAccessToken` in create response
- envd proxy token enforcement: missing token → 401, invalid token → 401, valid token → forwarded

**Examples smoke** (`.github/workflows/check.yml`): `python hack/examples-smoke.py --typescript` checks the 14-scenario Go, Python, and JavaScript matrix and runs examples against a local mock gateway. The job builds all Go examples and strictly compiles the three core TypeScript examples before running them against mock. The Python and JavaScript core examples use `--rest` in this job. Their SDK paths are exercised by the Kind E2E workflow.

**SDK compatibility CI** (`.github/workflows/sdk-compat.yml`): Runs the two stable SDK versions for Python and JavaScript against the gateway with mock lifecycle state and a test-only envd fixture. Pull requests, weekly runs, and release tags use the same race-enabled checks and generate a capability matrix. Scheduled upstream runs publish the report and surface version changes as Actions notices. See the [SDK compatibility guide](docs/guides/sdk-compatibility.md).

**CI E2E** (`.github/workflows/e2e.yml`): Runs Go, Python, JavaScript, and cURL examples against both agent-sandbox and opensandbox backends in Kind. Python/JS SDK data plane tests (ConnectRPC + Jupyter) enabled for both backends — the agent-sandbox job uses real pods with envd, the opensandbox job deploys the real OpenSandbox server (release-1.2.1) in-cluster via the upstream Helm umbrella chart (overrides in `test/kind-e2e/manifests/opensandbox/values-e2e.yaml`).

---

## Coding Conventions

### Security Practices

**CRITICAL**: All user input must be sanitized to prevent shell injection and other security issues.

1. **Shell Command Construction**
   - **NEVER** concatenate user input directly into shell commands
   - **ALWAYS** use proper escaping via `shellQuote()` function
   ```go
   // ❌ WRONG - Shell injection vulnerability
   cmd := "mkdir -p " + userInput
   
   // ✅ CORRECT - Safe shell escaping
   cmd := "mkdir -p " + shellQuote(userInput)
   ```

2. **PID Validation**
   - Validate PIDs are pure numbers before using in commands
   - Use strict parsing to prevent injection via process IDs
   ```go
   var pid int
   var extra string
   n, err := fmt.Sscanf(processID, "%d%s", &pid, &extra)
   if n != 1 || (err != nil && err != io.EOF) {
       return fmt.Errorf("invalid process ID: must be numeric")
   }
   ```

3. **File Operations**
   - **NEVER** use heredoc for file writing (vulnerable to content injection)
   - Use binary-safe methods: `bytes.NewReader()` for uploads
   ```go
   // ❌ WRONG - Heredoc injection if content contains "EOF"
   cmd := fmt.Sprintf("cat > %s << 'EOF'\n%s\nEOF", path, content)
   
   // ✅ CORRECT - Binary-safe upload
   return a.UploadFile(ctx, sandboxID, &adapter.FileUploadRequest{
       Path:   path,
       Reader: io.NopCloser(bytes.NewReader(content)),
   })
   ```

4. **Binary Data Handling**
   - Never cast `[]byte` to `string` for binary data
   - Use `bytes.NewReader()` to preserve binary content
   ```go
   // ❌ WRONG - Corrupts binary data
   return io.NopCloser(strings.NewReader(string(data)))
   
   // ✅ CORRECT - Preserves binary data
   return io.NopCloser(bytes.NewReader(data))
   ```

5. **Environment Variables**
   - Write to persistent files (`/etc/environment`) for cross-shell persistence
   - Use proper quoting: `KEY="value"` format
   ```go
   envLines := make([]string, 0, len(envs))
   for k, v := range envs {
       envLines = append(envLines, fmt.Sprintf("%s=%s", k, shellQuote(v)))
   }
   content := strings.Join(envLines, "\n") + "\n"
   cmd := fmt.Sprintf("echo %s >> /etc/environment", shellQuote(content))
   ```

### Recent Security Fixes (P0)

The following security vulnerabilities were identified and fixed:

1. **Shell Injection** (`internal/adapter/agentsandbox/adapter.go`)
   - Added `shellQuote()` helper function
   - Fixed `MakeDir`, `RemoveFile`, `RunCommand` to escape all user inputs
   - Integration tests verify 12+ edge cases

2. **Heredoc Injection** (`internal/adapter/opensandbox/adapter.go`)
   - Replaced heredoc-based `WriteFile` with `UploadFile`
   - Binary-safe and immune to content injection

3. **TOCTOU Race Condition** (`internal/adapter/opensandbox/adapter.go`)
   - Fixed `getOrCreateExecdClient` double-check locking pattern
   - Added cleanup in `KillSandbox` to prevent memory leaks

4. **PID Validation** (both adapters)
   - Strict numeric validation prevents shell injection via process IDs
   - Integration tests verify rejection of malicious inputs

### Other Conventions

- **Go 1.26+** with standard library + minimal dependencies
- **Error format**: All API errors return `{"code": int, "message": string}` — see `dto.ErrorResponse`
- **Interface-first**: New backends implement `SandboxAdapter`; never call backend-specific APIs from handlers
- **Handler pattern**: Extract sandboxID from `chi.URLParam` → iterate `registry.List()` trying each adapter → first success wins
- **DTOs in `internal/api/dto/`**: All E2B wire-format types live here; domain types in `internal/adapter/interface.go`
- **Concurrency**: Use `-race` flag in all tests; adapter implementations must be goroutine-safe
- **Config parsing**: Adapter `factory.go` must handle Viper's lowercased keys (check both `camelCase` and `lowercase`)
- **Streaming**: Use `httputil.ReverseProxy` for envd proxy (supports HTTP/2 streaming); do not buffer ConnectRPC responses
- **Interrupted responses**: Use `internal/httpresponse.Abort` after a partial transfer fails. Recovery also handles `http.ErrAbortHandler` this way, without re-panicking or appending JSON to the partial body. This requires a server supporting `ResponseController.SetWriteDeadline`; response-writer wrappers must expose `Unwrap`. Logs and metrics record aborted transfers as failures even when a 200 header was already sent.
- **Logging**: Structured logging via `slog`; include `sandboxID`, `adapter`, `requestID` in context
- **Context propagation**: Always pass `context.Context` as first argument; respect cancellation in all adapter methods
- **Generated code**: Files marked `// Code generated` should not be edited manually
