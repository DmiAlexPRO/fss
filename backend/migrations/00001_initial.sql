-- +goose Up
CREATE TABLE fss.users (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    login text NOT NULL UNIQUE CHECK (login ~ '^[a-z0-9][a-z0-9._-]{0,63}$'),
    password_hash text NOT NULL,
    enabled boolean NOT NULL DEFAULT true,
    credential_version bigint NOT NULL DEFAULT 1 CHECK (credential_version > 0),
    lock_marker boolean NOT NULL DEFAULT true CHECK (lock_marker)
);

CREATE TABLE fss.sessions (
    id uuid PRIMARY KEY,
    user_id bigint NOT NULL REFERENCES fss.users (id),
    token_hash bytea NOT NULL UNIQUE CHECK (octet_length(token_hash) = 32),
    credential_version bigint NOT NULL CHECK (credential_version > 0),
    created_at timestamptz NOT NULL,
    last_seen_at timestamptz NOT NULL,
    expires_at timestamptz NOT NULL,
    revoked_at timestamptz,
    CHECK (created_at <= last_seen_at AND last_seen_at < expires_at)
);
CREATE INDEX sessions_active_by_user ON fss.sessions (user_id, created_at, id) WHERE revoked_at IS NULL;
CREATE INDEX sessions_expires_at ON fss.sessions (expires_at);

CREATE TABLE fss.login_attempts (
    scope smallint NOT NULL CHECK (scope IN (1, 2)),
    key text NOT NULL,
    started_at timestamptz NOT NULL,
    expires_at timestamptz NOT NULL,
    attempts integer NOT NULL CHECK (attempts >= 0),
    PRIMARY KEY (scope, key)
);
CREATE INDEX login_attempts_expires_at ON fss.login_attempts (expires_at);

CREATE TABLE fss.file_metadata (
    id bigint GENERATED ALWAYS AS IDENTITY (MAXVALUE 9007199254740991) PRIMARY KEY,
    owner_id bigint NOT NULL REFERENCES fss.users (id),
    batch_id uuid NOT NULL,
    original_file_name text NOT NULL CHECK (
        octet_length(original_file_name) BETWEEN 1 AND 255
        AND original_file_name NOT IN ('.', '..')
        AND strpos(original_file_name, '/') = 0
        AND strpos(original_file_name, chr(92)) = 0
        AND original_file_name !~ '[[:cntrl:]]'
    ),
    stored_file_name text NOT NULL UNIQUE CHECK (stored_file_name ~ '^[0-9a-f]{32}$'),
    ownership_token text NOT NULL CHECK (ownership_token ~ '^[0-9a-f]{32}$'),
    state text NOT NULL CHECK (state IN ('pending', 'ready', 'deleting')),
    disk_stage text NOT NULL CHECK (disk_stage IN ('reserved', 'owned', 'bytes_removed')),
    reserved_bytes bigint NOT NULL DEFAULT 0 CHECK (reserved_bytes BETWEEN 0 AND 9007199254740991),
    file_size bigint CHECK (file_size BETWEEN 0 AND 9007199254740991),
    mime_type text CHECK (mime_type IS NULL OR mime_type <> ''),
    upload_date timestamptz,
    sha256 bytea CHECK (octet_length(sha256) = 32),
    antivirus_status text CHECK (antivirus_status IN ('clean', 'not_scanned')),
    CHECK (id BETWEEN 1 AND 9007199254740991),
    CHECK (disk_stage <> 'bytes_removed' OR state = 'deleting'),
    CHECK (state <> 'ready' OR (
        disk_stage = 'owned' AND file_size IS NOT NULL AND mime_type IS NOT NULL
        AND upload_date IS NOT NULL AND sha256 IS NOT NULL AND antivirus_status IS NOT NULL
    ))
);
CREATE INDEX files_by_owner ON fss.file_metadata (owner_id, state, upload_date DESC, id DESC);
CREATE INDEX files_by_batch ON fss.file_metadata (batch_id);

CREATE TABLE fss.storage_identity (
    singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton),
    volume_id uuid NOT NULL
);

CREATE TABLE fss.audit_events (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    request_id text NOT NULL,
    user_id bigint REFERENCES fss.users (id),
    operation text NOT NULL,
    result text NOT NULL,
    file_id bigint,
    batch_id uuid,
    details jsonb NOT NULL DEFAULT '{}'
);
CREATE INDEX audit_by_batch ON fss.audit_events (batch_id) WHERE batch_id IS NOT NULL;
CREATE INDEX audit_by_request ON fss.audit_events (request_id);
CREATE INDEX audit_by_time ON fss.audit_events (created_at, id);

REVOKE ALL ON SCHEMA fss FROM PUBLIC;
GRANT USAGE ON SCHEMA fss TO fss_app, fss_operator;
GRANT SELECT ON fss.users TO fss_app;
GRANT UPDATE (lock_marker) ON fss.users TO fss_app;
GRANT SELECT, INSERT ON fss.sessions TO fss_app;
GRANT UPDATE (revoked_at, last_seen_at), DELETE ON fss.sessions TO fss_app;
GRANT SELECT, INSERT, UPDATE, DELETE ON fss.login_attempts, fss.file_metadata TO fss_app;
GRANT SELECT, INSERT ON fss.storage_identity TO fss_app;
GRANT SELECT, INSERT ON fss.audit_events TO fss_app;

GRANT SELECT (id, login, enabled, credential_version), INSERT (login, password_hash) ON fss.users TO fss_operator;
GRANT UPDATE (enabled, password_hash, credential_version) ON fss.users TO fss_operator;
GRANT SELECT (id, user_id, revoked_at), UPDATE (revoked_at) ON fss.sessions TO fss_operator;
GRANT INSERT ON fss.audit_events TO fss_operator;

-- +goose Down
DROP TABLE fss.audit_events, fss.storage_identity, fss.file_metadata, fss.login_attempts, fss.sessions, fss.users;
