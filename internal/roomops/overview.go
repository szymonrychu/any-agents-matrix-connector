package roomops

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/policy"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/settings"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/store"
)

// What the page, and the status of the cluster objects, say about chats that wait for the owner.
// They call these functions, so they cannot disagree.

// Waiting is somebody whose messages were ignored because no rule lets them in, and still no rule
// does.
type Waiting struct {
	UserID, Name string
	Messages     int
	Last         time.Time
}

// RoomSubject is the chat as the access rules see it.
func RoomSubject(r store.Room) policy.Subject {
	var alias, kind string
	if r.Alias != nil {
		alias = *r.Alias
	}
	if r.Kind != nil {
		kind = *r.Kind
	}
	return policy.Subject{RoomID: r.RoomID, RoomAlias: alias, RoomKind: kind, Encrypted: r.Encrypted}
}

// PersonSubject is a person in a chat as the access rules see them.
func PersonSubject(room store.Room, userID, name string, facebookID func(string) string) policy.Subject {
	sub := RoomSubject(room)
	sub.SenderID, sub.SenderName, sub.SenderFacebookID = userID, name, facebookID(userID)
	return sub
}

// WaitingByRoom reads the people that wait, by room. Somebody that a rule has let in or blocked
// since is not waiting any more.
func WaitingByRoom(ctx context.Context, db store.DB, snap *settings.Snapshot, rooms []store.Room, facebookID func(string) string) (map[string][]Waiting, error) {
	rules, def := policy.RulesOf(snap), snap.Connector().DefaultPolicy
	rows, err := db.Query(ctx, `
		SELECT room_id, sender, COALESCE(max(sender_name), ''), count(*), max(received_at)
		FROM inbound WHERE status = 'ignored' AND reason = $1 AND NOT redacted
		GROUP BY room_id, sender ORDER BY max(received_at) DESC LIMIT 2000`, policy.NotAllowed)
	if err != nil {
		return nil, err
	}
	type rec struct {
		room string
		w    Waiting
	}
	recs, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (rec, error) {
		var r rec
		err := row.Scan(&r.room, &r.w.UserID, &r.w.Name, &r.w.Messages, &r.w.Last)
		return r, err
	})
	if err != nil {
		return nil, err
	}
	byID := make(map[string]store.Room, len(rooms))
	for _, r := range rooms {
		byID[r.RoomID] = r
	}
	out := map[string][]Waiting{}
	for _, r := range recs {
		room, ok := byID[r.room]
		if !ok {
			continue
		}
		if d := policy.Evaluate(PersonSubject(room, r.w.UserID, r.w.Name, facebookID), rules, def); d.Allowed || d.Reason != policy.NotAllowed {
			continue
		}
		out[r.room] = append(out[r.room], r.w)
	}
	return out, nil
}

// NeedsYou says whether a chat waits for the owner: people no rule lets in, an invite, or a
// message request that the rules do not allow.
func NeedsYou(room store.Room, allowed bool, waiting int) bool {
	return waiting > 0 || room.Membership == "invite" || (room.MessageRequest && !allowed)
}

// OpenRequests counts the room requests of agents that wait for a decision.
func OpenRequests(ctx context.Context, db store.DB) (int, error) {
	n := 0
	for _, status := range []string{store.RequestPending, store.RequestCandidates} {
		open, err := store.RoomRequests(ctx, db, status)
		if err != nil {
			return 0, err
		}
		n += len(open)
	}
	return n, nil
}
