CREATE TABLE payments (
    id               UUID        PRIMARY KEY DEFAULT gen_random_uuid(),
    order_id         TEXT        NOT NULL UNIQUE,
    customer_id      TEXT,
    amount_cents     BIGINT      NOT NULL CHECK (amount_cents >= 0),
    currency         TEXT        NOT NULL,
    status           TEXT        NOT NULL CHECK (status IN ('AUTHORIZED', 'DECLINED', 'CAPTURING', 'CAPTURED', 'VOIDED')),
    provider_auth_id TEXT,
    decline_code     TEXT,
    authorized_at    TIMESTAMPTZ,
    captured_at      TIMESTAMPTZ,
    voided_at        TIMESTAMPTZ,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT captured_requires_authorization CHECK (status <> 'CAPTURED' OR (authorized_at IS NOT NULL AND captured_at IS NOT NULL))
);

-- One row per (order, operation): an order can be authorized, captured and
-- voided at most once each. Retries with the same idempotency key replay the
-- stored response instead of calling the provider again.
CREATE TABLE payment_operations (
    id              BIGSERIAL   PRIMARY KEY,
    order_id        TEXT        NOT NULL,
    operation       TEXT        NOT NULL CHECK (operation IN ('authorize', 'capture', 'void')),
    idempotency_key TEXT        NOT NULL UNIQUE,
    request_hash    TEXT        NOT NULL,
    state           TEXT        NOT NULL CHECK (state IN ('PENDING', 'COMPLETED')),
    response_status INTEGER,
    response_body   JSONB,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    completed_at    TIMESTAMPTZ,
    UNIQUE (order_id, operation)
);
