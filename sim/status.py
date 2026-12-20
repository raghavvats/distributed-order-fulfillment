#!/usr/bin/env python3
"""Print per-service 5xx ratio, p95 latency and active alerts from Prometheus.

    python3 sim/status.py            # one snapshot
    python3 sim/status.py --watch 15 # refresh every 15s
"""

from __future__ import annotations

import argparse
import json
import os
import time
import urllib.parse
import urllib.request

PROMETHEUS_URL = os.environ.get("PROMETHEUS_URL", "http://localhost:9090")

ERROR_RATIO = ('sum by (service) (rate(http_requests_total{status=~"5.."}[1m]))'
               ' / sum by (service) (rate(http_requests_total[1m]))')
P95 = 'histogram_quantile(0.95, sum by (service, le) (rate(http_request_duration_seconds_bucket[1m])))'
RPS = 'sum by (service) (rate(http_requests_total[1m]))'


def query(expr: str) -> dict[str, float]:
    url = f"{PROMETHEUS_URL}/api/v1/query?" + urllib.parse.urlencode({"query": expr})
    with urllib.request.urlopen(url, timeout=5) as resp:
        data = json.load(resp)["data"]["result"]
    return {r["metric"].get("service", "?"): float(r["value"][1]) for r in data}


def alerts() -> list[dict]:
    with urllib.request.urlopen(f"{PROMETHEUS_URL}/api/v1/alerts", timeout=5) as resp:
        return json.load(resp)["data"]["alerts"]


def snapshot() -> None:
    errors, p95, rps = query(ERROR_RATIO), query(P95), query(RPS)
    print(time.strftime("%H:%M:%S"))
    print(f"  {'service':12s} {'req/s':>7s} {'5xx':>7s} {'p95':>8s}")
    for service in sorted(rps):
        e, l = errors.get(service, 0.0), p95.get(service, 0.0)
        e = 0.0 if e != e else e
        print(f"  {service:12s} {rps[service]:7.2f} {e:7.1%} {l * 1000:6.0f}ms")
    for a in alerts():
        labels = a["labels"]
        print(f"  ALERT {labels['alertname']} service={labels.get('service')} state={a['state']} "
              f"value={a['annotations'].get('value')}")


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("--watch", type=float, default=0, help="refresh interval in seconds")
    args = parser.parse_args()
    while True:
        snapshot()
        if not args.watch:
            return
        time.sleep(args.watch)


if __name__ == "__main__":
    main()
