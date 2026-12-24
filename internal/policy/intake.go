package policy

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/config"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/settings"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/store"
)

// The reasons of an ignored message that no rule gives, and the refusal of an agent send.
const (
	ReasonPaused       = "paused"
	ReasonNotMentioned = "not_mentioned"
	ReasonQueueFull    = "queue_full"
	// ReasonRoomPaused refuses an agent send into a paused room that has no open run.
	ReasonRoomPaused = "room_paused"
	// ReasonRoomUnknown refuses a send into a room that is not stored.
	ReasonRoomUnknown = "room_not_allowed"
	// ReasonError is the refusal that comes with an error: access is never granted on one.
	ReasonError = "policy_error"
)

// StoresBody tells whether a message with this reason keeps its text and raw event: one that
// was accepted, one that no rule allows yet (the owner sees it as waiting) and one that was only
// not answered (not mentioned, queue full, paused). A message of a denied sender, of a refused
// room, of an unsupported kind or of an error keeps nothing.
func StoresBody(reason string) bool {
	switch reason {
	case "", NotAllowed, ReasonPaused, ReasonNotMentioned, ReasonQueueFull:
		return true
	}
	return false
}

// Intake decides about incoming messages and invites, and about sends of agents. It fits
// contract.Intake and contract.SendPolicy. It keeps no configuration but the own and bridge ids:
// the caller of each decision passes the snapshot of the rest.
type Intake struct {
	id  config.Identity
	now func() time.Time
}

var (
	_ contract.Intake     = (*Intake)(nil)
	_ contract.SendPolicy = (*Intake)(nil)
)

// NewIntake returns an Intake that tells the own and bridge ids from people by id.
func NewIntake(id config.Identity) *Intake { return &Intake{id: id, now: time.Now} }

func (i *Intake) subject(room store.Room, sender, senderName string) Subject {
	return subjectOf(i.id, room, sender, senderName)
}

func subjectOf(id config.Identity, room store.Room, sender, senderName string) Subject {
	s := Subject{RoomID: room.RoomID, RoomKind: deref(room.Kind), RoomAlias: deref(room.Alias), Encrypted: room.Encrypted}
	if sender != "" {
		s.SenderID, s.SenderName, s.SenderFacebookID = sender, senderName, id.FacebookID(sender)
	}
	return s
}

// Access decides by the access rules of the snapshot whether a message of sender gets into the
// room: the room, the sender with the display name stored in users now, the rules and the default
// policy. The sync decides with it when a message comes, and the turn engine again when it takes
// the message.
func Access(ctx context.Context, db store.DB, snap *settings.Snapshot, id config.Identity, room store.Room, sender string) (Decision, error) {
	var name string
	err := db.QueryRow(ctx, "SELECT COALESCE(display_name, '') FROM users WHERE user_id = $1", sender).Scan(&name)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return Decision{}, err
	}
	return Evaluate(subjectOf(id, room, sender, name), RulesOf(snap), snap.Connector().DefaultPolicy), nil
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func ruleID(id int64) *int64 {
	if id == 0 {
		return nil
	}
	return &id
}

func ignored(reason string, id int64, mentioned bool) contract.Verdict {
	return contract.Verdict{Status: "ignored", Reason: reason, RuleID: ruleID(id), Mentioned: mentioned}
}

// Decide judges a message of a person. In order: the access rules of the room and the sender,
// a paused room, the trigger of the room (a message that does not mention the bot in a room
// that wants a mention, except media that follows a mention of the same sender within the media
// window), and the limit of waiting messages. An accepted mention also takes in the sender's
// media of the window before it. On an error the verdict is ignored and nobody gets in.
func (i *Intake) Decide(ctx context.Context, tx pgx.Tx, snap *settings.Snapshot, room store.Room, m contract.Message) (contract.Verdict, error) {
	fail := func(err error) (contract.Verdict, error) { return ignored(ReasonError, 0, false), err }
	roomSettings := snap.Room(room.RoomID)
	d, err := Access(ctx, tx, snap, i.id, room, m.Sender)
	if err != nil {
		return fail(err)
	}
	mentioned := MentionsSelf(m, i.id.SelfIDs(), roomSettings.AgentAliases)

	switch {
	case !d.Allowed:
		return ignored(d.Reason, d.RuleID, mentioned), nil
	case roomSettings.Paused:
		return ignored(ReasonPaused, d.RuleID, mentioned), nil
	}
	return i.afterAccess(ctx, tx, snap, room, m, d.RuleID, mentioned)
}

// afterAccess is the part of Decide for a sender that the rules let in.
func (i *Intake) afterAccess(ctx context.Context, tx pgx.Tx, snap *settings.Snapshot, room store.Room, m contract.Message, rule int64, mentioned bool) (contract.Verdict, error) {
	fail := func(err error) (contract.Verdict, error) { return ignored(ReasonError, 0, false), err }
	at := m.At
	if at.IsZero() {
		at = i.now()
	}
	limits := snap.Limits().Turns
	roomTrigger, groupTrigger := snap.TriggerInput(room.RoomID)
	needsMention := EffectiveTrigger(deref(room.Kind), room.MemberCount, roomTrigger, groupTrigger) == "mention"
	if needsMention && !mentioned {
		joins := false
		if m.Media != nil {
			var err error
			if joins, err = i.recentMention(ctx, tx, limits.MediaMentionWindow, room.RoomID, m.Sender, at); err != nil {
				return fail(err)
			}
		}
		if !joins {
			return ignored(ReasonNotMentioned, rule, mentioned), nil
		}
	}
	waiting, err := countNew(ctx, tx, room.RoomID)
	if err != nil {
		return fail(err)
	}
	if waiting >= limits.MaxQueuedPerRoom {
		return ignored(ReasonQueueFull, rule, mentioned), nil
	}
	if needsMention && mentioned {
		// The mention itself will take one place, so the media may take what is left after it.
		if _, err := i.promoteMedia(ctx, tx, limits.MediaMentionWindow, room.RoomID, m.Sender, at, limits.MaxQueuedPerRoom-waiting-1); err != nil {
			return fail(err)
		}
	}
	return contract.Verdict{Status: "new", RuleID: ruleID(rule), Mentioned: mentioned}, nil
}

const eventAt = "COALESCE(origin_ts, received_at)"

func countNew(ctx context.Context, db store.DB, roomID string) (int, error) {
	var n int
	err := db.QueryRow(ctx, "SELECT count(*) FROM inbound WHERE room_id = $1 AND status = 'new'", roomID).Scan(&n)
	return n, err
}

// recentMention tells whether the sender has an accepted mention in the room within the media
// window before at.
func (i *Intake) recentMention(ctx context.Context, db store.DB, window time.Duration, roomID, sender string, at time.Time) (bool, error) {
	var found bool
	err := db.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM inbound
			WHERE room_id = $1 AND sender = $2 AND mentioned AND status <> 'ignored'
			AND `+eventAt+` BETWEEN $3 AND $4)`,
		roomID, sender, at.Add(-window), at).Scan(&found)
	return found, err
}

// promoteMedia accepts the sender's media that was ignored as not mentioned within the media
// window around an accepted mention at at: the newest first, at most limit of them. Only rows
// that are still ignored as not_mentioned move.
func (i *Intake) promoteMedia(ctx context.Context, db store.DB, window time.Duration, roomID, sender string, at time.Time, limit int) (int64, error) {
	if limit <= 0 {
		return 0, nil
	}
	tag, err := db.Exec(ctx, `
		UPDATE inbound SET status = 'new', reason = NULL
		WHERE id IN (
			SELECT id FROM inbound
			WHERE room_id = $1 AND sender = $2 AND status = 'ignored' AND reason = 'not_mentioned'
			AND media_kind IS NOT NULL AND `+eventAt+` BETWEEN $3 AND $4
			ORDER BY `+eventAt+` DESC, id DESC LIMIT $5)
		AND status = 'ignored' AND reason = 'not_mentioned'`,
		roomID, sender, at.Add(-window), at.Add(window), limit)
	return tag.RowsAffected(), err
}

// RulesOf returns the access rules of the snapshot as policy rules, in the order of their numbers.
func RulesOf(snap *settings.Snapshot) []Rule {
	rows := snap.Rules()
	out := make([]Rule, len(rows))
	for n, r := range rows {
		out[n] = Rule{ID: r.ID, List: r.List, Kind: r.Kind, Value: r.Value}
	}
	return out
}

// MayJoin tells whether the bot joins a room it is invited to: only a room with an allow rule
// for its id and no deny rule for its id or alias. Rooms the bot opened itself and the bridge's
// management room are not decided here.
func (i *Intake) MayJoin(_ context.Context, _ store.DB, snap *settings.Snapshot, room store.Room) (bool, error) {
	rules := RulesOf(snap)
	s := i.subject(room, "", "")
	if _, denied := first(rules, listDeny, roomKinds, s); denied {
		return false, nil
	}
	for _, r := range rules {
		if r.List == listAllow && r.Kind == "room" && r.Value == room.RoomID {
			return true, nil
		}
	}
	return false, nil
}

// AgentMaySend tells why an agent may not post to the room, empty when it may. The people in
// the room count, not the bot and not the bridge: a room is refused when a rule denies the room
// or one of them, and allowed by a room rule or by one of them being allowed. A paused room is
// refused unless a run of the room is open, so the answer of a running turn still arrives. An
// unknown room and every error refuse.
func (i *Intake) AgentMaySend(ctx context.Context, db store.DB, snap *settings.Snapshot, roomID string) (string, error) {
	refused := func(err error) (string, error) { return ReasonError, err }
	room, err := roomFor(ctx, db, roomID)
	if err != nil {
		return refused(err)
	}
	if room == nil {
		return ReasonRoomUnknown, nil
	}
	rules := RulesOf(snap)
	rows, err := db.Query(ctx, `
		SELECT m.user_id, COALESCE(m.display_name, u.display_name, '')
		FROM room_members m LEFT JOIN users u USING (user_id)
		WHERE m.room_id = $1 AND m.membership = 'join'`, roomID)
	if err != nil {
		return refused(err)
	}
	type person struct{ id, name string }
	people, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (person, error) {
		var p person
		return p, r.Scan(&p.id, &p.name)
	})
	if err != nil {
		return refused(err)
	}
	var members []Subject
	for _, p := range people {
		if !i.isOwnOrBridge(p.id) {
			members = append(members, i.subject(*room, p.id, p.name))
		}
	}
	if d := EvaluateAgentRoom(i.subject(*room, "", ""), members, rules, snap.Connector().DefaultPolicy); !d.Allowed {
		return d.Reason, nil
	}
	if snap.Room(roomID).Paused {
		run, err := store.OpenRun(ctx, db, roomID)
		if err != nil {
			return refused(err)
		}
		if run == nil {
			return ReasonRoomPaused, nil
		}
	}
	return "", nil
}

func (i *Intake) isOwnOrBridge(userID string) bool {
	return containsString(i.id.SelfIDs(), userID) || containsString(i.id.BridgeBots, userID)
}

func roomFor(ctx context.Context, db store.DB, roomID string) (*store.Room, error) {
	rows, err := db.Query(ctx, "SELECT * FROM rooms WHERE room_id = $1", roomID)
	if err != nil {
		return nil, err
	}
	r, err := pgx.CollectExactlyOneRow(rows, pgx.RowToStructByName[store.Room])
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &r, nil
}
