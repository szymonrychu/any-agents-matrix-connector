// Package turns decides when the agent of a room starts to work, with which messages, and
// follows the turn to its end. Every step is stored before the next one starts, so a new process
// goes on where the old one stopped, and a message never starts two turns. The package posts
// nothing itself: questions and the error sentence go through the outbox, and the final text of a
// turn goes nowhere.
package turns

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/szymonrychu/kagent-matrix-connector/internal/anonymize"
	"github.com/szymonrychu/kagent-matrix-connector/internal/config"
	"github.com/szymonrychu/kagent-matrix-connector/internal/contract"
	"github.com/szymonrychu/kagent-matrix-connector/internal/store"
)

const (
	// period is how often the engine looks for work without a ring, and the wait before a call
	// to kagent is tried again.
	period = 3 * time.Second
	// logEvery is how often a run says that kagent cannot be reached.
	logEvery = time.Minute
)

// clock is the time of the engine. NewTimer returns the channel of a timer and how to stop it.
type clock interface {
	Now() time.Time
	NewTimer(d time.Duration) (c <-chan time.Time, stop func() bool)
}

type realClock struct{}

func (realClock) Now() time.Time { return time.Now() }

func (realClock) NewTimer(d time.Duration) (<-chan time.Time, func() bool) {
	t := time.NewTimer(d)
	return t.C, t.Stop
}

// Engine runs the turns of all rooms.
type Engine struct {
	p             *pgxpool.Pool
	k             contract.Kagent
	m             contract.Matrix
	cfg           config.Turns
	defaultPolicy string // MATRIX_DEFAULT_POLICY, for the access rules at claim
	inbox, outbox contract.Wake
	tm            contract.TurnMetrics
	labels        *anonymize.Labeler
	clk           clock
	log           *slog.Logger

	ended contract.Wake // rings when a room is free again
	mu    sync.Mutex
	rooms map[string]contract.Wake // the rooms with a goroutine, and how to wake it
}

// New makes the engine. defaultPolicy is MATRIX_DEFAULT_POLICY (config.Policy.DefaultPolicy): a
// message is judged by the access rules again when a run takes it, as the sync judged it. inbox
// rings when the sync stored messages; the engine rings outbox when it has queued a post. It uses
// m for typing notices and read receipts only.
func New(p *pgxpool.Pool, k contract.Kagent, m contract.Matrix, cfg config.Turns, defaultPolicy string, inbox, outbox contract.Wake, tm contract.TurnMetrics) *Engine {
	return &Engine{
		p: p, k: k, m: m, cfg: cfg, defaultPolicy: defaultPolicy, inbox: inbox, outbox: outbox, tm: tm,
		labels: anonymize.NewLabeler(cfg.AnonymizeAdmins, cfg.FacebookID),
		clk:    realClock{}, log: slog.Default(),
		ended: contract.NewWake(), rooms: map[string]contract.Wake{},
	}
}

// Run works until ctx ends (it returns nil then) and leaves no goroutine behind. A run that is
// open at that time stays open: the next process goes on with it.
func (e *Engine) Run(ctx context.Context) error {
	var wg sync.WaitGroup
	defer wg.Wait()
	for ctx.Err() == nil {
		if err := e.pass(ctx, &wg); err != nil && ctx.Err() == nil {
			e.log.Error("turns: pass failed", slog.String("error", errKind(err)))
		}
		tick, stop := e.clk.NewTimer(period)
		select {
		case <-ctx.Done():
		case <-e.inbox:
			e.wakeRooms()
		case <-e.ended:
		case <-tick:
		}
		stop()
	}
	return nil
}

// pass gives a goroutine to every room that has an open run, also one that an earlier process
// left behind, and opens a run in every room that has new messages and none.
func (e *Engine) pass(ctx context.Context, wg *sync.WaitGroup) error {
	if err := e.recover(ctx, wg); err != nil {
		return err
	}
	ready, err := store.RoomsReady(ctx, e.p)
	if err != nil {
		return err
	}
	var failed error
	for _, roomID := range ready {
		opened, err := e.open(ctx, roomID)
		if err != nil {
			failed = errors.Join(failed, err)
		} else if opened {
			e.startRoom(ctx, wg, roomID)
		}
	}
	return failed
}

// startRoom starts the goroutine of a room unless it has one.
func (e *Engine) startRoom(ctx context.Context, wg *sync.WaitGroup, roomID string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, busy := e.rooms[roomID]; busy {
		return
	}
	wake := contract.NewWake()
	e.rooms[roomID] = wake
	wg.Add(1)
	go func() {
		defer wg.Done()
		var again bool
		defer func() {
			e.mu.Lock()
			delete(e.rooms, roomID)
			e.mu.Unlock()
			if again {
				e.ended.Ring()
			}
		}()
		again = e.room(ctx, roomID, wake)
	}()
}

// wakeRooms tells the rooms that wait for an answer that a message came.
func (e *Engine) wakeRooms() {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, wake := range e.rooms {
		wake.Ring()
	}
}

// room works on the open run of a room until it ends. An error leaves the run as it is stored,
// and the next pass goes on with it. again says that the room may have work at once.
func (e *Engine) room(ctx context.Context, roomID string, wake contract.Wake) (again bool) {
	run, err := store.OpenRun(ctx, e.p, roomID)
	if err == nil && run != nil {
		t := &turn{Engine: e, run: *run, wake: wake, log: e.log.With(slog.Int64("run", run.ID), slog.String("room", roomID))}
		t.typing = &typing{e: e, roomID: roomID, log: t.log}
		defer t.typing.stop()
		err = t.work(ctx)
	}
	switch {
	case ctx.Err() != nil:
		return false
	case errors.Is(err, errRequeued):
		return false // the next pass tries again: not at once, in case it goes wrong each time
	case err != nil && !errors.Is(err, errEnded):
		e.log.Error("turns: run interrupted", slog.String("room", roomID), slog.String("error", errKind(err)))
		return false
	}
	return true
}

// errKind names an error for the log without its text, which can hold message text, addresses or
// values: the SQLSTATE of a database error, else its kind.
func errKind(err error) string {
	var pg *pgconn.PgError
	var nerr net.Error
	switch {
	case errors.As(err, &pg):
		return "sqlstate " + pg.Code
	case errors.Is(err, context.Canceled):
		return "cancelled"
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline"
	case errors.Is(err, contract.ErrMatrixAuth):
		return "matrix_auth"
	case errors.Is(err, contract.ErrForbidden):
		return "matrix_forbidden"
	case errors.Is(err, contract.ErrMatrixNotFound):
		return "matrix_not_found"
	case errors.Is(err, pgx.ErrNoRows):
		return "no_rows"
	case errors.As(err, &nerr):
		return "network"
	}
	return "other"
}

// sleep waits d. Its error is that of ctx.
func (e *Engine) sleep(ctx context.Context, d time.Duration) error {
	c, stop := e.clk.NewTimer(d)
	defer stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-c:
		return nil
	}
}
