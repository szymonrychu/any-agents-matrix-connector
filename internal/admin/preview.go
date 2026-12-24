package admin

import (
	"net/http"
	"strings"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/prompt"
)

type previewPage struct {
	Template                           string
	RoomName, RoomID, Sender, RuleName string
	Rendered                           string
	Failed                             bool
	Problem                            string
}

// handlePreview renders a template with the values of the form (or examples) and shows the result
// or the problem. It changes nothing, so it answers with the page itself instead of a redirect.
func (s *Server) handlePreview(w http.ResponseWriter, r *http.Request) {
	if !s.form(w, r) {
		return
	}
	f := r.PostForm
	pick := func(name, example string) string {
		if v := strings.TrimSpace(f.Get(name)); v != "" {
			return v
		}
		return example
	}
	page := previewPage{
		Template: f.Get("template"),
		RoomName: pick("room_name", sampleVars.RoomName), RoomID: pick("room_id", sampleVars.RoomID),
		Sender: pick("sender", sampleVars.Sender), RuleName: pick("rule_name", sampleVars.RuleName),
	}
	vars := prompt.Vars{RoomName: page.RoomName, RoomID: page.RoomID, Sender: page.Sender, RuleName: page.RuleName, Now: sampleVars.Now}
	switch {
	case strings.TrimSpace(page.Template) == "":
		page.Rendered = prompt.DefaultPreamble
	default:
		text, err := prompt.RenderPreamble(page.Template, vars)
		if err != nil {
			page.Failed, page.Problem = true, err.Error()
		} else {
			page.Rendered = text
		}
	}
	s.render(w, r, http.StatusOK, "preview", "settings", "Preview of a text for the agent", page)
}
