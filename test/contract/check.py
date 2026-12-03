"""Run Ruff and ty checks for test/contract."""

from __future__ import annotations

import argparse
import os
import subprocess
import sys
from pathlib import Path

CONTRACT_DIR = Path("test/contract")
REPO_ROOT = Path(__file__).resolve().parents[2]


def git_indexed_python_files() -> list[str]:
    completed = subprocess.run(
        ["git", "ls-files", "-z", "--", CONTRACT_DIR.as_posix()],
        cwd=REPO_ROOT,
        check=False,
        capture_output=True,
    )
    if completed.returncode != 0:
        if completed.stderr:
            sys.stderr.buffer.write(completed.stderr)
        raise SystemExit(completed.returncode)
    paths = [os.fsdecode(raw) for raw in completed.stdout.split(b"\0") if raw]
    return [
        path
        for path in dict.fromkeys(paths)
        if path.endswith(".py") and (REPO_ROOT / path).is_file()
    ]


def build_command(
    tool: str,
    requirement: str,
    targets: list[str] | None,
) -> list[str]:
    base = ["uv", "run", "--no-project", "--with", requirement]
    if tool == "ruff-check":
        if targets is None:
            return [*base, "ruff", "check", CONTRACT_DIR.as_posix()]
        return [*base, "ruff", "check", "--force-exclude", *targets]
    if tool == "ruff-format":
        if targets is None:
            return [*base, "ruff", "format", "--check", CONTRACT_DIR.as_posix()]
        return [*base, "ruff", "format", "--check", "--force-exclude", *targets]
    if tool == "ty":
        command = [*base, "ty", "check", "--project", CONTRACT_DIR.as_posix()]
        if targets is not None:
            command.extend(["--force-exclude", *targets])
        return command
    raise ValueError(f"Unsupported check tool: {tool}")


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("tool", choices=("ruff-check", "ruff-format", "ty"))
    parser.add_argument(
        "--with",
        dest="requirement",
        required=True,
        help="Pinned uv --with requirement, e.g. ruff==0.17.6",
    )
    parser.add_argument(
        "--git-index",
        action="store_true",
        help="Check only Git-indexed Python files under test/contract",
    )
    args = parser.parse_args(argv)

    targets: list[str] | None = None
    if args.git_index:
        targets = git_indexed_python_files()
        if not targets:
            return 0

    command = build_command(args.tool, args.requirement, targets)
    return subprocess.run(command, cwd=REPO_ROOT, check=False).returncode


if __name__ == "__main__":
    raise SystemExit(main())
