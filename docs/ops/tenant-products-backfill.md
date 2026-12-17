# Runbook: fill `tenant_products` for existing tenants

Context: ADR 0008. A tenant without products is locked out of every product once the product
backends check the claim, so this runs **after** this service is deployed and **before** any
product backend that checks `products` is.

1. Export the tenant ids each product has devices for (read-only):

   ```bash
   psql "$LOG_DB"    -c "\copy (SELECT DISTINCT tenant_id FROM devices WHERE tenant_id <> '') TO 'smtrack.csv' CSV"
   psql "$LEGACY_DB" -c "\copy (SELECT DISTINCT hospital FROM \"Devices\" WHERE hospital <> '') TO 'legacy.csv' CSV"
   psql "$TLOG_DB"   -c "\copy (SELECT DISTINCT tenant_id FROM devices WHERE tenant_id <> '' AND deleted_at IS NULL) TO 'tlog.csv' CSV"
   ```

   An empty file is fine; a missing one stops the script.
2. `psql "$AUTH_DB" -f tenant-products-backfill.sql` from the same directory. It only adds, and
   can be run again. **It also re-enables a product that was disabled by hand while the tenant
   still has devices there**; after products are managed by hand, do not run it again without
   checking that.
3. Clear the cached tenant listings, which otherwise live for up to 10 hours:
   `redis-cli --scan --pattern 'tenant*' | xargs -r redis-cli del`. The same applies once after
   deploying this version, because listings cached before it have no products.
4. Review the two reports it prints. Enable products for the tenants that should have some with
   `PUT /auth/tenant/:id/products`.
5. Run it again just before cutover: until then `sync-legacy` keeps adding tenants, without products.

Roll back the product backends before this service, never the other way round: without this
version there is no `products` claim and they answer 401 to everyone.
