---
status: accepted
---

# The old database is synced into the new one continuously until cutover

ADR 0004 copies the old hospital/ward database once, again in the freeze. The new version is
now deployed well before the other systems are ready, and everything switches at the same
moment, so it has to stay equal to the old version in the meantime. `cmd/sync-legacy` runs as
a single-replica Deployment: one way, old → new, never the reverse, and it is switched off at
cutover.

The old database has hard deletes, no soft-delete column and no known `wal_level`, and the
tool must not change it, so the mechanism is polling:

- A cheap pass every few seconds reads hospitals and wards whole and only the users whose
  `updateAt` is at or after the stored watermark (minus an overlap), plus the users still in
  `sync_errors`. The watermark is a value read from the old database, never this server's clock.
- A full pass every couple of minutes reads everything. It finds changes that did not move
  `updateAt` (compared column by column) and what the old database no longer has: sync-owned rows
  (`legacy_origin`) are **soft-deleted**, and restored if the same id returns.
- The old version is the owner of every column the importer writes, so the old value always
  wins. This is deliberate and only holds while nobody edits the new version. Memberships are
  reset to the old ward, as `import-legacy` does.
- One bad source row (a ward whose hospital is missing, a username held by another user, an
  unknown role) is **quarantined** in `sync_errors` and retried, not fatal; `import-legacy`
  still refuses to run while the old data has problems. Each row is applied in a savepoint.
- A username that was freed in the old database and reused by a new user clears the row the
  sync soft-deleted (a username stays reserved by soft-deleted users here).
- Every change is audited as actor `sync-legacy` (never the password or its hash); the old
  database's own audit rows are copied. After commit the sync clears the `tenant`,
  `department` and `user` cache prefixes and ends the sessions of a user whose password
  changed, who was deactivated or who was deleted. Redis is optional.

## Considered Options

- **Logical replication / CDC**. Rejected for now: it needs `wal_level=logical`, a publication
  and a replication slot on the old database (a restart, a superuser, and a stuck slot can fill
  its disk). It would give instant deletes; the full pass gives them within minutes.
- **Triggers and an outbox table in the old database**. Rejected: changes the schema of a
  system that is still in production.
- **Re-running `import-legacy` on a timer**. Rejected: reads and rewrites everything each time,
  cannot see deletes, and one bad row stops the whole run.

## Consequences

- The window between a change in the old version and the new one is the sync interval (seconds);
  a delete takes up to the reconcile interval.
- Two usernames swapped in the old database in one step stay quarantined until one is
  renamed through an intermediate name; `sync_errors` says why.
- Anything created in the new version while the sync runs is left alone (it is not
  `legacy_origin`), but an edit to a synced row is overwritten. Stop the sync before the new
  version takes real writes.
- ADR 0004's rollback rule is unchanged, and reverse sync is still rejected.
