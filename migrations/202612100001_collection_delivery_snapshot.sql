-- +goose Up
ALTER TABLE collection_job_sources ADD COLUMN delivery_snapshot JSONB;

-- +goose Down
ALTER TABLE collection_job_sources DROP COLUMN delivery_snapshot;
