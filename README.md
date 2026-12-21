# Distributed Order Fulfillment

A small but realistic e-commerce backend: five Go services behind an API
gateway, PostgreSQL with a schema per service, synthetic traffic, and a full
observability pipeline (Prometheus, Alertmanager, Loki, Jaeger, Grafana). An
optional simulation layer replays production-style incidents (code and
configuration changes, plus infrastructure trouble) with realistic deploy
history around them.

```
traffic -> gateway -> orders -> inventory
                    \         -> payments -> payment-provider
                     \        -> fulfillment -> payments, orders
                      -> inventory
```

Full edge list: [docs/call_edges.md](docs/call_edges.md).

## Quickstart

Requirements: Docker (with Compose v2), `make`, Python 3.10+ (only for the
simulation tooling; no Go toolchain needed on the host).

```bash
make up          # build and start everything, including the traffic generator
make status      # per-service req/s, 5xx ratio, p95 latency, active alerts
make invariants  # business invariant checks (all result tables should be empty)
make test        # unit tests (run in a golang container)
make test-integration   # integration tests against the running stack
make down        # stop (keeps data); `make reset` also deletes volumes
```

Traffic starts automatically with `make up` at `TRAFFIC_RPS` (default 10
req/s) across 50 synthetic users (`u-0001`..`u-0050`).

Try the API:

```bash
curl -s localhost:8080/api/v1/products?limit=3 | jq
curl -s -X POST localhost:8080/api/v1/orders \
  -H 'X-User-ID: u-0001' -H 'Idempotency-Key: demo-order-0001' -H 'Content-Type: application/json' \
  -d '{"items":[{"sku":"ELC-0101","quantity":1}],"currency":"USD","payment_method":"tok_visa",
       "shipping_method":"standard",
       "shipping_address":{"name":"Ada","line1":"1 Main St","city":"Austin","postal_code":"78701","country":"US"}}' | jq
```

## Services

| Service          | Port (host) | Responsibility |
|------------------|-------------|----------------|
| gateway          | 8080 | Public API (`/api/v1/...`), request IDs, `X-User-ID` auth, idempotency key defaulting |
| orders           | 8081 | Order state machine and saga orchestration, idempotent submission, compensation, recovery sweeper |
| inventory        | 8082 | Catalog, transactional stock reservations (`SELECT ... FOR UPDATE`, `CHECK (available >= 0)`), commit/release, reservation expiry |
| payments         | 8083 | Authorize / capture / void with idempotent operations; never captures twice |
| fulfillment      | 8084 | Shipments; background worker captures payment, ships, and notifies orders |
| payment-provider | 8090 | Stub external card processor (test tokens `tok_decline`, `tok_insufficient_funds`, `tok_error`, `tok_timeout`) |
| postgres         | 5433 | One database, schemas `orders`, `inventory`, `payments`, `fulfillment`, each owned by its own role |

Observability: Prometheus 9090, Alertmanager 9093, Loki 3100, Jaeger UI
16686 (OTLP HTTP 4318), Grafana 3000 (anonymous admin, datasources
pre-provisioned). Every host port can be overridden via the variables in
`docker-compose.yml` (e.g. `GATEWAY_PORT=18080 make up`).

### Order lifecycle

```
PENDING -> INVENTORY_RESERVED -> PAYMENT_AUTHORIZED -> CONFIRMED -> FULFILLMENT_REQUESTED -> FULFILLED

any state before FULFILLED -> COMPENSATING -> FAILED | CANCELLED
PENDING -> FAILED            (rejected before anything was reserved)
```

Order submission requires an `Idempotency-Key`; replays return the original
response with `Idempotent-Replayed: true`. Payment calls carry their own
idempotency keys. Any failure after inventory is reserved moves the order to
`COMPENSATING`, which releases stock and voids the authorization; a sweeper
retries compensation and resumes orders left mid-flight. Invariants (checked
by `make invariants` and the integration tests):

- inventory never goes negative;
- a payment is captured at most once;
- failed or cancelled orders eventually release their stock;
- a confirmed order always has an authorized payment.

## Observability contract

- **Metrics** (every service, `/metrics`): `http_requests_total{service,status}`,
  `http_request_duration_seconds{service}` (histogram), plus outbound
  `http_client_requests_total{service,peer,outcome}`.
- **Alerts** (`infra/prometheus/alerts.yml`): `HighErrorRate` (5xx ratio
  > 0.05 for 1m, `severity=critical`, `metric=error_rate`) and
  `HighLatencyP95` (p95 above a per-service threshold for 1m,
  `severity=warning`, `metric=latency_p95`): 0.15s for `inventory` and
  `fulfillment`, whose baseline p95 is ~0.005s, and 0.5s for every other
  service (baseline ~0.18s). The `threshold` annotation carries the value
  that applies to the alerting service. Labels: `service`, `severity`, `metric`;
  annotations: `summary`, `value`, `threshold`.
- **Alertmanager** posts to `ALERT_WEBHOOK_URL` (default
  `http://host.docker.internal:8000/api/alerts/alertmanager`) with
  `send_resolved: true`.
- **Logs**: one JSON object per line with `ts, service, level, msg, endpoint,
  status, request_id, user_id, trace_id`; unhandled errors and panics add
  `exception` and `stacktrace`. Alloy ships container logs to Loki with
  exactly two stream labels: `service` and `level` (`info|warning|error`).
- **Traces**: OTLP to Jaeger. `service.name` equals the metrics `service`
  label. Spans cover inbound HTTP (named by route), outbound HTTP, Postgres
  queries, and background jobs. `X-Request-ID` and `X-User-ID` propagate with
  the W3C trace context.

## Configuration

Common to all Go services:

| Variable | Default | |
|---|---|---|
| `PORT` | `8080` | listen port inside the container |
| `DATABASE_URL` | — | Postgres DSN (per-service role) |
| `DB_MAX_CONNS` | `10` | pool size |
| `LOG_LEVEL` | `info` | |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | `http://jaeger:4318` | |
| `OTEL_ENABLED` | `true` | |

Service specific (timeouts are per attempt; retries apply only to idempotent
calls and to 502/503/504/429 or transport errors, with jittered backoff):

| Service | Variable | Default |
|---|---|---|
| gateway | `ORDERS_TIMEOUT` / `ORDERS_MAX_RETRIES` | `30s` / `1` |
| gateway | `INVENTORY_TIMEOUT` / `INVENTORY_MAX_RETRIES` | `2s` / `2` |
| orders | `INVENTORY_TIMEOUT`, `PAYMENTS_TIMEOUT`, `FULFILLMENT_TIMEOUT` | `2s`, `3s`, `2s` |
| orders | `DOWNSTREAM_MAX_RETRIES` | `2` |
| orders | `RECOVERY_SWEEP_INTERVAL`, `STUCK_ORDER_AFTER` | `5s`, `60s` |
| inventory | `RESERVATION_TTL`, `RESERVATION_REAPER_INTERVAL`, `REPLENISH_INTERVAL` | `10m`, `15s`, `30s` |
| payments | `PAYMENT_PROVIDER_TIMEOUT`, `PAYMENT_PROVIDER_MAX_RETRIES` | `2s`, `1` |
| payments | `OPERATION_STALE_AFTER` | `30s` |
| fulfillment | `PAYMENTS_TIMEOUT`, `ORDERS_TIMEOUT`, `DOWNSTREAM_MAX_RETRIES` | `3s`, `2s`, `2` |
| fulfillment | `PICK_DELAY`, `SHIP_MAX_ATTEMPTS`, `WORKER_INTERVAL`, `NOTIFY_INTERVAL` | `5s`, `8`, `2s`, `3s` |
| payment-provider | `PROVIDER_BASE_LATENCY`, `PROVIDER_LATENCY_JITTER` | `40ms`, `80ms` |
| traffic | `TRAFFIC_RPS`, `TRAFFIC_USERS`, `TRAFFIC_SEED` | `10`, `50`, random |
| alertmanager | `ALERT_WEBHOOK_URL` | `http://host.docker.internal:8000/api/alerts/alertmanager` |
| jaeger | `JAEGER_MAX_TRACES` | `2000` (in-memory storage cap; roughly the last few minutes) |

## Deployments

`make deploy SERVICE=orders SHA=<commit> BY=<name>` builds the service from
that commit (`git archive`, so the working tree is untouched), tags the
image, recreates only that container, waits for it to become healthy, and
POSTs to `DEPLOY_WEBHOOK_URL` (default
`http://host.docker.internal:8000/api/deployments`):

```json
{"service": "orders", "sha": "<full sha>", "version": "<short sha>", "deployed_by": "<name>"}
```

Every deploy is also appended to `sim/runs/deployments.jsonl`. When run on the
host and `host.docker.internal` does not resolve, the tooling falls back to
`localhost` for the same URL. `python3 sim/webhook_sink.py` is a tiny receiver
that prints alert and deploy webhooks; use it only when the incident response
platform is not running. It must never share port 8000 with the platform: on
macOS it can bind alongside Docker's listener and silently answer 200 to
webhooks meant for the platform. If the platform is up, run the sink on another
port (e.g. `--port 8001`). `make preflight` (also run automatically by
`sim/run.py`) fails if a non-Docker process is listening on port 8000.

## Incident simulation (optional)

Nothing under `sim/` or `evaluation/` is needed to run the application.

```bash
make sim-up                         # put Toxiproxy in the payments/inventory DB and provider paths
make scenarios                      # list scenarios
make scenario NAME=payments-db-latency
python3 sim/run.py packing-slip-notes --hold 150   # shorter incident window
make restore                        # clear toxics/CPU caps, redeploy main everywhere
make sim-down                       # back to the plain stack
```

A scenario (`sim/scenarios/<name>.json`) is a timeline of steps: `deploy`
(a commit to a service, with `deployed_by`), `toxic` (Toxiproxy), `cpu_limit`
(`docker update --cpus`), `cpu_hog` (busy processes inside a container that
compete for its CPU quota), `cpu_restore`, and `clear_toxics`. After the
timeline the runner holds the incident (`hold_seconds`, default 360s, enough
for alerts with `for: 1m` to fire), then restores the baseline. Each run is
recorded under `sim/runs/`.

After a restore (including `make restore`) the runner waits until the stack is
back at baseline before it exits: every service's p95 under 0.05s (inventory,
fulfillment) or 0.3s (others) and no alert pending or firing, sustained for
2 minutes (gives up after 15 minutes; `--no-settle` / `--settle-timeout`
change this). The run record gets a `settle` entry with `baseline_at`.

The wait exists because of the host, not the scenarios. On Docker Desktop the
whole stack shares one VM, and by default the VM gets as many vCPUs as the Mac
has cores. When other host processes are busy, the VM's vCPUs are scheduled
late and every container stalls together for tens of seconds at a time: p95
rises in inventory, fulfillment, payments, orders and gateway at the same
moment, Go scheduler latency and CPU per request rise in every container
(Prometheus included) while request rates stay flat, and payment-provider,
whose latency is a fixed delay, barely moves. These stalls also occur with no
scenario running, so a restore cannot avoid them, but one that lands just
after a run looks like an aftershock of it and can open an incident that no
scenario caused. If they are frequent, close other heavy host workloads or
give the Docker VM fewer CPUs than the host has cores.

| Scenario | Kind | What happens |
|---|---|---|
| `payments-client-timeouts` | config change | a deploy removes in-process retries and lowers downstream timeouts in orders |
| `catalog-sales-ranking` | code change | catalog listings gain an expensive per-product query |
| `packing-slip-notes` | code change | shipment creation panics for orders without delivery notes |
| `payments-db-latency` | infrastructure | latency between payments and Postgres |
| `payment-provider-timeouts` | infrastructure | the external payment provider slows past the client timeout |
| `inventory-cpu-contention` | infrastructure | the inventory container is starved of CPU |

Each scenario also deploys one or two ordinary, unrelated commits to other
services around the same time. Scenario commits live on the
`release/2026.12-a` .. `release/2026.12-f` branches and are referenced by
full SHA. The answer key, mapping each scenario to the commit responsible (or
`null` when no code change is responsible), is in
[evaluation/ground_truth.json](evaluation/ground_truth.json), outside the
service code. `make lint-history` checks every commit message and source
comment against `evaluation/banned_terms.json`.

## Repository layout

```
services/<name>/        Go service code, Dockerfile, SQL migrations (embedded)
libs/platform/          shared logging, metrics, tracing, HTTP server/client, DB helpers
infra/                  Postgres init, Prometheus, Alertmanager, Loki, Alloy, Grafana, provider stub
traffic/                async Python traffic generator
tests/integration/      Go integration tests (build tag `integration`)
scripts/                invariant checks
sim/                    deploy tool, scenario runner, Toxiproxy overlay, status/lint helpers
evaluation/             ground truth and wording rules for the scenarios
docs/                   call edges
```

## Notes on implementation choices

- **One Go module** at the repo root instead of a module per service plus
  `go.work`. Services share `libs/platform` and build from the repo-root
  context; deploys still only rebuild the affected service.
- **Go 1.26** (`golang:1.26-alpine`): the current OpenTelemetry Go SDK
  requires it.
- **Scenarios are JSON** and reference commits by SHA, so they work from a
  fresh clone without local branches.
- **Release branch names** (`release/2026.12-x`) instead of
  `scenario/<name>`, so branch names don't describe the incident.
- **No investigation or RCA logic** is included; the system only produces
  the signals (metrics, alerts, logs, traces, deploy events).
