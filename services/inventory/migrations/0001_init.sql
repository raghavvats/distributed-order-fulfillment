CREATE TABLE products (
    id               BIGSERIAL PRIMARY KEY,
    sku              TEXT        NOT NULL UNIQUE,
    name             TEXT        NOT NULL,
    category         TEXT        NOT NULL,
    price_cents      INTEGER     NOT NULL CHECK (price_cents > 0),
    available        INTEGER     NOT NULL CHECK (available >= 0),
    reserved         INTEGER     NOT NULL DEFAULT 0 CHECK (reserved >= 0),
    reorder_point    INTEGER     NOT NULL DEFAULT 25 CHECK (reorder_point >= 0),
    reorder_quantity INTEGER     NOT NULL DEFAULT 400 CHECK (reorder_quantity >= 0),
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at       TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX products_category_idx ON products (category, id);

CREATE TABLE reservations (
    id         UUID        PRIMARY KEY DEFAULT gen_random_uuid(),
    order_id   TEXT        NOT NULL UNIQUE,
    status     TEXT        NOT NULL CHECK (status IN ('ACTIVE', 'COMMITTED', 'RELEASED', 'EXPIRED')),
    expires_at TIMESTAMPTZ NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX reservations_active_expiry_idx ON reservations (expires_at) WHERE status = 'ACTIVE';

CREATE TABLE reservation_items (
    reservation_id   UUID    NOT NULL REFERENCES reservations (id),
    product_id       BIGINT  NOT NULL REFERENCES products (id),
    quantity         INTEGER NOT NULL CHECK (quantity > 0),
    unit_price_cents INTEGER NOT NULL CHECK (unit_price_cents > 0),
    PRIMARY KEY (reservation_id, product_id)
);
