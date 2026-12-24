package history

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/config"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/matrix"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/policy"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/settings"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/store"
)

const (
	crawlEvery      = 3 * time.Second
	pageMax         = 100
	retryDefault    = 60 * time.Second
	retryMax        = 600 * time.Second
	dbRetryMax      = time.Hour
	reasonComplete  = "complete"
	reasonCap       = "cap"
	reasonNotSeen   = "not_visible"
	reasonMatrixErr = "matrix_error"
)

var crawlTypes = []string{"m.room.message", "m.sticker", "m.room.redaction"}

// Crawler reads the messages from before the bot joined a room, backwards from where the sync
// begins, and stores them as history rows that never become an order. It reads one page of one
// room per tick, and at most CrawlMaxEvents events per room.
type Crawler struct {
	p       *pgxpool.Pool
	m       contract.Matrix
	id      config.Identity
	src     settings.Source
	now     func() time.Time
	log     *slog.Logger
	skipped atomic.Int64
	// dbFailures counts, per crawl, the database failures in a row; it sets the pause.
	dbFailures map[int64]int
}

// NewCrawler returns a crawler; CrawlMaxEvents 0 turns it off.
func NewCrawler(p *pgxpool.Pool, m contract.Matrix, id config.Identity, src settings.Source) *Crawler {
	return &Crawler{p: p, m: m, id: id, src: src, now: time.Now, log: slog.Default(), dbFailures: map[int64]int{}}
}

// Skipped counts the events that Postgres refused for their own data.
func (c *Crawler) Skipped() int64 { return c.skipped.Load() }

// Run crawls until ctx ends (nil) or the homeserver refuses the access token (ErrMatrixAuth).
func (c *Crawler) Run(ctx context.Context) error {
	t := time.NewTicker(crawlEvery)
	defer t.Stop()
	for {
		if err := c.tick(ctx); err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		}
	}
}

// tick moves the oldest crawl that may run by one page. Only ErrMatrixAuth and the end of ctx are
// errors: every other failure ends or defers that one crawl and leaves the others alone.
func (c *Crawler) tick(ctx context.Context) error {
	snap, err := c.src.Current(ctx) // the one snapshot of this step
	if err != nil {
		return c.dbFailure(ctx, err)
	}
	if snap.Limits().History.CrawlMaxEvents <= 0 {
		return nil
	}
	if _, err := store.EnqueueBoundCrawls(ctx, c.p); err != nil {
		return c.dbFailure(ctx, err)
	}
	crawl, err := store.NextReadyCrawl(ctx, c.p, c.now())
	if err != nil {
		return c.dbFailure(ctx, err)
	}
	if crawl == nil {
		return nil
	}
	reason, err := c.advance(ctx, snap, crawl)
	return c.settle(ctx, crawl, reason, err)
}

func (c *Crawler) dbFailure(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	c.log.Error("history crawl: database failed", slog.String("error_type", fmt.Sprintf("%T", err)))
	return nil
}

// settle records how a step ended.
func (c *Crawler) settle(ctx context.Context, crawl *store.HistoryCrawl, reason string, err error) error {
	finish := func(status, why string) error {
		if _, ferr := store.FinishCrawl(ctx, c.p, crawl.ID, status, why); ferr != nil {
			return c.dbFailure(ctx, ferr)
		}
		c.log.Info("history crawl ended", slog.String("room", crawl.RoomID), slog.String("status", status), slog.String("reason", why),
			slog.Int("events", crawl.Events), slog.Int("inserted", crawl.Inserted))
		return nil
	}
	var mxErr *matrix.Error
	var wait *contract.Unavailable
	var dbErr *databaseError
	switch {
	case err == nil && reason != "":
		delete(c.dbFailures, crawl.ID)
		return finish("done", reason)
	case err == nil:
		delete(c.dbFailures, crawl.ID)
		return nil
	case ctx.Err() != nil:
		return ctx.Err()
	case errors.Is(err, contract.ErrMatrixAuth):
		return err
	case errors.As(err, &wait) || errors.As(err, &dbErr):
		d := retryDefault
		if wait != nil && wait.RetryAfter > 0 {
			d = wait.RetryAfter
		}
		d = min(d, retryMax)
		if dbErr != nil {
			// The same failure on every try: the pause doubles, 60 s up to an hour, and never ends the crawl.
			n := c.dbFailures[crawl.ID]
			c.dbFailures[crawl.ID] = n + 1
			d = min(retryDefault<<min(n, 10), dbRetryMax)
		}
		if _, derr := store.DeferCrawl(ctx, c.p, crawl.ID, crawl.Status, c.now().Add(d)); derr != nil {
			return c.dbFailure(ctx, derr)
		}
		c.log.Warn("history crawl deferred", slog.String("room", crawl.RoomID), slog.Duration("wait", d), slog.Bool("database", dbErr != nil), slog.String("sqlstate", sqlState(err)))
		return nil
	case errors.Is(err, contract.ErrForbidden):
		return finish("done", reasonNotSeen)
	case errors.Is(err, contract.ErrMatrixNotFound), errors.As(err, &mxErr):
		return finish("failed", reasonMatrixErr)
	}
	c.log.Error("history crawl failed", slog.String("room", crawl.RoomID), slog.String("error_type", fmt.Sprintf("%T", err)))
	return finish("failed", store.CrawlInternalError)
}

// databaseError marks a failure of the database: it passes in time, so it defers a crawl and
// never ends it.
type databaseError struct{ err error }

func (e *databaseError) Error() string { return "history crawl: database: " + e.err.Error() }
func (e *databaseError) Unwrap() error { return e.err }

func dberr(err error) error {
	if err != nil {
		return &databaseError{err}
	}
	return nil
}

func db[T any](v T, err error) (T, error) { return v, dberr(err) }

// startToken is where a crawl begins: at the oldest event the sync stored, else where the sync
// begins. Without either the sync has not run yet and the crawl waits (ok is false): from the
// live edge it could take in a message that is still to become an order.
func (c *Crawler) startToken(ctx context.Context, roomID string) (token string, ok bool, err error) {
	oldest, err := db(store.OldestSyncEventID(ctx, c.p, roomID))
	if err != nil {
		return "", false, err
	}
	if oldest != "" {
		token, err := c.m.EventToken(ctx, roomID, oldest)
		switch {
		case err == nil && token != "":
			return token, true, nil
		case err != nil && !errors.Is(err, contract.ErrMatrixNotFound) && !errors.Is(err, contract.ErrForbidden):
			return "", false, err
		}
	}
	state, err := db(store.GetSyncState(ctx, c.p))
	if err != nil {
		return "", false, err
	}
	if state.NextBatch != nil && *state.NextBatch != "" {
		return *state.NextBatch, true, nil
	}
	return "", false, nil
}

// advance reads and stores one page. A reason says the crawl is over.
func (c *Crawler) advance(ctx context.Context, snap *settings.Snapshot, crawl *store.HistoryCrawl) (string, error) {
	crawlMax := snap.Limits().History.CrawlMaxEvents
	token := ""
	if crawl.Token != nil {
		token = *crawl.Token
	}
	if crawl.Status == "queued" {
		start, ready, err := c.startToken(ctx, crawl.RoomID)
		if err != nil || !ready {
			return "", err
		}
		token = start
		if _, err := db(store.StartCrawl(ctx, c.p, crawl.ID, token)); err != nil {
			return "", err
		}
		crawl.Status = "crawling"
	}
	room, err := db(store.RoomByID(ctx, c.p, crawl.RoomID))
	if err != nil {
		return "", err
	}
	limit := min(pageMax, crawlMax-crawl.Events)
	if limit <= 0 {
		return reasonCap, nil
	}
	page, err := c.m.Messages(ctx, crawl.RoomID, token, "b", limit, crawlTypes)
	if err != nil {
		return "", err
	}
	// The rules and the room settings that judge the page are those of the moment it is stored, not
	// of the moment the fetch began; the cap above was decided before the call.
	stored, err := db(c.src.Current(ctx))
	if err != nil {
		return "", err
	}
	raws := slices.Clone(page.Events)
	slices.Reverse(raws) // oldest first
	inserted := 0
	err = dberr(store.InTx(ctx, c.p, func(tx pgx.Tx) error {
		n, err := c.intake(ctx, tx, stored, room, raws)
		if err != nil {
			return err
		}
		inserted = n
		_, err = store.CrawlProgress(ctx, tx, crawl.ID, page.End, crawl.Events+max(len(raws), 1), crawl.Inserted+n)
		return err
	}))
	if err != nil {
		return "", err
	}
	crawl.Events += max(len(raws), 1)
	crawl.Inserted += inserted
	c.log.Debug("history page stored", slog.String("room", crawl.RoomID), slog.Int("events", len(raws)), slog.Int("inserted", inserted))
	switch {
	case page.End == "":
		return reasonComplete, nil
	case crawl.Events >= crawlMax:
		return reasonCap, nil
	}
	return "", nil
}

// sqlState is the SQLSTATE of a database error, "none" for one without (a lost connection).
func sqlState(err error) string {
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		return pe.Code
	}
	return "none"
}

// refused tells whether Postgres refused the data itself: SQLSTATE class 22, 23 or 54.
func refused(err error) (string, bool) {
	var pe *pgconn.PgError
	if errors.As(err, &pe) && (strings.HasPrefix(pe.Code, "22") || strings.HasPrefix(pe.Code, "23") || strings.HasPrefix(pe.Code, "54")) {
		return pe.Code, true
	}
	return "", false
}

// intake stores the events, oldest first, each in a savepoint: data that Postgres refuses is
// logged by id and SQLSTATE, counted and skipped, and the rest of the page is still stored.
func (c *Crawler) intake(ctx context.Context, tx pgx.Tx, snap *settings.Snapshot, room store.Room, raws []json.RawMessage) (int, error) {
	rules := policy.RulesOf(snap)
	anonymized := snap.Room(room.RoomID).AnonymizeNames
	inserted := 0
	for _, raw := range raws {
		sp, err := tx.Begin(ctx)
		if err != nil {
			return inserted, err
		}
		n, id, err := c.event(ctx, sp, snap, room, anonymized, rules, raw)
		if err != nil {
			_ = sp.Rollback(ctx)
			code, ok := refused(err)
			if !ok {
				return inserted, err
			}
			c.skipped.Add(1)
			c.log.Warn("history event not stored, Postgres refuses it", slog.String("room", room.RoomID), slog.String("event", id), slog.String("sqlstate", code))
			continue
		}
		if err := sp.Commit(ctx); err != nil {
			return inserted, err
		}
		inserted += n
	}
	return inserted, nil
}

// event stores one event and returns how many rows are new and the event's id for the log.
func (c *Crawler) event(ctx context.Context, tx pgx.Tx, snap *settings.Snapshot, room store.Room, anonymized bool, rules []policy.Rule, raw json.RawMessage) (int, string, error) {
	maxChars := snap.Limits().Turns.MaxInboundChars
	if red, ok := matrix.ParseRedaction(raw); ok {
		_, err := store.ApplyRedaction(ctx, tx, room.RoomID, red.Target)
		return 0, red.EventID, err
	}
	if edit, ok := matrix.ParseEdit(raw); ok {
		if c.skipSender(edit.Sender) {
			return 0, edit.EventID, nil
		}
		at := edit.At
		if at.IsZero() {
			at = c.now()
		}
		_, err := store.ApplyEdit(ctx, tx, room.RoomID, edit.Target, edit.Sender, truncate(edit.Body, maxChars), at)
		return 0, edit.EventID, err
	}
	m, perr := matrix.ParseMessage(raw)
	if errors.Is(perr, matrix.ErrNotMessage) || c.skipSender(m.Sender) {
		return 0, m.EventID, nil
	}
	m.RoomID = room.RoomID
	if m.At.IsZero() {
		m.At = c.now()
	}
	reason := store.ReasonHistory
	switch {
	case errors.Is(perr, matrix.ErrRedacted):
		reason = store.ReasonRedacted
	case errors.Is(perr, matrix.ErrUnsupported):
		reason = store.ReasonUnsupportedContent
	default:
		var name string
		err := tx.QueryRow(ctx, "SELECT COALESCE(display_name, '') FROM users WHERE user_id = $1", m.Sender).Scan(&name)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return 0, m.EventID, err
		}
		d := policy.Evaluate(subject(room, m.Sender, name, c.id.FacebookID(m.Sender)), rules, snap.Connector().DefaultPolicy)
		if !d.Allowed {
			reason = d.Reason
		}
	}
	keep := reason == store.ReasonHistory || policy.StoresBody(reason)
	if keep {
		m.Body = truncate(m.Body, maxChars)
		if anonymized && m.Media != nil {
			media := *m.Media
			media.Name = ""
			m.Media = &media
		}
	}
	isNew, err := store.StoreHistoryEvent(ctx, tx, m, reason, keep)
	if err != nil || !isNew {
		return 0, m.EventID, err
	}
	if body, at, ok := matrix.BundledEdit(raw); ok && keep {
		if _, err := store.ApplyEdit(ctx, tx, room.RoomID, m.EventID, m.Sender, truncate(body, maxChars), at); err != nil {
			return 1, m.EventID, err
		}
	}
	return 1, m.EventID, nil
}

// skipSender tells the senders whose messages are not history: the bot, its other accounts and the bridge's.
func (c *Crawler) skipSender(sender string) bool {
	return slices.Contains(c.id.SelfIDs(), sender) || slices.Contains(c.id.BridgeBots, sender)
}

func subject(room store.Room, sender, name, facebookID string) policy.Subject {
	s := policy.Subject{RoomID: room.RoomID, Encrypted: room.Encrypted, SenderID: sender, SenderName: name, SenderFacebookID: facebookID}
	if room.Kind != nil {
		s.RoomKind = *room.Kind
	}
	if room.Alias != nil {
		s.RoomAlias = *room.Alias
	}
	return s
}

// truncate cuts a text to max characters and marks the cut, as the sync does.
func truncate(body string, max int) string {
	r := []rune(body)
	if len(r) <= max {
		return body
	}
	return string(r[:max]) + " [truncated]"
}
