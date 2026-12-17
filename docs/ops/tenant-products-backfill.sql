-- Enables products for tenants that already have devices there. See tenant-products-backfill.md.
-- Run with psql from the directory holding smtrack.csv, legacy.csv and tlog.csv (one tenant id per line).
\set ON_ERROR_STOP on
BEGIN;
CREATE TEMP TABLE product_seed (tenant_id text, product text) ON COMMIT DROP;

ALTER TABLE product_seed ALTER COLUMN product SET DEFAULT 'smtrack';
\copy product_seed (tenant_id) FROM 'smtrack.csv' WITH (FORMAT csv)
ALTER TABLE product_seed ALTER COLUMN product SET DEFAULT 'legacy';
\copy product_seed (tenant_id) FROM 'legacy.csv' WITH (FORMAT csv)
ALTER TABLE product_seed ALTER COLUMN product SET DEFAULT 'tlog';
\copy product_seed (tenant_id) FROM 'tlog.csv' WITH (FORMAT csv)

INSERT INTO tenant_products (tenant_id, product, enabled_by)
SELECT DISTINCT s.tenant_id, s.product, 'backfill'
FROM product_seed s JOIN tenants t ON t.id = s.tenant_id
ON CONFLICT DO NOTHING;

\echo 'Ids with devices but no tenant in auth:'
SELECT DISTINCT s.product, s.tenant_id FROM product_seed s
LEFT JOIN tenants t ON t.id = s.tenant_id WHERE t.id IS NULL ORDER BY 1, 2;

\echo 'Live tenants without any product (their users will be locked out):'
SELECT t.id, t.name, (SELECT count(*) FROM users u WHERE u.tenant_id = t.id AND u.deleted_at IS NULL) AS users
FROM tenants t
WHERE t.deleted_at IS NULL AND NOT EXISTS (SELECT 1 FROM tenant_products p WHERE p.tenant_id = t.id)
ORDER BY users DESC, t.name;
COMMIT;
