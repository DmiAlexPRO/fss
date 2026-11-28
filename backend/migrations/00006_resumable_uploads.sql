-- +goose Up
ALTER TABLE fss.file_metadata
    ADD COLUMN received_bytes bigint CHECK (received_bytes BETWEEN 0 AND 9007199254740991),
    ADD COLUMN hash_state bytea CHECK (octet_length(hash_state) BETWEEN 1 AND 512),
    ADD COLUMN client_fingerprint text CHECK (client_fingerprint ~ '^[0-9a-f]{64}$'),
    ADD COLUMN upload_expires_at timestamptz,
    ADD CHECK (received_bytes IS NULL OR received_bytes <= file_size),
    ADD CHECK (state <> 'pending' OR received_bytes IS NULL OR (
        file_size IS NOT NULL AND hash_state IS NOT NULL
        AND client_fingerprint IS NOT NULL AND upload_expires_at IS NOT NULL
    ));

CREATE INDEX file_metadata_resumable_idx
    ON fss.file_metadata (owner_id, id) WHERE state = 'pending';
CREATE INDEX file_metadata_upload_expiry_idx
    ON fss.file_metadata (upload_expires_at) WHERE state = 'pending';

-- +goose Down
DROP INDEX fss.file_metadata_upload_expiry_idx;
DROP INDEX fss.file_metadata_resumable_idx;
ALTER TABLE fss.file_metadata
    DROP COLUMN upload_expires_at,
    DROP COLUMN client_fingerprint,
    DROP COLUMN hash_state,
    DROP COLUMN received_bytes;
