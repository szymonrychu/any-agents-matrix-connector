package roomreq

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/settings"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/store"
)

func wantCode(t *testing.T, err error, code string) {
	t.Helper()
	var te *contract.ToolError
	if !errors.As(err, &te) || te.Code != code {
		t.Errorf("err = %v, want code %s", err, code)
	}
}

func TestRequest_NeedsPermission(t *testing.T) {
	r := newRig(t)
	for _, in := range []Input{
		{Action: "open", Target: "111"},
		{Action: "invite", Target: "@carol:example.org", RoomID: "!mx:example.com"},
		{Action: "accept", RoomID: "!req:example.com"},
	} {
		_, err := r.ask(in)
		wantCode(t, err, "not_permitted")
	}
	r.permit("ns/other")
	_, err := r.ask(Input{Action: "open", Target: "111"})
	wantCode(t, err, "not_permitted")
	if r.requestCount() != 0 || len(r.outbound()) != 0 {
		t.Errorf("stored: %d requests, %d outbound rows", r.requestCount(), len(r.outbound()))
	}
	if err := r.sets.SetAgentRight(t.Context(), agentName, false); err != nil {
		t.Fatal(err)
	}
	_, err = r.ask(Input{Action: "open", Target: "111"})
	wantCode(t, err, "not_permitted")
}

func TestRequest_NoticeInOwnerRoom(t *testing.T) {
	r := newRig(t)
	r.permit(agentName)
	r.exec("INSERT INTO users (user_id, display_name, facebook_id) VALUES ('@facebook_111:example.com', 'Alice Secret', '111')")
	out := r.mustAsk(Input{Action: "open", Target: "111"})
	if out.Status != "pending_confirmation" {
		t.Errorf("out = %+v", out)
	}
	rows := r.outbound()
	if len(rows) != 1 {
		t.Fatalf("outbound = %+v", rows)
	}
	o := rows[0]
	id := strings.TrimPrefix(out.ID, "r")
	if o.RoomID != ownerRoom || o.Kind != "notice" || o.Body != "A chat request is waiting: "+pageURL+"requests" || o.TxnID != "kmc-d"+id+"-0" || o.EventType != "m.room.message" {
		t.Errorf("row = %+v", o)
	}
	if strings.Contains(o.Body, "Alice") || strings.Contains(o.Body, "111") {
		t.Errorf("the notice names the target: %q", o.Body)
	}
}

func TestRequest_NoNoticeWithoutOwnerRoom(t *testing.T) {
	r := newRig(t)
	r.sets.Update(func(d *settings.Data) { d.Connector.OwnerRoom = "" })
	r.permit(agentName)
	r.mustAsk(Input{Action: "open", Target: "111"})
	if n := len(r.outbound()); n != 0 {
		t.Errorf("%d outbound rows", n)
	}
}

func TestRequest_ByTarget(t *testing.T) {
	r := newRig(t)
	r.permit(agentName)
	r.exec("INSERT INTO users (user_id, display_name, facebook_id) VALUES ('@facebook_111:example.com', 'Alice A', '111'), ('@carol:example.com', 'Carol', NULL), ('@bot:example.com', 'Agents', NULL)")
	for _, c := range []struct {
		name, target                string
		status, kind, value, person string
	}{
		{"facebook id", "111", "pending_confirmation", "facebook", "111", "Alice A"},
		{"matrix id", "@dave:example.org", "pending_confirmation", "matrix", "@dave:example.org", ""},
		{"profile link", "https://m.facebook.com/profile.php?id=4242&ref=x", "pending_confirmation", "facebook", "4242", ""},
		{"unique local name", "alice a", "pending_confirmation", "facebook", "111", "Alice A"},
		{"local name without facebook id", "Carol", "pending_confirmation", "matrix", "@carol:example.com", "Carol"},
		{"the bot is no match", "Agents", "resolving", "name", "Agents", ""},
		{"unknown name", "Nobody Known", "resolving", "name", "Nobody Known", ""},
	} {
		out := r.mustAsk(Input{Action: "open", Target: c.target})
		var id int64
		_, _ = fmt.Sscanf(out.ID, "r%d", &id)
		row := r.get(id)
		if out.Status != c.status || row.Status != c.status || str(row.TargetKind) != c.kind || str(row.Target) != c.value {
			t.Errorf("%s: out %+v row %+v", c.name, out, row)
		}
		if c.person != "" && str(row.DisplayName) != c.person {
			t.Errorf("%s: display name %q", c.name, str(row.DisplayName))
		}
		if row.Agent == nil || *row.Agent != agentName || row.SessionID == nil {
			t.Errorf("%s: agent and session = %v %v", c.name, row.Agent, row.SessionID)
		}
	}
}

func TestRequest_AmbiguousNameGivesCandidates(t *testing.T) {
	r := newRig(t)
	r.permit(agentName)
	r.exec("INSERT INTO users (user_id, display_name, facebook_id) VALUES ('@facebook_111:example.com', 'Alice A', '111'), ('@facebook_333:example.com', 'Alice A', '333')")
	out := r.mustAsk(Input{Action: "open", Target: "Alice A"})
	if out.Status != "candidates" || len(out.Candidates) != 2 || out.Candidates[0] != "Alice A" {
		t.Errorf("out = %+v", out)
	}
	var id int64
	_, _ = fmt.Sscanf(out.ID, "r%d", &id)
	var got []map[string]any
	if err := json.Unmarshal(r.get(id).Candidates, &got); err != nil || len(got) != 2 || got[0]["facebook_id"] != "111" || got[1]["user_id"] != "@facebook_333:example.com" {
		t.Errorf("candidates = %s %v", r.get(id).Candidates, err)
	}
	if n := len(r.outbound()); n != 1 {
		t.Errorf("a request with candidates waits for the owner: %d notices", n)
	}
}

func TestRequest_ResolvingHasNoNoticeYet(t *testing.T) {
	r := newRig(t)
	r.permit(agentName)
	r.mustAsk(Input{Action: "open", Target: "Nobody Known"})
	if n := len(r.outbound()); n != 0 {
		t.Errorf("the owner has nothing to decide yet: %d notices", n)
	}
}

func TestRequest_InvalidTargets(t *testing.T) {
	r := newRig(t)
	r.permit(agentName)
	for _, target := range []string{"", "   ", bot, botBridge, "https://x.example.org/a", "https://facebook.com/john.smith"} {
		_, err := r.ask(Input{Action: "open", Target: target})
		wantCode(t, err, "invalid_target")
	}
	_, err := r.ask(Input{Action: "open", Target: "https://facebook.com/john.smith"})
	if err == nil || !strings.Contains(err.Error(), "profile.php?id=") {
		t.Errorf("the vanity refusal does not say what to pass: %v", err)
	}
	_, err = r.ask(Input{Action: "dance", Target: "111"})
	wantCode(t, err, "invalid_target")
	if r.requestCount() != 0 || len(r.outbound()) != 0 {
		t.Errorf("stored: %d requests, %d outbound rows", r.requestCount(), len(r.outbound()))
	}
}

func TestRequest_RateLimit(t *testing.T) {
	r := newRig(t)
	r.sets.Update(func(d *settings.Data) { d.Connector.Limits.Agent.RoomRequestsPerHour = 1 })
	r.permit(agentName)
	_, err := r.ask(Input{Action: "open", Target: "https://facebook.com/vanity"})
	wantCode(t, err, "invalid_target")
	r.mustAsk(Input{Action: "open", Target: "111"})
	_, err = r.ask(Input{Action: "open", Target: "222"})
	wantCode(t, err, "rate_limited")
	if r.requestCount() != 1 {
		t.Errorf("%d requests", r.requestCount())
	}
	r.room("!req:example.com", "dm", "invite", true)
	r.mustAsk(Input{Action: "accept", RoomID: "!req:example.com"}) // an accept does not count
}

func TestRequest_InviteNeedsJoinedMatrixRoom(t *testing.T) {
	r := newRig(t)
	r.permit(agentName)
	r.room("!mx:example.com", "matrix", "join", false)
	r.room("!inv:example.com", "matrix", "invite", false)
	r.room("!grp:example.com", "group", "join", false)
	for _, c := range []struct {
		in   Input
		code string
	}{
		{Input{Action: "invite", Target: "@carol:example.org"}, "invalid_target"},
		{Input{Action: "invite", Target: "@carol:example.org", RoomID: "!nope:example.com"}, "invalid_target"},
		{Input{Action: "invite", Target: "@carol:example.org", RoomID: "!inv:example.com"}, "invalid_target"},
		{Input{Action: "invite", Target: "@carol:example.org", RoomID: "!grp:example.com"}, "invalid_target"},
		{Input{Action: "invite", Target: "111", RoomID: "!mx:example.com"}, "invalid_target"},
		{Input{Action: "invite", Target: "Somebody", RoomID: "!mx:example.com"}, "invalid_target"},
		{Input{Action: "open", Target: "111", RoomID: "!mx:example.com"}, "invalid_target"},
	} {
		_, err := r.ask(c.in)
		wantCode(t, err, c.code)
	}
	if r.requestCount() != 0 {
		t.Errorf("%d requests stored", r.requestCount())
	}
	out := r.mustAsk(Input{Action: "invite", Target: "@carol:example.org", RoomID: "!mx:example.com"})
	var id int64
	_, _ = fmt.Sscanf(out.ID, "r%d", &id)
	row := r.get(id)
	if row.Action != "invite" || row.Status != "pending_confirmation" || str(row.RoomID) != "!mx:example.com" || str(row.TargetKind) != "matrix" {
		t.Errorf("row = %+v", row)
	}
}

// A room that does not exist and a room the request cannot use answer with the same code and
// words, as chat_send does for what a session may not see: no probing of room ids.
func TestRequest_RoomRefusalsAreOne(t *testing.T) {
	r := newRig(t)
	r.permit(agentName)
	r.room("!inv:example.com", "matrix", "invite", false)
	r.room("!grp:example.com", "group", "join", false)
	var seen []string
	for _, room := range []string{"!nope:example.com", "!inv:example.com", "!grp:example.com"} {
		_, err := r.ask(Input{Action: "invite", Target: "@carol:example.org", RoomID: room})
		var te *contract.ToolError
		if !errors.As(err, &te) {
			t.Fatalf("%s: err = %v", room, err)
		}
		seen = append(seen, te.Code+": "+te.Message)
	}
	if seen[0] != seen[1] || seen[0] != seen[2] {
		t.Errorf("refusals differ: %q", seen)
	}
	_, err := r.ask(Input{Action: "accept", RoomID: "!nope:example.com"})
	var te *contract.ToolError
	if !errors.As(err, &te) || te.Code+": "+te.Message != seen[0] {
		t.Errorf("accept of an unknown room = %v, want %q", err, seen[0])
	}
}

// A session in a room with hidden names gets pseudonyms for the candidates, as everywhere else.
func TestRequest_CandidatesAreHiddenInAnAnonymizedRoom(t *testing.T) {
	r := newRig(t)
	r.permit(agentName)
	r.exec("INSERT INTO users (user_id, display_name, facebook_id) VALUES ('@facebook_111:example.com', 'Alice A', '111'), ('@facebook_333:example.com', 'Alice A', '333')")
	r.room("!home:example.com", "dm", "join", false)
	if err := r.sets.PatchRoom(t.Context(), "!home:example.com", store.RoomSettingsPatch{AnonymizeNames: store.Put(true)}, nil); err != nil {
		t.Fatal(err)
	}
	session := uuid.New()
	r.exec("INSERT INTO bindings (room_id, session_id, agent, origin, run_id) VALUES ('!home:example.com', $1, $2, 'inbound', 1)", session, agentName)
	out, err := r.tool.request(caller(agentName, session), Input{Action: "open", Target: "Alice A"})
	if err != nil || out.Status != "candidates" || len(out.Candidates) != 2 {
		t.Fatalf("out = %+v %v", out, err)
	}
	for _, c := range out.Candidates {
		if strings.Contains(c, "Alice") || !strings.HasPrefix(c, "user-") {
			t.Errorf("candidate %q is not a pseudonym", c)
		}
	}
	if out.Candidates[0] == out.Candidates[1] {
		t.Errorf("the two candidates have one name: %v", out.Candidates)
	}
	// The same question again reads the stored request and hides the names the same way.
	got, err := r.tool.request(caller(agentName, session), Input{Action: "status", ID: out.ID})
	if err != nil || strings.Contains(strings.Join(got.Candidates, ","), "Alice") {
		t.Errorf("status = %+v %v", got, err)
	}
}

// A session bound to a room files no request when the room is denied to agents or its turn ended
// (R48); a session without a room is not held back by either.
func TestRequest_FollowsSendRules(t *testing.T) {
	r := newRig(t)
	r.permit(agentName)
	r.room("!home:example.com", "dm", "join", false)
	session := uuid.New()
	r.exec("INSERT INTO bindings (room_id, session_id, agent, origin, run_id) VALUES ('!home:example.com', $1, $2, 'inbound', 1)", session, agentName)
	ask := func() error {
		_, err := r.tool.request(caller(agentName, session), Input{Action: "open", Target: "111"})
		return err
	}
	if err := ask(); err != nil {
		t.Fatalf("allowed session: %v", err)
	}
	r.policy.deny["!home:example.com"] = true
	wantCode(t, ask(), "room_not_allowed")
	delete(r.policy.deny, "!home:example.com")
	r.exec("INSERT INTO runs (room_id, agent, kind, status, reason, session_id, finished_at) VALUES ('!home:example.com', $1, 'first', 'failed', 'timeout', $2, now())", agentName, session)
	wantCode(t, ask(), "turn_ended")
	if n := r.requestCount(); n != 1 {
		t.Errorf("%d requests stored, want only the first", n)
	}
	r.policy.deny["!home:example.com"] = true
	if _, err := r.ask(Input{Action: "open", Target: "222"}); err != nil {
		t.Errorf("a session without a room: %v", err)
	}
}

func TestRequest_Accept(t *testing.T) {
	r := newRig(t)
	r.permit(agentName)
	_, err := r.ask(Input{Action: "accept", RoomID: "!nope:example.com"})
	wantCode(t, err, "invalid_target")
	_, err = r.ask(Input{Action: "accept"})
	wantCode(t, err, "invalid_target")
	r.room("!req:example.com", "dm", "invite", true)
	out := r.mustAsk(Input{Action: "accept", RoomID: "!req:example.com"})
	if out.Status != "pending_confirmation" {
		t.Errorf("out = %+v", out)
	}
	again := r.mustAsk(Input{Action: "accept", RoomID: "!req:example.com"})
	if again.ID != out.ID || r.requestCount() != 1 {
		t.Errorf("a second accept for the room made %+v, %d requests", again, r.requestCount())
	}
	if rows := r.outbound(); len(rows) != 1 || rows[0].RoomID != ownerRoom {
		t.Errorf("outbound = %+v", rows)
	}
}

func TestStatus(t *testing.T) {
	r := newRig(t)
	r.permit(agentName)
	session := uuid.New()
	ctx := caller(agentName, session)
	out, err := r.tool.request(ctx, Input{Action: "open", Target: "111"})
	if err != nil {
		t.Fatal(err)
	}
	got, err := r.tool.request(ctx, Input{Action: "status", ID: out.ID})
	if err != nil || got.ID != out.ID || got.Status != "pending_confirmation" {
		t.Errorf("status = %+v %v", got, err)
	}
	var id int64
	_, _ = fmt.Sscanf(out.ID, "r%d", &id)
	if _, err := store.DecideRoomRequest(t.Context(), r.p, id, false, "owner", nil); err != nil {
		t.Fatal(err)
	}
	if got, _ := r.tool.request(ctx, Input{Action: "status", ID: out.ID}); got.Status != "rejected" || got.Reason != "owner_declined" {
		t.Errorf("status = %+v", got)
	}
	_, err = r.tool.request(caller(agentName, uuid.New()), Input{Action: "status", ID: out.ID})
	wantCode(t, err, "not_found") // another session never sees it
	for _, bad := range []string{"", "r999", "3", "rx", "r-1"} {
		_, err = r.tool.request(ctx, Input{Action: "status", ID: bad})
		wantCode(t, err, "not_found")
	}
	if err := r.sets.SetAgentRight(t.Context(), agentName, false); err != nil {
		t.Fatal(err)
	}
	_, err = r.tool.request(ctx, Input{Action: "status", ID: out.ID})
	wantCode(t, err, "not_permitted")
}

// serve puts the tool behind a streamable HTTP server that sets the caller as the tool server does.
func serve(t *testing.T, r *rig, c contract.Caller) *mcp.ClientSession {
	t.Helper()
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0"}, nil)
	mux := http.NewServeMux()
	r.tool.Register(srv, mux)
	h := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, &mcp.StreamableHTTPOptions{Stateless: true})
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		h.ServeHTTP(w, req.WithContext(contract.WithCaller(req.Context(), c)))
	}))
	t.Cleanup(ts.Close)
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "c", Version: "0"}, nil).Connect(t.Context(), &mcp.StreamableClientTransport{Endpoint: ts.URL}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return cs
}

func TestTool_RegisteredAndAnswers(t *testing.T) {
	r := newRig(t)
	ref, _ := contract.ParseAgentRef(agentName)
	cs := serve(t, r, contract.Caller{Agent: ref, SessionID: uuid.New()})
	tools, err := cs.ListTools(t.Context(), nil)
	if err != nil || len(tools.Tools) != 1 || tools.Tools[0].Name != "chat_room_request" {
		t.Fatalf("tools = %+v %v", tools, err)
	}
	refused, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "chat_room_request", Arguments: map[string]any{"action": "open", "target": "111"}})
	if err != nil || !refused.IsError {
		t.Fatalf("refused = %+v %v", refused, err)
	}
	var e struct{ Code string }
	if err := json.Unmarshal([]byte(refused.Content[0].(*mcp.TextContent).Text), &e); err != nil || e.Code != "not_permitted" {
		t.Errorf("content = %+v", refused.Content)
	}
	r.permit(agentName)
	res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "chat_room_request", Arguments: map[string]any{"action": "open", "target": "111"}})
	if err != nil || res.IsError {
		t.Fatalf("res = %+v %v", res, err)
	}
	var out Output
	if err := json.Unmarshal([]byte(res.Content[0].(*mcp.TextContent).Text), &out); err != nil || !strings.HasPrefix(out.ID, "r") || out.Status != "pending_confirmation" {
		t.Errorf("out = %+v %v", out, err)
	}
}

func TestTool_WithoutCallerIsRefused(t *testing.T) {
	r := newRig(t)
	_, err := r.tool.request(context.Background(), Input{Action: "open", Target: "111"})
	if !errors.Is(err, contract.ErrUnauthenticated) {
		t.Errorf("err = %v", err)
	}
}

func TestRequest_AcceptAtTheSameTimeMakesOneRequest(t *testing.T) {
	r := newRig(t)
	r.permit(agentName)
	r.room("!req:example.com", "dm", "invite", true)
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := r.ask(Input{Action: "accept", RoomID: "!req:example.com"}); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if r.requestCount() != 1 || len(r.outbound()) != 1 {
		t.Errorf("%d requests, %d notices", r.requestCount(), len(r.outbound()))
	}
}
