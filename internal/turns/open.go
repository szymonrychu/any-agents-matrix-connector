package turns

import (
	"context"
	"errors"
	"log/slog"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/szymonrychu/kagent-matrix-connector/internal/contract"
	"github.com/szymonrychu/kagent-matrix-connector/internal/crash"
	"github.com/szymonrychu/kagent-matrix-connector/internal/media"
	"github.com/szymonrychu/kagent-matrix-connector/internal/policy"
	"github.com/szymonrychu/kagent-matrix-connector/internal/prompt"
	"github.com/szymonrychu/kagent-matrix-connector/internal/store"
)

// The reason codes of runs, messages, bindings and files. Task 8 and the metrics read them.
const (
	reasonNoAgent           = "no_agent"         // messages: the room has no agent
	reasonAgentChanged      = "agent_changed"    // binding: the room got another agent
	reasonRunFailed         = "run_failed"       // binding: the reservation of an ended run
	reasonSessionGone       = "session_gone"     // run and binding: kagent does not know the session
	reasonSessionLocked     = "session_locked"   // run and binding: the session refuses without working
	reasonSessionBusy       = "session_busy"     // binding: a task that is not ours held the session too long
	reasonForeignMedia      = "foreign_media"    // file: on another server
	reasonNoReservation     = "no_reservation"   // run: the room was not reserved for it any more
	reasonRejected          = "rejected"         // run: kagent refused the session or the message
	reasonTimeout           = "timeout"          // run: the run time limit is over
	reasonCancelled         = "cancelled"        // run: the task was cancelled
	reasonTurnFailed        = "turn_failed"      // run: the task failed
	reasonAnswerTooLarge    = "answer_too_large" // run: kagent's answer could not be read
	reasonQuestionNotPosted = "question_not_posted"
	reasonQuestionExpired   = "question_expired" // run: nobody answered within questionTTL
	reasonUnknownAsk        = "unknown_ask"
	reasonEmptyQuestion     = "empty_question"
	reasonBadAgent          = "bad_agent" // run: the stored agent is not a valid reference
)

// A batch has an upper bound; what is over it goes into the next turn, in order.
const (
	maxBatchMessages = 50
	maxBatchBytes    = 32 << 10 // of message text
)

// errNotNow rolls back an opening: the room waits for a later pass.
var errNotNow = errors.New("turns: not now")

// open opens a run for the new messages of a room: the run, the messages it takes, its prompt and
// the reservation of the room are stored at once. It returns false when the room has to wait, or
// when nobody is to answer there and the messages are ignored.
func (e *Engine) open(ctx context.Context, roomID string) (bool, error) {
	seen, err := store.ActiveBindingForRoom(ctx, e.p, roomID)
	if err != nil {
		return false, err
	}
	opened := false
	err = store.InTx(ctx, e.p, func(tx pgx.Tx) error {
		if seen != nil && seen.SessionID != nil {
			if err := store.LockSession(ctx, tx, *seen.SessionID); err != nil {
				return err
			}
		}
		if err := store.LockRoom(ctx, tx, roomID); err != nil {
			return err
		}
		b, err := store.ActiveBindingForRoom(ctx, tx, roomID)
		if err != nil {
			return err
		}
		if b != nil && b.SessionID != nil && (seen == nil || seen.SessionID == nil || *seen.SessionID != *b.SessionID) {
			return errNotNow // bound since the first look: its session is not locked
		}
		opened, err = e.openLocked(ctx, tx, roomID, b)
		return err
	})
	if errors.Is(err, errNotNow) {
		return false, nil
	}
	if err != nil || !opened {
		return false, err
	}
	crash.Point("after-run-open")
	return true, nil
}

// openLocked is open under the locks of the room and of the session it is bound to.
func (e *Engine) openLocked(ctx context.Context, tx pgx.Tx, roomID string, b *store.Binding) (bool, error) {
	if open, err := store.OpenRun(ctx, tx, roomID); err != nil || open != nil {
		return false, err
	}
	rs, err := store.RoomSettingsFor(ctx, tx, roomID)
	if err != nil {
		return false, err
	}
	s, err := store.GetSettings(ctx, tx)
	if err != nil {
		return false, err
	}
	if rs.Paused { // stored a moment before the pause
		return false, e.ignore(ctx, tx, roomID, policy.ReasonPaused)
	}
	agent, assigned := store.EffectiveAgent(rs, s)
	if _, err := contract.ParseAgentRef(agent); err != nil {
		assigned = false
	}
	release := func(reason string) error {
		e.log.Info("binding released", slog.String("room", roomID), slog.Int64("binding", b.ID), slog.String("reason", reason))
		id := b.ID
		b = nil
		return store.ReleaseBinding(ctx, tx, id, reason)
	}
	switch {
	case b == nil:
	case b.SessionID == nil: // the run that reserved the room has ended
		err = release(reasonRunFailed)
	case b.Origin == "inbound" && assigned && b.Agent != nil && *b.Agent != agent:
		err = release(reasonAgentChanged)
	}
	if err != nil {
		return false, err
	}

	run := store.NewRun{RoomID: roomID, Agent: agent, Kind: "first", At: e.clk.Now()}
	if b != nil {
		run.Kind, run.SessionID = "follow", b.SessionID
		if b.Agent != nil {
			run.Agent = *b.Agent
		}
	} else {
		if !assigned {
			return false, e.ignore(ctx, tx, roomID, reasonNoAgent)
		}
		if n, err := store.CountFirstRuns(ctx, tx); err != nil || n >= e.cfg.MaxNewSessions {
			return false, err
		}
	}
	if left, err := e.recheck(ctx, tx, roomID); err != nil || left == 0 {
		return false, err
	}
	created, err := store.CreateRun(ctx, tx, run)
	if err != nil {
		return false, err
	}
	rows, err := store.ClaimRoom(ctx, tx, roomID, created.ID, maxBatchMessages, maxBatchBytes)
	if err != nil {
		return false, err
	}
	if len(rows) == 0 {
		return false, errNotNow
	}
	if b == nil {
		if ok, err := store.ReserveBinding(ctx, tx, roomID, created.ID); err != nil || !ok {
			return false, errors.Join(err, errNotNow)
		}
	}
	text, err := e.render(ctx, tx, created, rows, rs, s)
	if err != nil {
		return false, err
	}
	if err := store.SetRunPrompt(ctx, tx, created.ID, text); err != nil {
		return false, err
	}
	e.log.Info("run opened", slog.Int64("run", created.ID), slog.String("room", roomID), slog.String("kind", run.Kind), slog.Int("messages", len(rows)))
	return true, nil
}

// recheck judges the new messages of a room by the access rules once more: a rule added after a
// message was stored wins. A message that was stored as new was let in, so only a refusal can
// change; the default is not needed for that. It returns how many messages are left.
func (e *Engine) recheck(ctx context.Context, tx pgx.Tx, roomID string) (int, error) {
	rows, err := store.NewRows(ctx, tx, roomID)
	if err != nil || len(rows) == 0 {
		return 0, err
	}
	stored, err := store.Rules(ctx, tx)
	if err != nil {
		return 0, err
	}
	rules := make([]policy.Rule, len(stored))
	for i, r := range stored {
		rules[i] = policy.Rule{ID: r.ID, List: r.List, Kind: r.Kind, Value: r.Value}
	}
	room, err := store.RoomByID(ctx, tx, roomID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return 0, err
	}
	left := 0
	for _, r := range rows {
		d := policy.Evaluate(policy.Subject{
			RoomID: roomID, RoomKind: deref(room.Kind), RoomAlias: deref(room.Alias), Encrypted: room.Encrypted,
			SenderID: r.Sender, SenderName: deref(r.SenderName), SenderFacebookID: e.cfg.FacebookID(r.Sender),
		}, rules, "allow")
		if d.Allowed {
			left++
			continue
		}
		var rule *int64
		if d.RuleID != 0 {
			rule = &d.RuleID
		}
		if _, err := store.IgnoreRow(ctx, tx, r.ID, d.Reason, rule); err != nil {
			return 0, err
		}
		e.log.Info("message refused by a newer rule", slog.String("room", roomID), slog.Int64("message", r.ID), slog.String("reason", d.Reason))
	}
	return left, nil
}

func (e *Engine) ignore(ctx context.Context, tx pgx.Tx, roomID, reason string) error {
	n, err := store.IgnoreNew(ctx, tx, roomID, reason)
	if err == nil {
		e.log.Info("messages ignored", slog.String("room", roomID), slog.String("reason", reason), slog.Int("messages", n))
	}
	return err
}

// render builds the prompt of a run. The first one that a session gets in the room has the
// preamble and the notes of the room. In a room with hidden names every sender and the room are
// pseudonyms, and no Facebook id and no file name shows; the messages stay as they were written.
func (e *Engine) render(ctx context.Context, tx pgx.Tx, run store.Run, rows []store.Inbound, rs store.RoomSettings, s store.Settings) (string, error) {
	room, err := store.RoomByID(ctx, tx, run.RoomID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return "", err
	}
	name, kind := deref(room.Name), deref(room.Kind)
	label := func(r store.Inbound) string {
		if r.SenderName != nil && *r.SenderName != "" {
			return *r.SenderName
		}
		return r.Sender
	}
	if rs.AnonymizeNames {
		views, err := store.RoomMembers(ctx, tx, run.RoomID)
		if err != nil {
			return "", err
		}
		members := make([]store.RoomMember, len(views))
		for i, v := range views {
			members[i] = store.RoomMember{RoomID: run.RoomID, UserID: v.UserID, Membership: v.Membership, DisplayName: v.DisplayName}
		}
		name = e.labels.Room(name, kind, members, append(e.cfg.SelfIDs(), e.cfg.BridgeBots...))
		label = e.labels.Sender
	}
	in := prompt.Input{RoomName: name, RoomKind: kind, RoomID: run.RoomID, First: true, HideMediaNames: rs.AnonymizeNames}
	if run.SessionID != nil {
		known, err := store.HasOtherRun(ctx, tx, *run.SessionID, run.RoomID, run.ID)
		if err != nil {
			return "", err
		}
		in.First = !known
	}
	for _, r := range rows {
		facebookID := e.cfg.FacebookID(r.Sender)
		m := prompt.Message{ID: r.ID, From: label(r), Body: deref(r.Body), Admin: policy.IsAdmin(r.Sender, facebookID, e.cfg.AnonymizeAdmins)}
		if !rs.AnonymizeNames {
			m.FacebookID = facebookID
		}
		if r.OriginTS != nil {
			m.At = r.OriginTS.UTC()
		}
		if m.Attachment, err = e.attachment(ctx, tx, run.ID, r); err != nil {
			return "", err
		}
		in.Messages = append(in.Messages, m)
	}
	if in.First {
		if in.Preamble, err = e.preamble(ctx, tx, run, rows, name, label(rows[0]), s); err != nil {
			return "", err
		}
		if in.Memory, err = e.memory(ctx, tx, run.RoomID); err != nil {
			return "", err
		}
	}
	return prompt.Render(in), nil
}

// attachment judges the file of a message from its event alone, and notes the outcome on the
// message. The agent fetches what it wants to see.
func (e *Engine) attachment(ctx context.Context, tx pgx.Tx, runID int64, r store.Inbound) (*prompt.Attachment, error) {
	if r.MediaKind == nil {
		return nil, nil
	}
	a := &prompt.Attachment{Kind: *r.MediaKind, Mime: deref(r.MediaMime), OriginalName: deref(r.MediaName)}
	if r.MediaSize != nil {
		a.Size = *r.MediaSize
	}
	_, server, _ := strings.Cut(e.cfg.UserID, ":")
	if _, _, own := media.ParseMXC(deref(r.MediaURL), server); !own {
		a.Reason = reasonForeignMedia
	} else {
		a.Reason = media.InboundReason(a.Mime, a.Size, media.Limits{
			InboundMaxBytes: e.cfg.InboundMaxBytes, InboundImageMaxEdge: e.cfg.InboundImageMaxEdge,
			InboundImageMaxPixels: e.cfg.InboundImageMaxPixels, InboundAttachMaxBytes: e.cfg.InboundAttachMaxBytes,
		})
	}
	a.Available = a.Reason == ""
	_, err := store.SetMediaOutcome(ctx, tx, r.ID, runID, a.Reason)
	return a, err
}

// preamble renders the preamble of the rule that let the first message in, else the global one,
// else the default. A stored template that does not render never stops a chat.
func (e *Engine) preamble(ctx context.Context, tx pgx.Tx, run store.Run, rows []store.Inbound, roomName, sender string, s store.Settings) (string, error) {
	var rule store.AccessRule
	for _, r := range rows {
		if r.RuleID == nil {
			continue
		}
		rules, err := store.Rules(ctx, tx)
		if err != nil {
			return "", err
		}
		for _, candidate := range rules {
			if candidate.ID == *r.RuleID {
				rule = candidate
			}
		}
		break
	}
	text, broken := prompt.ResolvePreamble(prompt.NewVars(roomName, run.RoomID, sender, deref(rule.Note), e.clk.Now().UTC()), deref(rule.Preamble), deref(s.Preamble))
	if broken > 0 {
		e.log.Warn("preamble does not render", slog.Int64("run", run.ID), slog.String("room", run.RoomID), slog.Int("broken", broken))
	}
	return text, nil
}

// memory is the block of the room's notes for a first prompt.
func (e *Engine) memory(ctx context.Context, tx pgx.Tx, roomID string) (string, error) {
	stored, err := store.NoteSections(ctx, tx, roomID)
	if err != nil {
		return "", err
	}
	sections := make([]prompt.Section, len(stored))
	for i, s := range stored {
		sections[i] = prompt.Section{Key: s.Section, Body: s.Body}
	}
	rule := e.cfg.MemoryRule
	if rule == "" {
		rule = prompt.MemoryRule
	}
	return prompt.MemoryBlock(rule, sections), nil
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// lockRun takes the locks of a run: its session, then its room.
func lockRun(ctx context.Context, tx pgx.Tx, roomID string, session *uuid.UUID) error {
	if session != nil {
		if err := store.LockSession(ctx, tx, *session); err != nil {
			return err
		}
	}
	return store.LockRoom(ctx, tx, roomID)
}
