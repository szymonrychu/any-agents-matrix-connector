package api

import (
	"errors"
	"net/http"
	"slices"
	"strconv"

	"github.com/jackc/pgx/v5"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/store"
)

// limitOf reads the limit of a page: 1 to max, 50 when none.
func limitOf(r *http.Request) (int, error) {
	text := r.URL.Query().Get("limit")
	if text == "" {
		return 50, nil
	}
	n, err := strconv.Atoi(text)
	if err != nil || n < 1 || n > 200 {
		return 0, fail(http.StatusBadRequest, "bad_request", "limit is 1 to 200.")
	}
	return n, nil
}

func (s *Server) listChats(rq *req) error {
	state := rq.r.URL.Query().Get("state")
	if state == "" {
		state = "needs_you"
	}
	if !slices.Contains([]string{"needs_you", "invited", "all"}, state) {
		return fail(http.StatusBadRequest, "bad_request", "state is needs_you, invited or all.")
	}
	limit, err := limitOf(rq.r)
	if err != nil {
		return err
	}
	var after *cursor
	if c := rq.r.URL.Query().Get("cursor"); c != "" {
		d, ok := decodeCursor(c)
		if !ok {
			return fail(http.StatusBadRequest, "bad_request", "The cursor is not one this API gave.")
		}
		after = &d
	}
	snap, err := s.d.Settings.Current(rq.ctx)
	if err != nil {
		return writeFailure(err)
	}
	b, err := s.newChatBuilder(rq.ctx, snap)
	if err != nil {
		return writeFailure(err)
	}
	var items []chatItem
	for _, room := range b.rooms {
		it := b.item(room)
		switch {
		case state == "needs_you" && len(it.NeedsYou) == 0, state == "invited" && room.Membership != "invite":
			continue
		}
		items = append(items, it)
	}
	slices.SortFunc(items, func(a, c chatItem) int {
		if x, y := sortKey(a), sortKey(c); x != y {
			return int(y - x) // newest first
		}
		return compare(a.RoomID, c.RoomID)
	})
	if after != nil {
		i := slices.IndexFunc(items, func(it chatItem) bool {
			k := sortKey(it)
			return k < after.T || (k == after.T && it.RoomID > after.R)
		})
		if i < 0 {
			i = len(items)
		}
		items = items[i:]
	}
	out := map[string]any{"nextCursor": (*string)(nil)}
	if len(items) > limit {
		items = items[:limit]
		out["nextCursor"] = encodeCursor(cursor{T: sortKey(items[limit-1]), R: items[limit-1].RoomID})
	}
	if items == nil {
		items = []chatItem{}
	}
	out["items"] = items
	writeJSON(rq.w, http.StatusOK, out)
	return nil
}

func compare(a, b string) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

func (s *Server) chatItemOf(rq *req, roomID string) (chatItem, store.Room, error) {
	room, err := store.RoomByID(rq.ctx, s.d.Pool, roomID)
	if errors.Is(err, pgx.ErrNoRows) {
		return chatItem{}, room, fail(http.StatusNotFound, "chat_unknown", "That chat is not known.")
	}
	if err != nil {
		return chatItem{}, room, writeFailure(err)
	}
	snap, err := s.d.Settings.Current(rq.ctx)
	if err != nil {
		return chatItem{}, room, writeFailure(err)
	}
	b := &chatBuilder{s: s, snap: snap, rooms: []store.Room{room}, invites: map[string]string{}}
	if b.waiting, err = s.actions.Waiting(rq.ctx, snap, b.rooms); err != nil {
		return chatItem{}, room, writeFailure(err)
	}
	if b.invites, err = store.InviteNames(rq.ctx, s.d.Pool); err != nil {
		return chatItem{}, room, writeFailure(err)
	}
	return b.item(room), room, nil
}

func (s *Server) getChat(rq *req) error {
	it, _, err := s.chatItemOf(rq, rq.r.PathValue("id"))
	if err != nil {
		return err
	}
	writeJSON(rq.w, http.StatusOK, it)
	return nil
}
