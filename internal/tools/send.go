package tools

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/anonymize"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/chunks"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/config"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/crash"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/settings"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/store"
)

const (
	maxTextChars     = 16000
	maxKeyCodePoints = 16
	duplicateSeconds = 60
	rateSeconds      = 60
	roomSeconds      = 3600
)

// Chat is the module with the chat tools: send, react, rooms and notes.
type Chat struct {
	p       *pgxpool.Pool
	cfg     config.Tools
	src     settings.Source
	sp      contract.SendPolicy
	files   contract.FileClaims
	wake    contract.Wake
	labeler *anonymize.Labeler
	log     *slog.Logger
}

// NewChat returns the module. wake is the one the outbox listens to: it is rung when a send is stored.
func NewChat(p *pgxpool.Pool, cfg config.Tools, src settings.Source, sp contract.SendPolicy, files contract.FileClaims, outbox contract.Wake) contract.ToolModule {
	return &Chat{p: p, cfg: cfg, src: src, sp: sp, files: files, wake: outbox,
		labeler: anonymize.NewLabeler(cfg.AnonymizeAdmins, cfg.FacebookID), log: slog.Default()}
}

// Register adds the tools.
func (c *Chat) Register(srv *mcp.Server, _ *http.ServeMux) {
	mcp.AddTool(srv, &mcp.Tool{Name: "chat_send", Description: sendDescription}, Guard("chat_send", c.send))
	mcp.AddTool(srv, &mcp.Tool{Name: "chat_react", Description: reactDescription}, Guard("chat_react", c.react))
	mcp.AddTool(srv, &mcp.Tool{Name: "chat_rooms", Description: roomsDescription}, Guard("chat_rooms", c.rooms))
	mcp.AddTool(srv, &mcp.Tool{Name: "chat_notes_get", Description: notesGetDescription}, Guard("chat_notes_get", c.notesGet))
	mcp.AddTool(srv, &mcp.Tool{Name: "chat_notes_update", Description: notesUpdateDescription}, Guard("chat_notes_update", c.notesUpdate))
}

const (
	sendDescription = `Send a message to the chat room of this session. The text is queued and posted by the connector; ` +
		`the answer is the id (s<n>) of the send. reply_to is a message id (m<n> of the room, or s<n> of one of your own sent messages) ` +
		`to quote. file_ids are files you uploaded with chat_upload, sent after the text. room_id is only for a session that has no room ` +
		`yet: it starts a chat in a room that allows it.`
	reactDescription = `React to a message of the chat room: to is a message id (m<n>, or s<n> of your own sent message), ` +
		`key is one emoji (1 to 16 code points, no ASCII).`
)

// Out is what chat_send and chat_react answer.
type sendOut struct {
	ID     string `json:"id"`
	Status string `json:"status"`
}

type sendIn struct {
	Text    string   `json:"text,omitempty" jsonschema:"the message; needs a character that is not white space unless file_ids are given"`
	ReplyTo string   `json:"reply_to,omitempty" jsonschema:"m<n> or s<n>"`
	FileIDs []string `json:"file_ids,omitempty" jsonschema:"ids of files from chat_upload"`
	RoomID  string   `json:"room_id,omitempty" jsonschema:"only for a session without a room"`
}

type reactIn struct {
	To  string `json:"to" jsonschema:"m<n> or s<n>"`
	Key string `json:"key" jsonschema:"one emoji"`
}

var refPattern = regexp.MustCompile(`^([ms])([1-9][0-9]*)$`)

// parseRef reads m<n> or s<n>: ASCII digits, no leading zero, at most 2^63-1.
func parseRef(ref string) (kind byte, id int64, ok bool) {
	m := refPattern.FindStringSubmatch(ref)
	if m == nil {
		return 0, 0, false
	}
	n, err := strconv.ParseInt(m[2], 10, 64)
	if err != nil {
		return 0, 0, false
	}
	return m[1][0], n, true
}

// validKey says that key is 1 to 16 code points, none ASCII, white space or a control character.
func validKey(key string) bool {
	n := utf8.RuneCountInString(key)
	if n < 1 || n > maxKeyCodePoints || !utf8.ValidString(key) {
		return false
	}
	for _, r := range key {
		if r <= 0x7f || unicode.IsSpace(r) || unicode.IsControl(r) {
			return false
		}
	}
	return true
}

func caller(ctx context.Context) (contract.Caller, error) {
	c, ok := contract.CallerFrom(ctx)
	if !ok {
		return contract.Caller{}, contract.ErrUnauthenticated
	}
	return c, nil
}

// reference is the event a reference points to. inbound is set for a message of a person (m<n>).
type reference struct {
	roomID, eventID string
	inbound         bool
}

// masked answers a refusal that tells something about a room (policy, pause, binding, the
// permission to start a chat) like an unknown message, for a message of a person in a room the
// session did not name: a session without a room must not learn what exists elsewhere. Other
// refusals are about the session itself and stay as they are.
func masked(err error, field string) error {
	var te *contract.ToolError
	if errors.As(err, &te) {
		switch te.Code {
		case codeRoomNotAllowed, codeRoomPaused, codeRoomBound, codeRoomNotAuthorised:
			return unusableReference(field)
		}
	}
	return err
}

// duplicateSend ends the transaction of a send that the session made before: nothing is stored,
// the answer is the old send.
type duplicateSend struct{ out sendOut }

func (duplicateSend) Error() string { return "duplicate send" }

// resolve finds what ref points to for the caller: an inbound message of any room (the caller
// compares the room), or a sent message of the caller's own session. Everything else is the same
// refusal.
func resolve(ctx context.Context, db store.DB, c contract.Caller, field, ref string) (reference, error) {
	kind, id, ok := parseRef(ref)
	if !ok {
		return reference{}, unusableReference(field)
	}
	if kind == 'm' {
		in, err := store.InboundByID(ctx, db, id)
		if errors.Is(err, pgx.ErrNoRows) {
			return reference{}, unusableReference(field)
		}
		return reference{in.RoomID, in.EventID, true}, err
	}
	s, err := store.SendByID(ctx, db, id)
	if err != nil {
		return reference{}, err
	}
	if s == nil || s.SessionID != c.SessionID || s.Kind != "message" || s.Status != "sent" || s.EventID == nil {
		return reference{}, unusableReference(field)
	}
	return reference{roomID: s.RoomID, eventID: *s.EventID}, nil
}

// target is the room of a send with what decides it.
type target struct {
	roomID   string
	bound    bool               // the session is bound to the room already
	snap     *settings.Snapshot // the one snapshot of the decision, taken under the lock of the session
	settings store.RoomSettings
}

// room decides the room of a send of a session under its lock. A bound session always writes to
// its room; one without a room names it, and only a room that allows agents to start a chat takes it.
func (c *Chat) room(ctx context.Context, tx pgx.Tx, caller contract.Caller, named string) (target, error) {
	b, err := store.ActiveBindingForSession(ctx, tx, caller.SessionID)
	if err != nil {
		return target{}, err
	}
	snap, err := c.src.Current(ctx)
	if err != nil {
		return target{}, err
	}
	t := target{roomID: named, bound: b != nil, snap: snap}
	switch {
	case b != nil && named != "" && named != b.RoomID:
		return target{}, refusal(codeRoomBound, "room: this session is bound to another room")
	case b != nil:
		t.roomID = b.RoomID
	case named == "":
		return target{}, refusal(codeRoomUnbound, "room_id: this session is bound to no room, name one")
	}
	t.settings = snap.Room(t.roomID)
	return t, nil
}

// mayAct refuses a session whose turn in the room ended (R48) and a room that the send policy
// closes to agents (deny rules, pause). Sends, reactions and writing notes all pass it.
func (c *Chat) mayAct(ctx context.Context, tx pgx.Tx, snap *settings.Snapshot, caller contract.Caller, roomID string) error {
	if ending, ended, err := store.TurnEnded(ctx, tx, caller.SessionID, roomID); err != nil {
		return err
	} else if ended {
		return refusal(codeTurnEnded, "the turn of this session ended ("+ending+"): nothing more can be sent for it")
	}
	reason, err := c.sp.AgentMaySend(ctx, tx, snap, roomID)
	if err != nil {
		return err
	}
	if reason != "" {
		return fromPolicy(reason)
	}
	return nil
}

// admit checks the room against the rules for an agent and, for a session without a room, the
// two conditions of starting a chat there. The caller holds the lock of the session.
func (c *Chat) admit(ctx context.Context, tx pgx.Tx, caller contract.Caller, t *target) error {
	if err := c.mayAct(ctx, tx, t.snap, caller, t.roomID); err != nil {
		return err
	}
	if t.bound {
		return nil
	}
	if err := store.LockRoom(ctx, tx, t.roomID); err != nil {
		return err
	}
	b, err := store.ActiveBindingForRoom(ctx, tx, t.roomID)
	switch {
	case err != nil:
		return err
	case b != nil:
		return refusal(codeRoomBound, "room: bound to another session")
	case !t.settings.AgentsMayInitiate:
		return refusal(codeRoomNotAuthorised, "room: agents may not start a chat there")
	}
	return nil
}

// limits refuses a send over the rate limit of the session or the hourly cap of the room.
func (c *Chat) limits(ctx context.Context, tx pgx.Tx, snap *settings.Snapshot, caller contract.Caller, roomID string, newChunks int) error {
	limits := snap.Limits()
	if err := store.LockRoom(ctx, tx, roomID); err != nil { // two sessions cannot pass the room cap together
		return err
	}
	recent, err := store.RecentSends(ctx, tx, caller.SessionID, rateSeconds)
	if err != nil {
		return err
	}
	if recent >= limits.Agent.SendsPerMinute {
		return refusal(codeRateLimited, "at most "+strconv.Itoa(limits.Agent.SendsPerMinute)+" sends per session in 60 s")
	}
	sizes, err := store.RoomSendSizes(ctx, tx, roomID, roomSeconds)
	if err != nil {
		return err
	}
	used := newChunks
	for _, s := range sizes {
		used += chunkCount(limits.Turns.ReplyChunkChars, s.Kind, deref(s.Text), s.Files)
	}
	if used > limits.Agent.RoomChunksPerHour {
		return refusal(codeRoomChunkLimit, "room: at most "+strconv.Itoa(limits.Agent.RoomChunksPerHour)+" chunks per hour to one room")
	}
	return nil
}

// chunkCount is the number of Matrix events one send puts into its room: a reaction is one, a
// message one per chunk of text plus one per file, and at least one.
func chunkCount(chunkChars int, kind, text string, files int) int {
	if kind == "reaction" {
		return 1
	}
	return max(1, len(chunks.Split(text, chunkChars))+files)
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// bind makes a session without a room the one of the room, once its send is stored.
func bind(ctx context.Context, tx pgx.Tx, caller contract.Caller, t target, sendID int64) error {
	if t.bound {
		return nil
	}
	refused, err := store.BindForSend(ctx, tx, t.roomID, caller.SessionID, caller.Agent.String(), sendID)
	switch {
	case err != nil:
		return err
	case refused == codeSessionBound:
		return refusal(codeSessionBound, "room: this session is already bound to another room")
	case refused != "":
		return refusal(codeRoomBound, "room: bound to another session")
	}
	return nil
}

func (c *Chat) send(ctx context.Context, _ *mcp.CallToolRequest, in sendIn) (*mcp.CallToolResult, sendOut, error) {
	caller, err := caller(ctx)
	if err != nil {
		return nil, sendOut{}, err
	}
	text := ""
	if strings.TrimSpace(in.Text) != "" {
		text = in.Text
	}
	if text == "" && len(in.FileIDs) == 0 {
		return nil, sendOut{}, refusal(codeInvalidText, "text: needs a character that is not white space to be delivered")
	}
	if utf8.RuneCountInString(text) > maxTextChars {
		return nil, sendOut{}, refusal(codeInvalidText, "text: at most "+strconv.Itoa(maxTextChars)+" characters")
	}
	var out sendOut
	err = store.InTx(ctx, c.p, func(tx pgx.Tx) error {
		out, err = c.storeSend(ctx, tx, caller, in, text)
		return err
	})
	var dup duplicateSend
	if errors.As(err, &dup) {
		return nil, dup.out, nil
	}
	if err != nil {
		return nil, sendOut{}, c.refused(caller, err)
	}
	crash.Point("after-send-tx")
	c.wake.Ring()
	return nil, out, nil
}

// refused logs a refusal by its code and passes the error on.
func (c *Chat) refused(caller contract.Caller, err error) error {
	var te *contract.ToolError
	if errors.As(err, &te) {
		c.log.Info("tool call refused", slog.String("session", caller.SessionID.String()), slog.String("code", te.Code))
	}
	return err
}

func (c *Chat) storeSend(ctx context.Context, tx pgx.Tx, caller contract.Caller, in sendIn, text string) (sendOut, error) {
	if err := store.LockSession(ctx, tx, caller.SessionID); err != nil {
		return sendOut{}, err
	}
	t, err := c.room(ctx, tx, caller, in.RoomID)
	if err != nil {
		return sendOut{}, err
	}
	var ref reference
	if in.ReplyTo != "" {
		if ref, err = resolve(ctx, tx, caller, "reply_to", in.ReplyTo); err != nil {
			return sendOut{}, err
		}
		if ref.roomID != t.roomID {
			return sendOut{}, unusableReference("reply_to")
		}
	}
	if err := c.admit(ctx, tx, caller, &t); err != nil {
		return sendOut{}, err
	}
	if text != "" && t.settings.AnonymizeNames {
		if found := anonymize.Disclosed(text); len(found) > 0 {
			return sendOut{}, refusal(codePseudonym, "text: "+anonymize.DisclosureMessage(found))
		}
	}
	s := store.NewSend{SessionID: caller.SessionID, Agent: caller.Agent.String(), Kind: "message", RoomID: t.roomID}
	if text != "" {
		s.Text = &text
	}
	if in.ReplyTo != "" {
		s.ReplyTo, s.RefEventID = &in.ReplyTo, &ref.eventID
	}
	var uploads []uuid.UUID
	for _, id := range in.FileIDs {
		if u, err := uuid.Parse(id); err == nil {
			uploads = append(uploads, u)
		}
	}
	var dup *store.Send
	if len(uploads) == len(in.FileIDs) {
		if len(uploads) == 0 {
			dup, err = store.DuplicateSend(ctx, tx, s, duplicateSeconds, nil, 0)
		} else {
			dup, err = store.DuplicateSendOfUploads(ctx, tx, s, duplicateSeconds, uploads)
		}
	}
	if err != nil {
		return sendOut{}, err
	}
	if dup != nil {
		return sendOut{}, c.duplicate(caller, dup)
	}
	pieces := chunks.Split(text, t.snap.Limits().Turns.ReplyChunkChars)
	if err := c.limits(ctx, tx, t.snap, caller, t.roomID, max(1, len(pieces)+len(in.FileIDs))); err != nil {
		return sendOut{}, err
	}
	id, err := store.InsertSend(ctx, tx, s)
	if err != nil {
		return sendOut{}, err
	}
	var sendFiles []store.SendFile
	if len(in.FileIDs) > 0 {
		if sendFiles, err = c.claim(ctx, tx, caller, t, id, in.FileIDs); err != nil {
			return sendOut{}, err
		}
		// The same file sent again, as a new upload: the same send, and the upload stays unused.
		hashes := make([]string, len(sendFiles))
		for n, f := range sendFiles {
			hashes[n] = f.SHA256
		}
		if dup, err := store.DuplicateSend(ctx, tx, s, duplicateSeconds, hashes, id); err != nil {
			return sendOut{}, err
		} else if dup != nil {
			return sendOut{}, c.duplicate(caller, dup)
		}
	}
	if err := bind(ctx, tx, caller, t, id); err != nil {
		return sendOut{}, err
	}
	var relates json.RawMessage
	if in.ReplyTo != "" {
		relates, _ = json.Marshal(map[string]any{"m.in_reply_to": map[string]string{"event_id": ref.eventID}})
	}
	if _, err := store.AddOutbound(ctx, tx, store.NewOutbound{
		RoomID: t.roomID, Kind: "agent", SendID: id, Chunks: pieces, Files: sendFiles, RelatesTo: relates,
	}); err != nil {
		return sendOut{}, err
	}
	c.log.Info("send queued", slog.String("session", caller.SessionID.String()), slog.Int64("send", id), slog.Int("chunks", len(pieces)), slog.Int("files", len(sendFiles)))
	return sendOut{ID: "s" + strconv.FormatInt(id, 10), Status: "queued"}, nil
}

// duplicate is the error that ends the transaction with the answer of the earlier send.
func (c *Chat) duplicate(caller contract.Caller, dup *store.Send) error {
	c.log.Info("duplicate send", slog.String("session", caller.SessionID.String()), slog.Int64("send", dup.ID))
	return duplicateSend{sendOut{ID: "s" + strconv.FormatInt(dup.ID, 10), Status: dup.Status}}
}

// claim takes the uploads of the caller for the send. In a room with hidden names a file name
// with a pseudonym in it refuses the send.
func (c *Chat) claim(ctx context.Context, tx pgx.Tx, caller contract.Caller, t target, sendID int64, ids []string) ([]store.SendFile, error) {
	uploads := make([]uuid.UUID, len(ids))
	for n, s := range ids {
		id, err := uuid.Parse(s)
		if err != nil {
			return nil, refusal("file_not_found", "file_ids: no such file of this session")
		}
		uploads[n] = id
	}
	files, err := c.files.Claim(ctx, tx, t.snap, caller, t.roomID, sendID, uploads)
	if err != nil {
		return nil, err
	}
	if t.settings.AnonymizeNames {
		for _, f := range files {
			if found := anonymize.Disclosed(f.Name); len(found) > 0 {
				return nil, refusal(codePseudonym, "file name: "+anonymize.DisclosureMessage(found))
			}
		}
	}
	return files, nil
}
