
-- +migrate Up
ALTER TABLE watches ADD COLUMN exclude_files_regex TEXT NOT NULL DEFAULT '';

CREATE TABLE watch_file_rejects (
    watch_id     TEXT NOT NULL,
    source       TEXT NOT NULL,
    external_id  TEXT NOT NULL,
    title        TEXT NOT NULL,
    pattern      TEXT NOT NULL,
    matched_path TEXT NOT NULL,
    rejected_at  TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (watch_id, source, external_id)
);

-- +migrate Down
DROP TABLE watch_file_rejects;
ALTER TABLE watches DROP COLUMN exclude_files_regex;
