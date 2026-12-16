package e2e

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/szymonrychu/kagent-matrix-connector/internal/app"
	"github.com/szymonrychu/kagent-matrix-connector/internal/settings"
	"github.com/szymonrychu/kagent-matrix-connector/internal/settings/settingstest"
	"github.com/szymonrychu/kagent-matrix-connector/internal/store"
)

// holdLock takes the lock of the working process on a connection of its own.
func (r *rig) holdLock() *pgx.Conn {
	r.t.Helper()
	conn, err := pgx.Connect(r.t.Context(), r.env["DATABASE_URL"])
	if err != nil {
		r.t.Fatal(err)
	}
	r.t.Cleanup(func() { _ = conn.Close(context.Background()) })
	if _, err := conn.Exec(r.t.Context(), "SELECT pg_advisory_lock($1)", app.LockID); err != nil {
		r.t.Fatal(err)
	}
	return conn
}

func (r *rig) syncCalls() int {
	n := 0
	for _, q := range r.hs.Requests() {
		if strings.HasSuffix(q.Path, "/sync") {
			n++
		}
	}
	return n
}

// TestSecondInstanceWaits (R41; test_singleton and test_readiness_and_auth_failure of
// test_bot_process.py): while another process holds the lock, serve is alive but not ready and
// does not sync; it starts when the lock is free and stops on SIGTERM with 0.
func TestSecondInstanceWaits(t *testing.T) {
	r := newRig(t)
	r.dm(roomA, alice, "Alice")
	held := r.holdLock()
	p := r.serve(nil)
	waitFor(t, "healthz", func() bool { return status(r.mtr+"/healthz") == http.StatusOK })
	for range 30 {
		if got := status(r.mtr + "/readyz"); got != http.StatusServiceUnavailable {
			t.Fatalf("readyz while the lock is held = %d, want 503", got)
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !p.running() {
		t.Fatalf("serve ended while it waited:\n%s", p.out.String())
	}
	if n := r.syncCalls(); n != 0 {
		t.Errorf("%d /sync calls while the lock is held, want 0", n)
	}
	if st := scalar[*string](t, r.pool, "SELECT next_batch FROM sync_state"); st != nil {
		t.Errorf("sync position stored while the lock is held: %v", *st)
	}
	if err := held.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	r.waitReady(p)
	if r.syncCalls() == 0 {
		t.Error("no /sync after the lock was free")
	}
	if code := p.stop(); code != 0 {
		t.Errorf("exit code = %d, want 0", code)
	}
}

// test_sigterm_while_waiting_for_the_lock.
func TestServe_SigtermWhileWaitingForTheLock(t *testing.T) {
	r := newRig(t)
	r.holdLock()
	p := r.serve(nil)
	waitFor(t, "healthz", func() bool { return status(r.mtr+"/healthz") == http.StatusOK })
	if code := p.stop(); code != 0 {
		t.Errorf("exit code = %d, want 0", code)
	}
}

// R41: a process whose lock connection is lost ends, so that a second one cannot work beside it.
func TestServe_LostLockEnds(t *testing.T) {
	r := newRig(t)
	p := r.serve(nil)
	r.waitReady(p)
	if _, err := r.pool.Exec(t.Context(), `SELECT pg_terminate_backend(pid) FROM pg_locks
		WHERE locktype = 'advisory' AND granted AND ((classid::bigint << 32) | objid::bigint) = $1`, app.LockID); err != nil {
		t.Fatal(err)
	}
	if code := p.exited(); code == 0 {
		t.Errorf("exit code = 0 after the lock was lost")
	}
	if !strings.Contains(p.out.String(), "lock") {
		t.Errorf("the log does not say that the lock was lost:\n%s", p.out.String())
	}
}

// test_readiness_and_auth_failure: a refused token ends the process with 1; the log names the
// Matrix error and never the token.
func TestServe_RefusedTokenExits1(t *testing.T) {
	r := newRig(t)
	p := r.serve(nil)
	r.waitReady(p)
	r.hs.RevokeToken()
	if code := p.exited(); code != 1 {
		t.Errorf("exit code = %d, want 1", code)
	}
	if out := p.out.String(); !strings.Contains(out, "M_UNKNOWN_TOKEN") || strings.Contains(out, r.hs.Token) {
		t.Errorf("log does not name M_UNKNOWN_TOKEN or holds the token:\n%s", out)
	}
}

// test_whoami_mismatch_exits_78: a token of another user or device is a wrong setting.
func TestServe_WrongAccountExits78(t *testing.T) {
	for name, extra := range map[string]map[string]string{
		"user":   {"MATRIX_USER_ID": "@someone-else:example.com"},
		"device": {"MATRIX_DEVICE_ID": "other-device"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			p := r.serve(extra)
			if code := p.exited(); code != 78 {
				t.Errorf("exit code = %d, want 78", code)
			}
			out := p.out.String()
			want := map[string]string{"user": "MATRIX_USER_ID", "device": "MATRIX_DEVICE_ID"}[name]
			if !strings.Contains(out, want) || strings.Contains(out, r.hs.Token) {
				t.Errorf("log does not name %s or holds the token:\n%s", want, out)
			}
			if n := r.syncCalls(); n != 0 {
				t.Errorf("%d /sync calls with a wrong account", n)
			}
		})
	}
}

// test_api_stops_both_listeners_when_one_exits: a port that is taken ends the process, and with
// it the other listeners.
func TestServe_PortTakenEndsAll(t *testing.T) {
	r := newRig(t)
	ln, err := net.Listen("tcp", r.env["TOOLS_ADDR"])
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	p := r.serve(nil)
	if code := p.exited(); code != 1 {
		t.Errorf("exit code = %d, want 1", code)
	}
	if !strings.Contains(p.out.String(), "address already in use") {
		t.Errorf("log:\n%s", p.out.String())
	}
	if got := status(r.mtr + "/healthz"); got != 0 {
		t.Errorf("metrics port still answers %d", got)
	}
}

func bridgeFake(t *testing.T, answer func(w http.ResponseWriter)) string {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		if q.URL.Path != "/_matrix/provision/v3/whoami" {
			http.NotFound(w, q)
			return
		}
		answer(w)
	}))
	t.Cleanup(srv.Close)
	return srv.URL + "/_matrix/provision"
}

// test_management_room_is_auto_joined: the bridge's management room is joined on invite, a
// stranger's invite is not.
func TestServe_ManagementRoomIsAutoJoined(t *testing.T) {
	const mgmt, stranger = "!mgmt:example.com", "!stranger:example.com"
	r := newRig(t)
	r.hs.AddRoom(mgmt, nil, map[string]string{bridge: "bridge"})
	r.hs.Invite(mgmt, bridge)
	r.hs.AddRoom(stranger, nil, map[string]string{"@facebook_5:example.com": "Stranger"})
	r.hs.Invite(stranger, bridge)
	url := bridgeFake(t, func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"management_room": "` + mgmt + `"}`))
	})
	r.waitReady(r.serve(map[string]string{"MATRIX_BRIDGE_PROVISIONING_URL": url}))
	waitFor(t, "the join of the management room", func() bool { return r.hs.Membership(mgmt, r.hs.UserID) == "join" })
	if got := r.hs.Membership(stranger, r.hs.UserID); got != "invite" {
		t.Errorf("stranger's room = %s, want invite", got)
	}
}

// test_bridge_whoami_failure_still_starts.
func TestServe_BridgeWhoamiFailureStillStarts(t *testing.T) {
	r := newRig(t)
	url := bridgeFake(t, func(w http.ResponseWriter) { w.WriteHeader(http.StatusBadGateway) })
	p := r.serve(map[string]string{"MATRIX_BRIDGE_PROVISIONING_URL": url})
	r.waitReady(p)
	waitFor(t, "the warning", func() bool { return strings.Contains(p.out.String(), "management room is not auto-joined") })
	if strings.Contains(p.out.String(), r.hs.Token) {
		t.Error("the log holds the token")
	}
}

// Rules in the old tables and no mark of the move: serve answers nothing and ends as a wrong setting.
func TestServe_ConfigurationNotMovedDoesNotStart(t *testing.T) {
	r := newRig(t)
	old := settingstest.Tables(t, r.pool, settings.DefaultValues())
	if _, err := old.AddRule(t.Context(), store.AccessRule{List: "allow", Kind: "room", Value: "!old:example.com"}); err != nil {
		t.Fatal(err)
	}
	p := r.serve(nil)
	if code := p.exited(); code != 78 {
		t.Errorf("exit code = %d, want 78:\n%s", code, p.out.String())
	}
	if n := r.syncCalls(); n != 0 {
		t.Errorf("%d /sync calls, want 0", n)
	}
}
