// Package e2e runs the built binary against the fake homeserver, the fake kagent controller and a
// real Postgres. Each test starts its own processes; the binary is built once per test run with
// the tags nodynamic and crashtest, and removed afterwards.
package e2e

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/crdtest"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/kagent/fakekagent"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/matrix/fakesynapse"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/settings"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/settings/kube"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/store"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/store/storetest"
)

// binary is the connector built for this run.
var binary string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "kmc-e2e-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	binary = filepath.Join(dir, "any-agents-matrix-connector")
	build := exec.Command("go", "build", "-tags", "nodynamic,crashtest", "-o", binary, "../cmd/any-agents-matrix-connector")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "build: %v\n%s", err, out)
		_ = os.RemoveAll(dir)
		os.Exit(1)
	}
	code := crdtest.Stop(m.Run())
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

const (
	alice  = "@facebook_111:example.com"
	bob    = "@facebook_222:example.com"
	bridge = "@facebookbot:example.com"
	// wait is the bound of every wait on the processes; the machine is often heavily loaded.
	wait = 90 * time.Second
)

const connectorName = "any-agents-matrix-connector"

var agent = contract.AgentRef{Namespace: "kagent", Name: "chat"}

// rig is one connector deployment: a database, both fakes and the settings of the binary.
type rig struct {
	t     *testing.T
	pool  *pgxpool.Pool
	sets  *kube.Store
	cl    *crdtest.Cluster
	hs    *fakesynapse.Server
	fk    *fakekagent.Server
	env   map[string]string
	tools string // base URL of the tool port
	page  string
	mtr   string // base URL of the metrics port
}

// Ports come from below the ephemeral ranges of Linux (32768 and up) and macOS (49152 and up), so no
// outgoing connection can take one between the check here and the later bind by serve.
const (
	portLow  = 20000
	portSpan = 10000
)

var (
	portMu   sync.Mutex
	portNext = rand.IntN(portSpan)
	portUsed = map[int]bool{}
)

// freePort returns a port nobody listens on and that this test binary has not handed out before.
func freePort(t *testing.T) int {
	t.Helper()
	portMu.Lock()
	defer portMu.Unlock()
	for range portSpan {
		port := portLow + portNext%portSpan
		portNext++
		if portUsed[port] {
			continue
		}
		ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
		if err != nil {
			continue
		}
		_ = ln.Close()
		portUsed[port] = true
		return port
	}
	t.Fatal("no free port in the range")
	return 0
}

func newRig(t *testing.T) *rig {
	t.Helper()
	pool := storetest.New(t)
	cl := crdtest.New(t)
	sets, err := kube.Open(t.Context(), kube.Options{Config: cl.Config, Namespace: cl.Namespace, Instance: connectorName, Pool: pool, Values: settings.DefaultValues()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(sets.Close)
	r := &rig{t: t, pool: pool, sets: sets, cl: cl, hs: fakesynapse.New(t), fk: fakekagent.New(t)}
	r.fk.AddAgent(agent, "chat agent", true)
	tools, page, mtr := freePort(t), freePort(t), freePort(t)
	r.tools = fmt.Sprintf("http://127.0.0.1:%d", tools)
	r.page = fmt.Sprintf("http://127.0.0.1:%d", page)
	r.mtr = fmt.Sprintf("http://127.0.0.1:%d", mtr)
	r.fk.ToolsURL = r.tools + "/mcp"
	r.env = map[string]string{
		"DATABASE_URL":                  r.pool.Config().ConnString(),
		"MATRIX_HOMESERVER_URL":         r.hs.URL,
		"MATRIX_USER_ID":                r.hs.UserID,
		"MATRIX_ACCESS_TOKEN":           r.hs.Token,
		"MATRIX_DEVICE_ID":              r.hs.DeviceID,
		"MATRIX_BRIDGE_BOTS":            bridge,
		"MATRIX_SYNC_TIMEOUT_SECONDS":   "1",
		"MATRIX_SHUTDOWN_GRACE_SECONDS": "5",
		"MATRIX_LOG_LEVEL":              "DEBUG",
		"KAGENT_URL":                    r.fk.URL,
		"KAGENT_OWNER_ISSUER":           "https://sso.example.com/realms/test",
		"KAGENT_OWNER_SUBJECT":          "owner-1",
		"TOOLS_ADDR":                    fmt.Sprintf("127.0.0.1:%d", tools),
		"TOOLS_PUBLIC_URL":              r.tools,
		"PAGE_ADDR":                     fmt.Sprintf("127.0.0.1:%d", page),
		"PAGE_PUBLIC_URL":               "https://kagent.example.com/matrix/",
		"PAGE_OIDC_ISSUER":              "https://sso.example.com/realms/test",
		"METRICS_ADDR":                  fmt.Sprintf("127.0.0.1:%d", mtr),
		"KUBECONFIG":                    cl.Kubeconfig(t),
		"POD_NAMESPACE":                 cl.Namespace,
		"CONNECTOR_NAME":                connectorName,
	}
	if err := r.sets.PatchConnector(context.Background(), settings.ConnectorPatch{DefaultAgent: store.Put(agent.String())}); err != nil {
		t.Fatal(err)
	}
	return r
}

func scalar[T any](t *testing.T, db store.DB, sql string, args ...any) T {
	t.Helper()
	var v T
	if err := db.QueryRow(context.Background(), sql, args...).Scan(&v); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return v
}

// environ is the environment of a process: no variable of the test's own environment leaks in
// but PATH and HOME.
func (r *rig) environ(extra map[string]string) []string {
	env := []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME")}
	for k, v := range r.env {
		if _, over := extra[k]; !over {
			env = append(env, k+"="+v)
		}
	}
	for k, v := range extra {
		if v != "" {
			env = append(env, k+"="+v)
		}
	}
	return env
}

// proc is a running binary.
type proc struct {
	t    *testing.T
	cmd  *exec.Cmd
	out  *syncBuffer
	done chan struct{}
	code int
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// serve starts `serve`; extra overrides settings (an empty value removes one). The process is
// stopped when the test ends, before the database is dropped.
func (r *rig) serve(extra map[string]string) *proc {
	r.t.Helper()
	p := &proc{t: r.t, out: &syncBuffer{}, done: make(chan struct{})}
	p.cmd = exec.Command(binary, "serve")
	p.cmd.Env = r.environ(extra)
	p.cmd.Stdout, p.cmd.Stderr = p.out, p.out
	if err := p.cmd.Start(); err != nil {
		r.t.Fatal(err)
	}
	go func() {
		err := p.cmd.Wait()
		var exit *exec.ExitError
		switch {
		case errors.As(err, &exit):
			p.code = exit.ExitCode()
			if ws, ok := exit.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
				p.code = 128 + int(ws.Signal())
			}
		case err != nil:
			p.code = -1
		}
		close(p.done)
	}()
	r.t.Cleanup(func() {
		p.kill()
		if r.t.Failed() {
			r.t.Logf("output of serve:\n%s", p.out.String())
		}
	})
	return p
}

func (p *proc) kill() {
	select {
	case <-p.done:
		return
	default:
	}
	_ = p.cmd.Process.Kill()
	<-p.done
}

// exited waits for the end of the process and returns its exit code.
func (p *proc) exited() int {
	p.t.Helper()
	select {
	case <-p.done:
		return p.code
	case <-time.After(wait):
		p.t.Fatalf("the process did not end within %s; output:\n%s", wait, p.out.String())
		return 0
	}
}

// running tells whether the process still runs.
func (p *proc) running() bool {
	select {
	case <-p.done:
		return false
	default:
		return true
	}
}

// stop sends SIGTERM and returns the exit code.
func (p *proc) stop() int {
	p.t.Helper()
	_ = p.cmd.Process.Signal(syscall.SIGTERM)
	return p.exited()
}

// run runs one command of the binary to its end, with stdin, and returns its output and code.
func (r *rig) run(stdin string, args ...string) (stdout, stderr string, code int) {
	r.t.Helper()
	cmd := exec.Command(binary, args...)
	cmd.Env = r.environ(nil)
	cmd.Stdin = strings.NewReader(stdin)
	var o, e bytes.Buffer
	cmd.Stdout, cmd.Stderr = &o, &e
	err := cmd.Run()
	var exit *exec.ExitError
	switch {
	case errors.As(err, &exit):
		code = exit.ExitCode()
	case err != nil:
		r.t.Fatal(err)
	}
	return o.String(), e.String(), code
}

// status returns the status code of a GET, 0 when nothing answers.
func status(url string) int {
	c := http.Client{Timeout: 5 * time.Second}
	resp, err := c.Get(url)
	if err != nil {
		return 0
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	return resp.StatusCode
}

func get(t *testing.T, url string) string {
	t.Helper()
	resp, err := http.Get(url) //nolint:noctx // a test against a local listener
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return string(b)
}

// waitFor polls cond until it holds or the bound is reached.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(wait)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %s waiting for %s", wait, what)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func (r *rig) waitReady(p *proc) {
	r.t.Helper()
	waitFor(r.t, "readiness", func() bool {
		if !p.running() {
			r.t.Fatalf("serve ended with %d:\n%s", p.code, p.out.String())
		}
		return status(r.mtr+"/readyz") == http.StatusOK
	})
}

// dm makes a bridged direct chat of the bot with one person, known to the homeserver.
func (r *rig) dm(roomID, person, name string) {
	r.hs.AddRoom(roomID, []fakesynapse.Event{
		fakesynapse.State("m.bridge", "fb", bridge, map[string]any{"com.beeper.room_type.v2": "dm"}),
	}, map[string]string{r.hs.UserID: "Bot", bridge: "bridge", person: name})
}

// allow adds the allow rule of a room.
func (r *rig) allow(roomID string) {
	r.t.Helper()
	if _, err := r.sets.AddRule(context.Background(), store.AccessRule{List: "allow", Kind: "room", Value: roomID}); err != nil {
		r.t.Fatal(err)
	}
}

func text(body string) map[string]any { return map[string]any{"msgtype": "m.text", "body": body} }

// waitStored waits until the sync stored the event and returns its inbound id.
func (r *rig) waitStored(eventID string) int64 {
	r.t.Helper()
	var id int64
	waitFor(r.t, "event "+eventID+" stored", func() bool {
		err := r.pool.QueryRow(context.Background(), "SELECT id FROM inbound WHERE event_id = $1", eventID).Scan(&id)
		return err == nil
	})
	return id
}

var messageRef = regexp.MustCompile(`<message id="(m\d+)"`)

// refs returns the m<n> ids of the messages in the prompt of a turn.
func refs(prompt string) []string {
	var out []string
	for _, m := range messageRef.FindAllStringSubmatch(prompt, -1) {
		out = append(out, m[1])
	}
	return out
}

// callTool calls a tool for the turn and tries again while the connector cannot be reached (it
// may be restarting). It returns the result, also a refusal; it gives up when the turn ends.
func callTool(tn fakekagent.Turn, name string, args map[string]any) *mcp.CallToolResult {
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		res, err := tn.CallTool(ctx, name, args)
		cancel()
		if err == nil {
			return res
		}
		select {
		case <-tn.Stopped():
			return nil
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// resultText is the text of a tool result.
func resultText(res *mcp.CallToolResult) string {
	if res == nil {
		return ""
	}
	var b strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			b.WriteString(tc.Text)
		}
	}
	return b.String()
}

// answerEach is a turn script that answers each message of the turn with a quote of it.
func answerEach(tn fakekagent.Turn) {
	for _, ref := range refs(tn.Text) {
		callTool(tn, "chat_send", map[string]any{"text": "answer to " + ref, "reply_to": ref})
	}
}

// repliesTo counts the events in the room that quote the event.
func (r *rig) repliesTo(roomID, eventID string) int {
	n := 0
	for _, e := range r.hs.Events(roomID) {
		if e.Sender != r.hs.UserID {
			continue
		}
		rel, _ := e.Content["m.relates_to"].(map[string]any)
		quote, _ := rel["m.in_reply_to"].(map[string]any)
		if quote["event_id"] == eventID {
			n++
		}
	}
	return n
}

// turnsWith counts the turns of all sessions whose prompt carries the message id.
func (r *rig) turnsWith(ref string) int {
	n := 0
	for _, s := range r.fk.Sessions() {
		for _, tn := range r.fk.Turns(s.ID) {
			for _, got := range refs(tn.Text) {
				if got == ref {
					n++
				}
			}
		}
	}
	return n
}

// settled tells whether nothing waits any more: no open run, no waiting message, no pending
// post.
func (r *rig) settled() bool {
	return scalar[int](r.t, r.pool, `SELECT (SELECT count(*) FROM runs WHERE status IN ('starting', 'running', 'waiting'))
		+ (SELECT count(*) FROM inbound WHERE status IN ('new', 'in-progress'))
		+ (SELECT count(*) FROM outbound WHERE status = 'pending')
		+ (SELECT count(*) FROM sends WHERE status IN ('queued', 'sending'))`) == 0
}
