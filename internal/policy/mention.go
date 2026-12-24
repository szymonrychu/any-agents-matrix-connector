// Package policy decides which messages are meant for the bot.
package policy

import (
	"net/url"
	"slices"
	"strings"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract"
)

// matrixTo is the start of a link to a person.
const matrixTo = "https://matrix.to/#/"

// MentionsSelf tells whether the message is meant for the bot: its m.mentions names one of
// selfIDs or its formatted body links to one of them.
func MentionsSelf(m contract.Message, selfIDs []string) bool {
	for _, id := range m.MentionIDs {
		if id != "" && slices.Contains(selfIDs, id) {
			return true
		}
	}
	if m.FormattedBody != "" {
		for _, id := range selfIDs {
			if id != "" && (linksTo(m.FormattedBody, id) || linksTo(m.FormattedBody, url.QueryEscape(id))) {
				return true
			}
		}
	}
	return false
}

// linksTo tells whether html links to id, not to a longer id that starts the same way.
func linksTo(html, id string) bool {
	target := matrixTo + id
	for from := 0; ; {
		at := strings.Index(html[from:], target)
		if at < 0 {
			return false
		}
		end := from + at + len(target)
		if end == len(html) || strings.ContainsRune("\"'?#<>& \t\r\n/", rune(html[end])) {
			return true
		}
		from += at + 1
	}
}
