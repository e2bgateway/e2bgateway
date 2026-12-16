# E2B SDK compatibility

The [SDK compatibility workflow](https://github.com/e2bgateway/e2bgateway/actions/workflows/sdk-compat-check.yml) checks the latest and previous stable releases of the official Python and JavaScript SDKs and their code interpreter packages. Each run resolves the exact package versions from PyPI and npm, fixes them for all jobs in that run, and records them in `versions.json`. GitHub Actions runs the suite on pull requests, every Monday, and before publishing a tagged release.

See the [generated compatibility matrix](https://github.com/e2bgateway/e2bgateway/blob/sdk-compat-report/docs/sdk-compatibility-matrix.md) after the first scheduled run. The `compatibility-report` artifact and run summary show the results for the commit under test. The scheduled workflow publishes the matrix and its version snapshot to the dedicated `sdk-compat-report` branch. The first run records the baseline. Subsequent runs add Actions notices for changed package versions after publishing, including when all SDK checks pass.

## Coverage

- Official SDK calls cover create/kill, URL generation, commands, files, code execution, envd PTY start and output, and template deletion.
- Direct protocol assertions cover gateway warm pool creation/listing and code-execution WebSocket output/result frames.
- The mock adapter stores sandbox and file state. The envd fixture responds to a fixed set of commands and code inputs over the real gateway proxy. Kind E2E tests cover actual backend execution.
- SDK `connect` reports `Unsupported` while `POST /v2/sandboxes/{id}/connect` returns 404. Python SDK template listing expects metadata such as `diskSizeMB` and `names` that the current gateway list response lacks. The matrix records this gap separately from template deletion and JavaScript template listing. Gateway terminal WebSockets are tracked separately in [#114](https://github.com/e2bgateway/e2bgateway/issues/114).

The suite also runs an isolated response mutation. It renames `sandboxID` in a successful create response and requires the SDK case to fail. This guards against accepting a suite that only checks HTTP status.

## Reproduce a result

Use Go 1.26, Python 3.12, and Node.js 22.19 or later in the Node.js 22 line. The report's columns show core SDK version first and code interpreter version second.

```sh
python hack/sdk-compat.py resolve > versions.json
python hack/sdk-compat.py run --language python --track latest \
  --sdk 2.67.1 --interpreter 2.11.14 --output tmp/sdk-python-latest
```

For JavaScript use `--language javascript` and the npm versions from `versions.json`. The harness always enables Go's race detector. Install a compatible C compiler and enable CGO (`CGO_ENABLED=1`). The harness binds ephemeral loopback ports and uses a throwaway API key.

## Investigate an SDK update

1. Open the failed SDK job and note the resolved package versions in the report.
2. Download that job's artifact and inspect `result.json` for the failing case. `wire.jsonl` records request methods and paths, response statuses, SDK error types, and expected/actual create-response field names. Failed protocol assertions can include mock response bodies or WebSocket frame contents in the captured Go test output. If the test subprocess times out, `wire.jsonl` contains any output captured before the timeout.
3. Reproduce the exact pair locally. Check whether the SDK changed the path, status handling, or response schema. Update the gateway or test fixture as appropriate and rerun both version tracks.
