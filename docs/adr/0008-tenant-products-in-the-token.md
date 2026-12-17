---
status: accepted
---

# Products are enabled per tenant and carried in the token

The platform has several products (`smtrack`, `legacy`, `tlog`), each with its own backend, and
a tenant may use one, some or all of them. All backends accept the same access token and knew
only tenant, role and departments, so nothing could say which products a tenant has. This
service now stores that in `tenant_products` and puts the result in the token as `products`.
Each product's backend refuses a token whose `products` does not name it; frontends use the
same claim to choose what to show.

The claim holds the products **in effect**: every product for the SUPER and SERVICE tiers, who
work across tenants, and the tenant's own for everyone else. Consumers only look for their own
name and need no rule about roles. A backend answers 403 when the claim lacks its product, and
401 when there is no claim at all, so that a token from before this change is refreshed.

## Considered Options

- **Hide products in the frontend only**. Rejected: the APIs would stay open, and every client
  would need its own copy of the rule.
- **Derive products from the devices a tenant has**. Rejected as the rule: a tenant that just
  bought a product has no devices yet and its admin must be able to register the first one. It is
  used once, to fill the table (`docs/ops/tenant-products-backfill.md`).
- **A column on `tenants`**. Rejected: `sync-legacy` owns and overwrites synced tenant rows.
- **Products as permissions (ADR 0006)**. Rejected: permissions belong to a role of a tenant
  kind, so two hospitals could not differ.
- **Products per user**. Not needed now; it can narrow the claim later without changing consumers.

## Consequences

- Only SUPER and SERVICE change a tenant's products; its own admin would be granting itself a service.
- A change reaches users at their next token refresh (within 15 minutes).
- A tenant without rows can use nothing. New tenants, synced ones included, must be given products.
- Disabling a product blocks people only. Devices keep sending and nothing is deleted.
- A new product needs a migration (the CHECK constraint) and an entry in `domain.AllProducts`.
