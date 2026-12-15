# Copyright The E2BGateway Authors
# SPDX-License-Identifier: Apache-2.0

import contextlib
import importlib.util
import io
import json
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest
from unittest.mock import patch


spec = importlib.util.spec_from_file_location("sdk_compat", Path(__file__).with_name("sdk-compat.py"))
sdk_compat = importlib.util.module_from_spec(spec)
spec.loader.exec_module(sdk_compat)


class SDKCompatTests(unittest.TestCase):
    def test_reported_version_changes(self):
        with tempfile.TemporaryDirectory() as directory:
            previous = Path(directory) / "previous.json"
            current = Path(directory) / "current.json"
            old_slots = [{"language": language, "track": track, "sdk": "2.0.0", "interpreter": "1.0.0"}
                         for language in sdk_compat.PACKAGES for track in sdk_compat.TRACKS]
            new_slots = [dict(slot) for slot in reversed(old_slots)]
            new_slots[0]["interpreter"] = "1.1.0"
            new_slots[-1]["sdk"] = "2.1.0"
            current.write_text(json.dumps({"include": new_slots}), encoding="utf-8")

            self.assertEqual(sdk_compat.version_changes(previous, current), [])
            previous.write_text(json.dumps({"include": old_slots}), encoding="utf-8")
            self.assertCountEqual(sdk_compat.version_changes(previous, current), [
                "python latest e2b: 2.0.0 -> 2.1.0",
                "javascript previous @e2b/code-interpreter: 1.0.0 -> 1.1.0",
            ])
            previous.write_text(json.dumps({"include": list(reversed(new_slots))}), encoding="utf-8")
            self.assertEqual(sdk_compat.version_changes(previous, current), [])

    def test_invalid_version_cannot_become_an_actions_command(self):
        with tempfile.TemporaryDirectory() as directory:
            plan = Path(directory) / "plan.json"
            slots = [{"language": language, "track": track, "sdk": "2.0.0", "interpreter": "1.0.0"}
                     for language in sdk_compat.PACKAGES for track in sdk_compat.TRACKS]
            slots[0]["sdk"] = "2.0.0\n::notice::unexpected"
            plan.write_text(json.dumps({"include": slots}), encoding="utf-8")
            with self.assertRaises(ValueError):
                sdk_compat.version_changes(plan, plan)

    def test_run_always_enables_race_detection(self):
        with tempfile.TemporaryDirectory() as directory:
            args = ["sdk-compat.py", "run", "--language", "python", "--track", "latest",
                    "--sdk", "2.0.0", "--interpreter", "1.0.0", "--output", directory]
            with (patch.object(sys, "argv", args),
                  patch.object(sdk_compat, "prepare", return_value=("python", "client.py")),
                  patch.object(sdk_compat.subprocess, "run", return_value=subprocess.CompletedProcess([], 1, "")) as run,
                  contextlib.redirect_stdout(io.StringIO())):
                self.assertEqual(sdk_compat.main(), 1)
            self.assertIn("-race", run.call_args.args[0])
