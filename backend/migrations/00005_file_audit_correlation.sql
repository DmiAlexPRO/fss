-- +goose Up
ALTER TABLE fss.file_metadata ADD COLUMN operation_request_id text;

UPDATE fss.file_metadata AS file SET operation_request_id = original.request_id
FROM (
    SELECT DISTINCT ON (file_id) file_id, user_id, request_id FROM fss.audit_events
    WHERE operation = 'delete' AND result = 'hidden' ORDER BY file_id, id DESC
) AS original
WHERE file.state = 'deleting' AND file.id = original.file_id AND file.owner_id = original.user_id;

CREATE UNIQUE INDEX audit_file_cleanup_once ON fss.audit_events (file_id, result, (details->>'stage'))
    WHERE operation = 'file_cleanup';

-- +goose Down
DROP INDEX fss.audit_file_cleanup_once;
ALTER TABLE fss.file_metadata DROP COLUMN operation_request_id;
