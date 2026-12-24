package tools

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strconv"

	"github.com/jackc/pgx/v5"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/crash"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/store"
)

func (c *Chat) react(ctx context.Context, _ *mcp.CallToolRequest, in reactIn) (*mcp.CallToolResult, sendOut, error) {
	caller, err := caller(ctx)
	if err != nil {
		return nil, sendOut{}, err
	}
	if !validKey(in.Key) {
		return nil, sendOut{}, refusal(codeInvalidKey, "key: 1 to 16 code points, no ASCII, white space or control characters")
	}
	if _, _, ok := parseRef(in.To); !ok {
		return nil, sendOut{}, unusableReference("to")
	}
	var out sendOut
	err = store.InTx(ctx, c.p, func(tx pgx.Tx) error {
		out, err = c.storeReaction(ctx, tx, caller, in)
		return err
	})
	if err != nil {
		return nil, sendOut{}, c.refused(caller, err)
	}
	crash.Point("after-send-tx")
	c.wake.Ring()
	return nil, out, nil
}

// storeReaction stores the reaction in the room of the message it reacts to. A session with a
// room may only react there; one without a room starts a chat in the room of the message, if
// that room allows it.
func (c *Chat) storeReaction(ctx context.Context, tx pgx.Tx, caller contract.Caller, in reactIn) (sendOut, error) {
	if err := store.LockSession(ctx, tx, caller.SessionID); err != nil {
		return sendOut{}, err
	}
	ref, err := resolve(ctx, tx, caller, "to", in.To)
	if err != nil {
		return sendOut{}, err
	}
	t, err := c.room(ctx, tx, caller, ref.roomID)
	if err != nil {
		var te *contract.ToolError
		if errors.As(err, &te) && te.Code == codeRoomBound {
			return sendOut{}, unusableReference("to") // the message is in another room
		}
		return sendOut{}, err
	}
	out, err := c.storeReactionIn(ctx, tx, caller, in, t, ref)
	if ref.inbound && !t.bound {
		err = masked(err, "to")
	}
	return out, err
}

func (c *Chat) storeReactionIn(ctx context.Context, tx pgx.Tx, caller contract.Caller, in reactIn, t target, ref reference) (sendOut, error) {
	if err := c.admit(ctx, tx, caller, &t); err != nil {
		return sendOut{}, err
	}
	s := store.NewSend{SessionID: caller.SessionID, Agent: caller.Agent.String(), Kind: "reaction", RoomID: t.roomID,
		Key: &in.Key, ReplyTo: &in.To, RefEventID: &ref.eventID}
	dup, err := store.DuplicateSend(ctx, tx, s, duplicateSeconds, nil, 0)
	if err != nil {
		return sendOut{}, err
	}
	if dup != nil {
		return sendOut{ID: "s" + strconv.FormatInt(dup.ID, 10), Status: dup.Status}, nil
	}
	if err := c.limits(ctx, tx, t.snap, caller, t.roomID, 1); err != nil {
		return sendOut{}, err
	}
	id, err := store.InsertSend(ctx, tx, s)
	if err != nil {
		return sendOut{}, err
	}
	if err := bind(ctx, tx, caller, t, id); err != nil {
		return sendOut{}, err
	}
	relates, _ := json.Marshal(map[string]string{"rel_type": "m.annotation", "event_id": ref.eventID, "key": in.Key})
	if _, err := store.AddOutbound(ctx, tx, store.NewOutbound{
		RoomID: t.roomID, Kind: "reaction", EventType: "m.reaction", SendID: id, Chunks: []string{in.Key}, RelatesTo: relates,
	}); err != nil {
		return sendOut{}, err
	}
	c.log.Info("reaction queued", slog.String("session", caller.SessionID.String()), slog.Int64("send", id))
	return sendOut{ID: "s" + strconv.FormatInt(id, 10), Status: "queued"}, nil
}
