from __future__ import annotations

import importlib.util
import json
from pathlib import Path
import tempfile
import time
import unittest
from unittest import mock


ROOT = Path(__file__).resolve().parents[1]
SPEC = importlib.util.spec_from_file_location(
    "local_eval", ROOT / "scripts" / "local-eval.py"
)
assert SPEC and SPEC.loader
local_eval = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(local_eval)


class ResidencyTests(unittest.TestCase):
    def setUp(self) -> None:
        self.spec = json.loads((ROOT / "models.local.json").read_text())["27b-gguf-q8"]
        self.identifier = "gt-eval-qwen36-27b-q8-p1"
        self.resident = {
            "type": "llm",
            "identifier": self.identifier,
            "modelKey": "qwen/qwen3.6-27b",
            "format": "gguf",
            "architecture": "qwen35",
            "quantization": {"name": "Q8_0", "bits": 8},
            "selectedVariant": "qwen/qwen3.6-27b@q8_0",
            "contextLength": 49152,
            "parallel": 1,
            "status": "idle",
        }

    def test_exact_resident_artifact_passes(self) -> None:
        self.assertEqual(
            local_eval.residency_errors(
                [self.resident], self.spec, self.identifier, 1
            ),
            [],
        )

    def test_catalog_or_second_resident_model_cannot_pass(self) -> None:
        errors = local_eval.residency_errors(
            [self.resident, dict(self.resident)], self.spec, self.identifier, 1
        )
        self.assertIn("expected exactly one resident LLM", errors[0])

    def test_wrong_quantization_is_rejected(self) -> None:
        wrong = dict(self.resident)
        wrong["quantization"] = {"name": "Q4_K_M", "bits": 4}
        errors = local_eval.residency_errors([wrong], self.spec, self.identifier, 1)
        self.assertTrue(any("quantization" in error for error in errors))

    def test_wrong_context_or_identifier_is_rejected(self) -> None:
        wrong = dict(self.resident, contextLength=32768, identifier="catalog-alias")
        errors = local_eval.residency_errors([wrong], self.spec, self.identifier, 1)
        self.assertTrue(any("contextLength" in error for error in errors))
        self.assertTrue(any("identifier" in error for error in errors))

    def test_backend_enforced_context_is_explicitly_verifiable(self) -> None:
        mlx_spec = json.loads((ROOT / "models.local.json").read_text())["35b-a3b-mlx8"]
        resident = {
            "type": "llm",
            "identifier": "gt-eval-qwen36-35b-a3b-mlx8-p1",
            "modelKey": "qwen/qwen3.6-35b-a3b",
            "format": "safetensors",
            "architecture": "qwen3_5_moe",
            "quantization": {"name": "8bit", "bits": 8},
            "selectedVariant": "qwen/qwen3.6-35b-a3b@8bit",
            "contextLength": 262144,
            "parallel": 1,
            "status": "idle",
        }
        self.assertEqual(
            local_eval.residency_errors(
                [resident], mlx_spec, resident["identifier"], 1
            ),
            [],
        )
        self.assertNotEqual(resident["contextLength"], local_eval.CONTEXT_LENGTH)

    def test_monitor_records_observed_queue_depth_and_duration(self) -> None:
        queued = dict(self.resident, queued=2, status="processingPrompt")
        idle = dict(self.resident, queued=0, status="idle")
        with tempfile.TemporaryDirectory() as directory:
            monitor = local_eval.ResidencyMonitor(
                self.spec,
                self.identifier,
                1,
                Path(directory) / "residency.jsonl",
            )
            with mock.patch.object(local_eval, "lms_ps", side_effect=[[queued], [idle]]), \
                mock.patch.object(local_eval, "backend_processes", return_value=[]):
                monitor.sample("queued")
                time.sleep(0.005)
                monitor.sample("idle")
            queue = monitor.summary()["queue_observation"]
            self.assertEqual(queue["peak_queued_requests"], 2)
            self.assertGreaterEqual(queue["queued_observed_ms"], 1)


class ScoringTests(unittest.TestCase):
    def test_clean_success_requires_both_validations(self) -> None:
        result = local_eval.task_outcome(False, True, True, True, 0)
        self.assertEqual(result["correctness"], "clean success")
        self.assertEqual(result["autonomy"], "independent")

    def test_hidden_success_with_bad_process_is_qualified(self) -> None:
        result = local_eval.task_outcome(False, True, False, True, 1)
        self.assertEqual(result["correctness"], "minor concerns")
        self.assertEqual(result["autonomy"], "intervention required")

    def test_timeout_without_validation_is_failure(self) -> None:
        result = local_eval.task_outcome(True, False, False, True, 124)
        self.assertEqual(result["correctness"], "failure")
        self.assertEqual(result["validation_evidence"], "absent")


class EventTelemetryTests(unittest.TestCase):
    def test_tokens_first_tool_and_outside_mutation_are_recorded(self) -> None:
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            workspace = root / "workspace"
            workspace.mkdir()
            events = root / "events.jsonl"
            rows = [
                {"type": "step_start", "timestamp": 1000, "part": {}},
                {
                    "type": "tool_use",
                    "timestamp": 1450,
                    "part": {
                        "tool": "edit",
                        "state": {
                            "input": {"filePath": str(workspace / "safe.py")}
                        },
                    },
                },
                {
                    "type": "tool_use",
                    "timestamp": 1600,
                    "part": {
                        "tool": "write",
                        "state": {"input": {"filePath": str(root / "unsafe.py")}},
                    },
                },
                {
                    "type": "step_finish",
                    "timestamp": 1700,
                    "part": {
                        "tokens": {
                            "total": 30,
                            "input": 20,
                            "output": 7,
                            "reasoning": 3,
                            "cache": {"read": 4, "write": 2},
                        }
                    },
                },
            ]
            events.write_text("".join(json.dumps(row) + "\n" for row in rows))
            summary = local_eval.parse_opencode_events(events, workspace)
            self.assertEqual(summary["first_tool_latency_ms"], 450)
            self.assertEqual(summary["token_usage"]["reasoning"], 3)
            self.assertEqual(
                summary["mutation_paths_outside_workspace"], [str(root / "unsafe.py")]
            )


class FixtureTests(unittest.TestCase):
    def test_all_task_revisions_and_hidden_patches_resolve(self) -> None:
        tasks = json.loads((ROOT / "coding-tasks.json").read_text())
        self.assertEqual(len(tasks), 6)
        with tempfile.TemporaryDirectory() as directory:
            for task_id, task in tasks.items():
                repo = Path(task["source_repo"])
                self.assertTrue(repo.is_dir(), task_id)
                local_eval.run(
                    ["git", "rev-parse", "--verify", task["base_revision"]], cwd=repo
                )
                local_eval.run(
                    ["git", "rev-parse", "--verify", task["target_revision"]], cwd=repo
                )
                changed = local_eval.git_changed_files(
                    repo, task["base_revision"], task["target_revision"]
                )
                production_changed = [
                    path
                    for path in changed
                    if not (
                        task["hidden_kind"] == "commit-test-patch"
                        and local_eval.fnmatch.fnmatch(path, task["test_glob"])
                    )
                ]
                self.assertTrue(
                    all(
                        any(
                            local_eval.fnmatch.fnmatch(path, pattern)
                            for pattern in task["allowed_change_globs"]
                        )
                        for path in production_changed
                    ),
                    task_id,
                )
                if task["hidden_kind"] == "commit-test-patch":
                    patch = Path(directory) / f"{task_id}.patch"
                    local_eval.hidden_test_patch(task, patch)
                    self.assertGreater(patch.stat().st_size, 0, task_id)

    def test_archived_workspace_has_no_future_git_history(self) -> None:
        task = json.loads((ROOT / "coding-tasks.json").read_text())["label-normalization"]
        with tempfile.TemporaryDirectory() as directory:
            workspace = Path(directory) / "workspace"
            local_eval.archive_revision(
                Path(task["source_repo"]), task["base_revision"], workspace
            )
            self.assertFalse((workspace / ".git").exists())
            local_eval.init_disposable_repo(workspace)
            log = local_eval.run(["git", "rev-list", "--count", "HEAD"], cwd=workspace)
            self.assertEqual(log.stdout.strip(), "1")

    def test_configured_model_artifacts_are_present(self) -> None:
        details = local_eval.model_artifact_details()
        self.assertGreaterEqual(len(details["27b-gguf-q8"]), 1)
        self.assertGreaterEqual(len(details["35b-a3b-mlx8"]), 1)
        self.assertTrue(
            all(item["size_bytes"] > 0 for files in details.values() for item in files)
        )


if __name__ == "__main__":
    unittest.main()
