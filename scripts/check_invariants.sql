-- Business invariants of the healthy system. Every query returns the rows
-- that violate an invariant; an empty result means the invariant holds.
-- Run with: make invariants

\echo '1. inventory never negative'
SELECT sku, available, reserved
FROM inventory.products
WHERE available < 0 OR reserved < 0;

\echo '2. reserved stock equals the sum of active reservations'
SELECT p.sku, p.reserved, COALESCE(a.qty, 0) AS active_reserved
FROM inventory.products p
LEFT JOIN (
    SELECT ri.product_id, SUM(ri.quantity) AS qty
    FROM inventory.reservation_items ri
    JOIN inventory.reservations r ON r.id = ri.reservation_id
    WHERE r.status = 'ACTIVE'
    GROUP BY ri.product_id
) a ON a.product_id = p.id
WHERE p.reserved <> COALESCE(a.qty, 0);

\echo '3. a payment is captured at most once'
SELECT order_id, COUNT(*) AS captures
FROM payments.payment_operations
WHERE operation = 'capture'
GROUP BY order_id
HAVING COUNT(*) > 1;

\echo '4. confirmed orders have a successful payment authorization'
SELECT o.id, o.status, p.status AS payment_status
FROM orders.orders o
LEFT JOIN payments.payments p ON p.order_id = o.id::text
WHERE o.status IN ('CONFIRMED', 'FULFILLMENT_REQUESTED', 'FULFILLED')
  AND (o.payment_authorized_at IS NULL OR p.status IS NULL
       OR p.status NOT IN ('AUTHORIZED', 'CAPTURING', 'CAPTURED'));

\echo '5. failed or cancelled orders do not hold stock (after a 2 minute grace period)'
SELECT o.id, o.status, r.status AS reservation_status
FROM orders.orders o
JOIN inventory.reservations r ON r.order_id = o.id::text
WHERE o.status IN ('FAILED', 'CANCELLED')
  AND r.status IN ('ACTIVE', 'COMMITTED')
  AND o.updated_at < now() - interval '2 minutes';

\echo '6. failed or cancelled orders do not keep an open authorization (after a 2 minute grace period)'
SELECT o.id, o.status, p.status AS payment_status
FROM orders.orders o
JOIN payments.payments p ON p.order_id = o.id::text
WHERE o.status IN ('FAILED', 'CANCELLED')
  AND p.status IN ('AUTHORIZED', 'CAPTURING', 'CAPTURED')
  AND o.updated_at < now() - interval '2 minutes';

\echo '7. no order is stuck mid-saga for more than 5 minutes'
SELECT id, status, updated_at
FROM orders.orders
WHERE status IN ('PENDING', 'INVENTORY_RESERVED', 'PAYMENT_AUTHORIZED', 'COMPENSATING')
  AND updated_at < now() - interval '5 minutes';
