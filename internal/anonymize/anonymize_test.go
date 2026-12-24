package anonymize_test

import (
	"crypto/sha256"
	"encoding/hex"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/anonymize"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/store"
)

const (
	ann = "@facebook_1:example.com"
	bob = "@facebook_2:example.com"
	bot = "@assistant:example.com"
)

func digest(id string) string {
	sum := sha256.Sum256([]byte(id))
	return hex.EncodeToString(sum[:])[:12]
}

func member(id, name string) store.RoomMember {
	return store.RoomMember{UserID: id, DisplayName: &name, Membership: "join"}
}

func TestPseudonym_IsPlainSha256OfTheUserID(t *testing.T) {
	if got := anonymize.Pseudonym(ann, false); got != "user-"+digest(ann) {
		t.Errorf("user: %s", got)
	}
	if got := anonymize.Pseudonym(ann, true); got != "admin-"+digest(ann) {
		t.Errorf("admin: %s", got)
	}
	if anonymize.Pseudonym(ann, false) == anonymize.Pseudonym(bob, false) {
		t.Error("two people, two pseudonyms")
	}
	if !regexp.MustCompile(`^user-[0-9a-f]{12}$`).MatchString(anonymize.Pseudonym(ann, false)) {
		t.Error("shape")
	}
}

func TestDisclosed_TokensFound(t *testing.T) {
	for _, text := range []string{
		"user-0123456789ab", "hi ADMIN-0123456789AB.", "(user-abcdefabcdef)", "see user-0123456789ab\n",
		"User-0123456789Ab, ok", "my_user-0123456789ab", "user-0123456789abc", "user-0123456789ab_x",
	} {
		if len(anonymize.Disclosed(text)) == 0 {
			t.Errorf("%q: nothing found", text)
		}
	}
}

func TestDisclosed_TokensNotFound(t *testing.T) {
	for _, text := range []string{
		"xuser-0123456789ab", "user-0123456789", "user-0123456789ag", "user 0123456789ab",
		"superuser-0123456789ab", "the user said hi", "plain text, Anna Smith", "",
	} {
		if got := anonymize.Disclosed(text); len(got) != 0 {
			t.Errorf("%q: %q", text, got)
		}
	}
}

func TestDisclosed_AsWrittenOnceInOrder(t *testing.T) {
	text := "ask User-0123456789Ab, then admin-abcdefabcdef and user-0123456789ab again"
	if got := anonymize.Disclosed(text); !reflect.DeepEqual(got, []string{"User-0123456789Ab", "admin-abcdefabcdef"}) {
		t.Errorf("%q", got)
	}
}

func TestDisclosed_SeesThroughWidthAndInvisibleCharacters(t *testing.T) {
	wide := "\uff55\uff53\uff45\uff52-\uff10\uff11\uff12\uff13\uff14\uff15\uff16\uff17\uff18\uff19\uff41\uff42"
	if got := anonymize.Disclosed(wide); !reflect.DeepEqual(got, []string{wide}) {
		t.Errorf("wide: %q", got)
	}
	hidden := "us\u200ber-0123456789ab"
	if got := anonymize.Disclosed("x " + hidden + "!"); !reflect.DeepEqual(got, []string{hidden}) {
		t.Errorf("hidden: %q", got)
	}
}

func TestDisclosureMessage_NamesTokensAndAsksToRephrase(t *testing.T) {
	m := anonymize.DisclosureMessage([]string{"user-0123456789ab", "admin-abcdefabcdef"})
	for _, want := range []string{"user-0123456789ab, admin-abcdefabcdef", "must not be sent to the chat", "refer to the person differently"} {
		if !strings.Contains(m, want) {
			t.Errorf("missing %q in %q", want, m)
		}
	}
}

func TestReplace(t *testing.T) {
	got := anonymize.Replace("Hi ANNA SMITH and Anna, from Anna Smith-Jones.", map[string]string{"Anna Smith": "<A>", "Anna Smith-Jones": "<AJ>"})
	if got != "Hi <A> and Anna, from <AJ>." {
		t.Errorf("longest first: %q", got)
	}
	for _, c := range []struct {
		text   string
		labels map[string]string
		want   string
	}{
		{"\uff21\uff4e\uff4e\uff41 \uff33\uff4d\uff49\uff54\uff48!", map[string]string{"Anna Smith": "x"}, "x!"},
		{"J\u00f3zef?", map[string]string{"J\u00f3zef": "y"}, "y?"},
		{"Jozef?", map[string]string{"J\u00f3zef": "y"}, "Jozef?"},
		{"nothing", map[string]string{"Anna Smith": "x"}, "nothing"},
		{"An\u200dna Smith", map[string]string{"Anna Smith": "x"}, "x"},
		{"Annabel", map[string]string{"Anna": "x", "": "y"}, "Annabel"},
		{"Anna  \n Smith", map[string]string{"Anna Smith": "x"}, "x"},
		{"Jose\u0301 is here", map[string]string{"Jos\u00e9": "z"}, "z is here"},
		{"", map[string]string{"Anna": "x"}, ""},
	} {
		if got := anonymize.Replace(c.text, c.labels); got != c.want {
			t.Errorf("%q: got %q, want %q", c.text, got, c.want)
		}
	}
}

func TestLabeler_UserAndAdmin(t *testing.T) {
	facebook := func(id string) string {
		if id == bob {
			return "2"
		}
		return ""
	}
	l := anonymize.NewLabeler([]string{"2"}, facebook)
	if got := l.User(ann); got != anonymize.Pseudonym(ann, false) {
		t.Errorf("ann: %s", got)
	}
	if got := l.User(bob); got != anonymize.Pseudonym(bob, true) {
		t.Errorf("bob is an admin by Facebook id: %s", got)
	}
	byID := anonymize.NewLabeler([]string{ann}, nil)
	if byID.User(ann) != anonymize.Pseudonym(ann, true) || byID.User(bob) != anonymize.Pseudonym(bob, false) {
		t.Error("an admin by user id")
	}
	if got := l.Sender(store.Inbound{Sender: bob}); got != l.User(bob) {
		t.Errorf("sender: %s", got)
	}
}

func TestLabeler_RoomNames(t *testing.T) {
	l := anonymize.NewLabeler(nil, nil)
	left := member(bob, "Bob Lee")
	left.Membership = "leave"
	members := []store.RoomMember{member(ann, "Anna Smith"), left, member(bot, "Assistant")}
	excluded := []string{bot}
	pa, pb := anonymize.Pseudonym(ann, false), anonymize.Pseudonym(bob, false)
	for _, c := range []struct{ name, kind, want string }{
		{"Anna Smith", "dm", pa + ", " + pb},
		{"Anna Smith, Bob Lee and Assistant", "group", pa + ", " + pb + " and Assistant"},
		{"Family", "group", "Family"},
		{"", "group", ""},
	} {
		if got := l.Room(c.name, c.kind, members, excluded); got != c.want {
			t.Errorf("%+v: %q", c, got)
		}
	}
	if got := l.Room("", "dm", []store.RoomMember{member(bot, "Assistant")}, excluded); got != "" {
		t.Errorf("a DM with nobody: %q", got)
	}
}
