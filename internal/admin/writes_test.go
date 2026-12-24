package admin

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/settings"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/store"
)

// faulty is a settings store whose writes fail with err, and that remembers the actor of each.
type faulty struct {
	settings.Store
	err    error
	actors []settings.Actor
}

func (f *faulty) note(ctx context.Context) error {
	a, _ := settings.ActorFrom(ctx)
	f.actors = append(f.actors, a)
	return f.err
}

func (f *faulty) PatchRoom(ctx context.Context, id string, p store.RoomSettingsPatch, seen *string) error {
	if err := f.note(ctx); err != nil {
		return err
	}
	return f.Store.PatchRoom(ctx, id, p, seen)
}

func (f *faulty) AddRule(ctx context.Context, r store.AccessRule) (store.AccessRule, error) {
	if err := f.note(ctx); err != nil {
		return store.AccessRule{}, err
	}
	return f.Store.AddRule(ctx, r)
}

func (f *faulty) DeleteRule(ctx context.Context, id int64) (bool, error) {
	if err := f.note(ctx); err != nil {
		return false, err
	}
	return f.Store.DeleteRule(ctx, id)
}

func (f *faulty) SetRulePreamble(ctx context.Context, id int64, p *string) (bool, error) {
	if err := f.note(ctx); err != nil {
		return false, err
	}
	return f.Store.SetRulePreamble(ctx, id, p)
}

func (f *faulty) PatchConnector(ctx context.Context, p settings.ConnectorPatch) error {
	if err := f.note(ctx); err != nil {
		return err
	}
	return f.Store.PatchConnector(ctx, p)
}

func (f *faulty) SetAgentRight(ctx context.Context, agent string, may bool) error {
	if err := f.note(ctx); err != nil {
		return err
	}
	return f.Store.SetAgentRight(ctx, agent, may)
}

// every write the page makes, as a post that reaches the store
func writePosts(t *testing.T, w *world) map[string]func() *httptest.ResponseRecorder {
	t.Helper()
	w.addRoom(dm, "dm", "One", alice, "Alice")
	w.addRoom(group, "group", "Team", bob, "Bob")
	w.addRule("allow", "room", roomX)
	w.addRule("deny", "room", group)
	w.addRule("deny", "user", alice)
	allow, deny, user := w.ruleID("allow", "room", roomX), w.ruleID("deny", "room", group), w.ruleID("deny", "user", alice)
	idOf := func(id int64) string { return strconv.FormatInt(id, 10) }
	seen := func(id int64) string {
		r, _ := w.ruleByID(id)
		return ruleToken(r)
	}
	v := versionOf(t, w.get(roomPath(dm)).Body.String())
	return map[string]func() *httptest.ResponseRecorder{
		"room settings": func() *httptest.ResponseRecorder { return w.post(roomPath(dm, "settings"), "v", v, "paused", "on") },
		"allow":         func() *httptest.ResponseRecorder { return w.post(roomPath(dm, "allow"), "agent", agent1) },
		"block":         func() *httptest.ResponseRecorder { return w.post(roomPath(dm, "block")) },
		"unblock": func() *httptest.ResponseRecorder {
			return w.post(roomPath(group, "unblock"), "rule", idOf(deny), "seen", seen(deny))
		},
		"rule add": func() *httptest.ResponseRecorder {
			return w.post("/matrix/rules", "list", "deny", "kind", "user", "value", bob)
		},
		"rule delete": func() *httptest.ResponseRecorder {
			return w.post("/matrix/rules/"+idOf(user)+"/delete", "confirm", "yes", "seen", seen(user))
		},
		"rule preamble": func() *httptest.ResponseRecorder {
			return w.post("/matrix/rules/"+idOf(allow)+"/preamble", "preamble", "Hello {{ .Sender }}")
		},
		"settings": func() *httptest.ResponseRecorder {
			return w.post("/matrix/settings", "preamble", "Global {{ .RoomID }}")
		},
		"permission": func() *httptest.ResponseRecorder { return w.post("/matrix/agents/ns/helper/permission", "allow", "on") },
	}
}

func TestWrites_AValueSetInGitIsRefusedWithTheNotice(t *testing.T) {
	w := newWorld(t)
	posts := writePosts(t, w)
	w.useStore(&faulty{Store: w.sets, err: settings.ErrManagedElsewhere})
	for name, post := range posts {
		rec := post()
		if rec.Code != http.StatusSeeOther || noticeKey(t, rec) != "set_in_git" {
			t.Errorf("%s: status %d, notice %q, want 303 and set_in_git", name, rec.Code, noticeKey(t, rec))
			continue
		}
		contains(t, w.follow(rec), "This value is set in git. Change it there.")
	}
}

func TestWrites_ACluserThatCannotBeReachedIsA503ThatSaysNothingWasSaved(t *testing.T) {
	w := newWorld(t)
	posts := writePosts(t, w)
	w.useStore(&faulty{Store: w.sets, err: settings.ErrUnavailable})
	for name, post := range posts {
		rec := post()
		if rec.Code != http.StatusServiceUnavailable {
			t.Errorf("%s: status %d, want 503", name, rec.Code)
			continue
		}
		body := strings.ToLower(rec.Body.String())
		contains(t, body, "not saved", "cannot be reached", "try again")
	}
}

func TestWrites_TheLoginSubjectIsTheActorFromThePage(t *testing.T) {
	w := newWorld(t)
	posts := writePosts(t, w)
	f := &faulty{Store: w.sets}
	w.useStore(f)
	for name, post := range posts {
		before := len(f.actors)
		post()
		if len(f.actors) == before {
			t.Errorf("%s: the store was not asked", name)
			continue
		}
		if got := f.actors[before]; got != (settings.Actor{By: "owner-sub", From: "page"}) {
			t.Errorf("%s: actor = %+v", name, got)
		}
	}
}

// A rule whose number the database could not give yet (0) is shown without a number, a link or a
// form that would name rule 0.
func TestRules_NoNumberYetIsShownWithoutNumberLinksOrForms(t *testing.T) {
	w := newWorld(t)
	w.addRoom(group, "group", "Team", bob, "Bob")
	mem := settings.NewMemory(testValues())
	mem.Update(func(d *settings.Data) {
		d.Rules = []store.AccessRule{
			{List: "allow", Kind: "user", Value: alice, CreatedAt: time.Now()},
			{List: "deny", Kind: "room", Value: group, CreatedAt: time.Now()},
		}
	})
	w.useStore(mem)
	rules := w.get("/matrix/rules")
	if rules.Code != http.StatusOK {
		t.Fatalf("rules page = %d", rules.Code)
	}
	body := rules.Body.String()
	contains(t, body, alice, group, "number")
	lacks(t, body, "#0", "/rules/0/", "/rules//")
	room := w.get(roomPath(group))
	if room.Code != http.StatusOK {
		t.Fatalf("room page = %d", room.Code)
	}
	lacks(t, room.Body.String(), "#0", `name="rule" value="0"`)
	contains(t, room.Body.String(), "no number")
	if got := noticeKey(t, w.post(roomPath(group, "unblock"), "rule", "0", "seen", "x")); got != "rule_gone" {
		t.Errorf("unblock of rule 0: %q", got)
	}
}
