package admin

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/policy"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/roomactions"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/roomops"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/settings"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/store"
)

// ruleWords names a rule for a person: by its number, or, while the database has not given it one,
// as a rule with no number yet.
func ruleWords(id int64) string {
	if id == 0 {
		return "a rule that has no number yet"
	}
	return "rule #" + strconv.FormatInt(id, 10)
}

// accessView is the answer to "may people write to this chat" in words.
type accessView struct {
	Class string // ok, no or wait
	Text  string
}

func accessOf(d policy.Decision) accessView {
	switch {
	case d.Allowed && d.Source == policy.SourceRule:
		return accessView{"ok", "allowed by " + ruleWords(d.RuleID)}
	case d.Allowed:
		return accessView{"ok", "allowed by the default setting"}
	case d.Source == policy.SourceRule:
		return accessView{"no", "blocked by " + ruleWords(d.RuleID) + " (" + ruleKindWord(strings.TrimPrefix(d.Reason, "denied: ")) + ")"}
	case d.Reason == policy.RoomEncrypted:
		return accessView{"no", "never answered: encrypted chats cannot be read"}
	case d.Reason == policy.RoomInfrastructure:
		return accessView{"no", "never answered: this is a system chat"}
	}
	return accessView{"wait", "not allowed yet: no rule lets this chat in"}
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func roomTitle(r store.Room) string {
	for _, s := range []*string{r.Name, r.Alias} {
		if s != nil && *s != "" {
			return safe(*s)
		}
	}
	return safe(r.RoomID)
}

func roomSubject(r store.Room) policy.Subject { return roomactions.RoomSubject(r) }

func (s *Server) personSubject(room store.Room, userID, name string) policy.Subject {
	return s.actions.PersonSubject(room, userID, name)
}

// waitingPerson is somebody whose messages were ignored because no rule lets them in, and still
// no rule does.
type waitingPerson struct {
	UserID, Name string
	Messages     int
	Last         time.Time
}

// waitingByRoom reads the people that wait, by room, made fit to show.
func (s *Server) waitingByRoom(ctx context.Context, snap *settings.Snapshot, rooms []store.Room) (map[string][]waitingPerson, error) {
	got, err := s.actions.Waiting(ctx, snap, rooms)
	if err != nil {
		return nil, err
	}
	out := map[string][]waitingPerson{}
	for room, people := range got {
		for _, w := range people {
			out[room] = append(out[room], waitingPerson{UserID: safe(w.UserID), Name: safe(w.Name), Messages: w.Messages, Last: w.Last})
		}
	}
	return out, nil
}

type roomRow struct {
	ID, Title, Kind string
	Encrypted       bool
	Members         int
	Last            *time.Time
	Access          accessView
	Agent           string
	Waiting         []waitingPerson
	Invited         bool
	Inviter         string
	InviteName      string // the inviter's claim, only for a room that is still an invite
	MessageRequest  bool
	Queued          int
	NeedsYou        bool
}

type roomsPage struct {
	Needs, Others []roomRow
	Requests      int
}

func (s *Server) handleRooms(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	snap, err := s.st.Current(ctx)
	if err != nil {
		s.failed(w, r, "settings", err)
		return
	}
	rules, def := policy.RulesOf(snap), snap.Connector().DefaultPolicy
	rooms, err := store.ListRooms(ctx, s.p)
	if err != nil {
		s.failed(w, r, "rooms", err)
		return
	}
	waiting, err := s.waitingByRoom(ctx, snap, rooms)
	if err != nil {
		s.failed(w, r, "waiting", err)
		return
	}
	queued, err := s.queuedCounts(ctx)
	if err != nil {
		s.failed(w, r, "queued", err)
		return
	}
	invites, err := store.InviteNames(ctx, s.p)
	if err != nil {
		s.failed(w, r, "invites", err)
		return
	}
	var page roomsPage
	for _, room := range rooms {
		agent, _ := snap.EffectiveAgent(room.RoomID)
		row := roomRow{
			ID: room.RoomID, Title: roomTitle(room), Kind: kindWord(deref(room.Kind)), Encrypted: room.Encrypted, Members: room.MemberCount,
			Last: room.LastEventAt, Access: accessOf(policy.Evaluate(roomSubject(room), rules, def)), Agent: agent,
			Waiting: waiting[room.RoomID], Invited: room.Membership == "invite", Inviter: safe(deref(room.Inviter)), InviteName: inviteClaim(room, invites),
			MessageRequest: room.MessageRequest, Queued: queued[room.RoomID],
		}
		row.NeedsYou = roomops.NeedsYou(room, row.Access.Class == "ok", len(row.Waiting))
		if row.NeedsYou {
			page.Needs = append(page.Needs, row)
		} else {
			page.Others = append(page.Others, row)
		}
	}
	if page.Requests, err = roomops.OpenRequests(ctx, s.p); err != nil {
		s.failed(w, r, "requests", err)
		return
	}
	s.render(w, r, http.StatusOK, "rooms", "rooms", "Chats", page)
}

func (s *Server) queuedCounts(ctx context.Context) (map[string]int, error) {
	rows, err := s.p.Query(ctx, "SELECT room_id, count(*) FROM inbound WHERE status = 'new' GROUP BY room_id")
	if err != nil {
		return nil, err
	}
	out := map[string]int{}
	var id string
	var n int
	_, err = pgx.ForEachRow(rows, []any{&id, &n}, func() error { out[id] = n; return nil })
	return out, err
}

type memberRow struct {
	UserID, Name, FacebookID string
	Own                      bool
	Access                   accessView
}

type bindingView struct {
	Session, Agent, Origin string
	Since                  time.Time
	RunOpen                bool
}

// blockRule is a deny rule as the room page shows it. Seen says what the owner was shown, so that
// removing it is refused when the rule has changed since.
type blockRule struct {
	ID   int64
	Kind string
	Text string
	Seen string
}

func ruleToken(r store.AccessRule) string {
	return roomactions.Hash(r.List, r.Kind, r.Value, deref(r.Note), deref(r.Preamble))
}

// namesRoom tells whether the deny rule is about this chat itself.
func namesRoom(r store.AccessRule, room store.Room) bool {
	return r.List == "deny" && ((r.Kind == "room" && r.Value == room.RoomID) || (r.Kind == "alias" && room.Alias != nil && r.Value == *room.Alias))
}

type roomPage struct {
	roomRow
	Alias            string
	Version          string
	StoredAgent      string
	DefaultAgent     string
	AgentStatus      string
	AgentsOK         bool
	Choices          []AgentChoice
	Trigger          string
	EffectiveTrigger string
	Flags            map[string]bool
	Aliases          string
	Binding          *bindingView
	MembersList      []memberRow
	Messages         []msgRow
	CanAllow         bool
	CanBlock         bool
	OwnBlock         *blockRule // a deny rule that names this chat itself
	OtherBlock       *blockRule // any other rule that keeps it shut
	Never            bool
}

func (s *Server) handleRoom(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := r.PathValue("id")
	snap, err := s.st.Current(ctx)
	if err != nil {
		s.failed(w, r, "settings", err)
		return
	}
	rules, def, ruleRows := policy.RulesOf(snap), snap.Connector().DefaultPolicy, snap.Rules()
	room, err := store.RoomByID(ctx, s.p, id)
	if errors.Is(err, pgx.ErrNoRows) {
		s.notFound(w, r, "That chat is not known.")
		return
	}
	if err != nil {
		s.failed(w, r, "room", err)
		return
	}
	rs := snap.Room(id)
	waiting, err := s.waitingByRoom(ctx, snap, []store.Room{room})
	if err != nil {
		s.failed(w, r, "waiting", err)
		return
	}
	agents := s.agents(ctx)
	effective, _ := snap.EffectiveAgent(id)
	roomTrigger, groupTrigger := snap.TriggerInput(id)
	page := roomPage{
		Alias: safe(deref(room.Alias)), Version: snap.RoomVersion(id), StoredAgent: deref(rs.Agent), DefaultAgent: snap.Connector().DefaultAgent,
		AgentsOK: agents.OK, Choices: agents.choices(deref(rs.Agent)), Trigger: deref(rs.Trigger),
		EffectiveTrigger: policy.EffectiveTrigger(deref(room.Kind), room.MemberCount, roomTrigger, groupTrigger),
		Flags: map[string]bool{"agents_may_initiate": rs.AgentsMayInitiate, "agents_may_send_files": rs.AgentsMaySendFiles,
			"anonymize_names": rs.AnonymizeNames, "paused": rs.Paused},
		Aliases: strings.Join(rs.AgentAliases, "\n"),
	}
	if effective != "" {
		page.AgentStatus = agents.status(effective)
	}
	invites, err := store.InviteNames(ctx, s.p)
	if err != nil {
		s.failed(w, r, "invites", err)
		return
	}
	page.roomRow = roomRow{
		ID: id, Title: roomTitle(room), Kind: kindWord(deref(room.Kind)), Encrypted: room.Encrypted, Members: room.MemberCount, Last: room.LastEventAt,
		Access: accessOf(policy.Evaluate(roomSubject(room), rules, def)), Agent: effective,
		Waiting: waiting[id], Invited: room.Membership == "invite", Inviter: safe(deref(room.Inviter)), InviteName: inviteClaim(room, invites), MessageRequest: room.MessageRequest,
	}
	page.Never = refusedRoom(room)
	page.CanAllow = !page.Never && page.Access.Class != "ok"
	page.CanBlock = !page.Never

	members, err := store.RoomMembers(ctx, s.p, id)
	if err != nil {
		s.failed(w, r, "members", err)
		return
	}
	var subjects []policy.Subject
	own := append(s.cfg.SelfIDs(), s.cfg.BridgeBots...)
	for _, m := range members {
		if m.Membership != "join" {
			continue
		}
		name := deref(m.DisplayName)
		row := memberRow{UserID: safe(m.UserID), Name: safe(name), FacebookID: safe(deref(m.FacebookID)), Access: accessOf(policy.Evaluate(s.personSubject(room, m.UserID, name), rules, def))}
		for _, o := range own {
			row.Own = row.Own || o == m.UserID
		}
		page.MembersList = append(page.MembersList, row)
		if !row.Own {
			subjects = append(subjects, s.personSubject(room, m.UserID, name))
		}
	}
	// A rule without a number cannot be named in a form, so it is only in the words above.
	if d := policy.EvaluateAgentRoom(roomSubject(room), subjects, rules, def); !d.Allowed && d.Source == policy.SourceRule && d.RuleID != 0 {
		for _, rule := range ruleRows {
			if rule.ID != d.RuleID {
				continue
			}
			b := &blockRule{ID: rule.ID, Kind: ruleKindWord(rule.Kind), Text: safe(rule.Value), Seen: ruleToken(rule)}
			if namesRoom(rule, room) {
				page.OwnBlock, page.CanBlock = b, false
			} else {
				page.OtherBlock = b
			}
		}
	}
	if b, err := store.ActiveBindingForRoom(ctx, s.p, id); err != nil {
		s.failed(w, r, "binding", err)
		return
	} else if b != nil {
		run, err := store.OpenRun(ctx, s.p, id)
		if err != nil {
			s.failed(w, r, "run", err)
			return
		}
		sess := "(starting)"
		if b.SessionID != nil {
			sess = b.SessionID.String()[:8]
		}
		page.Binding = &bindingView{Session: sess, Agent: safe(deref(b.Agent)), Origin: b.Origin, Since: b.CreatedAt, RunOpen: run != nil}
	}
	if page.Messages, err = s.feed(ctx, feedQuery{Room: id, Limit: 15}); err != nil {
		s.failed(w, r, "messages", err)
		return
	}
	s.render(w, r, http.StatusOK, "room", "rooms", page.Title, page)
}

const roomsHome = prefix + "/"

func roomHref(id string) string { return prefix + "/rooms/" + url.PathEscape(id) }

func (s *Server) knownRoom(w http.ResponseWriter, r *http.Request) (store.Room, bool) {
	room, err := store.RoomByID(r.Context(), s.p, r.PathValue("id"))
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		back(w, r, roomsHome, "room_gone")
	case err != nil:
		s.failed(w, r, "room", err)
	default:
		return room, true
	}
	return store.Room{}, false
}

var onOff = map[string]bool{"on": true, "off": false}

func (s *Server) handleRoomSettings(w http.ResponseWriter, r *http.Request) {
	if !s.form(w, r) {
		return
	}
	ctx := r.Context()
	room, ok := s.knownRoom(w, r)
	if !ok {
		return
	}
	home := roomHref(room.RoomID)
	snap, err := s.st.Current(ctx)
	if err != nil {
		s.failed(w, r, "room settings", err)
		return
	}
	rs := snap.Room(room.RoomID)
	var patch store.RoomSettingsPatch
	key, warn := "", ""
	named := false
	for _, f := range []string{"agent", "trigger", "agents_may_initiate", "agents_may_send_files", "anonymize_names", "paused", "aliases"} {
		named = named || r.PostForm.Has(f)
	}
	if !named {
		back(w, r, home, "nothing_to_save")
		return
	}
	if r.PostForm.Has("agent") {
		agent, k, wn := s.checkAgent(ctx, r.PostForm.Get("agent"), deref(rs.Agent), s.onceAgents(ctx))
		key, warn = k, wn
		patch.Agent = store.Put(agent)
	}
	if v := r.PostForm["trigger"]; len(v) > 0 {
		switch v[0] {
		case "", "all", "mention":
			patch.Trigger = store.Put(v[0])
		default:
			key = firstKey(key, "trigger_bad")
		}
	}
	for name, opt := range map[string]*store.Opt[bool]{
		"agents_may_initiate": &patch.AgentsMayInitiate, "agents_may_send_files": &patch.AgentsMaySendFiles,
		"anonymize_names": &patch.AnonymizeNames, "paused": &patch.Paused,
	} {
		if !r.PostForm.Has(name) {
			continue
		}
		on, known := onOff[r.PostForm.Get(name)]
		if !known {
			key = firstKey(key, "flag_bad")
			continue
		}
		*opt = store.Put(on)
	}
	if r.PostForm.Has("aliases") {
		aliases, err := policy.NormalizeAliases(nonEmptyLines(r.PostForm.Get("aliases")))
		if err != nil {
			key = firstKey(key, "aliases_bad")
		}
		patch.AgentAliases = store.Put(aliases)
	}
	if key != "" {
		back(w, r, home, key)
		return
	}
	seen := r.PostForm.Get("v")
	err = s.st.PatchRoom(ctx, room.RoomID, patch, &seen)
	switch {
	case errors.Is(err, settings.ErrStale):
		back(w, r, home, "stale")
	case err != nil:
		s.writeFailed(w, r, "save room settings", home, err)
	case warn != "":
		back(w, r, home, warn)
	default:
		back(w, r, home, "saved")
	}
}

func firstKey(have, key string) string {
	if have != "" {
		return have
	}
	return key
}

func nonEmptyLines(s string) []string {
	var out []string
	for _, l := range strings.Split(strings.ReplaceAll(s, "\r", ""), "\n") {
		if strings.TrimSpace(l) != "" {
			out = append(out, l)
		}
	}
	return out
}

func (s *Server) handleRoomAllow(w http.ResponseWriter, r *http.Request) {
	if !s.form(w, r) {
		return
	}
	ctx := r.Context()
	room, ok := s.knownRoom(w, r)
	if !ok {
		return
	}
	home := roomHref(room.RoomID)
	snap, err := s.st.Current(ctx)
	if err != nil {
		s.failed(w, r, "room settings", err)
		return
	}
	rs := snap.Room(room.RoomID)
	agent, key, warn := s.checkAgent(ctx, r.PostForm.Get("agent"), deref(rs.Agent), s.onceAgents(ctx))
	if key != "" {
		back(w, r, home, key)
		return
	}
	trigger := r.PostForm.Get("trigger")
	if trigger != "" && trigger != "all" && trigger != "mention" {
		back(w, r, home, "trigger_bad")
		return
	}
	res, err := s.actions.Allow(ctx, room, roomactions.AllowOpts{Agent: agent, Trigger: trigger, Note: "allowed on the page"})
	switch {
	case errors.Is(err, roomactions.ErrNever):
		back(w, r, home, "room_never")
	case errors.Is(err, roomactions.ErrBadRule):
		back(w, r, home, "rule_bad_value")
	case err != nil:
		s.writeFailed(w, r, "allow room", home, err)
	case res == roomactions.NoAgent:
		back(w, r, home, "allow_no_agent")
	case res == roomactions.StillBlocked:
		back(w, r, home, "allow_blocked")
	case warn != "":
		back(w, r, home, "allowed_not_ready")
	case res == roomactions.AllowedAccepting:
		back(w, r, home, "allowed_accept")
	default:
		back(w, r, home, "allowed")
	}
}

// refusedRoom tells whether the chat is one that is never answered whatever a rule says.
func refusedRoom(room store.Room) bool { return roomactions.Never(room) }

func (s *Server) handleRoomBlock(w http.ResponseWriter, r *http.Request) {
	room, ok := s.knownRoom(w, r)
	if !ok {
		return
	}
	home := roomHref(room.RoomID)
	switch err := s.actions.Block(r.Context(), room, "blocked on the page"); {
	case errors.Is(err, roomactions.ErrNever):
		back(w, r, home, "room_never")
	case errors.Is(err, roomactions.ErrBadRule):
		back(w, r, home, "rule_bad_value")
	case err != nil:
		s.writeFailed(w, r, "block room", home, err)
	default:
		s.log.Info("room blocked", "room", room.RoomID, "by", subjectOf(r))
		back(w, r, home, "blocked")
	}
}

func (s *Server) handleRoomUnblock(w http.ResponseWriter, r *http.Request) {
	if !s.form(w, r) {
		return
	}
	ctx := r.Context()
	room, ok := s.knownRoom(w, r)
	if !ok {
		return
	}
	home := roomHref(room.RoomID)
	id, err := strconv.ParseInt(r.PostForm.Get("rule"), 10, 64)
	if err != nil || id < 1 {
		back(w, r, home, "rule_gone")
		return
	}
	key := "unblocked"
	snap, err := s.st.Current(ctx)
	if err == nil {
		rows := snap.Rules()
		i := slices.IndexFunc(rows, func(a store.AccessRule) bool { return a.ID == id })
		switch {
		case i < 0:
			key = "rule_gone"
		case !namesRoom(rows[i], room) || ruleToken(rows[i]) != r.PostForm.Get("seen"):
			key = "rule_changed"
		default:
			_, err = s.st.DeleteRule(ctx, id)
		}
	}
	if err != nil {
		s.writeFailed(w, r, "unblock room", home, err)
		return
	}
	if key == "unblocked" {
		s.log.Info("room unblocked", "room", room.RoomID, "rule", id, "by", subjectOf(r))
	}
	back(w, r, home, key)
}

func (s *Server) handleNewConversation(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	room, ok := s.knownRoom(w, r)
	if !ok {
		return
	}
	key := "new_conversation_done"
	err := store.InTx(ctx, s.p, func(tx pgx.Tx) error {
		if err := store.LockRoom(ctx, tx, room.RoomID); err != nil {
			return err
		}
		run, err := store.OpenRun(ctx, tx, room.RoomID)
		if err != nil {
			return err
		}
		b, err := store.ActiveBindingForRoom(ctx, tx, room.RoomID)
		switch {
		case err != nil:
			return err
		case run != nil:
			key = "new_conversation_run_open"
		case b == nil:
			key = "new_conversation_none"
		default:
			return store.ReleaseBinding(ctx, tx, b.ID, "new_conversation")
		}
		return nil
	})
	if err != nil {
		s.failed(w, r, "new conversation", err)
		return
	}
	s.log.Info("new conversation", "room", room.RoomID, "result", key)
	back(w, r, roomHref(room.RoomID), key)
}

type personRow struct {
	UserID, Name, FacebookID string
	Rooms                    []roomChoice
	Access                   accessView
}

type peoplePage struct {
	Query  string
	People []personRow
}

func (s *Server) handlePeople(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	users, err := store.ListUsers(ctx, s.p, q, 200)
	if err != nil {
		s.failed(w, r, "people", err)
		return
	}
	snap, err := s.st.Current(ctx)
	if err != nil {
		s.failed(w, r, "rules", err)
		return
	}
	rules, def := policy.RulesOf(snap), snap.Connector().DefaultPolicy
	titles, err := s.roomTitles(ctx)
	if err != nil {
		s.failed(w, r, "rooms", err)
		return
	}
	page := peoplePage{Query: q}
	for _, u := range users {
		var in []roomChoice
		for _, id := range u.RoomIDs {
			title := titles[id]
			if title == "" {
				title = id
			}
			in = append(in, roomChoice{ID: id, Title: title})
		}
		sub := policy.Subject{SenderID: u.UserID, SenderName: deref(u.DisplayName), SenderFacebookID: s.cfg.FacebookID(u.UserID)}
		page.People = append(page.People, personRow{
			UserID: safe(u.UserID), Name: safe(deref(u.DisplayName)), FacebookID: safe(deref(u.FacebookID)), Rooms: in,
			Access: accessOf(policy.Evaluate(sub, rules, def)),
		})
	}
	s.render(w, r, http.StatusOK, "people", "people", "People", page)
}

// inviteClaim is what the inviter calls a room the bot is invited to; it is shown only as their claim.
func inviteClaim(r store.Room, invites map[string]string) string {
	if r.Membership != "invite" {
		return ""
	}
	return safe(invites[r.RoomID])
}
