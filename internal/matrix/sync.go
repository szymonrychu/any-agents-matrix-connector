package matrix

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"time"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/errkind"
)

const (
	typeAlias      = "m.room.canonical_alias"
	timelineLimit  = 50
	pollTimeout    = 30 * time.Second
	backoffInitial = time.Second
	backoffMax     = 60 * time.Second
	recheck        = 30 * time.Second // held rooms and rooms not joined
	saveEvery      = time.Minute      // the position, while no message is handled
)

// The event types the sync asks for.
var syncTypes = []string{typeMessage, typeSticker, typeMember, typeName, typeAlias, typeEncryption, bridgeType, bridgeTypeAlt}

func syncFilter() map[string]any {
	none := map[string]any{"types": []string{}}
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

// loopRoom is what the loop knows of the room of one room object.
type loopRoom struct {
	roomID, pool string
	joined       bool
	encrypted    bool
	held         bool // the pool is not there; its messages wait in Matrix
	released     bool // held, and the pool answers again: to be caught up
	looked       time.Time
	name         string
	members      map[string]string // user id to display name
	reported     *string           // the reason the status has
}

func (r *loopRoom) reason() string {
	switch {
	case !r.joined:
		return contract.ReasonNotJoined
	case r.encrypted:
		return contract.ReasonEncrypted
	case r.held:
		return contract.ReasonPoolNotFound
	}
	return ""
}

var reasonMessages = map[string]string{
	contract.ReasonNotJoined:    "the bot is not in the room",
	contract.ReasonEncrypted:    "encrypted rooms are not supported",
	contract.ReasonPoolNotFound: "the pool or its token is not found",
}

// learn keeps the names and the encryption up to date with the events of a sync answer.
func (r *loopRoom) learn(jr *joinedRoom) {
	for _, e := range append(decodeEvents(jr.State.Events), decodeEvents(jr.Timeline.Events)...) {
		if e.StateKey == nil {
			continue
		}
		switch e.Type {
		case typeEncryption:
			r.encrypted = true
		case typeName:
			if name := nameOf(e); name != "" {
				r.name = name
			}
		case typeMember:
			if e.membership() == membershipJoin {
				r.members[*e.StateKey] = str2(e.Content, "displayname")
			}
		}
	}
}

// Loop reads the sync stream of one connector object and posts the messages of its rooms. It keeps
// its position in the bot's account data, saved only after the messages before it were posted or
// their room is held by a written status.
type Loop struct {
	c   *Client
	con contract.Connector
	dir contract.Directory
	op  contract.Operator
	st  contract.Status
	m   contract.Metrics
	log *slog.Logger

	now   func() time.Time
	sleep func(context.Context, time.Duration) error
	poll  time.Duration

	checked         bool
	position, saved string
	savedAt         time.Time
	unsaved         bool // messages were handled since the last save
	rooms           map[string]*loopRoom
}

// NewLoop makes the loop; it calls nothing.
func NewLoop(c *Client, con contract.Connector, dir contract.Directory, op contract.Operator, st contract.Status, m contract.Metrics, log *slog.Logger) *Loop {
	if log == nil {
		log = slog.Default()
	}
	return &Loop{
		c: c, con: con, dir: dir, op: op, st: st, m: m,
		log: log.With(slog.String("namespace", con.Namespace), slog.String("connector", con.Name)),
		now: time.Now, sleep: sleepFor, poll: pollTimeout, rooms: map[string]*loopRoom{},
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

func (l *Loop) label() string { return l.con.Namespace + "/" + l.con.Name }

// wait sleeps 1, 2, 4 ... 60 seconds, or as long as the other side asks up to 120.
func (l *Loop) wait(ctx context.Context, delay *time.Duration, what string, err error) error {
	d := *delay
	var unavailable *contract.Unavailable
	if errors.As(err, &unavailable) {
		d = max(d, min(unavailable.RetryAfter, 2*backoffMax))
	}
	*delay = min(*delay*2, backoffMax)
	l.log.Warn(what, slog.Duration("retry_in", d), slog.String("error_kind", errkind.Of(err)))
	return l.sleep(ctx, d)
}

// Run syncs until ctx ends (it returns nil then) or the token is refused
// (contract.ErrMatrixAuth). Everything else is waited out.
func (l *Loop) Run(ctx context.Context) error {
	delay := backoffInitial
	for ctx.Err() == nil {
		err := l.once(ctx)
		switch {
		case err == nil:
			delay = backoffInitial
		case ctx.Err() != nil:
		case errors.Is(err, contract.ErrMatrixAuth):
			l.log.Error("matrix token refused")
			return err
		default:
			if l.wait(ctx, &delay, "matrix sync failed", err) != nil {
				return nil
			}
		}
	}
	return nil
}

// once makes one pass and tells the connector object how it went.
func (l *Loop) once(ctx context.Context) error {
	err := l.pass(ctx)
	var unavailable *contract.Unavailable
	reason, message := "", ""
	switch {
	case ctx.Err() != nil:
		return ctx.Err()
	case err == nil:
	case errors.Is(err, contract.ErrMatrixAuth):
		reason, message = contract.ReasonTokenRefused, "the homeserver refuses the token, or it is another user's"
	case errors.As(err, &unavailable):
		reason, message = contract.ReasonUnreachable, "the homeserver cannot be reached"
	default:
		return err
	}
	if serr := l.st.SetConnected(ctx, l.con.Namespace, l.con.Name, reason, message); serr != nil {
		l.log.Warn("cannot write the status of the connector", slog.String("error_kind", errkind.Of(serr)))
	}
	return err
}

func (l *Loop) checkUser(ctx context.Context) error {
	err := l.c.CheckUser(ctx)
	var unavailable *contract.Unavailable
	var refusal *Error
	switch {
	case err == nil, ctx.Err() != nil, errors.As(err, &unavailable), errors.As(err, &refusal),
		errors.Is(err, contract.ErrMatrixAuth), errors.Is(err, contract.ErrForbidden),
		errors.Is(err, contract.ErrMatrixNotFound), errors.Is(err, contract.ErrTooLarge):
		return err
	}
	// What is left is CheckUser's own refusal. Its text names both users.
	return contract.ErrMatrixAuth
}

func (l *Loop) pass(ctx context.Context) error {
	if !l.checked {
		if err := l.checkUser(ctx); err != nil {
			return err
		}
		l.checked = true
	}
	if l.position == "" {
		p, err := l.c.Position(ctx)
		if err != nil {
			return err
		}
		l.position, l.saved = p, p
	}
	fresh := l.position == ""
	timeout := l.poll
	if fresh {
		timeout = 0
	}
	resp, err := l.c.sync(ctx, l.position, syncFilter(), timeout)
	if err != nil {
		return err
	}
	if resp.NextBatch == "" {
		return &contract.Unavailable{}
	}
	for _, room := range l.objects() {
		if err := l.room(ctx, room, resp, fresh); err != nil {
			return err
		}
	}
	// A held room must be written down before the position moves past its messages.
	if err := l.report(ctx); err != nil {
		return err
	}
	l.position = resp.NextBatch
	if l.position != l.saved && (l.unsaved || l.now().Sub(l.savedAt) >= saveEvery) {
		if err := l.c.SavePosition(ctx, l.position); err != nil {
			return err
		}
		l.saved, l.savedAt, l.unsaved = l.position, l.now(), false
	}
	l.m.Synced(l.label(), l.now())
	return nil
}

// objects are the room objects of this connector, by name. It forgets the rooms of objects that
// are gone or name another room or pool.
func (l *Loop) objects() []contract.Room {
	rooms := slices.DeleteFunc(l.dir.Rooms(l.con.Namespace), func(r contract.Room) bool { return r.Connector != l.con.Name })
	maps.DeleteFunc(l.rooms, func(name string, _ *loopRoom) bool {
		return !slices.ContainsFunc(rooms, func(r contract.Room) bool { return r.Name == name })
	})
	for _, r := range rooms {
		old, known := l.rooms[r.Name]
		if known && old.roomID == r.RoomID && old.pool == r.PoolRef {
			continue
		}
		// A new pool does not end a hold: the messages of the room still wait.
		held := r.Held
		if known {
			held = old.held && old.roomID == r.RoomID
		}
		l.rooms[r.Name] = &loopRoom{roomID: r.RoomID, pool: r.PoolRef, held: held, members: map[string]string{}}
	}
	return rooms
}

// room brings one room up to date: join it when needed, then post what is new in it.
func (l *Loop) room(ctx context.Context, room contract.Room, resp *syncResponse, fresh bool) error {
	state := l.rooms[room.Name]
	jr := resp.Rooms.Join[room.RoomID]
	_, invited := resp.Rooms.Invite[room.RoomID]
	if _, left := resp.Rooms.Leave[room.RoomID]; left {
		state.joined, state.looked = false, l.now()
		return nil
	}
	isNew := state.looked.IsZero()
	due := isNew || l.now().Sub(state.looked) >= recheck
	joinNow := !state.joined && (due || invited || jr != nil)
	if joinNow {
		// An aborted join is no look: the next pass tries again, before a held room can be
		// written down as not joined.
		if err := l.join(ctx, room, state); err != nil {
			return err
		}
		state.looked = l.now()
	}
	if !state.joined {
		return nil
	}
	if state.held && !state.released && (due || joinNow) || isNew && !state.held {
		state.looked = l.now()
		err := l.checkPool(ctx, room)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		switch {
		case state.held:
			state.released = err == nil
		case errors.Is(err, contract.ErrOperatorNotFound):
			l.log.Warn("pool not found, room held", slog.String("room", room.Name), slog.String("pool", room.PoolRef))
			state.held = true
		}
	}
	if jr != nil {
		state.learn(jr)
	}
	if state.encrypted || state.held && !state.released {
		return nil
	}
	switch {
	case fresh || state.released || jr != nil && jr.Timeline.Limited:
		events, cutoff, err := l.catchUp(ctx, room, fresh)
		if errors.Is(err, contract.ErrForbidden) || errors.Is(err, contract.ErrMatrixNotFound) {
			state.joined = false
			return nil
		}
		if err != nil {
			return err
		}
		return l.deliver(ctx, room, state, events, cutoff)
	case jr != nil:
		return l.deliver(ctx, room, state, afterOwnJoin(jr.Timeline.Events, l.con.UserID), room.Created)
	}
	return nil
}

// join joins the room and reads what it is called. A room that refuses stays not joined; only a
// refused token and a homeserver that is down are errors.
func (l *Loop) join(ctx context.Context, room contract.Room, state *loopRoom) error {
	err := l.c.Join(ctx, room.RoomID)
	var info contract.RoomInfo
	if err == nil {
		info, err = l.c.RoomInfo(ctx, room.RoomID)
	}
	var unavailable *contract.Unavailable
	switch {
	case err == nil:
		state.joined, state.name, state.members = true, info.Name, info.Members
		state.encrypted = info.Encrypted
	case ctx.Err() != nil, errors.Is(err, contract.ErrMatrixAuth), errors.As(err, &unavailable):
		return err
	default:
		l.log.Warn("cannot join the room", slog.String("room", room.Name), slog.String("error_kind", errkind.Of(err)))
	}
	return nil
}

// checkPool asks once whether the token of the room's pool opens it; a token that does not is read
// once more.
func (l *Loop) checkPool(ctx context.Context, room contract.Room) error {
	var err error
	for range 2 {
		var token string
		if token, err = l.dir.PoolToken(ctx, room.Namespace, room.PoolRef); err == nil {
			err = l.op.Pool(ctx, token, room.Namespace, room.PoolRef)
		}
		if !errors.Is(err, contract.ErrOperatorNotFound) {
			break
		}
	}
	return err
}

// report writes the status of the rooms whose state changed. A hold is tried until it is written,
// another state is tried again after the next pass.
func (l *Loop) report(ctx context.Context) error {
	for _, name := range slices.Sorted(maps.Keys(l.rooms)) {
		state := l.rooms[name]
		reason := state.reason()
		if state.reported != nil && *state.reported == reason {
			continue
		}
		delay := backoffInitial
		for {
			err := l.st.SetRoom(ctx, l.con.Namespace, name, reason, reasonMessages[reason])
			if err == nil {
				state.reported = &reason
				break
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if _, ok := l.dir.Room(l.con.Namespace, name); !ok || reason != contract.ReasonPoolNotFound {
				l.log.Warn("cannot write the status of the room", slog.String("room", name), slog.String("error_kind", errkind.Of(err)))
				break
			}
			if err := l.wait(ctx, &delay, "cannot write the hold of a room", err); err != nil {
				return err
			}
		}
	}
	return nil
}
