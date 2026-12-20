-- 50 synthetic customers, u-0001 .. u-0050.
WITH first_names AS (
    SELECT ARRAY['Ava', 'Liam', 'Maya', 'Noah', 'Priya', 'Ethan', 'Sofia', 'Lucas', 'Zara', 'Mateo'] AS v
),
last_names AS (
    SELECT ARRAY['Patel', 'Nguyen', 'Garcia', 'Kim', 'Okafor'] AS v
)
INSERT INTO customers (id, name, email, tier, created_at)
SELECT format('u-%s', lpad(g::text, 4, '0')),
       format('%s %s', f.v[1 + (g - 1) % 10], l.v[1 + ((g - 1) / 10) % 5]),
       format('%s.%s%s@example.com', lower(f.v[1 + (g - 1) % 10]), lower(l.v[1 + ((g - 1) / 10) % 5]), g),
       CASE WHEN g % 10 = 0 THEN 'business' WHEN g % 4 = 0 THEN 'plus' ELSE 'standard' END,
       now() - (g * interval '7 days')
FROM generate_series(1, 50) AS g, first_names f, last_names l;
