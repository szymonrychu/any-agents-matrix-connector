-- +goose Up
-- The name that an inviter gave a room the bot is invited to. It is the inviter's claim, so it stays
-- out of rooms.name: only the page reads it, and the sync clears it on join and on leave.
ALTER TABLE rooms ADD COLUMN invite_name text NULL;

-- +goose Down
ALTER TABLE rooms DROP COLUMN invite_name;
