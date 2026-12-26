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
	"github.com/szymonrychu/any-agents-matrix-connector/internal/errkind"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/policy"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/prompt"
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

// own are the users the bot writes as.
func (l *Loop) own() []string { return append([]string{l.con.UserID}, l.con.SelfIDs...) }

// quoted reads the message that m replies to. It fails only when the homeserver may answer a later
// try, or when the token is refused; a message that cannot be had, or has failed for too long, is
// Missing.
func (l *Loop) quoted(ctx context.Context, room contract.Room, state *loopRoom, m contract.Message) (*prompt.Quoted, error) {
	own := l.own()
	q := &prompt.Quoted{EventID: m.ReplyTo}
	var raw json.RawMessage
	err := error(contract.ErrMatrixNotFound)
	if strings.HasPrefix(m.ReplyTo, "$") { // anything else is no event id and could change the path
		call, cancel := context.WithTimeout(ctx, l.quoteLimit)
		defer cancel()
		raw, err = l.c.Event(call, room.RoomID, m.ReplyTo)
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if errors.Is(err, context.DeadlineExceeded) {
		err = &contract.Unavailable{}
	}
	var unavailable *contract.Unavailable
	switch {
	case errors.Is(err, contract.ErrMatrixAuth):
		return nil, err
	case errors.As(err, &unavailable):
		// The patience is the room's: it does not add up over several replies.
		now := l.now()
		if now.Sub(state.unreadLast) >= quotePatience {
			state.unreadSince = now
		}
		state.unread, state.unreadLast = m.EventID, now
		if now.Sub(state.unreadSince) < quotePatience {
			return nil, err
		}
		l.log.Warn("quoted message given up", slog.String("room", room.Name), slog.String("event", m.EventID))
	case state.unread == m.EventID: // the homeserver answers again
		state.unread, state.unreadLast = "", time.Time{}
	}
	e, ok := decodeEvent(raw)
	if err != nil || !ok {
		// A bridge names the author of the quoted message in the mentions.
		q.Missing = true
		q.Own = slices.ContainsFunc(m.MentionIDs, func(id string) bool { return slices.Contains(own, id) })
		return q, nil
	}
	q.Own = slices.Contains(own, e.Sender)
	if !q.Own && !room.Allows(e.Sender) {
		q.Withheld = true
		return q, nil
	}
	if q.Sender = state.members[e.Sender]; q.Sender == "" {
		q.Sender = e.Sender
	}
	said, err := ParseMessage(raw)
	if err != nil {
		q.Missing = true
		return q, nil
	}
	q.Text = said.Body
	if body, ok := BundledEdit(said.Raw); ok && (said.Media == nil || body != said.Media.Name) {
		q.Text = body
	}
	if said.Media != nil {
		q.Text = strings.TrimSpace(said.Media.Name + " " + q.Text)
	}
	return q, nil
}

// intake gives the message of an event that is meant for the agent, and what it replies to. A
// message older than cutoff is not.
func (l *Loop) intake(ctx context.Context, room contract.Room, state *loopRoom, raw json.RawMessage, cutoff time.Time) (contract.Message, *prompt.Quoted, bool, error) {
	if _, ok := decodeEvent(raw); !ok {
		l.log.Warn("event not parseable", slog.String("room", room.Name), slog.Int("bytes", len(raw)))
		l.count(resultUnreadable)
		return contract.Message{}, nil, false, nil
	}
	m, err := ParseMessage(raw)
	m.RoomID = room.RoomID
	if errors.Is(err, ErrNotMessage) {
		return m, nil, false, nil
	}
	if m.At.IsZero() {
		m.At = l.now()
	}
	own := l.own()
	switch {
	case m.At.Before(cutoff), slices.Contains(own, m.Sender), slices.Contains(l.con.BotIDs, m.Sender), !room.Allows(m.Sender):
		l.count(resultIgnored)
	case err != nil:
		l.log.Info("message not read", slog.String("room", room.Name), slog.String("event", m.EventID))
		l.count(resultUnreadable)
	default:
		var q *prompt.Quoted
		if m.ReplyTo != "" {
			if q, err = l.quoted(ctx, room, state, m); err != nil {
				return m, nil, false, err
			}
		}
		if room.MentionOnly && !policy.ForAgent(m, own, room.MentionWords, state.accountNames(own), q != nil && q.Own) {
			l.count(resultIgnored)
			return m, nil, false, nil
		}
		if body, ok := BundledEdit(m.Raw); ok && (m.Media == nil || body != m.Media.Name) {
			m.Body = body
		}
		return m, q, true, nil
	}
	return m, nil, false, nil
}

var (
	errRoomGone = errors.New("matrix: the room object is gone")
	errPrompt   = errors.New("matrix: the prompt cannot be filled")
)

// post hands one message to the pool of the room. It returns only when the pool took it, or will
// never take it (*contract.OperatorRefused, errPrompt), or is not there
// (contract.ErrOperatorNotFound), or the room object or ctx ended.
func (l *Loop) post(ctx context.Context, room contract.Room, state *loopRoom, m contract.Message, q *prompt.Quoted) error {
	prompts, err := prompt.Compile(prompt.Sources{Start: room.StartPrompt, Followup: room.FollowupPrompt, Reply: room.ReplyPrompt, File: room.FilePrompt})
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
	data := prompt.Data{Room: name, Sender: sender, SenderID: m.Sender, Owner: slices.Contains(l.con.Owners, m.Sender),
		EventID: m.EventID, Text: m.Body, Quoted: q, Allowed: room.Allowed}
	if f := m.Media; f != nil {
		data.File = &prompt.File{Kind: f.Kind, Name: f.Name, Type: f.Mime}
	}
	start, followup, err := prompts.Fill(data)
	if err != nil {
		return errPrompt
	}
	// An allowed command is typed as it is, so that it runs in the living session.
	if m.Media == nil {
		var words []string
		if room.MentionOnly {
			words = append(slices.Clone(room.MentionWords), state.accountNames(l.own())...)
		}
		if command, ok := policy.Command(m.Body, words, room.Allowed); ok {
			followup = prompt.References(command, room.Allowed)
		}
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
		m, q, ok, err := l.intake(ctx, room, state, raw, cutoff)
		var unavailable *contract.Unavailable
		if errors.As(err, &unavailable) {
			// The room is read again from its place, so this message is not passed over.
			l.log.Warn("quoted message not read", slog.String("room", room.Name), slog.String("event", m.EventID),
				slog.String("error_kind", errkind.Of(err)))
			state.behind = true
			break
		}
		if err != nil {
			return err
		}
		if !ok {
			// What is ignored is done with: other settings must not bring it back.
			if e, ok := decodeEvent(raw); ok && e.EventID != "" {
				l.posted[room.RoomID] = e.EventID
			}
			continue
		}
		err = l.post(ctx, room, state, m, q)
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
