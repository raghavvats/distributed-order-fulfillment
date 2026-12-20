"""Shared helpers for the deployment and incident replay tooling.

Standard library only, so the tools run with any Python 3.10+.
"""

from __future__ import annotations

import json
import os
import socket
import subprocess
import sys
import time
import urllib.error
import urllib.parse
import urllib.request
from datetime import datetime, timezone
from pathlib import Path

REPO_ROOT = Path(__file__).resolve().parent.parent
SIM_DIR = REPO_ROOT / "sim"
RUNS_DIR = SIM_DIR / "runs"
PROJECT = os.environ.get("COMPOSE_PROJECT", "dof")

SERVICES = ("gateway", "orders", "inventory", "payments", "fulfillment")

DEPLOY_WEBHOOK_URL = os.environ.get("DEPLOY_WEBHOOK_URL", "http://host.docker.internal:8000/api/deployments")
TOXIPROXY_URL = os.environ.get("TOXIPROXY_URL", "http://localhost:8474").rstrip("/")


def now_iso() -> str:
    return datetime.now(timezone.utc).isoformat(timespec="seconds")


def log(msg: str, **fields) -> None:
    extra = " ".join(f"{k}={v}" for k, v in fields.items())
    print(f"[{datetime.now().strftime('%H:%M:%S')}] {msg}{(' ' + extra) if extra else ''}", flush=True)


def run(cmd: list[str], *, cwd: Path | None = None, capture: bool = True, check: bool = True) -> str:
    proc = subprocess.run(cmd, cwd=cwd or REPO_ROOT, text=True,
                          stdout=subprocess.PIPE if capture else None,
                          stderr=subprocess.STDOUT if capture else None)
    if check and proc.returncode != 0:
        output = proc.stdout or ""
        raise RuntimeError(f"command failed ({proc.returncode}): {' '.join(cmd)}\n{output[-2000:]}")
    return (proc.stdout or "").strip()


def git(*args: str) -> str:
    return run(["git", *args])


def resolve_commit(ref: str) -> str:
    return git("rev-parse", "--verify", f"{ref}^{{commit}}")


def container_name(service: str) -> str:
    return f"{PROJECT}-{service}-1"


def overlay_active() -> bool:
    """True when the stack was started with sim/docker-compose.sim.yml."""
    out = run(["docker", "ps", "--filter", f"name=^{container_name('toxiproxy')}$", "--format", "{{.Names}}"], check=False)
    return bool(out.strip())


def compose_cmd() -> list[str]:
    cmd = ["docker", "compose", "-f", str(REPO_ROOT / "docker-compose.yml")]
    if overlay_active():
        cmd += ["-f", str(SIM_DIR / "docker-compose.sim.yml")]
    return cmd


def wait_healthy(service: str, timeout: float = 90) -> bool:
    deadline = time.time() + timeout
    name = container_name(service)
    while time.time() < deadline:
        status = run(["docker", "inspect", "-f", "{{if .State.Health}}{{.State.Health.Status}}{{else}}{{.State.Status}}{{end}}", name],
                     check=False)
        if status in ("healthy", "running"):
            return True
        time.sleep(1)
    return False


def host_reachable_url(url: str) -> str:
    """host.docker.internal only resolves inside containers. When these tools
    run directly on the host, the same endpoint is reachable via localhost."""
    parsed = urllib.parse.urlsplit(url)
    if parsed.hostname != "host.docker.internal":
        return url
    try:
        socket.gethostbyname(parsed.hostname)
        return url
    except OSError:
        netloc = parsed.netloc.replace("host.docker.internal", "localhost")
        return urllib.parse.urlunsplit(parsed._replace(netloc=netloc))


def http_json(method: str, url: str, body: dict | None = None, timeout: float = 5) -> tuple[int, str]:
    data = json.dumps(body).encode() if body is not None else None
    req = urllib.request.Request(url, data=data, method=method, headers={"Content-Type": "application/json"})
    try:
        with urllib.request.urlopen(req, timeout=timeout) as resp:
            return resp.status, resp.read().decode()
    except urllib.error.HTTPError as exc:
        return exc.code, exc.read().decode()


def fail(msg: str) -> None:
    print(f"error: {msg}", file=sys.stderr)
    sys.exit(1)
