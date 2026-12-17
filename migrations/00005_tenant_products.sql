-- +goose Up
-- Which products each tenant may use (docs/adr/0008). A table of its own, not a column of
-- tenants, because sync-legacy overwrites synced tenant rows. A tenant without rows may use
-- no product; docs/ops/tenant-products-backfill.md fills it for existing tenants.
CREATE TABLE tenant_products (
    tenant_id  varchar(100) NOT NULL REFERENCES tenants (id) ON DELETE CASCADE,
    product    varchar(20)  NOT NULL,
    enabled_at timestamptz  NOT NULL DEFAULT now(),
    enabled_by varchar(100),
    PRIMARY KEY (tenant_id, product),
    CONSTRAINT tenant_products_product_check CHECK (product IN ('smtrack', 'legacy', 'tlog'))
);

-- +goose Down
DROP TABLE tenant_products;
