package matrix

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/policy"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/prompt"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/safetext"
)

const (
	maxAttachmentName = 200
	unknownMime       = "application/octet-stream"
)

// What became of a message, as Metrics counts it.
const (
	resultPosted     = "posted"
	resultIgnored    = "ignored"
	resultRefused    = "refused"
	resultUnreadable = "unreadable"
)

var operatorID = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)

// MessageID is the id of the event as the operator takes it: the event id without its "$", or the
// SHA-256 of that in hex when the operator would not take it.
func MessageID(eventID string) string {
	id := strings.TrimPrefix(eventID, "$")
	// The operator keeps the prefix "aaso:" for itself.
	if operatorID.MatchString(id) && !strings.HasPrefix(id, "aaso:") {
		return id
	}
	sum := sha256.Sum256([]byte(id))
	return hex.EncodeToString(sum[:])
}

func (l *Loop) count(result string) {
	l.m.Inbound(l.label(), result)
	if result != resultIgnored {
		l.unsaved = true
	}
}

// intake gives the message of an event that is meant for the agent. A message older than cutoff is
// not.
func (l *Loop) intake(room contract.Room, raw json.RawMessage, cutoff time.Time) (contract.Message, bool) {
	if _, ok := decodeEvent(raw); !ok {
		l.log.Warn("event not parseable", slog.String("room", room.Name), slog.Int("bytes", len(raw)))
		l.count(resultUnreadable)
		return contract.Message{}, false
	}
	m, err := ParseMessage(raw)
	m.RoomID = room.RoomID
	if errors.Is(err, ErrNotMessage) {
		return m, false
	}
	if m.At.IsZero() {
		m.At = l.now()
	}
	own := append([]string{l.con.UserID}, l.con.SelfIDs...)
	switch {
	case m.At.Before(cutoff), slices.Contains(own, m.Sender), slices.Contains(l.con.BotIDs, m.Sender), !room.Allows(m.Sender):
		l.count(resultIgnored)
	case err != nil:
		l.log.Info("message not read", slog.String("room", room.Name), slog.String("event", m.EventID))
		l.count(resultUnreadable)
	case room.MentionOnly && !policy.MentionsSelf(m, own):
		l.count(resultIgnored)
	default:
		if body, ok := BundledEdit(m.Raw); ok && (m.Media == nil || body != m.Media.Name) {
			m.Body = body
		}
		return m, true
	}
	return m, false
}

// messageText is what the templates see as the text.
func messageText(m contract.Message) string {
	if m.Media == nil {
		return m.Body
	}
	mime := m.Media.Mime
	if mime == "" {
		mime = unknownMime
	}
	// Name and type are a stranger's: they must not break out of the line.
	text := "[attachment " + safetext.Limit(m.Media.Name, maxAttachmentName) + ", " +
		safetext.Limit(mime, maxAttachmentName) + ": read it with matrix_attachment]"
	if m.Body != "" {
		text += "\n" + m.Body
	}
	return text
}

var (
	errRoomGone = errors.New("matrix: the room object is gone")
	errPrompt   = errors.New("matrix: the prompt cannot be filled")
)

// post hands one message to the pool of the room. It returns only when the pool took it, or will
// never take it (*contract.OperatorRefused, errPrompt), or is not there
// (contract.ErrOperatorNotFound), or the room object or ctx ended.
func (l *Loop) post(ctx context.Context, room contract.Room, state *loopRoom, m contract.Message) error {
	prompts, err := prompt.Compile(room.StartPrompt, room.FollowupPrompt)
	if err != nil {
		return errPrompt
	}
	name, sender := state.name, state.members[m.Sender]
	if name == "" {
		name = room.Name
	}
	if sender == "" {
		sender = m.Sender
	}
	start, followup, err := prompts.Fill(prompt.Data{Room: name, Sender: sender, EventID: m.EventID, Text: messageText(m)})
	if err != nil {
		return errPrompt
	}
	msg := contract.PoolMessage{
		ID: MessageID(m.EventID), Namespace: room.Namespace, Key: room.Key(), Text: start, FollowupText: followup,
		Trigger: contract.Trigger{Kind: "matrix", Name: room.Name, ID: m.EventID, From: m.Sender},
	}
	delay, missing := backoffInitial, 0
	for {
		current, ok := l.current(room)
		if !ok {
			return errRoomGone
		}
		token, err := l.dir.PoolToken(ctx, current.Namespace, current.PoolRef)
		if err == nil {
			msg.Pool = current.PoolRef
			err = l.op.Post(ctx, token, msg)
		}
		var refused *contract.OperatorRefused
		switch {
		case err == nil || errors.As(err, &refused):
			return err
		case ctx.Err() != nil:
			return ctx.Err()
		case errors.Is(err, contract.ErrOperatorNotFound):
			if missing++; missing == 2 {
				return err
			}
		default:
			if err := l.wait(ctx, &delay, "operator unavailable", err, &room); err != nil {
				return err
			}
		}
	}
}

// deliver posts the events of one room in order and marks the newest posted one as read. It ends
// early when the pool is not there, which holds the room.
func (l *Loop) deliver(ctx context.Context, room contract.Room, state *loopRoom, events []json.RawMessage, cutoff time.Time) error {
	last := ""
loop:
	for _, raw := range events {
		m, ok := l.intake(room, raw, cutoff)
		if !ok {
			// What is ignored is done with: other settings must not bring it back.
			if e, ok := decodeEvent(raw); ok && e.EventID != "" {
				l.posted[room.RoomID] = e.EventID
			}
			continue
		}
		err := l.post(ctx, room, state, m)
		var refused *contract.OperatorRefused
		switch {
		case err == nil:
			last = m.EventID
			l.posted[room.RoomID] = last
			l.count(resultPosted)
			l.st.RoomEvent(room.Namespace, room.Name, m.At)
		case errors.Is(err, errPrompt), errors.As(err, &refused):
			attrs := []any{slog.String("room", room.Name), slog.String("event", m.EventID)}
			if refused != nil {
				attrs = append(attrs, slog.Int("status", refused.Status), slog.String("code", refused.Code))
			}
			l.log.Warn("message refused, passed over", attrs...)
			l.count(resultRefused)
		case errors.Is(err, contract.ErrOperatorNotFound):
			l.hold(room, state)
			break loop
		case errors.Is(err, errRoomGone):
			delete(l.rooms, room.Name)
			break loop
		default:
			return err
		}
	}
	if last == "" {
		return nil
	}
	// A receipt that is lost only makes a later catch-up read further back.
	if err := l.c.MarkRead(ctx, room.RoomID, last); err != nil {
		if ctx.Err() != nil || errors.Is(err, contract.ErrMatrixAuth) {
			return err
		}
		l.log.Warn("cannot mark as read", slog.String("room", room.Name), slog.String("event", last))
	}
	return nil
}
