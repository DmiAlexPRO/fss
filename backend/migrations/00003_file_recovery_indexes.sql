-- +goose Up
CREATE INDEX file_metadata_pending_batches_idx
    ON fss.file_metadata (batch_id, owner_id) WHERE state = 'pending';
CREATE INDEX file_metadata_deleting_ids_idx
    ON fss.file_metadata (id) WHERE state = 'deleting';

-- +goose Down
DROP INDEX fss.file_metadata_deleting_ids_idx;
DROP INDEX fss.file_metadata_pending_batches_idx;
