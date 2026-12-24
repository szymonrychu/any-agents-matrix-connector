package admin

import (
	"context"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/policy"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/store"
)

const (
	defaultLimit = 50
	maxLimit     = 200
)

type statusChoice struct{ Value, Label string }

var inboundStatuses = []statusChoice{{"new", "waiting for the agent"}, {"in-progress", "being answered"}, {"handled", "answered"}, {"ignored", "not answered"}, {"failed", "failed"}}

func knownStatus(s string) bool {
	return slices.ContainsFunc(inboundStatuses, func(c statusChoice) bool { return c.Value == s })
}

// feedQuery asks for messages, newest first. Room "" is every chat, and then only what people
// wrote; with a room the answers of the bot come in too. Before is the cursor of an older page.
type feedQuery struct {
	Room, Status string
	Before       string
	Limit        int
}

// msgRow is one message as the page shows it: the text only when the store kept it.
type msgRow struct {
	Direction, Cursor, Room, RoomTitle, Sender, Name string
	At                                               time.Time
	Text                                             string
	Kept                                             bool
	Status, Why                                      string
	Media                                            string
}

type cursor struct {
	at  time.Time
	dir int // 0 in, 1 out
	id  int64
}

func (c cursor) String() string {
	return strconv.FormatInt(c.at.UnixMicro(), 10) + "-" + map[int]string{0: "in", 1: "out"}[c.dir] + "-" + strconv.FormatInt(c.id, 10)
}

func parseCursor(s string) (cursor, bool) {
	parts := strings.Split(s, "-")
	if len(parts) != 3 || (parts[1] != "in" && parts[1] != "out") {
		return cursor{}, false
	}
	micro, err1 := strconv.ParseInt(parts[0], 10, 64)
	id, err2 := strconv.ParseInt(parts[2], 10, 64)
	if err1 != nil || err2 != nil || id < 0 {
		return cursor{}, false
	}
	c := cursor{at: time.UnixMicro(micro).UTC(), id: id}
	if parts[1] == "out" {
		c.dir = 1
	}
	return c, true
}

// feed reads one page of messages. It returns what the store kept and nothing else: the text of a
// row is shown only when the policy says that such a row keeps it, and the raw event never.
func (s *Server) feed(ctx context.Context, q feedQuery) ([]msgRow, error) {
	if q.Limit < 1 || q.Limit > maxLimit {
		q.Limit = defaultLimit
	}
	var before *cursor
	if q.Before != "" {
		c, ok := parseCursor(q.Before)
		if !ok {
			return nil, nil
		}
		before = &c
	}
	var at *time.Time
	var dir, id int64
	if before != nil {
		at, dir, id = &before.at, int64(before.dir), before.id
	}
	rows, err := s.p.Query(ctx, `
		SELECT dir, id, room_id, at, sender, sender_name, body, status, reason, media_kind, media_name FROM (
			SELECT 0 AS dir, id, room_id, received_at AS at, sender, sender_name, body, status, reason, media_kind, media_name
			FROM inbound WHERE ($1 = '' OR room_id = $1) AND ($2 = '' OR status = $2)
			UNION ALL
			SELECT 1, id, room_id, created_at, NULL, NULL, body, status, reason, NULL, NULL
			FROM outbound WHERE $1 <> '' AND room_id = $1 AND $2 = '' AND event_type = 'm.room.message' AND body <> ''
		) feed
		WHERE $3::timestamptz IS NULL OR (at, dir, id) < ($3, $4::int, $5::bigint)
		ORDER BY at DESC, dir DESC, id DESC LIMIT $6`, q.Room, q.Status, at, dir, id, q.Limit)
	if err != nil {
		return nil, err
	}
	titles, err := s.roomTitles(ctx)
	if err != nil {
		rows.Close()
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (msgRow, error) {
		var (
			dir, id                          int64
			room                             string
			at                               time.Time
			sender, name, body, reason, kind *string
			status                           string
			media                            *string
		)
		if err := row.Scan(&dir, &id, &room, &at, &sender, &name, &body, &status, &reason, &kind, &media); err != nil {
			return msgRow{}, err
		}
		m := msgRow{Cursor: cursor{at: at, dir: int(dir), id: id}.String(), Room: room, RoomTitle: titles[room], At: at, Status: statusText(dir == 1, status), Why: reasonText(deref(reason))}
		if m.RoomTitle == "" {
			m.RoomTitle = room
		}
		if dir == 0 {
			m.Direction, m.Sender, m.Name = "in", safe(deref(sender)), safe(deref(name))
			m.Kept = body != nil && keepsText(deref(reason))
			if m.Kept {
				m.Text = safeText(*body)
			}
			if kind != nil {
				m.Media = safe(*kind)
				if media != nil {
					m.Media += " " + safe(*media)
				}
			}
		} else {
			m.Direction, m.Sender, m.Kept, m.Text = "out", "the bot", true, safeText(deref(body))
		}
		return m, nil
	})
}

// keepsText tells whether a row with this reason has a text to show: the ones that policy stores,
// and rows of the history. A text that is there for another reason is not shown.
func keepsText(reason string) bool {
	return reason == "" || reason == store.ReasonHistory || policy.StoresBody(reason)
}

func (s *Server) roomTitles(ctx context.Context) (map[string]string, error) {
	rooms, err := store.ListRooms(ctx, s.p)
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(rooms))
	for _, r := range rooms {
		out[r.RoomID] = roomTitle(r)
	}
	return out, nil
}

func statusText(out bool, status string) string {
	if out {
		return map[string]string{"sent": "posted", "pending": "waiting to be posted", "failed": "could not be posted"}[status]
	}
	switch status {
	case "new":
		return "waiting for the agent"
	case "in-progress":
		return "being answered"
	case "handled":
		return "answered"
	case "ignored":
		return "not answered"
	case "failed":
		return "failed"
	}
	return "other (" + safe(status) + ")"
}

// reasonText says in words why a message was not answered. An unknown code is shown as it is.
func reasonText(reason string) string {
	switch reason {
	case "":
		return ""
	case policy.NotAllowed:
		return "nobody has allowed this person or chat yet"
	case policy.RoomEncrypted:
		return "the chat is encrypted and cannot be read"
	case policy.RoomInfrastructure:
		return "this is a system chat"
	case policy.ReasonPaused:
		return "the chat is paused"
	case policy.ReasonNotMentioned:
		return "the bot was not mentioned"
	case policy.ReasonQueueFull:
		return "too many messages were waiting"
	case policy.ReasonError:
		return "a problem while deciding; nobody was let in"
	case store.ReasonRedacted:
		return "the sender deleted the message"
	case store.ReasonHistory:
		return "older message, read from the chat history"
	case store.ReasonUnsupportedContent:
		return "this kind of message is not supported"
	}
	if kind, ok := strings.CutPrefix(reason, "denied: "); ok {
		return "blocked by a rule (" + kind + ")"
	}
	return "other reason (" + safe(reason) + ")"
}

type messagesPage struct {
	Room, RoomTitle, Status string
	Statuses                []statusChoice
	Rows                    []msgRow
	Older                   string
	Rooms                   []roomChoice
}

type roomChoice struct{ ID, Title string }

func (s *Server) handleMessages(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	q := r.URL.Query()
	fq := feedQuery{Room: q.Get("room"), Status: q.Get("status"), Before: q.Get("before")}
	if n, err := strconv.Atoi(q.Get("limit")); err == nil && n >= 1 && n <= maxLimit {
		fq.Limit = n
	} else if q.Get("limit") != "" {
		s.render(w, r, http.StatusOK, "messages", "messages", "Messages", messagesPage{Statuses: inboundStatuses})
		return
	}
	if fq.Status != "" && !knownStatus(fq.Status) {
		s.render(w, r, http.StatusOK, "messages", "messages", "Messages", messagesPage{Statuses: inboundStatuses})
		return
	}
	if fq.Limit == 0 {
		fq.Limit = defaultLimit
	}
	rows, err := s.feed(ctx, fq)
	if err != nil {
		s.failed(w, r, "messages", err)
		return
	}
	page := messagesPage{Room: fq.Room, Status: fq.Status, Statuses: inboundStatuses, Rows: rows}
	if fq.Room != "" {
		if room, err := store.RoomByID(ctx, s.p, fq.Room); err == nil {
			page.RoomTitle = roomTitle(room)
		}
	}
	if len(rows) == fq.Limit {
		next := url.Values{"before": {rows[len(rows)-1].Cursor}}
		if fq.Room != "" {
			next.Set("room", fq.Room)
		}
		if fq.Status != "" {
			next.Set("status", fq.Status)
		}
		if q.Get("limit") != "" {
			next.Set("limit", q.Get("limit"))
		}
		page.Older = prefix + "/messages?" + next.Encode()
	}
	titles, err := s.roomTitles(ctx)
	if err != nil {
		s.failed(w, r, "rooms", err)
		return
	}
	for id, t := range titles {
		page.Rooms = append(page.Rooms, roomChoice{ID: id, Title: t})
	}
	slices.SortFunc(page.Rooms, func(a, b roomChoice) int {
		return strings.Compare(strings.ToLower(a.Title)+a.ID, strings.ToLower(b.Title)+b.ID)
	})
	s.render(w, r, http.StatusOK, "messages", "messages", "Messages", page)
}
