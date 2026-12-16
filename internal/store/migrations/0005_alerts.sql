-- +goose Up
-- One row per alert that any-agents posted into the owner's room over the API. The words go out as
-- a row of outbound with kind notice, which the outbox sends like any other notice; this table links
-- the row to the idempotency key of the call, so that the same key never posts a second message,
-- and tells the history of the room that the row is an alert. The release before this one never
-- reads the table, so a rollback is safe. The row goes with its outbound row when the retention
-- deletes that, which is also how long a key is remembered.
CREATE TABLE alerts (
    id          bigserial PRIMARY KEY,
    idem_key    text NOT NULL UNIQUE CHECK (idem_key ~ '^[A-Za-z0-9._:-]{8,128}$'),
    body_digest text NOT NULL,
    link        text NOT NULL CHECK (char_length(link) <= 500),
    outbound_id bigint NULL UNIQUE REFERENCES outbound (id) ON DELETE CASCADE,
    created_at  timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX alerts_created_idx ON alerts (created_at);
COMMENT ON TABLE alerts IS 'writer: api';

-- +goose Down
DROP TABLE alerts;
