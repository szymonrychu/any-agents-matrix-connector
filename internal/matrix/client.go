// Package matrix is the connector's side of Matrix: the client (every call of the homeserver, as
// contract.Matrix) and the sync loop that stores each incoming message once.
package matrix

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/errkind"

	"go.mau.fi/util/retryafter"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/id"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/config"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract"
)

const (
	httpRetries    = 4
	maxRetryWait   = 10 * time.Second
	typingTimeout  = 30 * time.Second
	directEvent    = "m.direct"
	redactedToken  = "<redacted>"
	directPreset   = "trusted_private_chat"
	userAgent      = "any-agents-matrix-connector"
	messageEvents  = "m.room.message"
	contextNoLimit = "0"
)

// ErrForeignMedia is the refusal of Download for an mxc address that is malformed or names another
// server than the bot's own; no request is made. Task 7 maps it to the note foreign_media.
var ErrForeignMedia = errors.New("matrix: media address is malformed or on another server")

// Error is a refusal of the homeserver that is none of the errors of contract.
type Error struct {
	Status  int
	ErrCode string
	Message string
}

func (e *Error) Error() string {
	return fmt.Sprintf("matrix: HTTP %d %s: %s", e.Status, e.ErrCode, e.Message)
}

// Client is the bot's connection to the homeserver. Every call retries up to 4 times when the
// server is unreachable or answers 429, 502, 503 or 504, and waits as long as Retry-After says, at
// most 10 seconds; a retry has the same transaction id.
type Client struct {
	cfg config.Matrix
	mx  *mautrix.Client
}

var _ contract.Matrix = (*Client)(nil)

// New makes the client; it calls nothing.
func New(cfg config.Matrix) (*Client, error) {
	mx, err := mautrix.NewClient(cfg.HomeserverURL, id.UserID(cfg.UserID), cfg.AccessToken.Value())
	if err != nil {
		return nil, fmt.Errorf("matrix: homeserver address: %w", err)
	}
	mx.DeviceID = id.DeviceID(cfg.DeviceID)
	mx.UserAgent = userAgent
	mx.DefaultHTTPRetries = httpRetries
	mx.MaxHTTPBackoff = maxRetryWait
	return &Client{cfg: cfg, mx: mx}, nil
}

// serverName is the server part of the bot's user id: the homeserver's name.
func (c *Client) serverName() string {
	_, name, _ := strings.Cut(c.cfg.UserID, ":")
	return name
}

// SetBackoff sets the wait between two tries of a call that has no Retry-After; the default is
// 4 seconds, doubling. It is for tests.
func (c *Client) SetBackoff(d time.Duration) { c.mx.DefaultHTTPBackoff = d }

// CheckDevice fails when the token belongs to another user or device than the settings name:
// the server keeps transaction ids per device, so a changed device would post twice.
func (c *Client) CheckDevice(ctx context.Context) error {
	who, err := c.mx.Whoami(ctx)
	if err != nil {
		return c.mapError(ctx, err)
	}
	if string(who.UserID) != c.cfg.UserID {
		return fmt.Errorf("matrix: the token belongs to user %q, MATRIX_USER_ID is %q", who.UserID, c.cfg.UserID)
	}
	if string(who.DeviceID) != c.cfg.DeviceID {
		return fmt.Errorf("matrix: the token belongs to device %q, MATRIX_DEVICE_ID is %q", who.DeviceID, c.cfg.DeviceID)
	}
	return nil
}

// mapError turns an error of the library into one of contract.
func (c *Client) mapError(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var he mautrix.HTTPError
	if !errors.As(err, &he) || he.Response == nil || he.WrappedError != nil {
		return &contract.Unavailable{}
	}
	status := he.Response.StatusCode
	code := ""
	if he.RespError != nil {
		code = he.RespError.ErrCode
	}
	switch {
	case status == http.StatusUnauthorized || code == "M_UNKNOWN_TOKEN" || code == "M_MISSING_TOKEN":
		return fmt.Errorf("%w (HTTP %d %s)", contract.ErrMatrixAuth, status, code)
	case status == http.StatusForbidden:
		return fmt.Errorf("%w (%s)", contract.ErrForbidden, code)
	case status == http.StatusNotFound:
		return fmt.Errorf("%w (%s)", contract.ErrMatrixNotFound, code)
	case status == http.StatusTooManyRequests || status >= 500:
		return &contract.Unavailable{RetryAfter: retryafter.Parse(he.Response.Header.Get("Retry-After"), 0), RateLimited: status == http.StatusTooManyRequests}
	}
	msg := ""
	if he.RespError != nil {
		msg = he.RespError.Err
	}
	return &Error{Status: status, ErrCode: code, Message: strings.ReplaceAll(msg, c.cfg.AccessToken.Value(), redactedToken)}
}

// request makes one call of the client API; path elements are escaped.
func (c *Client) request(ctx context.Context, method string, path []any, query map[string]string, body, out any, attempts int) error {
	_, err := c.mx.MakeFullRequest(ctx, mautrix.FullRequest{
		Method:       method,
		URL:          c.mx.BuildURLWithQuery(mautrix.ClientURLPath(path), query),
		RequestJSON:  body,
		ResponseJSON: out,
		MaxAttempts:  attempts,
	})
	return c.mapError(ctx, err)
}

// Send puts one event; the same txnID gives the same event.
func (c *Client) Send(ctx context.Context, roomID, eventType, txnID string, content json.RawMessage) (string, error) {
	var out struct {
		EventID string `json:"event_id"`
	}
	err := c.request(ctx, http.MethodPut, []any{"v3", "rooms", roomID, "send", eventType, txnID}, nil, content, &out, 0)
	return out.EventID, err
}

// Typing shows or hides the typing notice, which expires after 30 s.
func (c *Client) Typing(ctx context.Context, roomID string, on bool) error {
	body := map[string]any{"typing": on}
	if on {
		body["timeout"] = typingTimeout.Milliseconds()
	}
	return c.request(ctx, http.MethodPut, []any{"v3", "rooms", roomID, "typing", c.cfg.UserID}, nil, body, nil, 0)
}

// MarkRead sends a public read receipt up to the event.
func (c *Client) MarkRead(ctx context.Context, roomID, eventID string) error {
	return c.request(ctx, http.MethodPost, []any{"v3", "rooms", roomID, "receipt", "m.read", eventID}, nil, struct{}{}, nil, 0)
}

// Upload puts a file into the media repository and returns its mxc address.
func (c *Client) Upload(ctx context.Context, data []byte, mime, name string) (string, error) {
	resp, err := c.mx.UploadMedia(ctx, mautrix.ReqUploadMedia{ContentBytes: data, ContentType: mime, FileName: name})
	if err != nil {
		return "", c.mapError(ctx, err)
	}
	return resp.ContentURI.String(), nil
}

// Download reads a file through the authenticated media endpoint. It gives ErrTooLarge when the
// file has more than maxBytes.
func (c *Client) Download(ctx context.Context, mxc string, maxBytes int64) ([]byte, error) {
	uri, err := id.ParseContentURI(mxc)
	if err != nil || uri.Homeserver != c.serverName() || uri.FileID == "" || strings.Contains(uri.FileID, "/") {
		return nil, ErrForeignMedia
	}
	resp, err := c.mx.Download(ctx, uri)
	if err != nil {
		return nil, c.mapError(ctx, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.ContentLength > maxBytes {
		return nil, contract.ErrTooLarge
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return nil, c.mapError(ctx, mautrix.HTTPError{Message: "read", WrappedError: err})
	}
	if int64(len(data)) > maxBytes {
		return nil, contract.ErrTooLarge
	}
	return data, nil
}

// Messages pages through a room's timeline from a token in direction "b" or "f". An empty from
// starts at the edge of the timeline, and so does the server when types is empty it takes every type.
func (c *Client) Messages(ctx context.Context, roomID, from, dir string, limit int, types []string) (contract.Page, error) {
	query := map[string]string{"dir": dir, "limit": strconv.Itoa(limit)}
	if from != "" {
		query["from"] = from
	}
	if len(types) > 0 {
		filter, _ := json.Marshal(map[string]any{"types": types})
		query["filter"] = string(filter)
	}
	var out struct {
		Start, End string
		Chunk      []json.RawMessage
	}
	if err := c.request(ctx, http.MethodGet, []any{"v3", "rooms", roomID, "messages"}, query, nil, &out, 0); err != nil {
		return contract.Page{}, err
	}
	return contract.Page{Events: out.Chunk, Start: out.Start, End: out.End}, nil
}

// EventToken returns the token a /messages call starts at the event with; empty when the server
// gives none.
func (c *Client) EventToken(ctx context.Context, roomID, eventID string) (string, error) {
	var out struct {
		Start string `json:"start"`
	}
	err := c.request(ctx, http.MethodGet, []any{"v3", "rooms", roomID, "context", eventID}, map[string]string{"limit": contextNoLimit}, nil, &out, 0)
	return out.Start, err
}

// Join joins a room the bot is invited to.
func (c *Client) Join(ctx context.Context, roomID string) error {
	return c.request(ctx, http.MethodPost, []any{"v3", "join", roomID}, nil, nil, nil, 0)
}

// Invite invites a user to a room. It is not repeated after a 5xx: the caller gets the error.
func (c *Client) Invite(ctx context.Context, roomID, userID string) error {
	return c.request(ctx, http.MethodPost, []any{"v3", "rooms", roomID, "invite"}, nil, map[string]string{"user_id": userID}, nil, 1)
}

// CreateDM makes a direct room with the user, invites the user and lists the room in m.direct. A
// failed m.direct update does not fail the call: the room exists and the caller must use it.
func (c *Client) CreateDM(ctx context.Context, userID string) (string, error) {
	var out struct {
		RoomID string `json:"room_id"`
	}
	body := map[string]any{"invite": []string{userID}, "is_direct": true, "preset": directPreset}
	if err := c.request(ctx, http.MethodPost, []any{"v3", "createRoom"}, nil, body, &out, 1); err != nil {
		return "", err
	}
	direct, err := c.direct(ctx)
	if err == nil {
		direct[userID] = append(direct[userID], out.RoomID)
		err = c.request(ctx, http.MethodPut, []any{"v3", "user", c.cfg.UserID, "account_data", directEvent}, nil, direct, nil, 0)
	}
	if err != nil {
		slogger().Warn("m.direct not updated", "room", out.RoomID, "error_kind", errkind.Of(err))
	}
	return out.RoomID, nil
}

// direct reads the m.direct account data: user id to rooms.
func (c *Client) direct(ctx context.Context) (map[string][]string, error) {
	direct := map[string][]string{}
	err := c.request(ctx, http.MethodGet, []any{"v3", "user", c.cfg.UserID, "account_data", directEvent}, nil, nil, &direct, 0)
	if errors.Is(err, contract.ErrMatrixNotFound) {
		return map[string][]string{}, nil
	}
	return direct, err
}

// FindDM returns the newest direct room with the user in which the bot is joined and the user is
// joined or invited.
func (c *Client) FindDM(ctx context.Context, userID string) (string, bool, error) {
	direct, err := c.direct(ctx)
	if err != nil {
		return "", false, err
	}
	for _, roomID := range slices.Backward(direct[userID]) {
		state, err := c.roomState(ctx, roomID)
		if errors.Is(err, contract.ErrForbidden) || errors.Is(err, contract.ErrMatrixNotFound) {
			continue
		}
		if err != nil {
			return "", false, err
		}
		if ownJoined(state, c.cfg.UserID) && memberIn(state, userID, "join", "invite") {
			return roomID, true, nil
		}
	}
	return "", false, nil
}

func memberIn(state []rawEvent, userID string, memberships ...string) bool {
	for _, e := range state {
		if e.Type == "m.room.member" && e.StateKey != nil && *e.StateKey == userID && slices.Contains(memberships, e.membership()) {
			return true
		}
	}
	return false
}

func ownJoined(state []rawEvent, userID string) bool { return memberIn(state, userID, "join") }

// The calls only the sync loop makes.

func (c *Client) createFilter(ctx context.Context, filter any) (string, error) {
	var out struct {
		FilterID string `json:"filter_id"`
	}
	err := c.request(ctx, http.MethodPost, []any{"v3", "user", c.cfg.UserID, "filter"}, nil, filter, &out, 0)
	return out.FilterID, err
}

func (c *Client) getFilter(ctx context.Context, filterID string) (json.RawMessage, error) {
	var out json.RawMessage
	err := c.request(ctx, http.MethodGet, []any{"v3", "user", c.cfg.UserID, "filter", filterID}, nil, nil, &out, 0)
	return out, err
}

// sync makes one /sync call. It has no retries: the sync loop waits and tries again itself.
func (c *Client) sync(ctx context.Context, since, filterID string) (*syncResponse, error) {
	query := map[string]string{"timeout": strconv.FormatInt(c.cfg.SyncTimeout.Milliseconds(), 10), "filter": filterID}
	if since != "" {
		query["since"] = since
	} else {
		query["timeout"] = "0"
	}
	var out syncResponse
	if err := c.request(ctx, http.MethodGet, []any{"v3", "sync"}, query, nil, &out, 1); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) roomState(ctx context.Context, roomID string) ([]rawEvent, error) {
	var raw []json.RawMessage
	if err := c.request(ctx, http.MethodGet, []any{"v3", "rooms", roomID, "state"}, nil, nil, &raw, 0); err != nil {
		return nil, err
	}
	return decodeEvents(raw), nil
}

// resolveAlias returns the room the room directory has for the alias, empty when it has none.
func (c *Client) resolveAlias(ctx context.Context, alias string) (string, error) {
	var out struct {
		RoomID string `json:"room_id"`
	}
	err := c.request(ctx, http.MethodGet, []any{"v3", "directory", "room", alias}, nil, nil, &out, 0)
	if errors.Is(err, contract.ErrMatrixNotFound) {
		return "", nil
	}
	return out.RoomID, err
}
