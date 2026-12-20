"""Steady synthetic customer traffic against the API gateway.

Requests are issued on a fixed schedule (TRAFFIC_RPS, default 10/s) by
synthetic customers u-0001 .. u-NNNN, with a realistic mix of browsing,
ordering, order lookups, cancellations, client retries (duplicate
submissions with the same idempotency key) and occasional orders that
exceed available stock or use a declining card.
"""

from __future__ import annotations

import asyncio
import json
import logging
import os
import random
import signal
import sys
import time
import uuid
from collections import deque
from dataclasses import dataclass, field
from datetime import datetime, timezone

import httpx

GATEWAY_URL = os.environ.get("GATEWAY_URL", "http://localhost:8080").rstrip("/")
RPS = max(0.5, float(os.environ.get("TRAFFIC_RPS", "10")))
USERS = int(os.environ.get("TRAFFIC_USERS", "50"))
CONCURRENCY = int(os.environ.get("TRAFFIC_CONCURRENCY", "64"))
REQUEST_TIMEOUT = float(os.environ.get("TRAFFIC_TIMEOUT", "35"))
SEED = os.environ.get("TRAFFIC_SEED")

CATEGORIES = ["electronics", "home", "kitchen", "outdoor", "office"]
PREFIX = {"electronics": "ELC", "home": "HOM", "kitchen": "KIT", "outdoor": "OUT", "office": "OFF"}
LIMITED_SKUS = [f"{p}-1004" for p in PREFIX.values()]

CITIES = [
    ("Austin", "TX", "78701", "US"), ("Seattle", "WA", "98101", "US"), ("Denver", "CO", "80202", "US"),
    ("Chicago", "IL", "60601", "US"), ("Boston", "MA", "02108", "US"), ("Toronto", "ON", "M5H 2N2", "CA"),
    ("London", "", "EC1A 1BB", "GB"), ("Berlin", "", "10115", "DE"), ("Amsterdam", "", "1012 JS", "NL"),
]
STREETS = ["Maple Ave", "Oak St", "Pine Rd", "Cedar Ln", "Elm St", "Birch Way", "Lakeview Dr", "Market St"]
INSTRUCTIONS = [
    "Leave at the front desk", "Ring the bell twice", "Side door, please", "Do not leave in the rain",
    "Call on arrival", "Leave with the neighbour at #4",
]


class JsonFormatter(logging.Formatter):
    def format(self, record: logging.LogRecord) -> str:
        entry = {
            "ts": datetime.now(timezone.utc).isoformat(),
            "service": "traffic",
            "level": {"WARNING": "warning", "ERROR": "error"}.get(record.levelname, "info"),
            "msg": record.getMessage(),
        }
        entry.update(getattr(record, "fields", {}))
        return json.dumps(entry)


log = logging.getLogger("traffic")
_handler = logging.StreamHandler(sys.stdout)
_handler.setFormatter(JsonFormatter())
log.addHandler(_handler)
log.setLevel(logging.INFO)


def all_skus() -> list[str]:
    return [f"{PREFIX[c]}-{line:02d}{variant:02d}" for c in CATEGORIES for line in range(1, 11) for variant in range(1, 5)]


SKUS = all_skus()


@dataclass
class Customer:
    user_id: str
    name: str
    address: dict
    recent_orders: deque = field(default_factory=lambda: deque(maxlen=10))
    last_submission: tuple[str, dict] | None = None


def make_customers(n: int, rng: random.Random) -> list[Customer]:
    customers = []
    for i in range(1, n + 1):
        city, region, postal, country = rng.choice(CITIES)
        address = {
            "name": f"Customer {i:04d}",
            "line1": f"{rng.randint(10, 9999)} {rng.choice(STREETS)}",
            "city": city,
            "postal_code": postal,
            "country": country,
        }
        if region:
            address["region"] = region
        if rng.random() < 0.3:
            address["line2"] = f"Apt {rng.randint(1, 40)}"
        customers.append(Customer(user_id=f"u-{i:04d}", name=address["name"], address=address))
    return customers


@dataclass
class Stats:
    started: float = field(default_factory=time.monotonic)
    by_action: dict = field(default_factory=dict)

    def record(self, action: str, status: int) -> None:
        bucket = self.by_action.setdefault(action, {})
        key = str(status)[0] + "xx" if status else "error"
        bucket[key] = bucket.get(key, 0) + 1


class TrafficGenerator:
    def __init__(self) -> None:
        self.rng = random.Random(SEED)
        self.customers = make_customers(USERS, self.rng)
        self.stats = Stats()
        self.sem = asyncio.Semaphore(CONCURRENCY)
        self.client = httpx.AsyncClient(base_url=GATEWAY_URL, timeout=REQUEST_TIMEOUT)
        self.stopping = asyncio.Event()
        # Weighted action mix.
        self.actions = [
            (self.place_order, 40),
            (self.browse_catalog, 24),
            (self.view_product, 8),
            (self.view_order, 14),
            (self.list_orders, 6),
            (self.retry_last_submission, 4),
            (self.cancel_order, 2),
            (self.order_limited_stock, 2),
        ]
        self.weights = [w for _, w in self.actions]

    async def request(self, action: str, customer: Customer, method: str, path: str, **kwargs) -> httpx.Response | None:
        request_id = str(uuid.uuid4())
        headers = {"X-Request-ID": request_id, "X-User-ID": customer.user_id, **kwargs.pop("headers", {})}
        start = time.monotonic()
        status = 0
        try:
            resp = await self.client.request(method, path, headers=headers, **kwargs)
            status = resp.status_code
            return resp
        except httpx.HTTPError as exc:
            log.warning("request failed", extra={"fields": {
                "action": action, "endpoint": path, "request_id": request_id, "user_id": customer.user_id,
                "error": f"{type(exc).__name__}: {exc}",
            }})
            return None
        finally:
            self.stats.record(action, status)
            if status >= 500:
                log.warning("server error", extra={"fields": {
                    "action": action, "endpoint": path, "status": status, "request_id": request_id,
                    "user_id": customer.user_id, "duration_ms": round((time.monotonic() - start) * 1000, 1),
                }})

    # --- actions -----------------------------------------------------------

    def build_order(self, customer: Customer, skus: list[str] | None = None, max_qty: int = 3) -> dict:
        if skus is None:
            lines = self.rng.choices([1, 2, 3, 4], weights=[45, 30, 17, 8])[0]
            skus = self.rng.sample(SKUS, lines)
        order = {
            "items": [{"sku": s, "quantity": self.rng.randint(1, max_qty)} for s in skus],
            "payment_method": self.rng.choices(
                ["tok_visa", "tok_mastercard", "tok_amex", "tok_decline", "tok_insufficient_funds"],
                weights=[60, 25, 11, 2, 2])[0],
            "shipping_method": self.rng.choices(["standard", "express", "overnight"], weights=[70, 22, 8])[0],
            "shipping_address": customer.address,
        }
        if self.rng.random() < 0.35:
            order["delivery_instructions"] = self.rng.choice(INSTRUCTIONS)
        return order

    async def submit(self, action: str, customer: Customer, body: dict, key: str) -> None:
        resp = await self.request(action, customer, "POST", "/api/v1/orders",
                                  json=body, headers={"Idempotency-Key": key})
        if resp is None:
            return
        try:
            data = resp.json()
        except ValueError:
            return
        order = data.get("error", {}).get("details", {}).get("order") if "error" in data else data
        if isinstance(order, dict) and order.get("id"):
            if order["id"] not in customer.recent_orders:
                customer.recent_orders.append(order["id"])

    async def place_order(self, customer: Customer) -> None:
        key = f"tg-{uuid.uuid4()}"
        body = self.build_order(customer)
        customer.last_submission = (key, body)
        await self.submit("place_order", customer, body, key)

    async def retry_last_submission(self, customer: Customer) -> None:
        if customer.last_submission is None:
            return await self.place_order(customer)
        key, body = customer.last_submission
        await self.submit("retry_order", customer, body, key)

    async def order_limited_stock(self, customer: Customer) -> None:
        body = self.build_order(customer, skus=[self.rng.choice(LIMITED_SKUS)], max_qty=8)
        await self.submit("order_limited", customer, body, f"tg-{uuid.uuid4()}")

    async def browse_catalog(self, customer: Customer) -> None:
        params = {"limit": self.rng.choice([24, 40, 48])}
        if self.rng.random() < 0.5:
            params["category"] = self.rng.choice(CATEGORIES)
        if self.rng.random() < 0.3:
            params["offset"] = self.rng.choice([24, 48, 96])
        await self.request("browse_catalog", customer, "GET", "/api/v1/products", params=params)

    async def view_product(self, customer: Customer) -> None:
        await self.request("view_product", customer, "GET", f"/api/v1/products/{self.rng.choice(SKUS)}")

    async def view_order(self, customer: Customer) -> None:
        if not customer.recent_orders:
            return await self.browse_catalog(customer)
        await self.request("view_order", customer, "GET", f"/api/v1/orders/{self.rng.choice(customer.recent_orders)}")

    async def list_orders(self, customer: Customer) -> None:
        await self.request("list_orders", customer, "GET", "/api/v1/orders", params={"limit": 10})

    async def cancel_order(self, customer: Customer) -> None:
        if not customer.recent_orders:
            return await self.place_order(customer)
        await self.request("cancel_order", customer, "POST", f"/api/v1/orders/{customer.recent_orders[-1]}/cancel")

    # --- scheduling --------------------------------------------------------

    async def run_one(self) -> None:
        async with self.sem:
            action = self.rng.choices(self.actions, weights=self.weights)[0][0]
            customer = self.rng.choice(self.customers)
            try:
                await action(customer)
            except Exception as exc:  # keep generating traffic no matter what
                log.error("action crashed", extra={"fields": {"error": f"{type(exc).__name__}: {exc}"}})

    async def wait_for_gateway(self) -> None:
        while not self.stopping.is_set():
            try:
                resp = await self.client.get("/healthz", timeout=2)
                if resp.status_code == 200:
                    return
            except httpx.HTTPError:
                pass
            log.info("waiting for gateway", extra={"fields": {"gateway": GATEWAY_URL}})
            await asyncio.sleep(2)

    async def report(self) -> None:
        while not self.stopping.is_set():
            await asyncio.sleep(60)
            log.info("traffic summary", extra={"fields": {
                "uptime_s": int(time.monotonic() - self.stats.started), "rps": RPS, "by_action": self.stats.by_action,
            }})
            self.stats.by_action = {}

    async def run(self) -> None:
        await self.wait_for_gateway()
        log.info("traffic started", extra={"fields": {"rps": RPS, "users": USERS, "gateway": GATEWAY_URL}})
        reporter = asyncio.create_task(self.report())
        interval = 1.0 / RPS
        next_tick = time.monotonic()
        tasks: set[asyncio.Task] = set()
        while not self.stopping.is_set():
            task = asyncio.create_task(self.run_one())
            tasks.add(task)
            task.add_done_callback(tasks.discard)
            next_tick += interval
            delay = next_tick - time.monotonic()
            if delay > 0:
                await asyncio.sleep(delay)
            else:
                next_tick = time.monotonic()  # fell behind; do not burst to catch up
        reporter.cancel()
        await asyncio.gather(*tasks, return_exceptions=True)
        await self.client.aclose()


async def main() -> None:
    gen = TrafficGenerator()
    loop = asyncio.get_running_loop()
    for sig in (signal.SIGINT, signal.SIGTERM):
        loop.add_signal_handler(sig, gen.stopping.set)
    await gen.run()


if __name__ == "__main__":
    asyncio.run(main())
