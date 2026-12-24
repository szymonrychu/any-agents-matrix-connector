package kube

import (
	"bytes"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/szymonrychu/any-agents-matrix-connector/api/v1alpha1"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/crdtest"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/settings"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/settings/settingstest"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/store"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/store/storetest"
)

// The suite that every settings store passes, unchanged.
func TestKube_Conformance(t *testing.T) {
	settingstest.Run(t, func(t *testing.T, v settings.Values) settings.Store {
		return newRig(t, rigOptions{values: &v})
	})
}

// Several processes start at the same time on the same objects and the same database: every rule
// gets one number, the same in all of them, and no two rules share one.
func TestKube_ProcessesThatStartTogetherAgreeOnTheNumbers(t *testing.T) {
	c := crdtest.New(t)
	db := storetest.New(t)
	seed := newRig(t, rigOptions{cluster: c, db: db})
	const rules, processes = 25, 4
	for i := range rules {
		v := "@u" + string(rune('a'+i)) + ":example.com"
		seed.create(t, ruleObject("rule-"+string(rune('a'+i)), v1alpha1.PolicyDeny, v1alpha1.RuleKindUser, v))
	}
	eventually(t, "the rules of the first process", func() bool { return len(seed.snap(t).Rules()) == rules })
	var wg sync.WaitGroup
	rigs := make([]*rig, processes)
	for i := range rigs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rigs[i] = newRig(t, rigOptions{cluster: c, db: db, notReady: true})
		}()
	}
	wg.Wait()
	want := seed.snap(t).Rules()
	seen := map[int64]bool{}
	for _, r := range want {
		if seen[r.ID] {
			t.Fatalf("number %d is given twice", r.ID)
		}
		seen[r.ID] = true
	}
	for i, r := range rigs {
		r.ready(t)
		eventually(t, "all rules", func() bool { return len(r.snap(t).Rules()) == rules })
		for j, rule := range r.snap(t).Rules() {
			if rule.ID != want[j].ID || rule.Value != want[j].Value {
				t.Errorf("process %d, rule %d: %+v, want %+v", i, j, rule, want[j])
			}
		}
	}
}

// No error text and no log line holds what the owner typed: a note, a preamble, an alias or a
// description. The objects hold them, and so do the answers of the API server, so every error
// that leaves the store names reasons and fields only.
func TestKube_NoErrorAndNoLogLineHoldsTheOwnersText(t *testing.T) {
	const (
		noteText     = "NOTE-secret-note-text"
		preambleText = "PREAMBLE-secret-text {{ broken"
		alias        = "ALIAS-secret-alias-text"
		desc         = "DESC-secret-description"
	)
	note, preamble := noteText, preambleText
	secrets := []string{noteText, preambleText, alias, desc, "PREAMBLE-secret-text", "secret-alias", "secret-note"}
	var logs bytes.Buffer
	var mu sync.Mutex
	logger := slog.New(slog.NewTextHandler(lockedWriter{&mu, &logs}, &slog.HandlerOptions{Level: slog.LevelDebug}))
	r := newRig(t, rigOptions{mod: func(o *Options) {
		o.Log = logger
		o.SettleTimeout = 200 * time.Millisecond
		o.CallTimeout = 2 * time.Second
	}})

	var errs []error
	keep := func(err error) { errs = append(errs, err) }
	ctx := t.Context()
	roomPatch := store.RoomSettingsPatch{AgentAliases: store.Put([]string{alias}), Paused: store.Put(true)}

	// Objects with the texts, one with a preamble that does not render (a finding and a log line).
	room := roomObject("room-a", roomA)
	room.Spec.Description, room.Spec.AgentAliases = desc, []string{alias}
	r.create(t, room)
	bad := ruleObject("rule-bad", v1alpha1.PolicyAllow, v1alpha1.RuleKindUser, "@a:example.com")
	bad.Spec.Note, bad.Spec.Preamble = noteText, preambleText
	r.create(t, bad)
	eventually(t, "the objects", func() bool { return len(r.snap(t).Rules()) == 1 })
	if len(r.Findings()) == 0 {
		t.Fatal("the preamble that does not render gave no finding")
	}
	for _, f := range r.Findings() {
		for _, s := range secrets {
			if strings.Contains(f.Reason+f.Group+f.Object.Name, s) {
				t.Errorf("finding %+v holds %q", f, s)
			}
		}
	}

	// Writes that succeed, that are stale, that exist, that git owns, that the server refuses.
	stale := "0"
	keep(r.PatchRoom(ctx, roomA, roomPatch, &stale))
	_, err := r.AddRule(ctx, store.AccessRule{List: "allow", Kind: "user", Value: "@a:example.com", Note: &note})
	keep(err)
	_, err = r.AddRule(ctx, store.AccessRule{List: "allow", Kind: "alias", Value: "#" + alias, Note: &note})
	keep(err)
	tooMany := make([]string, 11)
	for i := range tooMany {
		tooMany[i] = alias
	}
	keep(r.PatchRoom(ctx, roomA, store.RoomSettingsPatch{AgentAliases: store.Put(tooMany)}, nil))
	r.apply(t, "MatrixRoom", "room-git", map[string]any{"roomID": "!git:example.com", "description": desc, "agentAliases": []any{alias}})
	eventually(t, "the room of git", func() bool { return r.snap(t).RoomVersion("!git:example.com") != "0" })
	keep(r.PatchRoom(ctx, "!git:example.com", store.RoomSettingsPatch{AgentAliases: store.Put([]string{"other"})}, nil))
	_, err = r.SetRulePreamble(ctx, 1, &preamble)
	keep(err)

	// The cluster and the database away, during a write and during a build.
	r.link.cut()
	keep(r.PatchRoom(ctx, roomA, roomPatch, nil))
	_, err = r.AddRule(ctx, store.AccessRule{List: "deny", Kind: "user", Value: "@b:example.com", Note: &note, Preamble: &preamble})
	keep(err)
	r.link.answerWith(500)
	keep(r.PatchRoom(ctx, roomA, roomPatch, nil))
	r.link.restore()
	r.db.down.Store(true)
	r.create(t, func() *v1alpha1.MatrixAccessRule {
		o := ruleObject("rule-c", v1alpha1.PolicyDeny, v1alpha1.RuleKindUser, "@c:example.com")
		o.Spec.Note = noteText
		return o
	}())
	eventually(t, "a log line of the failed build", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return strings.Contains(logs.String(), "settings build incomplete")
	})
	_, err = r.AddRule(ctx, store.AccessRule{List: "deny", Kind: "user", Value: "@d:example.com", Note: &note})
	keep(err)
	r.db.down.Store(false)

	for _, err := range errs {
		if err == nil {
			continue
		}
		for _, s := range secrets {
			if strings.Contains(err.Error(), s) {
				t.Errorf("error %q holds %q", err, s)
			}
		}
	}
	var refused int
	for _, err := range errs {
		if err != nil && !errors.Is(err, settings.ErrUnavailable) {
			refused++
		}
	}
	if refused == 0 {
		t.Error("no error to check: the scenario did not run")
	}
	mu.Lock()
	text := logs.String()
	mu.Unlock()
	if text == "" {
		t.Error("nothing was logged: the log lines were not checked")
	}
	for _, s := range secrets {
		if strings.Contains(text, s) {
			t.Errorf("the log holds %q:\n%s", s, text)
		}
	}
}

type lockedWriter struct {
	mu *sync.Mutex
	b  *bytes.Buffer
}

func (w lockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.Write(p)
}
