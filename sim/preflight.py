#!/usr/bin/env python3
"""Check that the environment is clean before replaying an incident scenario.

    python3 sim/preflight.py

Checks:

    port 8000     only Docker may listen; a stray process (e.g. webhook_sink.py)
                  would swallow Alertmanager and deploy webhooks meant for the platform
    processes     no other webhook_sink.py, sim/run.py or benchmark.run running
    containers    every service plus Prometheus and Alertmanager is running
    cpu hogs      no leftover `yes` processes from a cpu_hog step
    baseline      Prometheus has no firing or pending alerts

Every problem is printed; the exit status is non-zero if any check fails.
sim/run.py runs this automatically before a scenario (skip with --skip-preflight).
"""

from __future__ import annotations

import json
import os
import sys
import urllib.request

from common import SERVICES, container_name, log, run

PROMETHEUS_URL = os.environ.get("PROMETHEUS_URL", "http://localhost:9090").rstrip("/")
PLATFORM_PORT = 8000
STRAY_PATTERNS = ("webhook_sink.py", "sim/run.py", "benchmark.run")
HOG_COMMAND = "yes"


class Report:
    def __init__(self) -> None:
        self.problems: list[str] = []
        self.warnings: list[str] = []

    def problem(self, msg: str) -> None:
        self.problems.append(msg)

    def warn(self, msg: str) -> None:
        self.warnings.append(msg)


def process_table() -> dict[int, tuple[int, str]]:
    """pid -> (ppid, command line)"""
    out = run(["ps", "-axo", "pid=,ppid=,command="], check=False)
    table = {}
    for line in out.splitlines():
        parts = line.split(None, 2)
        if len(parts) == 3 and parts[0].isdigit() and parts[1].isdigit():
            table[int(parts[0])] = (int(parts[1]), parts[2])
    return table


def check_port(report: Report, procs: dict[int, tuple[int, str]]) -> None:
    try:
        out = run(["lsof", "-nP", f"-iTCP:{PLATFORM_PORT}", "-sTCP:LISTEN"], check=False)
    except FileNotFoundError:
        report.warn(f"lsof not found; cannot check port {PLATFORM_PORT} listeners")
        return
    listeners: dict[int, str] = {}
    for line in out.splitlines()[1:]:
        parts = line.split()
        if len(parts) >= 2 and parts[1].isdigit():
            listeners.setdefault(int(parts[1]), parts[0])
    if not listeners:
        report.warn(f"nothing is listening on port {PLATFORM_PORT}; is the incident response platform up?")
        return
    for pid, command in sorted(listeners.items()):
        if command.startswith("com.docke") or command in ("docker-proxy", "vpnkit"):
            continue
        cmdline = procs.get(pid, (0, command))[1]
        report.problem(f"non-Docker process listening on port {PLATFORM_PORT}: pid {pid} ({cmdline}); "
                       f"it will intercept webhooks meant for the platform. Stop it: kill {pid}")


def check_processes(report: Report, procs: dict[int, tuple[int, str]]) -> None:
    # Exclude this process and its ancestors, so a run.py (or make) that invoked us isn't flagged.
    ignore, pid = set(), os.getpid()
    while pid and pid not in ignore:
        ignore.add(pid)
        pid = procs.get(pid, (0, ""))[0]
    for pid, (_, cmdline) in sorted(procs.items()):
        if pid in ignore:
            continue
        for pattern in STRAY_PATTERNS:
            if pattern in cmdline:
                report.problem(f"stray {pattern} process: pid {pid} ({cmdline}). Stop it: kill {pid}")
                break


def check_containers(report: Report) -> list[str]:
    """Returns the service containers that are running."""
    try:
        out = run(["docker", "ps", "--filter", "status=running", "--format", "{{.Names}}"])
    except (RuntimeError, FileNotFoundError) as exc:
        report.problem(f"cannot list containers ({str(exc).splitlines()[0]}); is Docker running?")
        return []
    names = set(out.split())
    running = []
    for service in (*SERVICES, "prometheus", "alertmanager"):
        name = container_name(service)
        if name in names:
            if service in SERVICES:
                running.append(service)
        else:
            report.problem(f"container {name} is not running. Start the stack: make up")
    return running


def check_cpu_hogs(report: Report, services: list[str]) -> None:
    for service in services:
        name = container_name(service)
        pids = run(["docker", "exec", name, "pgrep", "-x", HOG_COMMAND], check=False).split()
        if pids:
            report.problem(f"{len(pids)} leftover `{HOG_COMMAND}` process(es) in {name} from a cpu_hog step. "
                           "Clear them: python3 sim/run.py --restore")


def check_alerts(report: Report) -> None:
    try:
        with urllib.request.urlopen(f"{PROMETHEUS_URL}/api/v1/alerts", timeout=5) as resp:
            alerts = json.load(resp)["data"]["alerts"]
    except (OSError, ValueError, KeyError) as exc:
        report.warn(f"cannot query Prometheus at {PROMETHEUS_URL} ({exc}); baseline health not checked")
        return
    for a in alerts:
        if a.get("state") in ("firing", "pending"):
            labels = a.get("labels", {})
            report.problem(f"alert {labels.get('alertname')} service={labels.get('service')} is {a['state']} "
                           f"(value={a.get('annotations', {}).get('value')}); wait for the stack to return to baseline")


def preflight() -> bool:
    """Run every check, print the results, and return True if the environment is clean."""
    report = Report()
    procs = process_table()
    check_port(report, procs)
    check_processes(report, procs)
    running = check_containers(report)
    check_cpu_hogs(report, running)
    check_alerts(report)

    for msg in report.warnings:
        log(f"preflight warning: {msg}")
    for msg in report.problems:
        log(f"preflight FAIL: {msg}")
    if report.problems:
        log("preflight failed", problems=len(report.problems), warnings=len(report.warnings))
        return False
    log("preflight passed", warnings=len(report.warnings))
    return True


def main() -> None:
    sys.exit(0 if preflight() else 1)


if __name__ == "__main__":
    main()
