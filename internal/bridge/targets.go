package bridge

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/config"
)

// The two ways a target is refused. A vanity link is not an invalid target: the page of the
// caller asks for the name instead.
var (
	ErrInvalidTarget = errors.New("invalid target")
	ErrVanityLink    = errors.New("facebook.com/<username> links cannot be resolved; pass the person's name or a profile.php?id= link")
)

const maxNameChars = 200

var (
	facebookHosts = []string{"facebook.com", "www.facebook.com", "m.facebook.com", "mobile.facebook.com", "web.facebook.com", "fb.com"}
	digits        = regexp.MustCompile(`\A[0-9]+\z`)
	matrixUserID  = regexp.MustCompile(`\A@[^:\s]+:\S+\z`)
)

// Target is who a room request is about. Kind matrix: a user id; facebook: a numeric Facebook
// id; name: a display name, stripped.
type Target struct{ Kind, Value string }

func invalid(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalidTarget, fmt.Sprintf(format, args...))
}

// ParseTarget classifies text: a Matrix user id, a Facebook id or profile link, or a name. The
// bridge takes only numeric Facebook ids and ghost ids, so a link is reduced to its
// profile.php?id= number. The bot, its self identities and the bridge's bots are refused, and so
// are their ghosts: the bot never opens a chat with itself. No I/O.
func ParseTarget(text string, id config.Identity) (Target, error) {
	refused := slices.Concat(id.SelfIDs(), id.BridgeBots)
	refusedFacebook := map[string]bool{}
	for _, u := range refused {
		if fb := id.FacebookID(u); fb != "" {
			refusedFacebook[fb] = true
		}
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return Target{}, invalid("empty target")
	}
	if strings.HasPrefix(text, "@") {
		if !matrixUserID.MatchString(text) {
			return Target{}, invalid("not a Matrix user id (@name:server)")
		}
		if slices.Contains(refused, text) {
			return Target{}, invalid("the bot, a self identity or a bridge bot")
		}
		if fb := id.FacebookID(text); fb != "" {
			return Target{Kind: "facebook", Value: fb}, nil
		}
		return Target{Kind: "matrix", Value: text}, nil
	}
	var value string
	switch {
	case digits.MatchString(text):
		value = text
	case looksLikeURL(text):
		v, err := idFromURL(text)
		if err != nil {
			return Target{}, err
		}
		value = v
	default:
		if len([]rune(text)) > maxNameChars {
			return Target{}, invalid("a name has at most %d characters", maxNameChars)
		}
		return Target{Kind: "name", Value: text}, nil
	}
	if refusedFacebook[value] {
		return Target{}, invalid("the bot, a self identity or a bridge bot")
	}
	return Target{Kind: "facebook", Value: value}, nil
}

func looksLikeURL(text string) bool {
	if strings.Contains(text, "://") {
		return true
	}
	if strings.IndexFunc(text, unicode.IsSpace) >= 0 {
		return false
	}
	host, _, _ := strings.Cut(text, "/")
	host, _, _ = strings.Cut(host, "?")
	host = strings.ToLower(host)
	return slices.Contains(facebookHosts, host) || (strings.Contains(text, "/") && strings.Contains(host, "."))
}

// idFromURL returns the numeric Facebook id of a profile link.
func idFromURL(text string) (string, error) {
	if !strings.Contains(text, "://") {
		text = "https://" + text
	}
	u, err := url.Parse(text)
	if err != nil {
		return "", invalid("not a link")
	}
	if s := strings.ToLower(u.Scheme); s != "http" && s != "https" {
		return "", invalid("not an http(s) link")
	}
	if !slices.Contains(facebookHosts, strings.ToLower(u.Hostname())) {
		return "", invalid("not a Facebook link")
	}
	var segments []string
	for _, s := range strings.Split(u.Path, "/") {
		if s != "" {
			segments = append(segments, s)
		}
	}
	if len(segments) == 0 {
		return "", invalid("a Facebook link without a profile")
	}
	if !strings.EqualFold(segments[0], "profile.php") {
		return "", ErrVanityLink
	}
	value := strings.TrimRight(strings.TrimSpace(u.Query().Get("id")), "/")
	if !digits.MatchString(value) {
		return "", invalid("profile.php needs a numeric id")
	}
	return value, nil
}
