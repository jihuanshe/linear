"""Build the v2 Go CLI into an isolated acceptance directory."""

from __future__ import annotations

import os
import subprocess
from pathlib import Path


def resolve_version() -> str:
    try:
        sha = subprocess.check_output(
            ["git", "rev-parse", "--short=7", "HEAD"],
            text=True,
            stderr=subprocess.DEVNULL,
        ).strip()
        ts = subprocess.check_output(
            ["git", "show", "-s", "--format=%ct", "HEAD"],
            text=True,
            stderr=subprocess.DEVNULL,
        ).strip()
        if sha and ts:
            return f"0.0.{ts}-g{sha}"
    except (OSError, subprocess.CalledProcessError):
        pass
    return "0.0.0-dev"


def main() -> None:
    root = Path("outputs/contract-install").resolve()
    bin_dir = root / "bin"
    bin_dir.mkdir(parents=True, exist_ok=True)
    target = bin_dir / ("linear.exe" if os.name == "nt" else "linear")

    env = os.environ.copy()
    env["CGO_ENABLED"] = "0"
    version = resolve_version()
    ldflags = f"-s -w -X main.version={version}"
    subprocess.run(
        [
            "go",
            "build",
            "-trimpath",
            f"-ldflags={ldflags}",
            "-o",
            str(target),
            "./cmd/linear",
        ],
        env=env,
        check=True,
    )
    print(target)


if __name__ == "__main__":
    main()
