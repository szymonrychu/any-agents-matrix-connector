package admin

import (
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/policy"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/prompt"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/settings"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/store"
)

const rulesHome = prefix + "/rules"

var sampleVars = prompt.NewVars("Example chat", "!example:example.com", "Example Person", "example rule", time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))

// checkTemplate renders a preamble with example values: a template that does not render must not
// be stored, because the agent would then get the built-in text instead of what the owner wrote.
func checkTemplate(tmpl string) error {
	if tmpl == "" {
		return nil
	}
	_, err := prompt.RenderPreamble(tmpl, sampleVars)
	return err
}

type ruleRow struct {
	ID        int64
	List      string
	Kind      string
	Value     string
	Note      string
	Preamble  string
	CreatedAt time.Time
	Room      string // the title of the chat a room rule names
	Seen      string
}

type ruleList struct {
	Title string
	Rules []ruleRow
}

type rulesPage struct {
	Lists   []ruleList
	NoRules bool
}

func (s *Server) handleRules(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	snap, err := s.st.Current(ctx)
	if err != nil {
		s.failed(w, r, "rules", err)
		return
	}
	rows := snap.Rules()
	titles, err := s.roomTitles(ctx)
	if err != nil {
		s.failed(w, r, "rooms", err)
		return
	}
	allow, deny := ruleList{Title: "Rules that let in"}, ruleList{Title: "Rules that block"}
	for _, rule := range rows {
		row := ruleRow{ID: rule.ID, List: rule.List, Kind: ruleKindWord(rule.Kind), Value: safe(rule.Value), Note: safe(deref(rule.Note)), Preamble: deref(rule.Preamble), CreatedAt: rule.CreatedAt}
		if rule.Kind == "room" {
			row.Room = titles[rule.Value]
		}
		if rule.List == "allow" {
			allow.Rules = append(allow.Rules, row)
		} else {
			deny.Rules = append(deny.Rules, row)
		}
	}
	page := rulesPage{Lists: []ruleList{allow, deny}, NoRules: len(rows) == 0}
	s.render(w, r, http.StatusOK, "rules", "rules", "Rules", page)
}

// ruleKey is the notice for a rule that policy refused; its message starts with the field.
func ruleKey(err error) string {
	field, _, _ := strings.Cut(err.Error(), ":")
	switch field {
	case "list":
		return "rule_bad_list"
	case "kind":
		if strings.Contains(err.Error(), "display_name cannot be an allow rule") {
			return "rule_bad_display_name"
		}
		return "rule_bad_kind"
	}
	return "rule_bad_value"
}

func (s *Server) handleRuleAdd(w http.ResponseWriter, r *http.Request) {
	if !s.form(w, r) {
		return
	}
	f := r.PostForm
	rule, err := policy.ValidateRule(strings.TrimSpace(f.Get("list")), strings.TrimSpace(f.Get("kind")), f.Get("value"))
	if err != nil {
		back(w, r, rulesHome, ruleKey(err))
		return
	}
	stored := store.AccessRule{List: rule.List, Kind: rule.Kind, Value: rule.Value}
	if note := strings.TrimSpace(f.Get("note")); note != "" {
		stored.Note = &note
	}
	if pre := f.Get("preamble"); strings.TrimSpace(pre) != "" {
		if err := checkTemplate(pre); err != nil {
			back(w, r, rulesHome, "rule_bad_template")
			return
		}
		stored.Preamble = &pre
	}
	added, err := s.st.AddRule(r.Context(), stored)
	switch {
	case errors.Is(err, settings.ErrRuleExists):
		back(w, r, rulesHome, "rule_exists")
	case err != nil:
		s.writeFailed(w, r, "add rule", rulesHome, err)
	default:
		s.log.Info("rule added", "rule", added.ID, "list", added.List, "kind", added.Kind, "by", subjectOf(r))
		back(w, r, rulesHome, "rule_added")
	}
}

func ruleID(r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	return id, err == nil && id > 0
}

type deletePage struct {
	Rule ruleRow
}

// handleRuleDeleteAsk shows the rule and asks once more; nothing is deleted by looking at it.
func (s *Server) handleRuleDeleteAsk(w http.ResponseWriter, r *http.Request) {
	id, ok := ruleID(r)
	if !ok {
		s.notFound(w, r, "That rule does not exist.")
		return
	}
	snap, err := s.st.Current(r.Context())
	if err != nil {
		s.failed(w, r, "rules", err)
		return
	}
	for _, rule := range snap.Rules() {
		if rule.ID == id {
			row := ruleRow{ID: rule.ID, List: rule.List, Kind: ruleKindWord(rule.Kind), Value: safe(rule.Value), Note: safe(deref(rule.Note)), Preamble: safe(deref(rule.Preamble)), Seen: ruleToken(rule)}
			s.render(w, r, http.StatusOK, "ruledelete", "rules", "Delete this rule?", deletePage{Rule: row})
			return
		}
	}
	s.notFound(w, r, "That rule does not exist (any more).")
}

func (s *Server) handleRuleDelete(w http.ResponseWriter, r *http.Request) {
	if !s.form(w, r) {
		return
	}
	id, ok := ruleID(r)
	if !ok {
		back(w, r, rulesHome, "rule_gone")
		return
	}
	if r.PostForm.Get("confirm") != "yes" {
		http.Redirect(w, r, rulesHome+"/"+strconv.FormatInt(id, 10)+"/delete", http.StatusSeeOther)
		return
	}
	snap, err := s.st.Current(r.Context())
	if err != nil {
		s.failed(w, r, "rules", err)
		return
	}
	rows := snap.Rules()
	i := slices.IndexFunc(rows, func(a store.AccessRule) bool { return a.ID == id })
	switch {
	case i < 0:
		back(w, r, rulesHome, "rule_gone")
		return
	case ruleToken(rows[i]) != r.PostForm.Get("seen"):
		back(w, r, rulesHome, "rule_changed")
		return
	}
	deleted, err := s.st.DeleteRule(r.Context(), id)
	switch {
	case err != nil:
		s.writeFailed(w, r, "delete rule", rulesHome, err)
	case !deleted:
		back(w, r, rulesHome, "rule_gone")
	default:
		s.log.Info("rule deleted", "rule", id, "by", subjectOf(r))
		back(w, r, rulesHome, "rule_deleted")
	}
}

func (s *Server) handleRulePreamble(w http.ResponseWriter, r *http.Request) {
	if !s.form(w, r) {
		return
	}
	id, ok := ruleID(r)
	if !ok {
		back(w, r, rulesHome, "rule_gone")
		return
	}
	var pre *string
	if text := r.PostForm.Get("preamble"); strings.TrimSpace(text) != "" {
		if err := checkTemplate(text); err != nil {
			back(w, r, rulesHome, "rule_bad_template")
			return
		}
		pre = &text
	}
	found, err := s.st.SetRulePreamble(r.Context(), id, pre)
	switch {
	case err != nil:
		s.writeFailed(w, r, "rule preamble", rulesHome, err)
	case !found:
		back(w, r, rulesHome, "rule_gone")
	default:
		back(w, r, rulesHome, "preamble_saved")
	}
}
