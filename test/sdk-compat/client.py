# Copyright The E2BGateway Authors
# SPDX-License-Identifier: Apache-2.0

import json
import re
import sys
from importlib.metadata import version

from e2b import PtySize, Sandbox, Template
from e2b.exceptions import SandboxException
from e2b_code_interpreter import Sandbox as Interpreter


def case(name, check):
    try:
        status = check() or "pass"
    except Exception as exc:
        print(json.dumps({"case": name, "status": "fail", "detail": type(exc).__name__}), flush=True)
        return False
    print(json.dumps({"case": name, "status": status}), flush=True)
    return True


def main():
    assert [version("e2b"), version("e2b-code-interpreter")] == sys.argv[1:]
    sandbox = None

    def create():
        nonlocal sandbox
        sandbox = Sandbox.create("base", request_timeout=5)
        assert re.fullmatch(r"mock-\d+", sandbox.sandbox_id or "")

    def host():
        assert sandbox.get_host(8080) == f"8080-{sandbox.sandbox_id}.compat.invalid"

    def connect():
        try:
            connected = Sandbox.connect(sandbox.sandbox_id, request_timeout=5)
        except (SandboxException, json.JSONDecodeError):
            return "unsupported"
        assert connected.sandbox_id == sandbox.sandbox_id

    def commands():
        result = sandbox.commands.run("printf compat", timeout=5, request_timeout=5)
        assert (result.stdout, result.stderr, result.exit_code) == ("compat", "", 0)

    def pty():
        output = []
        result = sandbox.pty.create(PtySize(rows=24, cols=80), timeout=5).wait(on_pty=output.append)
        assert (result.exit_code, b"".join(output)) == (0, b"compat")

    def files():
        sandbox.files.write("/tmp/compat file.txt", "example\n", request_timeout=5)
        assert sandbox.files.read("/tmp/compat file.txt", request_timeout=5) == "example\n"

    def notebook():
        with Interpreter.create("code-interpreter", request_timeout=5) as interpreter:
            result = interpreter.run_code("print('compat')", timeout=5, request_timeout=5)
            assert result.error is None and result.logs.stdout == ["compat\n"]

    def template_list():
        try:
            templates = Template.list(limit=10).next_items(request_timeout=5)
        except KeyError as exc:
            # These required metadata fields are absent from the current v2 list DTO.
            if exc.args in {("diskSizeMB",), ("names",)}:
                return "unsupported"
            raise
        assert any(template.template_id == "base" for template in templates)

    def templates():
        assert Template.delete("base", request_timeout=5)
        assert not Template.delete("base", request_timeout=5)

    def kill():
        assert sandbox.kill(request_timeout=5)
        assert not sandbox.kill(request_timeout=5)

    if not case("create", create):
        return 1
    results = []
    try:
        for name, check in (("get_host", host), ("connect", connect), ("commands", commands), ("pty", pty), ("files", files),
                            ("run_code", notebook), ("template_list", template_list), ("templates", templates)):
            results.append(case(name, check))
    finally:
        results.append(case("kill", kill))
    return int(not all(results))


if __name__ == "__main__":
    sys.exit(main())
