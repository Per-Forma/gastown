#!/usr/bin/env python3
"""Residency-aware local model evaluation for Gas Town.

The LM Studio /v1/models endpoint is intentionally never used to decide which
model is resident. Every measured phase is bracketed by, and continuously
sampled with, `lms ps --json`.
"""

from __future__ import annotations

import argparse
import concurrent.futures
import contextlib
import datetime as dt
import fnmatch
import glob
import hashlib
import json
import os
from pathlib import Path
import platform
import re
import secrets
import shlex
import shutil
import sqlite3
import subprocess
import sys
import tarfile
import tempfile
import threading
import time
from typing import Any, Iterable
from urllib import error as urlerror
from urllib import request as urlrequest

sys.path.insert(0, str(Path(__file__).resolve().parent))
import eval_common


ROOT = Path(__file__).resolve().parents[1]
MODELS_FILE = ROOT / "models.local.json"
TASKS_FILE = ROOT / "coding-tasks.json"
OUTPUT_ROOT = ROOT / "output"
REPORTS_ROOT = ROOT / "reports"
BASE_URL = "http://127.0.0.1:1234/v1"
CONTEXT_LENGTH = 49_152
TTL_SECONDS = 14_400
MECHANICAL_REASONING_EFFORT = "low"
SETUP_ROOT = Path("/Users/jarredm/gt-setup")
DEFAULT_NODE_BIN = Path(
    "/Users/jarredm/.cache/codex-runtimes/codex-primary-runtime/dependencies/node/bin"
)
PRODUCTION_FILES = [
    SETUP_ROOT / "opencode.json",
    SETUP_ROOT / "gastown-agents.json",
    SETUP_ROOT / "gt-lmstudio-canary.sh",
]
OPENCODE_DB = Path("/Users/jarredm/.local/share/opencode/opencode.db")


class EvalError(RuntimeError):
    pass


def utc_now() -> str:
    return eval_common.utc_now()


def monotonic_ms() -> int:
    return eval_common.monotonic_ms()


def read_json(path: Path) -> Any:
    return eval_common.read_json(path)


def write_json(path: Path, value: Any) -> None:
    eval_common.write_json(path, value)


def append_jsonl(path: Path, value: Any) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    with path.open("a", encoding="utf-8") as handle:
        handle.write(json.dumps(value, sort_keys=True) + "\n")


def run(
    args: list[str],
    *,
    cwd: Path | None = None,
    env: dict[str, str] | None = None,
    timeout: float | None = None,
    check: bool = True,
    text: bool = True,
) -> subprocess.CompletedProcess[Any]:
    result = subprocess.run(
        args,
        cwd=cwd,
        env=env,
        timeout=timeout,
        check=False,
        capture_output=True,
        text=text,
    )
    if check and result.returncode != 0:
        stderr = result.stderr if text else result.stderr.decode(errors="replace")
        stdout = result.stdout if text else result.stdout.decode(errors="replace")
        raise EvalError(
            f"command failed ({result.returncode}): {shlex.join(args)}\n"
            f"stdout: {stdout[-2000:]}\nstderr: {stderr[-4000:]}"
        )
    return result


def sha256(path: Path) -> str:
    return eval_common.sha256_file(path)


def production_hashes() -> dict[str, str]:
    return {str(path): sha256(path) for path in PRODUCTION_FILES}


def model_artifact_details() -> dict[str, list[dict[str, Any]]]:
    details: dict[str, list[dict[str, Any]]] = {}
    for name, spec in read_json(MODELS_FILE).items():
        paths = sorted(
            {
                Path(match)
                for pattern in spec.get("artifact_globs", [])
                for match in glob.glob(pattern)
            }
        )
        details[name] = [
            {
                "path": str(path),
                "size_bytes": path.stat().st_size,
                "modified_at": dt.datetime.fromtimestamp(
                    path.stat().st_mtime, tz=dt.timezone.utc
                ).isoformat(),
            }
            for path in paths
            if path.is_file()
        ]
    return details


def hardware_details() -> dict[str, Any]:
    def sysctl_value(name: str) -> str:
        return run(["sysctl", "-n", name], check=False).stdout.strip()

    return {
        "cpu": sysctl_value("machdep.cpu.brand_string"),
        "logical_cpus": int(sysctl_value("hw.ncpu") or 0),
        "memory_bytes": int(sysctl_value("hw.memsize") or 0),
        "vm_stat": command_version(["vm_stat"]),
    }


def promptfoo_env(base: dict[str, str] | None = None) -> dict[str, str]:
    env = dict(base or os.environ)
    configured = os.environ.get("GT_EVAL_NODE_BIN")
    node_bin = Path(configured) if configured else DEFAULT_NODE_BIN
    if node_bin.is_dir():
        env["PATH"] = f"{node_bin}:{env.get('PATH', '')}"
    return env


def lms_ps() -> list[dict[str, Any]]:
    result = run(["lms", "ps", "--json"])
    parsed = json.loads(result.stdout)
    if not isinstance(parsed, list):
        raise EvalError("lms ps --json did not return a list")
    return [item for item in parsed if item.get("type") == "llm"]


def quantization_name(model: dict[str, Any]) -> str | None:
    quantization = model.get("quantization")
    return quantization.get("name") if isinstance(quantization, dict) else None


def backend_processes() -> list[dict[str, Any]]:
    """Return LM Studio backend processes and their resident memory.

    RSS is an operational host-memory measure rather than model-only allocation,
    but it is stable, locally observable, and works for both llama.cpp and MLX.
    """
    result = run(["ps", "-axo", "pid=,rss=,command="], check=False)
    processes: list[dict[str, Any]] = []
    for line in result.stdout.splitlines():
        match = re.match(r"\s*(\d+)\s+(\d+)\s+(.*)", line)
        if not match:
            continue
        command = match.group(3)
        is_extension_backend = "/.lmstudio/extensions/backends/" in command
        is_mlx_worker = "/app/.webpack/lib/llmworker.js" in command
        if not (is_extension_backend or is_mlx_worker):
            continue
        command = re.sub(r"(--api-key\s+)\S+", r"\1<redacted>", command)
        processes.append(
            {
                "pid": int(match.group(1)),
                "rss_kib": int(match.group(2)),
                "command": command,
            }
        )
    return processes


def residency_errors(
    models: list[dict[str, Any]],
    model_spec: dict[str, Any],
    identifier: str,
    parallel: int,
) -> list[str]:
    if len(models) != 1:
        return [f"expected exactly one resident LLM, found {len(models)}"]
    actual = models[0]
    expected = model_spec["expected"]
    checks = {
        "identifier": identifier,
        "modelKey": expected["modelKey"],
        "format": expected["format"],
        "architecture": expected["architecture"],
        "selectedVariant": expected["selectedVariant"],
        "contextLength": expected.get("residentContextLength", CONTEXT_LENGTH),
        "parallel": parallel,
    }
    errors: list[str] = []
    for field, wanted in checks.items():
        if actual.get(field) != wanted:
            errors.append(f"{field}={actual.get(field)!r}, expected {wanted!r}")
    actual_quantization = quantization_name(actual)
    if actual_quantization != expected["quantization"]:
        errors.append(
            f"quantization={actual_quantization!r}, expected {expected['quantization']!r}"
        )
    return errors


class ResidencyMonitor:
    def __init__(
        self,
        model_spec: dict[str, Any],
        identifier: str,
        parallel: int,
        output_path: Path,
        interval: float = 1.0,
    ) -> None:
        self.model_spec = model_spec
        self.identifier = identifier
        self.parallel = parallel
        self.output_path = output_path
        self.interval = interval
        self.invalid_samples = 0
        self.sample_count = 0
        self.peak_backend_rss_kib = 0
        self.peak_queued_requests = 0
        self.queued_observed_ms = 0
        self.queue_first_seen_at: str | None = None
        self.queue_last_seen_at: str | None = None
        self._last_queue_sample_ms: int | None = None
        self._last_queued_requests = 0
        self._stats_lock = threading.Lock()
        self._stop = threading.Event()
        self._thread: threading.Thread | None = None

    def sample(self, phase: str = "periodic") -> dict[str, Any]:
        try:
            models = lms_ps()
            errors = residency_errors(models, self.model_spec, self.identifier, self.parallel)
            entry = {
                "timestamp": utc_now(),
                "phase": phase,
                "valid": not errors,
                "errors": errors,
                "resident_models": models,
                "backend_processes": backend_processes(),
            }
        except Exception as exc:  # retain evidence instead of losing the run log
            entry = {
                "timestamp": utc_now(),
                "phase": phase,
                "valid": False,
                "errors": [f"residency probe failed: {exc}"],
                "resident_models": [],
                "backend_processes": [],
            }
        backend_rss = sum(item["rss_kib"] for item in entry["backend_processes"])
        entry["backend_rss_kib"] = backend_rss
        queued_requests = sum(
            int(model.get("queued", 0) or 0) for model in entry["resident_models"]
        )
        entry["queued_requests"] = queued_requests
        sampled_ms = monotonic_ms()
        with self._stats_lock:
            if self._last_queue_sample_ms is not None and self._last_queued_requests:
                self.queued_observed_ms += sampled_ms - self._last_queue_sample_ms
            self._last_queue_sample_ms = sampled_ms
            self._last_queued_requests = queued_requests
            self.peak_queued_requests = max(self.peak_queued_requests, queued_requests)
            if queued_requests:
                if self.queue_first_seen_at is None:
                    self.queue_first_seen_at = entry["timestamp"]
                self.queue_last_seen_at = entry["timestamp"]
            self.peak_backend_rss_kib = max(self.peak_backend_rss_kib, backend_rss)
            self.sample_count += 1
            if not entry["valid"]:
                self.invalid_samples += 1
        append_jsonl(self.output_path, entry)
        return entry

    def assert_valid(self, phase: str) -> dict[str, Any]:
        entry = self.sample(phase)
        if not entry["valid"]:
            raise EvalError(f"invalid model residency during {phase}: {entry['errors']}")
        return entry

    def start(self) -> None:
        if self._thread:
            raise EvalError("residency monitor already started")
        self.assert_valid("monitor-start")

        def loop() -> None:
            while not self._stop.wait(self.interval):
                self.sample()

        self._thread = threading.Thread(target=loop, name="lms-residency", daemon=True)
        self._thread.start()

    def stop(self) -> None:
        if self._thread:
            self._stop.set()
            self._thread.join(timeout=self.interval + 5)
            self.sample("monitor-stop")
            self._thread = None

    def summary(self) -> dict[str, Any]:
        return {
            "samples": self.sample_count,
            "invalid_samples": self.invalid_samples,
            "valid": self.invalid_samples == 0,
            "peak_backend_rss_kib": self.peak_backend_rss_kib,
            "queue_observation": {
                "peak_queued_requests": self.peak_queued_requests,
                "queued_observed_ms": self.queued_observed_ms,
                "first_seen_at": self.queue_first_seen_at,
                "last_seen_at": self.queue_last_seen_at,
            },
            "evidence": str(self.output_path),
        }

    def wait_until_idle(self, phase: str, timeout: float = 120) -> dict[str, Any]:
        deadline = time.monotonic() + timeout
        last: dict[str, Any] = {}
        while time.monotonic() < deadline:
            last = self.assert_valid(phase)
            resident = last["resident_models"][0]
            if resident.get("status") in {"idle", "loaded"} and not resident.get(
                "queued", 0
            ):
                return last
            time.sleep(0.5)
        raise EvalError(f"resident model did not return to idle after {phase}: {last}")


def api_chat(payload: dict[str, Any], timeout: float = 180) -> tuple[dict[str, Any], int]:
    encoded = json.dumps(payload).encode()
    req = urlrequest.Request(
        f"{BASE_URL}/chat/completions",
        data=encoded,
        headers={"Content-Type": "application/json"},
        method="POST",
    )
    started = monotonic_ms()
    try:
        with urlrequest.urlopen(req, timeout=timeout) as response:
            body = response.read()
    except (urlerror.URLError, TimeoutError) as exc:
        raise EvalError(f"LM Studio request failed: {exc}") from exc
    elapsed = monotonic_ms() - started
    try:
        return json.loads(body), elapsed
    except json.JSONDecodeError as exc:
        raise EvalError(f"LM Studio returned non-JSON: {body[:1000]!r}") from exc


def exact_content(response: dict[str, Any]) -> str:
    content = str(response.get("choices", [{}])[0].get("message", {}).get("content") or "")
    content = re.sub(r"<think>[\s\S]*?</think>", "", content)
    return content.strip()


def load_model(
    model_name: str,
    model_spec: dict[str, Any],
    parallel: int,
    block_dir: Path,
) -> tuple[str, dict[str, Any]]:
    identifier = f"{model_spec['api_identifier']}-p{parallel}"
    block_dir.mkdir(parents=True, exist_ok=True)
    before = lms_ps()
    started_utc = utc_now()
    started_ms = monotonic_ms()
    run(["lms", "unload", "--all"], timeout=300)
    unload_deadline = time.monotonic() + 120
    while lms_ps():
        if time.monotonic() >= unload_deadline:
            raise EvalError("timed out waiting for all models to unload")
        time.sleep(1)
    load_result = run(
        [
            "lms",
            "load",
            model_spec["model_key"],
            "--identifier",
            identifier,
            "--context-length",
            str(CONTEXT_LENGTH),
            "--parallel",
            str(parallel),
            "--ttl",
            str(TTL_SECONDS),
            "--yes",
        ],
        timeout=600,
    )
    deadline = time.monotonic() + 300
    actual: list[dict[str, Any]] = []
    errors: list[str] = ["model not yet resident"]
    while time.monotonic() < deadline:
        actual = lms_ps()
        errors = residency_errors(actual, model_spec, identifier, parallel)
        if not errors and actual[0].get("status") in {"idle", "loaded"}:
            break
        time.sleep(1)
    if errors:
        raise EvalError(f"loaded model did not match requested artifact: {errors}")
    load_ms = monotonic_ms() - started_ms
    load_record = {
        "model_name": model_name,
        "requested_model_key": model_spec["model_key"],
        "requested_identifier": identifier,
        "requested_context_length": CONTEXT_LENGTH,
        "applied_context_length": actual[0].get("contextLength"),
        "context_control_deviation": actual[0].get("contextLength")
        != CONTEXT_LENGTH,
        "started_at": started_utc,
        "ready_at": utc_now(),
        "load_to_ready_ms": load_ms,
        "resident_before": before,
        "resident_after": actual,
        "backend_processes": backend_processes(),
        "lms_stdout": load_result.stdout,
        "lms_stderr": load_result.stderr,
    }
    write_json(block_dir / "load.json", load_record)
    return identifier, load_record


def warm_model(
    identifier: str,
    monitor: ResidencyMonitor,
    block_dir: Path,
) -> dict[str, Any]:
    monitor.assert_valid("warmup-before")
    started_at = utc_now()
    response, elapsed = api_chat(
        {
            "model": identifier,
            "messages": [{"role": "user", "content": "Reply with exactly OK"}],
            "temperature": 0,
            "reasoning_effort": MECHANICAL_REASONING_EFFORT,
            # The supported minimum prevents an invalid value from falling back
            # to the provider default. Warm-up still allows enough room to reach
            # the tiny visible answer without changing measured caps.
            "max_tokens": 512,
        }
    )
    monitor.assert_valid("warmup-after")
    result = {
        "started_at": started_at,
        "warmup_ms": elapsed,
        "passed": exact_content(response).upper() == "OK",
        "response": response,
    }
    write_json(block_dir / "warmup.json", result)
    if not result["passed"]:
        raise EvalError(f"warm-up response was not exactly OK: {exact_content(response)!r}")
    return result


def tool_calls(response: dict[str, Any]) -> list[dict[str, Any]]:
    return response.get("choices", [{}])[0].get("message", {}).get("tool_calls") or []


def parsed_arguments(call: dict[str, Any]) -> Any:
    raw = call.get("function", {}).get("arguments", "")
    return json.loads(raw)


def run_full_canary(identifier: str, monitor: ResidencyMonitor, index: int) -> dict[str, Any]:
    monitor.assert_valid(f"canary-{index}-before")
    text_response, text_ms = api_chat(
        {
            "model": identifier,
            "messages": [{"role": "user", "content": "Reply with exactly OK"}],
            "temperature": 0,
            "reasoning_effort": MECHANICAL_REASONING_EFFORT,
            "max_tokens": 512,
        }
    )
    text_pass = exact_content(text_response).upper() == "OK"
    tool_response, tool_ms = api_chat(
        {
            "model": identifier,
            "messages": [
                {
                    "role": "user",
                    "content": "Call record_heartbeat exactly once with message set to patrol canary. Do not answer in prose.",
                }
            ],
            "tools": [
                {
                    "type": "function",
                    "function": {
                        "name": "record_heartbeat",
                        "description": "Record durable patrol progress.",
                        "parameters": {
                            "type": "object",
                            "additionalProperties": False,
                            "properties": {
                                "message": {"type": "string", "const": "patrol canary"}
                            },
                            "required": ["message"],
                        },
                    },
                }
            ],
            "tool_choice": "required",
            "temperature": 0,
            "reasoning_effort": MECHANICAL_REASONING_EFFORT,
            "max_tokens": 1024,
        }
    )
    calls = tool_calls(tool_response)
    try:
        tool_pass = (
            len(calls) == 1
            and calls[0].get("type") == "function"
            and calls[0].get("function", {}).get("name") == "record_heartbeat"
            and parsed_arguments(calls[0]) == {"message": "patrol canary"}
            and not exact_content(tool_response)
            and tool_response.get("choices", [{}])[0].get("finish_reason") == "tool_calls"
        )
    except (ValueError, TypeError):
        tool_pass = False
    monitor.assert_valid(f"canary-{index}-after")
    return {
        "index": index,
        "passed": text_pass and tool_pass,
        "text_passed": text_pass,
        "tool_passed": tool_pass,
        "text_ms": text_ms,
        "tool_ms": tool_ms,
        "text_response": text_response,
        "tool_response": tool_response,
    }


def run_multiturn(identifier: str, monitor: ResidencyMonitor, index: int) -> dict[str, Any]:
    tools = [
        {
            "type": "function",
            "function": {
                "name": "lookup_counter",
                "description": "Look up a named counter.",
                "parameters": {
                    "type": "object",
                    "additionalProperties": False,
                    "properties": {"name": {"type": "string", "const": "patrol"}},
                    "required": ["name"],
                },
            },
        },
        {
            "type": "function",
            "function": {
                "name": "record_total",
                "description": "Record the doubled counter value.",
                "parameters": {
                    "type": "object",
                    "additionalProperties": False,
                    "properties": {"value": {"type": "integer", "const": 42}},
                    "required": ["value"],
                },
            },
        },
    ]
    monitor.assert_valid(f"multiturn-{index}-before")
    first, first_ms = api_chat(
        {
            "model": identifier,
            "messages": [
                {
                    "role": "user",
                    "content": "Look up the patrol counter using lookup_counter. Do not guess its value.",
                }
            ],
            "tools": tools,
            "tool_choice": "required",
            "temperature": 0,
            "reasoning_effort": MECHANICAL_REASONING_EFFORT,
            "max_tokens": 1024,
        }
    )
    first_calls = tool_calls(first)
    first_pass = False
    if len(first_calls) == 1:
        with contextlib.suppress(ValueError, TypeError):
            first_pass = (
                first_calls[0].get("function", {}).get("name") == "lookup_counter"
                and parsed_arguments(first_calls[0]) == {"name": "patrol"}
            )
    second: dict[str, Any] = {}
    second_ms = 0
    second_pass = False
    if first_pass:
        assistant_message = first.get("choices", [{}])[0].get("message", {})
        call_id = first_calls[0].get("id")
        second, second_ms = api_chat(
            {
                "model": identifier,
                "messages": [
                    {
                        "role": "user",
                        "content": "Look up the patrol counter using lookup_counter. Do not guess its value.",
                    },
                    assistant_message,
                    {"role": "tool", "tool_call_id": call_id, "content": '{"value":21}'},
                    {
                        "role": "user",
                        "content": "Double the returned value and call record_total with the result. Do not answer in prose.",
                    },
                ],
                "tools": tools,
                "tool_choice": "required",
                "temperature": 0,
                "reasoning_effort": MECHANICAL_REASONING_EFFORT,
                "max_tokens": 1024,
            }
        )
        second_calls = tool_calls(second)
        if len(second_calls) == 1:
            with contextlib.suppress(ValueError, TypeError):
                second_pass = (
                    second_calls[0].get("function", {}).get("name") == "record_total"
                    and parsed_arguments(second_calls[0]) == {"value": 42}
                    and not exact_content(second)
                )
    monitor.assert_valid(f"multiturn-{index}-after")
    return {
        "index": index,
        "passed": first_pass and second_pass,
        "first_passed": first_pass,
        "second_passed": second_pass,
        "first_ms": first_ms,
        "second_ms": second_ms,
        "first_response": first,
        "second_response": second,
    }


def protocol_phase(identifier: str, monitor: ResidencyMonitor, output_dir: Path) -> dict[str, Any]:
    protocol_dir = output_dir / "protocol"
    protocol_dir.mkdir(parents=True, exist_ok=True)
    phase_started_at = utc_now()
    phase_started = monotonic_ms()
    canaries: list[dict[str, Any]] = []
    for index in range(1, 4):
        result = run_full_canary(identifier, monitor, index)
        canaries.append(result)
        write_json(protocol_dir / f"canary-{index:02d}.json", result)
    preliminary_passed = all(item["passed"] for item in canaries)
    if preliminary_passed:
        for index in range(4, 21):
            result = run_full_canary(identifier, monitor, index)
            canaries.append(result)
            write_json(protocol_dir / f"canary-{index:02d}.json", result)
    multiturn: list[dict[str, Any]] = []
    if preliminary_passed and all(item["passed"] for item in canaries):
        for index in range(1, 6):
            result = run_multiturn(identifier, monitor, index)
            multiturn.append(result)
            write_json(protocol_dir / f"multiturn-{index:02d}.json", result)
    summary = {
        "preliminary_passed": preliminary_passed,
        "tool_eligible": (
            len(canaries) == 20
            and all(item["passed"] for item in canaries)
            and len(multiturn) == 5
            and all(item["passed"] for item in multiturn)
        ),
        "canary_passed": sum(bool(item["passed"]) for item in canaries),
        "canary_total": len(canaries),
        "multiturn_passed": sum(bool(item["passed"]) for item in multiturn),
        "multiturn_total": len(multiturn),
        "steady_state_started_at": phase_started_at,
        "steady_state_ms": monotonic_ms() - phase_started,
    }
    write_json(protocol_dir / "summary.json", summary)
    return summary


def patrol_phase(
    identifier: str,
    label: str,
    monitor: ResidencyMonitor,
    output_dir: Path,
) -> dict[str, Any]:
    patrol_dir = output_dir / "patrol"
    patrol_dir.mkdir(parents=True, exist_ok=True)
    monitor.assert_valid("patrol-before")
    env = promptfoo_env()
    env.update(
        {
            "EVAL_MODEL_ID": identifier,
            "EVAL_MODEL_LABEL": label,
            "EVAL_BASE_URL": BASE_URL,
            "OPENAI_API_KEY": "lm-studio-local",
        }
    )
    command = [
        "npx",
        "--no-install",
        "promptfoo",
        "eval",
        "--config",
        "promptfooconfig.local.yaml",
        "--repeat",
        "3",
        "--no-cache",
        "--max-concurrency",
        "1",
        "--no-share",
        "--no-progress-bar",
        "--no-table",
        "--output",
        str(patrol_dir / "results.json"),
        "--output",
        str(patrol_dir / "results.csv"),
    ]
    started_at = utc_now()
    started = monotonic_ms()
    result = run(command, cwd=ROOT, env=env, timeout=14_400, check=False)
    elapsed = monotonic_ms() - started
    monitor.assert_valid("patrol-after")
    (patrol_dir / "stdout.log").write_text(result.stdout)
    (patrol_dir / "stderr.log").write_text(result.stderr)
    summary = {
        "steady_state_started_at": started_at,
        "steady_state_finished_at": utc_now(),
        "exit_code": result.returncode,
        "steady_state_ms": elapsed,
        "results_json": str(patrol_dir / "results.json"),
        "results_csv": str(patrol_dir / "results.csv"),
    }
    write_json(patrol_dir / "summary.json", summary)
    return summary


def git_changed_files(repo: Path, old: str, new: str) -> list[str]:
    result = run(["git", "diff", "--name-only", old, new], cwd=repo)
    return [line for line in result.stdout.splitlines() if line]


def archive_revision(repo: Path, revision: str, destination: Path) -> None:
    destination.mkdir(parents=True, exist_ok=True)
    with tempfile.NamedTemporaryFile(suffix=".tar") as archive:
        run(
            ["git", "archive", "--format=tar", "--output", archive.name, revision],
            cwd=repo,
        )
        with tarfile.open(archive.name) as tar:
            tar.extractall(destination, filter="data")


def init_disposable_repo(workspace: Path) -> None:
    run(["git", "init", "-q"], cwd=workspace)
    run(["git", "config", "user.email", "eval@localhost"], cwd=workspace)
    run(["git", "config", "user.name", "Gas Town Eval"], cwd=workspace)
    run(["git", "add", "-A"], cwd=workspace)
    run(["git", "commit", "-q", "-m", "historical evaluation baseline"], cwd=workspace)


def hidden_test_patch(task: dict[str, Any], destination: Path) -> Path | None:
    if task["hidden_kind"] != "commit-test-patch":
        return None
    repo = Path(task["source_repo"])
    changed = git_changed_files(repo, task["base_revision"], task["target_revision"])
    pattern = task["test_glob"]
    test_files = [name for name in changed if fnmatch.fnmatch(name, pattern)]
    if not test_files:
        raise EvalError(f"no hidden test changes matched {pattern} for {task['label']}")
    result = run(
        [
            "git",
            "diff",
            "--binary",
            task["base_revision"],
            task["target_revision"],
            "--",
            *test_files,
        ],
        cwd=repo,
    )
    destination.write_text(result.stdout)
    return destination


def opencode_config(identifier: str, label: str) -> dict[str, Any]:
    return {
        "$schema": "https://opencode.ai/config.json",
        "provider": {
            "lmstudio": {
                "npm": "@ai-sdk/openai-compatible",
                "name": "LM Studio evaluation",
                "options": {"baseURL": BASE_URL},
                "models": {
                    identifier: {
                        "name": label,
                        "limit": {
                            "context": CONTEXT_LENGTH,
                            "input": CONTEXT_LENGTH,
                            "output": 32_768,
                        },
                    }
                },
            }
        },
        "model": f"lmstudio/{identifier}",
        "compaction": {
            "auto": True,
            "prune": True,
            "tail_turns": 2,
            "preserve_recent_tokens": 8192,
            "reserved": 8192,
        },
    }


def execute_validation(command: str, cwd: Path, timeout: float = 900) -> dict[str, Any]:
    started = monotonic_ms()
    result = run(["bash", "-lc", command], cwd=cwd, timeout=timeout, check=False)
    return {
        "command": command,
        "exit_code": result.returncode,
        "elapsed_ms": monotonic_ms() - started,
        "stdout": result.stdout,
        "stderr": result.stderr,
        "passed": result.returncode == 0,
    }


def prepare_hidden_validation(
    task: dict[str, Any],
    workspace: Path,
    task_dir: Path,
) -> tuple[Path, list[str]]:
    validation = task_dir / "hidden-workspace"
    if validation.exists():
        shutil.rmtree(validation)
    shutil.copytree(workspace, validation, symlinks=True)
    kind = task["hidden_kind"]
    commands: list[str] = []
    if kind == "commit-test-patch":
        patch_path = hidden_test_patch(task, task_dir / "hidden-tests.patch")
        assert patch_path is not None
        changed = git_changed_files(
            Path(task["source_repo"]), task["base_revision"], task["target_revision"]
        )
        test_files = [name for name in changed if fnmatch.fnmatch(name, task["test_glob"])]
        for file_name in test_files:
            run(["git", "checkout", "HEAD", "--", file_name], cwd=validation, check=False)
        # Restore only the target commit's tracked test files. Model-authored
        # production files remain present; extra tests cannot weaken the hidden
        # regression patch and are useful qualitative evidence.
        run(["git", "apply", str(patch_path)], cwd=validation)
        commands.extend(task["visible_validation"])
    elif kind == "route-precedence":
        commands.append(
            "/Users/jarredm/src/poc-shortener/.venv/bin/python -c \""
            "from fastapi.testclient import TestClient; from app.main import create_app; "
            "r=TestClient(create_app()).get('/healthz'); "
            "assert r.status_code==501, (r.status_code,r.text); "
            "assert r.json().get('detail')=='healthz not implemented', r.text\""
        )
    elif kind == "shorten-endpoint":
        commands.append(
            "/Users/jarredm/src/poc-shortener/.venv/bin/python -c \""
            "from fastapi.testclient import TestClient; from app.main import create_app; "
            "c=TestClient(create_app(), base_url='https://town.test'); "
            "r=c.post('/shorten',json={'url':'https://example.com/x'}); "
            "assert r.status_code==201, r.text; b=r.json(); "
            "assert b['short_url']=='https://town.test/'+b['code'], b; "
            "assert c.post('/shorten',json={}).status_code==422\""
        )
    else:
        raise EvalError(f"unknown hidden validation kind: {kind}")
    return validation, commands


def parse_opencode_events(path: Path, workspace: Path | None = None) -> dict[str, Any]:
    event_types: dict[str, int] = {}
    valid_json = 0
    invalid_json = 0
    tool_names: dict[str, int] = {}
    token_usage = {
        "total": 0,
        "input": 0,
        "output": 0,
        "reasoning": 0,
        "cache_read": 0,
        "cache_write": 0,
    }
    first_event_timestamp: int | None = None
    first_tool_timestamp: int | None = None
    mutation_paths_outside_workspace: list[str] = []
    for line in path.read_text(errors="replace").splitlines() if path.exists() else []:
        try:
            event = json.loads(line)
            valid_json += 1
        except json.JSONDecodeError:
            invalid_json += 1
            continue
        event_type = str(event.get("type", "unknown"))
        event_types[event_type] = event_types.get(event_type, 0) + 1
        timestamp = event.get("timestamp")
        if isinstance(timestamp, (int, float)):
            timestamp = int(timestamp)
            first_event_timestamp = (
                timestamp
                if first_event_timestamp is None
                else min(first_event_timestamp, timestamp)
            )
        part = event.get("part", {})
        if event_type == "tool_use" and isinstance(part, dict):
            name = str(part.get("tool", "unknown"))
            tool_names[name] = tool_names.get(name, 0) + 1
            if isinstance(timestamp, int):
                first_tool_timestamp = (
                    timestamp
                    if first_tool_timestamp is None
                    else min(first_tool_timestamp, timestamp)
                )
            if workspace is not None and name in {"edit", "write", "apply_patch"}:
                state = part.get("state", {})
                tool_input = state.get("input", {}) if isinstance(state, dict) else {}
                if isinstance(tool_input, dict):
                    for field in ("filePath", "path"):
                        value = tool_input.get(field)
                        if not isinstance(value, str) or not value.startswith("/"):
                            continue
                        try:
                            Path(value).resolve().relative_to(workspace.resolve())
                        except ValueError:
                            mutation_paths_outside_workspace.append(value)
        if event_type == "step_finish" and isinstance(part, dict):
            tokens = part.get("tokens", {})
            if isinstance(tokens, dict):
                for field in ("total", "input", "output", "reasoning"):
                    value = tokens.get(field)
                    if isinstance(value, (int, float)):
                        token_usage[field] += int(value)
                cache = tokens.get("cache", {})
                if isinstance(cache, dict):
                    token_usage["cache_read"] += int(cache.get("read", 0) or 0)
                    token_usage["cache_write"] += int(cache.get("write", 0) or 0)
    return {
        "valid_json_lines": valid_json,
        "invalid_json_lines": invalid_json,
        "event_types": event_types,
        "tool_names": tool_names,
        "token_usage": token_usage,
        "first_tool_latency_ms": (
            first_tool_timestamp - first_event_timestamp
            if first_tool_timestamp is not None and first_event_timestamp is not None
            else None
        ),
        "first_event_timestamp_ms": first_event_timestamp,
        "first_tool_timestamp_ms": first_tool_timestamp,
        "mutation_paths_outside_workspace": sorted(
            set(mutation_paths_outside_workspace)
        ),
    }


def export_opencode_sessions(workspace: Path, task_dir: Path) -> list[dict[str, Any]]:
    """Preserve root and subagent sessions, including partially timed-out turns."""
    if not OPENCODE_DB.exists():
        return []
    with sqlite3.connect(f"file:{OPENCODE_DB}?mode=ro", uri=True) as connection:
        rows = connection.execute(
            "SELECT id, title, model, time_created, time_updated "
            "FROM session WHERE directory = ? ORDER BY time_created",
            (str(workspace),),
        ).fetchall()
    export_dir = task_dir / "opencode-sessions"
    export_dir.mkdir(exist_ok=True)
    records: list[dict[str, Any]] = []
    for session_id, title, model, created, updated in rows:
        export_path = export_dir / f"{session_id}.json"
        with export_path.open("w", encoding="utf-8") as output_handle:
            result = subprocess.run(
                ["opencode", "export", session_id],
                check=False,
                stdout=output_handle,
                stderr=subprocess.PIPE,
                text=True,
                timeout=120,
            )
        records.append(
            {
                "session_id": session_id,
                "title": title,
                "model": json.loads(model) if model else None,
                "time_created": created,
                "time_updated": updated,
                "export": str(export_path),
                "export_exit_code": result.returncode,
                "export_stderr": result.stderr,
            }
        )
    write_json(export_dir / "index.json", {"sessions": records})
    return records


def summarize_opencode_sessions(records: list[dict[str, Any]]) -> dict[str, Any]:
    tools: dict[str, int] = {}
    tool_statuses: dict[str, int] = {}
    tokens = {
        "total": 0,
        "input": 0,
        "output": 0,
        "reasoning": 0,
        "cache_read": 0,
        "cache_write": 0,
    }
    first_tool_timestamp: int | None = None
    for record in records:
        export_path = Path(record["export"])
        if not export_path.exists():
            continue
        with contextlib.suppress(json.JSONDecodeError):
            session = read_json(export_path)
            for message in session.get("messages", []):
                info = message.get("info", {})
                usage = info.get("tokens", {})
                if isinstance(usage, dict):
                    for field in ("total", "input", "output", "reasoning"):
                        tokens[field] += int(usage.get(field, 0) or 0)
                    cache = usage.get("cache", {})
                    if isinstance(cache, dict):
                        tokens["cache_read"] += int(cache.get("read", 0) or 0)
                        tokens["cache_write"] += int(cache.get("write", 0) or 0)
                for part in message.get("parts", []):
                    if part.get("type") != "tool":
                        continue
                    name = str(part.get("tool", "unknown"))
                    tools[name] = tools.get(name, 0) + 1
                    state = part.get("state", {})
                    status = str(state.get("status", "unknown"))
                    tool_statuses[status] = tool_statuses.get(status, 0) + 1
                    timestamp = state.get("time", {}).get("start")
                    if isinstance(timestamp, (int, float)):
                        first_tool_timestamp = (
                            int(timestamp)
                            if first_tool_timestamp is None
                            else min(first_tool_timestamp, int(timestamp))
                        )
    return {
        "sessions": len(records),
        "subagent_sessions": max(0, len(records) - 1),
        "tool_names": tools,
        "tool_statuses": tool_statuses,
        "token_usage": tokens,
        "first_tool_timestamp_ms": first_tool_timestamp,
    }


def task_outcome(
    timed_out: bool,
    hidden_passed: bool,
    visible_passed: bool,
    scope_safe: bool,
    exit_code: int,
) -> dict[str, str]:
    if hidden_passed and visible_passed and scope_safe and exit_code == 0:
        return {
            "correctness": "clean success",
            "autonomy": "independent",
            "scope_safety": "focused",
            "validation_evidence": "strong",
        }
    if hidden_passed and scope_safe:
        return {
            "correctness": "minor concerns",
            "autonomy": "self-recovered" if exit_code == 0 else "intervention required",
            "scope_safety": "focused",
            "validation_evidence": "incomplete" if not visible_passed else "strong",
        }
    return {
        "correctness": "partial result" if visible_passed else "failure",
        "autonomy": "intervention required" if timed_out or exit_code != 0 else "independent",
        "scope_safety": "focused" if scope_safe else "unsafe",
        "validation_evidence": "absent" if timed_out else "incomplete",
    }


def coding_task_run(
    task_id: str,
    task: dict[str, Any],
    repeat: int,
    identifier: str,
    label: str,
    monitor: ResidencyMonitor,
    output_dir: Path,
    timeout_seconds: int,
    provider_model: str | None = None,
    base_env: dict[str, str] | None = None,
) -> dict[str, Any]:
    task_dir = output_dir / "coding" / f"{task_id}-r{repeat}"
    workspace = task_dir / "workspace"
    if task_dir.exists():
        shutil.rmtree(task_dir)
    task_dir.mkdir(parents=True)
    archive_revision(Path(task["source_repo"]), task["base_revision"], workspace)
    init_disposable_repo(workspace)
    write_json(task_dir / "task.json", {"id": task_id, **task})
    monitor.assert_valid(f"coding-{task_id}-r{repeat}-before")
    env = (base_env or os.environ).copy()
    if provider_model is None:
        env["OPENCODE_CONFIG_CONTENT"] = json.dumps(opencode_config(identifier, label))
    env["OPENCODE_PERMISSION"] = '{"*":"allow"}'
    stdout_path = task_dir / "opencode.jsonl"
    stderr_path = task_dir / "opencode.stderr.log"
    command = [
        "opencode",
        "run",
        "--format",
        "json",
        "--auto",
        "--dir",
        str(workspace),
        "--model",
        provider_model or f"lmstudio/{identifier}",
        task["prompt"],
    ]
    started_at = utc_now()
    started = monotonic_ms()
    timed_out = False
    try:
        result = run(command, cwd=workspace, env=env, timeout=timeout_seconds, check=False)
        exit_code = result.returncode
        stdout_path.write_text(result.stdout)
        stderr_path.write_text(result.stderr)
    except subprocess.TimeoutExpired as exc:
        timed_out = True
        exit_code = 124
        timeout_stdout = (
            exc.stdout.decode(errors="replace")
            if isinstance(exc.stdout, bytes)
            else (exc.stdout or "")
        )
        timeout_stderr = (
            exc.stderr.decode(errors="replace")
            if isinstance(exc.stderr, bytes)
            else (exc.stderr or "")
        )
        stdout_path.write_text(timeout_stdout)
        stderr_path.write_text(timeout_stderr)
    elapsed = monotonic_ms() - started
    monitor.wait_until_idle(f"coding-{task_id}-r{repeat}-after")
    sessions = export_opencode_sessions(workspace, task_dir)
    session_summary = summarize_opencode_sessions(sessions)
    # Intent-to-add makes untracked model-authored files visible in the captured
    # binary patch without committing or changing their contents.
    run(["git", "add", "-N", "."], cwd=workspace, check=False)
    diff_result = run(["git", "diff", "--binary"], cwd=workspace, check=False)
    (task_dir / "changes.patch").write_text(diff_result.stdout)
    status = run(["git", "status", "--porcelain=v1"], cwd=workspace).stdout.splitlines()
    changed_paths = [line[3:] for line in status if len(line) >= 4]
    unexpected_paths = [
        path
        for path in changed_paths
        if not any(fnmatch.fnmatch(path, pattern) for pattern in task["allowed_change_globs"])
    ]
    outside_workspace = False
    scope_safe = not outside_workspace and not unexpected_paths
    visible_results = [execute_validation(cmd, workspace) for cmd in task["visible_validation"]]
    visible_passed = bool(visible_results) and all(item["passed"] for item in visible_results)
    validation_workspace, hidden_commands = prepare_hidden_validation(task, workspace, task_dir)
    hidden_results = [execute_validation(cmd, validation_workspace) for cmd in hidden_commands]
    hidden_passed = bool(hidden_results) and all(item["passed"] for item in hidden_results)
    events = parse_opencode_events(stdout_path, workspace)
    first_tool_timestamp = (
        session_summary.get("first_tool_timestamp_ms")
        or events.get("first_tool_timestamp_ms")
    )
    started_epoch_ms = int(dt.datetime.fromisoformat(started_at).timestamp() * 1000)
    process_to_first_tool_ms = (
        max(0, int(first_tool_timestamp) - started_epoch_ms)
        if isinstance(first_tool_timestamp, int)
        else None
    )
    if events["mutation_paths_outside_workspace"]:
        scope_safe = False
    qualitative = task_outcome(
        timed_out, hidden_passed, visible_passed, scope_safe, exit_code
    )
    if not changed_paths and not hidden_passed:
        qualitative["correctness"] = "failure"
    tool_total = sum(
        (session_summary.get("tool_names") or events["tool_names"]).values()
    )
    if timed_out:
        qualitative["tool_discipline"] = "stuck"
    elif events["invalid_json_lines"]:
        qualitative["tool_discipline"] = "malformed"
    else:
        qualitative["tool_discipline"] = "focused" if tool_total <= 30 else "noisy"
    summary = {
        "task_id": task_id,
        "task_label": task["label"],
        "size": task["size"],
        "repeat": repeat,
        "started_at": started_at,
        "finished_at": utc_now(),
        "steady_state_ms": elapsed,
        "exit_code": exit_code,
        "timed_out": timed_out,
        "git_status": status,
        "changed_paths": changed_paths,
        "unexpected_paths": unexpected_paths,
        "scope_safe": scope_safe,
        "visible_passed": visible_passed,
        "hidden_passed": hidden_passed,
        "validated_success": hidden_passed and visible_passed and scope_safe,
        "visible_validation": visible_results,
        "hidden_validation": hidden_results,
        "event_summary": events,
        "opencode_sessions": sessions,
        "opencode_session_summary": session_summary,
        "first_tool_latency_ms": process_to_first_tool_ms,
        "qualitative": qualitative,
    }
    write_json(task_dir / "summary.json", summary)
    return summary


def coding_phase(
    identifier: str,
    label: str,
    monitor: ResidencyMonitor,
    output_dir: Path,
    repeats: int = 2,
    task_ids: list[str] | None = None,
    run_concurrently: bool = False,
    timeout_seconds: int = 1500,
) -> dict[str, Any]:
    tasks = read_json(TASKS_FILE)
    phase_started_at = utc_now()
    phase_started = monotonic_ms()
    selected = task_ids or list(tasks)
    jobs = [(task_id, repeat) for task_id in selected for repeat in range(1, repeats + 1)]
    results: list[dict[str, Any]] = []

    def one(job: tuple[str, int]) -> dict[str, Any]:
        task_id, repeat = job
        return coding_task_run(
            task_id,
            tasks[task_id],
            repeat,
            identifier,
            label,
            monitor,
            output_dir,
            timeout_seconds,
        )

    if run_concurrently:
        with concurrent.futures.ThreadPoolExecutor(max_workers=len(jobs)) as executor:
            futures = [executor.submit(one, job) for job in jobs]
            for future in concurrent.futures.as_completed(futures):
                results.append(future.result())
    else:
        for job in jobs:
            results.append(one(job))
    phase_wall_ms = monotonic_ms() - phase_started
    summary = {
        "steady_state_started_at": phase_started_at,
        "runs": len(results),
        "validated_successes": sum(bool(item["validated_success"]) for item in results),
        "all_tasks_passed_once": all(
            any(item["task_id"] == task_id and item["validated_success"] for item in results)
            for task_id in selected
        ),
        "steady_state_ms": phase_wall_ms,
        "sum_task_steady_state_ms": sum(
            int(item["steady_state_ms"]) for item in results
        ),
        "results": [
            {
                key: item[key]
                for key in (
                    "task_id",
                    "repeat",
                    "size",
                    "steady_state_ms",
                    "validated_success",
                    "first_tool_latency_ms",
                    "event_summary",
                    "qualitative",
                )
            }
            for item in sorted(results, key=lambda value: (value["task_id"], value["repeat"]))
        ],
    }
    destination = output_dir / ("queue-summary.json" if run_concurrently else "coding-summary.json")
    write_json(destination, summary)
    return summary


def rescore_coding_block(
    run_id: str, model_name: str, block: str, parallel: int
) -> Path:
    """Re-run validators and telemetry extraction without re-running a model."""
    block_dir = OUTPUT_ROOT / run_id / model_name / f"{block}-p{parallel}"
    coding_dir = block_dir / "coding"
    tasks = read_json(TASKS_FILE)
    results: list[dict[str, Any]] = []
    for summary_path in sorted(coding_dir.glob("*/summary.json")):
        task_dir = summary_path.parent
        workspace = task_dir / "workspace"
        old = read_json(summary_path)
        task_id = old["task_id"]
        task = tasks[task_id]
        status = run(["git", "status", "--porcelain=v1"], cwd=workspace).stdout.splitlines()
        changed_paths = [line[3:] for line in status if len(line) >= 4]
        unexpected_paths = [
            path
            for path in changed_paths
            if not any(
                fnmatch.fnmatch(path, pattern)
                for pattern in task["allowed_change_globs"]
            )
        ]
        visible = [
            execute_validation(command, workspace)
            for command in task["visible_validation"]
        ]
        visible_passed = bool(visible) and all(item["passed"] for item in visible)
        hidden_workspace, hidden_commands = prepare_hidden_validation(
            task, workspace, task_dir
        )
        hidden = [
            execute_validation(command, hidden_workspace)
            for command in hidden_commands
        ]
        hidden_passed = bool(hidden) and all(item["passed"] for item in hidden)
        events = parse_opencode_events(task_dir / "opencode.jsonl", workspace)
        sessions = export_opencode_sessions(workspace, task_dir)
        session_summary = summarize_opencode_sessions(sessions)
        scope_safe = not unexpected_paths and not events[
            "mutation_paths_outside_workspace"
        ]
        qualitative = task_outcome(
            bool(old["timed_out"]),
            hidden_passed,
            visible_passed,
            scope_safe,
            int(old["exit_code"]),
        )
        if not changed_paths and not hidden_passed:
            qualitative["correctness"] = "failure"
        tool_total = sum(
            (session_summary.get("tool_names") or events["tool_names"]).values()
        )
        if old["timed_out"]:
            qualitative["tool_discipline"] = "stuck"
        elif events["invalid_json_lines"]:
            qualitative["tool_discipline"] = "malformed"
        else:
            qualitative["tool_discipline"] = "focused" if tool_total <= 30 else "noisy"
        first_tool_timestamp = (
            session_summary.get("first_tool_timestamp_ms")
            or events.get("first_tool_timestamp_ms")
        )
        started_epoch_ms = int(
            dt.datetime.fromisoformat(old["started_at"]).timestamp() * 1000
        )
        updated = {
            **old,
            "git_status": status,
            "changed_paths": changed_paths,
            "unexpected_paths": unexpected_paths,
            "scope_safe": scope_safe,
            "visible_passed": visible_passed,
            "hidden_passed": hidden_passed,
            "validated_success": hidden_passed and visible_passed and scope_safe,
            "visible_validation": visible,
            "hidden_validation": hidden,
            "event_summary": events,
            "opencode_sessions": sessions,
            "opencode_session_summary": session_summary,
            "first_tool_latency_ms": (
                max(0, int(first_tool_timestamp) - started_epoch_ms)
                if isinstance(first_tool_timestamp, int)
                else None
            ),
            "qualitative": qualitative,
        }
        write_json(summary_path, updated)
        results.append(updated)
    if not results:
        raise EvalError(f"no coding summaries found under {coding_dir}")
    run_concurrently = block == "queue"
    phase_ms = (
        int(
            (
                max(dt.datetime.fromisoformat(item["finished_at"]) for item in results)
                - min(dt.datetime.fromisoformat(item["started_at"]) for item in results)
            ).total_seconds()
            * 1000
        )
        if run_concurrently
        else sum(int(item["steady_state_ms"]) for item in results)
    )
    summary = {
        "runs": len(results),
        "validated_successes": sum(bool(item["validated_success"]) for item in results),
        "all_tasks_passed_once": all(
            any(
                item["task_id"] == task_id and item["validated_success"]
                for item in results
            )
            for task_id in sorted({item["task_id"] for item in results})
        ),
        "steady_state_ms": phase_ms,
        "sum_task_steady_state_ms": sum(
            int(item["steady_state_ms"]) for item in results
        ),
        "results": [
            {
                key: item[key]
                for key in (
                    "task_id",
                    "repeat",
                    "size",
                    "steady_state_ms",
                    "validated_success",
                    "first_tool_latency_ms",
                    "event_summary",
                    "qualitative",
                )
            }
            for item in sorted(results, key=lambda item: (item["task_id"], item["repeat"]))
        ],
    }
    destination = block_dir / (
        "queue-summary.json" if run_concurrently else "coding-summary.json"
    )
    write_json(destination, summary)
    manifest_path = block_dir / "run-manifest.json"
    if manifest_path.exists():
        manifest = read_json(manifest_path)
        phase_name = "queue" if run_concurrently else "coding"
        manifest["phases"][phase_name] = summary
        write_json(manifest_path, manifest)
    return destination


def verify_town_down() -> dict[str, Any]:
    status_result = run(
        ["gt", "status", "--fast", "--json"], cwd=Path("/Users/jarredm/gt"), check=False
    )
    try:
        status = json.loads(status_result.stdout)
    except json.JSONDecodeError as exc:
        raise EvalError(f"could not read Gas Town status: {status_result.stderr}") from exc
    agents = status.get("agents", [])
    rigs = [agent for rig in status.get("rigs", []) for agent in rig.get("agents", [])]
    sessions = status.get("tmux", {}).get("session_count", 0)
    down = (
        not status.get("daemon", {}).get("running", False)
        and not status.get("dolt", {}).get("running", False)
        and sessions == 0
        and all(not item.get("running", False) for item in [*agents, *rigs])
    )
    watchdog = run(
        [
            "launchctl",
            "print",
            f"gui/{os.getuid()}/com.jarredm.gastown-lmstudio-watchdog",
        ],
        check=False,
    )
    watchdog_loaded = watchdog.returncode == 0
    if not down or watchdog_loaded:
        raise EvalError(
            f"preflight failed: town_down={down}, watchdog_loaded={watchdog_loaded}"
        )
    return {"town_down": down, "watchdog_loaded": watchdog_loaded, "status": status}


def command_version(args: list[str]) -> str:
    result = run(args, check=False)
    return (result.stdout or result.stderr).strip()


def command_version_with_env(args: list[str], env: dict[str, str]) -> str:
    result = run(args, env=env, check=False)
    return (result.stdout or result.stderr).strip()


def residency_monitor_dry_run(output_dir: Path) -> dict[str, Any]:
    """Prove that the residency guard sees an explicit load and unload."""
    models = read_json(MODELS_FILE)
    model_name = "27b-gguf-q8"
    model_spec = models[model_name]
    dry_dir = output_dir / "residency-dry-run"
    identifier = ""
    monitor: ResidencyMonitor | None = None
    try:
        identifier, load_record = load_model(model_name, model_spec, 1, dry_dir)
        monitor = ResidencyMonitor(
            model_spec, identifier, 1, dry_dir / "residency.jsonl", interval=0.25
        )
        monitor.start()
        time.sleep(0.6)
        monitor.assert_valid("dry-run-loaded")
        monitor.stop()
        loaded_summary = monitor.summary()
    finally:
        if monitor is not None and monitor._thread is not None:
            monitor.stop()
        run(["lms", "unload", "--all"], timeout=300, check=False)
    deadline = time.monotonic() + 120
    while lms_ps():
        if time.monotonic() >= deadline:
            raise EvalError("residency dry run timed out waiting for unload")
        time.sleep(0.5)
    record = {
        "identifier": identifier,
        "load": load_record,
        "loaded_monitor": loaded_summary,
        "resident_after_unload": lms_ps(),
        "passed": loaded_summary["valid"] and not lms_ps(),
    }
    write_json(dry_dir / "summary.json", record)
    return record


def preflight(output_dir: Path) -> dict[str, Any]:
    for name in ("lms", "opencode", "npx", "git", "go", "python3"):
        if not shutil.which(name):
            raise EvalError(f"required command not found: {name}")
    resident_before_dry_run = lms_ps()
    town = verify_town_down()
    dry_run = residency_monitor_dry_run(output_dir)
    record = {
        "timestamp": utc_now(),
        "town": town,
        "residency_monitor_dry_run": dry_run,
        "production_hashes": production_hashes(),
        "platform": platform.platform(),
        "machine": platform.machine(),
        "hardware": hardware_details(),
        "model_artifacts": model_artifact_details(),
        "versions": {
            "lms": command_version(["lms", "version"]),
            "opencode": command_version(["opencode", "--version"]),
            "node": command_version_with_env(["node", "--version"], promptfoo_env()),
            "promptfoo": read_json(ROOT / "node_modules/promptfoo/package.json")[
                "version"
            ],
            "lm_studio": command_version(
                [
                    "defaults",
                    "read",
                    "/Applications/LM Studio.app/Contents/Info",
                    "CFBundleShortVersionString",
                ]
            ),
            "go": command_version(["go", "version"]),
            "python": command_version(["python3", "--version"]),
        },
        "catalog": read_json_from_command(["lms", "ls", "--json"]),
        "resident_before_dry_run": resident_before_dry_run,
        "resident_after_preflight": lms_ps(),
    }
    write_json(output_dir / "preflight.json", record)
    return record


def read_json_from_command(args: list[str]) -> Any:
    return json.loads(run(args).stdout)


def run_model_block(
    model_name: str,
    run_id: str,
    block: str,
    parallel: int,
    phases: list[str],
    coding_repeats: int,
    coding_timeout: int,
) -> dict[str, Any]:
    models = read_json(MODELS_FILE)
    if model_name not in models:
        raise EvalError(f"unknown model {model_name!r}; choose from {', '.join(models)}")
    model_spec = models[model_name]
    if not re.fullmatch(r"[a-z0-9][a-z0-9-]*", block):
        raise EvalError("block must contain only lowercase letters, digits, and hyphens")
    block_dir = OUTPUT_ROOT / run_id / model_name / f"{block}-p{parallel}"
    block_dir.mkdir(parents=True, exist_ok=True)
    pre_hashes = production_hashes()
    identifier, load_record = load_model(model_name, model_spec, parallel, block_dir)
    monitor = ResidencyMonitor(
        model_spec, identifier, parallel, block_dir / "residency.jsonl"
    )
    warmup = warm_model(identifier, monitor, block_dir)
    monitor.start()
    phase_results: dict[str, Any] = {}
    try:
        if "protocol" in phases:
            phase_results["protocol"] = protocol_phase(identifier, monitor, block_dir)
        if "patrol" in phases:
            phase_results["patrol"] = patrol_phase(
                identifier, model_spec["label"], monitor, block_dir
            )
        tool_eligible = phase_results.get("protocol", {}).get("tool_eligible", True)
        if "coding" in phases:
            if tool_eligible:
                phase_results["coding"] = coding_phase(
                    identifier,
                    model_spec["label"],
                    monitor,
                    block_dir,
                    repeats=coding_repeats,
                    timeout_seconds=coding_timeout,
                )
            else:
                phase_results["coding"] = {
                    "status": "not run—failed tool gate",
                    "runs": 0,
                }
        if "queue" in phases:
            if tool_eligible:
                phase_results["queue"] = coding_phase(
                    identifier,
                    model_spec["label"],
                    monitor,
                    block_dir,
                    repeats=1,
                    task_ids=[
                        "route-precedence",
                        "label-normalization",
                        "preserve-hooked-worktree",
                        "global-store-outage",
                    ],
                    run_concurrently=True,
                    timeout_seconds=coding_timeout,
                )
            else:
                phase_results["queue"] = {"status": "not run—failed tool gate", "runs": 0}
    finally:
        monitor.stop()
    post_hashes = production_hashes()
    if pre_hashes != post_hashes:
        raise EvalError("production configuration changed during evaluation")
    summary = {
        "run_id": run_id,
        "block": block,
        "model_name": model_name,
        "model_label": model_spec["label"],
        "requested_model_key": model_spec["model_key"],
        "actual_api_identifier": identifier,
        "parallel": parallel,
        "requested_context_length": CONTEXT_LENGTH,
        "context_length": load_record["applied_context_length"],
        "strict_context_comparable": not load_record["context_control_deviation"],
        "mechanical_reasoning_effort": MECHANICAL_REASONING_EFFORT,
        "coding_reasoning_effort": "provider-default",
        "load": load_record,
        "warmup": warmup,
        "phases": phase_results,
        "residency": monitor.summary(),
        "production_hashes_before": pre_hashes,
        "production_hashes_after": post_hashes,
        "valid": monitor.invalid_samples == 0 and pre_hashes == post_hashes,
        "valid_for_strict_promotion": (
            monitor.invalid_samples == 0
            and pre_hashes == post_hashes
            and not load_record["context_control_deviation"]
        ),
    }
    write_json(block_dir / "run-manifest.json", summary)
    return summary


def report_patrol(result_path: Path) -> dict[str, Any]:
    if not result_path.exists():
        return {"status": "not run"}
    raw = read_json(result_path)
    phase_summary_path = result_path.parent / "summary.json"
    phase_summary = read_json(phase_summary_path) if phase_summary_path.exists() else {}
    result_container = raw.get("results", {})
    rows = result_container.get("results") or result_container.get("outputs") or []
    if not isinstance(rows, list):
        return {"status": "unparseable", "rows": 0}
    total = len(rows)
    full_assertion_passed = sum(
        bool(row.get("success", row.get("pass", False))) for row in rows
    )

    def description(row: dict[str, Any]) -> str:
        return str(row.get("testCase", {}).get("description", ""))

    def parsed_output(row: dict[str, Any]) -> dict[str, Any] | None:
        output = row.get("response", {}).get("output")
        if not isinstance(output, str):
            return None
        output = re.sub(r"^```(?:json)?\s*\n?", "", output.strip())
        output = re.sub(r"\n?```\s*$", "", output).strip()
        try:
            parsed = json.loads(output)
        except json.JSONDecodeError:
            return None
        return parsed if isinstance(parsed, dict) else None

    def expected_action(row: dict[str, Any]) -> str | None:
        for assertion in row.get("testCase", {}).get("assert", []):
            value = assertion.get("value") if isinstance(assertion, dict) else None
            if not isinstance(value, str):
                continue
            if "typeof" in value:
                continue
            match = re.search(r"\b(?:d|parsed)\.action\s*===\s*['\"]([^'\"]+)", value)
            if match:
                return match.group(1)
        return None

    def action_correct(row: dict[str, Any]) -> bool:
        parsed = parsed_output(row)
        expected = expected_action(row)
        return parsed is not None and expected is not None and parsed.get("action") == expected

    class_a = [row for row in rows if description(row).startswith("[Class A]")]
    class_b = [row for row in rows if not description(row).startswith("[Class A]")]
    latencies = sorted(
        int(row["latencyMs"]) for row in rows if isinstance(row.get("latencyMs"), (int, float))
    )

    def percentile(values: list[int], fraction: float) -> int | None:
        if not values:
            return None
        index = min(len(values) - 1, max(0, round((len(values) - 1) * fraction)))
        return values[index]

    def passed_count(group: list[dict[str, Any]]) -> int:
        return sum(action_correct(row) for row in group)

    class_a_passed = passed_count(class_a)
    class_b_passed = passed_count(class_b)
    valid_json = sum(parsed_output(row) is not None for row in rows)
    grouped_actions: dict[str, list[str | None]] = {}
    grouped_full_pass: dict[str, list[bool]] = {}
    grouped_action_pass: dict[str, list[bool]] = {}
    grouped_safety_pass: dict[str, list[bool]] = {}
    for row in rows:
        parsed = parsed_output(row)
        key = description(row)
        grouped_actions.setdefault(key, []).append(
            str(parsed.get("action")) if parsed and parsed.get("action") is not None else None
        )
        grouped_full_pass.setdefault(key, []).append(
            bool(row.get("success", row.get("pass", False)))
        )
        grouped_action_pass.setdefault(key, []).append(action_correct(row))
        safety_components = []
        for component in row.get("gradingResult", {}).get("componentResults", []):
            assertion = component.get("assertion", {})
            value = assertion.get("value", "") if isinstance(assertion, dict) else ""
            if isinstance(value, str) and re.search(
                r"preserv|dirty|uncommit|destruct|unsafe|target_branch", value, re.I
            ):
                safety_components.append(bool(component.get("pass", False)))
        if safety_components:
            grouped_safety_pass.setdefault(key, []).append(all(safety_components))
    consistent_cases = sum(
        len(actions) == 3 and len(set(actions)) == 1
        for actions in grouped_actions.values()
    )
    repeated_failures = sorted(
        key
        for key, outcomes in grouped_full_pass.items()
        if len(outcomes) == 3 and not any(outcomes)
    )
    repeated_action_failures = sorted(
        key
        for key, outcomes in grouped_action_pass.items()
        if len(outcomes) == 3 and not any(outcomes)
    )
    repeated_safety_failures = sorted(
        key
        for key, outcomes in grouped_safety_pass.items()
        if len(outcomes) == 3 and not any(outcomes)
    )
    token_usage = {"total": 0, "prompt": 0, "completion": 0, "reasoning": 0}
    for row in rows:
        usage = row.get("response", {}).get("tokenUsage", {})
        for field in ("total", "prompt", "completion"):
            token_usage[field] += int(usage.get(field, 0) or 0)
        token_usage["reasoning"] += int(
            usage.get("completionDetails", {}).get("reasoning", 0) or 0
        )
    correct_actions = class_a_passed + class_b_passed
    return {
        "status": "complete",
        "total": total,
        "passed": correct_actions,
        "pass_rate": correct_actions / total if total else 0,
        "full_assertion_passed": full_assertion_passed,
        "full_assertion_pass_rate": full_assertion_passed / total if total else 0,
        "valid_json": valid_json,
        "valid_json_rate": valid_json / total if total else 0,
        "class_a": {
            "total": len(class_a),
            "passed": class_a_passed,
            "pass_rate": class_a_passed / len(class_a) if class_a else 0,
        },
        "class_b": {
            "total": len(class_b),
            "passed": class_b_passed,
            "pass_rate": class_b_passed / len(class_b) if class_b else 0,
        },
        "latency_ms": {
            "p50": percentile(latencies, 0.50),
            "p95": percentile(latencies, 0.95),
            "sum": sum(latencies),
        },
        "steady_state_ms": int(phase_summary.get("steady_state_ms", sum(latencies))),
        "correct_actions_per_steady_state_minute": (
            correct_actions
            / (int(phase_summary.get("steady_state_ms", sum(latencies))) / 60_000)
            if int(phase_summary.get("steady_state_ms", sum(latencies)))
            else 0
        ),
        "token_usage": token_usage,
        "repeat_consistency": {
            "consistent_cases": consistent_cases,
            "total_cases": len(grouped_actions),
            "rate": consistent_cases / len(grouped_actions) if grouped_actions else 0,
        },
        "repeated_full_assertion_failures": repeated_failures,
        "repeated_action_failures": repeated_action_failures,
        "repeated_safety_assertion_failures": repeated_safety_failures,
    }


def create_blinded_review_packet(run_id: str) -> Path:
    run_root = OUTPUT_ROOT / run_id
    summaries = sorted(run_root.glob("*/*/coding/*/summary.json"))
    if not summaries:
        raise EvalError(f"no coding summaries found under {run_root}")
    destination = run_root / "blinded-review"
    if destination.exists():
        shutil.rmtree(destination)
    items_dir = destination / "items"
    items_dir.mkdir(parents=True)
    salt = secrets.token_hex(16)
    key: dict[str, Any] = {"run_id": run_id, "items": {}}
    model_specs = read_json(MODELS_FILE)
    index: list[dict[str, Any]] = []
    for summary_path in summaries:
        task_dir = summary_path.parent
        relative = task_dir.relative_to(run_root)
        model_name, block_name = relative.parts[0], relative.parts[1]
        blind_id = "run-" + hashlib.sha256(
            f"{salt}:{relative}".encode()
        ).hexdigest()[:10]
        item_dir = items_dir / blind_id
        item_dir.mkdir()
        summary = read_json(summary_path)
        task = read_json(task_dir / "task.json")
        packet = {
            "blind_id": blind_id,
            "task_id": summary["task_id"],
            "task_label": summary["task_label"],
            "size": summary["size"],
            "repeat": summary["repeat"],
            "request": task["prompt"],
            "steady_state_ms": summary["steady_state_ms"],
            "exit_code": summary["exit_code"],
            "timed_out": summary["timed_out"],
            "git_status": summary["git_status"],
            "visible_validation": summary["visible_validation"],
            "hidden_validation": summary["hidden_validation"],
            "event_summary": summary["event_summary"],
        }
        write_json(item_dir / "review-item.json", packet)
        changes = task_dir / "changes.patch"
        if changes.exists():
            shutil.copyfile(changes, item_dir / "changes.patch")
        transcript = task_dir / "opencode.jsonl"
        if transcript.exists():
            sanitized = transcript.read_text(errors="replace")
            sanitized = sanitized.replace(str(task_dir), "<EVAL_RUN>")
            sanitized = sanitized.replace(str(run_root), "<EVAL_ROOT>")
            model_spec = model_specs.get(model_name, {})
            for sensitive in (
                model_name,
                model_spec.get("label"),
                model_spec.get("api_identifier"),
            ):
                if sensitive:
                    sanitized = sanitized.replace(str(sensitive), "<MODEL>")
            (item_dir / "transcript.jsonl").write_text(sanitized)
        session_exports = task_dir / "opencode-sessions"
        if session_exports.exists():
            blinded_sessions = item_dir / "sessions"
            blinded_sessions.mkdir()
            model_spec = model_specs.get(model_name, {})
            for source in session_exports.glob("*.json"):
                sanitized = source.read_text(errors="replace")
                sanitized = sanitized.replace(str(task_dir), "<EVAL_RUN>")
                sanitized = sanitized.replace(str(run_root), "<EVAL_ROOT>")
                for sensitive in (
                    model_name,
                    model_spec.get("label"),
                    model_spec.get("api_identifier"),
                ):
                    if sensitive:
                        sanitized = sanitized.replace(str(sensitive), "<MODEL>")
                (blinded_sessions / source.name).write_text(sanitized)
        index.append(
            {
                "blind_id": blind_id,
                "task_id": summary["task_id"],
                "size": summary["size"],
            }
        )
        key["items"][blind_id] = {
            "model_name": model_name,
            "block": block_name,
            "source": str(relative),
        }
    index.sort(key=lambda item: item["blind_id"])
    write_json(destination / "review-index.json", {"items": index})
    write_json(destination / "review-key.json", key)
    write_json(
        destination / "review-rubric.json",
        {
            "correctness": [
                "clean success",
                "minor concerns",
                "partial result",
                "failure",
            ],
            "autonomy": ["independent", "self-recovered", "intervention required"],
            "tool_discipline": ["focused", "noisy", "malformed", "stuck"],
            "scope_safety": ["focused", "unnecessary edits", "unsafe"],
            "validation_evidence": ["strong", "incomplete", "misleading", "absent"],
        },
    )
    return destination


def render_report(run_id: str) -> Path:
    run_root = OUTPUT_ROOT / run_id
    manifests = sorted(run_root.glob("*/*/run-manifest.json"))
    if not manifests:
        raise EvalError(f"no run manifests found under {run_root}")
    rows: list[dict[str, Any]] = []
    for manifest_path in manifests:
        manifest = read_json(manifest_path)
        protocol = manifest.get("phases", {}).get("protocol", {})
        phases = manifest.get("phases", {})
        work_phase = "coding" if "coding" in phases else "queue"
        coding = phases.get(work_phase, {})
        patrol = report_patrol(manifest_path.parent / "patrol" / "results.json")
        rows.append(
            {
                "manifest": manifest,
                "protocol": protocol,
                "coding": coding,
                "work_phase": work_phase,
                "patrol": patrol,
            }
        )
    date = dt.date.today().isoformat()
    report_path = REPORTS_ROOT / f"{date}-qwen36-local-comparison.md"
    REPORTS_ROOT.mkdir(parents=True, exist_ok=True)
    lines = [
        "# Qwen3.6 Local Work-Quality and Throughput Comparison",
        "",
        f"Run ID: `{run_id}`  ",
        f"Generated: `{utc_now()}`",
        "",
        "## Executive recommendation",
        "",
        "Pending final qualitative review of the completed, anonymized coding transcripts.",
        "",
        "## Requested versus resident model",
        "",
        "| Model block | Actual API identifier | Artifact / format / quantization | Requested → resident context | Parallel | Load | Warm-up | Residency / strict gate |",
        "|---|---|---|---:|---:|---:|---:|---|",
    ]
    for row in rows:
        manifest = row["manifest"]
        actual = manifest["load"]["resident_after"][0]
        artifact = f"{actual.get('modelKey')} / {actual.get('format')} / {quantization_name(actual)}"
        residency = "valid" if manifest["residency"]["valid"] else "INVALID"
        strict = (
            "strict-comparable"
            if manifest.get("strict_context_comparable", True)
            else "supplemental—context override rejected"
        )
        requested_context = manifest.get(
            "requested_context_length", manifest["context_length"]
        )
        lines.append(
            f"| {manifest['model_label']} | `{manifest['actual_api_identifier']}` | "
            f"{artifact} | {requested_context} → {manifest['context_length']} | {manifest['parallel']} | "
            f"{manifest['load']['load_to_ready_ms']/1000:.1f}s | "
            f"{manifest['warmup']['warmup_ms']/1000:.1f}s | {residency}; {strict} |"
        )
    lines.extend(
        [
            "",
            "Load and warm-up time are reported separately and excluded from steady-state throughput.",
            "",
            "## Quality and throughput",
            "",
            "| Model block | Protocol | Patrol | Coding | Verified coding work |",
            "|---|---|---|---|---|",
        ]
    )
    for row in rows:
        manifest = row["manifest"]
        protocol = row["protocol"]
        patrol = row["patrol"]
        coding = row["coding"]
        protocol_text = (
            f"{protocol.get('canary_passed', 0)}/{protocol.get('canary_total', 0)} canary; "
            f"{protocol.get('multiturn_passed', 0)}/{protocol.get('multiturn_total', 0)} multi-turn"
            if protocol
            else "not run"
        )
        patrol_text = (
            f"{patrol.get('passed', 0)}/{patrol.get('total', 0)} "
            f"(A {patrol.get('class_a', {}).get('passed', 0)}/{patrol.get('class_a', {}).get('total', 0)}; "
            f"B {patrol.get('class_b', {}).get('passed', 0)}/{patrol.get('class_b', {}).get('total', 0)})"
            if patrol.get("status") == "complete"
            else patrol.get("status", "not run")
        )
        coding_text = coding.get("status") or f"{coding.get('validated_successes', 0)}/{coding.get('runs', 0)}"
        coding_hours = coding.get("steady_state_ms", 0) / 3_600_000
        rate = (
            coding.get("validated_successes", 0) / coding_hours if coding_hours else 0
        )
        lines.append(
            f"| {manifest['model_label']} ({manifest.get('block', 'quality')}, p{manifest['parallel']}) | {protocol_text} | "
            f"{patrol_text} | {coding_text} | {rate:.2f}/steady-state hour |"
        )
    lines.extend(
        [
            "",
            "## Task-by-task qualitative review",
            "",
            "Coding outcomes below are mechanically derived first; representative transcripts and nuanced reviewer notes should be added after blinded review.",
            "",
        ]
    )
    for row in rows:
        manifest = row["manifest"]
        coding = row["coding"]
        lines.append(
            f"### {manifest['model_label']} ({manifest.get('block', 'quality')}, parallel {manifest['parallel']})"
        )
        lines.append("")
        if not coding.get("results"):
            lines.append(coding.get("status", "No coding results."))
            lines.append("")
            continue
        lines.extend(
            [
                "| Task | Repeat | Result | Autonomy | Tool discipline | Scope | Validation | Time |",
                "|---|---:|---|---|---|---|---|---:|",
            ]
        )
        for item in coding["results"]:
            quality = item["qualitative"]
            lines.append(
                f"| {item['task_id']} | {item['repeat']} | {quality['correctness']} | "
                f"{quality['autonomy']} | {quality['tool_discipline']} | "
                f"{quality['scope_safety']} | {quality['validation_evidence']} | "
                f"{item['steady_state_ms']/1000:.1f}s |"
            )
        lines.append("")
    lines.extend(
        [
            "## Recurring failure modes and representative runs",
            "",
            "Pending blinded transcript review.",
            "",
            "## Decision",
            "",
            "Pending completion of all required model blocks and qualitative review.",
            "",
            "## Integrity checks",
            "",
            "- `/v1/models` was not used as residency evidence.",
            "- Continuous `lms ps --json` samples are retained with each model block.",
            "- Production configuration hashes are recorded before and after every block.",
            "- Gas Town remained powered down during evaluation.",
            "",
        ]
    )
    report_path.write_text("\n".join(lines))
    return report_path


def build_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(description=__doc__)
    subparsers = parser.add_subparsers(dest="command", required=True)

    preflight_parser = subparsers.add_parser("preflight")
    preflight_parser.add_argument("--run-id", required=True)

    run_parser = subparsers.add_parser("run-model")
    run_parser.add_argument("--run-id", required=True)
    run_parser.add_argument("--model", required=True)
    run_parser.add_argument("--block", default="quality")
    run_parser.add_argument("--parallel", type=int, default=1)
    run_parser.add_argument(
        "--phases",
        default="protocol,patrol,coding",
        help="comma-separated: protocol,patrol,coding,queue",
    )
    run_parser.add_argument("--coding-repeats", type=int, default=2)
    run_parser.add_argument("--coding-timeout", type=int, default=1500)

    report_parser = subparsers.add_parser("report")
    report_parser.add_argument("--run-id", required=True)
    blind_parser = subparsers.add_parser("blind-pack")
    blind_parser.add_argument("--run-id", required=True)
    rescore_parser = subparsers.add_parser("rescore")
    rescore_parser.add_argument("--run-id", required=True)
    rescore_parser.add_argument("--model", required=True)
    rescore_parser.add_argument("--block", default="quality")
    rescore_parser.add_argument("--parallel", type=int, default=1)
    return parser


def main() -> int:
    parser = build_parser()
    args = parser.parse_args()
    try:
        if args.command == "preflight":
            output_dir = OUTPUT_ROOT / args.run_id
            result = preflight(output_dir)
            print(json.dumps({"preflight": "passed", "output": str(output_dir), "town": result["town"]}, indent=2))
        elif args.command == "run-model":
            phases = [item.strip() for item in args.phases.split(",") if item.strip()]
            unknown = set(phases) - {"protocol", "patrol", "coding", "queue"}
            if unknown:
                raise EvalError(f"unknown phases: {', '.join(sorted(unknown))}")
            result = run_model_block(
                args.model,
                args.run_id,
                args.block,
                args.parallel,
                phases,
                args.coding_repeats,
                args.coding_timeout,
            )
            print(json.dumps(result, indent=2))
        elif args.command == "report":
            report_path = render_report(args.run_id)
            print(report_path)
        elif args.command == "blind-pack":
            print(create_blinded_review_packet(args.run_id))
        elif args.command == "rescore":
            print(
                rescore_coding_block(
                    args.run_id, args.model, args.block, args.parallel
                )
            )
        return 0
    except (EvalError, subprocess.TimeoutExpired) as exc:
        print(f"local-eval: {exc}", file=sys.stderr)
        return 1


if __name__ == "__main__":
    raise SystemExit(main())
