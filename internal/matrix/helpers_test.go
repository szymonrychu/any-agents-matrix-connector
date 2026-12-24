package matrix

import (
	"context"
	"testing"
	"time"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/config"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/matrix/fakesynapse"
)

const (
	bot    = "@bot:example.com"
	alice  = "@alice:example.com"
	bridge = "@bridgebot:example.com"
	roomA  = "!a:example.com"
	roomB  = "!b:example.com"
)

func newClient(t *testing.T, f *fakesynapse.Server) *Client {
	t.Helper()
	c, err := New(contract.Connector{HomeserverURL: f.URL, UserID: bot, AccessToken: config.Secret(f.Token)})
	if err != nil {
		t.Fatal(err)
	}
	c.SetBackoff(time.Millisecond)
	return c
}

func text(body string) map[string]any { return map[string]any{"msgtype": "m.text", "body": body} }

func contextCancelled() (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx, cancel
}
