// Package files takes a file from an agent: the tool hands out a signed address, and what is put
// to it goes straight on into the room.
package files

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/errkind"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/matrix"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/media"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/tools"
)

const (
	toolName    = "matrix_send_file"
	filesPath   = "/files/"
	addressTTL  = 10 * time.Minute
	maxText     = 2000
	sniffBytes  = 512
	maxInFlight = 8
	retryAfter  = "5"
	slotWait    = 10 * time.Second
	// transferTimeout is how long one transfer may hold its slot.
	transferTimeout = 5 * time.Minute
)

// Files is the upload part of the connector.
type Files struct {
	baseURL string
	dir     contract.Directory
	clients contract.Clients
	metrics contract.Metrics
	key     []byte // random for each process: a restart ends the open addresses
	now     func() time.Time
	slots   chan struct{}

	mu   sync.Mutex
	used map[string]use // by address id
}

// use is an address that is posting (no eventID yet) or has posted.
type use struct {
	eventID string
	ends    time.Time
}

var _ contract.ToolModule = (*Files)(nil)

// New makes the module; baseURL is how an agent reaches Handler.
func New(baseURL string, dir contract.Directory, clients contract.Clients, m contract.Metrics) *Files {
	key := make([]byte, 32)
	_, _ = rand.Read(key) // never fails
	return &Files{
		baseURL: strings.TrimRight(baseURL, "/"), dir: dir, clients: clients, metrics: m,
		key: key, now: time.Now, slots: make(chan struct{}, maxInFlight), used: map[string]use{},
	}
}

// Register adds matrix_send_file to srv.
func (f *Files) Register(srv *mcp.Server) {
	mcp.AddTool(srv, &mcp.Tool{
		Name: toolName,
		Description: "Send a file into the room. The answer holds a command: run it with <file> replaced by the path of the file. " +
			"The address needs no login, posts one file once and ends after ten minutes. " +
			"text, if given, is a message before the file; replyTo is the event id it answers.",
	}, tools.Guard(toolName, f.sendFile))
}

// Handler serves PUT /files/{token}. The address is the login.
func (f *Files) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("PUT "+filesPath+"{token}", f.put)
	return mux
}

type sendFileArgs struct {
	Name    string `json:"name" jsonschema:"the name of the file as the room shows it; only its last part is used"`
	Text    string `json:"text,omitempty" jsonschema:"a message sent before the file, at most 2000 characters"`
	ReplyTo string `json:"replyTo,omitempty" jsonschema:"the event id this answers"`
}

type sendFileAnswer struct {
	Command   string    `json:"command"`
	ExpiresAt time.Time `json:"expiresAt"`
	MaxBytes  int64     `json:"maxBytes,omitempty"`
}

func (f *Files) sendFile(ctx context.Context, _ *mcp.CallToolRequest, in sendFileArgs) (*mcp.CallToolResult, any, error) {
	t, ok := contract.TargetFrom(ctx)
	if !ok {
		return nil, nil, contract.ErrUnauthenticated
	}
	if utf8.RuneCountInString(in.Text) > maxText {
		return nil, nil, &contract.ToolError{Code: "invalid_request", Message: fmt.Sprintf("text: at most %d characters", maxText)}
	}
	if in.ReplyTo != "" {
		if _, err := t.Matrix.Event(ctx, t.Room.RoomID, in.ReplyTo); err != nil {
			return nil, nil, refusal(err)
		}
	}
	limit, err := t.Matrix.UploadLimit(ctx)
	if err != nil {
		return nil, nil, refusal(err)
	}
	a := address{
		ID: rand.Text(), Namespace: t.Room.Namespace, Room: t.Room.Name, RoomID: t.Room.RoomID,
		Name: media.SafeName(in.Name), Text: in.Text, ReplyTo: in.ReplyTo, Ends: f.now().Add(addressTTL).UTC(),
	}
	out := sendFileAnswer{Command: "curl -sS --fail-with-body -T <file> " + f.baseURL + filesPath + f.sign(a), ExpiresAt: a.Ends, MaxBytes: limit}
	raw, err := json.Marshal(out)
	if err != nil {
		return nil, nil, err
	}
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(raw)}}, StructuredContent: json.RawMessage(raw)}, nil, nil
}

// refusal is what the agent is told about an error of Matrix; other errors stay as they are.
func refusal(err error) error {
	var away *contract.Unavailable
	switch {
	case errors.Is(err, contract.ErrMatrixNotFound):
		return &contract.ToolError{Code: "unknown_event", Message: "replyTo: no such event in this room"}
	case errors.As(err, &away):
		return &contract.ToolError{Code: "unavailable", Message: "Matrix cannot be reached, try again later"}
	}
	return err
}

type putAnswer struct {
	EventID  string `json:"eventId,omitempty"`
	Code     string `json:"code,omitempty"`
	MaxBytes int64  `json:"maxBytes,omitempty"`
}

func reply(w http.ResponseWriter, status int, a putAnswer) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(a)
}

// refuse answers without reading the body. The closed connection keeps the server from
// reading it either.
func refuse(w http.ResponseWriter, status int, a putAnswer) {
	w.Header().Set("Connection", "close")
	reply(w, status, a)
}

func (f *Files) put(w http.ResponseWriter, r *http.Request) {
	a, err := f.open(r.PathValue("token"))
	if err != nil {
		refuse(w, http.StatusForbidden, putAnswer{Code: "bad_address"})
		return
	}
	if !f.now().Before(a.Ends) {
		refuse(w, http.StatusGone, putAnswer{Code: "expired"})
		return
	}
	room, ok := f.dir.Room(a.Namespace, a.Room)
	if !ok || room.RoomID != a.RoomID {
		refuse(w, http.StatusGone, putAnswer{Code: "room_gone"})
		return
	}
	if r.ContentLength < 0 || r.Header.Get("Content-Length") == "" {
		refuse(w, http.StatusLengthRequired, putAnswer{Code: "length_required"})
		return
	}
	client, _, ok := f.clients.Matrix(a.Namespace, room.Connector)
	if !ok {
		f.failed(w, a, 0, &contract.Unavailable{})
		return
	}
	limit, err := client.UploadLimit(r.Context())
	if err != nil {
		f.failed(w, a, 0, err)
		return
	}
	if limit > 0 && r.ContentLength > limit {
		f.failed(w, a, limit, contract.ErrTooLarge)
		return
	}

	done, ok := f.claim(a)
	switch {
	case !ok:
		refuse(w, http.StatusConflict, putAnswer{Code: "in_use"})
		return
	case done != "":
		refuse(w, http.StatusOK, putAnswer{EventID: done})
		return
	}
	var eventID string
	defer func() { f.release(a, eventID) }()

	ctx, cancel := context.WithTimeout(r.Context(), transferTimeout)
	defer cancel()
	if !f.acquire(ctx) {
		w.Header().Set("Retry-After", retryAfter)
		refuse(w, http.StatusServiceUnavailable, putAnswer{Code: "busy"})
		return
	}
	defer func() { <-f.slots }()
	// net/http clears the deadline when the request ends.
	if err := http.NewResponseController(w).SetReadDeadline(time.Now().Add(transferTimeout)); err != nil {
		slog.Warn("upload has no read deadline", slog.String("upload", a.ID), slog.String("error_kind", errkind.Of(err)))
	}

	head := make([]byte, min(r.ContentLength, sniffBytes))
	if _, err := io.ReadFull(r.Body, head); err != nil {
		refuse(w, http.StatusBadRequest, putAnswer{Code: "unreadable_body"})
		return
	}
	eventID, err = post(ctx, client, a, head, r.Body, r.ContentLength)
	if err != nil {
		if r.Context().Err() != nil { // the sender went away: Matrix did not fail
			slog.Info("upload cut", slog.String("upload", a.ID))
			refuse(w, http.StatusBadRequest, putAnswer{Code: "unreadable_body"})
			return
		}
		f.failed(w, a, limit, err)
		return
	}
	f.metrics.Sent(toolName, "ok")
	slog.Info("file posted", slog.String("upload", a.ID), slog.String("namespace", a.Namespace), slog.String("room", a.Room),
		slog.String("event", eventID), slog.Int64("bytes", r.ContentLength))
	reply(w, http.StatusOK, putAnswer{EventID: eventID})
}

// post uploads the file and puts it into the room, after the text if there is one. It returns the
// event of the file.
func post(ctx context.Context, client contract.Matrix, a address, head []byte, rest io.Reader, size int64) (string, error) {
	mime := media.OutboundMime(head, a.Name)
	mxc, err := client.UploadStream(ctx, io.MultiReader(bytes.NewReader(head), rest), size, mime, a.Name)
	if err != nil {
		return "", err
	}
	replyTo := a.ReplyTo
	if a.Text != "" {
		if _, err := client.Send(ctx, a.RoomID, "m.room.message", matrix.TxnID(a.ID, "text"), matrix.TextContent(a.Text, replyTo)); err != nil {
			return "", err
		}
		replyTo = ""
	}
	return client.Send(ctx, a.RoomID, "m.room.message", matrix.TxnID(a.ID, "file"), matrix.FileContent(mxc, a.Name, mime, replyTo, size))
}

func (f *Files) failed(w http.ResponseWriter, a address, limit int64, err error) {
	status, code := http.StatusBadGateway, "matrix_failed"
	answer := putAnswer{}
	if errors.Is(err, contract.ErrTooLarge) {
		status, code, answer.MaxBytes = http.StatusRequestEntityTooLarge, "too_large", limit
	}
	answer.Code = code
	f.metrics.Sent(toolName, code)
	slog.Warn("file not posted", slog.String("upload", a.ID), slog.String("code", code), slog.String("error_kind", errkind.Of(err)))
	refuse(w, status, answer)
}

// claim takes the address for one upload. It gives the event of an address that already posted,
// and false while another upload holds it.
func (f *Files) claim(a address) (eventID string, ok bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	now := f.now()
	for id, u := range f.used {
		if !now.Before(u.ends) {
			delete(f.used, id)
		}
	}
	if u, found := f.used[a.ID]; found {
		return u.eventID, u.eventID != ""
	}
	f.used[a.ID] = use{ends: a.Ends}
	return "", true
}

// release keeps an address that posted and frees one that did not.
func (f *Files) release(a address, eventID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if eventID == "" {
		delete(f.used, a.ID)
		return
	}
	f.used[a.ID] = use{eventID, a.Ends}
}

func (f *Files) acquire(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, slotWait)
	defer cancel()
	select {
	case f.slots <- struct{}{}:
		return true
	case <-ctx.Done():
		return false
	}
}
