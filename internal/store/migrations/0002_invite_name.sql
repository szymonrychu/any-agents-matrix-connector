-- +goose Up
-- The name that an inviter gave a room the bot is invited to. It is the inviter's claim, so it stays
-- out of rooms.name, and it lives in a table of its own: the release before this one reads rooms with
-- SELECT * into a struct, so a column added to rooms would break it after a rollback. Only the page
-- reads it; the sync writes it for an invite and deletes it on join and on leave.
CREATE TABLE room_invites (
    room_id text PRIMARY KEY REFERENCES rooms (room_id) ON DELETE CASCADE,
    name    text NOT NULL
);
COMMENT ON TABLE room_invites IS 'writer: matrix sync';

-- +goose Down
DROP TABLE room_invites;
