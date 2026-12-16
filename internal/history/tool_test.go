package history

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/szymonrychu/kagent-matrix-connector/internal/policy"
	"github.com/szymonrychu/kagent-matrix-connector/internal/settings"
	"github.com/szymonrychu/kagent-matrix-connector/internal/settings/settingstest"
	"github.com/szymonrychu/kagent-matrix-connector/internal/store"
	"github.com/szymonrychu/kagent-matrix-connector/internal/store/storetest"
)

type toolRig struct {
	t    *testing.T
	db   *pgxpool.Pool
	sets *settings.Tables
}

func newToolRig(t *testing.T) *toolRig {
	t.Helper()
	db := storetest.New(t)
	r := &toolRig{t: t, db: db, sets: settingstest.Tables(t, db, testValues())}
	for _, room := range []string{dm, otherDM} {
		exec(t, r.db, "INSERT INTO rooms (room_id, kind, membership) VALUES ($1, 'dm', 'join')", room)
	}
	return r
}

// anonymize turns the anonymized names on for the room.
func (r *toolRig) anonymize(roomID string) {
	r.t.Helper()
	if err := r.sets.PatchRoom(r.t.Context(), roomID, store.RoomSettingsPatch{AnonymizeNames: store.Put(true)}, nil); err != nil {
		r.t.Fatal(err)
	}
}

// bind binds a new session to the room and returns an agent client of it.
func (r *toolRig) bind(roomID string) (id uuid.UUID, ask func(map[string]any) *toolResult) {
	r.t.Helper()
	id = uuid.New()
	exec(r.t, r.db, "INSERT INTO bindings (room_id, session_id, agent, origin, send_id) VALUES ($1, $2, 'kagent/chat', 'agent', 1)", roomID, id)
	cs := agent(r.t, NewTool(r.db, testIdentity(), r.sets), id)
	return id, func(args map[string]any) *toolResult {
		res := call(r.t, cs, args)
		return &toolResult{t: r.t, text: body(res), isError: res.IsError}
	}
}

type toolResult struct {
	t       *testing.T
	text    string
	isError bool
}

func (x *toolResult) page() Page {
	x.t.Helper()
	if x.isError {
		x.t.Fatalf("refused: %s", x.text)
	}
	var p Page
	if err := json.Unmarshal([]byte(x.text), &p); err != nil {
		x.t.Fatal(err)
	}
	return p
}

func (x *toolResult) code() string {
	x.t.Helper()
	if !x.isError {
		x.t.Fatalf("not refused: %s", x.text)
	}
	var out struct{ Code string }
	if err := json.Unmarshal([]byte(x.text), &out); err != nil {
		x.t.Fatal(err)
	}
	return out.Code
}

func ids(p Page) []string {
	var out []string
	for _, m := range p.Messages {
		out = append(out, m.ID)
	}
	return out
}

func TestTool_NeedsABoundRoom(t *testing.T) {
	r := newToolRig(t)
	cs := agent(t, NewTool(r.db, testIdentity(), r.sets), uuid.New())
	if code(t, call(t, cs, nil)) != "room_unbound" {
		t.Error("an unbound session read a room")
	}
}

func TestTool_ShapeAndNote(t *testing.T) {
	r := newToolRig(t)
	_, ask := r.bind(dm)
	empty := ask(nil).page()
	if empty.RoomID != dm || empty.Note != Note || empty.Messages == nil || len(empty.Messages) != 0 || empty.HasMoreBefore || empty.HasMoreAfter {
		t.Errorf("empty page = %+v", empty)
	}
	if !strings.Contains(ask(nil).text, `"messages":[]`) {
		t.Error("messages is not an empty array")
	}
	in := addM(t, r.db, dm, ts(1), mOpt{text: "hi there", name: "Alice A"})
	out := addO(t, r.db, dm, ts(2), "notice", "heads up")
	send := addS(t, r.db, dm, ts(3), "message", "sent")
	p := ask(nil).page()
	if got, want := ids(p), []string{ref("m", in), ref("o", out), ref("s", send)}; !slices.Equal(got, want) {
		t.Fatalf("ids = %v, want %v", got, want)
	}
	m := p.Messages[0]
	if m.Role != "member" || m.From == nil || *m.From != "Alice A" || m.Text == nil || *m.Text != "hi there" || m.Status != nil || m.Truncated || m.Withheld != nil {
		t.Errorf("inbound item = %+v", m)
	}
	if o := p.Messages[1]; o.Role != "bot" || o.From != nil || o.Status == nil || *o.Status != "sent" {
		t.Errorf("outbound item = %+v", o)
	}
	if strings.Contains(ask(nil).text, "mxc://") {
		t.Error("an address of media is in the page")
	}
}

func TestTool_TextTruncatedAt4000(t *testing.T) {
	r := newToolRig(t)
	_, ask := r.bind(dm)
	addM(t, r.db, dm, ts(1), mOpt{text: strings.Repeat("é", 4000)})
	addM(t, r.db, dm, ts(2), mOpt{text: strings.Repeat("é", 4001)})
	p := ask(nil).page()
	if p.Messages[0].Truncated || len([]rune(*p.Messages[0].Text)) != 4000 {
		t.Errorf("4000 characters = %v", p.Messages[0].Truncated)
	}
	if !p.Messages[1].Truncated || len([]rune(*p.Messages[1].Text)) != 4000 {
		t.Errorf("4001 characters: truncated = %v, length %d", p.Messages[1].Truncated, len([]rune(*p.Messages[1].Text)))
	}
}

func TestTool_WithheldRows(t *testing.T) {
	r := newToolRig(t)
	_, ask := r.bind(dm)
	for reason, want := range map[string]string{"not_allowed": "denied", "denied: user": "denied", "denied: facebook": "denied", "room_encrypted": "encrypted",
		"room_infrastructure": "infrastructure", "unsupported_content": "unsupported"} {
		id := addM(t, r.db, dm, ts(1), mOpt{status: "ignored", reason: reason, text: "SECRET-" + reason, media: []any{"image", "image/jpeg", 10, "SECRET-name.jpg"}})
		got := ask(nil).page()
		var it Item
		for _, m := range got.Messages {
			if m.ID == ref("m", id) {
				it = m
			}
		}
		if it.Withheld == nil || *it.Withheld != want || it.Text != nil || it.Attach != nil || it.From != nil || it.Role != "member" {
			t.Errorf("%s: %+v, want withheld %s with no text, attachment or sender", reason, it, want)
		}
		if strings.Contains(ask(nil).text, "SECRET") {
			t.Errorf("%s: content of a withheld row is in the page", reason)
		}
		exec(t, r.db, "DELETE FROM inbound")
	}
	// A row that was only not answered is shown.
	for _, reason := range []string{"", "history", "paused", "not_mentioned", "queue_full", "redacted"} {
		addM(t, r.db, dm, ts(1), mOpt{status: "ignored", reason: reason, text: "visible"})
		if m := ask(nil).page().Messages[0]; m.Withheld != nil {
			t.Errorf("reason %q is withheld as %s", reason, *m.Withheld)
		}
		exec(t, r.db, "DELETE FROM inbound")
	}
}

func TestTool_EditedRedactedAndAttachment(t *testing.T) {
	r := newToolRig(t)
	_, ask := r.bind(dm)
	e := addM(t, r.db, dm, ts(1), mOpt{text: "new text"})
	exec(t, r.db, "UPDATE inbound SET edited_at = now() WHERE id = $1", e)
	g := addM(t, r.db, dm, ts(2), mOpt{text: "gone", media: []any{"image", "image/jpeg", 10, "x.jpg"}})
	exec(t, r.db, "UPDATE inbound SET redacted = true WHERE id = $1", g)
	f := addM(t, r.db, dm, ts(3), mOpt{text: "caption", media: []any{"file", "application/pdf", 2048, "plan.pdf"}})
	p := ask(nil).page()
	if !p.Messages[0].Edited || p.Messages[0].Redacted {
		t.Errorf("edited = %+v", p.Messages[0])
	}
	if m := p.Messages[1]; !m.Redacted || m.Text != nil || m.Attach != nil {
		t.Errorf("redacted = %+v", m)
	}
	a := p.Messages[2].Attach
	if p.Messages[2].ID != ref("m", f) || a == nil || a.Kind != "file" || *a.Mime != "application/pdf" || *a.Size != 2048 || *a.Name != "plan.pdf" {
		t.Errorf("attachment = %+v", a)
	}
}

func TestTool_AnonymizedRoom(t *testing.T) {
	r := newToolRig(t)
	_, ask := r.bind(dm)
	r.anonymize(dm)
	addM(t, r.db, dm, ts(1), mOpt{sender: alice, name: "Alice Realname", text: "hi", media: []any{"file", "application/pdf", 10, "Alice_Realname.pdf"}})
	addM(t, r.db, dm, ts(2), mOpt{sender: bob, name: "Bob Realname", text: "yo"})
	raw := ask(nil)
	p := raw.page()
	label := *p.Messages[0].From
	if !strings.HasPrefix(label, "user-") || len(label) != len("user-")+12 || p.Messages[0].Attach.Name != nil || p.Messages[0].Attach.Kind != "file" {
		t.Errorf("item = %+v", p.Messages[0])
	}
	if strings.Contains(raw.text, "Realname") || strings.Contains(raw.text, "facebook_") {
		t.Errorf("a name or id is in the page: %s", raw.text)
	}
	if got := ask(map[string]any{"from": label}).page(); !slices.Equal(ids(got), []string{p.Messages[0].ID}) {
		t.Errorf("filter by the label = %v", ids(got))
	}
	for _, from := range []string{"Alice Realname", alice, "user-0123456789ab", "user-" + label[5:11], strings.ToUpper(label), label + "x", "x" + label} {
		if got := ask(map[string]any{"from": from}).page(); len(got.Messages) != 0 {
			t.Errorf("from %q returned %d messages", from, len(got.Messages))
		}
	}
}

func TestTool_NameFilterInPlainRoom(t *testing.T) {
	r := newToolRig(t)
	_, ask := r.bind(dm)
	a := addM(t, r.db, dm, ts(1), mOpt{sender: alice, name: "Alice A"})
	addM(t, r.db, dm, ts(2), mOpt{sender: bob, name: "Bob B"})
	if got := ask(map[string]any{"from": "alice a"}).page(); !slices.Equal(ids(got), []string{ref("m", a)}) {
		t.Errorf("filter = %v", ids(got))
	}
	if got := ask(map[string]any{"from": strings.Repeat("x", 201)}); got.code() != "invalid_request" {
		t.Errorf("a long filter: %s", got.text)
	}
}

func TestTool_AdminRole(t *testing.T) {
	r := newToolRig(t)
	r.bind(dm)
	addM(t, r.db, dm, ts(1), mOpt{sender: alice})
	addM(t, r.db, dm, ts(2), mOpt{sender: bob})
	r.anonymize(dm)
	id := testIdentity()
	id.AnonymizeAdmins = []string{"1"} // the Facebook id of alice
	cs := agent(t, NewTool(r.db, id, r.sets), uuid.MustParse(scalar[string](t, r.db, "SELECT session_id::text FROM bindings")))
	p := decodePage(t, call(t, cs, nil))
	if p.Messages[0].Role != "admin" || !strings.HasPrefix(*p.Messages[0].From, "admin-") || p.Messages[1].Role != "member" || !strings.HasPrefix(*p.Messages[1].From, "user-") {
		t.Errorf("roles = %s %s, from = %s %s", p.Messages[0].Role, p.Messages[1].Role, *p.Messages[0].From, *p.Messages[1].From)
	}
}

func TestTool_BadReferenceIsTheSameForUnknownAndForeign(t *testing.T) {
	r := newToolRig(t)
	_, ask := r.bind(dm)
	foreign := addM(t, r.db, otherDM, ts(1), mOpt{})
	addM(t, r.db, dm, ts(1), mOpt{})
	reaction := addS(t, r.db, dm, ts(2), "reaction", "sent")
	var texts []string
	for _, ref := range []string{ref("m", foreign), "m99999", "x", "m0", "s" + fmt.Sprint(reaction), "m01", ""} {
		if ref == "" {
			continue
		}
		for _, field := range []string{"before", "after"} {
			got := ask(map[string]any{field: ref})
			if got.code() != "bad_reference" {
				t.Errorf("%s=%s: %s", field, ref, got.text)
			}
			texts = append(texts, strings.Replace(got.text, ref, "REF", 1))
		}
	}
	for _, x := range texts {
		if strings.Contains(x, fmt.Sprint(foreign)) && !strings.Contains(x, "REF") {
			t.Errorf("answer names the foreign id: %s", x)
		}
	}
	first := ask(map[string]any{"before": ref("m", foreign)}).text
	if second := ask(map[string]any{"before": "m99999"}).text; strings.ReplaceAll(first, ref("m", foreign), "") != strings.ReplaceAll(second, "m99999", "") {
		t.Errorf("a foreign id answers differently from an unknown one: %s vs %s", first, second)
	}
}

func TestTool_BothCursorsAreInvalid(t *testing.T) {
	r := newToolRig(t)
	_, ask := r.bind(dm)
	a := addM(t, r.db, dm, ts(1), mOpt{})
	b := addM(t, r.db, dm, ts(2), mOpt{})
	if got := ask(map[string]any{"before": ref("m", b), "after": ref("m", a)}); got.code() != "invalid_request" {
		t.Errorf("both: %s", got.text)
	}
}

func TestTool_CursorsAndFlags(t *testing.T) {
	r := newToolRig(t)
	_, ask := r.bind(dm)
	var all []string
	for i := range 7 {
		all = append(all, ref("m", addM(t, r.db, dm, ts(i), mOpt{})))
	}
	newest := ask(map[string]any{"limit": 3}).page()
	if !slices.Equal(ids(newest), all[4:]) || !newest.HasMoreBefore || newest.HasMoreAfter {
		t.Errorf("newest = %v %v %v", ids(newest), newest.HasMoreBefore, newest.HasMoreAfter)
	}
	before := ask(map[string]any{"before": all[4], "limit": 3}).page()
	if !slices.Equal(ids(before), all[1:4]) || !before.HasMoreBefore || !before.HasMoreAfter {
		t.Errorf("before = %v %v %v", ids(before), before.HasMoreBefore, before.HasMoreAfter)
	}
	first := ask(map[string]any{"before": all[3], "limit": 3}).page()
	if !slices.Equal(ids(first), all[:3]) || first.HasMoreBefore || !first.HasMoreAfter {
		t.Errorf("first = %v %v %v", ids(first), first.HasMoreBefore, first.HasMoreAfter)
	}
	after := ask(map[string]any{"after": all[1], "limit": 3}).page()
	if !slices.Equal(ids(after), all[2:5]) || !after.HasMoreBefore || !after.HasMoreAfter {
		t.Errorf("after = %v %v %v", ids(after), after.HasMoreBefore, after.HasMoreAfter)
	}
	last := ask(map[string]any{"after": all[3], "limit": 3}).page()
	if !slices.Equal(ids(last), all[4:]) || !last.HasMoreBefore || last.HasMoreAfter {
		t.Errorf("last = %v %v %v", ids(last), last.HasMoreBefore, last.HasMoreAfter)
	}
}

func TestTool_LimitDefaultsAndBounds(t *testing.T) {
	r := newToolRig(t)
	_, ask := r.bind(dm)
	for i := range 120 {
		addM(t, r.db, dm, ts(i), mOpt{})
	}
	if n := len(ask(nil).page().Messages); n != 50 {
		t.Errorf("default = %d, want 50", n)
	}
	if n := len(ask(map[string]any{"limit": 100}).page().Messages); n != 100 {
		t.Errorf("100 = %d", n)
	}
	for _, bad := range []int{0, -1, 101} {
		if got := ask(map[string]any{"limit": bad}); got.code() != "invalid_request" {
			t.Errorf("limit %d: %s", bad, got.text)
		}
	}
	// The function clamps instead.
	snap, err := r.sets.Current(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	p, err := Read(t.Context(), r.db, snap, testIdentity(), dm, Query{Limit: 500})
	if err != nil || len(p.Messages) != 100 {
		t.Errorf("Read with 500 = %d %v", len(p.Messages), err)
	}
}

func TestTool_OnlyOwnRoom(t *testing.T) {
	r := newToolRig(t)
	_, ask := r.bind(dm)
	addM(t, r.db, dm, ts(1), mOpt{text: "mine"})
	addM(t, r.db, otherDM, ts(1), mOpt{text: "OTHER-ROOM"})
	addS(t, r.db, otherDM, ts(2), "message", "sent")
	addO(t, r.db, otherDM, ts(3), "notice", "OTHER-NOTICE")
	if raw := ask(nil); strings.Contains(raw.text, "OTHER") || len(raw.page().Messages) != 1 {
		t.Errorf("page = %s", raw.text)
	}
	// A room cannot be named: the schema has no such field, and an extra one is refused.
	if got := ask(map[string]any{"room_id": otherDM}); !got.isError {
		t.Errorf("room_id was accepted: %s", got.text)
	}
}

func TestTool_CanaryNeverLeaks(t *testing.T) {
	r := newToolRig(t)
	const canary = "CANARY-history-9c1e"
	var logs logbuf
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(old)
	_, ask := r.bind(dm)
	for reason := range map[string]bool{"not_allowed": true, "denied: user": true, "room_encrypted": true, "room_infrastructure": true, "unsupported_content": true} {
		addM(t, r.db, dm, ts(1), mOpt{status: "ignored", reason: reason, text: canary, name: canary, sender: "@" + canary + ":example.com",
			media: []any{"image", "image/jpeg", 5, canary + ".jpg"}})
	}
	addM(t, r.db, dm, ts(2), mOpt{text: canary, name: canary, media: []any{"image", "image/jpeg", 5, canary + ".jpg"}})
	redacted := addM(t, r.db, dm, ts(3), mOpt{text: canary, media: []any{"image", "image/jpeg", 5, canary + ".jpg"}})
	exec(t, r.db, "UPDATE inbound SET redacted = true WHERE id = $1", redacted)
	got := ask(nil)
	// The visible message is the one place where its text and name appear.
	if n := strings.Count(got.text, canary); n != 3 {
		t.Errorf("the canary appears %d times, want 3 (text, name, attachment name of the one visible message): %s", n, got.text)
	}
	if strings.Contains(logs.String(), canary) {
		t.Errorf("the log has the canary: %s", logs.String())
	}
	if ask(map[string]any{"from": canary}); strings.Contains(logs.String(), canary) {
		t.Error("a filter was logged")
	}
}

func TestWithheldReasonsMatchPolicy(t *testing.T) {
	want := []string{policy.NotAllowed, policy.RoomEncrypted, policy.RoomInfrastructure, store.ReasonUnsupportedContent}
	if !slices.Equal(store.WithheldReasons, want) {
		t.Errorf("store.WithheldReasons = %v, policy gives %v", store.WithheldReasons, want)
	}
	for _, r := range want {
		if store.Withheld(r) == "" {
			t.Errorf("%s is not withheld", r)
		}
	}
	if store.Withheld("denied: user") != "denied" || store.Withheld(policy.ReasonPaused) != "" {
		t.Error("denied: reasons are withheld, paused is not")
	}
}
