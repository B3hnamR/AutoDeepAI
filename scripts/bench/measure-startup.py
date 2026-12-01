#!/usr/bin/env python3
"""Measure how long the gateway takes to go from process start to serving /health.

Usage: python scripts/measure-startup.py <binary> <port> <dataPath> [--upstream-origin URL]

When the upstream points at an unreachable address (TEST-NET), the old implementation synchronously
fetched the model catalog on the startup path and only started listening after waiting out the full
timeout; the new implementation should be servable immediately.
"""
import argparse
import os
import subprocess
import sys
import time
import urllib.error
import urllib.request

DEFAULT_ORIGIN = "http://192.0.2.1:9"


def parse_args() -> argparse.Namespace:
    """argparse validates the arguments: a missing argument or a non-numeric port both produce a
    clear usage message."""
    ap = argparse.ArgumentParser(description="Measure gateway startup time until /health becomes servable")
    ap.add_argument("binary", help="path to the gateway executable")
    ap.add_argument("port", type=int, help="listen port (must be free)")
    ap.add_argument("data_path", help="state file path (deleted first, to force a cold start)")
    ap.add_argument("--upstream-origin", default=DEFAULT_ORIGIN,
                    help=f"upstream address, unreachable TEST-NET by default: {DEFAULT_ORIGIN}")
    return ap.parse_args()


def remove_stale(path: str) -> None:
    """Delete the leftover state file from the previous run (silently skip if absent)."""
    try:
        os.remove(path)
    except FileNotFoundError:
        return


def wait_until_ready(url: str, deadline_seconds: float) -> float:
    """Poll /health and return the number of seconds until the first 200; -1 on timeout."""
    started = time.perf_counter()
    deadline = time.time() + deadline_seconds
    last_error: Exception | None = None
    while time.time() < deadline:
        try:
            # url is always http://127.0.0.1:<int>/health: the script builds the scheme and host itself.
            with urllib.request.urlopen(url, timeout=0.5) as resp:  # noqa: S310
                if resp.status == 200:
                    return time.perf_counter() - started
        except (urllib.error.URLError, OSError, TimeoutError) as exc:
            # Failing to connect before the service is up is expected; keep only the last reason for
            # the timeout report.
            last_error = exc
        time.sleep(0.05)
    if last_error is not None:
        print(f"last error: {last_error}", file=sys.stderr)
    return -1.0


def main() -> int:
    args = parse_args()
    binary, port, data_path, origin = args.binary, args.port, args.data_path, args.upstream_origin
    remove_stale(data_path)

    env = dict(os.environ)
    env["DEEPAI_API_ORIGIN"] = origin
    env["NO_COLOR"] = "1"

    started = time.perf_counter()
    proc = subprocess.Popen(
        [binary, "-port", str(port), "-no-import", "-data", data_path],
        env=env,
        stdout=subprocess.DEVNULL,
        stderr=subprocess.DEVNULL,
    )
    url = f"http://127.0.0.1:{port}/health"
    try:
        ready = wait_until_ready(url, deadline_seconds=60)
    finally:
        proc.terminate()
        try:
            proc.wait(timeout=5)
        except subprocess.TimeoutExpired:
            proc.kill()

    if ready < 0:
        print("TIMEOUT (60s)")
        return 1

    # started is only a fallback (wait_until_ready already times from its own start point).
    _ = time.perf_counter() - started
    print(f"{ready:.2f}s")
    return 0


if __name__ == "__main__":
    # Single catch-all at the entry point: bad arguments, a missing binary, a busy port and friends all
    # become one readable line, so callers never see a raw traceback.
    try:
        sys.exit(main())
    except (SystemExit, KeyboardInterrupt):
        raise
    except Exception as exc:  # noqa: BLE001 - top-level fallback
        print(f"measure-startup failed: {exc}", file=sys.stderr)
        sys.exit(1)
