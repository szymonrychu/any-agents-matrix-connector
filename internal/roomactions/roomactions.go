// Package roomactions holds the four decisions that open or close a chat to agents: allow a chat,
// block it, approve a request of an agent and reject it. The page and the JSON API both call
// them, so the two cannot decide differently. The callers check who asks and what they were
// shown; nothing here knows a login.
package roomactions

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/config"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/policy"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/roomops"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/roomreq"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/settings"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/store"
)

// The refusals of the four decisions. Anything else is a failure of the database or of the
// settings store; the caller tells ErrManagedElsewhere and ErrUnavailable of the settings apart.
var (
	// ErrNever: the chat is encrypted or a system chat; no rule makes it answered.
	ErrNever = errors.New("roomactions: this chat is never answered")
	// ErrBadRule: the id of the chat cannot be the value of a rule.
	ErrBadRule = errors.New("roomactions: the chat id is not a valid rule value")
	// ErrGone: no such request.
	ErrGone = errors.New("roomactions: no such request")
	// ErrDecided: the request does not wait for a decision any more.
	ErrDecided = errors.New("roomactions: the request was decided already")
	// ErrChanged: the request, or the pick, is not what the person was shown.
	ErrChanged = errors.New("roomactions: the request is not what was shown")
)

// Env is what the decisions work with. Identity says who the bot is and how a bridged person is
// told, which the decision whether a chat stays shut needs.
type Env struct {
	Pool     *pgxpool.Pool
	Settings settings.Store
	Identity config.Identity
}

// RoomSubject is the chat as the policy sees it.
func RoomSubject(r store.Room) policy.Subject { return roomops.RoomSubject(r) }

// PersonSubject is a person in the chat as the policy sees them.
func (e Env) PersonSubject(room store.Room, userID, name string) policy.Subject {
	return roomops.PersonSubject(room, userID, name, e.Identity.FacebookID)
}

// Never tells whether the chat is one that is never answered whatever a rule says.
func Never(room store.Room) bool {
	d := policy.Evaluate(RoomSubject(room), nil, "deny")
	return d.Reason == policy.RoomEncrypted || d.Reason == policy.RoomInfrastructure
}

// AllowResult says what an allow did.
type AllowResult int

// The results of Allow.
const (
	// NoAgent: neither the call, the chat nor the connector names an agent; nothing was written.
	NoAgent AllowResult = iota + 1
	// StillBlocked: the rule is stored, but a deny rule or the kind of chat keeps it shut.
	StillBlocked
	// Allowed: the chat is open.
	Allowed
	// AllowedAccepting: the chat is open, and the invite or message request is being accepted.
	AllowedAccepting
)

// AllowOpts is what an allow may set. Agent and Trigger are checked by the caller; empty keeps
// what the chat has. Note is the note of the allow rule.
type AllowOpts struct{ Agent, Trigger, Note string }

// Allow opens a chat in the order that keeps it shut until everything it needs is in place and
// that each step can be repeated after a crash: the settings of the chat first (its agent and
// trigger), the allow rule last, because only the rule opens the chat, and the request to accept
// the invite or message request once both are stored. Nothing is written for a chat that would
// have no agent. A second call changes nothing.
func (e Env) Allow(ctx context.Context, room store.Room, o AllowOpts) (AllowResult, error) {
	if Never(room) {
		return 0, ErrNever
	}
	rule, err := policy.ValidateRule("allow", "room", room.RoomID)
	if err != nil {
		return 0, ErrBadRule
	}
	snap, err := e.Settings.Current(ctx)
	if err != nil {
		return 0, err
	}
	if _, ok := snap.EffectiveAgentWith(room.RoomID, o.Agent); !ok {
		return NoAgent, nil
	}
	var patch store.RoomSettingsPatch
	if o.Agent != "" {
		patch.Agent = store.Put(o.Agent)
	}
	if o.Trigger != "" {
		patch.Trigger = store.Put(o.Trigger)
	}
	if patch.Agent.Set || patch.Trigger.Set {
		if err := e.Settings.PatchRoom(ctx, room.RoomID, patch, nil); err != nil {
			return 0, err
		}
	}
	note := o.Note
	if _, err := e.Settings.AddRule(ctx, store.AccessRule{List: rule.List, Kind: rule.Kind, Value: rule.Value, Note: &note}); err != nil && !errors.Is(err, settings.ErrRuleExists) {
		return 0, err
	}
	fresh, err := e.Settings.Current(ctx) // with the rule that was just stored
	if err != nil {
		return 0, err
	}
	blocked, err := e.stillBlocked(ctx, room, fresh)
	if err != nil {
		return 0, err
	}
	if blocked {
		return StillBlocked, nil
	}
	if !room.MessageRequest && room.Membership != "invite" {
		return Allowed, nil
	}
	err = store.InTx(ctx, e.Pool, func(tx pgx.Tx) error {
		if err := store.LockRoom(ctx, tx, room.RoomID); err != nil {
			return err
		}
		_, open, err := store.OpenAcceptRequest(ctx, tx, room.RoomID)
		if err != nil || open {
			return err
		}
		_, err = store.AddRoomRequest(ctx, tx, store.NewRoomRequest{Action: "accept", Status: store.RequestConfirmed, RoomID: room.RoomID})
		return err
	})
	if err != nil {
		return 0, err
	}
	return AllowedAccepting, nil
}

// stillBlocked tells whether the chat stays shut after the rules: the chat itself or any person
// in it is blocked by a rule, or nobody is let in. Nothing is accepted for a chat that stays shut.
func (e Env) stillBlocked(ctx context.Context, room store.Room, snap *settings.Snapshot) (bool, error) {
	members, err := store.RoomMembers(ctx, e.Pool, room.RoomID)
	if err != nil {
		return false, err
	}
	own := append(e.Identity.SelfIDs(), e.Identity.BridgeBots...)
	var subjects []policy.Subject
	for _, m := range members {
		if m.Membership == "join" && !slices.Contains(own, m.UserID) {
			subjects = append(subjects, e.PersonSubject(room, m.UserID, deref(m.DisplayName)))
		}
	}
	return !policy.EvaluateAgentRoom(RoomSubject(room), subjects, policy.RulesOf(snap), snap.Connector().DefaultPolicy).Allowed, nil
}

// Block adds the deny rule of the chat with the note. A second call changes nothing.
func (e Env) Block(ctx context.Context, room store.Room, note string) error {
	if Never(room) {
		return ErrNever
	}
	rule, err := policy.ValidateRule("deny", "room", room.RoomID)
	if err != nil {
		return ErrBadRule
	}
	if _, err := e.Settings.AddRule(ctx, store.AccessRule{List: rule.List, Kind: rule.Kind, Value: rule.Value, Note: &note}); err != nil && !errors.Is(err, settings.ErrRuleExists) {
		return err
	}
	return nil
}

// Decision is one decision on a request. Seen is the token of RequestToken that the person was
// shown; Pick is the candidate they chose (its Value), needed in the state candidates; By is
// recorded as the one who decided.
type Decision struct {
	ID      int64
	Approve bool
	Seen    string
	Pick    string
	By      string
}

// Decide approves or rejects a request that waits for it. The request must still look as the
// person saw it. A candidate is picked by its Facebook or Matrix id, never by position.
func (e Env) Decide(ctx context.Context, d Decision) (store.RoomRequest, error) {
	row, err := store.RoomRequestByID(ctx, e.Pool, d.ID)
	switch {
	case err != nil:
		return store.RoomRequest{}, err
	case row == nil:
		return store.RoomRequest{}, ErrGone
	case row.Status != store.RequestPending && row.Status != store.RequestCandidates:
		return *row, ErrDecided
	case d.Seen != RequestToken(*row):
		return *row, ErrChanged
	}
	var pick *int
	if d.Approve && row.Status == store.RequestCandidates {
		i := slices.IndexFunc(ParseCandidates(row.Candidates), func(c Candidate) bool { return d.Pick != "" && c.Value() == d.Pick })
		if i < 0 {
			return *row, ErrChanged
		}
		pick = &i
	}
	switch err := roomreq.Decide(ctx, e.Pool, d.ID, d.Approve, pick, d.By); {
	case errors.Is(err, roomreq.ErrNotWaiting):
		return *row, ErrDecided
	case errors.Is(err, roomreq.ErrNotFound):
		return store.RoomRequest{}, ErrGone
	case errors.Is(err, roomreq.ErrBadCandidate):
		return *row, ErrChanged
	case err != nil:
		return *row, err
	}
	return *row, nil
}

// Candidate is a person the bridge found for a name, as the worker stored it.
type Candidate struct {
	UserID      *string `json:"user_id"`
	DisplayName string  `json:"display_name"`
	FacebookID  *string `json:"facebook_id"`
}

// Value is what a form carries for the person: the Facebook id when there is one, else the
// Matrix id, in the order roomreq.Decide uses to pick the person.
func (c Candidate) Value() string {
	if id := deref(c.FacebookID); id != "" {
		return id
	}
	return deref(c.UserID)
}

// ParseCandidates reads the candidates of a request; unreadable ones are none.
func ParseCandidates(raw json.RawMessage) []Candidate {
	var cands []Candidate
	if json.Unmarshal(raw, &cands) != nil {
		return nil
	}
	return cands
}

// RequestToken says what a person was shown of a request. A decision carries it, and a request
// that looks different by then is not decided.
func RequestToken(r store.RoomRequest) string {
	return Hash(r.Status, r.Action, deref(r.TargetKind), deref(r.Target), deref(r.DisplayName), deref(r.RoomID), deref(r.Agent), string(r.Candidates))
}

// Hash is a short fingerprint of what a form showed.
func Hash(parts ...string) string {
	h := sha256.New()
	for _, part := range parts {
		_, _ = fmt.Fprintf(h, "%d:%s|", len(part), part)
	}
	return hex.EncodeToString(h.Sum(nil))[:24]
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// Waiting is somebody whose messages were ignored because no rule lets them in, and still no rule does.
type Waiting = roomops.Waiting

// Waiting reads the people that wait, by room; the page, the status and the API share the query.
func (e Env) Waiting(ctx context.Context, snap *settings.Snapshot, rooms []store.Room) (map[string][]Waiting, error) {
	return roomops.WaitingByRoom(ctx, e.Pool, snap, rooms, e.Identity.FacebookID)
}
