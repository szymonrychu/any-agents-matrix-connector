// Package matrix is the connector's side of Matrix: the client of the homeserver and the parsing
// of its events.
package matrix

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"go.mau.fi/util/retryafter"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/id"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract"
)

const (
	httpRetries    = 4
	maxRetryWait   = 10 * time.Second
	redactedToken  = "<redacted>"
	userAgent      = "any-agents-matrix-connector"
	contextNoLimit = "0"
	uploadTimeout  = 5 * time.Minute // the library's own 180 s would cut a slow upload
	positionPrefix = "io.any-agents.matrix-connector."
	receiptType    = "m.receipt"
)

var _ contract.Matrix = (*Client)(nil)

// ErrForeignMedia is the refusal of Download for an mxc address that is malformed or names another
// server than the bot's own; no request is made.
var ErrForeignMedia = errors.New("matrix: media address is malformed or on another server")

// Error is a refusal of the homeserver that is none of the errors of contract.
type Error struct {
	Status  int
	ErrCode string
	Message string
}

// Is makes every Error a contract.ErrMatrixRefused.
func (e *Error) Is(target error) bool { return target == contract.ErrMatrixRefused }

func (e *Error) Error() string {
	return fmt.Sprintf("matrix: HTTP %d %s: %s", e.Status, e.ErrCode, e.Message)
}

// Client is the bot's connection to the homeserver. Every call retries up to 4 times when the
// server is unreachable or answers 429, 502, 503 or 504, and waits as long as Retry-After says, at
// most 10 seconds; a retry has the same transaction id.
type Client struct {
	con contract.Connector
	mx  *mautrix.Client
}

// New makes the client; it calls nothing.
func New(c contract.Connector) (*Client, error) {
	mx, err := mautrix.NewClient(c.HomeserverURL, id.UserID(c.UserID), c.AccessToken.Value())
	if err != nil {
		return nil, fmt.Errorf("matrix: homeserver address: %w", err)
	}
	mx.UserAgent = userAgent
	mx.DefaultHTTPRetries = httpRetries
	mx.MaxHTTPBackoff = maxRetryWait
	return &Client{con: c, mx: mx}, nil
}

// serverName is the server part of the bot's user id: the homeserver's name.
func (c *Client) serverName() string {
	_, name, _ := strings.Cut(c.con.UserID, ":")
	return name
}

// SetBackoff sets the wait between two tries of a call that has no Retry-After; the default is
// 4 seconds, doubling. It is for tests.
func (c *Client) SetBackoff(d time.Duration) { c.mx.DefaultHTTPBackoff = d }

// CheckUser fails when the token belongs to another user than the connector object names.
func (c *Client) CheckUser(ctx context.Context) error {
	who, err := c.mx.Whoami(ctx)
	if err != nil {
		return c.mapError(ctx, err)
	}
	if string(who.UserID) != c.con.UserID {
		return fmt.Errorf("%w: it belongs to user %q, the connector names %q", contract.ErrMatrixAuth, who.UserID, c.con.UserID)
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
		return &contract.Unavailable{RetryAfter: retryafter.Parse(he.Response.Header.Get("Retry-After"), 0)}
	case status == http.StatusRequestEntityTooLarge:
		return contract.ErrTooLarge
	}
	msg := ""
	if he.RespError != nil {
		msg = he.RespError.Err
	}
	return &Error{Status: status, ErrCode: code, Message: strings.ReplaceAll(msg, c.con.AccessToken.Value(), redactedToken)}
}

// request makes one call of the client API; path elements are escaped. It decodes the answer itself:
// the library uses encoding/json/v2, which refuses a whole answer for one event with invalid UTF-8
// or a repeated name.
func (c *Client) request(ctx context.Context, method string, path []any, query map[string]string, body, out any, attempts int) error {
	raw, err := c.mx.MakeFullRequest(ctx, mautrix.FullRequest{
		Method:      method,
		URL:         c.mx.BuildURLWithQuery(mautrix.ClientURLPath(path), query),
		RequestJSON: body,
		MaxAttempts: attempts,
	})
	if err != nil || out == nil {
		return c.mapError(ctx, err)
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return c.mapError(ctx, mautrix.HTTPError{Message: "decode", WrappedError: err})
	}
	return nil
}

// Send puts one event; the same txnID gives the same event.
func (c *Client) Send(ctx context.Context, roomID, eventType, txnID string, content json.RawMessage) (string, error) {
	var out struct {
		EventID string `json:"event_id"`
	}
	err := c.request(ctx, http.MethodPut, []any{"v3", "rooms", roomID, "send", eventType, txnID}, nil, content, &out, 0)
	return out.EventID, err
}

// MarkRead sends a public read receipt up to the event.
func (c *Client) MarkRead(ctx context.Context, roomID, eventID string) error {
	return c.request(ctx, http.MethodPost, []any{"v3", "rooms", roomID, "receipt", "m.read", eventID}, nil, struct{}{}, nil, 0)
}

// UploadStream puts a file of size bytes into the media repository and returns its mxc address. It
// makes one try: a stream cannot be read again.
func (c *Client) UploadStream(ctx context.Context, body io.Reader, size int64, mime, name string) (string, error) {
	hc := *c.mx.Client
	hc.Timeout = uploadTimeout
	req := mautrix.ReqUploadMedia{Content: body, ContentLength: size, ContentType: mime, FileName: name, Client: &hc}
	if size == 0 { // the library reads a length of 0 as unknown
		req.Content, req.ContentBytes = nil, []byte{}
	}
	resp, err := c.mx.UploadMedia(context.WithValue(ctx, mautrix.MaxAttemptsContextKey, 1), req)
	if err != nil {
		return "", c.mapError(ctx, err)
	}
	return resp.ContentURI.String(), nil
}

// UploadLimit is the largest upload the server takes, 0 when it names none.
func (c *Client) UploadLimit(ctx context.Context) (int64, error) {
	cfg, err := c.mx.GetMediaConfig(ctx)
	if err != nil {
		return 0, c.mapError(ctx, err)
	}
	return cfg.UploadSize, nil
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

// Messages pages back through a room's timeline, newest first. An empty from starts now; without
// types it takes every type.
func (c *Client) Messages(ctx context.Context, roomID, from string, limit int, types []string) (contract.Page, error) {
	query := map[string]string{"dir": "b", "limit": strconv.Itoa(limit)}
	if from != "" {
		query["from"] = from
	}
	if len(types) > 0 {
		filter, _ := json.Marshal(map[string]any{"types": types})
		query["filter"] = string(filter)
	}
	var out struct {
		End   string            `json:"end"`
		Chunk []json.RawMessage `json:"chunk"`
	}
	if err := c.request(ctx, http.MethodGet, []any{"v3", "rooms", roomID, "messages"}, query, nil, &out, 0); err != nil {
		return contract.Page{}, err
	}
	return contract.Page{Events: out.Chunk, End: out.End}, nil
}

// Event reads one event of the room; an event of another room is not found.
func (c *Client) Event(ctx context.Context, roomID, eventID string) (json.RawMessage, error) {
	var out json.RawMessage
	err := c.request(ctx, http.MethodGet, []any{"v3", "rooms", roomID, "event", eventID}, nil, nil, &out, 0)
	return out, err
}

func (c *Client) roomState(ctx context.Context, roomID string) ([]rawEvent, error) {
	var out []json.RawMessage
	if err := c.request(ctx, http.MethodGet, []any{"v3", "rooms", roomID, "state"}, nil, nil, &out, 0); err != nil {
		return nil, err
	}
	return decodeEvents(out), nil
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

// positionType is per connector object: two of them may share one account.
func (c *Client) positionType() string {
	return positionPrefix + c.con.Namespace + "." + c.con.Name
}

type savedPosition struct {
	NextBatch string            `json:"next_batch"`
	Posted    map[string]string `json:"posted,omitempty"` // room id to the last event posted or ignored
}

// Position is the saved sync position, empty without one, and the place of each room.
func (c *Client) Position(ctx context.Context) (string, map[string]string, error) {
	var p savedPosition
	err := c.mapError(ctx, c.mx.GetAccountData(ctx, c.positionType(), &p))
	if errors.Is(err, contract.ErrMatrixNotFound) {
		return "", nil, nil
	}
	return p.NextBatch, p.Posted, err
}

// SavePosition keeps the sync position and the places of the rooms in the bot's account data.
func (c *Client) SavePosition(ctx context.Context, next string, posted map[string]string) error {
	return c.mapError(ctx, c.mx.SetAccountData(ctx, c.positionType(), savedPosition{next, posted}))
}

// Receipt is the event the bot read last in the room, empty without one. Matrix has no call for it:
// it comes with a sync without a position.
func (c *Client) Receipt(ctx context.Context, roomID string) (string, error) {
	none := map[string]any{"types": []string{}}
	resp, err := c.sync(ctx, "", map[string]any{
		"presence":     none,
		"account_data": none,
		"room": map[string]any{
			"rooms":        []string{roomID},
			"timeline":     map[string]any{"limit": 1},
			"state":        none,
			"account_data": none,
			"ephemeral":    map[string]any{"types": []string{receiptType}},
		},
	}, 0)
	if err != nil || resp.Rooms.Join[roomID] == nil {
		return "", err
	}
	var last string
	var lastTS int64
	for _, raw := range resp.Rooms.Join[roomID].Ephemeral.Events {
		var e struct {
			Type    string `json:"type"`
			Content map[string]map[string]map[string]struct {
				TS int64 `json:"ts"`
			} `json:"content"`
		}
		if json.Unmarshal(raw, &e) != nil || e.Type != receiptType {
			continue
		}
		for eventID, kinds := range e.Content {
			for _, kind := range []string{"m.read", "m.read.private"} {
				if r, ok := kinds[kind][c.con.UserID]; ok && (last == "" || r.TS > lastTS) {
					last, lastTS = eventID, r.TS
				}
			}
		}
	}
	return last, nil
}

// The calls only the sync loop makes.

type eventList struct {
	Events []json.RawMessage `json:"events"`
}

type joinedRoom struct {
	State     eventList `json:"state"`
	Ephemeral eventList `json:"ephemeral"`
	Timeline  struct {
		Events  []json.RawMessage `json:"events"`
		Limited bool              `json:"limited"`
	} `json:"timeline"`
}

type syncResponse struct {
	NextBatch string `json:"next_batch"`
	Rooms     struct {
		Join   map[string]*joinedRoom     `json:"join"`
		Invite map[string]struct{}        `json:"invite"`
		Leave  map[string]json.RawMessage `json:"leave"`
	} `json:"rooms"`
}

// sync makes one /sync call with the filter sent inline. It has no retries: the sync loop waits
// and tries again itself.
func (c *Client) sync(ctx context.Context, since string, filter any, timeout time.Duration) (*syncResponse, error) {
	raw, err := json.Marshal(filter)
	if err != nil {
		return nil, fmt.Errorf("matrix: filter: %w", err)
	}
	query := map[string]string{"timeout": strconv.FormatInt(timeout.Milliseconds(), 10), "filter": string(raw)}
	if since != "" {
		query["since"] = since
	}
	var out syncResponse
	if err := c.request(ctx, http.MethodGet, []any{"v3", "sync"}, query, nil, &out, 1); err != nil {
		return nil, err
	}
	return &out, nil
}
