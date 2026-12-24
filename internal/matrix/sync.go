package matrix

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/errkind"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/config"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/crash"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/policy"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/settings"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/store"
)

const (
	timelineLimit  = 50
	backfillPage   = 100
	backoffInitial = time.Second
	backoffMax     = 60 * time.Second
	ownTxnPrefix   = "kmc-"
)

// The event types the sync filter asks for. Reactions of people do nothing, so they are not asked for.
var (
	syncTypes = []string{typeMessage, typeSticker, typeMember, typeRedaction, typeName, typeAlias, typeEncryption, bridgeType, bridgeTypeAlt}
	// roomInfoTypes change what a room is, so its state is read again.
	roomInfoTypes = []string{typeName, typeAlias, typeEncryption, bridgeType, bridgeTypeAlt}
	backfillTypes = []string{typeMessage, typeSticker, typeMember, typeRedaction}
)

func syncFilter() map[string]any {
	none := map[string]any{"not_types": []string{"*"}}
	return map[string]any{
		"presence":     none,
		"account_data": none,
		"room": map[string]any{
			"timeline":     map[string]any{"types": syncTypes, "limit": timelineLimit},
			"state":        map[string]any{"types": syncTypes},
			"ephemeral":    none,
			"account_data": none,
		},
	}
}

type eventList struct {
	Events []json.RawMessage `json:"events"`
}

type joinedRoom struct {
	State    eventList `json:"state"`
	Timeline struct {
		Events    []json.RawMessage `json:"events"`
		Limited   bool              `json:"limited"`
		PrevBatch string            `json:"prev_batch"`
	} `json:"timeline"`
}

type syncResponse struct {
	NextBatch string `json:"next_batch"`
	Rooms     struct {
		Join   map[string]*joinedRoom `json:"join"`
		Invite map[string]struct {
			InviteState eventList `json:"invite_state"`
		} `json:"invite"`
		Leave map[string]json.RawMessage `json:"leave"`
	} `json:"rooms"`
}

// fetchedState is a joined room's full state, read outside the transaction and classified.
type fetchedState struct {
	events       []rawEvent
	info         store.RoomInfo
	aliasPending bool // the alias check failed in transit: the stored alias stays
}

// Intake is what the sync loop needs of the policy: the decisions about messages and invites, and
// whether the bot works in a room at all (to tell a foreign post from an idle room). *policy.Intake
// is one.
type Intake interface {
	contract.Intake
	contract.SendPolicy
}

// effect is what a stored row adds to the metrics, counted after the commit.
type effect struct {
	status, reason string
	foreign        bool // a foreign post, with room and event for the log
	room, event    string
}

// Syncer reads the homeserver's /sync stream and stores what it finds. One /sync response is
// applied in one transaction together with its position, so a crash before the commit replays the
// same response, and an event id is stored once. The position is never saved anywhere else.
type Syncer struct {
	c   *Client
	p   *pgxpool.Pool
	src settings.Source
	in  Intake
	w   contract.Wake
	m   contract.SyncMetrics
	cfg config.Matrix
	log *slog.Logger

	now          func() time.Time
	sleep        func(context.Context, time.Duration) error
	backfillPage int

	filterID      string
	aliasPending  map[string]bool
	unverifiedLog map[[2]string]bool
	rooms         map[string]store.Room // read once per room and response
	pend          []effect              // of the event being applied
	done          []effect              // of the events stored in this transaction
	skipped       atomic.Int64
}

// Skipped counts the events that were not stored: not parseable, or refused by Postgres for their
// own data (SQLSTATE class 22 or 23).
func (s *Syncer) Skipped() int64 { return s.skipped.Load() }

// NewSyncer makes the sync loop. w is rung when a message waits for a turn.
func NewSyncer(c *Client, p *pgxpool.Pool, src settings.Source, in Intake, w contract.Wake, m contract.SyncMetrics) *Syncer {
	return &Syncer{
		c: c, p: p, src: src, in: in, w: w, m: m, cfg: c.cfg, log: slog.Default(),
		now: time.Now, sleep: sleepFor, backfillPage: backfillPage,
		aliasPending: map[string]bool{}, unverifiedLog: map[[2]string]bool{},
	}
}

func sleepFor(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Run syncs until ctx ends (it returns nil then). A homeserver that cannot be reached is waited
// for, 1, 2, 4 ... 60 seconds. A refused token ends it with contract.ErrMatrixAuth, and so does
// any error that waiting does not cure.
func (s *Syncer) Run(ctx context.Context) error {
	delay := backoffInitial
	for ctx.Err() == nil {
		err := s.Once(ctx)
		var unavailable *contract.Unavailable
		switch {
		case err == nil:
			delay = backoffInitial
		case ctx.Err() != nil:
			return nil
		case errors.Is(err, contract.ErrMatrixAuth):
			s.log.Error("matrix token refused")
			return err
		case errors.As(err, &unavailable):
			wait := max(delay, min(unavailable.RetryAfter, 2*backoffMax))
			s.log.Warn("matrix sync unavailable", slog.Duration("retry_in", wait))
			if s.sleep(ctx, wait) != nil {
				return nil
			}
			delay = min(delay*2, backoffMax)
		default:
			return err
		}
	}
	return nil
}

// Once makes one /sync call and applies its answer.
func (s *Syncer) Once(ctx context.Context) error {
	state, err := store.GetSyncState(ctx, s.p)
	if err != nil {
		return err
	}
	since := ""
	if state.NextBatch != nil {
		since = *state.NextBatch
	}
	if s.filterID == "" {
		if err := s.useFilter(ctx, state.FilterID); err != nil {
			return err
		}
	}
	resp, err := s.c.sync(ctx, since, s.filterID)
	if errors.Is(err, contract.ErrMatrixNotFound) {
		s.log.Warn("sync filter is gone, making a new one", slog.String("filter", s.filterID))
		if err := s.newFilter(ctx); err != nil {
			return err
		}
		resp, err = s.c.sync(ctx, since, s.filterID)
	}
	if err != nil {
		return err
	}
	if resp.NextBatch == "" {
		s.log.Warn("sync answered without next_batch, nothing applied")
		return &contract.Unavailable{}
	}
	fetched, err := s.fetchStates(ctx, resp.Rooms.Join)
	if err != nil {
		return err
	}
	var recovered map[string][]rawEvent
	if since != "" {
		if recovered, err = s.backfill(ctx, resp.Rooms.Join); err != nil {
			return err
		}
	}
	at := s.now()
	s.rooms, s.pend, s.done = map[string]store.Room{}, nil, nil
	err = store.InTx(ctx, s.p, func(tx pgx.Tx) error {
		return s.apply(ctx, tx, resp, since != "", fetched, recovered, at)
	})
	if err != nil {
		return err
	}
	s.m.Synced(at)
	wake := false
	for _, e := range s.done {
		if e.foreign {
			s.log.Warn("a message was sent from the bot's account by somebody else", slog.String("room", e.room), slog.String("event", e.event))
			s.m.ForeignPost()
			continue
		}
		s.m.Inbound(e.status, e.reason)
		wake = wake || e.status == "new"
	}
	if wake {
		s.w.Ring()
	}
	return s.joinInvites(ctx)
}

// useFilter keeps the stored filter when it is the one wanted, else makes a new one.
func (s *Syncer) useFilter(ctx context.Context, stored *string) error {
	if stored != nil {
		got, err := s.c.getFilter(ctx, *stored)
		switch {
		case errors.Is(err, contract.ErrMatrixNotFound):
		case err != nil:
			return err
		default:
			var have, want any
			wanted, _ := json.Marshal(syncFilter())
			if json.Unmarshal(got, &have) == nil && json.Unmarshal(wanted, &want) == nil && reflect.DeepEqual(have, want) {
				s.filterID = *stored
				return nil
			}
			s.log.Warn("stored sync filter is outdated, making a new one", slog.String("filter", *stored))
		}
	}
	return s.newFilter(ctx)
}

func (s *Syncer) newFilter(ctx context.Context) error {
	id, err := s.c.createFilter(ctx, syncFilter())
	if err != nil {
		return err
	}
	if err := store.SetSyncFilter(ctx, s.p, id); err != nil {
		return err
	}
	s.filterID = id
	return nil
}

// skippable says whether a failed read of one room's details may be passed over: a token that
// is refused and a homeserver that is down are not.
func skippable(ctx context.Context, err error) bool {
	var unavailable *contract.Unavailable
	return ctx.Err() == nil && !errors.Is(err, contract.ErrMatrixAuth) && !errors.As(err, &unavailable)
}

// fetchStates reads the full state of each joined room not yet classified, whose room info
// changed, or whose alias check is pending.
func (s *Syncer) fetchStates(ctx context.Context, joined map[string]*joinedRoom) (map[string]fetchedState, error) {
	rooms, err := store.ListRooms(ctx, s.p)
	if err != nil {
		return nil, err
	}
	classified := map[string]bool{}
	for _, r := range rooms {
		classified[r.RoomID] = r.Kind != nil
	}
	fetched := map[string]fetchedState{}
	for _, id := range slices.Sorted(maps.Keys(joined)) {
		changed := slices.ContainsFunc(stateEvents(joined[id]), func(e rawEvent) bool { return slices.Contains(roomInfoTypes, e.Type) })
		if classified[id] && !changed && !s.aliasPending[id] {
			continue
		}
		events, err := s.c.roomState(ctx, id)
		if err != nil {
			if !skippable(ctx, err) {
				return nil, err
			}
			s.log.Warn("cannot read the state of a room, it stays unclassified", slog.String("room", id), slog.String("error_kind", errkind.Of(err)))
			continue
		}
		info := classify(events, s.cfg.SelfIDs(), s.cfg.BridgeBots)
		if info.Alias, err = s.verifiedAlias(ctx, id, info.Alias); err != nil {
			return nil, err
		}
		fetched[id] = fetchedState{events: events, info: info, aliasPending: s.aliasPending[id]}
	}
	return fetched, nil
}

// stateEvents is the state of a joined room's response: the state block and the timeline's state events.
func stateEvents(r *joinedRoom) []rawEvent {
	events := decodeEvents(r.State.Events)
	for _, e := range decodeEvents(r.Timeline.Events) {
		if e.StateKey != nil {
			events = append(events, e)
		}
	}
	return events
}

// verifiedAlias returns the alias when the room directory resolves it to the room, else "". A
// room cannot claim another room's alias this way. A transport error marks the check pending and
// the stored alias stays.
func (s *Syncer) verifiedAlias(ctx context.Context, roomID, alias string) (string, error) {
	delete(s.aliasPending, roomID)
	if alias == "" {
		return "", nil
	}
	resolved, err := s.c.resolveAlias(ctx, alias)
	var unavailable *contract.Unavailable
	switch {
	case errors.Is(err, contract.ErrMatrixAuth) || ctx.Err() != nil:
		return "", err
	case errors.As(err, &unavailable):
		s.log.Warn("cannot resolve the alias of a room, keeping the stored one", slog.String("room", roomID), slog.String("alias", alias))
		s.aliasPending[roomID] = true
		return "", nil
	case err == nil && resolved == roomID:
		return alias, nil
	}
	key := [2]string{roomID, alias}
	if !s.unverifiedLog[key] {
		s.unverifiedLog[key] = true
		s.log.Warn("room has an unverified canonical alias, not stored", slog.String("room", roomID), slog.String("alias", alias))
	}
	return "", nil
}

// backfill reads the messages that a limited timeline left out, oldest first, for each joined room.
func (s *Syncer) backfill(ctx context.Context, joined map[string]*joinedRoom) (map[string][]rawEvent, error) {
	recovered := map[string][]rawEvent{}
	for _, id := range slices.Sorted(maps.Keys(joined)) {
		tl := joined[id].Timeline
		if !tl.Limited {
			continue
		}
		if tl.PrevBatch == "" {
			s.log.Warn("limited timeline has no prev_batch, not backfilled", slog.String("room", id))
			continue
		}
		if slices.ContainsFunc(decodeEvents(tl.Events), func(e rawEvent) bool { return isOwnJoin(e, s.cfg.UserID) }) {
			continue
		}
		events, err := s.backfillRoom(ctx, id, tl.PrevBatch)
		if err != nil {
			if !skippable(ctx, err) {
				return nil, err
			}
			s.log.Warn("cannot read the history of a room, not backfilled", slog.String("room", id), slog.String("error_kind", errkind.Of(err)))
			continue
		}
		recovered[id] = events
	}
	return recovered, nil
}

// backfillRoom pages back from the token until an event that is stored, the bot's own join, or
// MATRIX_BACKFILL_MAX_EVENTS events. The result is oldest first.
func (s *Syncer) backfillRoom(ctx context.Context, roomID, token string) ([]rawEvent, error) {
	var read []rawEvent
	count := 0
	for count < s.cfg.BackfillMaxEvents {
		page, err := s.c.Messages(ctx, roomID, token, "b", min(s.backfillPage, s.cfg.BackfillMaxEvents-count), backfillTypes)
		if err != nil {
			return nil, err
		}
		events := s.decode(page.Events, roomID)
		count += max(len(events), 1) // an empty page counts too, so the loop ends
		ids := make([]string, len(events))
		for i, e := range events {
			ids[i] = e.EventID
		}
		known, err := s.known(ctx, ids)
		if err != nil {
			return nil, err
		}
		for _, e := range events {
			if known[e.EventID] || isOwnJoin(e, s.cfg.UserID) {
				return oldestFirst(read), nil
			}
			read = append(read, e)
		}
		if page.End == "" {
			return oldestFirst(read), nil
		}
		token = page.End
	}
	s.log.Warn("backfill stopped at MATRIX_BACKFILL_MAX_EVENTS, older messages are not processed",
		slog.String("room", roomID), slog.Int("events", count))
	return oldestFirst(read), nil
}

func oldestFirst(newestFirst []rawEvent) []rawEvent {
	var out []rawEvent
	for _, e := range slices.Backward(newestFirst) {
		if e.isMessage() || e.Type == typeRedaction {
			out = append(out, e)
		}
	}
	return out
}

func (s *Syncer) known(ctx context.Context, ids []string) (map[string]bool, error) {
	rows, err := s.p.Query(ctx, "SELECT event_id FROM inbound WHERE event_id = ANY($1)", ids)
	if err != nil {
		return nil, err
	}
	found, err := pgx.CollectRows(rows, pgx.RowTo[string])
	out := map[string]bool{}
	for _, id := range found {
		out[id] = true
	}
	return out, err
}

// apply stores one /sync response and its position in the transaction.
func (s *Syncer) apply(ctx context.Context, tx pgx.Tx, resp *syncResponse, process bool, fetched map[string]fetchedState, recovered map[string][]rawEvent, at time.Time) error {
	for _, id := range slices.Sorted(maps.Keys(resp.Rooms.Invite)) {
		inviter := ""
		stripped := decodeEvents(resp.Rooms.Invite[id].InviteState.Events)
		for _, e := range stripped {
			if e.Type == typeMember && e.StateKey != nil && *e.StateKey == s.cfg.UserID && e.Sender != "" {
				inviter = e.Sender
			}
		}
		// The inviter chose the name, so it goes to room_invites as a claim and never into rooms.name (see UpsertRoom).
		name := roomName(stripped)
		if _, err := s.guard(ctx, tx, "invite", id, "", func(sp pgx.Tx) error {
			return store.UpsertRoom(ctx, sp, store.RoomUpsert{RoomID: id, Membership: membershipInvite, Inviter: inviter, InviteName: name, At: at})
		}); err != nil {
			return err
		}
	}
	for _, id := range slices.Sorted(maps.Keys(resp.Rooms.Join)) {
		f, ok := fetched[id]
		var fp *fetchedState
		if ok {
			fp = &f
		}
		if err := s.applyJoined(ctx, tx, id, resp.Rooms.Join[id], fp, recovered[id], process, at); err != nil {
			return err
		}
	}
	for _, id := range slices.Sorted(maps.Keys(resp.Rooms.Leave)) {
		if err := store.SetMembership(ctx, tx, id, "leave", at); err != nil {
			return err
		}
	}
	if err := store.SetSyncPosition(ctx, tx, resp.NextBatch, at); err != nil {
		return err
	}
	crash.Point("after-sync-store")
	return nil
}

func (s *Syncer) applyJoined(ctx context.Context, tx pgx.Tx, roomID string, room *joinedRoom, fetched *fetchedState, recovered []rawEvent, process bool, at time.Time) error {
	before, err := store.RoomByID(ctx, tx, roomID)
	known := err == nil
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	newlyJoined := !known || before.Membership != membershipJoin
	upsert := store.RoomUpsert{RoomID: roomID, Membership: membershipJoin, At: at}
	var members map[string]store.MemberState
	if fetched != nil {
		info := fetched.info
		if fetched.aliasPending && known && before.Alias != nil {
			info.Alias = *before.Alias
		} else if fetched.aliasPending {
			info.Alias = ""
		}
		upsert.Info = &info
		members = memberships(fetched.events)
	} else {
		members = memberships(stateEvents(room))
	}
	skipped, err := s.guard(ctx, tx, "room", roomID, "", func(sp pgx.Tx) error { return store.UpsertRoom(ctx, sp, upsert) })
	if skipped && upsert.Info != nil {
		// A name or alias Postgres refuses: leave only those two as stored. Kind, encryption and the rest decide
		// what is stored and who may act, so they stay.
		info := *upsert.Info
		info.Name, info.Alias = "", ""
		if known { // the stored ones stay, so a rule on the alias keeps matching
			info.Name, info.Alias = deref(before.Name), deref(before.Alias)
		}
		upsert.Info = &info
		skipped, err = s.guard(ctx, tx, "room", roomID, "", func(sp pgx.Tx) error { return store.UpsertRoom(ctx, sp, upsert) })
	}
	if err != nil || skipped {
		return err
	}
	delete(s.rooms, roomID)
	if err := s.upsertMembers(ctx, tx, roomID, members, at); err != nil {
		return err
	}
	timeline := s.decode(room.Timeline.Events, roomID)
	if len(timeline) == 0 {
		return nil
	}
	last := time.Time{}
	for _, e := range timeline {
		if e.at().After(last) {
			last = e.at()
		}
	}
	if last.IsZero() {
		last = at
	}
	if err := store.TouchRoom(ctx, tx, roomID, last); err != nil {
		return err
	}
	if !process {
		return nil
	}
	if newlyJoined {
		timeline = afterJoin(decodeEvents(room.State.Events), timeline, s.cfg.UserID)
	}
	for _, e := range append(recovered, timeline...) {
		if err := s.applyOne(ctx, tx, roomID, e); err != nil {
			return err
		}
	}
	return nil
}

// applyOne applies an event in a savepoint. An event that Postgres refuses for its own data
// (SQLSTATE class 22 or 23) is skipped, logged with its id and code and counted, so one odd event
// never blocks the sync. Any other error ends the transaction.
func (s *Syncer) applyOne(ctx context.Context, tx pgx.Tx, roomID string, e rawEvent) error {
	s.pend = nil
	skipped, err := s.guard(ctx, tx, "event", roomID, e.EventID, func(sp pgx.Tx) error { return s.applyEvent(ctx, sp, roomID, e) })
	if err == nil && !skipped {
		s.done = append(s.done, s.pend...)
	}
	s.pend = nil
	return err
}

// refused tells whether Postgres refused the data itself: SQLSTATE class 22 (data exception), 23
// (constraint) or 54 (limit exceeded, like an index row that is too big). Anything else is a
// failure of the connection or the code and ends the transaction.
func refused(err error) (string, bool) {
	var pe *pgconn.PgError
	if errors.As(err, &pe) && (strings.HasPrefix(pe.Code, "22") || strings.HasPrefix(pe.Code, "23") || strings.HasPrefix(pe.Code, "54")) {
		return pe.Code, true
	}
	return "", false
}

// guard runs f in a savepoint. When Postgres refuses the data (see refused) the savepoint is rolled
// back, the step is logged with its room, id and SQLSTATE (never content), counted, and skipped is
// true; no data of a remote user can end the transaction for good.
func (s *Syncer) guard(ctx context.Context, tx pgx.Tx, what, roomID, id string, f func(pgx.Tx) error) (skipped bool, err error) {
	sp, err := tx.Begin(ctx)
	if err != nil {
		return false, err
	}
	if err := f(sp); err != nil {
		_ = sp.Rollback(ctx)
		if code, ok := refused(err); ok {
			s.skipped.Add(1)
			s.log.Warn("data not stored, Postgres refuses it", slog.String("what", what), slog.String("room", roomID), slog.String("id", id), slog.String("sqlstate", code))
			return true, nil
		}
		return false, err
	}
	return false, sp.Commit(ctx)
}

// decode reads events; one that is not an event is logged (its id and type, when it has them, and
// its size) and counted.
func (s *Syncer) decode(raw []json.RawMessage, roomID string) []rawEvent {
	out := make([]rawEvent, 0, len(raw))
	for _, r := range raw {
		if e, ok := decodeEvent(r); ok {
			out = append(out, e)
			continue
		}
		var peek struct {
			EventID string `json:"event_id"`
			Type    string `json:"type"`
		}
		_ = json.Unmarshal(r, &peek)
		s.skipped.Add(1)
		s.log.Warn("event not parseable", slog.String("room", roomID), slog.String("event", peek.EventID), slog.String("type", peek.Type), slog.Int("bytes", len(r)))
	}
	return out
}

// applyEvent applies one timeline event: a redaction or an edit changes the stored row, a
// message is taken in.
func (s *Syncer) applyEvent(ctx context.Context, tx pgx.Tx, roomID string, e rawEvent) error {
	if red, ok := ParseRedaction(e.Raw); ok {
		changed, err := store.ApplyRedaction(ctx, tx, roomID, red.Target)
		if changed {
			s.log.Info("event redacted", slog.String("room", roomID), slog.String("event", red.Target))
		}
		return err
	}
	if !e.isMessage() {
		return nil
	}
	own := e.Sender == s.cfg.UserID
	if !own && (slices.Contains(s.cfg.SelfIDs(), e.Sender) || slices.Contains(s.cfg.BridgeBots, e.Sender)) {
		return nil
	}
	if edit, ok := ParseEdit(e.Raw); ok {
		if own {
			return nil
		}
		at := edit.At
		if at.IsZero() {
			at = s.now()
		}
		snap, err := s.src.Current(ctx)
		if err != nil {
			return err
		}
		_, err = store.ApplyEdit(ctx, tx, roomID, edit.Target, edit.Sender, truncate(edit.Body, snap.Limits().Turns.MaxInboundChars), at)
		return err
	}
	m, err := ParseMessage(e.Raw)
	m.RoomID = roomID
	if m.At.IsZero() {
		m.At = s.now() // origin_server_ts missing or out of range
	}
	switch {
	case errors.Is(err, ErrNotMessage):
		return nil
	case own:
		return s.checkForeign(ctx, tx, roomID, e)
	case errors.Is(err, ErrRedacted):
		return s.store(ctx, tx, store.NewInbound{Message: m, Status: "ignored", Reason: store.ReasonRedacted, Redacted: true})
	case errors.Is(err, ErrUnsupported):
		return s.store(ctx, tx, store.NewInbound{Message: m, Status: "ignored", Reason: store.ReasonUnsupportedContent, NoBody: true})
	}
	return s.intake(ctx, tx, roomID, e, m)
}

func (s *Syncer) store(ctx context.Context, tx pgx.Tx, in store.NewInbound) error {
	inserted, err := store.InsertInbound(ctx, tx, in)
	if inserted {
		s.pend = append(s.pend, effect{status: in.Status, reason: in.Reason})
	}
	return err
}

func (s *Syncer) roomFor(ctx context.Context, tx pgx.Tx, roomID string) (store.Room, error) {
	if r, ok := s.rooms[roomID]; ok {
		return r, nil
	}
	r, err := store.RoomByID(ctx, tx, roomID)
	if err == nil {
		s.rooms[roomID] = r
	}
	return r, err
}

// intake lets the policy decide about a message and stores it. A text the policy only refuses
// for now keeps its text, cut at MATRIX_MAX_INBOUND_CHARS; a refusal that withholds the body
// (see policy.StoresBody) keeps nothing. A room that hides names loses the media's file name.
func (s *Syncer) intake(ctx context.Context, tx pgx.Tx, roomID string, e rawEvent, m contract.Message) error {
	// Decide acts on earlier rows (media around a mention), so it runs once per event id (R26).
	var stored bool
	if err := tx.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM inbound WHERE event_id = $1)", m.EventID).Scan(&stored); err != nil || stored {
		return err
	}
	room, err := s.roomFor(ctx, tx, roomID)
	if err != nil {
		return err
	}
	snap, err := s.src.Current(ctx) // the one snapshot of this decision
	if err != nil {
		return err
	}
	maxChars := snap.Limits().Turns.MaxInboundChars
	verdict, err := s.in.Decide(ctx, tx, snap, room, m)
	if err != nil {
		return err
	}
	bundledBody, bundledAt, bundled := BundledEdit(e.Raw)
	if policy.StoresBody(verdict.Reason) {
		m.Body = truncate(m.Body, maxChars)
		if m.Media != nil && snap.Room(roomID).AnonymizeNames {
			media := *m.Media
			media.Name = ""
			m.Media = &media
		}
	}
	in := store.NewInbound{Message: m, Mentioned: verdict.Mentioned, Status: verdict.Status, Reason: verdict.Reason, RuleID: verdict.RuleID, NoBody: !policy.StoresBody(verdict.Reason)}
	inserted, err := store.InsertInbound(ctx, tx, in)
	if err != nil || !inserted {
		return err
	}
	s.pend = append(s.pend, effect{status: in.Status, reason: in.Reason})
	if bundled && policy.StoresBody(verdict.Reason) {
		at := bundledAt
		_, err = store.ApplyEdit(ctx, tx, roomID, m.EventID, m.Sender, truncate(bundledBody, maxChars), at)
	}
	return err
}

// checkForeign counts a message from the bot's own account that the connector did not send: a
// person writes as the bot. A transaction id with the prefix kmc- is ours. Without one the message
// is ours when an outbound row has its event id, or when the room has an outbound row that was
// still pending, was tried and has no event id yet (its answer was lost). It counts only in a room the policy lets
// agents post in.
func (s *Syncer) checkForeign(ctx context.Context, tx pgx.Tx, roomID string, e rawEvent) error {
	if txn, ok := str(e.Unsigned, "transaction_id"); ok {
		if strings.HasPrefix(txn, ownTxnPrefix) {
			return nil
		}
	} else {
		var ours bool
		err := tx.QueryRow(ctx, `
			SELECT EXISTS (SELECT 1 FROM outbound WHERE event_id = $1)
			    OR EXISTS (SELECT 1 FROM outbound WHERE room_id = $2 AND event_id IS NULL AND status = 'pending' AND first_try_at IS NOT NULL)`,
			e.EventID, roomID).Scan(&ours)
		if err != nil || ours {
			return err
		}
	}
	snap, err := s.src.Current(ctx)
	if err != nil {
		return err
	}
	reason, err := s.in.AgentMaySend(ctx, tx, snap, roomID)
	if err != nil || reason != "" {
		return err
	}
	s.pend = append(s.pend, effect{foreign: true, room: roomID, event: e.EventID})
	return nil
}

// upsertMembers stores the members at once; when Postgres refuses one of them (an id that no index
// can hold) it stores them one by one and skips only the refused.
func (s *Syncer) upsertMembers(ctx context.Context, tx pgx.Tx, roomID string, members map[string]store.MemberState, at time.Time) error {
	if len(members) == 0 {
		return nil
	}
	skipped, err := s.guard(ctx, tx, "members", roomID, "", func(sp pgx.Tx) error {
		return store.UpsertMembers(ctx, sp, roomID, members, s.cfg.FacebookID, at)
	})
	if err != nil || !skipped {
		return err
	}
	for _, id := range slices.Sorted(maps.Keys(members)) {
		if _, err := s.guard(ctx, tx, "member", roomID, "", func(sp pgx.Tx) error {
			return store.UpsertMembers(ctx, sp, roomID, map[string]store.MemberState{id: members[id]}, s.cfg.FacebookID, at)
		}); err != nil {
			return err
		}
	}
	return nil
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
