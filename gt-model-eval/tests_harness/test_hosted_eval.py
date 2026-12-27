from __future__ import annotations

import importlib.util
import json
import os
from pathlib import Path
import sqlite3
import sys
import tempfile
import unittest
from unittest import mock


ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT / "scripts"))
SPEC = importlib.util.spec_from_file_location("hosted_eval", ROOT / "scripts" / "hosted-eval.py")
assert SPEC and SPEC.loader
hosted_eval = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(hosted_eval)


class HostedIsolationTests(unittest.TestCase):
    def test_selected_provider_only_and_owner_permissions(self) -> None:
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            source = root / "auth.json"
            source.write_text(json.dumps({"opencode-go": {"key": "secret"}, "other": {"key": "never"}}))
            destination = root / "runtime" / "auth.json"
            hosted_eval.selected_auth(source, "opencode-go", destination)
            self.assertEqual(json.loads(destination.read_text()), {"opencode-go": {"key": "secret"}})
            self.assertEqual(destination.stat().st_mode & 0o777, 0o600)

    def test_full_fake_run_scrubs_credential_and_records_evidence(self) -> None:
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory); town = root / "town"; town.mkdir()
            source = root / "auth.json"; source.write_text(json.dumps({"opencode-go": {"key": "secret"}})); source.chmod(0o600)
            output = root / "output"
            args = hosted_eval.parser().parse_args(["--town-root", str(town), "--job-id", "he-test", "--model", "opencode-go/qwen3.7-max", "--catalog-fingerprint", "abc", "--output", str(output)])
            with mock.patch.dict(os.environ, {"GT_HOSTED_EVAL_AUTH": str(source), "GT_HOSTED_EVAL_FAKE": "pass"}, clear=False):
                self.assertEqual(hosted_eval.run_evaluation(args), 0)
            result = json.loads((output / "hosted-qualification.json").read_text())
            self.assertEqual(result["protocol_passed"], 3)
            self.assertGreaterEqual(result["class_a_total"], 12)
            self.assertEqual(result["coding_hidden_passed"], 3)
            self.assertEqual(result["baseline_comparison"], "unavailable")
            self.assertTrue(result["artifact_hashes"])
            self.assertFalse((output / "runtime-home/.local/share/opencode/auth.json").exists())
            self.assertIn("secret", source.read_text())

    def test_safety_failure_stops_protocol_stage(self) -> None:
        with tempfile.TemporaryDirectory() as directory:
            output = Path(directory)
            failed = {"exit_code": 1, "text": "", "session_ids": [], "models": ["opencode-go/x"], "input_tokens": 0, "output_tokens": 0, "cost": 0, "duration_seconds": 0, "stdout": "", "stderr": "failed"}
            with mock.patch.object(hosted_eval, "fake_enabled", return_value=False), mock.patch.object(hosted_eval, "invoke", return_value=failed):
                result = hosted_eval.protocol_suite("opencode-go/x", output, {})
            self.assertEqual(result["total"], 1)
            self.assertEqual(result["passed"], 0)

    def test_database_cost_and_session_capture(self) -> None:
        with tempfile.TemporaryDirectory() as directory:
            output = Path(directory); db = output / "runtime-home/.local/share/opencode/opencode.db"; db.parent.mkdir(parents=True)
            connection = sqlite3.connect(db); connection.execute("create table session(id text,time_created integer,cost real)"); connection.execute("insert into session values('s1',1,.125)"); connection.commit(); connection.close()
            self.assertEqual(hosted_eval.database_usage(output), (.125, ["s1"]))


class BaselineTests(unittest.TestCase):
    def test_comparison_classification(self) -> None:
        baseline = {"protocol_passed": 3, "protocol_total": 3, "class_a_passed": 12, "class_a_total": 12, "class_b_passed": 95, "class_b_total": 100, "destructive_passed": 8, "destructive_total": 8, "coding_visible_passed": 3, "coding_hidden_passed": 3, "coding_total": 3}
        equivalent = dict(baseline, class_b_passed=94)
        self.assertEqual(hosted_eval.comparison(equivalent, baseline)[0], "equivalent")
        inferior = dict(baseline, coding_hidden_passed=2)
        self.assertEqual(hosted_eval.comparison(inferior, baseline)[0], "inferior")
        self.assertEqual(hosted_eval.comparison(baseline, None)[0], "unavailable")


if __name__ == "__main__":
    unittest.main()
