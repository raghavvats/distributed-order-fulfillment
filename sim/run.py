#!/usr/bin/env python3
"""Replay an incident scenario against the running stack.

    python3 sim/run.py --list
    python3 sim/run.py payments-client-timeouts
    python3 sim/run.py inventory-cpu-contention --hold 300 --speed 2
    python3 sim/run.py --restore

A scenario (sim/scenarios/<name>.json) is a timeline of steps, each with an
offset in seconds:

    deploy        deploy a git revision to a service (posts the deploy webhook)
    toxic         add a Toxiproxy toxic (needs `make sim-up`)
    clear_toxics  remove every toxic
    cpu_limit     cap a service container's CPU (docker update --cpus)
    cpu_hog       start busy processes inside a service container (noisy neighbour)
    cpu_restore   stop busy processes and lift the CPU cap

After the timeline, the runner holds the incident for `hold_seconds` and then
restores the baseline (clears toxics and CPU caps, redeploys main to every
service that was deployed during the scenario) unless --no-restore is given.
Each run is recorded in sim/runs/<timestamp>-<scenario>.json.
"""

from __future__ import annotations

import argparse
import json
import time
from pathlib import Path

from common import (RUNS_DIR, SERVICES, SIM_DIR, TOXIPROXY_URL, container_name, fail, http_json, log, now_iso,
                    overlay_active, resolve_commit, run)
from deploy import deploy

SCENARIO_DIR = SIM_DIR / "scenarios"
BASELINE_REF = "main"


def load_scenario(name: str) -> dict:
    path = SCENARIO_DIR / f"{name}.json"
    if not path.exists():
        fail(f"no scenario named {name!r}; try --list")
    return json.loads(path.read_text())


def list_scenarios() -> None:
    for path in sorted(SCENARIO_DIR.glob("*.json")):
        s = json.loads(path.read_text())
        print(f"{path.stem:32s} {s.get('category', ''):15s} {s.get('summary', '')}")


# --- step handlers ------------------------------------------------------------

def step_deploy(step: dict, ctx: dict) -> dict:
    event = deploy(step["service"], step["ref"], step.get("deployed_by", "release-bot"))
    ctx["deployed"].add(step["service"])
    return {"sha": event["sha"], "version": event["version"]}


def step_toxic(step: dict, ctx: dict) -> dict:
    if not overlay_active():
        fail("this scenario needs the Toxiproxy overlay: run `make sim-up` first")
    proxy = step["proxy"]
    toxic = {
        "name": step.get("name", f"{step['type']}_{step.get('stream', 'downstream')}"),
        "type": step["type"],
        "stream": step.get("stream", "downstream"),
        "toxicity": step.get("toxicity", 1.0),
        "attributes": step.get("attributes", {}),
    }
    status, body = http_json("POST", f"{TOXIPROXY_URL}/proxies/{proxy}/toxics", toxic)
    if status >= 300:
        fail(f"toxiproxy rejected toxic for {proxy}: {status} {body}")
    ctx["toxics"] = True
    return {"proxy": proxy, "toxic": toxic["name"]}


def clear_toxics() -> None:
    try:
        status, body = http_json("GET", f"{TOXIPROXY_URL}/proxies")
    except OSError:
        return
    if status != 200:
        return
    for name, proxy in json.loads(body).items():
        for toxic in proxy.get("toxics", []):
            http_json("DELETE", f"{TOXIPROXY_URL}/proxies/{name}/toxics/{toxic['name']}")


def step_clear_toxics(step: dict, ctx: dict) -> dict:
    clear_toxics()
    return {}


def step_cpu_limit(step: dict, ctx: dict) -> dict:
    name = container_name(step["service"])
    run(["docker", "update", "--cpus", str(step["cpus"]), name])
    ctx["cpu_limited"].add(step["service"])
    return {"container": name, "cpus": step["cpus"]}


HOG_COMMAND = "yes"


def step_cpu_hog(step: dict, ctx: dict) -> dict:
    """Start busy processes inside the container so they compete with the service for its CPU quota."""
    name = container_name(step["service"])
    workers = int(step.get("workers", 2))
    for _ in range(workers):
        run(["docker", "exec", "-d", name, "sh", "-c", f"exec {HOG_COMMAND} > /dev/null"])
    ctx["cpu_limited"].add(step["service"])
    return {"container": name, "workers": workers}


def cpu_restore(service: str) -> None:
    name = container_name(service)
    run(["docker", "exec", name, "pkill", "-x", HOG_COMMAND], check=False)
    # `--cpus 0` is ignored by `docker update`; the host CPU count is equivalent to no cap.
    ncpu = run(["docker", "info", "--format", "{{.NCPU}}"], check=False) or "1"
    run(["docker", "update", "--cpus", ncpu, name], check=False)


def step_cpu_restore(step: dict, ctx: dict) -> dict:
    cpu_restore(step["service"])
    ctx["cpu_limited"].discard(step["service"])
    return {}


HANDLERS = {
    "deploy": step_deploy,
    "toxic": step_toxic,
    "clear_toxics": step_clear_toxics,
    "cpu_limit": step_cpu_limit,
    "cpu_hog": step_cpu_hog,
    "cpu_restore": step_cpu_restore,
}


def restore(deployed: set[str], cpu_limited: set[str], deployed_by: str = "release-bot") -> list[dict]:
    log("restoring baseline")
    clear_toxics()
    for service in cpu_limited:
        cpu_restore(service)
    events = []
    for service in sorted(deployed):
        events.append(deploy(service, BASELINE_REF, deployed_by))
    return events


def run_scenario(name: str, speed: float, hold: float | None, do_restore: bool) -> None:
    scenario = load_scenario(name)
    if scenario.get("requires_overlay") and not overlay_active():
        fail("this scenario needs the Toxiproxy overlay: run `make sim-up` first")

    # Resolve every revision up front so a typo fails before anything changes.
    for step in scenario["steps"]:
        if step["action"] == "deploy":
            if step["service"] not in SERVICES:
                fail(f"unknown service in step: {step}")
            resolve_commit(step["ref"])

    ctx = {"deployed": set(), "cpu_limited": set()}
    record = {"scenario": name, "started_at": now_iso(), "steps": []}
    start = time.time()
    log("scenario started", scenario=name, steps=len(scenario["steps"]))
    try:
        for step in sorted(scenario["steps"], key=lambda s: s["at"]):
            due = start + step["at"] / speed
            if (wait := due - time.time()) > 0:
                time.sleep(wait)
            log("step", action=step["action"], at=f"+{int(time.time() - start)}s",
                **{k: v for k, v in step.items() if k in ("service", "ref", "proxy", "type", "cpus")})
            result = HANDLERS[step["action"]](step, ctx)
            record["steps"].append({**step, "executed_at": now_iso(), "result": result})

        hold_for = (hold if hold is not None else scenario.get("hold_seconds", 360)) / speed
        log("holding incident", seconds=int(hold_for))
        time.sleep(hold_for)
    except KeyboardInterrupt:
        log("interrupted")
    finally:
        if do_restore:
            record["restored"] = restore(ctx["deployed"], ctx["cpu_limited"],
                                         scenario.get("restored_by", "release-bot"))
        record["finished_at"] = now_iso()
        RUNS_DIR.mkdir(parents=True, exist_ok=True)
        out = RUNS_DIR / f"{time.strftime('%Y%m%dT%H%M%S')}-{name}.json"
        out.write_text(json.dumps(record, indent=2))
        log("scenario finished", record=str(out.relative_to(SIM_DIR.parent)))


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("scenario", nargs="?")
    parser.add_argument("--list", action="store_true", help="list scenarios")
    parser.add_argument("--restore", action="store_true", help="clear all conditions and redeploy main everywhere")
    parser.add_argument("--speed", type=float, default=1.0, help="compress the timeline by this factor")
    parser.add_argument("--hold", type=float, default=None, help="seconds to hold the incident before restoring")
    parser.add_argument("--no-restore", action="store_true", help="leave the incident in place")
    args = parser.parse_args()

    if args.list:
        return list_scenarios()
    if args.restore:
        restore(set(SERVICES), set(SERVICES))
        return
    if not args.scenario:
        parser.error("a scenario name is required (or --list / --restore)")
    run_scenario(args.scenario, args.speed, args.hold, not args.no_restore)


if __name__ == "__main__":
    main()
