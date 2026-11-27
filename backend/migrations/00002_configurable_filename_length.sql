-- +goose Up
ALTER TABLE fss.file_metadata
    DROP CONSTRAINT file_metadata_original_file_name_check,
    ADD CONSTRAINT file_metadata_original_file_name_check CHECK (
        octet_length(original_file_name) BETWEEN 1 AND 1024
        AND original_file_name NOT IN ('.', '..')
        AND strpos(original_file_name, '/') = 0
        AND strpos(original_file_name, chr(92)) = 0
        AND original_file_name !~ '[[:cntrl:]]'
    );

-- +goose Down
ALTER TABLE fss.file_metadata
    DROP CONSTRAINT file_metadata_original_file_name_check,
    ADD CONSTRAINT file_metadata_original_file_name_check CHECK (
        octet_length(original_file_name) BETWEEN 1 AND 255
        AND original_file_name NOT IN ('.', '..')
        AND strpos(original_file_name, '/') = 0
        AND strpos(original_file_name, chr(92)) = 0
        AND original_file_name !~ '[[:cntrl:]]'
    );
