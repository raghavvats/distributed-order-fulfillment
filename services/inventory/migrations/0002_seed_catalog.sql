-- 200 products: 5 categories x 10 product lines x 4 variants.
-- Prices and stock are derived from a hash of the SKU so the catalog is
-- identical on every fresh environment. The "Deluxe" variant of the tenth
-- line in each category is a limited run with no automatic reorder.
WITH categories (category, prefix, lines) AS (
    VALUES
        ('electronics', 'ELC', ARRAY['USB-C Charger', 'Wireless Earbuds', 'Bluetooth Speaker', 'HDMI Cable', 'Power Bank',
                                     'Webcam', 'Mechanical Keyboard', 'Wireless Mouse', 'Smart Plug', 'Portable SSD']),
        ('home',        'HOM', ARRAY['Ceramic Mug', 'Throw Blanket', 'Desk Lamp', 'Scented Candle', 'Wall Clock',
                                     'Storage Bin', 'Bath Towel', 'Picture Frame', 'Doormat', 'Plant Pot']),
        ('kitchen',     'KIT', ARRAY['Chef Knife', 'Cutting Board', 'Frying Pan', 'Measuring Cups', 'French Press',
                                     'Mixing Bowl', 'Spatula Set', 'Water Bottle', 'Lunch Box', 'Spice Rack']),
        ('outdoor',     'OUT', ARRAY['Camping Lantern', 'Trail Backpack', 'Hammock', 'Water Filter', 'Folding Chair',
                                     'Headlamp', 'Rain Jacket', 'Sleeping Pad', 'Trekking Poles', 'Cooler Bag']),
        ('office',      'OFF', ARRAY['Notebook', 'Gel Pens', 'Desk Organizer', 'Stapler', 'Monitor Stand',
                                     'Sticky Notes', 'File Folder', 'Whiteboard', 'Desk Mat', 'Label Maker'])
),
variants (v, label) AS (
    VALUES (1, 'Classic'), (2, 'Pro'), (3, 'Compact'), (4, 'Deluxe')
),
catalog AS (
    SELECT c.category,
           format('%s-%s%s', c.prefix, lpad(g.i::text, 2, '0'), lpad(v.v::text, 2, '0')) AS sku,
           format('%s %s', v.label, c.lines[g.i])                                       AS name,
           (g.i = 10 AND v.v = 4)                                                        AS limited
    FROM categories c
    CROSS JOIN LATERAL generate_subscripts(c.lines, 1) AS g (i)
    CROSS JOIN variants v
)
INSERT INTO products (sku, name, category, price_cents, available, reorder_point, reorder_quantity)
SELECT sku,
       name,
       category,
       499 + (abs(hashtext(sku)::bigint) % 150) * 100 + 99,
       CASE WHEN limited THEN 12 ELSE 400 + abs(hashtext(sku || ':stock')::bigint) % 1600 END,
       CASE WHEN limited THEN 0 ELSE 40 END,
       CASE WHEN limited THEN 0 ELSE 500 END
FROM catalog
ORDER BY category, sku;
