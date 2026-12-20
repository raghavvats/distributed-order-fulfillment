-- Historical committed reservations spread over the last 90 days, so that
-- reporting queries see realistic data volumes on a fresh environment.
INSERT INTO reservations (order_id, status, expires_at, created_at, updated_at)
SELECT 'hist-' || lpad(g::text, 6, '0'),
       'COMMITTED',
       ts + interval '10 minutes',
       ts,
       ts + interval '2 minutes'
FROM generate_series(1, 60000) AS g
CROSS JOIN LATERAL (SELECT now() - ((g::bigint * 7919) % 7776000) * interval '1 second' AS ts) t;

INSERT INTO reservation_items (reservation_id, product_id, quantity, unit_price_cents)
SELECT r.id, p.id, 1 + abs(hashtext(r.order_id || ':q' || k)::bigint) % 3, p.price_cents
FROM reservations r
CROSS JOIN LATERAL generate_series(1, 1 + abs(hashtext(r.order_id)::bigint) % 4) AS k
JOIN products p ON p.id = 1 + abs(hashtext(r.order_id || ':p' || k)::bigint) % 200
WHERE r.order_id LIKE 'hist-%'
ON CONFLICT DO NOTHING;

ANALYZE reservations;
ANALYZE reservation_items;
