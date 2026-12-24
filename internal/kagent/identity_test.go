package kagent_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/kagent"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/kagent/fakekagent"
)

const audience = "any-agents-matrix-connector"

func request(authorization string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	if authorization != "" {
		r.Header.Set("Authorization", authorization)
	}
	return r
}

func TestResolveIdentity_UsesCallerAuthorization(t *testing.T) {
	srv, c, _ := fake(t)
	session := newSession(t, c)
	header := "Bearer " + srv.ActorJWT(session, audience, "kagent-agent-info")
	before := len(srv.Calls())
	got, err := c.ResolveIdentity(t.Context(), header)
	if err != nil || got.SessionID != session || got.Agent != agent {
		t.Fatalf("ResolveIdentity = %+v, %v", got, err)
	}
	seen := srv.Calls()[before:]
	if len(seen) != 1 || seen[0].Method != "ResolveAgentIdentity" || seen[0].Authorization != header {
		t.Fatalf("the fake saw %+v, want one lookup with exactly the caller's Authorization", seen)
	}
}

func TestAuthenticator(t *testing.T) {
	srv, c, _ := fake(t)
	session := newSession(t, c)
	auth := kagent.NewAuthenticator(c, audience)

	t.Run("good token", func(t *testing.T) {
		got, err := auth.Authenticate(request("Bearer " + srv.ActorJWT(session, "kagent-agent-info", audience)))
		if err != nil || got != (contract.Caller{Agent: agent, SessionID: session}) {
			t.Fatalf("Authenticate = %+v, %v", got, err)
		}
	})
	t.Run("audience as one string", func(t *testing.T) {
		if _, err := auth.Authenticate(request("Bearer " + srv.ActorJWT(session, audience))); err != nil {
			t.Fatal(err)
		}
	})
	refused := map[string]string{
		"missing header":  "",
		"not a bearer":    "Basic abc",
		"not a JWT":       "Bearer abc",
		"expired":         "Bearer " + srv.ExpiredActorJWT(session, audience),
		"wrong audience":  "Bearer " + srv.ActorJWT(session, "kagent-agent-info"),
		"no audience":     "Bearer " + srv.ActorJWT(session),
		"unknown session": "Bearer " + srv.ActorJWT(session, audience)[:10] + "x.y.z",
	}
	for name, header := range refused {
		t.Run(name, func(t *testing.T) {
			if _, err := auth.Authenticate(request(header)); !errors.Is(err, contract.ErrUnauthenticated) {
				t.Fatalf("err = %v, want ErrUnauthenticated", err)
			}
		})
	}
	t.Run("deleted session", func(t *testing.T) {
		token := srv.ActorJWT(session, audience)
		srv.DeleteSession(session)
		if _, err := auth.Authenticate(request("Bearer " + token)); !errors.Is(err, contract.ErrUnauthenticated) {
			t.Fatalf("err = %v, want ErrUnauthenticated", err)
		}
	})
	t.Run("kagent down is no refusal", func(t *testing.T) {
		token := srv.ActorJWT(session, audience)
		srv.Close()
		_, err := auth.Authenticate(request("Bearer " + token))
		if !errors.Is(err, contract.ErrUnavailable) || errors.Is(err, contract.ErrUnauthenticated) {
			t.Fatalf("err = %v, want ErrUnavailable", err)
		}
	})
}

// A turn of the fake calls a tool over MCP with an actor token; the authenticator names its session.
func TestFakeTurnCallsToolWithActorJWT(t *testing.T) {
	srv, c, _ := fake(t)
	session := newSession(t, c)
	auth := kagent.NewAuthenticator(c, audience)

	var mu sync.Mutex
	var callers []contract.Caller
	tools := mcp.NewServer(&mcp.Implementation{Name: "tools", Version: "0"}, nil)
	type none struct{}
	mcp.AddTool(tools, &mcp.Tool{Name: "ping"}, func(context.Context, *mcp.CallToolRequest, none) (*mcp.CallToolResult, none, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "pong"}}}, none{}, nil
	})
	mcpHandler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return tools }, &mcp.StreamableHTTPOptions{Stateless: true})
	toolSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		caller, err := auth.Authenticate(r)
		if err != nil {
			http.Error(w, "unauthenticated", http.StatusUnauthorized)
			return
		}
		mu.Lock()
		callers = append(callers, caller)
		mu.Unlock()
		mcpHandler.ServeHTTP(w, r)
	}))
	t.Cleanup(toolSrv.Close)
	srv.ToolsURL = toolSrv.URL

	result := make(chan string, 1)
	srv.OnTurn(func(tn fakekagent.Turn) {
		res, err := tn.CallTool(context.Background(), "ping", nil)
		if err != nil || res.IsError || len(res.Content) != 1 {
			result <- "error"
			return
		}
		result <- res.Content[0].(*mcp.TextContent).Text
	})
	if _, err := c.Send(t.Context(), agent, session, "m-1", "hello"); err != nil {
		t.Fatal(err)
	}
	if got := <-result; got != "pong" {
		t.Fatalf("tool result %q", got)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(callers) == 0 {
		t.Fatal("the tool server saw no call")
	}
	for _, got := range callers {
		if got != (contract.Caller{Agent: agent, SessionID: session}) {
			t.Fatalf("caller = %+v", got)
		}
	}
}
