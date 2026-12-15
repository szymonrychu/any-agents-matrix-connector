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

	"github.com/szymonrychu/kagent-matrix-connector/internal/policy"
	"github.com/szymonrychu/kagent-matrix-connector/internal/store"
)

// accessView is the answer to "may people write to this chat" in words.
type accessView struct {
	Class string // ok, no or wait
	Text  string
}

func accessOf(d policy.Decision) accessView {
	switch {
	case d.Allowed && d.Source == policy.SourceRule:
		return accessView{"ok", "allowed by rule #" + strconv.FormatInt(d.RuleID, 10)}
	case d.Allowed:
		return accessView{"ok", "allowed by the default setting"}
	case d.Source == policy.SourceRule:
		return accessView{"no", "blocked by rule #" + strconv.FormatInt(d.RuleID, 10) + " (" + ruleKindWord(strings.TrimPrefix(d.Reason, "denied: ")) + ")"}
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

func roomSubject(r store.Room) policy.Subject {
	return policy.Subject{RoomID: r.RoomID, RoomAlias: deref(r.Alias), RoomKind: deref(r.Kind), Encrypted: r.Encrypted}
}

// rules reads the access rules for the page and for policy.
func (s *Server) rules(ctx context.Context) ([]store.AccessRule, []policy.Rule, error) {
	rows, err := store.Rules(ctx, s.p)
	if err != nil {
		return nil, nil, err
	}
	rs := make([]policy.Rule, len(rows))
	for i, r := range rows {
		rs[i] = policy.Rule{ID: r.ID, List: r.List, Kind: r.Kind, Value: r.Value}
	}
	return rows, rs, nil
}

func (s *Server) personSubject(room store.Room, userID, name string) policy.Subject {
	sub := roomSubject(room)
	sub.SenderID, sub.SenderName, sub.SenderFacebookID = userID, name, s.cfg.FacebookID(userID)
	return sub
}

// waitingPerson is somebody whose messages were ignored because no rule lets them in, and still
// no rule does.
type waitingPerson struct {
	UserID, Name string
	Messages     int
	Last         time.Time
}

// waitingByRoom reads the people that wait, by room. Somebody that a rule has let in or blocked
// since is not waiting any more.
func (s *Server) waitingByRoom(ctx context.Context, rooms []store.Room, rules []policy.Rule) (map[string][]waitingPerson, error) {
	rows, err := s.p.Query(ctx, `
		SELECT room_id, sender, COALESCE(max(sender_name), ''), count(*), max(received_at)
		FROM inbound WHERE status = 'ignored' AND reason = $1 AND NOT redacted
		GROUP BY room_id, sender ORDER BY max(received_at) DESC LIMIT 2000`, policy.NotAllowed)
	if err != nil {
		return nil, err
	}
	type rec struct {
		room, sender, name string
		n                  int
		last               time.Time
	}
	recs, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (rec, error) {
		var r rec
		err := row.Scan(&r.room, &r.sender, &r.name, &r.n, &r.last)
		return r, err
	})
	if err != nil {
		return nil, err
	}
	byID := make(map[string]store.Room, len(rooms))
	for _, r := range rooms {
		byID[r.RoomID] = r
	}
	out := map[string][]waitingPerson{}
	for _, r := range recs {
		room, ok := byID[r.room]
		if !ok {
			continue
		}
		if d := policy.Evaluate(s.personSubject(room, r.sender, r.name), rules, s.cfg.DefaultPolicy); d.Allowed || d.Reason != policy.NotAllowed {
			continue
		}
		out[r.room] = append(out[r.room], waitingPerson{UserID: safe(r.sender), Name: safe(r.name), Messages: r.n, Last: r.last})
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
	rooms, err := store.ListRooms(ctx, s.p)
	if err != nil {
		s.failed(w, r, "rooms", err)
		return
	}
	_, rules, err := s.rules(ctx)
	if err != nil {
		s.failed(w, r, "rules", err)
		return
	}
	waiting, err := s.waitingByRoom(ctx, rooms, rules)
	if err != nil {
		s.failed(w, r, "waiting", err)
		return
	}
	global, err := store.GetSettings(ctx, s.p)
	if err != nil {
		s.failed(w, r, "settings", err)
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
	settingRows, err := s.p.Query(ctx, "SELECT * FROM room_settings")
	if err != nil {
		s.failed(w, r, "room settings", err)
		return
	}
	allSettings, err := pgx.CollectRows(settingRows, pgx.RowToStructByName[store.RoomSettings])
	if err != nil {
		s.failed(w, r, "room settings", err)
		return
	}
	settingsOf := make(map[string]store.RoomSettings, len(allSettings))
	for _, rs := range allSettings {
		settingsOf[rs.RoomID] = rs
	}
	for _, room := range rooms {
		agent, _ := store.EffectiveAgent(settingsOf[room.RoomID], global)
		row := roomRow{
			ID: room.RoomID, Title: roomTitle(room), Kind: kindWord(deref(room.Kind)), Encrypted: room.Encrypted, Members: room.MemberCount,
			Last: room.LastEventAt, Access: accessOf(policy.Evaluate(roomSubject(room), rules, s.cfg.DefaultPolicy)), Agent: agent,
			Waiting: waiting[room.RoomID], Invited: room.Membership == "invite", Inviter: safe(deref(room.Inviter)), InviteName: inviteClaim(room, invites),
			MessageRequest: room.MessageRequest, Queued: queued[room.RoomID],
		}
		row.NeedsYou = len(row.Waiting) > 0 || row.Invited || (row.MessageRequest && row.Access.Class != "ok")
		if row.NeedsYou {
			page.Needs = append(page.Needs, row)
		} else {
			page.Others = append(page.Others, row)
		}
	}
	for _, status := range []string{store.RequestPending, store.RequestCandidates} {
		open, err := store.RoomRequests(ctx, s.p, status)
		if err != nil {
			s.failed(w, r, "requests", err)
			return
		}
		page.Requests += len(open)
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
	return requestHash(r.List, r.Kind, r.Value, deref(r.Note), deref(r.Preamble))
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

func (s *Server) settingsVersion(ctx context.Context, db store.DB, roomID string) (string, error) {
	var v string
	err := db.QueryRow(ctx, "SELECT md5(rs::text) FROM room_settings rs WHERE room_id = $1", roomID).Scan(&v)
	if errors.Is(err, pgx.ErrNoRows) {
		return "0", nil
	}
	return v, err
}

func (s *Server) handleRoom(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := r.PathValue("id")
	room, err := store.RoomByID(ctx, s.p, id)
	if errors.Is(err, pgx.ErrNoRows) {
		s.notFound(w, r, "That chat is not known.")
		return
	}
	if err != nil {
		s.failed(w, r, "room", err)
		return
	}
	ruleRows, rules, err := s.rules(ctx)
	if err != nil {
		s.failed(w, r, "rules", err)
		return
	}
	rs, err := store.RoomSettingsFor(ctx, s.p, id)
	if err != nil {
		s.failed(w, r, "room settings", err)
		return
	}
	global, err := store.GetSettings(ctx, s.p)
	if err != nil {
		s.failed(w, r, "settings", err)
		return
	}
	version, err := s.settingsVersion(ctx, s.p, id)
	if err != nil {
		s.failed(w, r, "version", err)
		return
	}
	waiting, err := s.waitingByRoom(ctx, []store.Room{room}, rules)
	if err != nil {
		s.failed(w, r, "waiting", err)
		return
	}
	agents := s.agents(ctx)
	effective, _ := store.EffectiveAgent(rs, global)
	page := roomPage{
		Alias: safe(deref(room.Alias)), Version: version, StoredAgent: deref(rs.Agent), DefaultAgent: deref(global.DefaultAgent),
		AgentsOK: agents.OK, Choices: agents.choices(deref(rs.Agent)), Trigger: deref(rs.Trigger),
		EffectiveTrigger: policy.EffectiveTrigger(deref(room.Kind), room.MemberCount, rs.Trigger, s.cfg.GroupTrigger),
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
		Access: accessOf(policy.Evaluate(roomSubject(room), rules, s.cfg.DefaultPolicy)), Agent: effective,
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
		row := memberRow{UserID: safe(m.UserID), Name: safe(name), FacebookID: safe(deref(m.FacebookID)), Access: accessOf(policy.Evaluate(s.personSubject(room, m.UserID, name), rules, s.cfg.DefaultPolicy))}
		for _, o := range own {
			row.Own = row.Own || o == m.UserID
		}
		page.MembersList = append(page.MembersList, row)
		if !row.Own {
			subjects = append(subjects, s.personSubject(room, m.UserID, name))
		}
	}
	if d := policy.EvaluateAgentRoom(roomSubject(room), subjects, rules, s.cfg.DefaultPolicy); !d.Allowed && d.Source == policy.SourceRule {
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
	rs, err := store.RoomSettingsFor(ctx, s.p, room.RoomID)
	if err != nil {
		s.failed(w, r, "room settings", err)
		return
	}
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
	stale := false
	err = store.InTx(ctx, s.p, func(tx pgx.Tx) error {
		if err := store.LockRoom(ctx, tx, room.RoomID); err != nil {
			return err
		}
		v, err := s.settingsVersion(ctx, tx, room.RoomID)
		if err != nil {
			return err
		}
		if v != r.PostForm.Get("v") {
			stale = true
			return nil
		}
		_, err = store.SetRoomSettings(ctx, tx, room.RoomID, patch)
		return err
	})
	switch {
	case err != nil:
		s.failed(w, r, "save room settings", err)
	case stale:
		back(w, r, home, "stale")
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
	rs, err := store.RoomSettingsFor(ctx, s.p, room.RoomID)
	if err != nil {
		s.failed(w, r, "room settings", err)
		return
	}
	var patch store.RoomSettingsPatch
	agent, key, warn := s.checkAgent(ctx, r.PostForm.Get("agent"), deref(rs.Agent), s.onceAgents(ctx))
	if key != "" {
		back(w, r, home, key)
		return
	}
	if agent != "" {
		patch.Agent = store.Put(agent)
	}
	if t := r.PostForm.Get("trigger"); t != "" {
		if t != "all" && t != "mention" {
			back(w, r, home, "trigger_bad")
			return
		}
		patch.Trigger = store.Put(t)
	}
	if refusedRoom(room) {
		back(w, r, home, "room_never")
		return
	}
	rule, err := policy.ValidateRule("allow", "room", room.RoomID)
	if err != nil {
		back(w, r, home, "rule_bad_value")
		return
	}
	var (
		noAgent, blocked, accept bool
	)
	err = store.InTx(ctx, s.p, func(tx pgx.Tx) error {
		if err := store.LockRoom(ctx, tx, room.RoomID); err != nil {
			return err
		}
		stored, err := store.RoomSettingsFor(ctx, tx, room.RoomID)
		if err != nil {
			return err
		}
		global, err := store.GetSettings(ctx, tx)
		if err != nil {
			return err
		}
		after := stored
		if agent != "" {
			after.Agent = &agent
		}
		if _, ok := store.EffectiveAgent(after, global); !ok {
			noAgent = true
			return nil
		}
		note := "allowed on the page"
		if _, err := store.AddRule(ctx, tx, store.AccessRule{List: rule.List, Kind: rule.Kind, Value: rule.Value, Note: &note}); err != nil && !errors.Is(err, store.ErrRuleExists) {
			return err
		}
		if patch.Agent.Set || patch.Trigger.Set {
			if _, err := store.SetRoomSettings(ctx, tx, room.RoomID, patch); err != nil {
				return err
			}
		}
		rows, err := store.Rules(ctx, tx)
		if err != nil {
			return err
		}
		rs := make([]policy.Rule, len(rows))
		for i, r := range rows {
			rs[i] = policy.Rule{ID: r.ID, List: r.List, Kind: r.Kind, Value: r.Value}
		}
		blocked, err = s.stillBlocked(ctx, tx, room, rs)
		if err != nil {
			return err
		}
		if !blocked && (room.MessageRequest || room.Membership == "invite") {
			_, open, err := store.OpenAcceptRequest(ctx, tx, room.RoomID)
			if err != nil {
				return err
			}
			if !open {
				if _, err := store.AddRoomRequest(ctx, tx, store.NewRoomRequest{Action: "accept", Status: store.RequestConfirmed, RoomID: room.RoomID}); err != nil {
					return err
				}
			}
			accept = true
		}
		return nil
	})
	switch {
	case err != nil:
		s.failed(w, r, "allow room", err)
	case noAgent:
		back(w, r, home, "allow_no_agent")
	case blocked:
		back(w, r, home, "allow_blocked")
	case warn != "":
		back(w, r, home, "allowed_not_ready")
	case accept:
		back(w, r, home, "allowed_accept")
	default:
		back(w, r, home, "allowed")
	}
}

// refusedRoom tells whether the chat is one that is never answered whatever a rule says.
func refusedRoom(room store.Room) bool {
	d := policy.Evaluate(roomSubject(room), nil, "deny")
	return d.Reason == policy.RoomEncrypted || d.Reason == policy.RoomInfrastructure
}

// stillBlocked tells whether the chat stays shut after the rules: the chat itself or any person
// in it is blocked by a rule, or nobody is let in. Nothing is accepted for a chat that stays shut.
func (s *Server) stillBlocked(ctx context.Context, db store.DB, room store.Room, rules []policy.Rule) (bool, error) {
	members, err := store.RoomMembers(ctx, db, room.RoomID)
	if err != nil {
		return false, err
	}
	own := append(s.cfg.SelfIDs(), s.cfg.BridgeBots...)
	var subjects []policy.Subject
	for _, m := range members {
		if m.Membership == "join" && !slices.Contains(own, m.UserID) {
			subjects = append(subjects, s.personSubject(room, m.UserID, deref(m.DisplayName)))
		}
	}
	return !policy.EvaluateAgentRoom(roomSubject(room), subjects, rules, s.cfg.DefaultPolicy).Allowed, nil
}

func (s *Server) handleRoomBlock(w http.ResponseWriter, r *http.Request) {
	room, ok := s.knownRoom(w, r)
	if !ok {
		return
	}
	home := roomHref(room.RoomID)
	if refusedRoom(room) {
		back(w, r, home, "room_never")
		return
	}
	rule, err := policy.ValidateRule("deny", "room", room.RoomID)
	if err != nil {
		back(w, r, home, "rule_bad_value")
		return
	}
	note := "blocked on the page"
	if _, err := store.AddRule(r.Context(), s.p, store.AccessRule{List: rule.List, Kind: rule.Kind, Value: rule.Value, Note: &note}); err != nil && !errors.Is(err, store.ErrRuleExists) {
		s.failed(w, r, "block room", err)
		return
	}
	s.log.Info("room blocked", "room", room.RoomID, "by", subjectOf(r))
	back(w, r, home, "blocked")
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
	err = store.InTx(ctx, s.p, func(tx pgx.Tx) error {
		if err := store.LockRoom(ctx, tx, room.RoomID); err != nil {
			return err
		}
		rows, err := store.Rules(ctx, tx)
		if err != nil {
			return err
		}
		i := slices.IndexFunc(rows, func(a store.AccessRule) bool { return a.ID == id })
		switch {
		case i < 0:
			key = "rule_gone"
		case !namesRoom(rows[i], room) || ruleToken(rows[i]) != r.PostForm.Get("seen"):
			key = "rule_changed"
		default:
			_, err = store.DeleteRule(ctx, tx, id)
		}
		return err
	})
	if err != nil {
		s.failed(w, r, "unblock room", err)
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
	_, rules, err := s.rules(ctx)
	if err != nil {
		s.failed(w, r, "rules", err)
		return
	}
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
			Access: accessOf(policy.Evaluate(sub, rules, s.cfg.DefaultPolicy)),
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
