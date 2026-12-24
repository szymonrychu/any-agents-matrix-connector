package bridge_test

import (
	"errors"
	"regexp"
	"strings"
	"testing"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/bridge"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/config"
)

func identity() config.Identity {
	return config.Identity{
		UserID:         "@bot:example.com",
		SelfIdentities: []string{"@facebook_999:example.com"},
		BridgeBots:     []string{"@facebookbot:example.com"},
		PuppetPattern:  regexp.MustCompile(`^@facebook_(?P<id>[0-9]+):`),
	}
}

func TestParseTarget(t *testing.T) {
	for _, c := range []struct {
		text string
		want bridge.Target
	}{
		{"@alice:example.org", bridge.Target{Kind: "matrix", Value: "@alice:example.org"}},
		{"  @alice:example.org ", bridge.Target{Kind: "matrix", Value: "@alice:example.org"}},
		{"@facebook_123:example.com", bridge.Target{Kind: "facebook", Value: "123"}},
		{"@facebook_123:other.org", bridge.Target{Kind: "matrix", Value: "@facebook_123:other.org"}},
		{"123456", bridge.Target{Kind: "facebook", Value: "123456"}},
		{"https://www.facebook.com/profile.php?id=100012345&ref=x", bridge.Target{Kind: "facebook", Value: "100012345"}},
		{"https://facebook.com/profile.php?id=7", bridge.Target{Kind: "facebook", Value: "7"}},
		{"m.facebook.com/profile.php?id=42", bridge.Target{Kind: "facebook", Value: "42"}},
		{"http://mobile.facebook.com/profile.php?id=42/", bridge.Target{Kind: "facebook", Value: "42"}},
		{"https://web.facebook.com/profile.php/?id=42", bridge.Target{Kind: "facebook", Value: "42"}},
		{"https://fb.com/profile.php?ref=y&id=42#top", bridge.Target{Kind: "facebook", Value: "42"}},
		{"HTTPS://WWW.FACEBOOK.COM/profile.php?id=42", bridge.Target{Kind: "facebook", Value: "42"}},
		{"John Smith", bridge.Target{Kind: "name", Value: "John Smith"}},
		{"  Zoë  Smith ", bridge.Target{Kind: "name", Value: "Zoë  Smith"}},
		{"j.smith", bridge.Target{Kind: "name", Value: "j.smith"}},
	} {
		got, err := bridge.ParseTarget(c.text, identity())
		if err != nil || got != c.want {
			t.Errorf("ParseTarget(%q) = %+v %v, want %+v", c.text, got, err, c.want)
		}
	}
}

func TestParseTarget_VanityLink(t *testing.T) {
	for _, text := range []string{
		"https://facebook.com/john.smith", "facebook.com/john.smith/",
		"https://www.facebook.com/john.smith?ref=bookmarks", "m.facebook.com/someone",
	} {
		_, err := bridge.ParseTarget(text, identity())
		if !errors.Is(err, bridge.ErrVanityLink) {
			t.Errorf("ParseTarget(%q) = %v, want ErrVanityLink", text, err)
		}
		if errors.Is(err, bridge.ErrInvalidTarget) {
			t.Errorf("%q: a vanity link is not an invalid target", text)
		}
	}
}

func TestParseTarget_Invalid(t *testing.T) {
	for _, text := range []string{
		"", "   ", "@bot:example.com", "@facebookbot:example.com", "@facebook_999:example.com", "999",
		"https://facebook.com/profile.php?id=999", "https://example.com/x", "example.com/x",
		"https://facebook.com/profile.php?id=abc", "https://facebook.com/profile.php", "https://facebook.com/",
		"facebook.com", "@broken", strings.Repeat("x", 201), "ftp://facebook.com/profile.php?id=5",
	} {
		if got, err := bridge.ParseTarget(text, identity()); !errors.Is(err, bridge.ErrInvalidTarget) {
			t.Errorf("ParseTarget(%q) = %+v %v, want ErrInvalidTarget", text, got, err)
		}
	}
}
