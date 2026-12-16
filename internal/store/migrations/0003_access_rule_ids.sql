-- +goose Up
-- The number of an access rule on the page and in the message history, given once to the object
-- (the uid of a MatrixAccessRule) that holds the rule. A rule that is deleted and created again is
-- a new object and gets a new number. New numbers start above every number that access_rules ever
-- gave, read from its sequence and not from max(id): a deleted rule leaves a gap that is never reused.
CREATE TABLE access_rule_ids (
    id         bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    object_uid text NOT NULL UNIQUE,
    created_at timestamptz NOT NULL DEFAULT now()
);
COMMENT ON TABLE access_rule_ids IS 'writer: settings from the cluster objects';
-- +goose StatementBegin
DO $$
DECLARE
    seq record;
BEGIN
    EXECUTE format('SELECT last_value, is_called FROM %s', pg_get_serial_sequence('access_rules', 'id')) INTO seq;
    PERFORM setval(pg_get_serial_sequence('access_rule_ids', 'id'), seq.last_value, seq.is_called);
END
$$;
-- +goose StatementEnd

-- +goose Down
DROP TABLE access_rule_ids;
