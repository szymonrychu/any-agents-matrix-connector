package roomreq

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/bridge"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/config"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/crash"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/settings"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/store"
)

const (
	acceptEvent = "com.beeper.accept_message_request"
	// acceptFirstN is the n of the accept event: n 0 of the request is the notice to the owner.
	acceptFirstN = 1
	tickEvery    = 3 * time.Second
	joinWait     = 10 * time.Minute
	// rateLimitWait is the wait after a 429 that names none.
	rateLimitWait = 5 * time.Second

	reasonUnclear     = "unclear"
	reasonNoBridge    = "bridge_unconfigured"
	reasonNoMatch     = "no_match"
	reasonJoinPending = "join_pending"
	reasonNotARequest = "not_a_message_request"
	reasonRoomLeft    = "room_left"
	reasonJoinTimeout = "join_timeout"
	reasonRoomUnknown = "room_unknown"
	membershipInvite  = "invite"
)

// Worker carries out the requests: it asks the bridge about names, and does what the owner
// confirmed. It never posts: the accept event is a row of the outbox, like every other post.
type Worker struct {
	p         *pgxpool.Pool
	b         *bridge.Client
	m         contract.Matrix
	cfg       config.RoomRequests
	src       settings.Source
	log       *slog.Logger
	recovered bool
	now       func() time.Time
	notBefore map[int64]time.Time // requests to try again later, by Retry-After; lost on a restart
}

// NewWorker makes the worker. A nil or unconfigured bridge fails the requests that need it.
func NewWorker(p *pgxpool.Pool, b *bridge.Client, m contract.Matrix, cfg config.RoomRequests, src settings.Source) *Worker {
	return &Worker{p: p, b: b, m: m, cfg: cfg, src: src, log: slog.Default().With("part", "roomreq"), now: time.Now, notBefore: map[int64]time.Time{}}
}

// Run works until the context ends, every 3 s. A refused Matrix token ends it with the error.
func (w *Worker) Run(ctx context.Context) error {
	t := time.NewTicker(tickEvery)
	defer t.Stop()
	for {
		if err := w.tick(ctx); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
		}
	}
}

// tick does one round. Its error is a refused token or a lost database; any other trouble stays
// with the request that had it.
func (w *Worker) tick(ctx context.Context) error {
	if !w.recovered {
		if err := w.recoverRows(ctx); err != nil {
			return err
		}
		w.recovered = true
	}
	if err := w.settleCreating(ctx); err != nil {
		return err
	}
	if err := w.resolve(ctx); err != nil {
		return err
	}
	return w.execute(ctx)
}

// recoverRows puts the requests a stopped process left in working back to confirmed. A working
// request has changed nothing yet: a room is made only from creating, which is stored first.
func (w *Worker) recoverRows(ctx context.Context) error {
	rows, err := store.RoomRequests(ctx, w.p, store.RequestWorking)
	if err != nil {
		return err
	}
	for _, r := range rows {
		if _, err := store.MoveRoomRequest(ctx, w.p, r.ID, store.RequestWorking, store.RequestConfirmed, store.RequestMove{}); err != nil {
			return err
		}
		w.log.Info("room request requeued after a restart", "request", r.ID)
	}
	return nil
}

func (w *Worker) bridgeReady() bool { return w.b != nil && w.b.Configured() }

// fatal reports whether err ends the worker: the token is refused or the caller is shutting down.
func fatal(ctx context.Context, err error) bool {
	return errors.Is(err, contract.ErrMatrixAuth) || ctx.Err() != nil
}

func unavailable(err error) bool {
	var u *contract.Unavailable
	return errors.As(err, &u)
}

// move changes the status of a request; the first return says it moved.
func (w *Worker) move(ctx context.Context, id int64, from, to string, m store.RequestMove) error {
	if _, err := store.MoveRoomRequest(ctx, w.p, id, from, to, m); err != nil {
		return err
	}
	if to == store.RequestFailed {
		w.log.Info("room request failed", "request", id, "reason", m.Reason)
	}
	return nil
}

// Resolving names through the bridge.

func (w *Worker) resolve(ctx context.Context) error {
	rows, err := store.RoomRequests(ctx, w.p, store.RequestResolving)
	if err != nil {
		return err
	}
	for _, row := range rows {
		if !w.bridgeReady() {
			if err := w.move(ctx, row.ID, store.RequestResolving, store.RequestFailed, store.RequestMove{Reason: reasonNoBridge}); err != nil {
				return err
			}
			continue
		}
		found, err := w.b.SearchUsers(ctx, deref(row.Target))
		var be *bridge.Error
		switch {
		case ctx.Err() != nil:
			return ctx.Err()
		case bridge.IsUnavailable(err):
			w.log.Warn("bridge search unavailable", "request", row.ID)
			continue
		case errors.As(err, &be):
			if err := w.move(ctx, row.ID, store.RequestResolving, store.RequestFailed, store.RequestMove{Reason: "bridge_error: " + be.Code}); err != nil {
				return err
			}
			continue
		case err != nil:
			return err
		}
		if err := w.settleName(ctx, row, found); err != nil {
			return err
		}
	}
	return nil
}

// settleName moves a resolving request on by what the bridge found: the exact matches of the
// name when there are any, else every result.
func (w *Worker) settleName(ctx context.Context, row store.RoomRequest, found []bridge.User) error {
	wanted := strings.ToLower(deref(row.Target))
	var matches []bridge.User
	for _, u := range found {
		if strings.ToLower(u.Name) == wanted {
			matches = append(matches, u)
		}
	}
	if len(matches) == 0 {
		matches = found
	}
	snap, err := w.src.Current(ctx)
	if err != nil {
		return err
	}
	return store.InTx(ctx, w.p, func(tx pgx.Tx) error {
		var ok bool
		var err error
		switch len(matches) {
		case 0:
			ok, err = store.MoveRoomRequest(ctx, tx, row.ID, store.RequestResolving, store.RequestFailed, store.RequestMove{Reason: reasonNoMatch})
		case 1:
			ok, err = store.ResolveRoomRequest(ctx, tx, row.ID, "facebook", matches[0].ID, matches[0].Name)
		default:
			cands := make([]candidate, len(matches))
			for i, u := range matches {
				cands[i] = candidate{DisplayName: u.Name, FacebookID: &matches[i].ID}
				if u.MXID != "" {
					cands[i].UserID = &matches[i].MXID
				}
			}
			var raw []byte
			if raw, err = json.Marshal(cands); err == nil {
				ok, err = store.SetRequestCandidates(ctx, tx, row.ID, raw)
			}
		}
		if err != nil || !ok || len(matches) == 0 {
			return err
		}
		updated, err := store.RoomRequestByID(ctx, tx, row.ID)
		if err != nil {
			return err
		}
		w.log.Info("room request resolved", "request", row.ID, "matches", len(matches))
		return notifyOwner(ctx, tx, snap.Connector().OwnerRoom, w.cfg.PagePublicURL, *updated)
	})
}

// Carrying out the confirmed requests.

func (w *Worker) execute(ctx context.Context) error {
	rows, err := store.ClaimRoomRequests(ctx, w.p, store.RequestConfirmed, store.RequestWorking)
	if err != nil {
		return err
	}
	for i, row := range rows {
		if at, wait := w.notBefore[row.ID]; wait && w.now().Before(at) {
			if err := w.retry(ctx, row); err != nil {
				return err
			}
			continue
		}
		delete(w.notBefore, row.ID)
		if err := w.run(ctx, row); err != nil {
			// The rest are still working, and a stopped worker runs them again from confirmed.
			for _, left := range rows[i:] {
				if _, merr := store.MoveRoomRequest(context.WithoutCancel(ctx), w.p, left.ID, store.RequestWorking, store.RequestConfirmed, store.RequestMove{}); merr != nil {
					err = errors.Join(err, merr)
				}
			}
			return err
		}
	}
	return nil
}

func (w *Worker) done(ctx context.Context, row store.RoomRequest, roomID, reason string) error {
	if err := w.move(ctx, row.ID, store.RequestWorking, store.RequestDone, store.RequestMove{RoomID: roomID, Reason: reason}); err != nil {
		return err
	}
	w.log.Info("room request done", "request", row.ID, "reason", reason)
	return nil
}

func (w *Worker) fail(ctx context.Context, row store.RoomRequest, from, reason string) error {
	return w.move(ctx, row.ID, from, store.RequestFailed, store.RequestMove{Reason: reason})
}

// retry puts a working request back to confirmed: it runs again on the next round.
func (w *Worker) retry(ctx context.Context, row store.RoomRequest) error {
	return w.move(ctx, row.ID, store.RequestWorking, store.RequestConfirmed, store.RequestMove{})
}

// run carries out one working request. A returned error ends the worker; the request itself is
// then back in confirmed.
func (w *Worker) run(ctx context.Context, row store.RoomRequest) error {
	switch {
	case row.Action == "accept":
		return w.accept(ctx, row)
	case row.Action == "invite":
		return w.invite(ctx, row)
	case deref(row.TargetKind) == "facebook":
		return w.openFacebook(ctx, row)
	}
	return w.openMatrix(ctx, row)
}

// matrixFailed turns a refusal of Matrix into the end of the request, the retry of it, or the
// error that ends the worker.
func (w *Worker) matrixFailed(ctx context.Context, row store.RoomRequest, err error) error {
	switch {
	case fatal(ctx, err):
		if merr := w.retry(context.WithoutCancel(ctx), row); merr != nil {
			return errors.Join(err, merr)
		}
		return err
	case unavailable(err):
		w.log.Warn("matrix unavailable", "request", row.ID)
		return w.retry(ctx, row)
	case errors.Is(err, contract.ErrForbidden):
		return w.fail(ctx, row, store.RequestWorking, "matrix_error: forbidden")
	case errors.Is(err, contract.ErrMatrixNotFound):
		return w.fail(ctx, row, store.RequestWorking, "matrix_error: not_found")
	}
	return w.fail(ctx, row, store.RequestWorking, "matrix_error: refused")
}

func (w *Worker) openFacebook(ctx context.Context, row store.RoomRequest) error {
	if !w.bridgeReady() {
		return w.fail(ctx, row, store.RequestWorking, reasonNoBridge)
	}
	user, err := w.b.CreateDM(ctx, deref(row.Target))
	var be *bridge.Error
	switch {
	case ctx.Err() != nil:
		return errors.Join(ctx.Err(), w.retry(context.WithoutCancel(ctx), row))
	case bridge.IsUnavailable(err):
		w.log.Warn("bridge unavailable", "request", row.ID)
		return w.retry(ctx, row)
	case errors.As(err, &be):
		return w.fail(ctx, row, store.RequestWorking, "bridge_error: "+be.Code)
	case err != nil:
		return errors.Join(err, w.retry(ctx, row))
	case user.DMRoom == "":
		return w.fail(ctx, row, store.RequestWorking, "bridge_error: no_dm_room")
	}
	// The portal is made and the request is done with it. The bridge invites the bot, which joins
	// now; when the invite has not arrived yet the room is the owner's to allow, and then the sync
	// joins it.
	if err := w.m.Join(ctx, user.DMRoom); err != nil {
		if fatal(ctx, err) {
			return errors.Join(err, w.retry(context.WithoutCancel(ctx), row))
		}
		w.log.Info("join of the new portal failed", "request", row.ID)
		return w.done(ctx, row, user.DMRoom, reasonJoinPending)
	}
	return w.done(ctx, row, user.DMRoom, "")
}

// openMatrix makes a direct room with a Matrix user. Making the room is the one call that must
// not be repeated: a second room would be a second chat. So the request is first searched for
// among the direct rooms, then stored as creating, and only then made. From creating a request
// never goes back; settleCreating looks for the room instead.
func (w *Worker) openMatrix(ctx context.Context, row store.RoomRequest) error {
	target := deref(row.Target)
	existing, found, err := w.m.FindDM(ctx, target)
	if err != nil {
		return w.matrixFailed(ctx, row, err)
	}
	if found {
		return w.done(ctx, row, existing, "")
	}
	if ok, err := store.MoveRoomRequest(ctx, w.p, row.ID, store.RequestWorking, store.RequestCreating, store.RequestMove{}); err != nil || !ok {
		return err
	}
	roomID, err := w.m.CreateDM(ctx, target)
	if err != nil {
		return w.createFailed(ctx, row, err)
	}
	crash.Point("after-create-room")
	return w.finishCreating(ctx, row.ID, roomID, "")
}

// createFailed settles a request whose createRoom did not answer with a room. A refusal (4xx)
// made nothing: the request fails. A refused token made nothing either: it is confirmed again.
// A 429 made nothing either (a 5xx with Retry-After may come from a proxy after the room was made): the
// request waits that long and is tried again. Anything else (a 5xx, a lost answer) may have made the room: it is looked
// for once.
func (w *Worker) createFailed(ctx context.Context, row store.RoomRequest, err error) error {
	var u *contract.Unavailable
	switch {
	case errors.Is(err, contract.ErrMatrixAuth):
		if _, merr := store.MoveRoomRequest(context.WithoutCancel(ctx), w.p, row.ID, store.RequestCreating, store.RequestConfirmed, store.RequestMove{}); merr != nil {
			return errors.Join(err, merr)
		}
		return err
	case ctx.Err() != nil:
		return ctx.Err() // stays creating: the next start looks for the room
	case !errors.As(err, &u):
		reason := "matrix_error: refused"
		if errors.Is(err, contract.ErrForbidden) {
			reason = "matrix_error: forbidden"
		}
		return w.fail(ctx, row, store.RequestCreating, reason)
	}
	if u.RateLimited {
		w.notBefore[row.ID] = w.now().Add(cmp.Or(u.RetryAfter, rateLimitWait))
		w.log.Info("room request waits for the homeserver", "request", row.ID)
		return w.move(ctx, row.ID, store.RequestCreating, store.RequestConfirmed, store.RequestMove{})
	}
	return w.lookForRoom(ctx, row)
}

// settleCreating looks for the room of every request a stopped process left in creating.
func (w *Worker) settleCreating(ctx context.Context) error {
	rows, err := store.RoomRequests(ctx, w.p, store.RequestCreating)
	if err != nil {
		return err
	}
	for _, row := range rows {
		if err := w.lookForRoom(ctx, row); err != nil {
			return err
		}
	}
	return nil
}

// lookForRoom ends a creating request: with the direct room that exists, or as failed with the
// reason unclear when none is found. It never makes a room. A homeserver that cannot answer leaves
// the request in creating until it can.
func (w *Worker) lookForRoom(ctx context.Context, row store.RoomRequest) error {
	roomID, found, err := w.m.FindDM(ctx, deref(row.Target))
	switch {
	case fatal(ctx, err):
		return err
	case err != nil:
		w.log.Warn("room of a creating request not found yet", "request", row.ID)
		return nil
	case !found:
		return w.fail(ctx, row, store.RequestCreating, reasonUnclear)
	}
	return w.finishCreating(ctx, row.ID, roomID, "")
}

func (w *Worker) finishCreating(ctx context.Context, id int64, roomID, reason string) error {
	if err := w.move(ctx, id, store.RequestCreating, store.RequestDone, store.RequestMove{RoomID: roomID, Reason: reason}); err != nil {
		return err
	}
	w.log.Info("room request done", "request", id)
	return nil
}

// invite invites the user into the room. The invite is not repeated by the client after a 5xx,
// but inviting twice makes no second chat: the next round asks again. A user who is in the room
// already makes the homeserver refuse; then the request is done when the directory has the user
// in the room.
func (w *Worker) invite(ctx context.Context, row store.RoomRequest) error {
	roomID, target := deref(row.RoomID), deref(row.Target)
	err := w.m.Invite(ctx, roomID, target)
	if errors.Is(err, contract.ErrForbidden) && w.isMember(ctx, roomID, target) {
		err = nil
	}
	if err != nil {
		return w.matrixFailed(ctx, row, err)
	}
	return w.done(ctx, row, roomID, "")
}

func (w *Worker) isMember(ctx context.Context, roomID, userID string) bool {
	members, err := store.RoomMembers(ctx, w.p, roomID)
	if err != nil {
		return false
	}
	for _, m := range members {
		if m.UserID == userID && (m.Membership == "join" || m.Membership == membershipInvite) {
			return true
		}
	}
	return false
}

// accept queues the accept event of a message request. The owner's decision covers joining the
// room, so an invite is joined here; the event is queued once the sync has recorded the join.
func (w *Worker) accept(ctx context.Context, row store.RoomRequest) error {
	roomID := deref(row.RoomID)
	room, err := store.RoomByID(ctx, w.p, roomID)
	if errors.Is(err, pgx.ErrNoRows) {
		return w.fail(ctx, row, store.RequestWorking, reasonRoomUnknown)
	}
	if err != nil {
		return errors.Join(err, w.retry(context.WithoutCancel(ctx), row))
	}
	switch room.Membership {
	case "invite":
		if row.DecidedAt != nil && time.Since(*row.DecidedAt) > joinWait {
			return w.fail(ctx, row, store.RequestWorking, reasonJoinTimeout)
		}
		if err := w.m.Join(ctx, roomID); err != nil {
			return w.matrixFailed(ctx, row, err)
		}
		return w.retry(ctx, row)
	case "join":
	default:
		return w.fail(ctx, row, store.RequestWorking, reasonRoomLeft)
	}
	if !room.MessageRequest {
		return w.done(ctx, row, roomID, reasonNotARequest)
	}
	return store.InTx(ctx, w.p, func(tx pgx.Tx) error {
		queued, err := w.acceptQueued(ctx, tx, row.ID)
		if err != nil {
			return err
		}
		if !queued {
			if _, err := store.AddOutbound(ctx, tx, store.NewOutbound{
				RoomID: roomID, Kind: "notice", EventType: acceptEvent, RequestID: row.ID, FirstN: acceptFirstN, Chunks: []string{""},
			}); err != nil {
				return err
			}
		}
		_, err = store.MoveRoomRequest(ctx, tx, row.ID, store.RequestWorking, store.RequestDone, store.RequestMove{RoomID: roomID})
		return err
	})
}

// acceptQueued tells whether the accept event of the request is queued already.
func (w *Worker) acceptQueued(ctx context.Context, tx pgx.Tx, id int64) (bool, error) {
	var n int
	err := tx.QueryRow(ctx, "SELECT count(*) FROM outbound WHERE txn_id = $1", fmt.Sprintf("kmc-d%d-%d", id, acceptFirstN)).Scan(&n)
	return n > 0, err
}
