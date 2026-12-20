CREATE TABLE shipments (
    id                    UUID        PRIMARY KEY DEFAULT gen_random_uuid(),
    order_id              TEXT        NOT NULL UNIQUE,
    customer_id           TEXT        NOT NULL,
    status                TEXT        NOT NULL CHECK (status IN ('PENDING', 'PROCESSING', 'SHIPPED', 'CANCELLED', 'ON_HOLD')),
    shipping_method       TEXT        NOT NULL,
    carrier               TEXT,
    tracking_number       TEXT,
    address               JSONB       NOT NULL,
    delivery_instructions TEXT,
    attempts              INTEGER     NOT NULL DEFAULT 0,
    last_error            TEXT,
    order_notified        BOOLEAN     NOT NULL DEFAULT false,
    next_attempt_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    created_at            TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at            TIMESTAMPTZ NOT NULL DEFAULT now(),
    shipped_at            TIMESTAMPTZ
);

CREATE INDEX shipments_pending_idx ON shipments (next_attempt_at) WHERE status = 'PENDING';
CREATE INDEX shipments_unnotified_idx ON shipments (shipped_at) WHERE status = 'SHIPPED' AND NOT order_notified;

CREATE TABLE shipment_items (
    shipment_id UUID    NOT NULL REFERENCES shipments (id),
    sku         TEXT    NOT NULL,
    quantity    INTEGER NOT NULL CHECK (quantity > 0),
    PRIMARY KEY (shipment_id, sku)
);
