CREATE TABLE customers (
    id         TEXT        PRIMARY KEY,
    name       TEXT        NOT NULL,
    email      TEXT        NOT NULL UNIQUE,
    tier       TEXT        NOT NULL DEFAULT 'standard' CHECK (tier IN ('standard', 'plus', 'business')),
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE orders (
    id                    UUID        PRIMARY KEY,
    customer_id           TEXT        NOT NULL REFERENCES customers (id),
    status                TEXT        NOT NULL CHECK (status IN (
                              'PENDING', 'INVENTORY_RESERVED', 'PAYMENT_AUTHORIZED', 'CONFIRMED',
                              'FULFILLMENT_REQUESTED', 'FULFILLED', 'COMPENSATING', 'FAILED', 'CANCELLED')),
    currency              TEXT        NOT NULL DEFAULT 'USD',
    total_cents           BIGINT      CHECK (total_cents >= 0),
    payment_method        TEXT        NOT NULL,
    shipping_method       TEXT        NOT NULL,
    shipping_address      JSONB       NOT NULL,
    delivery_instructions TEXT,
    failure_reason        TEXT,
    cancel_requested      BOOLEAN     NOT NULL DEFAULT false,
    payment_attempted     BOOLEAN     NOT NULL DEFAULT false,
    payment_authorized_at TIMESTAMPTZ,
    reservation_committed BOOLEAN     NOT NULL DEFAULT false,
    inventory_released    BOOLEAN     NOT NULL DEFAULT false,
    payment_voided        BOOLEAN     NOT NULL DEFAULT false,
    next_retry_at         TIMESTAMPTZ,
    created_at            TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at            TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT confirmed_requires_payment CHECK (
        status NOT IN ('CONFIRMED', 'FULFILLMENT_REQUESTED', 'FULFILLED') OR payment_authorized_at IS NOT NULL
    )
);

CREATE INDEX orders_customer_idx ON orders (customer_id, created_at DESC);
CREATE INDEX orders_recovery_idx ON orders (status, updated_at)
    WHERE status IN ('PENDING', 'INVENTORY_RESERVED', 'PAYMENT_AUTHORIZED', 'CONFIRMED', 'COMPENSATING');

CREATE TABLE order_items (
    order_id         UUID    NOT NULL REFERENCES orders (id),
    sku              TEXT    NOT NULL,
    quantity         INTEGER NOT NULL CHECK (quantity > 0),
    unit_price_cents INTEGER CHECK (unit_price_cents > 0),
    PRIMARY KEY (order_id, sku)
);

CREATE TABLE order_events (
    id          BIGSERIAL   PRIMARY KEY,
    order_id    UUID        NOT NULL REFERENCES orders (id),
    from_status TEXT,
    to_status   TEXT        NOT NULL,
    reason      TEXT,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX order_events_order_idx ON order_events (order_id, id);

CREATE TABLE idempotency_keys (
    key             TEXT        PRIMARY KEY,
    customer_id     TEXT        NOT NULL,
    request_hash    TEXT        NOT NULL,
    state           TEXT        NOT NULL CHECK (state IN ('IN_PROGRESS', 'COMPLETED')),
    order_id        UUID,
    response_status INTEGER,
    response_body   JSONB,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);
