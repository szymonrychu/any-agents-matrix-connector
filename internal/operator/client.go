// Package operator is the client of the session operator's HTTP API.
package operator

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"go.mau.fi/util/retryafter"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract"
)

var _ contract.Operator = (*Client)(nil)

const (
	timeout = 30 * time.Second
	// maxAnswer bounds what is read of an answer.
	maxAnswer = 1 << 20
)

// Client calls the operator; every call is one try with the token it is given.
type Client struct {
	base string
	http *http.Client
}

// New makes a client of the operator at baseURL; it calls nothing.
func New(baseURL string) *Client {
	return &Client{base: strings.TrimRight(baseURL, "/"), http: &http.Client{Timeout: timeout}}
}

// Post hands the message to its pool; a repeated id is taken once.
func (c *Client) Post(ctx context.Context, token string, m contract.PoolMessage) error {
	body, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return c.call(ctx, token, http.MethodPost, "/v1/messages", body, http.StatusAccepted, nil)
}

// Session reads the uid and the key of a living session.
func (c *Client) Session(ctx context.Context, token, namespace, name string) (contract.SessionInfo, error) {
	var out contract.SessionInfo
	path := "/v1/sessions/" + url.PathEscape(namespace) + "/" + url.PathEscape(name)
	err := c.call(ctx, token, http.MethodGet, path, nil, http.StatusOK, &out)
	return out, err
}

// Pool is nil when token opens the pool.
func (c *Client) Pool(ctx context.Context, token, namespace, pool string) error {
	path := "/v1/pools/" + url.PathEscape(namespace) + "/" + url.PathEscape(pool) + "/queue"
	return c.call(ctx, token, http.MethodGet, path, nil, http.StatusOK, nil)
}

func (c *Client) call(ctx context.Context, token, method, path string, body []byte, want int, out any) error {
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, bytes.NewReader(body))
	if err != nil {
		return &contract.Unavailable{}
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return &contract.Unavailable{}
	}
	defer func() { _ = res.Body.Close() }()
	answer := io.LimitReader(res.Body, maxAnswer)

	switch status := res.StatusCode; {
	case status == want:
		if out != nil && json.NewDecoder(answer).Decode(out) != nil {
			return &contract.Unavailable{}
		}
		return nil
	case status == http.StatusUnauthorized || status == http.StatusForbidden || status == http.StatusNotFound:
		return contract.ErrOperatorNotFound
	case status >= 400 && status < 500 && status != http.StatusRequestTimeout && status != http.StatusTooManyRequests:
		var refusal struct {
			Error string `json:"error"`
		}
		_ = json.NewDecoder(answer).Decode(&refusal)
		return &contract.OperatorRefused{Status: status, Code: refusal.Error}
	default:
		return &contract.Unavailable{RetryAfter: retryafter.Parse(res.Header.Get("Retry-After"), 0), RateLimited: status == http.StatusTooManyRequests}
	}
}
