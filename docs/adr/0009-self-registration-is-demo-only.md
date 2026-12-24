---
status: accepted
---

# Self-registered users only ever see the demo tenant

The mobile apps go to the app stores with a sign-up screen, and a reviewer has to be able to
use the app. Anyone on the internet can therefore create an account, so such an account must
not reach a customer's data. `POST /auth/register` now accepts no tenant: the service places
the new GUEST in the demo tenant and its departments (`DEMO_TENANT_ID`,
`DEMO_DEPARTMENT_IDS`). The device services already filter by `tenantId` and
`departmentIds`, so they need no change. Real accounts are created by an administrator.

Stores require that an account made in the app can be deleted in the app, so
`DELETE /auth/account` deletes the caller's own account when it is a GUEST of the demo
tenant. It is a soft delete; `cmd/purge` erases it after the retention period, which the
privacy policy has to state.

## Considered Options

- **Let the app send the demo tenant's id**. Rejected: any client could send another id.
- **Keep choosing a tenant, with no departments**. Rejected: the reviewer would see nothing,
  and the account would still belong to a customer.
- **Only hand the reviewer a ready-made account**. Enough for review, but the apps are to
  offer sign-up.

## Consequences

- Without `DEMO_TENANT_ID`, registration is off; there is no fallback to a chosen tenant.
- The demo tenant must not be hidden and must hold demo data only.
- A GUEST can still do in the demo departments whatever another service lets any user do
  there. In particular `POST /devices` of the SMtrack backend has no role guard, so a
  stranger could register the serial of a real box into the demo department.
- A tenant's own admin does not see people who registered themselves.
