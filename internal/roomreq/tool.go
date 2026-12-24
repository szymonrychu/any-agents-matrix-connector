// Package roomreq holds the requests of agents to open, join or accept a chat: the tool that
// stores them, the owner's decision on them, and the worker that carries out the decided ones.
// An agent asks and the owner decides on the page; nothing here talks to Matrix or the bridge
// before the decision, and nothing but the worker does so afterwards.
package roomreq

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/anonymize"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/bridge"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/config"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/settings"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/store"
)

// ToolName is the name of the tool.
const ToolName = "chat_room_request"

const toolDescription = "Ask the owner to open a chat with a person (open), to invite a Matrix user into a room (invite) " +
	"or to accept a message request (accept), and read the state of a request (status). target is a Matrix user id, " +
	"a Facebook id, a facebook.com/profile.php?id= link or a name. Nothing happens until the owner decides on the page."

// Input is the argument of chat_room_request.
type Input struct {
	Action string `json:"action" jsonschema:"open, invite, accept or status"`
	Target string `json:"target,omitempty" jsonschema:"who: a Matrix user id, a Facebook id or profile link, or a name (open, invite)"`
	RoomID string `json:"room_id,omitempty" jsonschema:"the Matrix room to invite into (invite) or the message request to accept (accept)"`
	ID     string `json:"id,omitempty" jsonschema:"the request to read, like r3 (status)"`
}

// Output is the answer of chat_room_request. Candidates are the names the owner picks from.
type Output struct {
	ID         string   `json:"id"`
	Status     string   `json:"status"`
	Reason     string   `json:"reason,omitempty"`
	Candidates []string `json:"candidates,omitempty"`
}

const capWindow = time.Hour

type tool struct {
	p       *pgxpool.Pool
	cfg     config.RoomRequests
	src     settings.Source
	sp      contract.SendPolicy
	labeler *anonymize.Labeler
}

// NewTool returns the module that adds chat_room_request to the tool server. The agent needs
// the permission may_request_rooms. A session bound to a room files requests only while the send
// policy allows it to act in that room and its turn has not ended (R48), as for a send.
func NewTool(p *pgxpool.Pool, cfg config.RoomRequests, src settings.Source, sp contract.SendPolicy) contract.ToolModule {
	return &tool{p: p, cfg: cfg, src: src, sp: sp, labeler: anonymize.NewLabeler(cfg.AnonymizeAdmins, cfg.FacebookID)}
}

// Register adds the tool.
func (t *tool) Register(srv *mcp.Server, _ *http.ServeMux) {
	mcp.AddTool(srv, &mcp.Tool{Name: ToolName, Description: toolDescription}, t.handle)
}

func (t *tool) handle(ctx context.Context, _ *mcp.CallToolRequest, in Input) (*mcp.CallToolResult, Output, error) {
	out, err := t.request(ctx, in)
	var te *contract.ToolError
	if errors.As(err, &te) {
		body := map[string]any{"code": te.Code, "message": te.Message}
		for k, v := range te.Details {
			body[k] = v
		}
		text, _ := json.Marshal(body)
		return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: string(text)}}}, Output{}, nil
	}
	return nil, out, err
}

func refuse(code, format string, args ...any) error {
	return &contract.ToolError{Code: code, Message: fmt.Sprintf(format, args...)}
}

// unusableRoom answers a room id that is unknown and one that is no joined Matrix room with the
// same words: no probing of which room ids exist.
func unusableRoom() error {
	return refuse("invalid_target", "room_id: not a joined Matrix room this request can use")
}

func requestID(id int64) string { return "r" + strconv.FormatInt(id, 10) }

// request runs one call. Its refusals are *contract.ToolError.
func (t *tool) request(ctx context.Context, in Input) (Output, error) {
	c, ok := contract.CallerFrom(ctx)
	if !ok {
		return Output{}, contract.ErrUnauthenticated
	}
	snap, err := t.src.Current(ctx) // the one snapshot of this call
	if err != nil {
		return Output{}, err
	}
	if !snap.AgentMayRequestRooms(c.Agent.String()) {
		return Output{}, refuse("not_permitted", "this agent may not request chats")
	}
	switch in.Action {
	case "status":
		return t.status(ctx, snap, c, in.ID)
	case "open", "invite", "accept":
		if err := t.mayAct(ctx, snap, c); err != nil {
			return Output{}, err
		}
		return t.create(ctx, snap, c, in)
	}
	return Output{}, refuse("invalid_target", "action is open, invite, accept or status")
}

// mayAct refuses a session bound to a room whose turn there ended or that the send policy closes
// to agents. A session without a room has nothing to be refused by.
func (t *tool) mayAct(ctx context.Context, snap *settings.Snapshot, c contract.Caller) error {
	b, err := store.ActiveBindingForSession(ctx, t.p, c.SessionID)
	if err != nil || b == nil {
		return err
	}
	if ending, ended, err := store.TurnEnded(ctx, t.p, c.SessionID, b.RoomID); err != nil {
		return err
	} else if ended {
		return refuse("turn_ended", "the turn of this session ended (%s): nothing more can be requested for it", ending)
	}
	reason, err := t.sp.AgentMaySend(ctx, t.p, snap, b.RoomID)
	if err != nil {
		return err
	}
	if reason != "" {
		return refuse("room_not_allowed", "room: not allowed for agents")
	}
	return nil
}

func (t *tool) status(ctx context.Context, snap *settings.Snapshot, c contract.Caller, id string) (Output, error) {
	n, err := strconv.ParseInt(strings.TrimPrefix(id, "r"), 10, 64)
	if err != nil || !strings.HasPrefix(id, "r") || n < 1 {
		return Output{}, refuse("not_found", "no such request")
	}
	row, err := store.RoomRequestByID(ctx, t.p, n)
	if err != nil {
		return Output{}, err
	}
	if row == nil || row.SessionID == nil || *row.SessionID != c.SessionID {
		return Output{}, refuse("not_found", "no such request")
	}
	return t.output(ctx, snap, c, *row)
}

// output is the answer for a stored request. The candidates are named as the session's room
// names people: with pseudonyms when the room hides names.
func (t *tool) output(ctx context.Context, snap *settings.Snapshot, c contract.Caller, row store.RoomRequest) (Output, error) {
	out := plainOutput(row)
	if len(out.Candidates) == 0 {
		return out, nil
	}
	b, err := store.ActiveBindingForSession(ctx, t.p, c.SessionID)
	if err != nil || b == nil {
		return out, err
	}
	if !snap.Room(b.RoomID).AnonymizeNames {
		return out, nil
	}
	var cands []candidate
	if err := json.Unmarshal(row.Candidates, &cands); err != nil {
		return Output{}, err
	}
	out.Candidates = out.Candidates[:0]
	for _, c := range cands {
		id := deref(c.UserID)
		if id == "" {
			id = "facebook:" + deref(c.FacebookID)
		}
		out.Candidates = append(out.Candidates, t.labeler.User(id))
	}
	return out, nil
}

func plainOutput(row store.RoomRequest) Output {
	out := Output{ID: requestID(row.ID), Status: row.Status}
	if row.Reason != nil {
		out.Reason = *row.Reason
	}
	var cands []candidate
	if row.Status == store.RequestCandidates && json.Unmarshal(row.Candidates, &cands) == nil {
		for _, c := range cands {
			out.Candidates = append(out.Candidates, c.DisplayName)
		}
	}
	return out
}

// candidate is one person of a request that has candidates.
type candidate struct {
	UserID      *string `json:"user_id"`
	DisplayName string  `json:"display_name"`
	FacebookID  *string `json:"facebook_id"`
}

// create stores the request and, when it waits for the owner, the notice of it.
func (t *tool) create(ctx context.Context, snap *settings.Snapshot, c contract.Caller, in Input) (Output, error) {
	n := store.NewRoomRequest{Action: in.Action, Status: store.RequestPending, SessionID: c.SessionID, Agent: c.Agent.String()}
	var local []store.UserView
	if in.Action == "accept" {
		if err := t.checkAccept(ctx, in, &n); err != nil {
			return Output{}, err
		}
	} else {
		target, err := bridge.ParseTarget(in.Target, t.cfg.Identity)
		if err != nil {
			return Output{}, refuse("invalid_target", "target: %s", strings.TrimPrefix(err.Error(), "invalid target: "))
		}
		if err := t.checkRoom(ctx, in, target, &n); err != nil {
			return Output{}, err
		}
		n.TargetKind, n.Target = target.Kind, target.Value
		if target.Kind == "name" {
			refused := slices.Concat(t.cfg.SelfIDs(), t.cfg.BridgeBots)
			if local, err = store.FindUsersByName(ctx, t.p, target.Value, refused); err != nil {
				return Output{}, err
			}
		}
	}
	var out Output
	var saved store.RoomRequest
	err := store.InTx(ctx, t.p, func(tx pgx.Tx) error {
		// One lock for the limit and for the one open accept per room: two calls at once wait.
		if err := store.LockRoom(ctx, tx, "room-requests-cap"); err != nil {
			return err
		}
		if in.Action == "accept" {
			if id, open, err := store.OpenAcceptRequest(ctx, tx, n.RoomID); err != nil || open {
				if err != nil {
					return err
				}
				row, err := store.RoomRequestByID(ctx, tx, id)
				if err == nil {
					out = Output{ID: requestID(row.ID), Status: row.Status}
				}
				return err
			}
		}
		if in.Action != "accept" { // a message request is no new chat: the room is known, the owner decides
			if err := t.checkCap(ctx, tx, snap.Limits().Agent.RoomRequestsPerHour); err != nil {
				return err
			}
		}
		if err := t.prepare(ctx, tx, &n, local); err != nil {
			return err
		}
		row, err := store.AddRoomRequest(ctx, tx, n)
		if err != nil {
			return err
		}
		if err := notifyOwner(ctx, tx, snap.Connector().OwnerRoom, t.cfg.PagePublicURL, row); err != nil {
			return err
		}
		out, saved = plainOutput(row), row
		return nil
	})
	if err != nil || len(out.Candidates) == 0 {
		return out, err
	}
	return t.output(ctx, snap, c, saved)
}

// checkAccept sets the room of an accept request. The room must be one the connector knows.
func (t *tool) checkAccept(ctx context.Context, in Input, n *store.NewRoomRequest) error {
	if in.RoomID == "" {
		return refuse("invalid_target", "room_id: required to accept")
	}
	if _, err := store.RoomByID(ctx, t.p, in.RoomID); errors.Is(err, pgx.ErrNoRows) {
		return unusableRoom()
	} else if err != nil {
		return err
	}
	n.RoomID = in.RoomID
	return nil
}

// checkRoom checks the room of an invite and that open has none.
func (t *tool) checkRoom(ctx context.Context, in Input, target bridge.Target, n *store.NewRoomRequest) error {
	if in.Action == "open" {
		if in.RoomID != "" {
			return refuse("invalid_target", "room_id: only for invite")
		}
		return nil
	}
	if in.RoomID == "" {
		return refuse("invalid_target", "room_id: required to invite")
	}
	room, err := store.RoomByID(ctx, t.p, in.RoomID)
	if errors.Is(err, pgx.ErrNoRows) {
		return unusableRoom()
	}
	if err != nil {
		return err
	}
	if room.Membership != "join" || room.Kind == nil || *room.Kind != "matrix" {
		return unusableRoom()
	}
	if target.Kind != "matrix" {
		return refuse("invalid_target", "target: only a Matrix user id can be invited")
	}
	n.RoomID = in.RoomID
	return nil
}

// checkCap refuses past the hourly cap; the caller holds the lock of the limit.
func (t *tool) checkCap(ctx context.Context, tx pgx.Tx, perHour int) error {
	recent, err := store.CountRoomRequestsSince(ctx, tx, time.Now().Add(-capWindow))
	if err != nil {
		return err
	}
	if recent >= perHour {
		return refuse("rate_limited", "at most %d room requests per hour", perHour)
	}
	return nil
}

// prepare sets the status and the person of a request from what the directory knows: a name with
// one match is that person, with several matches the candidates, with none it goes to the bridge.
func (t *tool) prepare(ctx context.Context, tx pgx.Tx, n *store.NewRoomRequest, local []store.UserView) error {
	switch {
	case n.Action == "accept":
	case n.TargetKind == "name" && len(local) == 1:
		u := local[0]
		n.TargetKind, n.Target = "matrix", u.UserID
		if fb := cmpFirst(deref(u.FacebookID), t.cfg.FacebookID(u.UserID)); fb != "" {
			n.TargetKind, n.Target = "facebook", fb
		}
		n.DisplayName = deref(u.DisplayName)
	case n.TargetKind == "name" && len(local) > 1:
		cands := make([]candidate, len(local))
		for i, u := range local {
			cands[i] = candidate{UserID: &local[i].UserID, DisplayName: deref(u.DisplayName), FacebookID: u.FacebookID}
		}
		raw, err := json.Marshal(cands)
		if err != nil {
			return err
		}
		n.Status, n.Candidates = store.RequestCandidates, raw
	case n.TargetKind == "name":
		n.Status = store.RequestResolving
	default:
		name, err := store.KnownUserName(ctx, tx, n.TargetKind, n.Target)
		if err != nil {
			return err
		}
		n.DisplayName = name
	}
	return nil
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func cmpFirst(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// notifyOwner queues the line in the owner room that a request waits, in the transaction that
// makes the request wait. It names nobody. Without an owner room there is no line.
func notifyOwner(ctx context.Context, tx pgx.Tx, ownerRoom, pageURL string, row store.RoomRequest) error {
	if ownerRoom == "" || (row.Status != store.RequestPending && row.Status != store.RequestCandidates) {
		return nil
	}
	_, err := store.AddOutbound(ctx, tx, store.NewOutbound{
		RoomID: ownerRoom, Kind: "notice", RequestID: row.ID,
		Chunks: []string{"A chat request is waiting: " + pageURL + "requests"},
	})
	return err
}
