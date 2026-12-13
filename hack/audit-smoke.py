#!/usr/bin/env python3
"""Exercise audit sinks with a real local gateway and mock sandbox backend.

Python standard library only. Artifacts are preserved for inspection.
"""

import argparse
import json
import os
from pathlib import Path
import signal
import socket
import subprocess
import sys
import tempfile
import threading
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.error import HTTPError, URLError
from urllib.request import ProxyHandler, Request, build_opener

ROOT = Path(__file__).resolve().parents[1]
OPENER = build_opener(ProxyHandler({}))
API_KEY = "audit-smoke-local-key"
SECRET = "audit-smoke-sensitive-body"


def check(condition, message):
    if not condition:
        raise RuntimeError(message)


def wait_for(predicate, description, timeout=15):
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        if predicate():
            return
        time.sleep(0.05)
    raise TimeoutError(description)


def events_from(path):
    events = []
    if path.exists():
        for line in path.read_text(encoding="utf-8", errors="replace").splitlines():
            try:
                value = json.loads(line)
                if isinstance(value, dict) and value.get("schema_version") == "1" and "event_id" in value:
                    events.append(value)
            except json.JSONDecodeError:
                pass  # startup text or an incomplete concurrent write
    return events


class Receiver(ThreadingHTTPServer):
    daemon_threads = True

    def __init__(self):
        super().__init__(("127.0.0.1", 0), ReceiverHandler)
        self.failed = threading.Event()
        self.lock = threading.Lock()
        self.events = []

    def snapshot(self):
        with self.lock:
            return list(self.events)


class ReceiverHandler(BaseHTTPRequestHandler):
    def do_POST(self):
        body = self.rfile.read(int(self.headers.get("Content-Length", "0")))
        if self.server.failed.is_set():
            self.send_response(503)
        else:
            batch = json.loads(body)
            with self.server.lock:
                self.server.events.extend(batch["events"])
            self.send_response(204)
        self.end_headers()

    def log_message(self, *_args):
        pass


class Gateway:
    def __init__(self, binary, directory, receiver, name, enabled=True, rate=1):
        self.directory = directory
        self.name = name
        self.stdout = directory / f"{name}-stdout.log"
        self.audit_file = directory / f"{name}-audit.jsonl"
        with socket.socket() as sock:
            sock.bind(("127.0.0.1", 0))
            port = sock.getsockname()[1]
        self.url = f"http://127.0.0.1:{port}"
        config = {
            "server": {"http": {"address": f"127.0.0.1:{port}"}},
            "backends": [{"name": "mock", "type": "mock", "enabled": True}],
            "auth": {"providers": [{"type": "apikey", "keys": [API_KEY]}]},
            "rateLimit": {"enabled": False},
            "observability": {"metrics": {"enabled": True, "prefix": "e2bgw"}},
            "audit": {
                "enabled": enabled, "sampleRate": rate, "queueSize": 8,
                "batchSize": 1, "flushInterval": "50ms", "writeTimeout": "500ms",
                "shutdownTimeout": "2s", "sinks": {
                    "stdout": {"enabled": True},
                    "file": {"enabled": True, "path": str(self.audit_file), "maxSizeMB": 1, "maxBackups": 2},
                    "webhook": {"enabled": True, "url": f"http://127.0.0.1:{receiver.server_port}/events", "timeout": "200ms", "maxRetries": 3},
                },
            },
        }
        # JSON is valid YAML and avoids an additional Python YAML dependency.
        config_path = directory / f"{name}-config.yaml"
        config_path.write_text(json.dumps(config, indent=2), encoding="utf-8")
        env = {key: value for key, value in os.environ.items() if not key.upper().startswith("E2BGW_")}
        self.out = self.stdout.open("wb")
        self.err = (directory / f"{name}-stderr.log").open("wb")
        self.process = subprocess.Popen(
            [str(binary), "serve", "--config", str(config_path)], cwd=ROOT,
            stdout=self.out, stderr=self.err, env=env,
        )

    def request(self, method, path, body=None, key=API_KEY, expected=200):
        data = None if body is None else json.dumps(body).encode()
        request = Request(self.url + path, data=data, method=method,
                          headers={"X-API-Key": key, "Content-Type": "application/json"})
        try:
            response = OPENER.open(request, timeout=getattr(self, "request_timeout", 3))
        except HTTPError as error:
            response = error
        with response:
            payload = response.read().decode()
            check(response.status == expected, f"{method} {path}: expected {expected}, got {response.status}: {payload}")
            return payload

    def ready(self):
        check(self.process.poll() is None, f"gateway exited; inspect {self.directory}")
        try:
            self.request("GET", "/readyz")
            return True
        except (URLError, TimeoutError):
            return False

    def close(self):
        if self.process.poll() is None:
            if os.name == "nt":
                self.process.terminate()
            else:
                self.process.send_signal(signal.SIGTERM)
            try:
                self.process.wait(timeout=8)
            except subprocess.TimeoutExpired:
                self.process.kill()
                self.process.wait()
        self.out.close()
        self.err.close()


def smoke(binary, directory, receiver):
    gateway = Gateway(binary, directory, receiver, "all-sinks")
    try:
        wait_for(gateway.ready, "gateway readiness timeout")
        created = json.loads(gateway.request("POST", "/sandboxes", {"templateID": "base", "envVars": {"SECRET": SECRET}}, expected=201))
        sandbox_id = created["sandboxID"]
        gateway.request("POST", f"/sandboxes/{sandbox_id}/code", {"code": f"print('{SECRET}')", "language": "python"})
        gateway.request("POST", f"/sandboxes/{sandbox_id}/files", {"path": "/tmp/audit.txt", "content": SECRET}, expected=204)
        gateway.request("DELETE", f"/sandboxes/{sandbox_id}", expected=204)
        gateway.request("POST", "/sandboxes?token=query-secret", {}, key="invalid-secret-key", expected=401)

        def delivered():
            return len(events_from(gateway.audit_file)) >= 5 and len(events_from(gateway.stdout)) >= 5 and len(receiver.snapshot()) >= 5

        wait_for(delivered, "three sinks did not receive the lifecycle events")
        file_events = events_from(gateway.audit_file)
        expected_ids = {event["event_id"] for event in file_events}
        for received in (events_from(gateway.stdout), receiver.snapshot()):
            check(expected_ids == {event["event_id"] for event in received}, "sink event IDs differ")
        for action in ("create", "exec", "write", "kill"):
            check(any(event["action"] == action and event.get("resource_id") == sandbox_id for event in file_events), f"missing action {action}")
        check(any(event["status"] == 401 for event in file_events), "missing auth rejection")
        serialized = json.dumps(file_events)
        for secret in (API_KEY, SECRET, "query-secret", "invalid-secret-key"):
            check(secret not in serialized, f"audit leaked {secret}")
        print("PASS: three sinks, matching event IDs, lifecycle chain, auth rejection, redaction")

        receiver.failed.set()
        started = time.monotonic()
        for _ in range(40):
            gateway.request("POST", "/sandboxes", key="wrong", expected=401)
        elapsed = time.monotonic() - started

        def dropped():
            metrics = gateway.request("GET", "/metrics")
            return 'reason="queue_full",sink="webhook"' in metrics

        wait_for(dropped, "webhook queue did not overflow")
        wait_for(lambda: len(events_from(gateway.audit_file)) >= 45, "file sink stopped during webhook outage")
        wait_for(lambda: len(events_from(gateway.stdout)) >= 45, "stdout sink stopped during webhook outage")
        (directory / "metrics-outage.prom").write_text(gateway.request("GET", "/metrics"), encoding="utf-8")
        print(f"PASS: webhook 503 isolation and bounded queue overflow (40 requests: {elapsed:.2f}s)")
        receiver.failed.clear()
    finally:
        gateway.close()
        receiver.failed.clear()

    for name, enabled, rate in (("disabled", False, 1), ("sample-zero", True, 0)):
        before = len(receiver.snapshot())
        gateway = Gateway(binary, directory, receiver, name, enabled, rate)
        try:
            wait_for(gateway.ready, "gateway readiness timeout")
            gateway.request("POST", "/sandboxes", {"templateID": "base"}, expected=201)
            time.sleep(0.3)  # several flush intervals; negative assertion
        finally:
            gateway.close()
        check(not events_from(gateway.audit_file), f"{name}: file unexpectedly contains events")
        check(not events_from(gateway.stdout), f"{name}: stdout unexpectedly contains events")
        check(before == len(receiver.snapshot()), f"{name}: webhook unexpectedly received events")
        print(f"PASS: {name}")


def external_smoke(args):
    """Create and remove only this test's sandbox on an existing gateway."""
    gateway = Gateway.__new__(Gateway)
    gateway.url = args.gateway_url.rstrip("/")
    gateway.request_timeout = args.timeout
    key = os.environ.get("E2B_API_KEY", "")
    gateway.request("GET", "/readyz", key=key)
    before = {e["event_id"] for e in events_from(args.audit_file)} if args.audit_file else set()
    sandbox_id = None
    succeeded = False
    try:
        created = json.loads(gateway.request("POST", "/sandboxes", {
            "templateID": args.template, "timeout": args.sandbox_timeout,
            "envVars": {"AUDIT_SMOKE_SECRET": SECRET},
        }, key=key, expected=201))
        sandbox_id = created["sandboxID"]
        print(f"PASS: real sandbox created: {sandbox_id}", flush=True)
        if args.startup_delay:
            print(f"Waiting {args.startup_delay:g}s before probing execd", flush=True)
            time.sleep(args.startup_delay)
        result = json.loads(gateway.request("POST", f"/sandboxes/{sandbox_id}/commands", {
            "command": "printf audit-smoke-ok",
        }, key=key))
        check(result.get("exitCode") == 0 and "audit-smoke-ok" in result.get("stdout", ""),
              f"command did not execute successfully: {json.dumps(result)}")
        print("PASS: command exit code and output verified", flush=True)
        gateway.request("POST", f"/sandboxes/{sandbox_id}/files", {
            "path": "/tmp/audit-smoke.txt", "content": SECRET,
        }, key=key, expected=204)
        print("PASS: file write request completed", flush=True)
        succeeded = True
    finally:
        if sandbox_id:
            if args.keep_on_failure and not succeeded:
                print(f"DIAGNOSTIC: sandbox retained: {sandbox_id}; expires after configured lifetime "
                      f"({args.sandbox_timeout}s from creation). Delete it through DELETE "
                      f"/sandboxes/{sandbox_id} when finished.", flush=True)
            else:
                gateway.request("DELETE", f"/sandboxes/{sandbox_id}", key=key, expected=204)
                print(f"PASS: test sandbox removed: {sandbox_id}", flush=True)
    if not args.audit_file:
        print("Business requests passed. Audit delivery NOT verified: supply --audit-file pointing to the gateway's JSONL sink.")
        return

    def chain():
        return [e for e in events_from(args.audit_file)
                if e["event_id"] not in before and e.get("resource_id") == sandbox_id]

    wait_for(lambda: {e.get("action") for e in chain()} >= {"create", "exec", "write", "kill"},
             "audit lifecycle chain not found; enable audit/file sink and verify the file path", timeout=args.timeout)
    captured = chain()
    check(all(e["status"] < 400 for e in captured), "audit contains failed requests")
    check(all(e.get("backend") for e in captured), "audit backend metadata missing")
    serialized = json.dumps(captured)
    check(SECRET not in serialized, "audit leaked request content")
    if key:
        check(key not in serialized, "audit leaked API key")
    print(f"PASS: file audit lifecycle, backend metadata and redaction ({len(captured)} events)")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--output-dir", type=Path, help="parent directory for a new isolated artifact directory")
    parser.add_argument("--binary", type=Path, help="use an existing gateway executable instead of building")
    parser.add_argument("--gateway-url", help="test an existing gateway instead of starting a mock gateway")
    parser.add_argument("--template", default="base", help="template for existing-gateway mode")
    parser.add_argument("--audit-file", type=Path, help="existing gateway's local JSONL sink path")
    parser.add_argument("--timeout", type=float, default=120, help="real-backend request and audit wait timeout in seconds")
    parser.add_argument("--startup-delay", type=float, default=0, help="wait before command probe in existing-gateway mode (0-60 seconds)")
    parser.add_argument("--sandbox-timeout", type=int, default=120, help="sandbox lifetime in seconds for existing-gateway mode")
    parser.add_argument("--keep-on-failure", action="store_true", help="retain failed sandbox until its timeout for backend diagnostics")
    args = parser.parse_args()
    if not 0 <= args.startup_delay <= 60 or args.sandbox_timeout <= args.startup_delay or args.timeout <= 0:
        parser.error("startup-delay must be 0-60, sandbox-timeout must exceed startup-delay, and timeout must be positive")
    if args.gateway_url:
        external_smoke(args)
        return
    if args.output_dir:
        args.output_dir.mkdir(parents=True, exist_ok=True)
    directory = Path(tempfile.mkdtemp(prefix="audit-smoke-", dir=args.output_dir)).resolve()
    print(f"Artifacts: {directory}", flush=True)
    binary = args.binary.resolve() if args.binary else directory / ("e2bgateway.exe" if os.name == "nt" else "e2bgateway")
    if not args.binary:
        subprocess.run(["go", "build", "-o", str(binary), "./cmd/e2bgateway"], cwd=ROOT, check=True, timeout=300)
    receiver = Receiver()
    thread = threading.Thread(target=receiver.serve_forever, daemon=True)
    thread.start()
    try:
        smoke(binary, directory, receiver)
        (directory / "webhook-events.json").write_text(json.dumps(receiver.snapshot(), indent=2), encoding="utf-8")
        print("All audit smoke checks passed.")
    finally:
        receiver.shutdown()
        receiver.server_close()
        thread.join(timeout=3)


if __name__ == "__main__":
    try:
        main()
    except (RuntimeError, TimeoutError, OSError, subprocess.SubprocessError) as error:
        print(f"FAIL: {error}", file=sys.stderr)
        sys.exit(1)
