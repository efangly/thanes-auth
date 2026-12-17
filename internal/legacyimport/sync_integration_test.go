//go:build integration

package legacyimport

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/efangly/smtrack-authentication/internal/adapters/driven/database"
)

func TestSync(t *testing.T) {
	ctx := context.Background()
	old, dst := open(t, "LEGACY_TEST_DATABASE_URL"), open(t, "TEST_DATABASE_URL")

	exec := func(q string, args ...any) {
		t.Helper()
		_, err := old.ExecContext(ctx, q, args...)
		require.NoError(t, err)
	}
	execNew := func(q string, args ...any) {
		t.Helper()
		_, err := dst.ExecContext(ctx, q, args...)
		require.NoError(t, err)
	}
	count := func(q string, args ...any) int {
		t.Helper()
		var n int
		require.NoError(t, dst.QueryRowContext(ctx, q, args...).Scan(&n))
		return n
	}

	// A fresh old database, and a new one emptied of everything but the append-only audit log.
	exec(`DROP TABLE IF EXISTS "AuditLogs","Users","Wards","Hospitals"`)
	exec(oldSchema)
	require.NoError(t, database.Migrate(ctx, dst))
	execNew(`TRUNCATE tenants, departments, users, user_departments, tenant_profiles, sync_state, sync_errors CASCADE`)

	s := NewSyncer(old, dst, SyncOptions{Overlap: time.Second})
	cycle := func(full bool) *CycleResult {
		t.Helper()
		res, err := s.Cycle(ctx, full)
		require.NoError(t, err)
		return res
	}

	// First pass copies everything.
	res := cycle(true)
	assert.Equal(t, 10, res.Created) // 3 hospitals, 3 wards, 4 users
	assert.Zero(t, res.Quarantined)
	assert.Equal(t, 4, count(`SELECT count(*) FROM users WHERE legacy_origin`))
	assert.Equal(t, 4, count(`SELECT count(*) FROM user_departments`))

	// Nothing changed: nothing is written, cheap or full.
	assert.False(t, cycle(false).Changed())
	assert.False(t, cycle(true).Changed())

	// Products belong to the new database: an update of the synced tenant leaves them alone.
	execNew(`INSERT INTO tenant_products (tenant_id, product) VALUES ('h1','smtrack')`)
	exec(`UPDATE "Hospitals" SET "hosName"='Renamed', "updateAt"=now() WHERE "id"='h1'`)
	assert.Equal(t, 1, cycle(false).Updated)
	assert.Equal(t, 1, count(`SELECT count(*) FROM tenant_products WHERE tenant_id='h1' AND product='smtrack'`))

	// An update arrives through the watermark, and a password change is audited without the hash.
	exec(`UPDATE "Users" SET "display"='Alice', "updateAt"=now() WHERE "id"='u1'`)
	exec(`UPDATE "Users" SET "password"='$2a$10$changed', "updateAt"=now() WHERE "id"='u2'`)
	res = cycle(false)
	assert.Equal(t, 2, res.Updated)
	var display string
	require.NoError(t, dst.QueryRowContext(ctx, `SELECT display FROM users WHERE id='u1'`).Scan(&display))
	assert.Equal(t, "Alice", display)
	var changes string
	require.NoError(t, dst.QueryRowContext(ctx,
		`SELECT changes FROM audit_logs WHERE actor_name=$1 AND entity='USER' AND entity_id='u2' AND action='UPDATE'`, SyncActor).Scan(&changes))
	assert.Contains(t, changes, `"passwordChanged":true`)
	assert.NotContains(t, changes, "$2a")

	// A delete is only found by a full pass, and is a soft delete.
	exec(`DELETE FROM "Users" WHERE "id"='u4'`)
	assert.False(t, cycle(false).Changed())
	res = cycle(true)
	assert.Equal(t, 1, res.Deleted)
	assert.Equal(t, 1, count(`SELECT count(*) FROM users WHERE id='u4' AND deleted_at IS NOT NULL AND deleted_by=$1`, SyncActor))

	// The same user coming back is restored.
	exec(`INSERT INTO "Users" ("id","wardId","username","password","role","createAt","updateAt") VALUES ('u4','w2','dave','$2a$10$fourth','LEGACY_USER',now(),now())`)
	res = cycle(false)
	assert.Equal(t, 1, res.Restored)
	assert.Equal(t, 1, count(`SELECT count(*) FROM users WHERE id='u4' AND deleted_at IS NULL`))

	// A username freed by a delete and taken by a new user: the old row is cleared out of the way.
	exec(`DELETE FROM "Users" WHERE "id"='u3'`)
	cycle(true)
	exec(`INSERT INTO "Users" ("id","wardId","username","password","role","createAt","updateAt") VALUES ('u5','w2','carol','$2a$10$fifth','USER',now(),now())`)
	res = cycle(false)
	assert.Equal(t, 1, res.Purged)
	assert.Zero(t, res.Quarantined)
	assert.Equal(t, 1, count(`SELECT count(*) FROM users WHERE username='carol' AND id='u5'`))
	assert.Zero(t, count(`SELECT count(*) FROM users WHERE id='u3'`))

	// Bad rows are quarantined and the rest of the cycle goes on.
	exec(`INSERT INTO "Wards" ("id","wardName","wardSeq","type","hosId","createAt","updateAt") VALUES ('w9','Orphan',50,'NEW','nope',now(),now())`)
	exec(`INSERT INTO "Users" ("id","wardId","username","password","role","createAt","updateAt") VALUES
	  ('u6','w1','wizard','$2a$10$x','WIZARD',now(),now()), ('u7','w1','grace','$2a$10$y','USER',now(),now())`)
	res = cycle(false)
	assert.Equal(t, 2, res.Quarantined)
	assert.Equal(t, 1, res.Created) // grace
	assert.Equal(t, 1, count(`SELECT count(*) FROM sync_errors WHERE entity='department' AND id='w9'`))
	assert.Equal(t, 1, count(`SELECT count(*) FROM sync_errors WHERE entity='user' AND id='u6'`))
	assert.Zero(t, count(`SELECT count(*) FROM users WHERE id='u6'`))

	// A cheap pass retries them: the missing hospital arrives, the bad user is fixed.
	exec(`INSERT INTO "Hospitals" ("id","hosName","hosSeq","hosType","createAt","updateAt") VALUES ('nope','Late Hospital',60,'CLINIC',now(),now())`)
	exec(`UPDATE "Users" SET "role"='USER', "updateAt"=now() WHERE "id"='u6'`)
	res = cycle(false)
	assert.Zero(t, res.Quarantined)
	assert.Zero(t, count(`SELECT count(*) FROM sync_errors`))
	assert.Equal(t, 1, count(`SELECT count(*) FROM departments WHERE id='w9'`))
	assert.Equal(t, 1, count(`SELECT count(*) FROM users WHERE id='u6'`))

	// A ward whose seq is held by a department made in the new database cannot be applied. It and
	// its user are quarantined and the cycle still succeeds; they apply once the clash is gone.
	execNew(`INSERT INTO departments (id, seq, tenant_id, name) VALUES ('v2-clash', 70, 'h1', 'Clash')`)
	exec(`INSERT INTO "Wards" ("id","wardName","wardSeq","type","hosId","createAt","updateAt") VALUES ('w10','Seq Clash',70,'NEW','h1',now(),now())`)
	exec(`INSERT INTO "Users" ("id","wardId","username","password","role","createAt","updateAt") VALUES ('u10','w10','heidi','$2a$10$z','USER',now(),now())`)
	res = cycle(true)
	assert.Equal(t, 2, res.Quarantined)
	assert.Equal(t, 1, count(`SELECT count(*) FROM sync_errors WHERE entity='department' AND id='w10'`))
	assert.Equal(t, 1, count(`SELECT count(*) FROM sync_errors WHERE entity='user' AND id='u10'`))
	assert.Zero(t, count(`SELECT count(*) FROM users WHERE id='u10'`))
	execNew(`DELETE FROM departments WHERE id='v2-clash'`)
	res = cycle(true)
	assert.Zero(t, res.Quarantined)
	assert.Zero(t, count(`SELECT count(*) FROM sync_errors`))
	assert.Equal(t, 1, count(`SELECT count(*) FROM user_departments WHERE user_id='u10' AND department_id='w10'`))
	exec(`DELETE FROM "Users" WHERE "id"='u10'`)
	exec(`DELETE FROM "Wards" WHERE "id"='w10'`)
	cycle(true)

	// What was created in the new database is never deleted for being absent from the old one.
	execNew(`INSERT INTO users (id, tenant_id, username, password, role) VALUES ('v2-only','h1','v2admin','x','ADMIN')`)
	cycle(true)
	assert.Equal(t, 1, count(`SELECT count(*) FROM users WHERE id='v2-only' AND deleted_at IS NULL`))

	// And the two databases agree.
	v, err := Verify(ctx, old, dst)
	require.NoError(t, err)
	assert.Empty(t, v.Problems)

	// A hospital deleted in the old database goes with its wards and users, in that order.
	exec(`DELETE FROM "Users" WHERE "wardId"='w9'`)
	exec(`DELETE FROM "Wards" WHERE "id"='w9'`)
	exec(`DELETE FROM "Hospitals" WHERE "id"='nope'`)
	res = cycle(true)
	assert.Equal(t, 2, res.Deleted) // w9 and nope; u6 was in w1
	assert.Equal(t, 1, count(`SELECT count(*) FROM tenants WHERE id='nope' AND deleted_at IS NOT NULL`))
}
