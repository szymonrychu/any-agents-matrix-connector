package api

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/szymonrychu/any-agents-matrix-connector/api/v1alpha1"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/policy"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/roomactions"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/safetext"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/settings"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/store"
)

const nameChars = 128

// name makes a name chosen by a stranger fit to show: cleaned and cut.
func name(s string) string { return safetext.Limit(s, nameChars) }

func namePtr(s string) *string {
	if s == "" {
		return nil
	}
	n := name(s)
	return &n
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func agentRef(agent string) *map[string]string {
	ns, n, ok := strings.Cut(agent, "/")
	if !ok || ns == "" || n == "" {
		return nil
	}
	m := map[string]string{"namespace": ns, "name": n}
	return &m
}

type chatAccess struct {
	Allowed bool    `json:"allowed"`
	Reason  string  `json:"reason"`
	Rule    *string `json:"rule"`
}

type waitingJSON struct {
	UserID   string    `json:"userID"`
	Name     string    `json:"name"`
	Messages int       `json:"messages"`
	LastAt   time.Time `json:"lastAt"`
}

type chatNames struct {
	Title      string        `json:"title"`
	InviteName *string       `json:"inviteName"`
	Inviter    *string       `json:"inviter"`
	Waiting    []waitingJSON `json:"waiting"`
}

type chatItem struct {
	RoomID         string             `json:"roomID"`
	ObjectName     string             `json:"objectName"`
	Configured     bool               `json:"configured"`
	Kind           string             `json:"kind"`
	Membership     string             `json:"membership"`
	Encrypted      bool               `json:"encrypted"`
	MessageRequest bool               `json:"messageRequest"`
	MemberCount    int                `json:"memberCount"`
	LastEventAt    *time.Time         `json:"lastEventAt"`
	Access         chatAccess         `json:"access"`
	AgentRef       *map[string]string `json:"agentRef"`
	NeedsYou       []string           `json:"needsYou"`
	Names          chatNames          `json:"names"`
	PageURL        string             `json:"pageURL"`
	Seen           string             `json:"seen"`
}

var chatKinds = map[string]string{"dm": "Direct", "group": "Group", "matrix": "Matrix", "infrastructure": "Infrastructure"}

func capital(s string) string {
	if s == "" {
		return "Unknown"
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

var ruleKinds = map[string]v1alpha1.RuleKind{
	"user": v1alpha1.RuleKindUser, "facebook": v1alpha1.RuleKindFacebook, "room": v1alpha1.RuleKindRoom,
	"alias": v1alpha1.RuleKindAlias, "display_name": v1alpha1.RuleKindDisplayName,
}

func ruleObject(r store.AccessRule) string {
	list := v1alpha1.PolicyDeny
	if r.List == "allow" {
		list = v1alpha1.PolicyAllow
	}
	return v1alpha1.RuleName(list, ruleKinds[r.Kind], r.Value)
}

func accessOf(d policy.Decision, rules []store.AccessRule) chatAccess {
	a := chatAccess{Allowed: d.Allowed}
	switch {
	case d.Allowed && d.Source == policy.SourceRule:
		a.Reason = "AllowedByRule"
	case d.Allowed:
		a.Reason = "AllowedByDefault"
	case d.Source == policy.SourceRule:
		a.Reason = "BlockedByRule"
	case d.Reason == policy.RoomEncrypted:
		a.Reason = "Encrypted"
	case d.Reason == policy.RoomInfrastructure:
		a.Reason = "SystemChat"
	default:
		a.Reason = "NoRule"
	}
	if d.Source == policy.SourceRule {
		if i := slices.IndexFunc(rules, func(r store.AccessRule) bool { return r.ID == d.RuleID }); i >= 0 {
			n := ruleObject(rules[i])
			a.Rule = &n
		}
	}
	return a
}

// chatBuilder holds what every item needs, read once.
type chatBuilder struct {
	s       *Server
	snap    *settings.Snapshot
	rooms   []store.Room
	waiting map[string][]roomactions.Waiting
	invites map[string]string
}

func (s *Server) newChatBuilder(ctx context.Context, snap *settings.Snapshot) (*chatBuilder, error) {
	rooms, err := store.ListRooms(ctx, s.d.Pool)
	if err != nil {
		return nil, err
	}
	waiting, err := s.actions.Waiting(ctx, snap, rooms)
	if err != nil {
		return nil, err
	}
	invites, err := store.InviteNames(ctx, s.d.Pool)
	if err != nil {
		return nil, err
	}
	return &chatBuilder{s: s, snap: snap, rooms: rooms, waiting: waiting, invites: invites}, nil
}

func (b *chatBuilder) item(room store.Room) chatItem {
	rules := b.snap.Rules()
	access := accessOf(policy.Evaluate(roomactions.RoomSubject(room), policy.RulesOf(b.snap), b.snap.Connector().DefaultPolicy), rules)
	title := room.RoomID
	for _, c := range []*string{room.Name, room.Alias} {
		if c != nil && *c != "" {
			title = *c
			break
		}
	}
	it := chatItem{
		RoomID: room.RoomID, ObjectName: v1alpha1.RoomName(room.RoomID), Configured: b.snap.RoomVersion(room.RoomID) != "0",
		Kind: chatKinds[deref(room.Kind)], Membership: capital(room.Membership), Encrypted: room.Encrypted, MessageRequest: room.MessageRequest,
		MemberCount: room.MemberCount, LastEventAt: room.LastEventAt, Access: access, NeedsYou: []string{},
		Names:   chatNames{Title: name(title), Inviter: namePtr(deref(room.Inviter)), Waiting: []waitingJSON{}},
		PageURL: b.s.pageURL + "rooms/" + url.PathEscape(room.RoomID),
	}
	if it.Kind == "" {
		it.Kind = "Unknown"
	}
	if agent, ok := b.snap.EffectiveAgent(room.RoomID); ok {
		it.AgentRef = agentRef(agent)
	}
	if room.Membership == "invite" {
		it.Names.InviteName = namePtr(b.invites[room.RoomID])
		it.NeedsYou = append(it.NeedsYou, "Invite")
	}
	if room.MessageRequest && !access.Allowed {
		it.NeedsYou = append(it.NeedsYou, "MessageRequest")
	}
	people := b.waiting[room.RoomID]
	if len(people) > 0 {
		it.NeedsYou = append(it.NeedsYou, "WaitingPeople")
	}
	for _, p := range people[:min(len(people), 20)] {
		it.Names.Waiting = append(it.Names.Waiting, waitingJSON{UserID: name(p.UserID), Name: name(p.Name), Messages: p.Messages, LastAt: p.Last})
	}
	parts := []string{it.RoomID, it.Kind, it.Membership, boolText(it.Encrypted), boolText(it.MessageRequest), access.Reason, deref(access.Rule),
		strings.Join(it.NeedsYou, ","), it.Names.Title, deref(it.Names.InviteName), deref(it.Names.Inviter)}
	if it.AgentRef != nil {
		parts = append(parts, (*it.AgentRef)["namespace"]+"/"+(*it.AgentRef)["name"])
	}
	for _, p := range it.Names.Waiting {
		parts = append(parts, p.UserID, p.Name)
	}
	it.Seen = roomactions.Hash(parts...)
	return it
}

func boolText(b bool) string {
	if b {
		return "1"
	}
	return "0"
}

// cursor is where a page ended: the time of the last event of the chat, and its id.
type cursor struct {
	T int64  `json:"t"`
	R string `json:"r"`
}

func encodeCursor(c cursor) *string {
	b, _ := json.Marshal(c)
	s := base64.RawURLEncoding.EncodeToString(b)
	return &s
}

func decodeCursor(s string) (cursor, bool) {
	var c cursor
	b, err := base64.RawURLEncoding.DecodeString(s)
	return c, err == nil && json.Unmarshal(b, &c) == nil
}

func sortKey(it chatItem) int64 {
	if it.LastEventAt == nil {
		return 0
	}
	return it.LastEventAt.UnixNano()
}
