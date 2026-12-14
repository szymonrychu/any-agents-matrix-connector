// Package outbox posts the rows of the outbound table to Matrix, the only place that does. A row
// has a fixed transaction id, so a post that is repeated after a crash or a lost answer gives
// the same event.
package outbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/szymonrychu/kagent-matrix-connector/internal/anonymize"
	"github.com/szymonrychu/kagent-matrix-connector/internal/contract"
	"github.com/szymonrychu/kagent-matrix-connector/internal/crash"
	"github.com/szymonrychu/kagent-matrix-connector/internal/policy"
	"github.com/szymonrychu/kagent-matrix-connector/internal/store"
)

// The event types the outbox sends.
const (
	typeMessage  = "m.room.message"
	typeReaction = "m.reaction"
	// AcceptEvent accepts the message request of a room; its content is {}.
	AcceptEvent = "com.beeper.accept_message_request"
)

// The reasons that end a row.
const (
	reasonUnknownType = "unknown_event_type"
	reasonForbidden   = "forbidden"
	reasonRejected    = "rejected"
	reasonFileGone    = "file_unavailable"
	reasonTooLarge    = "too_large_for_homeserver"
	reasonUpload      = "upload_failed"
	// reasonUnclear ends a row whose old post could not be searched for in time: it may be in the
	// room already, and posting it again could show it twice.
	reasonUnclear = "unclear"
)

const (
	// txnTTL is how long the homeserver remembers a transaction id; a row that was tried longer ago
	// may have been posted without us knowing, and is looked for in the room before it is posted.
	txnTTL     = 24 * time.Hour
	idle       = 3 * time.Second
	batch      = 200
	searchSize = 50
	// searchPages bounds the look for a lost post: 100 pages of 50 messages. A room with more
	// traffic than that in the time since the first try keeps the row pending.
	searchPages = 100
	// clockSkew is how far before the first try a post of the same row may be dated.
	clockSkew = 5 * time.Minute
	// A search that fails is repeated after searchPause, doubling to searchPauseMax, with no call
	// in between; searchGiveUp after the first failure the row ends as unclear.
	searchPause    = 30 * time.Second
	searchPauseMax = 10 * time.Minute
	searchGiveUp   = 2 * time.Hour
)

// searchState is what the outbox remembers of a row whose search for an old post failed. It lives
// in memory: the schema has no field for it, so after a restart the two hours count again from
// the first failed search of the new process.
type searchState struct {
	first, next time.Time
	pause       time.Duration
}

// Outbox posts the pending rows, oldest first. The rows of one room keep their order: when one
// cannot be posted for now, the later rows of that room wait.
type Outbox struct {
	p      *pgxpool.Pool
	m      contract.Matrix
	sp     contract.SendPolicy
	w      contract.Wake
	sm     contract.SendMetrics
	now    func() time.Time
	user   string
	log    *slog.Logger
	period time.Duration

	searches map[int64]*searchState // by outbound id; touched by the one loop only
	unclear  atomic.Int64
}

// Unclear counts the rows that ended as unclear since the start of the process. Task 12 exposes
// it as kmc_outbound_unclear_total, 0 from the start.
func (o *Outbox) Unclear() int64 { return o.unclear.Load() }

// SetClock replaces the clock; for tests.
func (o *Outbox) SetClock(now func() time.Time) { o.now = now }

// New makes the outbox. userID is the Matrix id of the bot: a row that was first tried more than
// 24 hours ago may have been posted without us knowing, and is looked for among the messages
// from that id before it is posted again. Without a user id no such row is ever posted again.
// It runs when w rings and every 3 seconds.
func New(p *pgxpool.Pool, m contract.Matrix, sp contract.SendPolicy, w contract.Wake, sm contract.SendMetrics, userID string) (*Outbox, error) {
	if userID == "" {
		return nil, errors.New("outbox: the Matrix user id of the bot is empty")
	}
	return &Outbox{p: p, m: m, sp: sp, w: w, sm: sm, now: time.Now, user: userID, log: slog.Default(), period: idle,
		searches: map[int64]*searchState{}}, nil
}

// errKind names an error for the log without its text, which can hold what a homeserver sent: the
// SQLSTATE of a database error, the text of a fixed sentinel, the type of anything else.
func errKind(err error) string {
	var pg *pgconn.PgError
	switch {
	case errors.As(err, &pg):
		return "sqlstate " + pg.Code
	case errors.Is(err, contract.ErrMatrixAuth):
		return contract.ErrMatrixAuth.Error()
	case errors.Is(err, contract.ErrForbidden):
		return contract.ErrForbidden.Error()
	case errors.Is(err, contract.ErrMatrixNotFound):
		return contract.ErrMatrixNotFound.Error()
	case errors.Is(err, errSearchIncomplete):
		return errSearchIncomplete.Error()
	}
	return fmt.Sprintf("%T", err)
}

// Run posts until ctx ends (it returns nil then). A refused token ends it with
// contract.ErrMatrixAuth.
func (o *Outbox) Run(ctx context.Context) error {
	t := time.NewTicker(o.period)
	defer t.Stop()
	for {
		err := o.Once(ctx)
		switch {
		case ctx.Err() != nil:
			return nil
		case errors.Is(err, contract.ErrMatrixAuth):
			o.log.Error("matrix token refused")
			return err
		case err != nil:
			o.log.Error("outbox pass failed", slog.String("error_kind", errKind(err)))
		}
		select {
		case <-ctx.Done():
			return nil
		case <-o.w:
		case <-t.C:
		}
	}
}

// Once makes one pass over the pending rows.
func (o *Outbox) Once(ctx context.Context) error {
	rows, err := store.PendingOutbound(ctx, o.p, batch)
	if err != nil {
		return err
	}
	blocked := map[string]bool{}
	refused := map[int64]bool{}
	var firstErr error
	for _, row := range rows {
		if blocked[row.RoomID] || (row.SendID != nil && refused[*row.SendID]) {
			continue
		}
		wait, refusedSend, err := o.post(ctx, row)
		switch {
		case errors.Is(err, contract.ErrMatrixAuth) || ctx.Err() != nil:
			return err
		case err != nil:
			firstErr = errors.Join(firstErr, err)
			blocked[row.RoomID] = true
		case wait:
			blocked[row.RoomID] = true
		case refusedSend && row.SendID != nil:
			refused[*row.SendID] = true
		}
	}
	return errors.Join(firstErr, o.settle(ctx))
}

// settle ends the sends whose rows have ended and drops the bytes of files whose send has.
func (o *Outbox) settle(ctx context.Context) error {
	return store.InTx(ctx, o.p, func(tx pgx.Tx) error {
		if _, err := store.SettleSends(ctx, tx); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `
			UPDATE send_files SET data = NULL
			WHERE data IS NOT NULL AND send_id IN (SELECT id FROM sends WHERE status IN ('sent', 'failed', 'refused'))`)
		return err
	})
}

// post tries one row. wait says that the row stays pending and the later rows of its room wait
// with it; refusedSend that the send of the row was refused with all its rows.
func (o *Outbox) post(ctx context.Context, row store.Outbound) (wait, refusedSend bool, err error) {
	if row.EventType != typeMessage && row.EventType != typeReaction && row.EventType != AcceptEvent {
		return false, false, o.fail(ctx, row, reasonUnknownType)
	}
	if row.Kind != "notice" {
		reason, err := o.sp.AgentMaySend(ctx, o.p, row.RoomID)
		if err != nil {
			o.log.Warn("send policy failed", slog.Int64("outbound", row.ID), slog.String("error_kind", errKind(err)))
			return true, false, nil
		}
		// Pause means no new turns: a message that was accepted while its run was open is still
		// posted. Deny rules and everything else still refuse it.
		if reason != "" && reason != policy.ReasonRoomPaused {
			return false, true, o.refuse(ctx, row, reason)
		}
	}
	if row.Kind == "agent" {
		// The flag or a name can change while a row waits: ask again right before the post, and
		// before a file is uploaded. The body of a file row is its name.
		refused, err := o.disclosesNames(ctx, row)
		if err != nil {
			o.log.Warn("room settings failed", slog.Int64("outbound", row.ID), slog.String("error_kind", errKind(err)))
			return true, false, nil
		}
		if refused {
			return false, true, o.refuse(ctx, row, anonymize.Refusal)
		}
	}
	content, failure, err := o.content(ctx, row)
	switch {
	case err != nil:
		return false, false, err
	case failure == retryLater:
		return true, false, nil
	case failure != "":
		return false, false, o.fail(ctx, row, failure)
	}
	if row.EventID == nil && store.OutboundAged(row, o.now(), txnTTL) {
		st := o.searches[row.ID]
		if st != nil && o.now().Before(st.next) {
			return true, false, nil // no call before the next try
		}
		id, found, err := o.findPosted(ctx, row)
		switch {
		case errors.Is(err, contract.ErrMatrixAuth):
			return false, false, err
		case err != nil:
			return o.searchFailed(ctx, row, st, err)
		case found:
			delete(o.searches, row.ID)
			return false, false, o.sent(ctx, row, id)
		}
		delete(o.searches, row.ID)
	}
	if err := store.MarkOutboundTried(ctx, o.p, row.ID); err != nil {
		return false, false, err
	}
	eventID, err := o.m.Send(ctx, row.RoomID, row.EventType, row.TxnID, content)
	var unavailable *contract.Unavailable
	switch {
	case err == nil:
		crash.Point("after-outbox-post")
		return false, false, o.sent(ctx, row, eventID)
	case errors.Is(err, contract.ErrMatrixAuth) || ctx.Err() != nil:
		return false, false, err
	case errors.As(err, &unavailable):
		o.log.Warn("matrix unavailable, the row stays pending", slog.Int64("outbound", row.ID))
		return true, false, nil
	case errors.Is(err, contract.ErrForbidden):
		return false, false, o.fail(ctx, row, reasonForbidden)
	default:
		o.log.Warn("matrix rejected a row", slog.Int64("outbound", row.ID))
		return false, false, o.fail(ctx, row, reasonRejected)
	}
}

func (o *Outbox) sent(ctx context.Context, row store.Outbound, eventID string) error {
	ok, err := store.MarkOutboundSent(ctx, o.p, row.ID, eventID)
	if ok {
		o.sm.Sent("sent")
		o.log.Info("posted", slog.Int64("outbound", row.ID), slog.String("kind", row.Kind))
	}
	return err
}

func (o *Outbox) fail(ctx context.Context, row store.Outbound, reason string) error {
	ok, err := store.MarkOutboundFailed(ctx, o.p, row.ID, reason)
	if ok {
		o.sm.Sent("failed")
		o.log.Info("row failed", slog.Int64("outbound", row.ID), slog.String("kind", row.Kind), slog.String("reason", reason))
	}
	return err
}

// refuse ends a row the policy no longer allows. A row of a send takes the whole send with it.
func (o *Outbox) refuse(ctx context.Context, row store.Outbound, reason string) error {
	if row.SendID == nil {
		return o.fail(ctx, row, reason)
	}
	err := store.InTx(ctx, o.p, func(tx pgx.Tx) error { return store.RefuseSend(ctx, tx, *row.SendID, reason) })
	if err == nil {
		o.sm.Sent("refused")
		o.log.Info("send refused", slog.Int64("send", *row.SendID), slog.String("reason", reason))
	}
	return err
}

// retryLater is the failure of content that leaves the row pending.
const retryLater = "retry"

// content builds the event content of a row. A failure is the reason the row ends with.
func (o *Outbox) content(ctx context.Context, row store.Outbound) (content json.RawMessage, failure string, err error) {
	switch {
	case row.EventType == AcceptEvent:
		return json.RawMessage(`{}`), "", nil
	case row.FilePosition != nil:
		return o.fileContent(ctx, row)
	}
	body := map[string]any{}
	switch row.EventType {
	case typeMessage:
		body["msgtype"] = "m.text"
		body["body"] = row.Body
	case typeReaction:
		if row.RelatesTo == nil {
			return nil, reasonRejected, nil
		}
	}
	if row.RelatesTo != nil {
		body["m.relates_to"] = json.RawMessage(row.RelatesTo)
	}
	out, err := json.Marshal(body)
	return out, "", err
}

// errSearchIncomplete says that the room could not be searched back to the first try.
var errSearchIncomplete = errors.New("the room was not searched back to the first try")

// searchFailed keeps the row pending with a growing pause, and ends it as unclear two hours after
// the first failed search. The rows of the room behind it wait meanwhile; other rooms do not.
func (o *Outbox) searchFailed(ctx context.Context, row store.Outbound, st *searchState, err error) (wait, refusedSend bool, _ error) {
	now := o.now()
	if st == nil {
		st = &searchState{first: now, pause: searchPause}
		o.searches[row.ID] = st
	}
	if now.Sub(st.first) >= searchGiveUp {
		delete(o.searches, row.ID)
		o.unclear.Add(1)
		o.log.Warn("old row ended as unclear", slog.Int64("outbound", row.ID), slog.Int64("send", sendID(row)))
		return false, false, o.fail(ctx, row, reasonUnclear)
	}
	st.next = now.Add(st.pause)
	st.pause = min(st.pause*2, searchPauseMax)
	o.log.Warn("the search for an old post failed, the row stays pending", slog.Int64("outbound", row.ID), slog.String("error_kind", errKind(err)))
	return true, false, nil
}

func sendID(row store.Outbound) int64 {
	if row.SendID == nil {
		return 0
	}
	return *row.SendID
}

// disclosesNames says that the room hides names and the text, caption or file name of the row has
// a pseudonym in it.
func (o *Outbox) disclosesNames(ctx context.Context, row store.Outbound) (bool, error) {
	settings, err := store.RoomSettingsFor(ctx, o.p, row.RoomID)
	if err != nil || !settings.AnonymizeNames {
		return false, err
	}
	return len(anonymize.Disclosed(row.Body)) > 0, nil
}

// findPosted looks for a post of the row in its room, paging back from the newest message to the
// time of the first try: from the bot, of the same text or reaction, dated at or after the first
// try (less a few minutes of clock difference), and not the event of another row. An error means
// that it could not look that far, and the row must not be posted.
func (o *Outbox) findPosted(ctx context.Context, row store.Outbound) (eventID string, found bool, err error) {
	if o.user == "" || row.FirstTryAt == nil {
		return "", false, errors.New("no bot user id to search with")
	}
	since := row.FirstTryAt.Add(-clockSkew).UnixMilli()
	var wantEvent, wantKey string
	if row.EventType == typeReaction {
		var rel struct {
			EventID string `json:"event_id"`
			Key     string `json:"key"`
		}
		if json.Unmarshal(row.RelatesTo, &rel) != nil {
			return "", false, errors.New("the reaction has no relation to search for")
		}
		wantEvent, wantKey = rel.EventID, rel.Key
	}
	from := ""
	for range searchPages {
		page, err := o.m.Messages(ctx, row.RoomID, from, "b", searchSize, []string{row.EventType})
		if err != nil {
			return "", false, err
		}
		for _, raw := range page.Events {
			var e struct {
				EventID string `json:"event_id"`
				Sender  string `json:"sender"`
				Type    string `json:"type"`
				TS      int64  `json:"origin_server_ts"`
				Content struct {
					Body      string `json:"body"`
					RelatesTo struct {
						EventID string `json:"event_id"`
						Key     string `json:"key"`
					} `json:"m.relates_to"`
				} `json:"content"`
			}
			if json.Unmarshal(raw, &e) != nil {
				continue
			}
			if e.TS == 0 {
				continue // no time: not evidence that the search has passed the first try
			}
			if e.TS < since {
				return "", false, nil // everything from here on is older than the first try
			}
			if e.Sender != o.user || e.Type != row.EventType {
				continue
			}
			same := e.Content.Body == row.Body
			if row.EventType == typeReaction {
				same = e.Content.RelatesTo.EventID == wantEvent && e.Content.RelatesTo.Key == wantKey
			}
			if !same {
				continue
			}
			taken, err := store.OutboundEventTaken(ctx, o.p, e.EventID)
			if err != nil {
				return "", false, err
			}
			if !taken {
				return e.EventID, true, nil
			}
		}
		if page.End == "" {
			return "", false, nil // the start of the room
		}
		from = page.End
	}
	return "", false, errSearchIncomplete
}
