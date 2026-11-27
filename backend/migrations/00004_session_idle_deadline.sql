-- +goose Up
ALTER TABLE fss.sessions ADD COLUMN idle_expires_at timestamptz NOT NULL DEFAULT '-infinity';
ALTER TABLE fss.sessions ALTER COLUMN idle_expires_at DROP DEFAULT;
ALTER TABLE fss.sessions ADD CHECK (idle_expires_at <= expires_at);
GRANT UPDATE (idle_expires_at) ON fss.sessions TO fss_app;
CREATE INDEX sessions_idle_expires_at ON fss.sessions (idle_expires_at);
DROP INDEX fss.sessions_expires_at;

-- +goose Down
UPDATE fss.sessions SET revoked_at = statement_timestamp() WHERE revoked_at IS NULL;
ALTER TABLE fss.sessions DROP COLUMN idle_expires_at;
CREATE INDEX sessions_expires_at ON fss.sessions (expires_at);
