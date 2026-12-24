package tools

import (
	"context"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/matrix"
)

const maxKeyCodePoints = 16

type reactIn struct {
	EventID string `json:"eventId" jsonschema:"the event id of the message to react to"`
	Key     string `json:"key" jsonschema:"one emoji"`
}

type reactOut struct {
	EventID string `json:"eventId"`
}

// validKey says that key is 1 to 16 code points, none ASCII, white space or a control character.
func validKey(key string) bool {
	n := utf8.RuneCountInString(key)
	if n < 1 || n > maxKeyCodePoints || !utf8.ValidString(key) {
		return false
	}
	for _, r := range key {
		if r <= unicode.MaxASCII || unicode.IsSpace(r) || unicode.IsControl(r) {
			return false
		}
	}
	return true
}

func (c *chat) react(ctx context.Context, _ *mcp.CallToolRequest, in reactIn) (*mcp.CallToolResult, reactOut, error) {
	out, err := c.postReaction(ctx, in)
	c.count("matrix_react", err)
	return nil, out, err
}

func (c *chat) postReaction(ctx context.Context, in reactIn) (reactOut, error) {
	t, err := target(ctx)
	if err != nil {
		return reactOut{}, err
	}
	if !validKey(in.Key) {
		return reactOut{}, refusal("invalid_key", "key: 1 to 16 code points, no ASCII, white space or control characters")
	}
	if _, err := RoomEvent(ctx, t, in.EventID); err != nil {
		return reactOut{}, err
	}
	state := c.rooms.of(t.Room.RoomID)
	state.post.Lock()
	defer state.post.Unlock()
	now := c.now()
	if !state.sends.fits(now, time.Minute, sendsPerMinute, 1) {
		return reactOut{}, rateLimited()
	}
	state.sends.add(now, 1)
	id, err := t.Matrix.Send(ctx, t.Room.RoomID, "m.reaction", matrix.TxnID(t.UID, "react", in.EventID, in.Key),
		matrix.ReactionContent(in.EventID, in.Key))
	return reactOut{EventID: id}, reachable(err)
}
