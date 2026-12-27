"""Shared, dependency-light mechanics for local and hosted model evaluation."""

from __future__ import annotations

import datetime as dt
import hashlib
import json
from pathlib import Path
import shlex
import subprocess
import time
from typing import Any


class CommandError(RuntimeError):
    pass


def utc_now() -> str:
    return dt.datetime.now(dt.timezone.utc).isoformat()


def monotonic_ms() -> int:
    return time.monotonic_ns() // 1_000_000


def read_json(path: Path) -> Any:
    return json.loads(path.read_text(encoding="utf-8"))


def write_json(path: Path, value: Any, mode: int = 0o600) -> None:
    path.parent.mkdir(parents=True, exist_ok=True, mode=0o700)
    temporary = path.with_name(f".{path.name}.tmp")
    temporary.write_text(json.dumps(value, indent=2, sort_keys=True) + "\n", encoding="utf-8")
    temporary.chmod(mode)
    temporary.replace(path)


def run_command(
    args: list[str], *, cwd: Path | None = None,
    env: dict[str, str] | None = None, timeout: float | None = None,
    check: bool = True, text: bool = True,
) -> subprocess.CompletedProcess[Any]:
    result = subprocess.run(args, cwd=cwd, env=env, timeout=timeout, check=False,
                            capture_output=True, text=text)
    if check and result.returncode != 0:
        stderr = result.stderr if text else result.stderr.decode(errors="replace")
        stdout = result.stdout if text else result.stdout.decode(errors="replace")
        raise CommandError(
            f"command failed ({result.returncode}): {shlex.join(args)}\n"
            f"stdout: {stdout[-2000:]}\nstderr: {stderr[-4000:]}"
        )
    return result


def sha256_file(path: Path) -> str:
    digest = hashlib.sha256()
    with path.open("rb") as handle:
        for chunk in iter(lambda: handle.read(1024 * 1024), b""):
            digest.update(chunk)
    return digest.hexdigest()
