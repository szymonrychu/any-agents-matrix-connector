// Package bridge is the client of the Messenger bridge's provisioning API
// (/_matrix/provision/v3 of mautrix-meta) and the parser of the targets of a room request.
//
// The bot calls the API with its own Matrix access token and ?user_id=<bot>: the bridge checks
// the token against the homeserver and acts on that user's own Facebook login. The secret is
// never part of an error, a log line or a print of the client, and the client follows no redirect:
// the Authorization header would go with it.
package bridge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/config"
)

const (
	timeout       = 30 * time.Second
	maxAnswer     = 1 << 20
	redacted      = "<redacted>"
	unexpectedMsg = "unexpected provisioning answer"

	// Limits on what the bridge says before it goes to an agent or the database.
	MaxName    = 200 // characters of a name
	maxID      = 64
	maxMatrix  = 255 // a Matrix id
	maxCode    = 64
	maxMessage = 200
)

// clip cuts text to n characters.
func clip(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}

// ErrNotConfigured is the answer of every call of a client without MATRIX_BRIDGE_PROVISIONING_URL.
var ErrNotConfigured = errors.New("bridge: not configured")

// User is a Facebook user as the bridge resolves it: numeric id, name, ghost and DM portal. A
// field the bridge does not know is empty.
type User struct{ ID, Name, MXID, DMRoom string }

// Whoami is the bridge's view of the bot's login.
type Whoami struct {
	ManagementRoom string          `json:"management_room"`
	CommandPrefix  string          `json:"command_prefix"`
	Logins         json.RawMessage `json:"logins"`
}

// Error is a failed call: the HTTP status (0 for a transport error), the errcode and the text.
// A transport error and a 5xx are Unavailable: a later try may work.
type Error struct {
	Status      int
	Code        string
	Message     string
	Unavailable bool
}

func (e *Error) Error() string {
	if e.Status == 0 {
		return "bridge: " + e.Message
	}
	return fmt.Sprintf("bridge: HTTP %d %s: %s", e.Status, e.Code, e.Message)
}

// IsUnavailable tells whether err is an Error that a later try may overcome.
func IsUnavailable(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.Unavailable
}

// Client calls the provisioning API.
type Client struct {
	base, userID, token string
	http                *http.Client
}

// New makes the client; it calls nothing. An empty ProvisioningURL gives a client that is not
// Configured.
func New(cfg config.Bridge) *Client {
	return &Client{
		base: strings.TrimRight(cfg.ProvisioningURL, "/"), userID: cfg.UserID, token: cfg.AccessToken.Value(),
		http: &http.Client{
			Timeout:       timeout,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

// Configured tells whether the bridge has an address.
func (c *Client) Configured() bool { return c.base != "" }

// String and GoString keep the secret out of prints.
func (c *Client) String() string   { return "bridge.Client{" + c.base + "}" }
func (c *Client) GoString() string { return c.String() }

// Whoami returns the bridge's view of the user: logins, management room, command prefix.
func (c *Client) Whoami(ctx context.Context) (Whoami, error) {
	var w Whoami
	err := c.do(ctx, http.MethodGet, "/v3/whoami", nil, &w)
	return w, err
}

// SearchUsers returns the people the login can message whose name matches the query.
func (c *Client) SearchUsers(ctx context.Context, query string) ([]User, error) {
	body, _ := json.Marshal(map[string]string{"query": query})
	var out struct {
		Results []json.RawMessage `json:"results"`
	}
	if err := c.do(ctx, http.MethodPost, "/v3/search_users", body, &out); err != nil {
		return nil, err
	}
	users := make([]User, 0, len(out.Results))
	for _, raw := range out.Results {
		u, err := parseUser(raw)
		if err != nil {
			return nil, err
		}
		users = append(users, u)
	}
	return users, nil
}

// CreateDM opens, or finds, the DM portal with the Facebook user; DMRoom is its room. The bridge
// answers the same for a portal that exists, so a second call is harmless.
func (c *Client) CreateDM(ctx context.Context, facebookID string) (User, error) {
	var raw json.RawMessage
	if err := c.do(ctx, http.MethodPost, "/v3/create_dm/"+url.PathEscape(facebookID), nil, &raw); err != nil {
		return User{}, err
	}
	return parseUser(raw)
}

func parseUser(raw json.RawMessage) (User, error) {
	var body map[string]any
	if json.Unmarshal(raw, &body) != nil {
		return User{}, &Error{Message: unexpectedMsg}
	}
	str := func(key string) string {
		s, _ := body[key].(string)
		return s
	}
	if str("id") == "" {
		return User{}, &Error{Message: unexpectedMsg}
	}
	if len([]rune(str("id"))) > maxID {
		return User{}, &Error{Message: unexpectedMsg}
	}
	return User{ID: str("id"), Name: clip(str("name"), MaxName), MXID: clip(str("mxid"), maxMatrix), DMRoom: clip(str("dm_room_mxid"), maxMatrix)}, nil
}

func (c *Client) redact(s string) string {
	if c.token == "" {
		return s
	}
	return strings.ReplaceAll(s, c.token, redacted)
}

// do makes one call. A transport error keeps only the cause, not the URL.
func (c *Client) do(ctx context.Context, method, path string, body []byte, out any) error {
	if !c.Configured() {
		return ErrNotConfigured
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path+"?user_id="+url.QueryEscape(c.userID), bytes.NewReader(body))
	if err != nil {
		return &Error{Message: "bad request"}
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return &Error{Message: c.redact(err.Error()), Unavailable: true}
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswer))
	if err != nil {
		return &Error{Status: resp.StatusCode, Message: "answer not read", Unavailable: true}
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		if json.Unmarshal(data, out) != nil {
			return &Error{Status: resp.StatusCode, Message: "response is not JSON"}
		}
		return nil
	}
	e := &Error{Status: resp.StatusCode, Message: http.StatusText(resp.StatusCode), Unavailable: resp.StatusCode >= 500}
	var problem struct {
		ErrCode string `json:"errcode"`
		Error   string `json:"error"`
	}
	if json.Unmarshal(data, &problem) == nil {
		e.Code = clip(c.redact(problem.ErrCode), maxCode)
		if problem.Error != "" {
			e.Message = problem.Error
		}
	}
	e.Message = clip(c.redact(e.Message), maxMessage)
	return e
}
