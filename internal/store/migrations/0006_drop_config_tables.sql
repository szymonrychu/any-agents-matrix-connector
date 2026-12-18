-- +goose Up
-- The configuration lives in the cluster objects since 0.2.0. The four tables are dropped, but only
-- when nothing is lost: a table that holds settings needs the mark of config_migration, which the
-- move of 0.2.0 sets. Whoever comes from 0.1.2 installs 0.2.0 first. settings always has its default
-- row, so it counts as empty without an agent and a preamble.
-- +goose StatementBegin
DO $$
DECLARE
    marked boolean;
    holds  boolean;
BEGIN
    SELECT EXISTS (SELECT 1 FROM config_migration) INTO marked;
    IF NOT marked THEN
        SELECT EXISTS (SELECT 1 FROM access_rules) OR EXISTS (SELECT 1 FROM room_settings)
            OR EXISTS (SELECT 1 FROM agent_permissions)
            OR EXISTS (SELECT 1 FROM settings WHERE default_agent IS NOT NULL OR preamble IS NOT NULL)
        INTO holds;
        IF holds THEN
            RAISE EXCEPTION 'the old configuration tables still hold settings and were never moved into the cluster objects: install 0.2.0 first, let it move them, then install this version';
        END IF;
    END IF;
END
$$;
-- +goose StatementEnd
DROP TABLE access_rules, room_settings, settings, agent_permissions;

-- +goose Down
-- Not reversible: the way back is the pg_dump backup taken before the upgrade.
SELECT 1;
