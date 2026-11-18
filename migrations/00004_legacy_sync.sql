-- +goose Up
-- Continuous one-way sync from the old hospital/ward database until cutover (docs/adr/0007).

-- True for rows the sync owns, i.e. rows that came from the old database. Only those are ever
-- soft-deleted because the old database no longer has them; a row created here (the SUPER from
-- cmd/bootstrap, say) is never touched.
ALTER TABLE tenants     ADD COLUMN legacy_origin boolean NOT NULL DEFAULT false;
ALTER TABLE departments ADD COLUMN legacy_origin boolean NOT NULL DEFAULT false;
ALTER TABLE users       ADD COLUMN legacy_origin boolean NOT NULL DEFAULT false;

-- Where the sync got to, per source table, and when it last ran. The watermark is a value read
-- from the old database (its updateAt / createAt), never this server's clock.
CREATE TABLE sync_state (
    name         varchar(50) PRIMARY KEY,
    watermark    timestamptz,
    heartbeat_at timestamptz NOT NULL DEFAULT now()
);

-- Source rows the sync could not apply (a ward whose hospital is missing, a username held by
-- another user, ...). They are skipped, not fatal, and retried every cycle until they apply.
CREATE TABLE sync_errors (
    entity     varchar(20)  NOT NULL,
    id         varchar(100) NOT NULL,
    reason     text         NOT NULL,
    attempts   integer      NOT NULL DEFAULT 1,
    first_seen timestamptz  NOT NULL DEFAULT now(),
    last_seen  timestamptz  NOT NULL DEFAULT now(),
    PRIMARY KEY (entity, id)
);

-- +goose Down
DROP TABLE sync_errors;
DROP TABLE sync_state;
ALTER TABLE users       DROP COLUMN legacy_origin;
ALTER TABLE departments DROP COLUMN legacy_origin;
ALTER TABLE tenants     DROP COLUMN legacy_origin;
