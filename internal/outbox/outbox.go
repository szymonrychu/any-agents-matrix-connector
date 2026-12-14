// Package outbox posts the rows of the outbound table to Matrix, the only place that does. A row
// has a fixed transaction id, so a post that is repeated after a crash or a lost answer gives
// the same event.
package outbox

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/szymonrychu/kagent-matrix-connector/internal/contract"
	"github.com/szymonrychu/kagent-matrix-connector/internal/crash"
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
)

const (
	// txnTTL is how long the homeserver remembers a transaction id; a row that was tried longer ago
	// may have been posted without us knowing, and is looked for in the room before it is posted.
	txnTTL     = 24 * time.Hour
	idle       = 3 * time.Second
	batch      = 200
	searchSize = 50
)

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
}

// New makes the outbox. It runs when w rings and every 3 seconds.
func New(p *pgxpool.Pool, m contract.Matrix, sp contract.SendPolicy, w contract.Wake, sm contract.SendMetrics) *Outbox {
	return &Outbox{p: p, m: m, sp: sp, w: w, sm: sm, now: time.Now, log: slog.Default(), period: idle}
}

// WithUserID tells the outbox the Matrix id of the bot. A row that was tried more than 24 hours
// ago is looked for among the room's latest messages from that id before it is posted again.
func (o *Outbox) WithUserID(userID string) *Outbox {
	o.user = userID
	return o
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
			o.log.Error("outbox pass failed", slog.String("error", err.Error()))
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
			o.log.Warn("send policy failed", slog.Int64("outbound", row.ID), slog.String("error", err.Error()))
			return true, false, nil
		}
		if reason != "" {
			return false, true, o.refuse(ctx, row, reason)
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
		id, found, err := o.findPosted(ctx, row)
		switch {
		case errors.Is(err, contract.ErrMatrixAuth):
			return false, false, err
		case err != nil:
			o.log.Warn("looking for an old post failed", slog.Int64("outbound", row.ID), slog.String("error", err.Error()))
			return true, false, nil
		case found:
			return false, false, o.sent(ctx, row, id)
		}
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

// findPosted looks for a post of the row among the newest messages of its room: from the bot, of
// the same text or reaction, and not the event of another row.
func (o *Outbox) findPosted(ctx context.Context, row store.Outbound) (eventID string, found bool, err error) {
	if o.user == "" {
		return "", false, nil
	}
	page, err := o.m.Messages(ctx, row.RoomID, "", "b", searchSize, []string{row.EventType})
	if err != nil {
		return "", false, err
	}
	var want struct {
		EventID string `json:"event_id"`
		Key     string `json:"key"`
	}
	if row.EventType == typeReaction {
		var rel struct {
			EventID string `json:"event_id"`
			Key     string `json:"key"`
		}
		if json.Unmarshal(row.RelatesTo, &rel) != nil {
			return "", false, nil
		}
		want.EventID, want.Key = rel.EventID, rel.Key
	}
	for _, raw := range page.Events {
		var e struct {
			EventID string `json:"event_id"`
			Sender  string `json:"sender"`
			Type    string `json:"type"`
			Content struct {
				Body      string `json:"body"`
				RelatesTo struct {
					EventID string `json:"event_id"`
					Key     string `json:"key"`
				} `json:"m.relates_to"`
			} `json:"content"`
		}
		if json.Unmarshal(raw, &e) != nil || e.Sender != o.user || e.Type != row.EventType {
			continue
		}
		same := e.Content.Body == row.Body
		if row.EventType == typeReaction {
			same = e.Content.RelatesTo.EventID == want.EventID && e.Content.RelatesTo.Key == want.Key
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
	return "", false, nil
}
