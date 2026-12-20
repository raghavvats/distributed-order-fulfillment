#!/usr/bin/env python3
"""Deploy a Git commit to one service and announce it.

    python3 sim/deploy.py orders 3f2c1ab --by maya.patel

Steps:
  1. Export the repository at <sha> into a clean build context.
  2. Build the service image from that tree (tagged :<short-sha> and :latest).
  3. Recreate only that service's container and wait until it is healthy.
  4. POST {"service", "sha", "version", "deployed_by"} to DEPLOY_WEBHOOK_URL
     (default http://host.docker.internal:8000/api/deployments).

Every deployment is also appended to sim/runs/deployments.jsonl.
"""

from __future__ import annotations

import argparse
import getpass
import json
import shutil
import subprocess
import tempfile
from pathlib import Path

from common import (DEPLOY_WEBHOOK_URL, RUNS_DIR, SERVICES, compose_cmd, fail, git, host_reachable_url, http_json,
                    log, now_iso, resolve_commit, run, wait_healthy)


def export_tree(sha: str, dest: Path) -> None:
    archive = subprocess.Popen(["git", "archive", "--format=tar", sha], cwd=git("rev-parse", "--show-toplevel"),
                               stdout=subprocess.PIPE)
    subprocess.run(["tar", "-x", "-C", str(dest)], stdin=archive.stdout, check=True)
    if archive.wait() != 0:
        raise RuntimeError(f"git archive {sha} failed")


def deploy(service: str, ref: str, deployed_by: str, *, notify: bool = True, webhook_url: str | None = None) -> dict:
    if service not in SERVICES:
        fail(f"unknown service {service!r}; expected one of {', '.join(SERVICES)}")
    sha = resolve_commit(ref)
    version = sha[:7]
    log("deploying", service=service, version=version, by=deployed_by)

    build_dir = Path(tempfile.mkdtemp(prefix=f"dof-{service}-{version}-"))
    try:
        export_tree(sha, build_dir)
        dockerfile = build_dir / "services" / service / "Dockerfile"
        if not dockerfile.exists():
            fail(f"{service} has no Dockerfile at {sha}")
        run(["docker", "build", "-q", "-f", str(dockerfile),
             "-t", f"dof/{service}:{version}", "-t", f"dof/{service}:latest",
             "--build-arg", f"GIT_SHA={version}",
             "--label", f"org.opencontainers.image.revision={sha}",
             str(build_dir)])
    finally:
        shutil.rmtree(build_dir, ignore_errors=True)

    run([*compose_cmd(), "up", "-d", "--no-deps", "--no-build", "--force-recreate", service])
    if not wait_healthy(service):
        log("warning: service did not report healthy in time", service=service)

    event = {"service": service, "sha": sha, "version": version, "deployed_by": deployed_by}
    url = host_reachable_url(webhook_url or DEPLOY_WEBHOOK_URL)
    if notify:
        try:
            status, body = http_json("POST", url, event)
            log("deployment webhook delivered", status=status, url=url)
        except OSError as exc:
            log("warning: deployment webhook not delivered", url=url, error=exc)

    RUNS_DIR.mkdir(parents=True, exist_ok=True)
    with open(RUNS_DIR / "deployments.jsonl", "a") as fh:
        fh.write(json.dumps({**event, "deployed_at": now_iso()}) + "\n")
    log("deployed", service=service, version=version)
    return event


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("service", choices=SERVICES)
    parser.add_argument("ref", help="commit SHA, branch or any git revision")
    parser.add_argument("--by", default=getpass.getuser(), help="name recorded as deployed_by")
    parser.add_argument("--webhook-url", default=None, help=f"override DEPLOY_WEBHOOK_URL ({DEPLOY_WEBHOOK_URL})")
    parser.add_argument("--no-webhook", action="store_true", help="skip the deployment webhook")
    args = parser.parse_args()
    deploy(args.service, args.ref, args.by, notify=not args.no_webhook, webhook_url=args.webhook_url)


if __name__ == "__main__":
    main()
