package legacyimport

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/google/uuid"

	"github.com/efangly/smtrack-authentication/pkg/logger"
)

// SyncActor is the actor name on every audit entry and soft delete the sync makes.
const SyncActor = "sync-legacy"

// syncLockKey is the advisory lock that keeps a second sync from running against the same
// database ("SMLS").
const syncLockKey int64 = 0x534d4c53

// sessionMarkTTL outlasts the refresh token lifetime (7 days), the longest a mark can matter.
const sessionMarkTTL = 8 * 24 * time.Hour

// Cache is the part of ports.CachePort the sync needs.
type Cache interface {
	Del(ctx context.Context, prefix string) error
}

// Sessions is the part of ports.SessionStore the sync needs.
type Sessions interface {
	SetTokensValidAfter(ctx context.Context, userID string, at time.Time, ttl time.Duration) error
}

// SyncOptions tunes a Syncer. Zero values are the defaults.
type SyncOptions struct {
	// Overlap is how far before the watermark each cycle re-reads, so a row committed late in
	// the old database, or a small clock step, is not missed. Default 30s.
	Overlap time.Duration
	// Cache and Sessions are optional (Redis may be absent): without them cached listings
	// expire on their own and open sessions of a changed user live out their 15 minutes.
	Cache    Cache
	Sessions Sessions
}

// Syncer copies the old database into the new one continuously and one way, until cutover
// (docs/adr/0007). The old database is only ever read.
type Syncer struct {
	old, dst *sql.DB
	opt      SyncOptions
}

// NewSyncer returns a Syncer for the two databases.
func NewSyncer(old, dst *sql.DB, opt SyncOptions) *Syncer {
	if opt.Overlap <= 0 {
		opt.Overlap = 30 * time.Second
	}
	return &Syncer{old: old, dst: dst, opt: opt}
}

// CycleResult is what one cycle did.
type CycleResult struct {
	Full                                        bool
	Created, Updated, Restored, Deleted, Purged int
	Quarantined                                 int
	Duration                                    time.Duration
}

// Changed reports whether the cycle wrote anything a reader of the new database would see.
func (r *CycleResult) Changed() bool {
	return r.Created+r.Updated+r.Restored+r.Deleted+r.Purged > 0
}

// Run syncs until ctx ends: a cheap cycle every interval and a full one (which also finds
// rows deleted in the old database) every reconcileEvery. It takes the sync lock first and
// returns an error if another sync holds it. A failed cycle is logged and retried.
func (s *Syncer) Run(ctx context.Context, interval, reconcileEvery time.Duration) error {
	conn, err := s.dst.Conn(ctx)
	if err != nil {
		return fmt.Errorf("connect to new database: %w", err)
	}
	defer conn.Close()
	var locked bool
	if err := conn.QueryRowContext(ctx, `SELECT pg_try_advisory_lock($1)`, syncLockKey).Scan(&locked); err != nil {
		return fmt.Errorf("take sync lock: %w", err)
	}
	if !locked {
		return errors.New("another sync-legacy already holds the lock on this database")
	}
	defer conn.ExecContext(context.Background(), `SELECT pg_advisory_unlock($1)`, syncLockKey)

	var lastFull time.Time // zero: the first cycle is full
	for {
		full := time.Since(lastFull) >= reconcileEvery
		res, err := s.Cycle(ctx, full)
		switch {
		case ctx.Err() != nil:
			return nil
		case err != nil:
			logger.Error("sync cycle failed", "full", full, "error", err)
		default:
			if full {
				lastFull = time.Now()
			}
			if res.Changed() || res.Quarantined > 0 || full {
				logger.Info("sync cycle", "full", res.Full, "created", res.Created, "updated", res.Updated,
					"restored", res.Restored, "deleted", res.Deleted, "purged", res.Purged,
					"quarantined", res.Quarantined, "ms", res.Duration.Milliseconds())
			}
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(interval):
		}
	}
}

// change is one applied difference, kept for the audit trail and the after-commit hooks.
type change struct {
	entity, id, tenantID, action string
	fields                       map[string]any
	revoke                       bool // password changed, deactivated or deleted: end its sessions
}

// rowKey names a source row in sync_errors.
type rowKey struct{ entity, id string }

type cycle struct {
	s       *Syncer
	tx      *sql.Tx
	snap    *snapshot
	res     *CycleResult
	changes []change
	errs    map[rowKey]string
	failed  map[rowKey]bool
}

// Cycle runs one pass. A cheap pass reads the hospitals and wards whole, and only the users
// changed since the watermark (and the ones still in sync_errors); a full pass reads
// everything and also soft-deletes what the old database no longer has.
func (s *Syncer) Cycle(ctx context.Context, full bool) (*CycleResult, error) {
	start := time.Now()
	wm, err := s.watermarks(ctx)
	if err != nil {
		return nil, err
	}
	opts := readOpts{Audit: true}
	if a := wm["audit"]; !a.IsZero() {
		opts.AuditSince = a.Add(-s.opt.Overlap)
	}
	if u := wm["users"]; !full && !u.IsZero() {
		opts.UsersSince = u.Add(-s.opt.Overlap)
		if opts.UsersAlso, err = s.erroredUsers(ctx); err != nil {
			return nil, err
		}
	}
	snap, _, err := readSnapshot(ctx, s.old, opts)
	if err != nil {
		return nil, err
	}

	tx, err := s.dst.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin sync: %w", err)
	}
	defer tx.Rollback()

	c := &cycle{s: s, tx: tx, snap: snap, res: &CycleResult{Full: full},
		errs: map[rowKey]string{}, failed: map[rowKey]bool{}}
	for k, why := range snap.Bad {
		c.errs[splitKey(k)] = why
	}
	if full {
		if err := c.removeMissing(ctx); err != nil {
			return nil, err
		}
	}
	if err := c.applyTenants(ctx); err != nil {
		return nil, err
	}
	if err := c.applyDepartments(ctx); err != nil {
		return nil, err
	}
	if err := c.applyUsers(ctx); err != nil {
		return nil, err
	}
	if err := c.sequences(ctx); err != nil {
		return nil, err
	}
	if err := c.sourceAudit(ctx); err != nil {
		return nil, err
	}
	if err := c.writeAudit(ctx); err != nil {
		return nil, err
	}
	if err := c.bookkeeping(ctx, full, wm); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit sync: %w", err)
	}
	c.res.Quarantined = len(c.errs)
	c.res.Duration = time.Since(start)
	s.afterCommit(ctx, c.changes)
	return c.res, nil
}

func splitKey(k string) rowKey {
	for i := 0; i < len(k); i++ {
		if k[i] == ':' {
			return rowKey{k[:i], k[i+1:]}
		}
	}
	return rowKey{"", k}
}

func (s *Syncer) watermarks(ctx context.Context) (map[string]time.Time, error) {
	rows, err := s.dst.QueryContext(ctx, `SELECT name, watermark FROM sync_state WHERE watermark IS NOT NULL`)
	if err != nil {
		return nil, fmt.Errorf("read sync state: %w", err)
	}
	defer rows.Close()
	out := map[string]time.Time{}
	for rows.Next() {
		var name string
		var at time.Time
		if err := rows.Scan(&name, &at); err != nil {
			return nil, fmt.Errorf("scan sync state: %w", err)
		}
		out[name] = at
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read sync state: %w", err)
	}
	return out, nil
}

func (s *Syncer) erroredUsers(ctx context.Context) ([]string, error) {
	rows, err := s.dst.QueryContext(ctx, `SELECT id FROM sync_errors WHERE entity='user'`)
	if err != nil {
		return nil, fmt.Errorf("read sync errors: %w", err)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan sync errors: %w", err)
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// try runs fn inside a savepoint so one bad row does not abort the cycle's transaction. An
// error from fn means that row was rolled back and the caller should quarantine it; an error
// from try itself is fatal for the cycle (the connection or context is gone).
func (c *cycle) try(ctx context.Context, fn func() error) (rowErr, fatal error) {
	if _, err := c.tx.ExecContext(ctx, `SAVEPOINT sync_row`); err != nil {
		return nil, fmt.Errorf("savepoint: %w", err)
	}
	if err := fn(); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if _, rerr := c.tx.ExecContext(ctx, `ROLLBACK TO SAVEPOINT sync_row`); rerr != nil {
			return nil, fmt.Errorf("rollback to savepoint: %w", rerr)
		}
		return err, nil
	}
	if _, err := c.tx.ExecContext(ctx, `RELEASE SAVEPOINT sync_row`); err != nil {
		return nil, fmt.Errorf("release savepoint: %w", err)
	}
	return nil, nil
}

func (c *cycle) quarantine(entity, id string, why error) {
	k := rowKey{entity, id}
	c.errs[k] = why.Error()
	c.failed[k] = true
}

// removeMissing marks origin on rows the old database has and soft-deletes the sync-owned
// rows it no longer has: users first, then wards, then hospitals.
func (c *cycle) removeMissing(ctx context.Context) error {
	tenantIDs, deptIDs, userIDs := []string{}, []string{}, []string{}
	for _, t := range c.snap.Tenants {
		tenantIDs = append(tenantIDs, t.ID)
	}
	for _, d := range c.snap.Departments {
		deptIDs = append(deptIDs, d.ID)
	}
	for _, u := range c.snap.Users {
		userIDs = append(userIDs, u.ID)
	}
	// Rows imported before legacy_origin existed: claim them silently, they came from the old database.
	for table, ids := range map[string][]string{"tenants": tenantIDs, "departments": deptIDs, "users": userIDs} {
		if _, err := c.tx.ExecContext(ctx, fmt.Sprintf(`UPDATE %s SET legacy_origin=true WHERE id = ANY($1) AND NOT legacy_origin`, table), ids); err != nil {
			return fmt.Errorf("mark %s origin: %w", table, err)
		}
	}
	for _, step := range []struct {
		table, entity string
		ids           []string
		tenantCol     string
		revoke        bool
	}{
		{"users", "USER", userIDs, "tenant_id", true},
		{"departments", "DEPARTMENT", deptIDs, "tenant_id", false},
		{"tenants", "TENANT", tenantIDs, "id", false},
	} {
		rows, err := c.tx.QueryContext(ctx, fmt.Sprintf(
			`UPDATE %[1]s SET deleted_at=now(), deleted_by=$1 WHERE legacy_origin AND deleted_at IS NULL AND id <> ALL($2) RETURNING id, %[2]s`,
			step.table, step.tenantCol), SyncActor, step.ids)
		if err != nil {
			return fmt.Errorf("soft-delete %s: %w", step.table, err)
		}
		for rows.Next() {
			var id, tenantID string
			if err := rows.Scan(&id, &tenantID); err != nil {
				rows.Close()
				return fmt.Errorf("scan deleted %s: %w", step.table, err)
			}
			c.changes = append(c.changes, change{entity: step.entity, id: id, tenantID: tenantID, action: "DELETE",
				fields: map[string]any{"reason": "no longer in the old database"}, revoke: step.revoke})
			c.res.Deleted++
		}
		if err := closeRows(rows); err != nil {
			return fmt.Errorf("soft-delete %s: %w", step.table, err)
		}
	}
	return nil
}

// existing says what the new database already holds for ids of one table.
type existing struct {
	deletedBySync bool
	password      string
	status        bool
	username      string
}

func (c *cycle) existing(ctx context.Context, table string, ids []string) (map[string]existing, error) {
	out := map[string]existing{}
	if len(ids) == 0 {
		return out, nil
	}
	cols := `'' , false, ''`
	if table == "users" {
		cols = `password, status, username`
	}
	rows, err := c.tx.QueryContext(ctx, fmt.Sprintf(
		`SELECT id, (deleted_at IS NOT NULL AND deleted_by=$2), %s FROM %s WHERE id = ANY($1)`, cols, table), ids, SyncActor)
	if err != nil {
		return nil, fmt.Errorf("read existing %s: %w", table, err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var e existing
		if err := rows.Scan(&id, &e.deletedBySync, &e.password, &e.status, &e.username); err != nil {
			return nil, fmt.Errorf("scan existing %s: %w", table, err)
		}
		out[id] = e
	}
	return out, rows.Err()
}

func actionFor(e existing, found bool) string {
	switch {
	case !found:
		return "CREATE"
	case e.deletedBySync:
		return "RESTORE"
	default:
		return "UPDATE"
	}
}

func (c *cycle) count(action string) {
	switch action {
	case "CREATE":
		c.res.Created++
	case "RESTORE":
		c.res.Restored++
	default:
		c.res.Updated++
	}
}

// The upserts write only when something differs (or the row is one the sync soft-deleted, which
// comes back), and report that through RETURNING; no row back means nothing changed.

func (c *cycle) applyTenants(ctx context.Context) error {
	ids := make([]string, 0, len(c.snap.Tenants))
	for _, t := range c.snap.Tenants {
		ids = append(ids, t.ID)
	}
	have, err := c.existing(ctx, "tenants", ids)
	if err != nil {
		return err
	}
	for _, t := range c.snap.Tenants {
		if _, bad := c.snap.Bad["tenant:"+t.ID]; bad {
			continue
		}
		var changed bool
		rowErr, fatal := c.try(ctx, func() error {
			var id string
			err := c.tx.QueryRowContext(ctx, `
INSERT INTO tenants (id, seq, name, kind, legacy, hidden, address, tel, contact_name, contact_tel, latitude, longitude, pic, created_at, updated_at, legacy_origin)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,true)
ON CONFLICT (id) DO UPDATE SET seq=EXCLUDED.seq, name=EXCLUDED.name, kind=EXCLUDED.kind, legacy=EXCLUDED.legacy,
  hidden=EXCLUDED.hidden, address=EXCLUDED.address, tel=EXCLUDED.tel, contact_name=EXCLUDED.contact_name,
  contact_tel=EXCLUDED.contact_tel, latitude=EXCLUDED.latitude, longitude=EXCLUDED.longitude, pic=EXCLUDED.pic,
  updated_at=EXCLUDED.updated_at, legacy_origin=true,
  deleted_at=CASE WHEN tenants.deleted_by=$16 THEN NULL ELSE tenants.deleted_at END,
  deleted_by=CASE WHEN tenants.deleted_by=$16 THEN NULL ELSE tenants.deleted_by END
WHERE (tenants.seq, tenants.name, tenants.kind, tenants.legacy, tenants.hidden, tenants.address, tenants.tel,
       tenants.contact_name, tenants.contact_tel, tenants.latitude, tenants.longitude, tenants.pic, tenants.updated_at)
  IS DISTINCT FROM (EXCLUDED.seq, EXCLUDED.name, EXCLUDED.kind, EXCLUDED.legacy, EXCLUDED.hidden, EXCLUDED.address, EXCLUDED.tel,
       EXCLUDED.contact_name, EXCLUDED.contact_tel, EXCLUDED.latitude, EXCLUDED.longitude, EXCLUDED.pic, EXCLUDED.updated_at)
  OR tenants.deleted_by=$16
RETURNING id`,
				t.ID, t.Seq, t.Name, t.Kind, t.Legacy, t.Hidden, t.Address, t.Tel, t.ContactName, t.ContactTel, t.Lat, t.Lng, t.Pic,
				t.CreatedAt, t.UpdatedAt, SyncActor).Scan(&id)
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			changed = err == nil
			return err
		})
		if fatal != nil {
			return fatal
		}
		if rowErr != nil {
			c.quarantine("tenant", t.ID, fmt.Errorf("tenant %s: %w", t.ID, rowErr))
			continue
		}
		if changed {
			e, found := have[t.ID]
			action := actionFor(e, found)
			c.count(action)
			c.changes = append(c.changes, change{entity: "TENANT", id: t.ID, tenantID: t.ID, action: action, fields: map[string]any{
				"id": t.ID, "name": t.Name, "kind": t.Kind, "legacy": t.Legacy, "hidden": t.Hidden,
				"address": t.Address.String, "tel": t.Tel.String, "contactName": t.ContactName.String, "contactTel": t.ContactTel.String}})
		}
	}
	return nil
}

func (c *cycle) applyDepartments(ctx context.Context) error {
	ids := make([]string, 0, len(c.snap.Departments))
	for _, d := range c.snap.Departments {
		ids = append(ids, d.ID)
	}
	have, err := c.existing(ctx, "departments", ids)
	if err != nil {
		return err
	}
	for _, d := range c.snap.Departments {
		if _, bad := c.snap.Bad["department:"+d.ID]; bad {
			continue
		}
		var changed bool
		rowErr, fatal := c.try(ctx, func() error {
			var id string
			err := c.tx.QueryRowContext(ctx, `
INSERT INTO departments (id, seq, tenant_id, name, legacy, created_at, updated_at, legacy_origin)
VALUES ($1,$2,$3,$4,$5,$6,$7,true)
ON CONFLICT (id) DO UPDATE SET seq=EXCLUDED.seq, tenant_id=EXCLUDED.tenant_id, name=EXCLUDED.name,
  legacy=EXCLUDED.legacy, updated_at=EXCLUDED.updated_at, legacy_origin=true,
  deleted_at=CASE WHEN departments.deleted_by=$8 THEN NULL ELSE departments.deleted_at END,
  deleted_by=CASE WHEN departments.deleted_by=$8 THEN NULL ELSE departments.deleted_by END
WHERE (departments.seq, departments.tenant_id, departments.name, departments.legacy, departments.updated_at)
  IS DISTINCT FROM (EXCLUDED.seq, EXCLUDED.tenant_id, EXCLUDED.name, EXCLUDED.legacy, EXCLUDED.updated_at)
  OR departments.deleted_by=$8
RETURNING id`,
				d.ID, d.Seq, d.TenantID, d.Name, d.Legacy, d.CreatedAt, d.UpdatedAt, SyncActor).Scan(&id)
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			changed = err == nil
			return err
		})
		if fatal != nil {
			return fatal
		}
		if rowErr != nil {
			c.quarantine("department", d.ID, fmt.Errorf("ward %s: %w", d.ID, rowErr))
			continue
		}
		if changed {
			e, found := have[d.ID]
			action := actionFor(e, found)
			c.count(action)
			c.changes = append(c.changes, change{entity: "DEPARTMENT", id: d.ID, tenantID: d.TenantID, action: action, fields: map[string]any{
				"id": d.ID, "tenantId": d.TenantID, "name": d.Name, "legacy": d.Legacy}})
		}
	}
	return nil
}

func (c *cycle) applyUsers(ctx context.Context) error {
	ids, names := make([]string, 0, len(c.snap.Users)), make([]string, 0, len(c.snap.Users))
	for _, u := range c.snap.Users {
		ids = append(ids, u.ID)
		names = append(names, u.Username)
	}
	have, err := c.existing(ctx, "users", ids)
	if err != nil {
		return err
	}

	// A username stays reserved by a soft-deleted user, so a new user with the name of one the
	// sync deleted has to clear that row first. Anything else holding the name is a conflict.
	type holder struct {
		id            string
		deletedBySync bool
	}
	holders := map[string]holder{}
	if len(names) > 0 {
		rows, err := c.tx.QueryContext(ctx, `SELECT username, id, (deleted_at IS NOT NULL AND deleted_by=$2) FROM users WHERE username = ANY($1)`, names, SyncActor)
		if err != nil {
			return fmt.Errorf("read username holders: %w", err)
		}
		for rows.Next() {
			var name string
			var h holder
			if err := rows.Scan(&name, &h.id, &h.deletedBySync); err != nil {
				rows.Close()
				return fmt.Errorf("scan username holders: %w", err)
			}
			holders[name] = h
		}
		if err := closeRows(rows); err != nil {
			return fmt.Errorf("read username holders: %w", err)
		}
	}

	var ok []user // users that exist in the new database now, changed or not
	for _, u := range c.snap.Users {
		if _, bad := c.snap.Bad["user:"+u.ID]; bad {
			continue
		}
		// A ward that could not be applied in this cycle (for example its seq is held by another
		// department) is not in the new database, so the user cannot be linked to it. Quarantine
		// the user with the ward instead of letting the membership insert fail the whole cycle.
		if c.failed[rowKey{"department", u.DepartmentID}] {
			c.quarantine("user", u.ID, fmt.Errorf("user %s (%s) belongs to ward %s, which could not be applied", u.ID, u.Username, u.DepartmentID))
			continue
		}
		var changed bool
		var purged string
		rowErr, fatal := c.try(ctx, func() error {
			if h, held := holders[u.Username]; held && h.id != u.ID {
				if !h.deletedBySync {
					return fmt.Errorf("username %q is held by user %s", u.Username, h.id)
				}
				if _, err := c.tx.ExecContext(ctx, `DELETE FROM users WHERE id=$1`, h.id); err != nil {
					return fmt.Errorf("release username %q: %w", u.Username, err)
				}
				purged = h.id
			}
			var id string
			err := c.tx.QueryRowContext(ctx, `
INSERT INTO users (id, tenant_id, username, password, status, role, display, pic, comment, created_by, created_at, updated_at, legacy_origin)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,true)
ON CONFLICT (id) DO UPDATE SET tenant_id=EXCLUDED.tenant_id, username=EXCLUDED.username, password=EXCLUDED.password,
  status=EXCLUDED.status, role=EXCLUDED.role, display=EXCLUDED.display, pic=EXCLUDED.pic, comment=EXCLUDED.comment,
  created_by=EXCLUDED.created_by, updated_at=EXCLUDED.updated_at, legacy_origin=true,
  deleted_at=CASE WHEN users.deleted_by=$13 THEN NULL ELSE users.deleted_at END,
  deleted_by=CASE WHEN users.deleted_by=$13 THEN NULL ELSE users.deleted_by END
WHERE (users.tenant_id, users.username, users.password, users.status, users.role, users.display, users.pic,
       users.comment, users.created_by, users.updated_at)
  IS DISTINCT FROM (EXCLUDED.tenant_id, EXCLUDED.username, EXCLUDED.password, EXCLUDED.status, EXCLUDED.role, EXCLUDED.display,
       EXCLUDED.pic, EXCLUDED.comment, EXCLUDED.created_by, EXCLUDED.updated_at)
  OR users.deleted_by=$13
RETURNING id`,
				u.ID, u.TenantID, u.Username, u.Password, u.Status, u.Role, u.Display, u.Pic, u.Comment, u.CreatedBy,
				u.CreatedAt, u.UpdatedAt, SyncActor).Scan(&id)
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			changed = err == nil
			return err
		})
		if fatal != nil {
			return fatal
		}
		if rowErr != nil {
			c.quarantine("user", u.ID, fmt.Errorf("user %s (%s): %w", u.ID, u.Username, rowErr))
			continue
		}
		ok = append(ok, u)
		if purged != "" {
			c.res.Purged++
			c.changes = append(c.changes, change{entity: "USER", id: purged, tenantID: u.TenantID, action: "PURGE",
				fields: map[string]any{"reason": "username reused by another user in the old database"}})
		}
		if changed {
			e, found := have[u.ID]
			action := actionFor(e, found)
			c.count(action)
			fields := map[string]any{"id": u.ID, "tenantId": u.TenantID, "departmentIds": []string{u.DepartmentID},
				"username": u.Username, "status": u.Status, "role": u.Role, "display": u.Display.String, "comment": u.Comment.String}
			passwordChanged := found && e.password != u.Password
			if passwordChanged {
				fields["passwordChanged"] = true // never the hash itself
			}
			c.changes = append(c.changes, change{entity: "USER", id: u.ID, tenantID: u.TenantID, action: action, fields: fields,
				revoke: passwordChanged || (found && e.status && !u.Status)})
		}
	}

	// The old model had exactly one ward per user: that ward is the user's only link.
	if len(ok) > 0 {
		uids, dids := make([]string, len(ok)), make([]string, len(ok))
		for i, u := range ok {
			uids[i], dids[i] = u.ID, u.DepartmentID
		}
		if _, err := c.tx.ExecContext(ctx, `
DELETE FROM user_departments ud USING (SELECT unnest($1::text[]) AS uid, unnest($2::text[]) AS did) x
WHERE ud.user_id = x.uid AND ud.department_id <> x.did`, uids, dids); err != nil {
			return fmt.Errorf("reset memberships: %w", err)
		}
		if _, err := c.tx.ExecContext(ctx, `
INSERT INTO user_departments (user_id, department_id)
SELECT uid, did FROM (SELECT unnest($1::text[]) AS uid, unnest($2::text[]) AS did) x
ON CONFLICT DO NOTHING`, uids, dids); err != nil {
			return fmt.Errorf("link memberships: %w", err)
		}
	}
	return nil
}

// sequences moves the identity counters past the highest seq the old database handed out.
func (c *cycle) sequences(ctx context.Context) error {
	for table, entity := range map[string]string{"tenants": "TENANT", "departments": "DEPARTMENT"} {
		created := false
		for _, ch := range c.changes {
			if ch.entity == entity && ch.action == "CREATE" {
				created = true
				break
			}
		}
		if !created {
			continue
		}
		if _, err := c.tx.ExecContext(ctx, fmt.Sprintf(
			`SELECT setval(pg_get_serial_sequence('%[1]s','seq'), COALESCE(MAX(seq),1), MAX(seq) IS NOT NULL) FROM %[1]s`, table)); err != nil {
			return fmt.Errorf("reset %s sequence: %w", table, err)
		}
	}
	return nil
}

// sourceAudit carries the old database's audit rows over; they are append-only history.
func (c *cycle) sourceAudit(ctx context.Context) error {
	for _, a := range c.snap.Audit {
		if _, err := c.tx.ExecContext(ctx, `
INSERT INTO audit_logs (id, entity, entity_id, action, actor_id, actor_name, changes, created_at)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8) ON CONFLICT (id) DO NOTHING`,
			a.ID, a.Entity, a.EntityID, a.Action, a.ActorID, a.ActorName, a.Changes, a.CreatedAt); err != nil {
			return fmt.Errorf("copy audit log %s: %w", a.ID, err)
		}
	}
	return nil
}

// writeAudit records each applied change as the sync actor. The fields never include a password.
func (c *cycle) writeAudit(ctx context.Context) error {
	for _, ch := range c.changes {
		body, err := json.Marshal(ch.fields)
		if err != nil {
			return fmt.Errorf("encode audit changes: %w", err)
		}
		if _, err := c.tx.ExecContext(ctx, `
INSERT INTO audit_logs (id, entity, entity_id, action, actor_id, actor_name, changes, tenant_id)
VALUES ($1,$2,$3,$4,$5,$5,$6,$7)`,
			uuid.NewString(), ch.entity, ch.id, ch.action, SyncActor, string(body), nullIfEmpty(ch.tenantID)); err != nil {
			return fmt.Errorf("write audit entry: %w", err)
		}
	}
	return nil
}

func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// bookkeeping stores the quarantine list, the watermarks and the heartbeat in the cycle's
// own transaction, so a failed cycle moves none of them.
func (c *cycle) bookkeeping(ctx context.Context, full bool, wm map[string]time.Time) error {
	byEntity := map[string][]string{}
	for k, why := range c.errs {
		byEntity[k.entity] = append(byEntity[k.entity], k.id)
		if _, err := c.tx.ExecContext(ctx, `
INSERT INTO sync_errors (entity, id, reason) VALUES ($1,$2,$3)
ON CONFLICT (entity, id) DO UPDATE SET reason=EXCLUDED.reason, attempts=sync_errors.attempts+1, last_seen=now()`,
			k.entity, k.id, why); err != nil {
			return fmt.Errorf("record sync error: %w", err)
		}
	}
	// Rows that apply now are no longer errors. Tenants and wards are always read whole; users
	// only when this cycle read them (all of them in a full cycle).
	for _, entity := range []string{"tenant", "department"} {
		if _, err := c.tx.ExecContext(ctx, `DELETE FROM sync_errors WHERE entity=$1 AND id <> ALL($2)`, entity, nonNil(byEntity[entity])); err != nil {
			return fmt.Errorf("clear sync errors: %w", err)
		}
	}
	if full {
		if _, err := c.tx.ExecContext(ctx, `DELETE FROM sync_errors WHERE entity='user' AND id <> ALL($1)`, nonNil(byEntity["user"])); err != nil {
			return fmt.Errorf("clear sync errors: %w", err)
		}
	} else {
		read := make([]string, 0, len(c.snap.Users))
		for _, u := range c.snap.Users {
			read = append(read, u.ID)
		}
		if _, err := c.tx.ExecContext(ctx, `DELETE FROM sync_errors WHERE entity='user' AND id = ANY($1) AND id <> ALL($2)`, read, nonNil(byEntity["user"])); err != nil {
			return fmt.Errorf("clear sync errors: %w", err)
		}
	}

	var maxUser, maxAudit time.Time
	for _, u := range c.snap.Users {
		if u.UpdatedAt.After(maxUser) {
			maxUser = u.UpdatedAt
		}
	}
	for _, a := range c.snap.Audit {
		if a.CreatedAt.After(maxAudit) {
			maxAudit = a.CreatedAt
		}
	}
	for name, at := range map[string]time.Time{"users": maxUser, "audit": maxAudit} {
		if at.IsZero() || !at.After(wm[name]) {
			continue
		}
		if _, err := c.tx.ExecContext(ctx, `
INSERT INTO sync_state (name, watermark, heartbeat_at) VALUES ($1,$2,now())
ON CONFLICT (name) DO UPDATE SET watermark=EXCLUDED.watermark, heartbeat_at=now()`, name, at); err != nil {
			return fmt.Errorf("store watermark: %w", err)
		}
	}
	if _, err := c.tx.ExecContext(ctx, `
INSERT INTO sync_state (name, heartbeat_at) VALUES ('cycle', now())
ON CONFLICT (name) DO UPDATE SET heartbeat_at=now()`); err != nil {
		return fmt.Errorf("store heartbeat: %w", err)
	}
	return nil
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// afterCommit tells the rest of the system. Both are best effort: the data is already right,
// and a cached listing or an open session ends on its own.
func (s *Syncer) afterCommit(ctx context.Context, changes []change) {
	if len(changes) == 0 {
		return
	}
	if s.opt.Cache != nil {
		for _, prefix := range []string{"tenant", "department", "user"} {
			if err := s.opt.Cache.Del(ctx, prefix); err != nil {
				logger.Warn("sync could not clear cache", "prefix", prefix, "error", err)
			}
		}
	}
	if s.opt.Sessions != nil {
		var ids []string
		for _, ch := range changes {
			if ch.entity == "USER" && ch.revoke {
				ids = append(ids, ch.id)
			}
		}
		sort.Strings(ids)
		for _, id := range ids {
			if err := s.opt.Sessions.SetTokensValidAfter(ctx, id, time.Now(), sessionMarkTTL); err != nil {
				logger.Warn("sync could not end sessions", "user", id, "error", err)
			}
		}
	}
}
