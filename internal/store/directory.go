package store

import (
	"context"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
)

// RoomInfo is what the state of a joined room says about it.
type RoomInfo struct {
	Kind           string
	Name, Alias    string // empty means none
	Encrypted      bool
	MessageRequest bool
	MemberCount    int
}

// RoomUpsert is one write of UpsertRoom. A nil Info keeps what is stored, an empty Inviter too.
type RoomUpsert struct {
	RoomID     string
	Membership string
	Inviter    string
	Info       *RoomInfo
	// InviteName is the inviter's name for the room, from the invite's stripped state. It is stored only
	// for an invite, cleaned by CleanInviteName, in room_invites and never in rooms.name.
	InviteName string
	At         time.Time
}

// UpsertRoom inserts the room or updates it, and never lowers discovered_at.
func UpsertRoom(ctx context.Context, db DB, r RoomUpsert) error {
	var kind, name, alias *string
	var encrypted, request *bool
	var members *int
	if i := r.Info; i != nil {
		kind, name, alias = &i.Kind, nilIfEmpty(i.Name), nilIfEmpty(i.Alias)
		encrypted, request, members = &i.Encrypted, &i.MessageRequest, &i.MemberCount
	}
	_, err := db.Exec(ctx, `
		INSERT INTO rooms (room_id, membership, inviter, kind, name, alias, encrypted, message_request,
		                   member_count, discovered_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, COALESCE($7, false), COALESCE($8, false), COALESCE($9, 0), $10, $10)
		ON CONFLICT (room_id) DO UPDATE SET
			membership = EXCLUDED.membership,
			inviter = COALESCE(EXCLUDED.inviter, rooms.inviter),
			kind = COALESCE(EXCLUDED.kind, rooms.kind),
			name = CASE WHEN $11 THEN EXCLUDED.name ELSE rooms.name END,
			alias = CASE WHEN $11 THEN EXCLUDED.alias ELSE rooms.alias END,
			encrypted = COALESCE($7, rooms.encrypted),
			message_request = COALESCE($8, rooms.message_request),
			member_count = COALESCE($9, rooms.member_count),
			updated_at = EXCLUDED.updated_at`,
		r.RoomID, r.Membership, nilIfEmpty(r.Inviter), kind, name, alias, encrypted, request, members, r.At, r.Info != nil)
	if err != nil {
		return err
	}
	return setInviteName(ctx, db, r.RoomID, r.Membership, r.InviteName)
}

// setInviteName stores the cleaned name of an invite in room_invites, and deletes the row for a join,
// a leave and an invite without a usable name.
func setInviteName(ctx context.Context, db DB, roomID, membership, name string) error {
	if name = CleanInviteName(name); membership == "invite" && name != "" {
		_, err := db.Exec(ctx, "INSERT INTO room_invites (room_id, name) VALUES ($1, $2) ON CONFLICT (room_id) DO UPDATE SET name = EXCLUDED.name", roomID, name)
		return err
	}
	_, err := db.Exec(ctx, "DELETE FROM room_invites WHERE room_id = $1", roomID)
	return err
}

// InviteNames returns the cleaned names that inviters gave rooms the bot is invited to, by room id.
func InviteNames(ctx context.Context, db DB) (map[string]string, error) {
	rows, err := db.Query(ctx, "SELECT room_id, name FROM room_invites")
	if err != nil {
		return nil, err
	}
	var id, name string
	out := map[string]string{}
	_, err = pgx.ForEachRow(rows, []any{&id, &name}, func() error { out[id] = name; return nil })
	return out, err
}

func nilIfEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// SetMembership changes the bot's membership of a room.
func SetMembership(ctx context.Context, db DB, roomID, membership string, at time.Time) error {
	_, err := db.Exec(ctx, "UPDATE rooms SET membership = $1, updated_at = $2 WHERE room_id = $3", membership, at, roomID)
	if err != nil || membership == "invite" {
		return err
	}
	_, err = db.Exec(ctx, "DELETE FROM room_invites WHERE room_id = $1", roomID)
	return err
}

// TouchRoom sets the time of the room's newest event.
func TouchRoom(ctx context.Context, db DB, roomID string, at time.Time) error {
	_, err := db.Exec(ctx, "UPDATE rooms SET last_event_at = $1 WHERE room_id = $2", at, roomID)
	return err
}

// MemberState is a member as a room's state names it. An empty DisplayName means none.
type MemberState struct {
	DisplayName string
	Membership  string
}

// UpsertMembers writes the users and their membership of the room and recounts the joined
// members. facebookID gives the Facebook id of a bridged user, empty for everybody else.
func UpsertMembers(ctx context.Context, db DB, roomID string, members map[string]MemberState, facebookID func(string) string, at time.Time) error {
	ids := make([]string, 0, len(members))
	for id := range members {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		m := members[id]
		if _, err := db.Exec(ctx, `
			INSERT INTO users (user_id, display_name, facebook_id, first_seen_at, last_seen_at)
			VALUES ($1, $2, $3, $4, $4)
			ON CONFLICT (user_id) DO UPDATE SET
				display_name = COALESCE(EXCLUDED.display_name, users.display_name),
				facebook_id = COALESCE(EXCLUDED.facebook_id, users.facebook_id),
				last_seen_at = EXCLUDED.last_seen_at`,
			id, nilIfEmpty(m.DisplayName), nilIfEmpty(facebookID(id)), at); err != nil {
			return err
		}
		if _, err := db.Exec(ctx, `
			INSERT INTO room_members (room_id, user_id, membership, display_name, updated_at)
			VALUES ($1, $2, $3, $4, $5)
			ON CONFLICT (room_id, user_id) DO UPDATE SET
				membership = EXCLUDED.membership,
				display_name = EXCLUDED.display_name,
				updated_at = EXCLUDED.updated_at`,
			roomID, id, m.Membership, nilIfEmpty(m.DisplayName), at); err != nil {
			return err
		}
	}
	_, err := db.Exec(ctx, `
		UPDATE rooms SET updated_at = $2,
			member_count = (SELECT count(*) FROM room_members WHERE room_id = $1 AND membership = 'join')
		WHERE room_id = $1`, roomID, at)
	return err
}

// RoomByID returns one room; the error is pgx.ErrNoRows when there is none.
func RoomByID(ctx context.Context, db DB, roomID string) (Room, error) {
	return one[Room](ctx, db, "SELECT * FROM rooms WHERE room_id = $1", roomID)
}

// ListRooms returns every room, the one with the newest event first.
func ListRooms(ctx context.Context, db DB) ([]Room, error) {
	rows, err := db.Query(ctx, "SELECT * FROM rooms ORDER BY last_event_at DESC NULLS LAST, discovered_at DESC, room_id")
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByName[Room])
}

// RoomMemberView is a member of a room with the user's Facebook id.
type RoomMemberView struct {
	UserID      string
	DisplayName *string
	FacebookID  *string
	Membership  string
}

// RoomMembers returns every known member of the room, by user id.
func RoomMembers(ctx context.Context, db DB, roomID string) ([]RoomMemberView, error) {
	rows, err := db.Query(ctx, `
		SELECT m.user_id, COALESCE(m.display_name, u.display_name) AS display_name, u.facebook_id, m.membership
		FROM room_members m JOIN users u USING (user_id)
		WHERE m.room_id = $1 ORDER BY m.user_id`, roomID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByName[RoomMemberView])
}

// UserView is a user with the rooms the user is in.
type UserView struct {
	UserID      string
	DisplayName *string
	FacebookID  *string
	RoomIDs     []string
}

const userViewSelect = `
	SELECT u.user_id, u.display_name, u.facebook_id,
	       COALESCE((SELECT array_agg(m.room_id ORDER BY m.room_id) FROM room_members m
	                 WHERE m.user_id = u.user_id AND m.membership = 'join'), '{}') AS room_ids
	FROM users u `

// ListUsers returns users whose id, display name or Facebook id contains q (any case), by user id.
// An empty q matches everybody.
func ListUsers(ctx context.Context, db DB, q string, limit int) ([]UserView, error) {
	rows, err := db.Query(ctx, userViewSelect+`
		WHERE $1 = '' OR u.user_id ILIKE '%' || $1 || '%' ESCAPE '\' OR u.display_name ILIKE '%' || $1 || '%' ESCAPE '\'
		      OR u.facebook_id ILIKE '%' || $1 || '%' ESCAPE '\'
		ORDER BY u.user_id LIMIT $2`, escapeLike(q), limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByName[UserView])
}

// FindUsersByName returns the users whose display name equals name in any case, except those in
// exclude, by user id.
func FindUsersByName(ctx context.Context, db DB, name string, exclude []string) ([]UserView, error) {
	if exclude == nil {
		exclude = []string{}
	}
	rows, err := db.Query(ctx, userViewSelect+`
		WHERE lower(u.display_name) = lower($1) AND NOT (u.user_id = ANY($2))
		ORDER BY u.user_id`, name, exclude)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByName[UserView])
}

func escapeLike(q string) string {
	r := []rune(q)
	out := make([]rune, 0, len(r))
	for _, c := range r {
		if c == '\\' || c == '%' || c == '_' {
			out = append(out, '\\')
		}
		out = append(out, c)
	}
	return string(out)
}

// maxInviteName is the longest invite name that is stored, in characters.
const maxInviteName = 100

// CleanInviteName makes the name that an inviter chose fit to store and to show: invalid UTF-8, NUL,
// control and bidirectional formatting characters are dropped, white space is collapsed, and the
// result is cut to maxInviteName characters. Empty means no name.
func CleanInviteName(s string) string {
	s = strings.ToValidUTF8(s, "")
	var b strings.Builder
	for _, r := range s {
		switch {
		case unicode.IsSpace(r):
			b.WriteByte(' ')
		case unicode.IsControl(r), unicode.Is(unicode.Cf, r), r == utf8.RuneError: // RuneError: the sync already turned NUL and bad bytes into it
		default:
			b.WriteRune(r)
		}
	}
	out := []rune(strings.Join(strings.Fields(b.String()), " "))
	if len(out) > maxInviteName {
		out = out[:maxInviteName]
	}
	return strings.TrimSpace(string(out))
}
