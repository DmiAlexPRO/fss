BEGIN;
SET LOCAL statement_timeout = '10s';

WITH stale AS (
    SELECT id
    FROM fss.sessions
    WHERE idle_expires_at < CURRENT_TIMESTAMP - interval '1 day'
    ORDER BY idle_expires_at
    LIMIT 1000
    FOR UPDATE SKIP LOCKED
)
DELETE FROM fss.sessions target USING stale WHERE target.id = stale.id;

WITH stale AS (
    SELECT scope, key
    FROM fss.login_attempts
    WHERE expires_at < CURRENT_TIMESTAMP
    ORDER BY expires_at
    LIMIT 1000
    FOR UPDATE SKIP LOCKED
)
DELETE FROM fss.login_attempts target USING stale
    WHERE target.scope = stale.scope AND target.key = stale.key;

WITH stale AS (
    SELECT id
    FROM fss.audit_events
    WHERE created_at < CURRENT_TIMESTAMP - interval '90 days'
    ORDER BY created_at, id
    LIMIT 1000
    FOR UPDATE SKIP LOCKED
)
DELETE FROM fss.audit_events target USING stale WHERE target.id = stale.id;

COMMIT;
