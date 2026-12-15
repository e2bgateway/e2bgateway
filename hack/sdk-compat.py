# Copyright The E2BGateway Authors
# SPDX-License-Identifier: Apache-2.0

"""Resolve, run and report the official SDK compatibility matrix."""

import argparse
import concurrent.futures
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import sys
import tempfile
from urllib.request import urlopen

ROOT = Path(__file__).resolve().parents[1]
PACKAGES = {
    "python": ("e2b", "e2b-code-interpreter"),
    "javascript": ("e2b", "@e2b/code-interpreter"),
}
TRACKS = ("latest", "previous")
VERSION = re.compile(r"[0-9]+\.[0-9]+\.[0-9]+")
SDK_CASES = ("create", "kill", "get_host", "connect", "commands", "pty", "files", "run_code", "template_list", "templates")
PROTOCOL_CASES = ("warm_pools", "websocket")


def stable_pair(latest, candidates):
    if not VERSION.fullmatch(latest):
        raise ValueError(f"Expected a stable version, got {latest!r}")
    key = lambda version: tuple(int(part) for part in version.split("."))
    previous = max((v for v in candidates if VERSION.fullmatch(v) and key(v) < key(latest)), key=key)
    return latest, previous


def package_versions(language, name):
    if language == "python":
        url = f"https://pypi.org/pypi/{name}/json"
        with urlopen(url, timeout=30) as response:
            data = json.load(response)
        candidates = [version for version, files in data["releases"].items()
                      if any(not entry["yanked"] for entry in files)]
        latest = data["info"]["version"]
    else:
        url = f"https://registry.npmjs.org/{name.replace('/', '%2F')}"
        with urlopen(url, timeout=30) as response:
            data = json.load(response)
        candidates = [version for version, metadata in data["versions"].items()
                      if not metadata.get("deprecated")]
        latest = data["dist-tags"]["latest"]
    if latest not in candidates:
        raise ValueError(f"{name} latest version {latest!r} is unavailable")
    return stable_pair(latest, candidates)


def resolve():
    with concurrent.futures.ThreadPoolExecutor(max_workers=4) as pool:
        versions = {(language, name): pool.submit(package_versions, language, name)
                    for language, names in PACKAGES.items() for name in names}
        return [{"language": language, "track": track,
                 "sdk": versions[language, names[0]].result()[index],
                 "interpreter": versions[language, names[1]].result()[index]}
                for language, names in PACKAGES.items() for index, track in enumerate(TRACKS)]


def prepare(language, versions, folder, install):
    names = PACKAGES[language]
    if language == "python":
        executable = folder / ("Scripts/python.exe" if os.name == "nt" else "bin/python")
        if install:
            subprocess.run([sys.executable, "-m", "venv", str(folder)], check=True, timeout=120)
            specs = [f"{name}=={version}" for name, version in zip(names, versions, strict=True)]
            subprocess.run([str(executable), "-m", "pip", "install", "--only-binary=:all:", *specs],
                           check=True, timeout=180)
        return str(executable), ROOT / "test/sdk-compat/client.py"
    if install:
        npm = shutil.which("npm.cmd" if os.name == "nt" else "npm")
        if npm is None:
            raise RuntimeError("npm is required to install the JavaScript SDK")
        specs = [f"{name}@{version}" for name, version in zip(names, versions, strict=True)]
        subprocess.run([npm, "install", "--prefix", str(folder), "--save-exact", "--ignore-scripts",
                        "--no-audit", "--no-fund", *specs], check=True, timeout=180)
    script = folder / "client.cjs"
    shutil.copyfile(ROOT / "test/sdk-compat/client.cjs", script)
    return "node", script


def parse_output(log):
    results = {}
    for line in log.splitlines():
        event = json.loads(line)
        test = event.get("Test", "")
        raw = event.get("Output", "").strip()
        if test == "TestSDKCompatibility/contract" and raw.startswith('{"case":'):
            result = json.loads(raw)
            case, status = result["case"], result["status"]
            if case not in SDK_CASES or case in results or status not in {"pass", "fail", "unsupported"}:
                raise ValueError(f"Invalid case result: {case!r}, {status!r}")
            if status == "unsupported" and case not in {"connect", "template_list"}:
                raise ValueError(f"Unexpected unsupported case: {case!r}")
            results[case] = status
        if test.startswith("TestSDKCompatibilityGatewayProtocols/") and event["Action"] in {"pass", "fail"}:
            results[test.split("/")[1]] = event["Action"]
        if test == "TestSDKCompatibility/renamed_sandbox_id" and event["Action"] in {"pass", "fail"}:
            results["response_field_guard"] = event["Action"]
    return results


def run(args):
    versions = (args.sdk, args.interpreter)
    if not all(VERSION.fullmatch(version) for version in versions):
        raise ValueError("Both SDK versions must be exact stable releases")
    slot = {"language": args.language, "track": args.track, "sdk": args.sdk,
            "interpreter": args.interpreter, "backend": "mock", "cases": {}, "passed": False}
    args.output.mkdir(parents=True, exist_ok=True)
    try:
        with tempfile.TemporaryDirectory(prefix="e2bgateway-sdk-") as temp:
            executable, client = prepare(args.language, versions, args.environment or Path(temp),
                                         install=args.environment is None)
            env = {**os.environ, "SDK_COMPAT_CLIENT": str(client), "SDK_COMPAT_EXECUTABLE": executable,
                   "SDK_COMPAT_VERSIONS": " ".join(versions)}
            command = ["go", "test", "-race", "-json", "-tags=sdkcompat", "-count=1", "-timeout=90s",
                       "-run=^TestSDKCompatibility", "./internal/server"]
            try:
                proc = subprocess.run(command, cwd=ROOT, env=env, stdout=subprocess.PIPE,
                                      text=True, encoding="utf-8", errors="replace", timeout=480)
            except subprocess.TimeoutExpired as error:
                output = error.stdout or ""
                if isinstance(output, bytes):
                    output = output.decode("utf-8", errors="replace")
                (args.output / "wire.jsonl").write_text(output, encoding="utf-8")
                print(f"Go SDK compatibility test timed out after {error.timeout} seconds", file=sys.stderr)
                return 1
            (args.output / "wire.jsonl").write_text(proc.stdout, encoding="utf-8")
            slot["cases"] = parse_output(proc.stdout)
            expected = set(SDK_CASES + PROTOCOL_CASES + ("response_field_guard",))
            slot["passed"] = proc.returncode == 0 and expected == slot["cases"].keys() and all(
                status != "fail" for status in slot["cases"].values())
    finally:
        (args.output / "result.json").write_text(json.dumps(slot, indent=2) + "\n", encoding="utf-8")
        print(json.dumps(slot, indent=2))
    return 0 if slot["passed"] else 1


def load_plan(path):
    plan = json.loads(path.read_text(encoding="utf-8"))["include"]
    expected_slots = {(language, track) for language in PACKAGES for track in TRACKS}
    if len(plan) != len(expected_slots) or {(s["language"], s["track"]) for s in plan} != expected_slots:
        raise ValueError("Expected the two SDK version tracks in both languages")
    if any(not isinstance(slot[key], str) or not VERSION.fullmatch(slot[key])
           for slot in plan for key in ("sdk", "interpreter")):
        raise ValueError("SDK versions in the matrix must be exact stable releases")
    return plan


def version_changes(previous_path, current_path):
    current = load_plan(current_path)
    if not previous_path.exists():
        return []
    previous = {(slot["language"], slot["track"]): slot for slot in load_plan(previous_path)}
    changes = []
    for slot in current:
        language, track = slot["language"], slot["track"]
        old = previous[language, track]
        for key, package in zip(("sdk", "interpreter"), PACKAGES[language], strict=True):
            if old[key] != slot[key]:
                changes.append(f"{language} {track} {package}: {old[key]} -> {slot[key]}")
    return changes


def report(plan, results_dir, output):
    results = {}
    for planned in plan:
        name = f"sdk-{planned['language']}-{planned['track']}"
        found = results_dir / name / "result.json"
        actual = json.loads(found.read_text(encoding="utf-8")) if found.is_file() else {}
        if any(actual.get(key) != value for key, value in planned.items()):
            actual = {}
        results[name] = actual
    columns = [f"{slot['language']} {slot['track']} ({slot['sdk']} / {slot['interpreter']})" for slot in plan]
    rows = ["# E2BGateway SDK compatibility matrix", "",
            "Generated by CI. Versions are shown as core SDK / code interpreter.", "",
            "| Capability | Backend | " + " | ".join(columns) + " |",
            "|---|---|" + "---|" * len(columns)]
    labels = {"pass": "Pass", "fail": "Fail", "unsupported": "Unsupported"}
    for case in SDK_CASES + PROTOCOL_CASES + ("response_field_guard",):
        cells = [labels.get(result.get("cases", {}).get(case), "No result") for result in results.values()]
        rows.append(f"| `{case}` | mock | " + " | ".join(cells) + " |")
    statuses = ["Pass" if result.get("passed") is True else "Fail" for result in results.values()]
    rows += ["| **Job result** | mock | " + " | ".join(statuses) + " |", "",
             "SDK reconnect uses `POST /v2/sandboxes/{id}/connect`, which currently answers with 404.",
             "Python template listing requires metadata such as `diskSizeMB` and `names` that the gateway does not currently emit.", "",
             "`pty` checks SDK-to-envd PTY start and output frames. Gateway terminal/PTY WebSocket support is tracked in #114.",
             "`templates` covers SDK template deletion. `warm_pools` and `websocket` exercise gateway HTTP/WS directly.",
             "The matrix uses fixture responses for runtime operations. Live backend coverage is in Kind E2E."]
    output.parent.mkdir(parents=True, exist_ok=True)
    output.write_text("\n".join(rows) + "\n", encoding="utf-8")
    return all(result.get("passed") is True for result in results.values())


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest="command", required=True)
    commands.add_parser("resolve")
    job = commands.add_parser("run")
    job.add_argument("--language", choices=PACKAGES, required=True)
    job.add_argument("--track", choices=TRACKS, required=True)
    job.add_argument("--sdk", required=True)
    job.add_argument("--interpreter", required=True)
    job.add_argument("--output", type=Path, required=True)
    job.add_argument("--environment", type=lambda path: Path(path).resolve(), help="Reuse an installed SDK environment")
    versions = commands.add_parser("version-changes")
    versions.add_argument("--previous", type=Path, required=True)
    versions.add_argument("--current", type=Path, required=True)
    summary = commands.add_parser("report")
    summary.add_argument("--plan", type=Path, required=True)
    summary.add_argument("--results", type=Path, required=True)
    summary.add_argument("--output", type=Path, required=True)
    args = parser.parse_args()
    if args.command == "run":
        return run(args)
    if args.command == "resolve":
        print(json.dumps({"include": resolve()}, separators=(",", ":")))
        return 0
    if args.command == "version-changes":
        for change in version_changes(args.previous, args.current):
            print(change)
        return 0
    return 0 if report(load_plan(args.plan), args.results, args.output) else 1


if __name__ == "__main__":
    sys.exit(main())
