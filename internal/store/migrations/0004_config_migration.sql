-- +goose Up
-- The mark of the one-time move of the configuration into the cluster objects: one row, when it
-- was done and by which version. A run of the move that finds the mark ends at once. A new table,
-- so the tables that the previous release reads with SELECT * stay as they were.
CREATE TABLE config_migration (
    id          smallint PRIMARY KEY CHECK (id = 1),
    migrated_at timestamptz NOT NULL DEFAULT now(),
    version     text NOT NULL
);
COMMENT ON TABLE config_migration IS 'writer: config migrate and config export-to-database';

-- +goose Down
DROP TABLE config_migration;
